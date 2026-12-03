package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"osstunnel/internal/objectstore"
)

const maxStreams = 128

type Peer struct {
	ctx     context.Context
	cancel  context.CancelCauseFunc
	server  bool
	out     chan frame
	mu      sync.Mutex
	streams map[uint32]*stream
	next    uint32
	wg      sync.WaitGroup
}

func NewPeer(ctx context.Context, server bool) *Peer {
	ctx, cancel := context.WithCancelCause(ctx)
	return &Peer{ctx: ctx, cancel: cancel, server: server, out: make(chan frame, 128), streams: make(map[uint32]*stream)}
}

func (p *Peer) Run(s *objectstore.Store, root string, cfg Config) error {
	err := cfg.Validate()
	if err == nil {
		err = runLink(p.ctx, s, root, p.server, cfg, p.out, p.apply)
	}
	p.Close(err)
	p.wg.Wait()
	return err
}

func (p *Peer) Close(err error) {
	if err == nil {
		err = net.ErrClosed
	}
	p.cancel(err)
	p.mu.Lock()
	streams := make([]*stream, 0, len(p.streams))
	for _, s := range p.streams {
		streams = append(streams, s)
	}
	p.mu.Unlock()
	for _, s := range streams {
		s.abort(err)
	}
}

func (p *Peer) remove(s *stream) {
	p.mu.Lock()
	if p.streams[s.id] == s {
		delete(p.streams, s.id)
	}
	p.mu.Unlock()
}

func (p *Peer) send(f frame) error {
	select {
	case p.out <- f:
		return nil
	case <-p.ctx.Done():
		return context.Cause(p.ctx)
	}
}

func validTarget(target string) bool {
	host, port, err := net.SplitHostPort(target)
	n, portErr := strconv.Atoi(port)
	return err == nil && host != "" && portErr == nil && n >= 1 && n <= 65535 && len(target) <= 512 && !strings.ContainsAny(host, "\r\n\x00 /?#@")
}

func (p *Peer) Open(ctx context.Context, network, target string) (net.Conn, error) {
	if p.server || network != "tcp" || !validTarget(target) {
		return nil, errors.New("only TCP host:port targets are supported")
	}
	p.mu.Lock()
	if len(p.streams) >= maxStreams || p.next >= ^uint32(0)-2 {
		p.mu.Unlock()
		return nil, errors.New("too many tunnel connections")
	}
	p.next += 2
	s := newStream(p, p.next, target)
	p.streams[s.id] = s
	p.mu.Unlock()
	select {
	case p.out <- frame{kind: frameOpen, id: s.id, data: []byte(target)}:
	case <-ctx.Done():
		s.abort(ctx.Err())
		return nil, ctx.Err()
	case <-p.ctx.Done():
		s.abort(context.Cause(p.ctx))
		return nil, context.Cause(p.ctx)
	}
	select {
	case <-s.ready:
		return s, nil
	case <-s.done:
		return nil, s.failure()
	case <-ctx.Done():
		s.Close()
		return nil, ctx.Err()
	case <-p.ctx.Done():
		s.Close()
		return nil, context.Cause(p.ctx)
	}
}

func (p *Peer) apply(ctx context.Context, f frame) error {
	if f.kind == framePing {
		return nil
	}
	p.mu.Lock()
	s := p.streams[f.id]
	if f.kind == frameOpen {
		if !p.server || s != nil || !validTarget(string(f.data)) {
			p.mu.Unlock()
			return errors.New("invalid TCP open frame")
		}
		if len(p.streams) >= maxStreams {
			p.mu.Unlock()
			select {
			case p.out <- frame{kind: frameError, id: f.id, data: []byte("too many connections")}:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		s = newStream(p, f.id, string(f.data))
		p.streams[f.id] = s
		p.wg.Add(1)
		p.mu.Unlock()
		go p.dial(s)
		return nil
	}
	p.mu.Unlock()
	if s == nil { // Late data/reset for a locally closed stream is harmless.
		return nil
	}
	switch f.kind {
	case frameReady:
		if p.server {
			return errors.New("unexpected ready frame")
		}
		select {
		case <-s.ready:
			return errors.New("duplicate ready frame")
		default:
			close(s.ready)
		}
	case frameError:
		s.abort(fmt.Errorf("remote dial failed: %s", f.data))
	case frameReset:
		s.abort(net.ErrClosed)
	case frameData, frameFIN:
		s.mu.Lock()
		if s.remoteFIN {
			s.mu.Unlock()
			return errors.New("data after FIN")
		}
		if f.kind == frameFIN {
			s.remoteFIN = true
		}
		both := s.remoteFIN && s.localFIN
		s.mu.Unlock()
		// Do not retain an entire batch for one small, buffered stream frame.
		f.data = append([]byte(nil), f.data...)
		select {
		case s.input <- f:
		case <-s.done:
		case <-ctx.Done():
			return ctx.Err()
		}
		if both {
			p.remove(s)
		}
	}
	return nil
}

func (p *Peer) dial(s *stream) {
	defer p.wg.Done()
	ctx, cancel := context.WithTimeout(p.ctx, 10*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", s.target)
	if err != nil {
		_ = p.send(frame{kind: frameError, id: s.id, data: []byte("TCP connection failed")})
		s.abort(err)
		return
	}
	defer conn.Close()
	defer s.Close()
	if err := p.send(frame{kind: frameReady, id: s.id}); err != nil {
		return
	}
	relay(p.ctx, s, conn, conn)
}

// Preserve TCP half-closes: an upload EOF must not discard its response.
func relay(ctx context.Context, a net.Conn, b net.Conn, input io.Reader) {
	result := make(chan error, 2)
	copyOne := func(dst net.Conn, src io.Reader) {
		_, err := io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok && err == nil {
			err = cw.CloseWrite()
		}
		result <- err
	}
	go copyOne(a, input)
	go copyOne(b, a)
	for n := 0; n < 2; n++ {
		select {
		case err := <-result:
			if err != nil {
				a.Close()
				b.Close()
			}
		case <-ctx.Done():
			a.Close()
			b.Close()
			for ; n < 2; n++ {
				<-result
			}
			return
		}
	}
}
