package duckdb_test

import (
	"testing"

	"github.com/bernardoforcillo/drops/duckdb"
)

func TestFileSourceBindsPathsAndWritesOptionsAsLiterals(t *testing.T) {
	src := duckdb.ReadCSV("a.csv", "b.csv").Header(true).Delim("|").
		Option("columns", map[string]string{"id": "BIGINT", "name": "VARCHAR"}).As("f")
	expectSQL(t, duckdb.Select(src.Col("id")).FromExpr(src),
		`SELECT "f"."id" FROM read_csv([$1, $2], header = true, delim = '|', columns = {'id': 'BIGINT', 'name': 'VARCHAR'}) AS "f"`,
		"a.csv", "b.csv")
}

func TestShapedLetsATablesHandlesReadAFile(t *testing.T) {
	expectSQL(t, duckdb.Select(email).FromExpr(duckdb.ReadParquet("u.parquet").HivePartitioning().Shaped(users)).
		Where(score.Gt(1)),
		`SELECT "users"."email" FROM read_parquet($1, hive_partitioning = true) AS "users" WHERE ("users"."score" > $2)`,
		"u.parquet", float64(1))
}

func TestOptionNamesMustBeIdentifiers(t *testing.T) {
	mustPanic(t, "not a plain identifier", func() { duckdb.ReadCSV("x").Option("header = true, x", true) })
	mustPanic(t, "no literal form", func() { duckdb.ReadCSV("x").Option("header", struct{}{}) })
}

func TestCopy(t *testing.T) {
	expectSQL(t, duckdb.CopyTo(posts, "out").Parquet().Compression("zstd").Overwrite().PartitionBy(postUID),
		`COPY "posts" TO $1 (FORMAT 'parquet', COMPRESSION 'zstd', OVERWRITE true, PARTITION_BY ("user_id"))`, "out")
	expectSQL(t, duckdb.CopyTo(duckdb.Select(title).From(posts).Where(postID.Gt(3)), "t.csv").CSV().Header(true),
		`COPY (SELECT "posts"."title" FROM "posts" WHERE ("posts"."id" > $1)) TO $2 (FORMAT 'csv', HEADER true)`,
		int32(3), "t.csv")
	expectSQL(t, duckdb.CopyFrom(posts, "in.csv").Header(true), `COPY "posts" FROM $1 (HEADER true)`, "in.csv")
}

func TestAttachAndCatalogTables(t *testing.T) {
	expectSQL(t, duckdb.Attach("other.db", "other", duckdb.ReadOnly(), duckdb.AttachType("sqlite")),
		`ATTACH $1 AS "other" (TYPE sqlite, READ_ONLY)`, "other.db")
	expectSQL(t, duckdb.Detach("other"), `DETACH "other"`)
	remote := duckdb.NewCatalogTable("other", "", "events")
	k := duckdb.Add(remote, duckdb.Varchar("kind"))
	expectSQL(t, duckdb.Select(k).From(remote), `SELECT "other"."main"."events"."kind" FROM "other"."main"."events"`)
}

func TestInsertByNameAndSample(t *testing.T) {
	db := duckdb.New(nil)
	expectSQL(t, db.Insert(posts).FromQueryByName(duckdb.Select().FromExpr(duckdb.ReadParquet("p.parquet"))),
		`INSERT INTO "posts" BY NAME SELECT * FROM read_parquet($1)`, "p.parquet")
	expectSQL(t, db.Select().From(posts).SampleRows(10), `SELECT * FROM "posts" USING SAMPLE 10 ROWS`)
	expectSQL(t, db.Select().From(posts).SamplePercent(2.5), `SELECT * FROM "posts" USING SAMPLE 2.5 PERCENT (bernoulli)`)
}

func TestNestedColumns(t *testing.T) {
	tbl := duckdb.NewTable("nested")
	tags := duckdb.Add(tbl, duckdb.List("tags", duckdb.Varchar))
	vec := duckdb.Add(tbl, duckdb.Array("vec", duckdb.Float, 3))
	attrs := duckdb.Add(tbl, duckdb.Map("attrs", duckdb.Varchar, duckdb.BigInt))
	loc := duckdb.Add(tbl, duckdb.Struct("loc", duckdb.Field("lat", "DOUBLE"), duckdb.Field("lon", "DOUBLE")))
	expectSQL(t, duckdb.CreateTable(tbl),
		`CREATE TABLE "nested" ("tags" VARCHAR[], "vec" FLOAT[3], "attrs" MAP(VARCHAR, BIGINT), "loc" STRUCT("lat" DOUBLE, "lon" DOUBLE))`)

	// A MAP and a STRUCT are written as literals with bound leaves; the
	// STRUCT in the column's field order whatever the map's.
	expectSQL(t, duckdb.New(nil).Insert(tbl).Values(
		tags.Val(duckdb.ListOf[string]{"a"}),
		attrs.Val(duckdb.MapOf[string, int64]{"b": 2, "a": 1}),
		loc.Val(duckdb.StructOf{"lon": 2.0, "lat": 1.0}),
	),
		`INSERT INTO "nested" ("tags", "attrs", "loc") VALUES ($1, MAP {$2: $3, $4: $5}, {'lat': $6, 'lon': $7})`,
		duckdb.ListOf[string]{"a"}, "a", int64(1), "b", int64(2), 1.0, 2.0)
	_ = vec

	mustPanic(t, `no field "alt"`, func() {
		duckdb.ToSQL(duckdb.New(nil).Insert(tbl).Values(loc.Val(duckdb.StructOf{"alt": 1})))
	})
}

func TestListOfScansWhatTheDriverProduces(t *testing.T) {
	var l duckdb.ListOf[int64]
	if err := l.Scan([]any{int32(1), int64(2), nil}); err != nil || len(l) != 3 || l[1] != 2 {
		t.Fatalf("%v %v", l, err)
	}
	var nested duckdb.ListOf[duckdb.ListOf[string]]
	if err := nested.Scan([]any{[]any{"a", "b"}, []any{}}); err != nil || nested[0][1] != "b" {
		t.Fatalf("%v %v", nested, err)
	}
	var bad duckdb.ListOf[int64]
	if err := bad.Scan([]any{"x"}); err == nil {
		t.Fatal("a string converted to an int64")
	}
	var m duckdb.MapOf[string, int64]
	if err := m.Scan(map[any]any{"k": int32(3)}); err != nil || m["k"] != 3 {
		t.Fatalf("%v %v", m, err)
	}
}
