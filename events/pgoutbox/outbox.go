// Package pgoutbox bridges events and Drops' PostgreSQL transactional outbox.
package pgoutbox

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/bernardoforcillo/drops/events"
	"github.com/bernardoforcillo/drops/pg"
)

// Kind distinguishes event envelopes on a shared outbox.
const Kind = "drops.events.v1"

// Publisher writes into the caller's transaction. Scope it to the InTx callback.
type Publisher struct {
	Outbox *pg.Outbox
	Tx     *pg.DB
}

func (p Publisher) Publish(ctx context.Context, m events.Message) error {
	if p.Tx == nil || p.Outbox == nil {
		return fmt.Errorf("pgoutbox: missing transaction or outbox")
	}
	if err := m.Validate(); err != nil {
		return err
	}
	return p.Outbox.Emit(p.Tx, ctx, Kind, m)
}

// Forward returns a handler for a dedicated OutboxWorker. On a shared
// outbox route by Kind before invoking it. Errors propagate for retry.
func Forward(dest events.Publisher) pg.OutboxHandler {
	return func(ctx context.Context, e pg.OutboxEvent) error {
		if e.Kind != Kind {
			return fmt.Errorf("pgoutbox: unexpected kind %q", e.Kind)
		}
		var m events.Message
		if err := json.Unmarshal(e.Payload, &m); err != nil {
			return err
		}
		if err := m.Validate(); err != nil {
			return err
		}
		return dest.Publish(ctx, m)
	}
}
