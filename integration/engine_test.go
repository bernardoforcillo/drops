package integration_test

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/duckdb"
	"github.com/bernardoforcillo/drops/integration"
	"github.com/bernardoforcillo/drops/pg"
	"github.com/bernardoforcillo/drops/sqlite"
)

// The keyset guard takes a different form for each combination of
// direction, nullability and NULL placement, and every form has to
// select the same rows: the ones after the cursor in the ORDER BY the
// server itself applies. So the server is the oracle. The whole table is
// read in order once, and a walk from every row, in both directions, has
// to return what follows it.

// seekRow has ties on every leading column and NULLs in the nullable
// one.
type seekRow struct {
	ID int64  `drop:"id"`
	A  int64  `drop:"a"`
	N  *int64 `drop:"n"`
}

func seekRows() []seekRow {
	var out []seekRow
	for i := int64(1); i <= 24; i++ {
		r := seekRow{ID: i, A: i % 3}
		if i%4 != 0 {
			n := i % 5
			r.N = &n
		}
		out = append(out, r)
	}
	return out
}

func checkSeek(t *testing.T, name string, all []seekRow, page func(from seekRow, forward bool) []seekRow) {
	t.Helper()
	ids := func(rows []seekRow) []int64 {
		out := []int64{}
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}
	for i, from := range all {
		if got, want := ids(page(from, true)), ids(all[i+1:]); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: after row %d: got %v, want %v", name, from.ID, got, want)
		}
		if got, want := ids(page(from, false)), ids(all[:i]); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: before row %d: got %v, want %v", name, from.ID, got, want)
		}
	}
}

func TestPGSeekAgreesWithTheOrdering(t *testing.T) {
	db := openPG(t)
	ctx := context.Background()
	tbl := pg.NewTable(integration.UniqueName(t, "seek"))
	id := pg.Add(tbl, pg.BigInt("id").PrimaryKey())
	a := pg.Add(tbl, pg.BigInt("a").NotNull())
	n := pg.Add(tbl, pg.BigInt("n").Nullable())
	dropPG(t, db, tbl)
	execPG(t, db, pg.CreateTable(tbl))
	for _, r := range seekRows() {
		if _, err := db.Insert(tbl).Row(id.Val(r.ID), a.Val(r.A), n.ValPtr(r.N)).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for bits := 0; bits < 8; bits++ {
		for _, nulls := range []pg.NullsOrdering{pg.NullsDefault, pg.NullsFirst, pg.NullsLast} {
			ka := pg.OrderKey{Col: a, Desc: bits&1 != 0}
			kn := pg.OrderKey{Col: n, Desc: bits&2 != 0, Nulls: nulls}
			ki := pg.OrderKey{Col: id, Desc: bits&4 != 0}
			for lead, keys := range map[string][]pg.OrderKey{"a,n,id": {ka, kn, ki}, "n,a,id": {kn, ka, ki}} {
				spec := pg.NewCursorSpec(keys...)
				var all []seekRow
				if err := db.Select().From(tbl).OrderByCursor(spec).All(ctx, &all); err != nil {
					t.Fatal(err)
				}
				checkSeek(t, fmt.Sprintf("%s %03b %q", lead, bits, nulls), all, func(r seekRow, forward bool) []seekRow {
					vals := []any{r.A, r.N, r.ID}
					if lead[0] == 'n' {
						vals = []any{r.N, r.A, r.ID}
					}
					c, err := pg.EncodeCursor(spec, vals...)
					if err != nil {
						t.Fatal(err)
					}
					q := db.Select().From(tbl).OrderByCursor(spec)
					if forward {
						q.AfterCursor(spec, c)
					} else {
						q.BeforeCursor(spec, c)
					}
					var out []seekRow
					if err := q.All(ctx, &out); err != nil {
						t.Fatal(err)
					}
					return out
				})
			}
		}
	}
}

func TestSQLiteSeekAgreesWithTheOrdering(t *testing.T) {
	db := openSQLite(t)
	ctx := context.Background()
	tbl := sqlite.NewTable("seek")
	id := sqlite.Add(tbl, sqlite.BigInt("id").PrimaryKey())
	a := sqlite.Add(tbl, sqlite.BigInt("a").NotNull())
	n := sqlite.Add(tbl, sqlite.BigInt("n").Nullable())
	exec(t, db, sqlite.CreateTable(tbl))
	for _, r := range seekRows() {
		if _, err := db.Insert(tbl).Values(id.Val(r.ID), a.Val(r.A), n.ValPtr(r.N)).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for bits := 0; bits < 8; bits++ {
		for _, nulls := range []sqlite.NullsOrdering{sqlite.NullsDefault, sqlite.NullsFirst, sqlite.NullsLast} {
			ka := sqlite.OrderKey{Col: a, Desc: bits&1 != 0}
			kn := sqlite.OrderKey{Col: n, Desc: bits&2 != 0, Nulls: nulls}
			ki := sqlite.OrderKey{Col: id, Desc: bits&4 != 0}
			for lead, keys := range map[string][]sqlite.OrderKey{"a,n,id": {ka, kn, ki}, "n,a,id": {kn, ka, ki}} {
				spec := sqlite.NewCursorSpec(keys...)
				var all []seekRow
				if err := db.Select().From(tbl).OrderByCursor(spec).All(ctx, &all); err != nil {
					t.Fatal(err)
				}
				checkSeek(t, fmt.Sprintf("%s %03b %q", lead, bits, nulls), all, func(r seekRow, forward bool) []seekRow {
					vals := []any{r.A, r.N, r.ID}
					if lead[0] == 'n' {
						vals = []any{r.N, r.A, r.ID}
					}
					c, err := sqlite.EncodeCursor(spec, vals...)
					if err != nil {
						t.Fatal(err)
					}
					q := db.Select().From(tbl).OrderByCursor(spec)
					if forward {
						q.AfterCursor(spec, c)
					} else {
						q.BeforeCursor(spec, c)
					}
					var out []seekRow
					if err := q.All(ctx, &out); err != nil {
						t.Fatal(err)
					}
					return out
				})
			}
		}
	}
}

// DuckDB's cursor takes no NULL and only walks forward.
func TestDuckDBSeekAgreesWithTheOrdering(t *testing.T) {
	db := openDuckDB(t)
	ctx := context.Background()
	tbl := duckdb.NewTable("seek")
	id := duckdb.Add(tbl, duckdb.BigInt("id").PrimaryKey())
	a := duckdb.Add(tbl, duckdb.BigInt("a").NotNull())
	duckExec(t, db, duckdb.CreateTable(tbl))
	for _, r := range seekRows() {
		if _, err := db.Insert(tbl).Values(id.Val(r.ID), a.Val(r.A)).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for bits := 0; bits < 4; bits++ {
		spec := duckdb.NewCursorSpec(duckdb.OrderKey{Col: a, Desc: bits&1 != 0}, duckdb.OrderKey{Col: id, Desc: bits&2 != 0})
		var all []seekRow
		if err := db.Select(id, a).From(tbl).OrderByCursor(spec).Scan(ctx, &all); err != nil {
			t.Fatal(err)
		}
		for i, r := range all {
			c, err := duckdb.EncodeCursor(spec, r.A, r.ID)
			if err != nil {
				t.Fatal(err)
			}
			var got []seekRow
			if err := db.Select(id, a).From(tbl).After(spec, c).OrderByCursor(spec).Scan(ctx, &got); err != nil {
				t.Fatal(err)
			}
			if len(got) != len(all)-i-1 || (len(got) > 0 && !reflect.DeepEqual(got, all[i+1:])) {
				t.Errorf("%02b after row %d: got %v, want %v", bits, r.ID, got, all[i+1:])
			}
		}
	}
}

// explainText returns the plan of a rendered statement as text. Only the
// last column is kept: SQLite puts the detail there and PostgreSQL has
// no other.
func explainText(t *testing.T, rows drops.Rows, err error) string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for rows.Next() {
		cells := make([]any, len(cols))
		for i := range cells {
			cells[i] = new(any)
		}
		if err := rows.Scan(cells...); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&b, *cells[len(cells)-1].(*any))
	}
	return b.String()
}

// A page costs the same at any depth only if the guard is the index
// condition. As a filter it returns the same rows after reading every
// earlier page, which no test of the rows can see.
func TestSeekIsAnIndexCondition(t *testing.T) {
	ctx := context.Background()
	t.Run("postgresql", func(t *testing.T) {
		db := openPG(t)
		tbl := pg.NewTable(integration.UniqueName(t, "seekplan"))
		id := pg.Add(tbl, pg.BigInt("id").PrimaryKey())
		a := pg.Add(tbl, pg.BigInt("a").NotNull())
		dropPG(t, db, tbl)
		execPG(t, db, pg.CreateTable(tbl))
		for _, q := range []string{
			fmt.Sprintf(`INSERT INTO %q SELECT g, g/10 FROM generate_series(1, 20000) g`, tbl.Name()),
			fmt.Sprintf(`CREATE INDEX ON %q (a, id)`, tbl.Name()),
			fmt.Sprintf(`CREATE INDEX ON %q (a, id DESC)`, tbl.Name()),
			fmt.Sprintf(`ANALYZE %q`, tbl.Name()),
		} {
			if _, err := db.Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		for _, desc := range []bool{false, true} {
			spec := pg.NewCursorSpec(pg.OrderKey{Col: a}, pg.OrderKey{Col: id, Desc: desc})
			c, _ := pg.EncodeCursor(spec, int64(1900), int64(19005))
			sql, args := db.Select().From(tbl).OrderByCursor(spec).AfterCursor(spec, c).Limit(10).ToSQL()
			rows, err := db.Query(ctx, "EXPLAIN "+sql, args...)
			if plan := explainText(t, rows, err); !strings.Contains(plan, "Index Cond") {
				t.Errorf("desc=%v: the guard is not an index condition:\n%s", desc, plan)
			}
		}
	})
	t.Run("sqlite", func(t *testing.T) {
		db := openSQLite(t)
		tbl := sqlite.NewTable("seekplan")
		id := sqlite.Add(tbl, sqlite.BigInt("id").PrimaryKey())
		a := sqlite.Add(tbl, sqlite.BigInt("a").NotNull())
		exec(t, db, sqlite.CreateTable(tbl))
		exec(t, db, drops.Raw(`CREATE INDEX i1 ON seekplan (a, id)`))
		exec(t, db, drops.Raw(`CREATE INDEX i2 ON seekplan (a, id DESC)`))
		for _, desc := range []bool{false, true} {
			spec := sqlite.NewCursorSpec(sqlite.OrderKey{Col: a}, sqlite.OrderKey{Col: id, Desc: desc})
			c, _ := sqlite.EncodeCursor(spec, int64(1900), int64(19005))
			sql, args := db.Select().From(tbl).OrderByCursor(spec).AfterCursor(spec, c).Limit(10).ToSQL()
			rows, err := db.Query(ctx, "EXPLAIN QUERY PLAN "+sql, args...)
			if plan := explainText(t, rows, err); !strings.Contains(plan, "SEARCH") || strings.Contains(plan, "TEMP B-TREE") {
				t.Errorf("desc=%v: the guard does not seek:\n%s", desc, plan)
			}
		}
	})
}

type perKeyParent struct {
	ID       int64         `drop:"id"`
	Children []perKeyChild `dropRel:"children"`
}

type perKeyChild struct {
	ID       int64  `drop:"id"`
	ParentID int64  `drop:"parentId"`
	Kind     string `drop:"kind"`
}

// The two ways to cap a relation have to hand back the same children.
// The table is the same one both times; only what its Go declaration
// says about the index differs.
func TestPGPerParentLimitFormsAgree(t *testing.T) {
	db := openPG(t)
	ctx := context.Background()
	parentName, childName := integration.UniqueName(t, "pk_parent"), integration.UniqueName(t, "pk_child")
	load := func(indexed, create bool, drv *pg.DB, fn func(*pg.RelConfig, *pg.Table)) []perKeyParent {
		parents, children := pg.NewTable(parentName), pg.NewTable(childName)
		pID := pg.Add(parents, pg.BigInt("id").PrimaryKey())
		pg.Add(children, pg.BigInt("id").PrimaryKey())
		fk := pg.Add(children, pg.Integer("parentId").NotNull())
		pg.Add(children, pg.Text("kind").NotNull())
		pg.NewRelations(parents).HasMany("children", children, pID, fk)
		idx := pg.NewIndex(childName+"_fk", children, fk, children.Col("id"))
		if indexed {
			children.AddIndex(idx)
		}
		if create {
			dropPG(t, db, children)
			dropPG(t, db, parents)
			execPG(t, db, pg.CreateTable(parents))
			execPG(t, db, pg.CreateTable(children))
			execPG(t, db, pg.CreateIndex(idx))
			for _, q := range []string{
				fmt.Sprintf(`INSERT INTO %q SELECT generate_series(1, 7)`, parentName),
				// Parent 7 has no children, and parent 6 fewer than the cap.
				fmt.Sprintf(`INSERT INTO %q SELECT g, 1 + g%%5, CASE WHEN g%%2=0 THEN 'even' ELSE 'odd' END FROM generate_series(1, 60) g`, childName),
				fmt.Sprintf(`INSERT INTO %q VALUES (100, 6, 'odd')`, childName),
			} {
				if _, err := db.Exec(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
		}
		var out []perKeyParent
		if err := drv.Find(parents).OrderBy(pID.Asc()).
			WithRel("children", func(c *pg.RelConfig) { fn(c, children) }).All(ctx, &out); err != nil {
			t.Fatalf("indexed=%v: %v", indexed, err)
		}
		return out
	}
	create := true
	for name, fn := range map[string]func(*pg.RelConfig, *pg.Table){
		"default order": func(c *pg.RelConfig, _ *pg.Table) { c.Limit(3) },
		"descending, offset, filtered": func(c *pg.RelConfig, ch *pg.Table) {
			c.OrderBy(ch.Col("id").Desc()).Limit(2).Offset(1).Where(pg.Eq(ch.Col("kind"), "odd"))
		},
	} {
		window := load(false, create, db, fn)
		create = false
		// Through database/sql and through pgx's own pool, which infer
		// parameter types differently.
		for via, drv := range map[string]*pg.DB{"stdlib": db, "pgxdriver": openPGX(t)} {
			lateral := load(true, false, drv, fn)
			if !reflect.DeepEqual(window, lateral) {
				t.Errorf("%s via %s:\n window  %+v\n lateral %+v", name, via, window, lateral)
			}
		}
		if len(window) != 7 || len(window[0].Children) == 0 || len(window[6].Children) != 0 {
			t.Errorf("%s: the fixture is not testing anything: %+v", name, window)
		}
	}
}
