// Package stdlib adapts a *database/sql.DB to drops.Driver.
//
// Use it with any database/sql-compatible driver — for PostgreSQL, that
// typically means github.com/jackc/pgx/v5/stdlib or github.com/lib/pq:
//
//	import (
//	    _ "github.com/jackc/pgx/v5/stdlib"
//	    "github.com/bernardoforcillo/drops/pg"
//	    "github.com/bernardoforcillo/drops/stdlib"
//	)
//
//	sqlDB, _ := sql.Open("pgx", dsn)
//	db := pg.New(stdlib.New(sqlDB))
package stdlib

import (
	"context"
	"database/sql"
	"errors"

	"github.com/bernardoforcillo/drops"
)

// New wraps a *sql.DB as a drops.Driver.
func New(db *sql.DB) drops.Driver { return &poolDriver{db: db} }

type poolDriver struct{ db *sql.DB }

// Close releases the underlying *sql.DB pool. drops.DB.Close will call
// this when the user invokes it.
func (d *poolDriver) Close() error { return d.db.Close() }

func (d *poolDriver) Exec(ctx context.Context, sqlStr string, args ...any) (drops.Result, error) {
	return d.db.ExecContext(ctx, sqlStr, args...)
}

// Query returns an explicit nil cursor on failure. database/sql hands
// back a nil *sql.Rows next to the error, and returning that straight
// into a drops.Rows would make an interface that is non-nil and
// unusable — the `if rows != nil { rows.Close() }` every caller writes
// would panic instead of skipping.
func (d *poolDriver) Query(ctx context.Context, sqlStr string, args ...any) (drops.Rows, error) {
	rows, err := d.db.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (d *poolDriver) Begin(ctx context.Context) (drops.Tx, error) {
	return d.BeginTx(ctx, sql.TxOptions{})
}

func (d *poolDriver) BeginTx(ctx context.Context, opts sql.TxOptions) (drops.Tx, error) {
	tx, err := d.db.BeginTx(ctx, &opts)
	if err != nil {
		return nil, err
	}
	return &txDriver{tx: tx}, nil
}

type txDriver struct{ tx *sql.Tx }

func (t *txDriver) Exec(ctx context.Context, sqlStr string, args ...any) (drops.Result, error) {
	return t.tx.ExecContext(ctx, sqlStr, args...)
}

func (t *txDriver) Query(ctx context.Context, sqlStr string, args ...any) (drops.Rows, error) {
	rows, err := t.tx.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (t *txDriver) Begin(ctx context.Context) (drops.Tx, error) {
	return nil, errors.New("drops/stdlib: database/sql does not support nested transactions; use SAVEPOINT manually")
}

func (t *txDriver) Commit(ctx context.Context) error   { return t.tx.Commit() }
func (t *txDriver) Rollback(ctx context.Context) error { return t.tx.Rollback() }
