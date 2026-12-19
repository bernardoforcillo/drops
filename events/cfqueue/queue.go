// Package cfqueue connects Drops events to Cloudflare Queues.
package cfqueue

import (
	"context"

	"github.com/bernardoforcillo/drops/cloudflare/queues"
	"github.com/bernardoforcillo/drops/events"
)

type Publisher struct{ Queue *queues.Queue }

func (p Publisher) Publish(ctx context.Context, m events.Message) error {
	if err := m.Validate(); err != nil {
		return err
	}
	return p.Queue.Publish(ctx, queues.JSON(m))
}

// Forward is a handler for Queue.Consume. Errors trigger its retry policy.
func Forward(dest events.Publisher) queues.Handler {
	return func(ctx context.Context, msg queues.PulledMessage) error {
		var m events.Message
		if err := msg.Decode(&m); err != nil {
			return err
		}
		if err := m.Validate(); err != nil {
			return err
		}
		return dest.Publish(ctx, m)
	}
}
