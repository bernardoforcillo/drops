package gocloud_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bernardoforcillo/drops/adapters/gocloud"
	"github.com/bernardoforcillo/drops/events"
	"github.com/bernardoforcillo/drops/storage"
	"github.com/bernardoforcillo/drops/storage/storagetest"
	"gocloud.dev/blob/memblob"
	"gocloud.dev/pubsub/mempubsub"
)

func TestBucket(t *testing.T) {
	b := memblob.OpenBucket(nil)
	defer b.Close()
	s := gocloud.Store{Bucket: b}
	storagetest.Check(t, s)
	if _, err := s.SignedURL(context.Background(), "file", time.Minute); !errors.Is(err, storage.ErrUnsupported) {
		t.Fatal(err)
	}
}

func TestPubSub(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	topic := mempubsub.NewTopic()
	defer topic.Shutdown(ctx)
	sub := mempubsub.NewSubscription(topic, time.Second)
	defer sub.Shutdown(ctx)
	m, err := events.Topic[int]("count").Publish(ctx, gocloud.Publisher{Topic: topic}, 42)
	if err != nil {
		t.Fatal(err)
	}
	fail := errors.New("busy")
	var received events.Message
	dest := events.PublishFunc(func(_ context.Context, msg events.Message) error {
		if received.ID == "" {
			received = msg
			return fail
		}
		if msg.ID != m.ID || msg.ID != received.ID || string(msg.Data) != "42" {
			t.Errorf("different message: %+v", msg)
		}
		return nil
	})
	if err := gocloud.Receive(ctx, sub, dest); !errors.Is(err, fail) {
		t.Fatal(err)
	}
	if err := gocloud.Receive(ctx, sub, dest); err != nil {
		t.Fatal(err)
	}
}
