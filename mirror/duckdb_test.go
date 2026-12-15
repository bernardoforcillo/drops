package mirror_test

import (
	"context"
	"strings"
	"testing"

	"github.com/bernardoforcillo/drops/duckdb"
	"github.com/bernardoforcillo/drops/mirror"
	"github.com/bernardoforcillo/drops/pg"
)

func deriveDuck(t *testing.T, src *pg.Table, opts ...mirror.DuckDBOption) *duckdb.Table {
	t.Helper()
	out, err := mirror.DeriveDuckDB(src, opts...)
	if err != nil {
		t.Fatalf("DeriveDuckDB: %v", err)
	}
	return out
}

func TestDeriveDuckDBMapsEveryColumn(t *testing.T) {
	tbl := deriveDuck(t, sourceTable(), mirror.WithDuckDBName("docs_mirror"))
	got := duckdb.CreateTable(tbl)
	sql, _ := duckdb.ToSQL(got)
	for _, want := range []string{
		`CREATE TABLE "docs_mirror"`,
		`"id" BIGINT PRIMARY KEY`,
		`"title" VARCHAR,`, // nullable in the mirror: a tombstone has no title
		`"views" INTEGER,`,
		`"created_at" TIMESTAMPTZ,`,
		`"author_id" UUID,`,
		`"price" DECIMAL(10,2),`,
		`"meta" JSON,`,
		`"_drops_version" UBIGINT NOT NULL`,
		`"_drops_deleted" BOOLEAN NOT NULL`,
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("DDL lacks %q:\n%s", want, sql)
		}
	}
}

func TestMapDuckDBType(t *testing.T) {
	for in, want := range map[string]string{
		"smallserial":      "SMALLINT",
		"double precision": "DOUBLE",
		"varchar(40)":      "VARCHAR",
		"numeric(12, 4)":   "DECIMAL(12,4)",
		"numeric(50,2)":    "VARCHAR",
		"numeric":          "VARCHAR",
		"bytea":            "BLOB",
		"interval":         "INTERVAL",
		"time":             "TIME",
	} {
		got, err := mirror.MapDuckDBType(in)
		if err != nil || got != want {
			t.Errorf("MapDuckDBType(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := mirror.MapDuckDBType("tsvector"); err == nil {
		t.Error("an unmapped type should be refused")
	}
}

func TestDeriveDuckDBRefusesWhatCannotConverge(t *testing.T) {
	nokey := pg.NewTable("nokey")
	pg.Add(nokey, pg.Text("a"))
	if _, err := mirror.DeriveDuckDB(nokey); err == nil {
		t.Error("a table without a primary key was derived")
	}
	clash := pg.NewTable("clash")
	pg.Add(clash, pg.BigInt("id").PrimaryKey())
	pg.Add(clash, pg.BigInt(mirror.VersionColumn))
	if _, err := mirror.DeriveDuckDB(clash); err == nil {
		t.Error("a column named like the bookkeeping one was accepted")
	}
}

func TestDuckDBSinkUpsertsBehindAVersionGuard(t *testing.T) {
	tbl := deriveDuck(t, versionSourceTable())
	d := &recDriver{}
	sink, err := mirror.NewDuckDBSink(duckdb.New(d), tbl)
	if err != nil {
		t.Fatal(err)
	}
	var _ mirror.VersionAwareSink = sink
	if !sink.VersionAware() {
		t.Error("DuckDBSink compares versions in its upsert and should say so")
	}
	err = sink.Apply(context.Background(), []mirror.Change{
		{Op: mirror.OpInsert, Key: "1", Version: mirror.LiveVersion(5), Row: map[string]any{"id": float64(1), "title": "a"}},
		{Op: mirror.OpUpdate, Key: "1", Version: mirror.LiveVersion(7), Row: map[string]any{"id": float64(1), "title": "b"}},
		{Op: mirror.OpDelete, Key: "2", Version: mirror.LiveVersion(6)},
	})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(d.sql) != 1 {
		t.Fatalf("%d statements, want one per batch", len(d.sql))
	}
	sql := d.sql[0]
	for _, want := range []string{
		`ON CONFLICT ("id") DO UPDATE SET`,
		`"_drops_version" = EXCLUDED."_drops_version"`,
		`WHERE (EXCLUDED."_drops_version" > "docs"."_drops_version")`,
		`CAST($1 AS BIGINT)`,
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("statement lacks %q:\n%s", want, sql)
		}
	}
	// Key 1 collapses to its later version; key 2 is a tombstone.
	args := d.args[0]
	if len(args) != 8 {
		t.Fatalf("bound %d args, want two rows of four: %v", len(args), args)
	}
	if args[1] != "b" || args[2] != "9223372036854775815" || args[3] != false {
		t.Errorf("row 1 = %v, want the update at its live version", args[:4])
	}
	if args[4] != "2" || args[5] != nil || args[7] != true {
		t.Errorf("row 2 = %v, want a tombstone addressed by key", args[4:])
	}
}

func TestNewDuckDBSinkRejectsUnderivedTable(t *testing.T) {
	plain := duckdb.NewTable("plain")
	duckdb.Add(plain, duckdb.BigInt("id").PrimaryKey())
	if _, err := mirror.NewDuckDBSink(duckdb.New(&recDriver{}), plain); err == nil {
		t.Error("expected a rejection: the table has no version/deleted columns")
	}
}
