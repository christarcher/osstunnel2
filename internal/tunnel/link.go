package tunnel

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"osstunnel/internal/objectstore"
)

type Config struct {
	Parallel    int
	BatchSize   int
	Flush       time.Duration
	Poll        time.Duration
	PeerTimeout time.Duration
}

func DefaultConfig() Config {
	return Config{Parallel: 4, BatchSize: 256 << 10, Flush: 10 * time.Millisecond, Poll: 20 * time.Millisecond, PeerTimeout: 60 * time.Second}
}

func (c Config) Validate() error {
	if c.Parallel < 1 || c.Parallel > 32 || c.BatchSize < maxFrame+frameHeader+4 || c.BatchSize > 4<<20 {
		return errors.New("parallel must be 1..32; batch-size must be 32781..4194304")
	}
	if c.Flush <= 0 || c.Flush > time.Second || c.Poll < time.Millisecond || c.Poll > time.Second || c.PeerTimeout < 15*time.Second {
		return errors.New("flush must be (0,1s], poll 1ms..1s, peer-timeout at least 15s")
	}
	return nil
}

type batch struct {
	seq  uint64
	data []byte
}

type received struct {
	data []byte
	done chan struct{}
}

// A bounded window is held until an encrypted cumulative ACK confirms delivery.
// Only the sender deletes packets, after its PUT retries have finished. This
// avoids resurrecting a consumed packet when a PUT response is lost.
func runLink(ctx context.Context, s *objectstore.Store, root string, server bool, cfg Config, out <-chan frame, apply func(context.Context, frame) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	up, down := root+"/up", root+"/down"
	if server {
		up, down = down, up
	}
	var wg sync.WaitGroup
	errorsOut := make(chan error, 1)
	launch := func(fn func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fn(); err != nil && ctx.Err() == nil {
				select {
				case errorsOut <- err:
				default:
				}
				cancel()
			}
		}()
	}
	jobs := make(chan batch)
	var acknowledged atomic.Uint64
	var pending atomic.Int64
	launch(func() error { return collect(ctx, out, jobs, cfg) })
	launch(func() error {
		wait := cfg.Poll
		etag := ""
		for {
			data, nextETag, changed, err := s.GetIfChanged(ctx, up+"/ack", etag)
			if err != nil && !errors.Is(err, objectstore.ErrNotFound) {
				return err
			}
			if err == nil && changed {
				etag = nextETag
				if len(data) != 8 {
					return errors.New("invalid acknowledgement")
				}
				seq := binary.BigEndian.Uint64(data)
				if seq > acknowledged.Load() {
					acknowledged.Store(seq)
					wait = cfg.Poll
				} else {
					wait = backoff(wait)
				}
			} else {
				if errors.Is(err, objectstore.ErrNotFound) {
					etag = ""
				}
				wait = backoff(wait)
			}
			if pending.Load() > 0 {
				wait = cfg.Poll
			}
			if err := objectstore.Pause(ctx, wait); err != nil {
				return err
			}
		}
	})
	for i := 0; i < cfg.Parallel; i++ {
		launch(func() error {
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case b := <-jobs:
					pending.Add(1)
					key := sequenceKey(up, b.seq)
					if err := s.Put(ctx, key, b.data); err != nil {
						return err
					}
					for acknowledged.Load() < b.seq {
						if err := objectstore.Pause(ctx, cfg.Poll); err != nil {
							return err
						}
					}
					if err := s.Delete(ctx, key); err != nil {
						return err
					}
					pending.Add(-1)
				}
			}
		})
	}
	var lastRead atomic.Int64
	lastRead.Store(time.Now().UnixNano())
	slots := make([]chan received, cfg.Parallel)
	for i := range slots {
		slots[i] = make(chan received)
		slot, first := slots[i], uint64(i+1)
		launch(func() error {
			for seq := first; ; seq += uint64(cfg.Parallel) {
				key := sequenceKey(down, seq)
				wait := cfg.Poll
				var data []byte
				for {
					var err error
					data, err = s.Get(ctx, key)
					if err == nil {
						lastRead.Store(time.Now().UnixNano())
						break
					}
					if !errors.Is(err, objectstore.ErrNotFound) {
						return err
					}
					if time.Since(time.Unix(0, lastRead.Load())) < time.Second {
						wait = cfg.Poll
					}
					if err := objectstore.Pause(ctx, wait); err != nil {
						return err
					}
					wait = backoff(wait)
				}
				r := received{data: data, done: make(chan struct{})}
				select {
				case slot <- r:
				case <-ctx.Done():
					return ctx.Err()
				}
				select {
				case <-r.done:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		})
	}
	var consumed atomic.Uint64
	ackNotify := make(chan struct{}, 1)
	launch(func() error {
		published := uint64(0)
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ackNotify:
				for {
					seq := consumed.Load()
					if seq == published {
						break
					}
					if err := s.Put(ctx, down+"/ack", binary.BigEndian.AppendUint64(nil, seq)); err != nil {
						return err
					}
					published = seq
					if consumed.Load() == seq {
						break
					}
				}
			}
		}
	})
	launch(func() error {
		for seq := uint64(1); ; seq++ {
			select {
			case r := <-slots[(seq-1)%uint64(cfg.Parallel)]:
				if len(r.data) > cfg.BatchSize {
					return errors.New("batch exceeds negotiated size")
				}
				if err := decodeBatch(r.data, func(f frame) error { return apply(ctx, f) }); err != nil {
					return err
				}
				consumed.Store(seq)
				select {
				case ackNotify <- struct{}{}:
				default:
				}
				close(r.done)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	})
	launch(func() error {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
				if time.Since(time.Unix(0, lastRead.Load())) > cfg.PeerTimeout {
					return errors.New("peer timed out")
				}
			}
		}
	})
	<-ctx.Done()
	wg.Wait()
	select {
	case err := <-errorsOut:
		return err
	default:
		return ctx.Err()
	}
}

func sequenceKey(root string, seq uint64) string { return fmt.Sprintf("%s/%020d", root, seq) }

func backoff(d time.Duration) time.Duration {
	if d >= 250*time.Millisecond {
		return d
	}
	d *= 2
	if d > 250*time.Millisecond {
		d = 250 * time.Millisecond
	}
	return d
}

func collect(ctx context.Context, out <-chan frame, jobs chan<- batch, cfg Config) error {
	seq := uint64(1)
	buf := []byte("OST1")
	timer := time.NewTimer(cfg.Flush)
	defer timer.Stop()
	heartbeat := time.NewTicker(3 * time.Second)
	defer heartbeat.Stop()
	flush := func() error {
		if len(buf) == 4 {
			return nil
		}
		select {
		case jobs <- batch{seq: seq, data: buf}:
			seq++
			buf = []byte("OST1")
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case f := <-out:
			if len(buf)+frameHeader+len(f.data) > cfg.BatchSize {
				if err := flush(); err != nil {
					return err
				}
			}
			buf = appendFrame(buf, f)
			if len(buf) >= cfg.BatchSize || f.kind == frameOpen || f.kind == frameReady || f.kind == frameError {
				if err := flush(); err != nil {
					return err
				}
			}
		case <-timer.C:
			if err := flush(); err != nil {
				return err
			}
			timer.Reset(cfg.Flush)
		case <-heartbeat.C:
			if len(buf) == 4 {
				buf = appendFrame(buf, frame{kind: framePing})
			}
			if err := flush(); err != nil {
				return err
			}
		}
	}
}
