package tunnel

import (
	"context"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

type deadline struct {
	mu      sync.Mutex
	at      time.Time
	changed chan struct{}
}

func (d *deadline) set(at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.changed != nil {
		close(d.changed)
	}
	d.at, d.changed = at, make(chan struct{})
}

func (d *deadline) snapshot() (time.Time, <-chan struct{}) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.changed == nil {
		d.changed = make(chan struct{})
	}
	return d.at, d.changed
}

func deadlineTimer(at time.Time) (<-chan time.Time, func()) {
	if at.IsZero() {
		return nil, func() {}
	}
	t := time.NewTimer(time.Until(at))
	return t.C, func() { t.Stop() }
}

type stream struct {
	peer                *Peer
	id                  uint32
	target              string
	input               chan frame
	ready               chan struct{}
	done                chan struct{}
	readMu, writeMu     sync.Mutex
	mu                  sync.Mutex
	err                 error
	localFIN, remoteFIN bool
	readEOF             bool   // guarded by readMu
	left                []byte // guarded by readMu
	rd, wd              deadline
}

func newStream(p *Peer, id uint32, target string) *stream {
	return &stream{peer: p, id: id, target: target, input: make(chan frame, 32), ready: make(chan struct{}), done: make(chan struct{})}
}

func (s *stream) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	return net.ErrClosed
}

func (s *stream) abort(err error) {
	s.mu.Lock()
	if s.err == nil {
		s.err = err
		close(s.done)
	}
	s.mu.Unlock()
	s.peer.remove(s)
}

func (s *stream) Read(dst []byte) (int, error) {
	s.readMu.Lock()
	defer s.readMu.Unlock()
	if len(dst) == 0 {
		return 0, nil
	}
	for len(s.left) == 0 {
		if s.readEOF {
			return 0, io.EOF
		}
		at, changed := s.rd.snapshot()
		if !at.IsZero() && !time.Now().Before(at) {
			return 0, os.ErrDeadlineExceeded
		}
		timeout, stop := deadlineTimer(at)
		var f frame
		select {
		case f = <-s.input:
		case <-s.done:
			stop()
			return 0, s.failure()
		case <-s.peer.ctx.Done():
			stop()
			return 0, context.Cause(s.peer.ctx)
		case <-changed:
			stop()
			continue
		case <-timeout:
			stop()
			return 0, os.ErrDeadlineExceeded
		}
		stop()
		if f.kind == frameFIN {
			s.readEOF = true
			return 0, io.EOF
		}
		s.left = f.data
	}
	n := copy(dst, s.left)
	s.left = s.left[n:]
	if len(s.left) == 0 {
		s.left = nil
	}
	return n, nil
}

func (s *stream) send(f frame) error {
	for {
		at, changed := s.wd.snapshot()
		if !at.IsZero() && !time.Now().Before(at) {
			return os.ErrDeadlineExceeded
		}
		timeout, stop := deadlineTimer(at)
		select {
		case s.peer.out <- f:
			stop()
			return nil
		case <-s.done:
			stop()
			return s.failure()
		case <-s.peer.ctx.Done():
			stop()
			return context.Cause(s.peer.ctx)
		case <-changed:
			stop()
		case <-timeout:
			stop()
			return os.ErrDeadlineExceeded
		}
	}
}

func (s *stream) Write(data []byte) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	closed := s.localFIN || s.err != nil
	s.mu.Unlock()
	if closed {
		return 0, s.failure()
	}
	total := 0
	for len(data) > 0 {
		n := len(data)
		if n > maxFrame {
			n = maxFrame
		}
		if err := s.send(frame{kind: frameData, id: s.id, data: append([]byte(nil), data[:n]...)}); err != nil {
			return total, err
		}
		total += n
		data = data[n:]
	}
	return total, nil
}

func (s *stream) CloseWrite() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	if s.localFIN || s.err != nil {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	err := s.send(frame{kind: frameFIN, id: s.id})
	s.mu.Lock()
	if err == nil {
		s.localFIN = true
	}
	both := s.localFIN && s.remoteFIN
	s.mu.Unlock()
	if both {
		s.peer.remove(s)
	}
	return err
}

func (s *stream) Close() error {
	s.mu.Lock()
	already := s.err != nil
	graceful := s.localFIN && s.remoteFIN
	s.mu.Unlock()
	if !already {
		s.abort(net.ErrClosed)
		if !graceful {
			// Closing a connection must not wait for a full transport queue.
			go func() { _ = s.peer.send(frame{kind: frameReset, id: s.id}) }()
		}
	}
	return nil
}

type address string

func (a address) Network() string                    { return "tcp" }
func (a address) String() string                     { return string(a) }
func (s *stream) LocalAddr() net.Addr                { return address("oss-tunnel") }
func (s *stream) RemoteAddr() net.Addr               { return address(s.target) }
func (s *stream) SetReadDeadline(t time.Time) error  { s.rd.set(t); return nil }
func (s *stream) SetWriteDeadline(t time.Time) error { s.wd.set(t); return nil }
func (s *stream) SetDeadline(t time.Time) error      { s.rd.set(t); s.wd.set(t); return nil }

var _ net.Conn = (*stream)(nil)
