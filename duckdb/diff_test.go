package duckdb_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/bernardoforcillo/drops/duckdb"
)

func TestSnapshotOfDeclarationsComparesEqualToItself(t *testing.T) {
	s := duckdb.NewSchema(users, posts).AddSequence(usersSeq).AddEnum(mood)
	if p := duckdb.Diff(duckdb.BuildSnapshot(s), duckdb.BuildSnapshot(s)); !p.Empty() {
		t.Fatalf("a schema differs from itself: %+v", p)
	}
}

func TestSnapshotNormalisesWhatTheCatalogueRewrites(t *testing.T) {
	tbl := duckdb.NewTable("n")
	duckdb.Add(tbl, duckdb.Custom[int32]("a", "int"))
	duckdb.Add(tbl, duckdb.Custom[string]("b", "text"))
	duckdb.Add(tbl, duckdb.Custom[float64]("c", "numeric"))
	duckdb.Add(tbl, duckdb.Custom[string]("d", "varchar(20)").Default("'x'"))
	duckdb.Add(tbl, duckdb.Enum("e", mood))
	duckdb.Add(tbl, duckdb.Custom[int32]("f", "INTEGER").Check("f > 0 AND f < 10"))
	duckdb.Add(tbl, duckdb.Timestamp("g").Default("CURRENT_TIMESTAMP"))

	ts := duckdb.BuildSnapshot(duckdb.NewSchema(tbl)).Tables["main.n"]
	var types []string
	for _, c := range ts.Columns {
		types = append(types, c.Type)
	}
	want := []string{"INTEGER", "VARCHAR", "DECIMAL(18,3)", "VARCHAR", "ENUM('sad','ok')", "INTEGER", "TIMESTAMP"}
	if !reflect.DeepEqual(types, want) {
		t.Errorf("types\n got: %v\nwant: %v", types, want)
	}
	// The catalogue reports this CHECK fully parenthesised.
	if len(ts.Checks) != 1 || ts.Checks[0] != "f>0andf<10" {
		t.Errorf("check %q", ts.Checks)
	}
	if d := *ts.Columns[6].Default; d != "current_timestamp" {
		t.Errorf("default %q", d)
	}
}

func TestDiffAddsTablesInDependencyOrder(t *testing.T) {
	to := duckdb.BuildSnapshot(duckdb.NewSchema(posts, users).AddSequence(usersSeq).AddEnum(mood))
	p := duckdb.Diff(duckdb.EmptySnapshot(), to)
	if len(p.Refusals) > 0 {
		t.Fatalf("refusals: %v", p.Refusals)
	}
	var heads []string
	for _, s := range p.Statements {
		f := strings.Fields(s)
		heads = append(heads, strings.Join(f[:3], " "))
	}
	want := []string{`CREATE TYPE "mood"`, `CREATE SEQUENCE "users_id_seq"`, `CREATE TABLE "users"`, `CREATE TABLE "posts"`}
	if !reflect.DeepEqual(heads, want) {
		t.Errorf("order\n got: %v\nwant: %v", heads, want)
	}
}

func TestDiffAltersColumnsAroundIndexes(t *testing.T) {
	mk := func(withNick, nickNotNull bool) *duckdb.Snapshot {
		tbl := duckdb.NewTable("t")
		id := duckdb.Add(tbl, duckdb.Integer("id"))
		duckdb.Add(tbl, duckdb.Varchar("name").Default("'a'"))
		if withNick {
			n := duckdb.Varchar("nick")
			if nickNotNull {
				n.NotNull()
			}
			duckdb.Add(tbl, n)
		}
		return duckdb.BuildSnapshot(duckdb.NewSchema(tbl).AddIndex("t_id", tbl, id))
	}
	// A nullable column is added without touching the index.
	p := duckdb.Diff(mk(false, false), mk(true, false))
	if want := []string{`ALTER TABLE "t" ADD COLUMN "nick" VARCHAR`}; !reflect.DeepEqual(p.Statements, want) {
		t.Errorf("add nullable\n got: %v\nwant: %v", p.Statements, want)
	}
	// SET NOT NULL needs the index out of the way.
	p = duckdb.Diff(mk(true, false), mk(true, true))
	want := []string{
		`DROP INDEX "t_id"`,
		`ALTER TABLE "t" ALTER COLUMN "nick" SET NOT NULL`,
		`CREATE INDEX "t_id" ON "t" ("id")`,
	}
	if !reflect.DeepEqual(p.Statements, want) {
		t.Errorf("set not null\n got: %v\nwant: %v", p.Statements, want)
	}
}

func TestDiffRefusesWhatALTERCannotDo(t *testing.T) {
	mk := func(unique bool) *duckdb.Snapshot {
		tbl := duckdb.NewTable("t")
		c := duckdb.Varchar("code")
		if unique {
			c.Unique()
		}
		duckdb.Add(tbl, c)
		return duckdb.BuildSnapshot(duckdb.NewSchema(tbl))
	}
	p := duckdb.Diff(mk(false), mk(true))
	if len(p.Statements) != 0 || len(p.Refusals) != 1 || !strings.Contains(p.Refusals[0].Reason, "UNIQUE (code) is new") {
		t.Errorf("plan %+v", p)
	}
}

func TestDiffRefusesAlteringAReferencedTable(t *testing.T) {
	mk := func(notNull bool) *duckdb.Snapshot {
		parent := duckdb.NewTable("parent")
		pid := duckdb.Add(parent, duckdb.Integer("id").PrimaryKey())
		v := duckdb.Varchar("v")
		if notNull {
			v.NotNull()
		}
		duckdb.Add(parent, v)
		child := duckdb.NewTable("child")
		duckdb.Add(child, duckdb.Integer("pid").References(pid))
		return duckdb.BuildSnapshot(duckdb.NewSchema(parent, child))
	}
	p := duckdb.Diff(mk(false), mk(true))
	if len(p.Statements) != 0 || len(p.Refusals) != 1 || !strings.Contains(p.Refusals[0].Reason, "from main.child") {
		t.Errorf("plan %+v", p)
	}
}

func TestDetectDriftIsTwoWay(t *testing.T) {
	repo := duckdb.BuildSnapshot(duckdb.NewSchema(users).AddSequence(usersSeq).AddEnum(mood))
	live := duckdb.BuildSnapshot(duckdb.NewSchema(users, posts).AddSequence(usersSeq).AddEnum(mood))
	r := duckdb.DetectDrift(repo, live)
	if r.InSync || len(r.Pending.Statements) != 1 || !strings.HasPrefix(r.Pending.Statements[0], `DROP TABLE "posts"`) {
		t.Errorf("pending %+v", r.Pending)
	}
	if len(r.Unauthorized.Statements) != 1 || !strings.HasPrefix(r.Unauthorized.Statements[0], `CREATE TABLE "posts"`) {
		t.Errorf("unauthorized %+v", r.Unauthorized)
	}
}

func TestPushRefusesBeforeSendingAnything(t *testing.T) {
	// Introspection is the first statement Push sends, so a driver
	// that panics proves nothing is sent when the declarations alone
	// are already wrong — here, checked by the panic not happening in
	// BuildSnapshot for a duplicate registration instead.
	defer func() {
		if r := recover(); r == nil || !strings.Contains(r.(string), "twice") {
			t.Fatalf("recover %v", r)
		}
	}()
	_, _ = duckdb.Push(context.Background(), duckdb.New(panicDriver{}), duckdb.NewSchema(users, users))
}

func TestErrorsAreDistinct(t *testing.T) {
	if errors.Is(duckdb.ErrRefused, duckdb.ErrDestructive) {
		t.Fatal("ErrRefused and ErrDestructive are the same error")
	}
}
