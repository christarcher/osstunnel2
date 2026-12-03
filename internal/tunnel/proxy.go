package tunnel

import (
	"context"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"time"
)

func NewProxy(p *Peer) (http.Handler, func()) {
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			return p.Open(ctx, network, addr)
		},
		MaxIdleConns: 128, MaxIdleConnsPerHost: 16,
		IdleConnTimeout: 60 * time.Second, DisableCompression: true,
		ResponseHeaderTimeout: 60 * time.Second,
	}
	reverse := &httputil.ReverseProxy{
		Director: func(r *http.Request) {
			r.Header.Del("Proxy-Authorization")
			r.Header.Del("Proxy-Connection")
			// Avoid adding the local client's address to forwarded requests.
			r.Header["X-Forwarded-For"] = nil
		},
		Transport:     transport,
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, "upstream connection failed", http.StatusBadGateway)
		},
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			if r.URL.Scheme != "http" || r.URL.Host == "" || r.URL.User != nil {
				http.Error(w, "use an absolute http:// URL or CONNECT host:port", http.StatusBadRequest)
				return
			}
			reverse.ServeHTTP(w, r)
			return
		}
		target := r.Host
		if strings.ContainsAny(target, "/?#@") || !validTarget(target) {
			http.Error(w, "CONNECT requires host:port", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		conn, err := p.Open(ctx, "tcp", target)
		cancel()
		if err != nil {
			http.Error(w, "upstream connection failed", http.StatusBadGateway)
			return
		}
		defer conn.Close()
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "HTTP/1.1 required", http.StatusInternalServerError)
			return
		}
		local, buffered, err := hijacker.Hijack()
		if err != nil {
			return
		}
		defer local.Close()
		if _, err := buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		if err := buffered.Flush(); err != nil {
			return
		}
		// buffered.Reader includes any TLS bytes sent alongside CONNECT.
		relay(p.ctx, conn, local, buffered.Reader)
	})
	return handler, transport.CloseIdleConnections
}
