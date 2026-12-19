package integration_test

import (
	"context"
	"errors"
	"testing"

	"github.com/bernardoforcillo/drops/events"
	"github.com/bernardoforcillo/drops/events/pgoutbox"
	"github.com/bernardoforcillo/drops/integration"
	"github.com/bernardoforcillo/drops/pg"
)

func TestEventOutboxTransaction(t *testing.T) {
	db := openPG(t)
	ctx := context.Background()
	name := integration.UniqueName(t, "event")
	table := pg.NewOutboxTable(name)
	dropPG(t, db, table)
	for _, expr := range pg.CreateTableWithIndexes(table) {
		execPG(t, db, expr)
	}
	ob := pg.NewOutbox(db, name)
	topic := events.Topic[int]("count")
	var sent events.Message
	rollback := errors.New("abort")
	emit := func(cause error) error {
		return db.InTx(ctx, func(tx *pg.DB) error {
			var err error
			sent, err = topic.Publish(ctx, pgoutbox.Publisher{Outbox: ob, Tx: tx}, 42)
			if err != nil {
				return err
			}
			return cause
		})
	}
	if err := emit(rollback); !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	if err := emit(nil); err != nil {
		t.Fatal(err)
	}
	rows, err := ob.Drain(ctx, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("outbox rows: %d %v", len(rows), err)
	}
	var bus events.Bus
	var got string
	_, err = topic.Subscribe(&bus, "check", func(_ context.Context, id string, value int) error {
		if value != 42 {
			t.Fatalf("got %d", value)
		}
		got = id
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := pgoutbox.Forward(&bus)(ctx, rows[0]); err != nil {
		t.Fatal(err)
	}
	if got != sent.ID {
		t.Fatalf("received %q, want %q", got, sent.ID)
	}
}
