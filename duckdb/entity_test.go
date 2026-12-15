package duckdb_test

import (
	"strings"
	"testing"

	"github.com/bernardoforcillo/drops/duckdb"
)

type post struct {
	ID     int32
	UserID int64 `drop:"user_id"`
	Title  string
}

func mustPanic(t *testing.T, contains string, fn func()) {
	t.Helper()
	defer func() {
		t.Helper()
		r := recover()
		if r == nil {
			t.Fatalf("no panic; want one mentioning %q", contains)
		}
		if msg, _ := r.(string); !strings.Contains(msg, contains) {
			t.Fatalf("panic %v; want one mentioning %q", r, contains)
		}
	}()
	fn()
}

func TestNewEntityBindsByTagAndName(t *testing.T) {
	e := duckdb.NewEntity[post](posts)
	if e.Table() != posts || len(e.PKs()) != 1 || e.PKs()[0].Name() != "id" {
		t.Fatalf("entity %+v", e)
	}
	sql, _ := e.Query(duckdb.New(nil)).Where(postUID.Eq(1)).Limit(2).ToSQL()
	want := `SELECT "posts"."id", "posts"."user_id", "posts"."title" FROM "posts" WHERE ("posts"."user_id" = $1) LIMIT $2`
	if sql != want {
		t.Errorf("query\n got: %s\nwant: %s", sql, want)
	}
}

func TestNewEntityReportsAnUnboundColumn(t *testing.T) {
	type partial struct {
		ID    int32
		Title string
	}
	mustPanic(t, "user_id", func() { duckdb.NewEntity[partial](posts) })
	duckdb.NewEntity[partial](posts, duckdb.AllowUnmappedColumns("user_id"))
}

func TestNewEntityReportsANullableColumnOnAPlainField(t *testing.T) {
	type user struct {
		ID    int64
		Email string
		Score float64
		Mood  string // nullable column, field that cannot hold NULL
	}
	mustPanic(t, "mood", func() { duckdb.NewEntity[user](users) })
	duckdb.NewEntity[user](users, duckdb.AllowNullableColumns("mood"))
}

func TestNewEntityNeedsAPrimaryKey(t *testing.T) {
	tbl := duckdb.NewTable("keyless")
	duckdb.Add(tbl, duckdb.Integer("n"))
	type row struct{ N int32 }
	mustPanic(t, "no PRIMARY KEY", func() { duckdb.NewEntity[row](tbl) })
}
