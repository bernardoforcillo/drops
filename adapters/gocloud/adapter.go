// Package gocloud connects Drops to caller-owned Go Cloud buckets,
// topics and subscriptions. Import only the provider drivers you use.
package gocloud

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/bernardoforcillo/drops/events"
	"github.com/bernardoforcillo/drops/storage"
	"gocloud.dev/blob"
	"gocloud.dev/gcerrors"
	"gocloud.dev/pubsub"
)

// Store streams through a Go Cloud bucket. The caller owns bucket.Close.
type Store struct{ Bucket *blob.Bucket }

func (s Store) Put(ctx context.Context, key string, src io.Reader, opt storage.Options) error {
	r, typ, err := storage.Prepare(ctx, key, src, opt)
	if err != nil {
		return err
	}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	w, err := s.Bucket.NewWriter(run, key, &blob.WriterOptions{ContentType: typ})
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, r); err != nil {
		cancel()
		_ = w.Close()
		return err
	}
	return w.Close()
}

func (s Store) Get(ctx context.Context, key string) (storage.Object, error) {
	if err := storage.CheckKey(key); err != nil {
		return storage.Object{}, err
	}
	r, err := s.Bucket.NewReader(ctx, key, nil)
	if gcerrors.Code(err) == gcerrors.NotFound {
		return storage.Object{}, storage.ErrNotFound
	}
	if err != nil {
		return storage.Object{}, err
	}
	return storage.Object{ReadCloser: r, Size: r.Size(), ContentType: r.ContentType()}, nil
}

func (s Store) Delete(ctx context.Context, key string) error {
	if err := storage.CheckKey(key); err != nil {
		return err
	}
	err := s.Bucket.Delete(ctx, key)
	if gcerrors.Code(err) == gcerrors.NotFound {
		return nil
	}
	return err
}

// SignedURL issues an expiring GET link when the underlying driver supports it.
func (s Store) SignedURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if err := storage.CheckKey(key); err != nil {
		return "", err
	}
	if ttl <= 0 {
		return "", errors.New("storage: positive expiry required")
	}
	url, err := s.Bucket.SignedURL(ctx, key, &blob.SignedURLOptions{Expiry: ttl, Method: "GET"})
	if gcerrors.Code(err) == gcerrors.Unimplemented {
		return "", storage.ErrUnsupported
	}
	return url, err
}

// Publisher multiplexes logical Drops topics on one broker topic.
type Publisher struct{ Topic *pubsub.Topic }

func (p Publisher) Publish(ctx context.Context, m events.Message) error {
	if err := m.Validate(); err != nil {
		return err
	}
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return p.Topic.Send(ctx, &pubsub.Message{Body: body})
}

// Receive delivers one message. A handler failure requests redelivery when
// the driver supports Nack. Otherwise the message remains unacknowledged
// and the caller should stop this consumer and follow the broker's policy.
func Receive(ctx context.Context, sub *pubsub.Subscription, dest events.Publisher) error {
	msg, err := sub.Receive(ctx)
	if err != nil {
		return err
	}
	var m events.Message
	err = json.Unmarshal(msg.Body, &m)
	if err == nil {
		err = m.Validate()
	}
	if err == nil {
		err = dest.Publish(ctx, m)
	}
	if err != nil {
		if msg.Nackable() {
			msg.Nack()
		}
		return err
	}
	msg.Ack()
	return nil
}
