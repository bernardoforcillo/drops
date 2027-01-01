package pg_test

import (
	"testing"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/pg"
)

// BenchmarkRenderSelect builds and renders the SELECT an ordinary list
// endpoint sends: several predicates, one nested disjunction, an
// ordering and a page size. It is the cost drops itself adds to a query.
func BenchmarkRenderSelect(b *testing.B) {
	t := pg.NewTable("posts")
	id := pg.Add(t, pg.BigSerial("id").PrimaryKey())
	author := pg.Add(t, pg.BigInt("authorId").NotNull())
	status := pg.Add(t, pg.Text("status").NotNull())
	score := pg.Add(t, pg.Integer("score").NotNull())
	db := pg.New(nil)
	b.ReportAllocs()
	for n := 0; n < b.N; n++ {
		db.Select(id, author, status).From(t).Where(
			author.Eq(7),
			pg.Or(
				status.Eq("live"),
				pg.And(status.Eq("draft"), pg.Or(score.Gt(10), score.IsNull())),
			),
			score.Between(1, 100),
		).OrderBy(id.Desc()).Limit(50).ToSQL()
	}
}

// BenchmarkRenderNested isolates the cost of nesting connectives. It
// has to grow linearly in allocations with depth.
func BenchmarkRenderNested(b *testing.B) {
	t := pg.NewTable("posts")
	score := pg.Add(t, pg.Integer("score").NotNull())
	b.ReportAllocs()
	for n := 0; n < b.N; n++ {
		e := score.Eq(0)
		for i := range int32(16) {
			e = pg.Or(pg.And(e, score.Gt(i)), score.Lt(i))
		}
		drops.String(e)
	}
}

// BenchmarkRenderIn renders a 100-element IN list.
func BenchmarkRenderIn(b *testing.B) {
	t := pg.NewTable("posts")
	id := pg.Add(t, pg.BigSerial("id").PrimaryKey())
	ids := make([]int64, 100)
	for i := range ids {
		ids[i] = int64(i) + 1000
	}
	db := pg.New(nil)
	b.ReportAllocs()
	for n := 0; n < b.N; n++ {
		db.Select().From(t).Where(id.In(ids...), id.Gt(0)).ToSQL()
	}
}
