// Package events delivers typed JSON messages locally or through a Publisher.
package events

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Message preserves the same ID across transport retries. Handlers should
// deduplicate external effects by subscriber name and message ID.
type Message struct {
	ID    string          `json:"id"`
	Topic string          `json:"topic"`
	Time  time.Time       `json:"time"`
	Data  json.RawMessage `json:"data"`
}

var (
	ErrInvalid      = errors.New("events: invalid message")
	ErrNoSubscriber = errors.New("events: no subscriber")
)

func (m Message) Validate() error {
	if strings.TrimSpace(m.ID) == "" || strings.TrimSpace(m.Topic) == "" || !json.Valid(m.Data) {
		return ErrInvalid
	}
	return nil
}

// Publisher accepts the entire envelope, including its original ID.
type Publisher interface {
	Publish(context.Context, Message) error
}
type PublishFunc func(context.Context, Message) error

func (f PublishFunc) Publish(ctx context.Context, m Message) error { return f(ctx, m) }

// Topic binds a stable wire name to a Go payload.
type Topic[T any] string

func (t Topic[T]) New(value T) (Message, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return Message{}, err
	}
	var id [16]byte
	if _, err = rand.Read(id[:]); err != nil {
		return Message{}, err
	}
	m := Message{ID: hex.EncodeToString(id[:]), Topic: string(t), Time: time.Now().UTC(), Data: body}
	return m, m.Validate()
}

// Publish returns the generated envelope even on delivery failure. Retry
// with p.Publish(ctx,m) to keep the original ID.
func (t Topic[T]) Publish(ctx context.Context, p Publisher, value T) (Message, error) {
	m, err := t.New(value)
	if err != nil {
		return Message{}, err
	}
	return m, p.Publish(ctx, m)
}

type listener struct {
	name string
	fn   PublishFunc
}

// Bus is a synchronous in-process publisher. The zero value is usable.
// Different publishers may invoke a handler concurrently.
type Bus struct {
	mu        sync.RWMutex
	listeners map[string][]*listener
}

// Subscribe registers a named handler. The returned function removes it
// from future snapshots and can safely be called from inside a handler.
func (t Topic[T]) Subscribe(b *Bus, name string, fn func(context.Context, string, T) error) (func(), error) {
	if b == nil || strings.TrimSpace(string(t)) == "" || strings.TrimSpace(name) == "" || fn == nil {
		return nil, errors.New("events: invalid subscription")
	}
	key := string(t)
	l := &listener{name: name, fn: func(ctx context.Context, m Message) error {
		var v T
		if err := json.Unmarshal(m.Data, &v); err != nil {
			return err
		}
		return fn(ctx, m.ID, v)
	}}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.listeners == nil {
		b.listeners = make(map[string][]*listener)
	}
	for _, other := range b.listeners[key] {
		if other.name == name {
			return nil, fmt.Errorf("events: duplicate subscription %q on %q", name, key)
		}
	}
	b.listeners[key] = append(b.listeners[key], l)
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		list := b.listeners[key]
		for i, item := range list {
			if item == l {
				copy(list[i:], list[i+1:])
				list[len(list)-1] = nil
				if len(list) == 1 {
					delete(b.listeners, key)
				} else {
					b.listeners[key] = list[:len(list)-1]
				}
				break
			}
		}
	}, nil
}

// Publish calls all subscribers in registration order and joins their
// errors. An unhandled topic returns ErrNoSubscriber to prevent silent loss.
func (b *Bus) Publish(ctx context.Context, m Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.Validate(); err != nil {
		return err
	}
	b.mu.RLock()
	list := append([]*listener(nil), b.listeners[m.Topic]...)
	b.mu.RUnlock()
	if len(list) == 0 {
		return fmt.Errorf("%w: %q", ErrNoSubscriber, m.Topic)
	}
	var errs []error
	for _, l := range list {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := l.fn(ctx, m); err != nil {
			errs = append(errs, fmt.Errorf("%s/%s: %w", m.Topic, l.name, err))
		}
	}
	return errors.Join(errs...)
}
