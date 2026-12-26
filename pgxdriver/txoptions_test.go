package pgxdriver

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/bernardoforcillo/drops"
)

func TestTxOptions(t *testing.T) {
	for level, want := range map[sql.IsolationLevel]pgx.TxIsoLevel{
		sql.LevelDefault:        "",
		sql.LevelReadCommitted:  pgx.ReadCommitted,
		sql.LevelRepeatableRead: pgx.RepeatableRead,
		sql.LevelSerializable:   pgx.Serializable,
	} {
		opts, err := pgxOptions(sql.TxOptions{Isolation: level, ReadOnly: true})
		if err != nil || opts.IsoLevel != want || opts.AccessMode != pgx.ReadOnly {
			t.Fatal(opts, err)
		}
	}
	for _, iso := range []sql.IsolationLevel{sql.LevelSnapshot, sql.LevelLinearizable, sql.LevelReadUncommitted} {
		if _, err := pgxOptions(sql.TxOptions{Isolation: iso}); !errors.Is(err, drops.ErrTxOptionsUnsupported) {
			t.Fatal(iso, err)
		}
	}
}
