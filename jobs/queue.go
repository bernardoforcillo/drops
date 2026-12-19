package jobs

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Queue wraps a Store shared by producers and workers. Configure before use.
type Queue struct {
	Store Store
	Clock func() time.Time // optional, defaults to time.Now
}

// Options controls one submission. A nonempty Key deduplicates by kind
// until the terminal record is explicitly forgotten. The first payload wins.
type Options struct {
	Key         string
	At          time.Time
	Priority    int // 0..9
	MaxAttempts int // zero defaults to 3
}

func (q Queue) now() time.Time {
	if q.Clock != nil {
		return q.Clock()
	}
	return time.Now()
}

func token() (string, error) {
	var buf [16]byte
	_, err := rand.Read(buf[:])
	return hex.EncodeToString(buf[:]), err
}

// Enqueue accepts any JSON-encodable value, even in a producer-only process.
func (q Queue) Enqueue(ctx context.Context, kind string, payload any, opt Options) (string, error) {
	if q.Store == nil || kind == "" || opt.Priority < 0 || opt.Priority > 9 || opt.MaxAttempts < 0 {
		return "", errors.New("jobs: invalid queue, kind, priority or attempt limit")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	if opt.MaxAttempts == 0 {
		opt.MaxAttempts = 3
	}
	if opt.At.IsZero() {
		opt.At = q.now()
	}
	id, err := token()
	if err != nil {
		return "", err
	}
	if opt.Key != "" {
		id = fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%d:%s%s", len(kind), kind, opt.Key))))
	}
	j := Job{ID: id, Kind: kind, Payload: body, Priority: opt.Priority, MaxAttempts: opt.MaxAttempts, State: Pending, Due: opt.At.UnixMilli()}
	err = q.save(ctx, &j)
	if err != nil && !(opt.Key != "" && errors.Is(err, ErrConflict)) {
		return "", err
	}
	return id, nil
}

func (q Queue) save(ctx context.Context, j *Job) error {
	old := j.Revision
	revision, err := token()
	if err != nil {
		return err
	}
	next := *j
	next.Revision = revision
	if err = q.Store.Swap(ctx, old, next); err != nil {
		return err
	}
	j.Revision = revision
	return nil
}

// Retry returns a dead letter to the queue with a fresh attempt budget.
func (q Queue) Retry(ctx context.Context, id string) error {
	j, err := q.Store.Load(ctx, id)
	if err != nil {
		return err
	}
	if j.State != Dead {
		return errors.New("jobs: only dead jobs can be retried")
	}
	j.State, j.Attempts, j.LastError, j.Due = Pending, 0, "", q.now().UnixMilli()
	return q.save(ctx, &j)
}

// Forget removes a terminal record and releases its deduplication key.
func (q Queue) Forget(ctx context.Context, id string) error {
	j, err := q.Store.Load(ctx, id)
	if err != nil {
		return err
	}
	if j.State != Dead && j.State != Done {
		return errors.New("jobs: cannot forget live job")
	}
	return q.Store.Delete(ctx, id, j.Revision)
}
