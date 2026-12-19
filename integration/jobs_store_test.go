package integration_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/bernardoforcillo/drops/integration"
	"github.com/bernardoforcillo/drops/jobs"
	"github.com/bernardoforcillo/drops/jobs/jobstest"
	"github.com/bernardoforcillo/drops/stdlib"
)

func TestPortableQueue(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		checkQueue(t, jobs.SQL{Driver: stdlib.New(db), Queue: "test"})
	})
	t.Run("postgres", func(t *testing.T) {
		checkQueue(t, jobs.SQL{Driver: openPG(t).Driver(), Queue: integration.UniqueName(t, "portable")})
	})
}

func checkQueue(t *testing.T, store jobs.SQL) {
	t.Helper()
	if err := store.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	jobstest.Check(t, store)

	// A rolled-back business transaction must not publish work.
	ctx := context.Background()
	tx, err := store.Driver.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	producer := jobs.Queue{Store: jobs.SQL{Driver: tx, Queue: store.Queue}}
	id, err := producer.Enqueue(ctx, "rollback", 123, jobs.Options{})
	rollbackErr := tx.Rollback(ctx)
	if err != nil || rollbackErr != nil {
		t.Fatal(err, rollbackErr)
	}
	if _, err := store.Load(ctx, id); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatalf("rolled-back job visible: %v", err)
	}
}
