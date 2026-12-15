package integration_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/duckdb"
)

// eventsTable declares the table the file tests write out and read
// back, fresh per test.
func eventsTable() (*duckdb.Table, *duckdb.Col[int64], *duckdb.Col[string], *duckdb.Col[int32], *duckdb.Col[time.Time]) {
	t := duckdb.NewTable("events")
	id := duckdb.Add(t, duckdb.BigInt("id").PrimaryKey())
	kind := duckdb.Add(t, duckdb.Varchar("kind").NotNull())
	day := duckdb.Add(t, duckdb.Integer("day").NotNull())
	at := duckdb.Add(t, duckdb.TimestampTZ("at").NotNull())
	return t, id, kind, day, at
}

func seedEvents(t *testing.T, db *duckdb.DB) (*duckdb.Table, *duckdb.Col[int64], *duckdb.Col[string], *duckdb.Col[int32], *duckdb.Col[time.Time]) {
	t.Helper()
	ctx := context.Background()
	tbl, id, kind, day, at := eventsTable()
	duckExec(t, db, duckdb.CreateTable(tbl))
	ins := db.Insert(tbl)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := int64(0); i < 10; i++ {
		k := "view"
		if i%3 == 0 {
			k = "click"
		}
		ins.Values(id.Val(i), kind.Val(k), day.Val(int32(i%2)), at.Val(base.Add(time.Duration(i)*time.Hour)))
	}
	if _, err := ins.Exec(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return tbl, id, kind, day, at
}

func TestDuckDBParquetRoundTripThroughTypedHandles(t *testing.T) {
	ctx := context.Background()
	db := openDuckDB(t)
	tbl, _, kind, day, _ := seedEvents(t, db)
	dir := t.TempDir()
	file := filepath.Join(dir, "events.parquet")

	duckExec(t, db, duckdb.CopyTo(db.Select().From(tbl).Where(kind.Eq("view")), file).Parquet().Compression("zstd"))

	// The file is read with the table's own handles.
	type count struct {
		Kind string
		N    int64
	}
	rows, err := drops.All[count](ctx, db.Select(kind, duckdb.As(duckdb.CountAll(), "n")).
		FromExpr(duckdb.ReadParquet(file).Shaped(tbl)).Where(day.Eq(1)).GroupBy(kind))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(rows) != 1 || rows[0].Kind != "view" || rows[0].N != 3 {
		t.Fatalf("rows %+v", rows)
	}

	// Into a second table by name, from the file.
	other := duckdb.NewTable("events_copy")
	oid := duckdb.Add(other, duckdb.BigInt("id"))
	duckdb.Add(other, duckdb.Varchar("kind"))
	duckExec(t, db, duckdb.CreateTable(other))
	res, err := db.Insert(other).FromQueryByName(duckdb.Select(drops.Raw("id"), drops.Raw("kind")).
		FromExpr(duckdb.ReadParquet(file))).Exec(ctx)
	if err != nil {
		t.Fatalf("insert by name: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 6 {
		t.Errorf("inserted %d rows, want 6", n)
	}
	var max int64
	if err := db.Select(duckdb.Max(oid)).From(other).ScanOne(ctx, &max); err != nil || max != 8 {
		t.Errorf("max id %d %v", max, err)
	}
}

func TestDuckDBPartitionedWriteReadsBackAsHiveColumns(t *testing.T) {
	ctx := context.Background()
	db := openDuckDB(t)
	tbl, _, _, day, _ := seedEvents(t, db)
	dir := filepath.Join(t.TempDir(), "by_day")

	duckExec(t, db, duckdb.CopyTo(tbl, dir).Parquet().PartitionBy(day).Overwrite())

	src := duckdb.ReadParquet(filepath.Join(dir, "**", "*.parquet")).HivePartitioning().Filename().As("e")
	var days []int64
	if err := db.Select(src.Col("day")).Distinct().FromExpr(src).OrderBy(src.Col("day")).Scan(ctx, &days); err != nil {
		t.Fatalf("read partitions: %v", err)
	}
	if len(days) != 2 || days[0] != 0 || days[1] != 1 {
		t.Fatalf("partitions %v", days)
	}
	var files []string
	if err := db.Select(src.Col("filename")).FromExpr(src).Scan(ctx, &files); err != nil || len(files) != 10 ||
		!strings.Contains(files[0], "day=") {
		t.Fatalf("filenames %v %v", files, err)
	}
	var n int64
	if err := db.Select(duckdb.CountAll()).FromExpr(src).Where(duckdb.Eq(src.Col("day"), 0)).ScanOne(ctx, &n); err != nil || n != 5 {
		t.Fatalf("hive column filter: %d %v", n, err)
	}
}

func TestDuckDBCSVCopyFromAndReadCSV(t *testing.T) {
	ctx := context.Background()
	db := openDuckDB(t)
	tbl, id, kind, _, _ := seedEvents(t, db)
	file := filepath.Join(t.TempDir(), "events.csv")
	duckExec(t, db, duckdb.CopyTo(db.Select(id, kind).From(tbl), file).CSV().Header(true).Delimiter("|"))

	src := duckdb.ReadCSV(file).Header(true).Delim("|").
		Option("columns", map[string]string{"id": "BIGINT", "kind": "VARCHAR"}).As("c")
	var kinds []string
	if err := db.Select(src.Col("kind")).FromExpr(src).Where(duckdb.Lt(src.Col("id"), 2)).
		OrderBy(src.Col("id")).Scan(ctx, &kinds); err != nil {
		t.Fatalf("read_csv: %v", err)
	}
	if len(kinds) != 2 || kinds[0] != "click" {
		t.Fatalf("kinds %v", kinds)
	}

	dst := duckdb.NewTable("loaded")
	duckdb.Add(dst, duckdb.BigInt("id"))
	duckdb.Add(dst, duckdb.Varchar("kind"))
	duckExec(t, db, duckdb.CreateTable(dst))
	duckExec(t, db, duckdb.CopyFrom(dst, file).Header(true).Delimiter("|"))
	var n int64
	if err := db.Select(duckdb.CountAll()).From(dst).ScanOne(ctx, &n); err != nil || n != 10 {
		t.Fatalf("COPY FROM loaded %d %v", n, err)
	}
}

func TestDuckDBAttachAnotherDatabase(t *testing.T) {
	ctx := context.Background()
	db := openDuckDB(t)
	path := filepath.Join(t.TempDir(), "archive.duckdb")
	duckExec(t, db, duckdb.Attach(path, "archive"))

	remote := duckdb.NewCatalogTable("archive", "", "notes")
	id := duckdb.Add(remote, duckdb.Integer("id").PrimaryKey())
	body := duckdb.Add(remote, duckdb.Varchar("body"))
	duckExec(t, db, duckdb.CreateTable(remote))
	if _, err := db.Insert(remote).Values(id.Val(1), body.Val("kept")).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	// A table of the attached database is not part of the current
	// one's snapshot.
	live, err := duckdb.Introspect(ctx, db)
	if err != nil || len(live.Tables) != 0 {
		t.Fatalf("introspect saw the attached database: %v %+v", err, live.Tables)
	}
	duckExec(t, db, duckdb.Detach("archive"))
	duckExec(t, db, duckdb.Attach(path, "again", duckdb.ReadOnly()))
	again := duckdb.NewCatalogTable("again", "", "notes")
	againBody := duckdb.Add(again, duckdb.Varchar("body"))
	var got string
	if err := db.Select(againBody).From(again).ScanOne(ctx, &got); err != nil || got != "kept" {
		t.Fatalf("read back %q %v", got, err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO "again"."main"."notes" VALUES (2, 'x')`); err == nil {
		t.Error("a read-only attachment took a write")
	}
}

func TestDuckDBNestedTypesRoundTripAndPushCleanly(t *testing.T) {
	ctx := context.Background()
	db := openDuckDB(t)
	tbl := duckdb.NewTable("profiles")
	id := duckdb.Add(tbl, duckdb.Integer("id").PrimaryKey())
	tags := duckdb.Add(tbl, duckdb.List("tags", duckdb.Varchar).Nullable())
	scores := duckdb.Add(tbl, duckdb.List("scores", duckdb.BigInt).Nullable())
	vec := duckdb.Add(tbl, duckdb.Array("vec", duckdb.Float, 3).Nullable())
	attrs := duckdb.Add(tbl, duckdb.Map("attrs", duckdb.Varchar, duckdb.BigInt).Nullable())
	loc := duckdb.Add(tbl, duckdb.Struct("loc", duckdb.Field("lat", "DOUBLE"), duckdb.Field("Place Name", "VARCHAR")).Nullable())
	s := duckdb.NewSchema(tbl)

	if _, err := duckdb.Push(ctx, db, s); err != nil {
		t.Fatalf("push: %v", err)
	}
	// The catalogue's spelling of every nested type has to compare
	// equal to the declaration's.
	if rep, err := duckdb.CheckDrift(ctx, db, s); err != nil || !rep.InSync {
		t.Fatalf("drift: %v\n%+v", err, rep)
	}

	_, err := db.Insert(tbl).Values(
		id.Val(1),
		tags.Val(duckdb.ListOf[string]{"go", "sql"}),
		scores.Val(duckdb.ListOf[int64]{7, 9}),
		vec.Val(duckdb.ListOf[float32]{1, 2, 3}),
		attrs.Val(duckdb.MapOf[string, int64]{"b": 2, "a": 1}),
		loc.Val(duckdb.StructOf{"Place Name": "Rome", "lat": 41.9}),
	).Exec(ctx)
	if err != nil {
		t.Fatalf("insert: %v", err)
	}

	type profile struct {
		ID     int32
		Tags   duckdb.ListOf[string]
		Scores duckdb.ListOf[int64]
		Vec    duckdb.ListOf[float32]
		Attrs  duckdb.MapOf[string, int64]
		Loc    duckdb.StructOf
	}
	got, err := duckdb.NewEntity[profile](tbl).Get(db, ctx, int32(1))
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got.Tags) != 2 || got.Tags[1] != "sql" || got.Scores[0] != 7 || got.Vec[2] != 3 ||
		got.Attrs["b"] != 2 || got.Loc["Place Name"] != "Rome" {
		t.Fatalf("round trip %+v", got)
	}

	var hits []int32
	err = db.Select(id).From(tbl).Where(duckdb.ListContains(tags, "go"), duckdb.Eq(duckdb.MapGet(attrs, "a"), 1),
		duckdb.Gt(duckdb.StructExtract(loc, "lat"), 40)).Scan(ctx, &hits)
	if err != nil || len(hits) != 1 {
		t.Fatalf("nested predicates %v %v", hits, err)
	}
	var tagRows []string
	if err := db.Select(duckdb.Unnest(tags)).From(tbl).Scan(ctx, &tagRows); err != nil || len(tagRows) != 2 {
		t.Fatalf("unnest %v %v", tagRows, err)
	}
}

func TestDuckDBSampleAndSummarize(t *testing.T) {
	ctx := context.Background()
	db := openDuckDB(t)
	tbl, id, _, _, _ := seedEvents(t, db)
	var ids []int64
	if err := db.Select(id).From(tbl).SampleRows(4).Scan(ctx, &ids); err != nil || len(ids) != 4 {
		t.Fatalf("sample %v %v", ids, err)
	}
	rows, err := db.QueryExpr(ctx, duckdb.Summarize(tbl))
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	type summary struct {
		ColumnName string `drop:"column_name"`
		ColumnType string `drop:"column_type"`
	}
	var cols []summary
	if err := drops.ScanAll(rows, &cols); err != nil || len(cols) != 4 || cols[0].ColumnName != "id" {
		t.Fatalf("summary %+v %v", cols, err)
	}
}
