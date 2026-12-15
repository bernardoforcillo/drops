package integration_test

import (
	"context"
	"database/sql"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/duckdb"
	"github.com/bernardoforcillo/drops/stdlib"
)

// DuckDB is embedded, like SQLite: every test opens its own in-memory
// database, and the suite needs no server.

func openDuckDB(t *testing.T) *duckdb.DB {
	t.Helper()
	sqlDB, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// One connection: an in-memory DuckDB database is per connector,
	// but pinning the pool keeps a transaction and the statements
	// around it on the same connection without relying on that.
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return duckdb.New(stdlib.New(sqlDB))
}

func duckExec(t *testing.T, db *duckdb.DB, e drops.Expression) {
	t.Helper()
	if _, err := db.ExecExpr(context.Background(), e); err != nil {
		text, args := duckdb.ToSQL(e)
		t.Fatalf("DuckDB rejected the statement: %v\n%s\nargs: %v", err, text, args)
	}
}

// Every type constructor, in one table the engine has to accept, with
// a row that has to come back as the Go type the column promises.
func TestDuckDBEveryColumnTypeRoundTrips(t *testing.T) {
	ctx := context.Background()
	db := openDuckDB(t)
	e := duckdb.NewEnum("level", "low", "high")
	tbl := duckdb.NewTable("kitchen_sink")
	id := duckdb.Add(tbl, duckdb.Integer("id").PrimaryKey())
	b := duckdb.Add(tbl, duckdb.Boolean("b"))
	i8 := duckdb.Add(tbl, duckdb.TinyInt("i8"))
	i16 := duckdb.Add(tbl, duckdb.SmallInt("i16"))
	i64 := duckdb.Add(tbl, duckdb.BigInt("i64"))
	hi := duckdb.Add(tbl, duckdb.HugeInt("hi"))
	u8 := duckdb.Add(tbl, duckdb.UTinyInt("u8"))
	u16 := duckdb.Add(tbl, duckdb.USmallInt("u16"))
	u32 := duckdb.Add(tbl, duckdb.UInteger("u32"))
	u64 := duckdb.Add(tbl, duckdb.UBigInt("u64"))
	f32 := duckdb.Add(tbl, duckdb.Float("f32"))
	f64 := duckdb.Add(tbl, duckdb.Double("f64"))
	dec := duckdb.Add(tbl, duckdb.Decimal("dec", 12, 4))
	vc := duckdb.Add(tbl, duckdb.Varchar("vc"))
	tx := duckdb.Add(tbl, duckdb.Text("tx"))
	bl := duckdb.Add(tbl, duckdb.Blob("bl"))
	d := duckdb.Add(tbl, duckdb.Date("d"))
	ts := duckdb.Add(tbl, duckdb.Timestamp("ts"))
	tz := duckdb.Add(tbl, duckdb.TimestampTZ("tz"))
	uu := duckdb.Add(tbl, duckdb.UUID("uu"))
	js := duckdb.Add(tbl, duckdb.JSON("js"))
	en := duckdb.Add(tbl, duckdb.Enum("en", e))
	tags := duckdb.Add(tbl, duckdb.Custom[[]any]("tags", "VARCHAR[]"))

	duckExec(t, db, duckdb.CreateEnum(e))
	duckExec(t, db, duckdb.CreateTable(tbl))

	day := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	huge, _ := new(big.Int).SetString("170141183460469231731687303715884105727", 10)
	_, err := db.Insert(tbl).Values(
		id.Val(1), b.Val(true), i8.Val(-8), i16.Val(-16), i64.Val(-64), hi.Val(huge),
		u8.Val(8), u16.Val(16), u32.Val(32), u64.Val(1<<62),
		f32.Val(1.5), f64.Val(2.25), dec.Val(12.3456), vc.Val("v"), tx.Val("t"), bl.Val([]byte{0, 1, 2}),
		d.Val(day), ts.Val(at), tz.Val(at), uu.Val("4b3c2a1e-0000-4000-8000-000000000001"),
		js.Val(duckdb.JSONOf(map[string]any{"k": []int{1, 2}})), en.Val("high"), tags.Val([]any{"a", "b"}),
	).Exec(ctx)
	if err != nil {
		t.Fatalf("insert: %v", err)
	}

	type sink struct {
		ID   int32
		B    bool
		I8   int8
		I16  int16
		I64  int64
		Hi   *big.Int
		U8   uint8
		U16  uint16
		U32  uint32
		U64  uint64
		F32  float32
		F64  float64
		Dec  float64
		Vc   string
		Tx   string
		Bl   []byte
		D    time.Time
		TS   time.Time `drop:"ts"`
		Tz   time.Time
		Uu   duckdb.UUIDString
		Js   duckdb.JSONDoc
		En   string
		Tags []any
	}
	got, err := duckdb.NewEntity[sink](tbl, duckdb.AllowAnyNullableColumn()).Get(db, ctx, int32(1))
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Hi.Cmp(huge) != 0 || got.U64 != 1<<62 || got.Dec != 12.3456 || got.En != "high" {
		t.Errorf("numbers/enum: %+v", got)
	}
	if got.Uu != "4b3c2a1e-0000-4000-8000-000000000001" {
		t.Errorf("uuid %q", got.Uu)
	}
	var doc map[string][]int
	if err := got.Js.Unmarshal(&doc); err != nil || len(doc["k"]) != 2 {
		t.Errorf("json %s: %v", got.Js, err)
	}
	if !got.D.Equal(day) || !got.TS.Equal(at) || !got.Tz.Equal(at) {
		t.Errorf("times %v %v %v", got.D, got.TS, got.Tz)
	}
	if len(got.Tags) != 2 || got.Tags[0] != "a" {
		t.Errorf("list %v", got.Tags)
	}
}

var (
	duckUsersSeq = duckdb.NewSequence("users_id_seq")
	duckMood     = duckdb.NewEnum("mood", "sad", "ok", "happy")
)

type duckFixture struct {
	schema  *duckdb.Schema
	users   *duckdb.Table
	userID  *duckdb.Col[int64]
	email   *duckdb.Col[string]
	score   *duckdb.Col[float64]
	mood    *duckdb.Col[string]
	created *duckdb.Col[time.Time]
	posts   *duckdb.Table
	postID  *duckdb.Col[int32]
	postUID *duckdb.Col[int64]
	title   *duckdb.Col[string]
}

// newDuckFixture declares a fresh copy of the test schema, so a test
// that evolves it does not change what the next one sees.
func newDuckFixture() *duckFixture {
	f := &duckFixture{}
	f.users = duckdb.NewTable("users")
	f.userID = duckdb.Add(f.users, duckdb.BigInt("id").PrimaryKey().DefaultNextval(duckUsersSeq))
	f.email = duckdb.Add(f.users, duckdb.Varchar("email").NotNull().Unique())
	f.score = duckdb.Add(f.users, duckdb.Decimal("score", 10, 2).NotNull().Default("0"))
	f.mood = duckdb.Add(f.users, duckdb.Enum("mood", duckMood).Nullable())
	f.created = duckdb.Add(f.users, duckdb.TimestampTZ("created").NotNull().Default("current_timestamp"))

	f.posts = duckdb.NewTable("posts").AddCheck("title_nonempty", "length(title) > 0 AND length(title) < 200")
	f.postID = duckdb.Add(f.posts, duckdb.Integer("id").PrimaryKey())
	f.postUID = duckdb.Add(f.posts, duckdb.BigInt("user_id").NotNull().References(f.userID))
	f.title = duckdb.Add(f.posts, duckdb.Varchar("title").NotNull())

	f.schema = duckdb.NewSchema(f.posts, f.users).AddSequence(duckUsersSeq).AddEnum(duckMood).
		AddIndex("posts_title_idx", f.posts, f.title)
	return f
}

func TestDuckDBPushIsIdempotentAndInSync(t *testing.T) {
	ctx := context.Background()
	db := openDuckDB(t)
	f := newDuckFixture()

	plan, err := duckdb.Push(ctx, db, f.schema)
	if err != nil {
		t.Fatalf("push: %v\n%+v", err, plan)
	}
	if len(plan.Statements) != 5 {
		t.Errorf("first push ran %d statements: %v", len(plan.Statements), plan.Statements)
	}
	// What the catalogue reports back has to compare equal to the
	// declarations, or every later push would re-plan the same change.
	plan, err = duckdb.Push(ctx, db, f.schema)
	if err != nil || !plan.Empty() {
		t.Fatalf("second push is not a no-op: %v\n%+v", err, plan)
	}
	rep, err := duckdb.CheckDrift(ctx, db, f.schema)
	if err != nil || !rep.InSync {
		t.Fatalf("drift after push: %v\n%+v", err, rep)
	}
}

func TestDuckDBEntityAndBuilders(t *testing.T) {
	ctx := context.Background()
	db := openDuckDB(t)
	f := newDuckFixture()
	if _, err := duckdb.Push(ctx, db, f.schema); err != nil {
		t.Fatal(err)
	}

	type user struct {
		ID      int64
		Email   string
		Score   float64
		Mood    *string
		Created time.Time
	}
	users := duckdb.NewEntity[user](f.users)
	u := user{Email: "a@example.com"}
	if err := users.Create(db, ctx, &u); err != nil {
		t.Fatalf("create: %v", err)
	}
	// The key, the DEFAULT 0 and the timestamp were filled by the
	// database and read back.
	if u.ID != 1 || u.Created.IsZero() {
		t.Fatalf("create did not read back what the database filled: %+v", u)
	}
	happy := "happy"
	u.Score, u.Mood = 12.5, &happy
	if err := users.Update(db, ctx, &u); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, err := users.Get(db, ctx, u.ID)
	if err != nil || got.Score != 12.5 || got.Mood == nil || *got.Mood != "happy" {
		t.Fatalf("get %+v %v", got, err)
	}
	if _, err := users.Get(db, ctx, int64(99)); !errors.Is(err, duckdb.ErrNoRows) {
		t.Errorf("missing row: %v", err)
	}
	if err := users.Update(db, ctx, &user{ID: 99, Email: "x"}); !errors.Is(err, duckdb.ErrNoRows) {
		t.Errorf("update of a missing row: %v", err)
	}

	// Upsert.
	for _, ttl := range []string{"first", "second"} {
		_, err := db.Insert(f.posts).Values(f.postID.Val(1), f.postUID.Val(u.ID), f.title.Val(ttl)).
			OnConflict(f.postID).DoUpdateExcluded(f.title).Exec(ctx)
		if err != nil {
			t.Fatalf("upsert: %v", err)
		}
	}
	if _, err := db.Insert(f.posts).Values(f.postID.Val(2), f.postUID.Val(u.ID), f.title.Val("other")).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	// The CHECK is enforced, so it was declared the way it was meant.
	if _, err := db.Insert(f.posts).Values(f.postID.Val(3), f.postUID.Val(u.ID), f.title.Val("")).Exec(ctx); err == nil {
		t.Error("an empty title passed the CHECK")
	}

	// Top post per user with QUALIFY.
	type row struct {
		Email string
		Title string
	}
	rn := duckdb.Over(duckdb.RowNumber(), duckdb.Window().PartitionBy(f.userID).OrderBy(f.postID.Asc()))
	rows, err := drops.All[row](ctx, db.Select(f.email, f.title).From(f.users).
		Join(f.posts, f.postUID.EqCol(f.userID)).
		Where(f.score.Gt(10), f.mood.In("happy", "ok")).
		Qualify(duckdb.Eq(rn, 1)))
	if err != nil || len(rows) != 1 || rows[0].Title != "second" {
		t.Fatalf("qualify: %+v %v", rows, err)
	}

	// Analytical aggregates, binding-time constants rendered as literals.
	var agg []struct {
		Day time.Time
		N   int64
		Q   float64
		Top string
	}
	err = db.Select(
		duckdb.As(duckdb.DateTrunc("day", f.created), "day"),
		duckdb.As(duckdb.CountAll(), "n"),
		duckdb.As(duckdb.QuantileCont(f.score, 0.5), "q"),
		duckdb.As(duckdb.ArgMax(f.email, f.score), "top"),
	).From(f.users).GroupByAll().Scan(ctx, &agg)
	if err != nil || len(agg) != 1 || agg[0].N != 1 || agg[0].Q != 12.5 || agg[0].Top != "a@example.com" {
		t.Fatalf("aggregates %+v %v", agg, err)
	}

	// Set operations and subqueries.
	var ids []int64
	err = db.Select(f.userID).From(f.users).
		Where(duckdb.In(f.userID, duckdb.Select(f.postUID).From(f.posts))).
		UnionAll(duckdb.Select(duckdb.Plus(f.userID, 100)).From(f.users)).
		OrderBy(drops.Raw("1")).Scan(ctx, &ids)
	if err != nil || len(ids) != 2 || ids[1] != 101 {
		t.Fatalf("union %v %v", ids, err)
	}

	// RETURNING on DELETE, and the refusal of an unbounded one.
	if _, err := db.Delete(f.posts).Exec(ctx); !errors.Is(err, duckdb.ErrUnboundedWrite) {
		t.Errorf("unbounded delete: %v", err)
	}
	var gone []int32
	if err := db.Delete(f.posts).Where(f.postID.Eq(2)).Returning(f.postID).Scan(ctx, &gone); err != nil || len(gone) != 1 {
		t.Fatalf("delete returning %v %v", gone, err)
	}

	n, err := users.Query(db).Where(duckdb.ILike(f.email, "A@%")).Count(ctx)
	if err != nil || n != 1 {
		t.Errorf("count %d %v", n, err)
	}
}

func TestDuckDBTransactionRollsBack(t *testing.T) {
	ctx := context.Background()
	db := openDuckDB(t)
	f := newDuckFixture()
	if _, err := duckdb.Push(ctx, db, f.schema); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	err := db.InTx(ctx, func(tx *duckdb.DB) error {
		if _, err := tx.Insert(f.users).Values(f.email.Val("tx@example.com")).Exec(ctx); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("InTx: %v", err)
	}
	var n int64
	if err := db.Select(duckdb.CountAll()).From(f.users).ScanOne(ctx, &n); err != nil || n != 0 {
		t.Fatalf("rolled-back row is visible: %d %v", n, err)
	}
}

func TestDuckDBPushEvolvesWhatALTERCanAndRefusesTheRest(t *testing.T) {
	ctx := context.Background()
	db := openDuckDB(t)
	f := newDuckFixture()
	if _, err := duckdb.Push(ctx, db, f.schema); err != nil {
		t.Fatal(err)
	}

	// posts has an index: adding NOT NULL needs it dropped and put back.
	duckdb.Add(f.posts, duckdb.Varchar("slug").NotNull().Default("'untitled'"))
	plan, err := duckdb.Push(ctx, db, f.schema)
	if err != nil {
		t.Fatalf("evolve posts: %v\n%+v", err, plan)
	}
	if !strings.HasPrefix(plan.Statements[0], `DROP INDEX`) {
		t.Errorf("index not dropped around the alter: %v", plan.Statements)
	}
	if rep, err := duckdb.CheckDrift(ctx, db, f.schema); err != nil || !rep.InSync {
		t.Fatalf("drift after evolve: %v\n%+v", err, rep)
	}

	// users is referenced by posts: the same change is refused, and
	// nothing runs — not even the ADD COLUMN that would have worked.
	duckdb.Add(f.users, duckdb.Varchar("nick").NotNull().Default("'anon'"))
	plan, err = duckdb.Push(ctx, db, f.schema)
	if !errors.Is(err, duckdb.ErrRefused) || len(plan.Refusals) != 1 {
		t.Fatalf("referenced table: %v\n%+v", err, plan)
	}
	live, err := duckdb.Introspect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range live.Tables["main.users"].Columns {
		if c.Name == "nick" {
			t.Fatal("a refused plan ran part of itself")
		}
	}

	// Dropping a column is destructive: refused without AllowDrops.
	g := newDuckFixture()
	g.posts = duckdb.NewTable("posts").AddCheck("title_nonempty", "length(title) > 0 AND length(title) < 200")
	pid := duckdb.Add(g.posts, duckdb.Integer("id").PrimaryKey())
	_ = pid
	duckdb.Add(g.posts, duckdb.BigInt("user_id").NotNull().References(g.userID))
	title := duckdb.Add(g.posts, duckdb.Varchar("title").NotNull())
	g.schema = duckdb.NewSchema(g.posts, g.users).AddSequence(duckUsersSeq).AddEnum(duckMood).
		AddIndex("posts_title_idx", g.posts, title)
	if _, err := duckdb.Push(ctx, db, g.schema); !errors.Is(err, duckdb.ErrDestructive) {
		t.Fatalf("drop column without AllowDrops: %v", err)
	}
	if _, err := duckdb.Push(ctx, db, g.schema, duckdb.AllowDrops()); err != nil {
		t.Fatalf("drop column with AllowDrops: %v", err)
	}
	if rep, err := duckdb.CheckDrift(ctx, db, g.schema); err != nil || !rep.InSync {
		t.Fatalf("drift after drop: %v\n%+v", err, rep)
	}
}

func TestDuckDBIntrospectSeesAHandMadeChange(t *testing.T) {
	ctx := context.Background()
	db := openDuckDB(t)
	f := newDuckFixture()
	if _, err := duckdb.Push(ctx, db, f.schema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `CREATE INDEX "by_hand" ON "users" ("score")`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `CREATE SCHEMA other`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `CREATE TABLE other.untouched (x INT)`); err != nil {
		t.Fatal(err)
	}
	rep, err := duckdb.CheckDrift(ctx, db, f.schema)
	if err != nil {
		t.Fatal(err)
	}
	// The index is unauthorized; the table in a schema nobody declared
	// is not looked at.
	if rep.InSync || len(rep.Unauthorized.Statements) != 1 ||
		!strings.Contains(rep.Unauthorized.Statements[0], `"by_hand"`) {
		t.Fatalf("drift %+v", rep)
	}
}

func TestDuckDBSchemaQualifiedTables(t *testing.T) {
	ctx := context.Background()
	db := openDuckDB(t)
	seq := duckdb.NewSchemaSequence("analytics", "events_seq")
	events := duckdb.NewSchemaTable("analytics", "events")
	id := duckdb.Add(events, duckdb.BigInt("id").PrimaryKey().DefaultNextval(seq))
	kind := duckdb.Add(events, duckdb.Varchar("kind").NotNull())
	s := duckdb.NewSchema(events).AddSequence(seq)
	if _, err := duckdb.Push(ctx, db, s); err != nil {
		t.Fatalf("push: %v", err)
	}
	if rep, err := duckdb.CheckDrift(ctx, db, s); err != nil || !rep.InSync {
		t.Fatalf("drift: %v\n%+v", err, rep)
	}
	var ids []int64
	if err := db.Insert(events).Values(kind.Val("a")).Values(kind.Val("b")).Returning(id).Scan(ctx, &ids); err != nil ||
		len(ids) != 2 || ids[1] != 2 {
		t.Fatalf("insert returning %v %v", ids, err)
	}
}
