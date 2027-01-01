package duckdb_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/duckdb"
)

func filteredTables() (*duckdb.Table, *duckdb.Col[int64], *duckdb.Col[bool], duckdb.SoftDeleteCols, *duckdb.Table, *duckdb.Col[int64]) {
	docs := duckdb.NewTable("docs")
	id := duckdb.Add(docs, duckdb.BigInt("id").PrimaryKey())
	pub := duckdb.Add(docs, duckdb.Boolean("published").NotNull())
	sd := duckdb.SoftDelete(docs)
	docs.AddFilter("published", func(t *duckdb.Table) drops.Expression { return pub.Of(t).Eq(true) })
	notes := duckdb.NewTable("notes")
	docID := duckdb.Add(notes, duckdb.BigInt("doc_id").NotNull())
	return docs, id, pub, sd, notes, docID
}

func TestFiltersLeadTheWhereAndRideTheJoin(t *testing.T) {
	docs, id, _, _, notes, docID := filteredTables()
	cases := map[string]struct {
		q    interface{ ToSQL() (string, []any) }
		want string
	}{
		"from": {duckdb.Select(id).From(docs).Where(id.Gt(3)),
			`SELECT "docs"."id" FROM "docs" WHERE (("docs"."deletedAt" IS NULL) AND ("docs"."published" = $1) AND ("docs"."id" > $2))`},
		"ignore one": {duckdb.Select(id).From(docs).IgnoreFilters(duckdb.FilterSoftDelete),
			`SELECT "docs"."id" FROM "docs" WHERE ("docs"."published" = $1)`},
		"unscoped": {duckdb.Select(id).From(docs).Unscoped(),
			`SELECT "docs"."id" FROM "docs"`},
		"left join": {duckdb.Select(docID).From(notes).LeftJoin(docs, duckdb.Eq(id, docID)),
			`SELECT "notes"."doc_id" FROM "notes" LEFT JOIN "docs" ON (("docs"."id" = "notes"."doc_id") AND ("docs"."deletedAt" IS NULL) AND ("docs"."published" = $1))`},
		"alias": {duckdb.Select().From(docs.As("d")).IgnoreFilters("published"),
			`SELECT * FROM "docs" AS "d" WHERE ("d"."deletedAt" IS NULL)`},
		"cross join": {duckdb.Select(docID).From(notes).CrossJoin(docs).IgnoreFilters("published"),
			`SELECT "notes"."doc_id" FROM "notes" CROSS JOIN "docs" WHERE ("docs"."deletedAt" IS NULL)`},
	}
	for name, c := range cases {
		if got, _ := c.q.ToSQL(); got != c.want {
			t.Errorf("%s\n got: %s\nwant: %s", name, got, c.want)
		}
	}
}

func TestFiltersReachWritesButDoNotBoundThem(t *testing.T) {
	docs, id, pub, _, _, _ := filteredTables()
	db := duckdb.New(panicDriver{})
	sql, _ := db.Update(docs).Set(pub.Val(false)).Where(id.Eq(1)).IgnoreFilters("published").ToSQL()
	if want := `UPDATE "docs" SET "published" = $1 WHERE (("docs"."deletedAt" IS NULL) AND ("docs"."id" = $2))`; sql != want {
		t.Errorf("update\n got: %s\nwant: %s", sql, want)
	}
	sql, _ = db.Delete(docs).Where(id.Eq(1)).Unscoped().ToSQL()
	if want := `DELETE FROM "docs" WHERE ("docs"."id" = $1)`; sql != want {
		t.Errorf("delete\n got: %s\nwant: %s", sql, want)
	}
	// A filter is not the WHERE an UPDATE has to have.
	if _, err := db.Update(docs).Set(pub.Val(false)).Exec(context.Background()); !errors.Is(err, duckdb.ErrUnboundedWrite) {
		t.Errorf("filtered UPDATE without WHERE: %v", err)
	}
}

func TestFilterDeclaredAfterAnAliasReachesIt(t *testing.T) {
	tbl := duckdb.NewTable("t")
	c := duckdb.Add(tbl, duckdb.Integer("c"))
	alias := tbl.As("a")
	tbl.AddFilter("pos", func(at *duckdb.Table) drops.Expression { return c.Of(at).Gt(0) })
	if sql, _ := duckdb.Select().From(alias).ToSQL(); !strings.Contains(sql, `WHERE ("a"."c" > $1)`) {
		t.Errorf("alias missed the filter: %s", sql)
	}
}

func TestSoftDeleteColumnIsManaged(t *testing.T) {
	docs, _, _, _, _, _ := filteredTables()
	type doc struct {
		ID        int64
		Published bool
	}
	duckdb.NewEntity[doc](docs) // must not panic over deletedAt
}

func TestCursorRoundTripsTypedValues(t *testing.T) {
	tbl := duckdb.NewTable("t")
	a := duckdb.Add(tbl, duckdb.TimestampTZ("a"))
	b := duckdb.Add(tbl, duckdb.BigInt("b"))
	spec := duckdb.NewCursorSpec(duckdb.KeyDesc(a), duckdb.KeyAsc(b))
	at := time.Date(2026, 1, 2, 3, 4, 5, 6000, time.UTC)
	c, err := duckdb.EncodeCursor(spec, at, int64(9))
	if err != nil {
		t.Fatal(err)
	}
	vals, err := c.Decode()
	if err != nil || !vals[0].(time.Time).Equal(at) || vals[1] != int64(9) {
		t.Fatalf("decoded %v %v", vals, err)
	}
	sql, args := duckdb.Select(b).From(tbl).After(spec, c).OrderByCursor(spec).ToSQL()
	want := `SELECT "t"."b" FROM "t" WHERE (("t"."a" <= $1) AND (("t"."a" < $2) OR (("t"."a" = $3) AND ("t"."b" > $4)))) ORDER BY "t"."a" DESC, "t"."b" ASC`
	if sql != want || len(args) != 4 {
		t.Errorf("keyset\n got: %s %v\nwant: %s", sql, args, want)
	}
	if _, err := duckdb.EncodeCursor(spec, nil, int64(1)); !errors.Is(err, duckdb.ErrBadCursor) {
		t.Errorf("a NULL key was encoded: %v", err)
	}
	_, err = duckdb.New(panicDriver{}).Select(b).From(tbl).After(spec, "!!").Rows(context.Background())
	if !errors.Is(err, duckdb.ErrBadCursor) {
		t.Errorf("a bad cursor reached the driver: %v", err)
	}
}

func TestIsConflictMatchesDuckDBsMessage(t *testing.T) {
	if !duckdb.IsConflict(errors.New("TransactionContext Error: Conflict on update!")) {
		t.Error("the update conflict was not recognised")
	}
	// What DuckLake reports, verbatim, when another process committed first.
	if !duckdb.IsConflict(errors.New("TransactionContext Error: Failed to commit: Failed to commit DuckLake transaction.\n" +
		`Transaction conflict - attempting to insert into table with index "2" - but another transaction has deleted inlined data from it`)) {
		t.Error("the DuckLake conflict was not recognised")
	}
	if duckdb.IsConflict(errors.New("TransactionContext Error: Failed to commit: Failed to commit DuckLake transaction.\nconnection refused")) {
		t.Error("a DuckLake commit that failed for another reason is not a conflict")
	}
	if duckdb.IsConflict(errors.New(`TransactionContext Error: Failed to commit: PRIMARY KEY or UNIQUE constraint violation: duplicate key "5"`)) {
		t.Error("a duplicate key is not a conflict a retry can cure")
	}
}

type flakyTx struct{ drops.Tx }

func (flakyTx) Exec(context.Context, string, ...any) (drops.Result, error) { return nil, nil }
func (flakyTx) Commit(context.Context) error                               { return nil }
func (flakyTx) Rollback(context.Context) error                             { return nil }

type txDriver struct{ panicDriver }

func (txDriver) Begin(context.Context) (drops.Tx, error) { return flakyTx{}, nil }

func TestInTxRetriesOnlyWhatThePolicyNames(t *testing.T) {
	ctx := context.Background()
	conflict := errors.New("TransactionContext Error: Conflict on update!")
	db := duckdb.New(txDriver{}).WithRetry(duckdb.RetryPolicy{MaxAttempts: 3, Errors: []error{duckdb.ErrConflict}})
	runs := 0
	err := db.InTx(ctx, func(*duckdb.DB) error { runs++; return conflict })
	if runs != 3 || !errors.Is(err, conflict) {
		t.Errorf("conflict: %d runs, %v", runs, err)
	}
	runs = 0
	other := errors.New("boom")
	_ = db.InTx(ctx, func(*duckdb.DB) error { runs++; return other })
	if runs != 1 {
		t.Errorf("a non-retryable error ran %d times", runs)
	}
	runs = 0
	_ = db.InTx(ctx, func(inner *duckdb.DB) error {
		return inner.InTx(ctx, func(*duckdb.DB) error { runs++; return conflict })
	})
	if runs != 3 {
		t.Errorf("nested InTx: %d runs, want the outer retry only", runs)
	}
}

// AND binds tighter than OR, so a caller's disjunction joined bare to
// the predicate beside it used to swallow it.
func TestConjunctionBracketsACallersDisjunction(t *testing.T) {
	tbl := duckdb.NewTable("t")
	a := duckdb.Add(tbl, duckdb.BigInt("a"))
	sql, _ := duckdb.Select(a).From(tbl).Where(drops.Raw("x OR y"), a.Eq(7)).ToSQL()
	want := `SELECT "t"."a" FROM "t" WHERE ((x OR y) AND ("t"."a" = $1))`
	if sql != want {
		t.Errorf("got  %s\nwant %s", sql, want)
	}
}
