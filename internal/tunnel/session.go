package tunnel

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"osstunnel/internal/objectstore"
)

type hello struct {
	Version   int    `json:"version"`
	Session   string `json:"session"`
	Created   int64  `json:"created"`
	Parallel  int    `json:"parallel"`
	BatchSize int    `json:"batch_size"`
}

func randomID() (string, error) {
	b := make([]byte, 16)
	_, err := rand.Read(b)
	return hex.EncodeToString(b), err
}

func Handshake(ctx context.Context, s *objectstore.Store, namespace string, cfg Config) (string, error) {
	if err := cfg.Validate(); err != nil {
		return "", err
	}
	id, err := randomID()
	if err != nil {
		return "", err
	}
	h := hello{Version: 1, Session: id, Created: time.Now().Unix(), Parallel: cfg.Parallel, BatchSize: cfg.BatchSize}
	data, _ := json.Marshal(h)
	root := namespace + "/" + id
	if err := s.Put(ctx, namespace+"/hello", data); err != nil {
		return "", err
	}
	for {
		data, _, changed, err := readControl(ctx, s, root+"/ready", "")
		if err == nil && changed {
			var ready hello
			if json.Unmarshal(data, &ready) != nil || ready != h {
				return "", errors.New("invalid session acknowledgement")
			}
			if err := s.Delete(ctx, namespace+"/hello"); err != nil {
				return "", err
			}
			if err := s.Delete(ctx, root+"/ready"); err != nil {
				return "", err
			}
			return root, nil
		}
		if !errors.Is(err, objectstore.ErrNotFound) {
			return "", err
		}
		if err := objectstore.Pause(ctx, 100*time.Millisecond); err != nil {
			return "", err
		}
	}
}

// Accept handles one client per namespace. Parallel and batch size are chosen
// by the client, ensuring the sequence window agrees at both ends.
func Accept(ctx context.Context, s *objectstore.Store, namespace, previous string, cfg Config) (root string, accepted Config, err error) {
	lastETag := ""
	for {
		data, fetchedETag, changed, err := readControl(ctx, s, namespace+"/hello", lastETag)
		if err == nil && changed {
			var h hello
			if json.Unmarshal(data, &h) != nil || h.Version != 1 {
				return "", cfg, errors.New("invalid handshake")
			}
			id, decodeErr := hex.DecodeString(h.Session)
			age := time.Since(time.Unix(h.Created, 0))
			if decodeErr != nil || len(id) != 16 || hex.EncodeToString(id) != h.Session {
				return "", cfg, errors.New("invalid session ID")
			}
			root = namespace + "/" + h.Session
			// A future timestamp can become valid with time; do not cache it.
			if age >= -30*time.Second {
				lastETag = fetchedETag
			}
			if root != previous && age >= -30*time.Second && age < 2*time.Minute {
				cfg.Parallel, cfg.BatchSize = h.Parallel, h.BatchSize
				if err := cfg.Validate(); err != nil {
					return "", cfg, err
				}
				if err := s.Put(ctx, root+"/ready", data); err != nil {
					return "", cfg, err
				}
				return root, cfg, nil
			}
		} else if err != nil && !errors.Is(err, objectstore.ErrNotFound) {
			return "", cfg, err
		}
		if errors.Is(err, objectstore.ErrNotFound) {
			lastETag = ""
		}
		if err := objectstore.Pause(ctx, 250*time.Millisecond); err != nil {
			return "", cfg, err
		}
	}
}

// Control objects change rarely. HEAD suppresses repeated bodies and 404 XML;
// after a change, cache the GET's ETag, not the potentially obsolete HEAD's.
func readControl(ctx context.Context, s *objectstore.Store, key, lastETag string) ([]byte, string, bool, error) {
	etag, err := s.Head(ctx, key)
	if err != nil {
		return nil, "", false, err
	}
	if etag != "" && etag == lastETag {
		return nil, etag, false, nil
	}
	return s.GetIfChanged(ctx, key, "")
}

func Check(ctx context.Context, s *objectstore.Store, namespace string) error {
	id, err := randomID()
	if err != nil {
		return err
	}
	key := namespace + "/" + id + "/check"
	payload := []byte("osstunnel anonymous encrypted storage check")
	if err := s.Put(ctx, key, payload); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = s.Delete(cleanup, key)
	}()
	if exists, err := s.Exists(ctx, key); err != nil || !exists {
		if err == nil {
			err = errors.New("HEAD did not find uploaded object")
		}
		return err
	}
	data, etag, _, err := s.GetIfChanged(ctx, key, "")
	if err != nil {
		return err
	}
	if string(data) != string(payload) {
		return errors.New("GET data did not match PUT")
	}
	if etag != "" {
		data, _, changed, err := s.GetIfChanged(ctx, key, etag)
		if err != nil {
			return err
		}
		if changed && string(data) != string(payload) {
			return errors.New("conditional GET data did not match PUT")
		}
	}
	if err := s.Delete(ctx, key); err != nil {
		return err
	}
	if exists, err := s.Exists(ctx, key); err != nil || exists {
		if err == nil {
			err = errors.New("DELETE did not remove object")
		}
		return err
	}
	return nil
}

// Data objects are removed during transfer. Session metadata is best-effort
// cleanup; a bucket lifecycle rule can expire objects left by a hard crash.
func Cleanup(s *objectstore.Store, root string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = s.Delete(ctx, root+"/up/ack")
	_ = s.Delete(ctx, root+"/down/ack")
}
