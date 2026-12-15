package duckdb

import (
	"context"
	"time"

	"github.com/bernardoforcillo/drops"
)

// Global filters: predicates a table carries into every SELECT, UPDATE
// and DELETE that names it, so "the rows this program may see" is
// declared once beside the table instead of remembered at each query.
//
//	sd := duckdb.SoftDelete(posts)                    // installs FilterSoftDelete
//	db.Select().From(posts)                           // ... WHERE "posts"."deletedAt" IS NULL
//	db.Select().From(posts).IgnoreFilters(duckdb.FilterSoftDelete)
//
// A filter is a function of the table rather than a predicate built
// from its columns, because a statement may name the table under an
// alias — a self-join, an EXISTS over the same table — and a predicate
// built from the declared handles would point at the declared name.
// The function is called with the instance the statement names:
//
//	posts.AddFilter("published", func(t *duckdb.Table) drops.Expression {
//		return Published.Of(t).Eq(true)
//	})
//
// Where each filter goes:
//
//   - the FROM table's, and those of a CROSS JOIN, lead the WHERE;
//   - a joined table's are ANDed into its ON, so that a LEFT JOIN
//     still keeps the left row and simply finds no filtered-out match;
//   - an UPDATE's or DELETE's target and its FROM / USING tables lead
//     the WHERE.
//
// An INSERT is not filtered: a filter says which rows a statement can
// see, and an INSERT sees none. A subquery is a statement of its own
// and applies its own tables' filters.
//
// Two ways out, deliberately of different width. IgnoreFilters(names)
// steps around the named filters and leaves the rest standing — an
// unknown name is not an error, because a typo that leaves a filter in
// place returns too few rows, never too many. Unscoped drops every
// filter on every table of the statement.
//
// A filter does not count as the WHERE clause an UPDATE or DELETE must
// have: a write over every visible row still needs All().

// FilterSoftDelete names the "deletedAt IS NULL" filter [SoftDelete]
// installs.
const FilterSoftDelete = "softDelete"

type tableFilter struct {
	name  string
	build func(*Table) drops.Expression
}

// filterSet is shared, by pointer, between a table and every aliased
// copy As makes of it, so a filter declared after an alias was taken
// still reaches the alias.
type filterSet struct {
	list []tableFilter
}

// AddFilter registers a global filter on t. build is called with the
// table instance a statement names (t, or an alias of it) and returns
// the predicate rows must satisfy. A name may be empty, in which case
// only Unscoped steps around the filter. Registering a name twice
// replaces the earlier filter.
func (t *Table) AddFilter(name string, build func(*Table) drops.Expression) *Table {
	if build == nil {
		panic("drops/duckdb: AddFilter needs a predicate builder")
	}
	if name != "" {
		for i, f := range t.filters.list {
			if f.name == name {
				t.filters.list[i].build = build
				return t
			}
		}
	}
	t.filters.list = append(t.filters.list, tableFilter{name: name, build: build})
	return t
}

// Filters returns the names of t's filters, in declaration order. An
// anonymous filter is listed as "".
func (t *Table) Filters() []string {
	out := make([]string, len(t.filters.list))
	for i, f := range t.filters.list {
		out[i] = f.name
	}
	return out
}

// filterScope is what one statement has opted out of.
type filterScope struct {
	unscoped bool
	ignored  map[string]bool
}

func (s *filterScope) ignore(names []string) {
	if s.ignored == nil {
		s.ignored = make(map[string]bool, len(names))
	}
	for _, n := range names {
		if n != "" {
			s.ignored[n] = true
		}
	}
}

// predicatesFor returns the filters of e that survive this statement's
// opt-outs, built for e. e that is not a *Table — a subquery, a file, a
// CTE reference — has none.
func (s filterScope) predicatesFor(e drops.Expression) []drops.Expression {
	t, ok := e.(*Table)
	if !ok || s.unscoped || t.filters == nil {
		return nil
	}
	var out []drops.Expression
	for _, f := range t.filters.list {
		if f.name != "" && s.ignored[f.name] {
			continue
		}
		if p := f.build(t); p != nil {
			out = append(out, p)
		}
	}
	return out
}

// scopedWheres returns the WHERE of a statement over tables: their
// surviving filters first, then the statement's own predicates.
func (s filterScope) scopedWheres(wheres []drops.Expression, tables ...drops.Expression) []drops.Expression {
	var out []drops.Expression
	for _, t := range tables {
		out = append(out, s.predicatesFor(t)...)
	}
	if len(out) == 0 {
		return wheres
	}
	return append(out, wheres...)
}

// IgnoreFilters steps around the named filters for this statement.
func (s *SelectBuilder) IgnoreFilters(names ...string) *SelectBuilder {
	s.scope.ignore(names)
	return s
}

// Unscoped drops every filter of every table this statement names.
func (s *SelectBuilder) Unscoped() *SelectBuilder { s.scope.unscoped = true; return s }

// IgnoreFilters steps around the named filters for this statement.
func (u *UpdateBuilder) IgnoreFilters(names ...string) *UpdateBuilder {
	u.scope.ignore(names)
	return u
}

// Unscoped drops every filter of every table this statement names.
func (u *UpdateBuilder) Unscoped() *UpdateBuilder { u.scope.unscoped = true; return u }

// IgnoreFilters steps around the named filters for this statement.
func (d *DeleteBuilder) IgnoreFilters(names ...string) *DeleteBuilder {
	d.scope.ignore(names)
	return d
}

// Unscoped drops every filter of every table this statement names.
func (d *DeleteBuilder) Unscoped() *DeleteBuilder { d.scope.unscoped = true; return d }

// SoftDeleteCols holds the column [SoftDelete] adds.
type SoftDeleteCols struct {
	// DeletedAt is NULL for a live row and the deletion time for a
	// hidden one.
	DeletedAt *Col[time.Time]
}

// SoftDelete adds a nullable "deletedAt" TIMESTAMPTZ column to t and a
// filter named [FilterSoftDelete] that hides rows where it is set.
// The column is Managed, so an entity over t does not need a field for
// it. Declare it with the rest of the schema, before NewEntity.
func SoftDelete(t *Table) SoftDeleteCols {
	col := Add(t, TimestampTZ("deletedAt").Nullable().Managed())
	t.AddFilter(FilterSoftDelete, func(at *Table) drops.Expression { return col.Of(at).IsNull() })
	return SoftDeleteCols{DeletedAt: col}
}

// SoftDeleteByID hides the row whose primary key is key by setting
// deletedAt to now. It steps around the soft-delete filter — so hiding
// an already-hidden row is not an error — and nothing else.
func (e *Entity[T]) SoftDeleteByID(db *DB, ctx context.Context, sd SoftDeleteCols, key ...any) (drops.Result, error) {
	pred, err := e.pkPredicate(key)
	if err != nil {
		return nil, err
	}
	return db.Update(e.table).IgnoreFilters(FilterSoftDelete).
		SetExpr(sd.DeletedAt, drops.Raw("current_timestamp")).Where(pred).Exec(ctx)
}

// Restore un-hides the row whose primary key is key, clearing
// deletedAt.
func (e *Entity[T]) Restore(db *DB, ctx context.Context, sd SoftDeleteCols, key ...any) (drops.Result, error) {
	pred, err := e.pkPredicate(key)
	if err != nil {
		return nil, err
	}
	return db.Update(e.table).IgnoreFilters(FilterSoftDelete).
		Set(sd.DeletedAt.SetNull()).Where(pred).Exec(ctx)
}

// IgnoreFilters steps around the named filters for this query.
func (q *EntityQuery[T]) IgnoreFilters(names ...string) *EntityQuery[T] {
	q.sb.IgnoreFilters(names...)
	return q
}

// Unscoped drops every filter of the entity's table for this query.
func (q *EntityQuery[T]) Unscoped() *EntityQuery[T] { q.sb.Unscoped(); return q }
