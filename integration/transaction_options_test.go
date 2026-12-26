package integration_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/integration"
	"github.com/bernardoforcillo/drops/pg"
	"github.com/bernardoforcillo/drops/pgxdriver"
	"github.com/bernardoforcillo/drops/sqlite"
	"github.com/bernardoforcillo/drops/stdlib"
)

func TestTxOptionsPostgres(t *testing.T) {
	ctx := context.Background()
	dsn := integration.DSN(t, integration.EnvPostgres)
	raw, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	native := pgxdriver.New(pool)
	for name, d := range map[string]drops.Driver{
		"stdlib": stdlib.New(raw),
		"pgx":    native,
		"timed":  pg.QueueTimed(native.(pg.ConnAcquirer)),
	} {
		t.Run(name, func(t *testing.T) {
			db := pg.New(d)
			commits := 0
			opts := drops.TxOptions{ReadOnly: true, Isolation: sql.LevelSerializable, AfterCommit: func() { commits++ }}
			err := db.InTxWith(ctx, opts, func(tx *pg.DB) error {
				rows, err := tx.Query(ctx, "SELECT current_setting('transaction_isolation'),current_setting('transaction_read_only')")
				if err != nil {
					return err
				}
				defer rows.Close()
				if !rows.Next() {
					return errors.New("missing settings")
				}
				var isolation, access string
				if err := rows.Scan(&isolation, &access); err != nil {
					return err
				}
				if isolation != "serializable" || access != "on" {
					t.Errorf("got %q %q", isolation, access)
				}
				return rows.Err()
			})
			if err != nil || commits != 1 {
				t.Fatal(err, commits)
			}
			err = db.InTx(ctx, func(tx *pg.DB) error {
				// A statement error normally aborts the PostgreSQL transaction.
				err := tx.Savepoint(ctx, func(inner *pg.DB) error {
					_, e := inner.Exec(ctx, "SELECT 1 / 0")
					return e
				})
				if err == nil {
					return errors.New("division by zero succeeded")
				}
				_, err = tx.Exec(ctx, "SELECT 1")
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSQLiteNestedSavepoint(t *testing.T) {
	ctx := context.Background()
	raw, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	db := sqlite.New(stdlib.New(raw))
	if _, err := db.Exec(ctx, "CREATE TABLE test (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	abort := errors.New("discard inner work")
	err = db.InTx(ctx, func(tx *sqlite.DB) error {
		if _, err := tx.Exec(ctx, "INSERT INTO test VALUES(1)"); err != nil {
			return err
		}
		err := tx.Savepoint(ctx, func(a *sqlite.DB) error {
			if _, err := a.Exec(ctx, "INSERT INTO test VALUES(2)"); err != nil {
				return err
			}
			if err := a.Savepoint(ctx, func(b *sqlite.DB) error {
				_, err := b.Exec(ctx, "INSERT INTO test VALUES(3)")
				return err
			}); err != nil {
				return err
			}
			return abort
		})
		if err != abort {
			return errors.New("unexpected savepoint outcome")
		}
		_, err = tx.Exec(ctx, "INSERT INTO test VALUES(4)")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var count, sum int
	if err := raw.QueryRowContext(ctx, "SELECT count(*),sum(id) FROM test").Scan(&count, &sum); err != nil || count != 2 || sum != 5 {
		t.Fatal(err, count, sum)
	}
}

func TestSQLiteUnsupportedOptions(t *testing.T) {
	raw, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	db := sqlite.New(stdlib.New(raw))
	for _, opts := range []drops.TxOptions{{ReadOnly: true}, {Isolation: sql.LevelSerializable}} {
		err := db.InTxWith(context.Background(), opts, func(*sqlite.DB) error { t.Fatal("unexpected transaction"); return nil })
		if !errors.Is(err, drops.ErrTxOptionsUnsupported) {
			t.Fatal(err)
		}
	}
}
