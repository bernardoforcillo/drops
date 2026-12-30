package integration_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/bernardoforcillo/drops/duckdb"
	"github.com/bernardoforcillo/drops/integration"
	"github.com/bernardoforcillo/drops/mirror"
	"github.com/bernardoforcillo/drops/pg"
)

// A fill reseed walks a text or uuid key with a text cursor, resumes
// where an interrupted run stopped, and writes keys in the same form
// the log carries them.
func TestPGReseedWalksTextAndUUIDKeys(t *testing.T) {
	for _, kind := range []string{"text", "uuid"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			db := openPGX(t)

			src := pg.NewTable(strings.ToLower(integration.UniqueName(t, "rs")))
			if kind == "uuid" {
				pg.Add(src, pg.UUID("id").PrimaryKey())
			} else {
				pg.Add(src, pg.Text("id").PrimaryKey())
			}
			pg.Add(src, pg.Text("title").NotNull())
			state := pg.NewBackfillStateTable(strings.ToLower(integration.UniqueName(t, "rsstate")))
			for _, tbl := range []*pg.Table{src, state} {
				dropPG(t, db, tbl)
				execPG(t, db, pg.CreateTable(tbl))
			}
			const n = 25
			for i := 0; i < n; i++ {
				id := fmt.Sprintf("key-%02d", i)
				if kind == "uuid" {
					id = fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
				}
				if _, err := db.Exec(ctx, `INSERT INTO "`+src.Name()+`" VALUES ($1, $2)`, id, fmt.Sprintf("t%d", i)); err != nil {
					t.Fatal(err)
				}
			}

			duck := openDuckDB(t)
			dt, err := mirror.DeriveDuckDB(src)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := duckdb.Push(ctx, duck, duckdb.NewSchema(dt)); err != nil {
				t.Fatal(err)
			}
			sink, err := mirror.NewDuckDBSink(duck, dt)
			if err != nil {
				t.Fatal(err)
			}

			// The first run fails on its third chunk.
			chunks := 0
			failing := mirror.SinkFunc{SinkName: "flaky", Versioned: true, Fn: func(ctx context.Context, c []mirror.Change) error {
				chunks++
				if chunks == 3 {
					return errors.New("boom")
				}
				return sink.Apply(ctx, c)
			}}
			r, err := mirror.NewFillReseeder(db, src, failing)
			if err != nil {
				t.Fatal(err)
			}
			r.StateTable(state.Name()).ChunkSize(10).Throttle(0)
			if err := r.Run(ctx); err == nil {
				t.Fatal("first run should stop on the failing chunk")
			}
			st, err := r.Status(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if st.Processed != 20 || st.LastKey == "" {
				t.Fatalf("status after failure = %+v, want 20 processed and a text cursor", st)
			}
			if err := r.Run(ctx); err != nil {
				t.Fatalf("resume: %v", err)
			}
			st, _ = r.Status(ctx)
			if st.CompletedAt == nil || st.Processed != n {
				t.Fatalf("status after resume = %+v, want %d processed and complete", st, n)
			}

			rows, err := duck.Query(ctx, `SELECT count(*), min(CAST(id AS VARCHAR)) FROM "`+src.Name()+`"`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var count int
			var first string
			rows.Next()
			if err := rows.Scan(&count, &first); err != nil {
				t.Fatal(err)
			}
			if count != n {
				t.Errorf("mirror holds %d rows, want %d", count, n)
			}
			want := "key-00"
			if kind == "uuid" {
				want = "00000000-0000-4000-8000-000000000000"
			}
			if first != want {
				t.Errorf("first key = %q, want %q", first, want)
			}
		})
	}
}
