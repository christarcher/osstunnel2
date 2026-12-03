package tunnel

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"osstunnel/internal/objectstore"
	"osstunnel/internal/testbucket"
)

func startPair(t testing.TB, bucket *testbucket.Bucket, cfg Config) *Peer {
	t.Helper()
	server := httptest.NewServer(bucket)
	s1, err := objectstore.New(server.URL, "", "", bytes.Repeat([]byte{42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	s2, err := objectstore.New(server.URL, "", "", bytes.Repeat([]byte{42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	client, remote := NewPeer(ctx, false), NewPeer(ctx, true)
	results := make(chan error, 2)
	go func() { results <- client.Run(s1, "test-session", cfg) }()
	go func() { results <- remote.Run(s2, "test-session", cfg) }()
	t.Cleanup(func() {
		cancel()
		for i := 0; i < 2; i++ {
			select {
			case err := <-results:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("unexpected link failure: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("link shutdown blocked")
			}
		}
		s1.Close()
		s2.Close()
		server.Close()
	})
	return client
}

func fastConfig() Config {
	cfg := DefaultConfig()
	cfg.Poll, cfg.Flush = time.Millisecond, time.Millisecond
	return cfg
}

func TestHTTPAndHTTPSProxyConcurrentTransfers(t *testing.T) {
	bucket := testbucket.New(time.Millisecond)
	bucket.LoseFirstResponse = true
	p := startPair(t, bucket, fastConfig())
	handler, closeIdle := NewProxy(p)
	defer closeIdle()
	proxy := httptest.NewServer(handler)
	defer proxy.Close()
	payload := bytes.Repeat([]byte("binary\x00data\xff\r\n"), 65536)
	originHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("Proxy-Connection") != "" {
			t.Error("proxy header leaked")
		}
		if r.Method == http.MethodPost {
			_, _ = io.Copy(w, r.Body)
			return
		}
		_, _ = w.Write(payload)
	})
	origin := httptest.NewServer(originHandler)
	defer origin.Close()
	secure := httptest.NewTLSServer(originHandler)
	defer secure.Close()
	pool := x509.NewCertPool()
	pool.AddCert(secure.Certificate())
	proxyURL, _ := url.Parse(proxy.URL)
	tr := &http.Transport{Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: pool}}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 30 * time.Second}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			endpoint := origin.URL
			if i%2 != 0 {
				endpoint = secure.URL
			}
			method := http.MethodGet
			var body io.Reader
			if i >= 3 {
				method, body = http.MethodPost, bytes.NewReader(payload)
			}
			req, _ := http.NewRequest(method, endpoint, body)
			if i%2 == 0 { // CONNECT preserves end-to-end encrypted HTTP bytes.
				req.Header.Set("Proxy-Authorization", "Basic should-not-reach-origin")
				req.Header.Set("Proxy-Connection", "keep-alive")
			}
			res, err := client.Do(req)
			if err != nil {
				t.Errorf("request %d: %v", i, err)
				return
			}
			defer res.Body.Close()
			data, err := io.ReadAll(res.Body)
			if err != nil || res.StatusCode != 200 || !bytes.Equal(data, payload) {
				t.Errorf("request %d: status=%d bytes=%d err=%v", i, res.StatusCode, len(data), err)
			}
		}(i)
	}
	wg.Wait()
	// A ciphertext snapshot cannot reveal the marker from the HTTP payload.
	for _, data := range bucket.Snapshot() {
		if bytes.Contains(data, []byte("binary\x00data")) {
			t.Error("plaintext in bucket")
		}
	}
}

func digestServer(t testing.TB) (string, <-chan error) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	result := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			result <- err
			return
		}
		defer conn.Close()
		h := sha256.New()
		_, err = io.Copy(h, conn)
		if err == nil {
			_, err = conn.Write([]byte(hex.EncodeToString(h.Sum(nil))))
		}
		result <- err
	}()
	return listener.Addr().String(), result
}

func TestCONNECTBufferedBytesAndHalfClose(t *testing.T) {
	p := startPair(t, testbucket.New(0), fastConfig())
	handler, closeIdle := NewProxy(p)
	defer closeIdle()
	proxy := httptest.NewServer(handler)
	defer proxy.Close()
	target, result := digestServer(t)
	u, _ := url.Parse(proxy.URL)
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	payload := bytes.Repeat([]byte{0, 1, 2, 3, 255}, 128<<10)
	request := append([]byte(fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)), payload...)
	if _, err := conn.Write(request); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	line, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(line, "200") {
		t.Fatalf("CONNECT: %q %v", line, err)
	}
	for {
		line, err = reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reader)
	want := sha256.Sum256(payload)
	if err != nil || string(data) != hex.EncodeToString(want[:]) {
		t.Fatalf("half-close response: %q %v", data, err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func TestHandshakeCheckAndFreshSessions(t *testing.T) {
	bucket := testbucket.New(0)
	server := httptest.NewServer(bucket)
	defer server.Close()
	key, err := KeyFromUUID("550e8400-e29b-41d4-a716-446655440000")
	if err != nil {
		t.Fatal(err)
	}
	s, err := objectstore.New(server.URL, "", "", key)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	namespace := Namespace(key)
	if namespace == Namespace(bytes.Repeat([]byte{2}, 32)) {
		t.Fatal("namespace not bound to key")
	}
	if err := Check(ctx, s, namespace); err != nil {
		t.Fatal(err)
	}
	previous := ""
	for i := 0; i < 2; i++ {
		accepted := make(chan string, 1)
		go func(previous string) {
			root, cfg, err := Accept(ctx, s, namespace, previous, DefaultConfig())
			if err != nil {
				t.Error(err)
			}
			if cfg.Parallel != 2 {
				t.Error("negotiated window mismatch")
			}
			accepted <- root
		}(previous)
		cfg := fastConfig()
		cfg.Parallel = 2
		root, err := Handshake(ctx, s, namespace, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if root != <-accepted || root == previous {
			t.Fatal("session not fresh or agreed")
		}
		previous = root
	}
	if len(bucket.Snapshot()) != 0 {
		t.Fatal("handshake/check left objects")
	}
	counts := bucket.Counts()
	for _, method := range []string{"PUT", "HEAD", "GET", "DELETE"} {
		if counts[method] == 0 {
			t.Fatalf("%s not exercised", method)
		}
	}
}

func TestDeadlineChangeUnblocksRead(t *testing.T) {
	p := NewPeer(context.Background(), false)
	defer p.Close(nil)
	s := newStream(p, 2, "example.com:80")
	result := make(chan error, 1)
	go func() { _, err := s.Read(make([]byte, 1)); result <- err }()
	s.SetReadDeadline(time.Now().Add(10 * time.Millisecond))
	select {
	case err := <-result:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("deadline change did not interrupt read")
	}
}

func TestControlHEADCachesActualGETVersion(t *testing.T) {
	bucket := testbucket.New(0)
	var newCiphertext []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && newCiphertext != nil {
			bucket.Set("/hello", newCiphertext)
		}
		bucket.ServeHTTP(w, r)
	}))
	defer server.Close()
	s, err := objectstore.New(server.URL, "", "", bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err := s.Put(ctx, "hello", []byte("old")); err != nil {
		t.Fatal(err)
	}
	old := bucket.Snapshot()["/hello"]
	if err := s.Put(ctx, "hello", []byte("new")); err != nil {
		t.Fatal(err)
	}
	newCiphertext = bucket.Snapshot()["/hello"]
	bucket.Set("/hello", old)
	data, tag, changed, err := readControl(ctx, s, "hello", "")
	if err != nil || !changed || tag == "" || string(data) != "new" {
		t.Fatal("GET did not read concurrent update", err)
	}
	before := bucket.Counts()
	data, _, changed, err = readControl(ctx, s, "hello", tag)
	after := bucket.Counts()
	if err != nil || changed || data != nil || before["GET"] != after["GET"] || after["HEAD"]-before["HEAD"] != 1 {
		t.Fatal("cache used HEAD version rather than GET version", err)
	}
}

func TestLinkErrorUnblocksBackpressuredStream(t *testing.T) {
	bucket := testbucket.New(0)
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/test-session/up/ack" {
			select {
			case <-started:
				w.WriteHeader(403)
			case <-r.Context().Done():
			}
			return
		}
		bucket.ServeHTTP(w, r)
	}))
	defer server.Close()
	s, err := objectstore.New(server.URL, "", "", bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	p := NewPeer(ctx, false)
	defer p.Close(nil)
	stream := newStream(p, 2, "example.com:80")
	p.streams[2] = stream
	for i := 0; i < cap(stream.input); i++ {
		stream.input <- frame{kind: frameData, data: []byte{1}}
	}
	data := appendFrame([]byte("OST1"), frame{kind: frameData, id: 2, data: []byte{2}})
	if err := s.Put(ctx, "test-session/down/00000000000000000001", data); err != nil {
		t.Fatal(err)
	}
	err = runLink(ctx, s, "test-session", false, fastConfig(), p.out, func(ctx context.Context, f frame) error {
		close(started)
		return p.apply(ctx, f)
	})
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("link failed to stop on storage error: %v", err)
	}
}

func BenchmarkTransfer(b *testing.B) {
	configs := []struct {
		parallel, batch int
		poll            time.Duration
	}{
		{1, 256 << 10, 20 * time.Millisecond}, {4, 256 << 10, 20 * time.Millisecond},
		{8, 256 << 10, 20 * time.Millisecond}, {8, 1 << 20, 10 * time.Millisecond},
	}
	for _, tuning := range configs {
		b.Run(fmt.Sprintf("parallel=%d/batch=%d/poll=%s", tuning.parallel, tuning.batch, tuning.poll), func(b *testing.B) {
			bucket := testbucket.New(10 * time.Millisecond)
			cfg := DefaultConfig()
			cfg.Parallel, cfg.BatchSize, cfg.Poll = tuning.parallel, tuning.batch, tuning.poll
			p := startPair(b, bucket, cfg)
			handler, closeIdle := NewProxy(p)
			defer closeIdle()
			proxy := httptest.NewServer(handler)
			defer proxy.Close()
			payload := bytes.Repeat([]byte{42}, 8<<20)
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(payload) }))
			defer origin.Close()
			proxyURL, _ := url.Parse(proxy.URL)
			tr := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
			defer tr.CloseIdleConnections()
			client := &http.Client{Transport: tr, Timeout: 60 * time.Second}
			b.SetBytes(int64(len(payload)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := client.Get(origin.URL)
				if err != nil {
					b.Fatal(err)
				}
				n, err := io.Copy(io.Discard, res.Body)
				res.Body.Close()
				if err != nil || n != int64(len(payload)) {
					b.Fatalf("transfer bytes=%d err=%v", n, err)
				}
			}
			b.StopTimer()
		})
	}
}
