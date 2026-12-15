package integration_test

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bernardoforcillo/drops/duckdb"
	"github.com/bernardoforcillo/drops/stdlib"
)

func TestDuckDBSoftDeleteAndFiltersThroughTheEntity(t *testing.T) {
	ctx := context.Background()
	db := openDuckDB(t)
	docs := duckdb.NewTable("docs")
	id := duckdb.Add(docs, duckdb.BigInt("id").PrimaryKey())
	title := duckdb.Add(docs, duckdb.Varchar("title").NotNull())
	sd := duckdb.SoftDelete(docs)
	if _, err := duckdb.Push(ctx, db, duckdb.NewSchema(docs)); err != nil {
		t.Fatal(err)
	}
	type doc struct {
		ID    int64
		Title string
	}
	e := duckdb.NewEntity[doc](docs)
	for i, s := range []string{"a", "b", "c"} {
		if err := e.Create(db, ctx, &doc{ID: int64(i + 1), Title: s}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.SoftDeleteByID(db, ctx, sd, int64(2)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Get(db, ctx, int64(2)); !errors.Is(err, duckdb.ErrNoRows) {
		t.Errorf("a soft-deleted row was found: %v", err)
	}
	if n, _ := e.Query(db).Count(ctx); n != 2 {
		t.Errorf("count %d, want 2", n)
	}
	if n, _ := e.Query(db).IgnoreFilters(duckdb.FilterSoftDelete).Count(ctx); n != 3 {
		t.Errorf("count ignoring the filter %d, want 3", n)
	}
	// A self-join through an alias carries the filter under the alias.
	other := docs.As("o")
	var pairs int64
	if err := db.Select(duckdb.CountAll()).From(docs).Join(other, duckdb.Ne(id, id.Of(other))).ScanOne(ctx, &pairs); err != nil || pairs != 2 {
		t.Errorf("self-join pairs %d, %v; want 2", pairs, err)
	}
	// An UPDATE cannot reach the hidden row unless it says so.
	res, err := db.Update(docs).Set(title.Val("x")).Where(id.Eq(2)).Exec(ctx)
	if n, _ := res.RowsAffected(); err != nil || n != 0 {
		t.Errorf("update reached a hidden row: %d %v", n, err)
	}
	if _, err := e.Restore(db, ctx, sd, int64(2)); err != nil {
		t.Fatal(err)
	}
	if got, err := e.Get(db, ctx, int64(2)); err != nil || got.Title != "b" {
		t.Errorf("restored row %+v %v", got, err)
	}
}

func TestDuckDBKeysetPagesWalkTheTableOnce(t *testing.T) {
	ctx := context.Background()
	db := openDuckDB(t)
	events := duckdb.NewTable("events")
	id := duckdb.Add(events, duckdb.BigInt("id").PrimaryKey())
	at := duckdb.Add(events, duckdb.TimestampTZ("at").NotNull())
	duckExec(t, db, duckdb.CreateTable(events))
	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	ins := db.Insert(events)
	for i := int64(1); i <= 23; i++ {
		// Pairs of rows share a timestamp, so the id has to break ties.
		ins.Values(id.Val(i), at.Val(base.Add(time.Duration(i/2)*time.Minute)))
	}
	if _, err := ins.Exec(ctx); err != nil {
		t.Fatal(err)
	}
	type event struct {
		ID int64
		At time.Time
	}
	e := duckdb.NewEntity[event](events)
	spec := duckdb.NewCursorSpec(duckdb.KeyDesc(at), duckdb.KeyAsc(id))
	var seen []int64
	var cur duckdb.Cursor
	pages := 0
	for {
		p, err := e.Query(db).Page(ctx, spec, cur, 5)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, it := range p.Items {
			seen = append(seen, it.ID)
		}
		if p.Next == "" {
			break
		}
		cur = p.Next
	}
	if pages != 5 || len(seen) != 23 {
		t.Fatalf("%d pages, %d rows: %v", pages, len(seen), seen)
	}
	if seen[0] != 22 || seen[1] != 23 || seen[22] != 1 {
		t.Errorf("order %v", seen)
	}
	dup := map[int64]bool{}
	for _, v := range seen {
		if dup[v] {
			t.Fatalf("row %d appeared twice: %v", v, seen)
		}
		dup[v] = true
	}
}

// Two transactions incrementing one row conflict; with the default
// policy both land.
func TestDuckDBRetryCuresAWriteConflict(t *testing.T) {
	ctx := context.Background()
	sqlDB, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(4)
	t.Cleanup(func() { _ = sqlDB.Close() })
	db := duckdb.New(stdlib.New(sqlDB))
	counters := duckdb.NewTable("counters")
	id := duckdb.Add(counters, duckdb.Integer("id").PrimaryKey())
	n := duckdb.Add(counters, duckdb.Integer("n").NotNull())
	duckExec(t, db, duckdb.CreateTable(counters))
	if _, err := db.Insert(counters).Values(id.Val(1), n.Val(0)).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	// Both transactions read before either writes, so the second write
	// is a guaranteed conflict on the first run.
	var read sync.WaitGroup
	bump := func(db *duckdb.DB) error {
		var runs int
		return db.InTx(ctx, func(tx *duckdb.DB) error {
			runs++
			var v int32
			if err := tx.Select(n).From(counters).Where(id.Eq(1)).ScanOne(ctx, &v); err != nil {
				return err
			}
			if runs == 1 {
				read.Done()
				read.Wait()
			}
			_, err := tx.Update(counters).Set(n.Val(v + 1)).Where(id.Eq(1)).Exec(ctx)
			return err
		})
	}
	run := func(db *duckdb.DB) []error {
		read = sync.WaitGroup{}
		read.Add(2)
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Add(1)
			go func(i int) { defer wg.Done(); errs[i] = bump(db) }(i)
		}
		wg.Wait()
		return errs
	}

	errs := run(db)
	if !duckdb.IsConflict(errs[0]) && !duckdb.IsConflict(errs[1]) {
		t.Fatalf("without a policy one transaction should have conflicted: %v", errs)
	}
	errs = run(db.WithRetry(duckdb.DefaultRetryPolicy()))
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("with retry: %v", errs)
	}
	var v int32
	if err := db.Select(n).From(counters).Where(id.Eq(1)).ScanOne(ctx, &v); err != nil || v != 3 {
		t.Errorf("counter %d, %v; want 1 from the first round and 2 from the second", v, err)
	}
}

type recTracer struct {
	mu    sync.Mutex
	spans []map[string]any
}

type recSpan struct {
	t     *recTracer
	attrs map[string]any
}

func (r *recTracer) Start(ctx context.Context, name string) (context.Context, duckdb.Span) {
	return ctx, &recSpan{t: r, attrs: map[string]any{"name": name}}
}
func (s *recSpan) SetAttribute(k string, v any) { s.attrs[k] = v }
func (s *recSpan) RecordError(err error)        { s.attrs["error"] = err }
func (s *recSpan) End() {
	s.t.mu.Lock()
	s.t.spans = append(s.t.spans, s.attrs)
	s.t.mu.Unlock()
}

func TestDuckDBTracerSeesEveryStatement(t *testing.T) {
	ctx := context.Background()
	tr := &recTracer{}
	var logged []string
	db := openDuckDB(t).WithTracer(tr).WithHook(duckdb.LoggerHook(func(format string, args ...any) {
		logged = append(logged, format)
	}))
	if _, err := db.Exec(ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "SELECT nope"); err == nil {
		t.Fatal("expected an error")
	}
	if len(tr.spans) != 2 || tr.spans[0][duckdb.AttrSystem] != "duckdb" || tr.spans[1]["error"] == nil {
		t.Errorf("spans %v", tr.spans)
	}
	if len(logged) != 2 {
		t.Errorf("logged %v", logged)
	}
}
