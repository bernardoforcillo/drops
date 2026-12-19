package pg_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/pg"
)

type optionDriver struct {
	flakyDriver
	seen []sql.TxOptions
}

func (d *optionDriver) BeginTx(ctx context.Context, o sql.TxOptions) (drops.Tx, error) {
	d.seen = append(d.seen, o)
	return d.Begin(ctx)
}

func TestInTxWithRepeatsOptionsButNotAfterCommit(t *testing.T) {
	d := &optionDriver{}
	db := pg.New(d).WithRetry(pg.RetryPolicy{MaxAttempts: 2, Errors: []error{pg.ErrSerializationFailure}})
	calls, after := 0, 0
	opts := drops.TxOptions{Isolation: sql.LevelSerializable, ReadOnly: true, AfterCommit: func() {
		if d.commits.Load() != 1 {
			t.Error("early callback")
		}
		after++
	}}
	err := db.InTxWith(context.Background(), opts, func(tx *pg.DB) error {
		calls++
		if calls == 1 {
			return pg.ErrSerializationFailure
		}
		return nil
	})
	if err != nil || calls != 2 || after != 1 || len(d.seen) != 2 || d.rollbacks.Load() != 1 {
		t.Fatal(err, calls, after, d.seen)
	}
	for _, o := range d.seen {
		if o.Isolation != sql.LevelSerializable || !o.ReadOnly {
			t.Fatal(o)
		}
	}
}

func TestTxOptionsThroughWrappers(t *testing.T) {
	d := &optionDriver{}
	reg := pg.NewStatementRegistry()
	primary := reg.Wrap(pg.RetryCachedPlans(d))
	shards := pg.NewSharded([]drops.Driver{pg.NewReplicated(primary)}, func(any) int { return 0 })
	ctx := pg.WithShardKey(context.Background(), "tenant")
	err := pg.New(shards).InTxWith(ctx, drops.TxOptions{ReadOnly: true}, func(*pg.DB) error { return nil })
	if err != nil || len(d.seen) != 1 || !d.seen[0].ReadOnly || d.commits.Load() != 1 {
		t.Fatal(err, d.seen)
	}
}
