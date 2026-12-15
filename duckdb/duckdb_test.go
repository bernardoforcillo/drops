package duckdb_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/duckdb"
)

var (
	usersSeq = duckdb.NewSequence("users_id_seq")
	mood     = duckdb.NewEnum("mood", "sad", "ok")

	users    = duckdb.NewTable("users")
	userID   = duckdb.Add(users, duckdb.BigInt("id").PrimaryKey().DefaultNextval(usersSeq))
	email    = duckdb.Add(users, duckdb.Varchar("email").NotNull().Unique())
	score    = duckdb.Add(users, duckdb.Decimal("score", 10, 2).NotNull().Default("0"))
	userMood = duckdb.Add(users, duckdb.Enum("mood", mood).Nullable())

	posts   = duckdb.NewTable("posts").AddCheck("title_nonempty", "length(title) > 0")
	postID  = duckdb.Add(posts, duckdb.Integer("id").PrimaryKey())
	postUID = duckdb.Add(posts, duckdb.BigInt("user_id").NotNull().References(userID))
	title   = duckdb.Add(posts, duckdb.Varchar("title").NotNull())
)

func render(t *testing.T, e drops.Expression) (string, []any) {
	t.Helper()
	return duckdb.ToSQL(e)
}

func expectSQL(t *testing.T, e drops.Expression, want string, wantArgs ...any) {
	t.Helper()
	got, args := render(t, e)
	if got != want {
		t.Errorf("SQL\n got: %s\nwant: %s", got, want)
	}
	if len(wantArgs) == 0 && len(args) == 0 {
		return
	}
	if !reflect.DeepEqual(args, wantArgs) {
		t.Errorf("args\n got: %#v\nwant: %#v", args, wantArgs)
	}
}

func TestDialectRendersNumberedPlaceholdersAndDoubleQuotes(t *testing.T) {
	if duckdb.Dialect.Name() != "duckdb" || !duckdb.Dialect.SupportsReturning() {
		t.Fatalf("dialect identity is wrong")
	}
	if got := duckdb.Dialect.Placeholder(3); got != "$3" {
		t.Errorf("placeholder = %q", got)
	}
	if got := duckdb.Dialect.QuoteIdent(`we"ird`); got != `"we""ird"` {
		t.Errorf("quote = %q", got)
	}
}

func TestCreateTable(t *testing.T) {
	expectSQL(t, duckdb.CreateTable(users),
		`CREATE TABLE "users" ("id" BIGINT PRIMARY KEY DEFAULT nextval('users_id_seq'), "email" VARCHAR NOT NULL UNIQUE, `+
			`"score" DECIMAL(10,2) NOT NULL DEFAULT 0, "mood" "mood")`)
	expectSQL(t, duckdb.CreateTable(posts),
		`CREATE TABLE "posts" ("id" INTEGER PRIMARY KEY, "user_id" BIGINT NOT NULL REFERENCES "users" ("id"), `+
			`"title" VARCHAR NOT NULL, CHECK (length(title) > 0))`)
}

func TestCreateTableCompositeKeyAndSchema(t *testing.T) {
	tbl := duckdb.NewSchemaTable("analytics", "events")
	a := duckdb.Add(tbl, duckdb.Varchar("source"))
	b := duckdb.Add(tbl, duckdb.BigInt("seq"))
	duckdb.Add(tbl, duckdb.TimestampTZ("at").NotNull())
	tbl.PrimaryKey(a, b).AddUnique("events_at", tbl.Col("at"))
	expectSQL(t, duckdb.CreateTableIfNotExists(tbl),
		`CREATE TABLE IF NOT EXISTS "analytics"."events" ("source" VARCHAR NOT NULL, "seq" BIGINT NOT NULL, `+
			`"at" TIMESTAMP WITH TIME ZONE NOT NULL, PRIMARY KEY ("source", "seq"), UNIQUE ("at"))`)
}

func TestSequenceAndEnumDDL(t *testing.T) {
	expectSQL(t, duckdb.CreateSequence(duckdb.NewSequence("s").StartWith(100).IncrementBy(5)),
		`CREATE SEQUENCE "s" START WITH 100 INCREMENT BY 5`)
	expectSQL(t, duckdb.CreateEnum(duckdb.NewEnum("e", "a", "it's")), `CREATE TYPE "e" AS ENUM ('a', 'it''s')`)
	expectSQL(t, duckdb.CreateIndex("posts_title", posts, title), `CREATE INDEX "posts_title" ON "posts" ("title")`)
}

func TestCreateAllOrdersDependencies(t *testing.T) {
	s := duckdb.NewSchema(posts, users).AddSequence(usersSeq).AddEnum(mood)
	var got []string
	for _, e := range duckdb.CreateAll(s) {
		sql, _ := duckdb.ToSQL(e)
		got = append(got, strings.Fields(sql)[0]+" "+strings.Fields(sql)[1]+" "+strings.Fields(sql)[2])
	}
	want := []string{`CREATE TYPE "mood"`, `CREATE SEQUENCE "users_id_seq"`, `CREATE TABLE "users"`, `CREATE TABLE "posts"`}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("order\n got: %v\nwant: %v", got, want)
	}
}

func TestSelect(t *testing.T) {
	db := duckdb.New(nil)
	q := db.Select(email, title).From(users).
		LeftJoin(posts, postUID.EqCol(userID)).
		Where(score.Gte(10), userMood.In("ok"), nil).
		OrderBy(email.Asc(), postID.DescNullsLast()).
		Limit(5).Offset(10)
	expectSQL(t, q,
		`SELECT "users"."email", "posts"."title" FROM "users" LEFT JOIN "posts" ON ("posts"."user_id" = "users"."id") `+
			`WHERE (("users"."score" >= $1) AND ("users"."mood" IN ($2))) `+
			`ORDER BY "users"."email" ASC, "posts"."id" DESC NULLS LAST LIMIT $3 OFFSET $4`,
		float64(10), "ok", int64(5), int64(10))
}

func TestSelectAnalytics(t *testing.T) {
	db := duckdb.New(nil)
	rn := duckdb.Over(duckdb.RowNumber(), duckdb.Window().PartitionBy(postUID).OrderBy(postID.Desc()))
	expectSQL(t, db.Select(title, duckdb.As(rn, "rn")).From(posts).Qualify(duckdb.Eq(rn, 1)),
		`SELECT "posts"."title", row_number() OVER (PARTITION BY "posts"."user_id" ORDER BY "posts"."id" DESC) AS "rn" `+
			`FROM "posts" QUALIFY (row_number() OVER (PARTITION BY "posts"."user_id" ORDER BY "posts"."id" DESC) = $1)`, 1)

	expectSQL(t, db.Select(duckdb.DateTrunc("day", score), duckdb.QuantileCont(score, 0.9), duckdb.ApproxCountDistinct(email)).
		From(users).GroupByAll(),
		`SELECT date_trunc('day', "users"."score"), quantile_cont("users"."score", 0.9), approx_count_distinct("users"."email") `+
			`FROM "users" GROUP BY ALL`)

	expectSQL(t, duckdb.Filter(duckdb.CountAll(), userMood.Eq("ok")),
		`count(*) FILTER (WHERE ("users"."mood" = $1))`, "ok")
}

func TestEmptyInIsAConstant(t *testing.T) {
	expectSQL(t, email.In(), `FALSE`)
	expectSQL(t, email.NotIn(), `TRUE`)
	expectSQL(t, duckdb.And(), `TRUE`)
	expectSQL(t, duckdb.Or(), `FALSE`)
}

func TestSubqueryOperands(t *testing.T) {
	sub := duckdb.Select(postUID).From(posts).Where(title.Eq("x"))
	expectSQL(t, duckdb.In(userID, sub),
		`("users"."id" IN (SELECT "posts"."user_id" FROM "posts" WHERE ("posts"."title" = $1)))`, "x")
	expectSQL(t, duckdb.Exists(sub),
		`EXISTS (SELECT "posts"."user_id" FROM "posts" WHERE ("posts"."title" = $1))`, "x")
}

func TestAliasRendersThroughTheAlias(t *testing.T) {
	u := users.As("u")
	expectSQL(t, duckdb.New(nil).Select(email.Of(u)).From(u).Where(userID.Of(u).Eq(7)),
		`SELECT "u"."email" FROM "users" AS "u" WHERE ("u"."id" = $1)`, int64(7))
}

func TestOfPanicsOnAStrangerTable(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("Of accepted a table the column does not belong to")
		}
	}()
	email.Of(posts)
}

func TestInsert(t *testing.T) {
	db := duckdb.New(nil)
	expectSQL(t, db.Insert(users).Values(email.Val("a")).Values(email.Val("b"), score.Val(2)).Returning(userID),
		`INSERT INTO "users" ("email", "score") VALUES ($1, DEFAULT), ($2, $3) RETURNING "id"`, "a", "b", float64(2))

	expectSQL(t, db.Insert(users).Values(email.Val("a"), score.Val(1)).OnConflict(email).DoUpdateExcluded(score),
		`INSERT INTO "users" ("email", "score") VALUES ($1, $2) ON CONFLICT ("email") DO UPDATE SET "score" = EXCLUDED."score"`,
		"a", float64(1))

	expectSQL(t, db.Insert(users).Values(email.Val("a")).OnConflict().DoNothing(),
		`INSERT INTO "users" ("email") VALUES ($1) ON CONFLICT DO NOTHING`, "a")

	expectSQL(t, db.Insert(users).OrIgnore().Values(email.Val("a")),
		`INSERT OR IGNORE INTO "users" ("email") VALUES ($1)`, "a")

	expectSQL(t, db.Insert(posts).FromSelect(duckdb.Select(userID, userID, email).From(users), postID, postUID, title),
		`INSERT INTO "posts" ("id", "user_id", "title") SELECT "users"."id", "users"."id", "users"."email" FROM "users"`)
}

func TestInsertRefusesAColumnOfAnotherTable(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("INSERT accepted a column of another table")
		}
	}()
	duckdb.ToSQL(duckdb.New(nil).Insert(users).Values(title.Val("x")))
}

func TestUpdateAndDelete(t *testing.T) {
	db := duckdb.New(nil)
	expectSQL(t, db.Update(users).Set(email.Val("z")).SetExpr(score, duckdb.Plus(score, 1)).Where(userID.Eq(1)).Returning(),
		`UPDATE "users" SET "email" = $1, "score" = ("users"."score" + $2) WHERE ("users"."id" = $3) RETURNING *`,
		"z", 1, int64(1))
	expectSQL(t, db.Delete(posts).Where(postUID.Eq(1)),
		`DELETE FROM "posts" WHERE ("posts"."user_id" = $1)`, int64(1))
}

func TestUnboundedWritesAreRefused(t *testing.T) {
	db := duckdb.New(panicDriver{})
	if _, err := db.Delete(posts).Exec(context.Background()); err == nil || !strings.Contains(err.Error(), "no WHERE") {
		t.Errorf("DELETE with no WHERE: %v", err)
	}
	if _, err := db.Update(posts).Set(title.Val("x")).Exec(context.Background()); err == nil {
		t.Error("UPDATE with no WHERE ran")
	}
}

func TestCTEAndSetOps(t *testing.T) {
	active := duckdb.CTEDef("active", duckdb.Select(userID).From(users).Where(score.Gt(0)))
	q := duckdb.New(nil).Select(active.Col("id")).FromExpr(active).With(active).
		UnionAll(duckdb.Select(postUID).From(posts)).OrderBy(drops.Raw("1"))
	expectSQL(t, q,
		`WITH "active" AS (SELECT "users"."id" FROM "users" WHERE ("users"."score" > $1)) `+
			`(SELECT "active"."id" FROM "active") UNION ALL (SELECT "posts"."user_id" FROM "posts") ORDER BY 1`,
		float64(0))
}

func TestCaseAndCast(t *testing.T) {
	expectSQL(t, duckdb.Case().When(score.Gte(90), "A").Else("B"),
		`CASE WHEN ("users"."score" >= $1) THEN $2 ELSE $3 END`, float64(90), "A", "B")
	expectSQL(t, duckdb.TryCast(email, "INTEGER"), `TRY_CAST("users"."email" AS INTEGER)`)
}

func TestDecimalRejectsAnImpossiblePrecision(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("DECIMAL(40,2) accepted")
		}
	}()
	duckdb.Decimal("x", 40, 2)
}
