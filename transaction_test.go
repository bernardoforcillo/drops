package drops_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/dropstest"
)

func TestTxOptionsNeverDowngrade(t *testing.T) {
	ctx := context.Background()
	d := dropstest.New()
	err := drops.InTxWith(ctx, d, drops.TxOptions{ReadOnly: true}, func(drops.Tx) error { t.Fatal("unexpected transaction"); return nil })
	if !errors.Is(err, drops.ErrTxOptionsUnsupported) || len(d.Statements()) != 0 {
		t.Fatal(err, d.Statements())
	}
	if err := drops.Savepoint(ctx, d, func() error { return nil }); !errors.Is(err, drops.ErrNoTransaction) {
		t.Fatal(err)
	}
	err = drops.InTx(ctx, d, func(tx drops.Tx) error {
		_, err := drops.BeginTx(ctx, tx, sql.TxOptions{Isolation: sql.LevelSerializable})
		if !errors.Is(err, drops.ErrNestedOptions) {
			t.Fatal(err)
		}
		return drops.InTxWith(ctx, tx, drops.TxOptions{AfterCommit: func() { t.Fatal("early commit") }}, func(drops.Tx) error { return nil })
	})
	if !errors.Is(err, drops.ErrNestedOptions) {
		t.Fatal(err)
	}
}

func TestSavepointPanicAndCanceledParent(t *testing.T) {
	ctx := context.Background()
	d := dropstest.New()
	panicValue := errors.New("stop")
	err := drops.InTx(ctx, d, func(tx drops.Tx) error {
		child, cancel := context.WithCancel(ctx)
		defer cancel()
		func() {
			defer func() {
				if recover() != panicValue {
					t.Fatal("panic lost")
				}
			}()
			_ = drops.Savepoint(child, tx, func() error { cancel(); panic(panicValue) })
		}()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got := d.Statements()
	if len(got) != 5 || got[4].Op != dropstest.OpCommit {
		t.Fatal(got)
	}
	name := strings.TrimPrefix(got[1].SQL, "SAVEPOINT ")
	if !strings.HasPrefix(name, "drops_sp_") || got[2].SQL != "ROLLBACK TO SAVEPOINT "+name || got[3].SQL != "RELEASE SAVEPOINT "+name {
		t.Fatal(got)
	}
}

func TestSavepointCleanupError(t *testing.T) {
	d := dropstest.New()
	ctx := context.Background()
	body, cleanup := errors.New("body"), errors.New("cleanup")
	err := drops.InTx(ctx, d, func(tx drops.Tx) error {
		return drops.Savepoint(ctx, tx, func() error { d.FailNext(cleanup); return body })
	})
	if !errors.Is(err, body) || !errors.Is(err, cleanup) {
		t.Fatal(err)
	}
}

type failedCommitDriver struct{ *dropstest.Driver }
type failedCommitTx struct{ drops.Tx }

func (d failedCommitDriver) Begin(ctx context.Context) (drops.Tx, error) {
	tx, err := d.Driver.Begin(ctx)
	return failedCommitTx{tx}, err
}
func (failedCommitTx) Commit(context.Context) error { return errors.New("commit failed") }

func TestAfterCommitSkippedOnFailure(t *testing.T) {
	opts := drops.TxOptions{AfterCommit: func() { t.Fatal("unexpected callback") }}
	err := drops.InTxWith(context.Background(), failedCommitDriver{dropstest.New()}, opts, func(drops.Tx) error { return nil })
	if err == nil {
		t.Fatal("missing commit error")
	}
}

func TestCanceledBeforeCommit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := dropstest.New()
	err := drops.InTxWith(ctx, d, drops.TxOptions{AfterCommit: func() { t.Fatal("unexpected callback") }}, func(drops.Tx) error {
		cancel()
		return nil
	})
	got := d.Statements()
	if !errors.Is(err, context.Canceled) || len(got) != 2 || got[1].Op != dropstest.OpRollback {
		t.Fatal(err, got)
	}
}
