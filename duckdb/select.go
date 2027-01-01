package duckdb

import (
	"context"
	"strconv"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/engine"
)

// SelectBuilder builds a SELECT. Create one with DB.Select, or with the
// package-level Select for a subquery that is never run on its own.
type SelectBuilder struct {
	db       *DB
	ctes     []*CTE
	columns  []drops.Expression
	distinct bool
	from     drops.Expression
	joins    []joinClause
	wheres   []drops.Expression
	groupBy  []drops.Expression
	having   []drops.Expression
	qualify  []drops.Expression
	orderBy  []drops.Expression
	limit    *int64
	offset   *int64
	sample   string
	setOps   []setOp
	scope    filterScope
	err      error

	// results, and topics are what Cached asked for.
	results *engine.ResultCache
	topics  []engine.Topic
}

type joinClause struct {
	kind string
	from drops.Expression
	on   drops.Expression
}

type setOp struct {
	kind  string
	query *SelectBuilder
}

// Select begins a SELECT that is not bound to a DB — for a subquery, a
// CTE body or an INSERT ... SELECT. With no columns it selects *.
func Select(cols ...drops.Expression) *SelectBuilder {
	return &SelectBuilder{columns: cols}
}

// From sets the FROM table.
func (s *SelectBuilder) From(t *Table) *SelectBuilder { s.from = t; return s }

// FromExpr sets the FROM entry to any expression that renders as one —
// a CTE reference, a table function. Use FromSubquery for a SELECT.
func (s *SelectBuilder) FromExpr(e drops.Expression) *SelectBuilder { s.from = e; return s }

// FromSubquery sets the FROM entry to (sub) AS alias.
func (s *SelectBuilder) FromSubquery(sub *SelectBuilder, alias string) *SelectBuilder {
	s.from = subqueryFrom(sub, alias)
	return s
}

func subqueryFrom(sub *SelectBuilder, alias string) drops.Expression {
	mustIdent("alias", alias)
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteByte('(')
		sub.WriteSQL(b)
		b.WriteString(") AS ")
		b.WriteIdent(alias)
	})
}

// Distinct adds DISTINCT.
func (s *SelectBuilder) Distinct() *SelectBuilder { s.distinct = true; return s }

// Join adds an INNER JOIN ... ON.
func (s *SelectBuilder) Join(t *Table, on drops.Expression) *SelectBuilder {
	return s.join("JOIN", t, on)
}

// LeftJoin adds a LEFT JOIN ... ON.
func (s *SelectBuilder) LeftJoin(t *Table, on drops.Expression) *SelectBuilder {
	return s.join("LEFT JOIN", t, on)
}

// RightJoin adds a RIGHT JOIN ... ON.
func (s *SelectBuilder) RightJoin(t *Table, on drops.Expression) *SelectBuilder {
	return s.join("RIGHT JOIN", t, on)
}

// FullJoin adds a FULL OUTER JOIN ... ON.
func (s *SelectBuilder) FullJoin(t *Table, on drops.Expression) *SelectBuilder {
	return s.join("FULL JOIN", t, on)
}

// CrossJoin adds a CROSS JOIN.
func (s *SelectBuilder) CrossJoin(t *Table) *SelectBuilder { return s.join("CROSS JOIN", t, nil) }

// JoinExpr adds a join of kind ("JOIN", "LEFT JOIN", "ASOF JOIN", ...)
// against any FROM-able expression. kind is SQL text.
func (s *SelectBuilder) JoinExpr(kind string, from, on drops.Expression) *SelectBuilder {
	s.joins = append(s.joins, joinClause{kind, from, on})
	return s
}

func (s *SelectBuilder) join(kind string, t *Table, on drops.Expression) *SelectBuilder {
	s.joins = append(s.joins, joinClause{kind, t, on})
	return s
}

// Where ANDs predicates onto the WHERE clause. Nil predicates are
// ignored.
func (s *SelectBuilder) Where(preds ...drops.Expression) *SelectBuilder {
	s.wheres = append(s.wheres, dropNil(preds)...)
	return s
}

// GroupBy sets GROUP BY.
func (s *SelectBuilder) GroupBy(exprs ...drops.Expression) *SelectBuilder {
	s.groupBy = append(s.groupBy, exprs...)
	return s
}

// GroupByAll renders GROUP BY ALL: DuckDB groups by every projected
// column that is not an aggregate.
func (s *SelectBuilder) GroupByAll() *SelectBuilder {
	s.groupBy = []drops.Expression{drops.Raw("ALL")}
	return s
}

// Having ANDs predicates onto HAVING.
func (s *SelectBuilder) Having(preds ...drops.Expression) *SelectBuilder {
	s.having = append(s.having, dropNil(preds)...)
	return s
}

// Qualify ANDs predicates onto QUALIFY, DuckDB's filter over window
// function results — the "top row per group" query without a subquery:
//
//	db.Select().From(Events).
//	    Qualify(duckdb.Eq(duckdb.Over(duckdb.RowNumber(),
//	        duckdb.Window().PartitionBy(UserID).OrderBy(At.Desc())), 1))
func (s *SelectBuilder) Qualify(preds ...drops.Expression) *SelectBuilder {
	s.qualify = append(s.qualify, dropNil(preds)...)
	return s
}

// OrderBy appends ORDER BY terms.
func (s *SelectBuilder) OrderBy(exprs ...drops.Expression) *SelectBuilder {
	s.orderBy = append(s.orderBy, exprs...)
	return s
}

// Limit sets LIMIT.
func (s *SelectBuilder) Limit(n int64) *SelectBuilder { s.limit = &n; return s }

// Offset sets OFFSET.
func (s *SelectBuilder) Offset(n int64) *SelectBuilder { s.offset = &n; return s }

// SampleRows renders USING SAMPLE n ROWS: a uniform sample of n rows
// (reservoir sampling), taken after the WHERE clause.
func (s *SelectBuilder) SampleRows(n int64) *SelectBuilder {
	if n < 0 {
		panic("drops/duckdb: SampleRows needs a non-negative count")
	}
	s.sample = strconv.FormatInt(n, 10) + " ROWS"
	return s
}

// SamplePercent renders USING SAMPLE pct PERCENT (bernoulli): each row
// kept with probability pct/100 — fast, and approximately sized.
func (s *SelectBuilder) SamplePercent(pct float64) *SelectBuilder {
	if pct < 0 || pct > 100 {
		panic("drops/duckdb: SamplePercent needs a percentage between 0 and 100")
	}
	s.sample = strconv.FormatFloat(pct, 'g', -1, 64) + " PERCENT (bernoulli)"
	return s
}

// Union, UnionAll, Except and Intersect combine this query with
// another. ORDER BY, LIMIT and OFFSET set on the receiver apply to the
// combined result.
func (s *SelectBuilder) Union(q *SelectBuilder) *SelectBuilder    { return s.setOp("UNION", q) }
func (s *SelectBuilder) UnionAll(q *SelectBuilder) *SelectBuilder { return s.setOp("UNION ALL", q) }
func (s *SelectBuilder) Except(q *SelectBuilder) *SelectBuilder   { return s.setOp("EXCEPT", q) }
func (s *SelectBuilder) Intersect(q *SelectBuilder) *SelectBuilder {
	return s.setOp("INTERSECT", q)
}

func (s *SelectBuilder) setOp(kind string, q *SelectBuilder) *SelectBuilder {
	s.setOps = append(s.setOps, setOp{kind, q})
	return s
}

// WriteSQL implements drops.Expression.
func (s *SelectBuilder) WriteSQL(b *drops.Builder) {
	writeCTEs(b, s.ctes)
	if len(s.setOps) > 0 {
		b.WriteByte('(')
	}
	s.writeCore(b)
	for _, op := range s.setOps {
		b.WriteString(") ")
		b.WriteString(op.kind)
		b.WriteString(" (")
		op.query.WriteSQL(b)
	}
	if len(s.setOps) > 0 {
		b.WriteByte(')')
	}
	if len(s.orderBy) > 0 {
		b.WriteString(" ORDER BY ")
		b.AppendList(", ", s.orderBy)
	}
	if s.limit != nil {
		b.WriteString(" LIMIT ")
		b.AddArg(*s.limit)
	}
	if s.offset != nil {
		b.WriteString(" OFFSET ")
		b.AddArg(*s.offset)
	}
}

func (s *SelectBuilder) writeCore(b *drops.Builder) {
	b.WriteString("SELECT ")
	if s.distinct {
		b.WriteString("DISTINCT ")
	}
	if len(s.columns) == 0 {
		b.WriteByte('*')
	} else {
		b.AppendList(", ", s.columns)
	}
	if s.from != nil {
		b.WriteString(" FROM ")
		s.from.WriteSQL(b)
	}
	wheres := s.scope.scopedWheres(s.wheres, s.from)
	for _, j := range s.joins {
		b.WriteByte(' ')
		b.WriteString(j.kind)
		b.WriteByte(' ')
		j.from.WriteSQL(b)
		filters := s.scope.predicatesFor(j.from)
		switch {
		case j.on == nil:
			// A CROSS JOIN has no ON to carry them.
			wheres = append(filters, wheres...)
		case len(filters) > 0:
			b.WriteString(" ON ")
			And(append([]drops.Expression{j.on}, filters...)...).WriteSQL(b)
		default:
			b.WriteString(" ON ")
			j.on.WriteSQL(b)
		}
	}
	if len(wheres) > 0 {
		b.WriteString(" WHERE ")
		And(wheres...).WriteSQL(b)
	}
	if len(s.groupBy) > 0 {
		b.WriteString(" GROUP BY ")
		b.AppendList(", ", s.groupBy)
	}
	if len(s.having) > 0 {
		b.WriteString(" HAVING ")
		And(s.having...).WriteSQL(b)
	}
	if len(s.qualify) > 0 {
		b.WriteString(" QUALIFY ")
		And(s.qualify...).WriteSQL(b)
	}
	if s.sample != "" {
		b.WriteString(" USING SAMPLE ")
		b.WriteString(s.sample)
	}
}

// ToSQL renders the statement.
func (s *SelectBuilder) ToSQL() (sql string, args []any) { return ToSQL(s) }

// Rows runs the query and returns the cursor. It satisfies
// drops.RowSource, so drops.All[T] and drops.One[T] read a projection
// into any struct.
func (s *SelectBuilder) Rows(ctx context.Context) (drops.Rows, error) {
	if s.db == nil {
		return nil, ErrNoDB
	}
	if s.err != nil {
		return nil, s.err
	}
	sql, args := s.ToSQL()
	return s.db.Query(ctx, sql, args...)
}

// Scan runs the query and scans every row into dest, a pointer to a
// slice of structs or scalars — see drops.ScanAll.
func (s *SelectBuilder) Scan(ctx context.Context, dest any) error {
	if s.db == nil {
		return ErrNoDB
	}
	if s.err != nil {
		return s.err
	}
	sql, args := s.ToSQL()
	return s.read(ctx, sql, args, dest, drops.ScanAll)
}

// ScanOne runs the query and scans its first row into dest, returning
// ErrNoRows when there is none.
func (s *SelectBuilder) ScanOne(ctx context.Context, dest any) error {
	if s.db == nil {
		return ErrNoDB
	}
	if s.err != nil {
		return s.err
	}
	sql, args := s.ToSQL()
	return s.read(ctx, sql, args, dest, drops.ScanOne)
}

// CTE is a named common table expression.
type CTE struct {
	name      string
	columns   []string
	query     drops.Expression
	recursive bool
}

// CTEDef declares a CTE named name over query, with optional column
// names.
func CTEDef(name string, query drops.Expression, columns ...string) *CTE {
	mustIdent("CTE", name)
	return &CTE{name: name, query: query, columns: columns}
}

// Recursive marks the CTE recursive; the WITH clause then renders WITH
// RECURSIVE.
func (c *CTE) Recursive() *CTE { c.recursive = true; return c }

// Name returns the CTE's name.
func (c *CTE) Name() string { return c.name }

// WriteSQL renders a reference to the CTE, for FROM and JOIN.
func (c *CTE) WriteSQL(b *drops.Builder) { b.WriteIdent(c.name) }

// Col references a column of the CTE.
func (c *CTE) Col(name string) drops.Expression {
	return drops.ExprFunc(func(b *drops.Builder) { b.WriteQualified(c.name, name) })
}

// With attaches CTEs to the statement.
func (s *SelectBuilder) With(ctes ...*CTE) *SelectBuilder {
	s.ctes = append(s.ctes, ctes...)
	return s
}

func writeCTEs(b *drops.Builder, ctes []*CTE) {
	if len(ctes) == 0 {
		return
	}
	b.WriteString("WITH ")
	for _, c := range ctes {
		if c.recursive {
			b.WriteString("RECURSIVE ")
			break
		}
	}
	for i, c := range ctes {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteIdent(c.name)
		if len(c.columns) > 0 {
			b.WriteString(" (")
			for j, col := range c.columns {
				if j > 0 {
					b.WriteString(", ")
				}
				b.WriteIdent(col)
			}
			b.WriteByte(')')
		}
		b.WriteString(" AS (")
		c.query.WriteSQL(b)
		b.WriteByte(')')
	}
	b.WriteByte(' ')
}
