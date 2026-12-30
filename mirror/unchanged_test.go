package mirror_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/bernardoforcillo/drops/clickhouse"
	"github.com/bernardoforcillo/drops/duckdb"
	"github.com/bernardoforcillo/drops/mirror"
	"github.com/bernardoforcillo/drops/pg"
)

// An UPDATE that leaves a TOASTed value alone does not log it. The
// source must say so, not pass the marker on as a value.
func TestLogicalSourceListsUnchangedColumns(t *testing.T) {
	stream := newPushStream()
	src, stop := newSource(t, stream, mirror.LogicalOptions{
		Tables: map[string]string{"public.docs": "id"},
	})
	defer stop()

	stream.tx(100,
		row("docs", pg.OpUpdate, map[string]any{"id": int64(1), "title": "b", "body": pg.Unchanged, "meta": pg.Unchanged}),
	)
	changes, _, err := src.Fetch(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 {
		t.Fatalf("got %d changes, want 1", len(changes))
	}
	ch := changes[0]
	if ch.Table != "public.docs" {
		t.Errorf("Table = %q, want the Tables entry %q", ch.Table, "public.docs")
	}
	if !reflect.DeepEqual(ch.Unchanged, []string{"body", "meta"}) {
		t.Errorf("Unchanged = %v, want [body meta]", ch.Unchanged)
	}
	if _, ok := ch.Row["body"]; ok {
		t.Errorf("row still holds the unchanged column: %v", ch.Row)
	}
	if ch.Row["title"] != "b" {
		t.Errorf("row lost a sent column: %v", ch.Row)
	}
}

func TestLogicalSourceRefusesUnchangedOnInsert(t *testing.T) {
	stream := newPushStream()
	src, stop := newSource(t, stream, mirror.LogicalOptions{Tables: map[string]string{"docs": "id"}})
	defer stop()
	stream.tx(100, row("docs", pg.OpInsert, map[string]any{"id": int64(1), "body": pg.Unchanged}))
	if _, _, err := src.Fetch(context.Background(), 10); err == nil {
		t.Fatal("an insert always carries every value; an unchanged marker on one is a decoder bug")
	}
}

func TestDuckDBSinkKeepsUnchangedColumns(t *testing.T) {
	src := pg.NewTable("docs")
	pg.Add(src, pg.BigSerial("id").PrimaryKey())
	pg.Add(src, pg.Text("title"))
	pg.Add(src, pg.Text("body"))
	tbl := deriveDuck(t, src)
	d := &recDriver{}
	sink, err := mirror.NewDuckDBSink(duckdb.New(d), tbl)
	if err != nil {
		t.Fatal(err)
	}
	err = sink.Apply(context.Background(), []mirror.Change{
		{Op: mirror.OpUpdate, Key: "1", Version: mirror.LiveVersion(5), Row: map[string]any{"id": "1", "title": "a"}, Unchanged: []string{"body"}},
		{Op: mirror.OpInsert, Key: "2", Version: mirror.LiveVersion(5), Row: map[string]any{"id": "2", "title": "x", "body": "y"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.sql) != 2 {
		t.Fatalf("%d statements, want one per set of unchanged columns", len(d.sql))
	}
	set := func(sql string) string { _, after, _ := strings.Cut(sql, "DO UPDATE SET"); return after }
	if s := set(d.sql[0]); strings.Contains(s, `"body"`) || !strings.Contains(s, `"title" = EXCLUDED."title"`) {
		t.Errorf("update with body unchanged must not assign body:\n%s", d.sql[0])
	}
	if s := set(d.sql[1]); !strings.Contains(s, `"body" = EXCLUDED."body"`) {
		t.Errorf("a full row assigns every column:\n%s", d.sql[1])
	}
}

// Two updates to one key in a batch: the later one says "body as
// before", and before is the earlier one's value, not the stored one.
func TestDuckDBSinkFillsUnchangedFromTheBatch(t *testing.T) {
	src := pg.NewTable("docs")
	pg.Add(src, pg.BigSerial("id").PrimaryKey())
	pg.Add(src, pg.Text("title"))
	pg.Add(src, pg.Text("body"))
	d := &recDriver{}
	sink, err := mirror.NewDuckDBSink(duckdb.New(d), deriveDuck(t, src))
	if err != nil {
		t.Fatal(err)
	}
	err = sink.Apply(context.Background(), []mirror.Change{
		{Op: mirror.OpUpdate, Key: "1", Version: mirror.LiveVersion(5), Row: map[string]any{"id": "1", "title": "a", "body": "new body"}},
		{Op: mirror.OpUpdate, Key: "1", Version: mirror.LiveVersion(6), Row: map[string]any{"id": "1", "title": "b"}, Unchanged: []string{"body"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.sql) != 1 {
		t.Fatalf("%d statements, want 1", len(d.sql))
	}
	if !strings.Contains(d.sql[0], `"body" = EXCLUDED."body"`) {
		t.Errorf("body came with the batch and must be written:\n%s", d.sql[0])
	}
	args := d.args[0]
	if args[1] != "b" || args[2] != "new body" {
		t.Errorf("row = %v, want title b and the earlier body", args)
	}
}

func TestWholeRowSinksRefuseUnchangedColumns(t *testing.T) {
	ch := []mirror.Change{{Op: mirror.OpUpdate, Key: "1", Version: 1, Row: map[string]any{"id": 1}, Unchanged: []string{"body"}}}

	chs, err := mirror.NewClickHouseSink(clickhouse.New(&recDriver{}), derive(t, sourceTable()))
	if err != nil {
		t.Fatal(err)
	}
	if err := chs.Apply(context.Background(), ch); !errors.Is(err, mirror.ErrUnchangedColumns) {
		t.Errorf("ClickHouse: err = %v, want ErrUnchangedColumns", err)
	}

	cli, _ := qdrantStub(t)
	qs, err := mirror.NewQdrantSink(cli, "docs", constEmbedder(1))
	if err != nil {
		t.Fatal(err)
	}
	if err := qs.Apply(context.Background(), ch); !errors.Is(err, mirror.ErrUnchangedColumns) {
		t.Errorf("Qdrant: err = %v, want ErrUnchangedColumns", err)
	}
}

func TestChangeValidateUnchangedOnlyOnUpdate(t *testing.T) {
	c := mirror.Change{Op: mirror.OpDelete, Key: "1", Unchanged: []string{"body"}}
	if c.Validate() == nil {
		t.Error("a delete with unchanged columns should not validate")
	}
}

func TestTableRouterRoutesByTable(t *testing.T) {
	var a, b []mirror.Change
	router, err := mirror.NewTableRouter(map[string]mirror.Sink{
		"a": mirror.SinkFunc{SinkName: "a", Versioned: true, Fn: func(_ context.Context, c []mirror.Change) error { a = append(a, c...); return nil }},
		"b": mirror.SinkFunc{SinkName: "b", Fn: func(_ context.Context, c []mirror.Change) error { b = append(b, c...); return nil }},
	})
	if err != nil {
		t.Fatal(err)
	}
	if router.VersionAware() {
		t.Error("one routed sink is version-blind, so the router is too")
	}
	err = router.Apply(context.Background(), []mirror.Change{
		{Op: mirror.OpInsert, Key: "1", Table: "a"},
		{Op: mirror.OpInsert, Key: "2", Table: "b"},
		{Op: mirror.OpUpdate, Key: "1", Table: "a"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != 2 || a[0].Op != mirror.OpInsert || a[1].Op != mirror.OpUpdate || len(b) != 1 {
		t.Errorf("a = %+v, b = %+v", a, b)
	}

	if err := router.Apply(context.Background(), []mirror.Change{{Op: mirror.OpInsert, Key: "1", Table: "c"}}); err == nil {
		t.Error("a table with no route must fail, not be dropped")
	}
	if err := router.Apply(context.Background(), []mirror.Change{{Op: mirror.OpInsert, Key: "1"}}); err == nil {
		t.Error("a change with no table must fail, not be dropped")
	}
	if _, err := mirror.NewTableRouter(nil); err == nil {
		t.Error("a router with no routes is a mistake")
	}
}
