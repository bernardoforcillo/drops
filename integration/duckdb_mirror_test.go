package integration_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/duckdb"
	"github.com/bernardoforcillo/drops/mirror"
	"github.com/bernardoforcillo/drops/pg"
)

func mirrorSource() *pg.Table {
	t := pg.NewTable("docs")
	pg.Add(t, pg.BigSerial("id").PrimaryKey())
	pg.Add(t, pg.Text("title").NotNull())
	pg.Add(t, pg.Integer("views").NotNull())
	pg.Add(t, pg.Timestamp("created_at", true).NotNull())
	pg.Add(t, pg.UUID("author_id"))
	pg.Add(t, pg.Numeric("price", 10, 2))
	pg.Add(t, pg.JSONB("meta"))
	pg.Add(t, pg.Bytea("blob"))
	pg.Add(t, pg.Interval("ttl"))
	return t
}

// viaOutbox sends changes through the JSON round trip the outbox puts
// them through, so the sink sees float64 numbers, string timestamps
// and base64 bytes rather than the Go values the test wrote.
func viaOutbox(t *testing.T, changes ...mirror.Change) []mirror.Change {
	t.Helper()
	out := make([]mirror.Change, len(changes))
	for i, ch := range changes {
		b, err := json.Marshal(ch)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &out[i]); err != nil {
			t.Fatal(err)
		}
		out[i].Version = ch.Version
	}
	return out
}

func TestDuckDBMirrorSinkConvergesWhateverOrderChangesArriveIn(t *testing.T) {
	ctx := context.Background()
	db := openDuckDB(t)
	docs, err := mirror.DeriveDuckDB(mirrorSource(), mirror.WithDuckDBSchema("analytics"))
	if err != nil {
		t.Fatal(err)
	}
	s := duckdb.NewSchema(docs)
	if _, err := duckdb.Push(ctx, db, s); err != nil {
		t.Fatalf("push: %v", err)
	}
	if rep, err := duckdb.CheckDrift(ctx, db, s); err != nil || !rep.InSync {
		t.Fatalf("drift after push: %v %+v", err, rep)
	}
	sink, err := mirror.NewDuckDBSink(db, docs)
	if err != nil {
		t.Fatal(err)
	}

	at := time.Date(2026, 3, 4, 5, 6, 7, 123456000, time.UTC)
	row := func(id int64, title string) map[string]any {
		return map[string]any{
			"id": id, "title": title, "views": 3, "created_at": at,
			"author_id": "6f1c1d1e-0000-4000-8000-000000000001", "price": 12.5,
			"meta": map[string]any{"tags": []string{"a"}}, "blob": []byte{0, 1, 2}, "ttl": "1 day 02:00:00",
		}
	}
	v := mirror.LiveVersion
	apply := func(changes ...mirror.Change) {
		t.Helper()
		if err := sink.Apply(ctx, viaOutbox(t, changes...)); err != nil {
			t.Fatalf("apply: %v", err)
		}
	}

	apply(
		mirror.Change{Op: mirror.OpInsert, Key: "1", Version: v(10), Row: row(1, "first")},
		mirror.Change{Op: mirror.OpUpdate, Key: "1", Version: v(12), Row: row(1, "second")},
		mirror.Change{Op: mirror.OpInsert, Key: "2", Version: v(11), Row: row(2, "doomed")},
	)
	// A replayed batch, an older write arriving late, and a delete.
	apply(
		mirror.Change{Op: mirror.OpInsert, Key: "1", Version: v(10), Row: row(1, "first")},
		mirror.Change{Op: mirror.OpDelete, Key: "2", Version: v(13)},
	)
	// A seed for the deleted key loses to its tombstone; a seed for a
	// key the stream never covered fills it.
	apply(
		mirror.Change{Op: mirror.OpInsert, Key: "2", Version: mirror.SeedVersionAt(at), Row: row(2, "resurrected")},
		mirror.Change{Op: mirror.OpInsert, Key: "3", Version: mirror.SeedVersionAt(at), Row: row(3, "seeded")},
	)

	type doc struct {
		ID       int64
		Title    string
		Views    int32
		Created  time.Time         `drop:"created_at"`
		AuthorID duckdb.UUIDString `drop:"author_id"`
		Price    float64
		Meta     duckdb.JSONDoc
		Blob     []byte
	}
	var got []doc
	q := db.Select().From(docs).Where(mirror.NotDeletedDuckDB(docs)).OrderBy(docs.Col("id"))
	rows, err := q.Rows(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := drops.ScanAll(rows, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Title != "second" || got[1].Title != "seeded" {
		t.Fatalf("mirror holds %+v", got)
	}
	d := got[0]
	if d.Views != 3 || !d.Created.Equal(at) || d.AuthorID != "6f1c1d1e-0000-4000-8000-000000000001" ||
		d.Price != 12.5 || string(d.Meta) != `{"tags":["a"]}` || len(d.Blob) != 3 || d.Blob[2] != 2 {
		t.Errorf("types did not survive the trip: %+v", d)
	}

	var tomb []struct {
		Title   *string
		Deleted bool `drop:"_drops_deleted"`
	}
	rows, err = db.Select(docs.Col("title"), docs.Col(mirror.DeletedColumn)).From(docs).
		Where(duckdb.Eq(docs.Col("id"), 2)).Rows(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := drops.ScanAll(rows, &tomb); err != nil || len(tomb) != 1 || !tomb[0].Deleted || tomb[0].Title != nil {
		t.Errorf("tombstone %+v, %v: a deleted row stays, with no data", tomb, err)
	}

	// Re-inserting after the delete brings the row back.
	apply(mirror.Change{Op: mirror.OpInsert, Key: "2", Version: v(14), Row: row(2, "back")})
	var n int64
	if err := db.Select(duckdb.CountAll()).From(docs).Where(mirror.NotDeletedDuckDB(docs)).ScanOne(ctx, &n); err != nil || n != 3 {
		t.Fatalf("after re-insert %d rows, %v", n, err)
	}
}

func TestDuckDBMirrorEvolvesWithPush(t *testing.T) {
	ctx := context.Background()
	db := openDuckDB(t)
	src := pg.NewTable("events")
	pg.Add(src, pg.BigInt("id").PrimaryKey())
	pg.Add(src, pg.Text("kind").NotNull())
	v1, _ := mirror.DeriveDuckDB(src)
	if _, err := duckdb.Push(ctx, db, duckdb.NewSchema(v1)); err != nil {
		t.Fatal(err)
	}
	pg.Add(src, pg.Integer("weight").NotNull())
	v2, _ := mirror.DeriveDuckDB(src)
	plan, err := duckdb.Push(ctx, db, duckdb.NewSchema(v2))
	if err != nil {
		t.Fatalf("a column added at the source should push cleanly: %v", err)
	}
	if len(plan.Statements) != 1 {
		t.Errorf("plan %v, want one ADD COLUMN", plan.Statements)
	}
}
