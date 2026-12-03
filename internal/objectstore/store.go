// Package objectstore implements anonymous, encrypted object IO without a vendor SDK.
package objectstore

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var ErrNotFound = errors.New("object not found")
var errNotModified = errors.New("object unchanged")

const maxObject = 4<<20 + 64

type Store struct {
	base   *url.URL
	client *http.Client
	aead   cipher.AEAD
}

// New keeps the bucket URL as the HTTP Host. Front, when set, controls both the
// TCP destination and TLS SNI; its certificate is verified normally. Connect
// optionally overrides only the TCP address, e.g. for a specific OSS entry node.
func New(bucket, front, connect string, key []byte) (*Store, error) {
	return newStore(bucket, front, connect, key, (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext)
}

func newStore(bucket, front, connect string, key []byte, dial func(context.Context, string, string) (net.Conn, error)) (*Store, error) {
	u, err := url.Parse(bucket)
	if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("bucket must be an http(s) URL without credentials, query or fragment")
	}
	if len(key) != 32 {
		return nil, errors.New("key must contain exactly 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{
		Proxy:               nil, // Do not inherit the HTTP proxy that may point back at us.
		DialContext:         dial,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConns:        128, MaxIdleConnsPerHost: 128,
		IdleConnTimeout:        90 * time.Second,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 64 << 10,
	}
	destination := ""
	if front != "" {
		if u.Scheme != "https" {
			return nil, errors.New("domain fronting requires an HTTPS bucket URL")
		}
		f, parseErr := url.Parse("https://" + front)
		if parseErr != nil || f.Hostname() == "" || f.User != nil || f.Path != "" || f.RawQuery != "" || f.Fragment != "" {
			return nil, errors.New("front must be a hostname with an optional port")
		}
		port := f.Port()
		if port == "" {
			port = "443"
		}
		destination = net.JoinHostPort(f.Hostname(), port)
		tr.TLSClientConfig.ServerName = f.Hostname()
	}
	if connect != "" {
		host, port, splitErr := net.SplitHostPort(connect)
		n, portErr := strconv.Atoi(port)
		if splitErr != nil || host == "" || portErr != nil || n < 1 || n > 65535 || strings.ContainsAny(host, " /?#@\r\n\x00") {
			return nil, errors.New("connect must be a TCP host:port address")
		}
		destination = connect
	}
	if destination != "" {
		tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dial(ctx, network, destination)
		}
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/"
	u.RawPath = ""
	return &Store{base: u, client: &http.Client{
		Transport: tr, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, aead: aead}, nil
}

func (s *Store) Close() { s.client.CloseIdleConnections() }

func (s *Store) Put(ctx context.Context, key string, plain []byte) error {
	if len(plain) > 4<<20 {
		return errors.New("object exceeds 4 MiB")
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	sealed := append([]byte(nil), nonce...)
	sealed = s.aead.Seal(sealed, nonce, plain, []byte(key))
	_, err := s.request(ctx, http.MethodPut, key, sealed)
	return err
}

func (s *Store) Get(ctx context.Context, key string) ([]byte, error) {
	plain, _, _, err := s.GetIfChanged(ctx, key, "")
	return plain, err
}

// GetIfChanged uses a single conditional GET. A matching ETag returns changed
// false without transferring or decrypting the body. The returned ETag belongs
// to the actual GET response, so a concurrent PUT cannot poison the cache.
// Missing ETags or servers ignoring the condition fall back to a normal GET.
func (s *Store) GetIfChanged(ctx context.Context, key, etag string) (plain []byte, nextETag string, changed bool, err error) {
	sealed, nextETag, err := s.requestVersion(ctx, http.MethodGet, key, nil, etag)
	if errors.Is(err, errNotModified) {
		return nil, etag, false, nil
	}
	if err != nil {
		return nil, "", false, err
	}
	n := s.aead.NonceSize()
	if len(sealed) < n+s.aead.Overhead() {
		return nil, "", false, errors.New("invalid encrypted object")
	}
	plain, err = s.aead.Open(nil, sealed[:n], sealed[n:], []byte(key))
	if err != nil {
		return nil, "", false, errors.New("object authentication failed: wrong key or modified object")
	}
	return plain, nextETag, true, nil
}

// Head returns the opaque ETag. It can be empty on nonstandard stores; callers
// must then GET rather than assuming an object has not changed.
func (s *Store) Head(ctx context.Context, key string) (string, error) {
	_, etag, err := s.requestVersion(ctx, http.MethodHead, key, nil, "")
	return etag, err
}

func (s *Store) Exists(ctx context.Context, key string) (bool, error) {
	_, err := s.Head(ctx, key)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) Delete(ctx context.Context, key string) error {
	_, err := s.request(ctx, http.MethodDelete, key, nil)
	return err
}

// Retries reuse the exact same ciphertext and object key, so an uncertain PUT
// result never creates a second packet. Permanent errors fail immediately.
func (s *Store) request(ctx context.Context, method, key string, body []byte) ([]byte, error) {
	data, _, err := s.requestVersion(ctx, method, key, body, "")
	return data, err
}

func (s *Store) requestVersion(ctx context.Context, method, key string, body []byte, etag string) ([]byte, string, error) {
	u := *s.base
	u.Path += key
	var last error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			if err := Pause(ctx, time.Duration(1<<uint(attempt-1))*50*time.Millisecond); err != nil {
				return nil, "", err
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
		if err != nil {
			return nil, "", err
		}
		req.Header.Set("Cache-Control", "no-store, no-cache")
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		if method == http.MethodPut {
			req.Header.Set("Content-Type", "application/octet-stream")
		}
		res, err := s.client.Do(req)
		if err != nil {
			last = err
			continue
		}
		limit := int64(4096)
		if method == http.MethodGet && res.StatusCode/100 == 2 {
			limit = maxObject
		}
		data, readErr := io.ReadAll(io.LimitReader(res.Body, limit+1))
		res.Body.Close()
		if res.StatusCode == http.StatusNotFound {
			if method == http.MethodDelete {
				return nil, "", nil
			}
			return nil, "", ErrNotFound
		}
		if readErr != nil {
			last = readErr
			continue
		}
		if res.StatusCode == http.StatusNotModified && method == http.MethodGet && etag != "" {
			return nil, etag, errNotModified
		}
		if res.StatusCode/100 == 2 {
			if int64(len(data)) > limit {
				return nil, "", errors.New("object response too large")
			}
			return data, res.Header.Get("ETag"), nil
		}
		last = fmt.Errorf("%s object: HTTP %d", method, res.StatusCode)
		if res.StatusCode != 408 && res.StatusCode != 429 && res.StatusCode < 500 {
			return nil, "", last
		}
	}
	return nil, "", fmt.Errorf("%s object failed after retries: %w", method, last)
}

func Pause(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
