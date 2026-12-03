// Package testbucket supplies a deliberately small in-memory anonymous bucket
// for integration tests and reproducible transport benchmarks.
package testbucket

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

type Bucket struct {
	mu                sync.Mutex
	objects           map[string][]byte
	etags             map[string]string
	counts            map[string]int
	Delay             time.Duration
	LoseFirstResponse bool
	failed            bool
}

func New(delay time.Duration) *Bucket {
	return &Bucket{objects: make(map[string][]byte), etags: make(map[string]string), counts: make(map[string]int), Delay: delay}
}

func (b *Bucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if b.Delay != 0 {
		time.Sleep(b.Delay)
	}
	if r.Header.Get("Authorization") != "" || r.URL.RawQuery != "" {
		http.Error(w, "anonymous requests only", http.StatusForbidden)
		return
	}
	var data []byte
	var uploadedETag string
	if r.Method == http.MethodPut {
		var err error
		data, err = io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		uploadedETag = fmt.Sprintf("\"%x\"", sha256.Sum256(data))
	}
	b.mu.Lock()
	b.counts[r.Method]++
	current, exists := b.objects[r.URL.Path]
	etag := b.etags[r.URL.Path]
	lose := false
	switch r.Method {
	case http.MethodPut:
		b.objects[r.URL.Path] = data
		b.etags[r.URL.Path] = uploadedETag
		if b.LoseFirstResponse && !b.failed && strings.HasSuffix(r.URL.Path, "/00000000000000000001") {
			lose, b.failed = true, true
		}
	case http.MethodDelete:
		delete(b.objects, r.URL.Path)
		delete(b.etags, r.URL.Path)
	}
	b.mu.Unlock()
	if lose {
		// The receiver can consume and ACK the committed packet before the
		// uploader discovers its failed response and retries the same PUT.
		time.Sleep(100 * time.Millisecond)
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case http.MethodPut, http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	case http.MethodGet, http.MethodHead:
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			b.mu.Lock()
			b.counts["304"]++
			b.mu.Unlock()
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if r.Method == http.MethodGet {
			_, _ = w.Write(current)
		}
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (b *Bucket) Snapshot() map[string][]byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	copy := make(map[string][]byte, len(b.objects))
	for k, v := range b.objects {
		copy[k] = append([]byte(nil), v...)
	}
	return copy
}

func (b *Bucket) Set(key string, data []byte) {
	etag := fmt.Sprintf("\"%x\"", sha256.Sum256(data))
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects[key] = append([]byte(nil), data...)
	b.etags[key] = etag
}

func (b *Bucket) Counts() map[string]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	copy := make(map[string]int, len(b.counts))
	for k, v := range b.counts {
		copy[k] = v
	}
	return copy
}
