package objectstore

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"osstunnel/internal/testbucket"
)

func TestEncryptionAuthenticationAndAnonymousIO(t *testing.T) {
	b := testbucket.New(0)
	server := httptest.NewServer(b)
	defer server.Close()
	key := bytes.Repeat([]byte{17}, 32)
	s, err := New(server.URL+"/bucket", "", "", key)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	plain := []byte("private TCP payload containing credentials")
	if err := s.Put(ctx, "session/up/1", plain); err != nil {
		t.Fatal(err)
	}
	first := b.Snapshot()["/bucket/session/up/1"]
	if bytes.Contains(first, plain) {
		t.Fatal("plaintext visible in bucket")
	}
	if err := s.Put(ctx, "session/up/1", plain); err != nil {
		t.Fatal(err)
	}
	second := b.Snapshot()["/bucket/session/up/1"]
	if bytes.Equal(first, second) {
		t.Fatal("nonce reused")
	}
	data, err := s.Get(ctx, "session/up/1")
	if err != nil || !bytes.Equal(data, plain) {
		t.Fatalf("round trip: %q, %v", data, err)
	}
	// Ciphertext is authenticated to its object path, preventing packet moves.
	b.Set("/bucket/session/up/2", second)
	if _, err := s.Get(ctx, "session/up/2"); err == nil {
		t.Fatal("moved ciphertext accepted")
	}
	second[len(second)-1] ^= 1
	b.Set("/bucket/session/up/1", second)
	if _, err := s.Get(ctx, "session/up/1"); err == nil {
		t.Fatal("modified ciphertext accepted")
	}
	other, err := New(server.URL+"/bucket", "", "", bytes.Repeat([]byte{18}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	b.Set("/bucket/session/up/1", first)
	if _, err := other.Get(ctx, "session/up/1"); err == nil {
		t.Fatal("wrong key accepted")
	}
	if exists, err := s.Exists(ctx, "session/up/1"); err != nil || !exists {
		t.Fatal("HEAD", err)
	}
	if err := s.Delete(ctx, "session/up/1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, "session/up/1"); !errors.Is(err, ErrNotFound) {
		t.Fatal("GET after DELETE", err)
	}
	if err := s.Delete(ctx, "session/up/1"); err != nil {
		t.Fatal("idempotent DELETE", err)
	}
}

func TestFrontingSeparatesDestinationSNIAndHost(t *testing.T) {
	var host, sni string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, sni = r.Host, r.TLS.ServerName
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	serverURL, _ := url.Parse(server.URL)
	front := net.JoinHostPort("example.com", serverURL.Port())
	var destination string
	s, err := newStore("https://private-bucket.oss.example/bucket", front, "", bytes.Repeat([]byte{9}, 32), func(ctx context.Context, network, addr string) (net.Conn, error) {
		destination = addr
		return (&net.Dialer{}).DialContext(ctx, network, serverURL.Host)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tr := s.client.Transport.(*http.Transport)
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate()) // Certificate includes example.com.
	tr.TLSClientConfig.RootCAs = pool
	if tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("certificate verification disabled")
	}
	if err := s.Put(context.Background(), "object", []byte("payload")); err != nil {
		t.Fatal(err)
	}
	if destination != front || sni != "example.com" || host != "private-bucket.oss.example" {
		t.Fatalf("destination=%q SNI=%q Host=%q", destination, sni, host)
	}
	s.Close()
	// Pinning an entry address changes only TCP routing, retaining the front's
	// verified SNI and the bucket's HTTP Host.
	s, err = newStore("https://private-bucket.oss.example/bucket", front, serverURL.Host, bytes.Repeat([]byte{9}, 32), func(ctx context.Context, network, addr string) (net.Conn, error) {
		destination = addr
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.client.Transport.(*http.Transport).TLSClientConfig.RootCAs = pool
	if err := s.Put(context.Background(), "object", []byte("payload")); err != nil {
		t.Fatal(err)
	}
	if destination != serverURL.Host || sni != "example.com" || host != "private-bucket.oss.example" {
		t.Fatal("TCP override changed SNI or Host")
	}
}

func TestRetryAndPermanentFailure(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	}))
	s, err := New(server.URL, "", "", bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put(context.Background(), "object", []byte("payload")); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatal("transient failure not retried")
	}
	s.Close()
	server.Close()
	calls.Store(0)
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(403)
	}))
	defer server.Close()
	s, err = New(server.URL, "", "", bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Put(context.Background(), "object", nil); err == nil {
		t.Fatal("403 accepted")
	}
	if calls.Load() != 1 {
		t.Fatal("permanent failure retried")
	}
}

func TestConditionalGETAndETag(t *testing.T) {
	bucket := testbucket.New(0)
	server := httptest.NewServer(bucket)
	defer server.Close()
	s, err := New(server.URL, "", "", bytes.Repeat([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err := s.Put(ctx, "ack", []byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	headTag, err := s.Head(ctx, "ack")
	if err != nil || headTag == "" {
		t.Fatalf("HEAD ETag: %q %v", headTag, err)
	}
	data, tag, changed, err := s.GetIfChanged(ctx, "ack", "")
	if err != nil || !changed || tag != headTag || !bytes.Equal(data, []byte{1, 2, 3}) {
		t.Fatal("initial GET", err)
	}
	before := bucket.Counts()
	data, next, changed, err := s.GetIfChanged(ctx, "ack", tag)
	after := bucket.Counts()
	if err != nil || changed || data != nil || next != tag {
		t.Fatal("unchanged GET", err)
	}
	if after["GET"]-before["GET"] != 1 || after["HEAD"] != before["HEAD"] || after["304"]-before["304"] != 1 {
		t.Fatal("unchanged object did not use a single conditional GET")
	}
	// Same byte length still changes ETag; timestamp/length are not versions.
	if err := s.Put(ctx, "ack", []byte{4, 5, 6}); err != nil {
		t.Fatal(err)
	}
	data, next, changed, err = s.GetIfChanged(ctx, "ack", tag)
	if err != nil || !changed || next == tag || !bytes.Equal(data, []byte{4, 5, 6}) {
		t.Fatal("changed GET", err)
	}
	if err := s.Delete(ctx, "ack"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.GetIfChanged(ctx, "ack", next); !errors.Is(err, ErrNotFound) {
		t.Fatal("missing object", err)
	}
	if err := s.Put(ctx, "ack", []byte{7, 8, 9}); err != nil {
		t.Fatal(err)
	}
	data, _, changed, err = s.GetIfChanged(ctx, "ack", next)
	if err != nil || !changed || !bytes.Equal(data, []byte{7, 8, 9}) {
		t.Fatal("recreated object", err)
	}
	ciphertext := bucket.Snapshot()["/ack"]
	ciphertext[len(ciphertext)-1] ^= 1
	bucket.Set("/ack", ciphertext)
	if _, _, _, err := s.GetIfChanged(ctx, "ack", next); err == nil {
		t.Fatal("modified conditional response bypassed authentication")
	}
}

func TestConditionalGETFallback(t *testing.T) {
	bucket := testbucket.New(0)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del("If-None-Match") // Simulate a store ignoring conditions/ETag.
		recorder := httptest.NewRecorder()
		bucket.ServeHTTP(recorder, r)
		for name, values := range recorder.Header() {
			if name != "Etag" {
				w.Header()[name] = values
			}
		}
		w.WriteHeader(recorder.Code)
		if r.Method != http.MethodHead {
			_, _ = w.Write(recorder.Body.Bytes())
		}
	}))
	defer server.Close()
	s, err := New(server.URL, "", "", bytes.Repeat([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err := s.Put(ctx, "ack", []byte("payload")); err != nil {
		t.Fatal(err)
	}
	if tag, err := s.Head(ctx, "ack"); tag != "" || err != nil {
		t.Fatal("unexpected HEAD ETag", err)
	}
	for _, previous := range []string{"", "\"previous-tag\""} {
		data, tag, changed, err := s.GetIfChanged(ctx, "ack", previous)
		if err != nil || !changed || tag != "" || string(data) != "payload" {
			t.Fatal("normal GET fallback", err)
		}
	}
}
