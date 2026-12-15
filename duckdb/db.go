package duckdb

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bernardoforcillo/drops"
)

// Errors this package returns. ErrNoRows is drops.ErrNoRows, so
// errors.Is answers the same whichever spelling a caller checks.
var (
	ErrNoRows = drops.ErrNoRows

	// ErrNoDB is returned when a builder made by the package-level
	// Select is asked to run: it has no connection to run on.
	ErrNoDB = errors.New("drops/duckdb: builder has no DB; create it with DB.Select, DB.Insert, DB.Update or DB.Delete")

	// ErrNoReturning is returned by Rows and Scan on a write with no
	// RETURNING clause: there are no rows to read.
	ErrNoReturning = errors.New("drops/duckdb: statement has no RETURNING clause")

	// ErrEmptyUpdate is returned by an UPDATE with nothing to SET.
	ErrEmptyUpdate = errors.New("drops/duckdb: UPDATE with no assignments")

	// ErrUnboundedWrite is returned by an UPDATE or DELETE with no WHERE
	// clause that did not say All().
	ErrUnboundedWrite = errors.New("drops/duckdb: UPDATE or DELETE with no WHERE clause; call All() if every row is meant")
)

// DB is a DuckDB handle over any drops.Driver. It renders every
// builder with the DuckDB dialect and reports each statement to its
// hook.
type DB struct {
	drv    drops.Driver
	hook   drops.Hook
	retry  *RetryPolicy
	tracer Tracer
	inTx   bool
}

// New wraps drv. drops imports no driver: connect DuckDB's Go driver
// through database/sql and drops/stdlib —
//
//	sqlDB, _ := sql.Open("duckdb", "analytics.duckdb")
//	db := duckdb.New(stdlib.New(sqlDB))
//
// — or implement drops.Driver over anything else.
func New(drv drops.Driver) *DB { return &DB{drv: drv} }

// Driver returns the underlying driver (the transaction, inside InTx).
func (db *DB) Driver() drops.Driver { return db.drv }

// WithHook returns a copy of db that reports every statement to hook.
func (db *DB) WithHook(hook drops.Hook) *DB {
	cp := *db
	cp.hook = hook
	return &cp
}

// Hook returns the installed hook, or nil.
func (db *DB) Hook() drops.Hook { return db.hook }

// Begin opens a transaction and returns a DB bound to it, plus the Tx
// to commit or roll back.
func (db *DB) Begin(ctx context.Context) (*DB, drops.Tx, error) {
	tx, err := db.drv.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	cp := *db
	cp.drv = tx
	cp.inTx = true
	return &cp, tx, nil
}

// InTx runs fn in a transaction, committing when it returns nil and
// rolling back when it returns an error or panics.
//
// DuckDB's concurrency control is optimistic: two transactions that
// write the same row conflict, and the second write fails at once
// rather than waiting. Without a RetryPolicy (see WithRetry) InTx runs
// fn once and returns that error; with one, it runs fn again in a new
// transaction while the error is retryable. A DB that is already in a
// transaction — the one fn receives — runs a nested InTx's fn inline,
// in the enclosing transaction, with no retry of its own: only the
// outermost InTx can start the work again.
func (db *DB) InTx(ctx context.Context, fn func(*DB) error) error {
	if db.inTx {
		return fn(db)
	}
	if db.retry == nil {
		return db.inTxOnce(ctx, fn)
	}
	p := *db.retry
	var err error
	for attempt := 1; ; attempt++ {
		err = db.inTxOnce(ctx, fn)
		if err == nil || attempt >= p.attempts() || !p.retryable(err) {
			return err
		}
		var wait time.Duration
		if p.Backoff != nil {
			wait = p.Backoff(attempt)
		}
		if serr := sleepCtx(ctx, wait); serr != nil {
			return err
		}
	}
}

func (db *DB) inTxOnce(ctx context.Context, fn func(*DB) error) (err error) {
	inner, tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback(ctx)
			panic(p)
		}
		if err != nil {
			if rbErr := tx.Rollback(ctx); rbErr != nil {
				err = fmt.Errorf("%w (rollback also failed: %v)", err, rbErr)
			}
			return
		}
		err = tx.Commit(ctx)
	}()
	return fn(inner)
}

// Select begins a SELECT. With no columns it selects *.
func (db *DB) Select(cols ...drops.Expression) *SelectBuilder {
	return &SelectBuilder{db: db, columns: cols}
}

// Insert begins an INSERT INTO t.
func (db *DB) Insert(t *Table) *InsertBuilder { return &InsertBuilder{db: db, table: t} }

// Update begins an UPDATE of t.
func (db *DB) Update(t *Table) *UpdateBuilder { return &UpdateBuilder{db: db, table: t} }

// Delete begins a DELETE FROM t.
func (db *DB) Delete(t *Table) *DeleteBuilder { return &DeleteBuilder{db: db, table: t} }

// Exec runs a raw statement. Placeholders are $1, $2, ...
//
// Query tags on ctx (see drops.WithQueryTags) are appended as a
// trailing comment before the statement is sent or reported.
func (db *DB) Exec(ctx context.Context, sql string, args ...any) (drops.Result, error) {
	sql = drops.TagStatement(ctx, sql)
	ctx, sp := db.span(ctx, "exec", sql, args)
	defer sp.End()
	start := time.Now()
	res, err := db.drv.Exec(ctx, sql, args...)
	drops.CallHook(db.hook, ctx, drops.QueryEvent{Kind: "exec", SQL: sql, Args: args, Duration: time.Since(start), Err: err})
	if err != nil {
		sp.RecordError(err)
	}
	return res, err
}

// Query runs a raw query.
func (db *DB) Query(ctx context.Context, sql string, args ...any) (drops.Rows, error) {
	sql = drops.TagStatement(ctx, sql)
	ctx, sp := db.span(ctx, "query", sql, args)
	defer sp.End()
	start := time.Now()
	rows, err := db.drv.Query(ctx, sql, args...)
	drops.CallHook(db.hook, ctx, drops.QueryEvent{Kind: "query", SQL: sql, Args: args, Duration: time.Since(start), Err: err})
	if err != nil {
		sp.RecordError(err)
	}
	return rows, err
}

// ExecExpr renders e with the DuckDB dialect and runs it — for the DDL
// helpers and anything else that is an Expression rather than a
// builder.
func (db *DB) ExecExpr(ctx context.Context, e drops.Expression) (drops.Result, error) {
	sql, args := ToSQL(e)
	return db.Exec(ctx, sql, args...)
}

// QueryExpr renders e with the DuckDB dialect and runs it as a query.
func (db *DB) QueryExpr(ctx context.Context, e drops.Expression) (drops.Rows, error) {
	sql, args := ToSQL(e)
	return db.Query(ctx, sql, args...)
}

// Ping runs SELECT 1.
func (db *DB) Ping(ctx context.Context) error {
	rows, err := db.Query(ctx, "SELECT 1")
	if err != nil {
		return err
	}
	return rows.Close()
}
