package integration_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	_ "github.com/go-sql-driver/mysql"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/integration"
	"github.com/bernardoforcillo/drops/mysql"
	"github.com/bernardoforcillo/drops/stdlib"
)

func TestTxOptionsMySQL(t *testing.T) {
	ctx := context.Background()
	raw, err := sql.Open("mysql", integration.DSN(t, integration.EnvMySQL))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	db := mysql.New(stdlib.New(raw))
	if _, err := db.Exec(ctx, "CREATE TEMPORARY TABLE tx_scope (id INT PRIMARY KEY) ENGINE=InnoDB"); err != nil {
		t.Fatal(err)
	}
	opts := drops.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	if err := db.InTxWith(ctx, opts, func(tx *mysql.DB) error { return tx.Ping(ctx) }); err != nil {
		t.Fatal(err)
	}
	abort := errors.New("undo second insert")
	err = db.InTx(ctx, func(tx *mysql.DB) error {
		if _, err := tx.Exec(ctx, "INSERT INTO tx_scope VALUES (1)"); err != nil {
			return err
		}
		err := tx.Savepoint(ctx, func(s *mysql.DB) error {
			if _, err := s.Exec(ctx, "INSERT INTO tx_scope VALUES (2)"); err != nil {
				return err
			}
			return abort
		})
		if err != abort {
			return errors.New("unexpected savepoint outcome")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var count, sum int
	if err := raw.QueryRowContext(ctx, "SELECT COUNT(*),SUM(id) FROM tx_scope").Scan(&count, &sum); err != nil || count != 1 || sum != 1 {
		t.Fatal(err, count, sum)
	}
}
