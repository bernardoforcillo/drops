package drops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
)

// TxOptions configures a managed transaction. AfterCommit runs synchronously
// once after successful commit, outside any retry loop. Use an outbox for
// work that must survive a process crash between commit and the callback.
type TxOptions struct {
	Isolation   sql.IsolationLevel
	ReadOnly    bool
	AfterCommit func()
}

// TxBeginner is an optional Driver extension. Implementations should reject
// unsupported options rather than silently relaxing them.
type TxBeginner interface {
	BeginTx(context.Context, sql.TxOptions) (Tx, error)
}

var (
	ErrTxOptionsUnsupported = errors.New("drops: transaction options unsupported")
	ErrNoTransaction        = errors.New("drops: savepoint requires an active transaction")
	ErrNestedOptions        = errors.New("drops: transaction options require an outer transaction")
)

// BeginTx delegates default transactions to Driver.Begin for compatibility.
func BeginTx(ctx context.Context, d Driver, opts sql.TxOptions) (Tx, error) {
	if opts == (sql.TxOptions{}) {
		return d.Begin(ctx)
	}
	if _, ok := d.(Tx); ok {
		return nil, ErrNestedOptions
	}
	b, ok := d.(TxBeginner)
	if !ok {
		return nil, ErrTxOptionsUnsupported
	}
	return b.BeginTx(ctx, opts)
}

// Run invokes a transaction runner with the requested SQL options. Dialects
// put their entire retry loop inside run. A savepoint release must never
// trigger a callback intended for the outer commit.
func (o TxOptions) Run(d Driver, run func(sql.TxOptions) error) error {
	if _, nested := d.(Tx); nested && (o.AfterCommit != nil || o.ReadOnly || o.Isolation != sql.LevelDefault) {
		return ErrNestedOptions
	}
	err := run(sql.TxOptions{Isolation: o.Isolation, ReadOnly: o.ReadOnly})
	if err == nil && o.AfterCommit != nil {
		o.AfterCommit()
	}
	return err
}

var savepointID atomic.Uint64

// Savepoint runs fn on the current transaction. Nested calls are supported.
// Serialize calls on each transaction. If cleanup fails, abort the outer
// transaction. Generated names never contain user-provided SQL.
func Savepoint(ctx context.Context, d Driver, fn func() error) (err error) {
	tx, ok := d.(Tx)
	if !ok {
		return ErrNoTransaction
	}
	name := "drops_sp_" + strconv.FormatUint(savepointID.Add(1), 10)
	if _, err = tx.Exec(ctx, "SAVEPOINT "+name); err != nil {
		return err
	}
	success := false
	defer func() {
		if success {
			_, err = tx.Exec(ctx, "RELEASE SAVEPOINT "+name)
			return
		}
		cleanup, cancel := rollbackCtx(ctx)
		defer cancel()
		if _, e := tx.Exec(cleanup, "ROLLBACK TO SAVEPOINT "+name); e != nil {
			err = errors.Join(err, fmt.Errorf("rollback savepoint: %w", e))
			return
		}
		if _, e := tx.Exec(cleanup, "RELEASE SAVEPOINT "+name); e != nil {
			err = errors.Join(err, fmt.Errorf("release savepoint: %w", e))
		}
	}()
	err = fn()
	if err == nil {
		err = ctx.Err()
	}
	success = err == nil
	return err
}
