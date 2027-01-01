package clickhouse

import (
	"database/sql"

	"github.com/bernardoforcillo/drops"
)

// Column is the type-erased AST node for a column reference. Most user
// code holds a *Col[T] (returned by every type constructor) which
// embeds *Column and adds type-safe builder + operator methods.
type Column struct {
	name     string
	table    *Table
	typ      ColumnType
	nullable bool   // for Nullable(T) marker on user-built columns
	codec    string // raw CODEC(...) clause
	ttl      string // raw TTL clause
	comment  string // COMMENT '…'
	defSQL   string // DEFAULT <expr>
	hasDef   bool
	managed  bool // drops writes this column, not the application

	// origin is the column this one was copied from by (*Table).As,
	// and nil on a column as declared. An alias copy is a second
	// handle on one column of one table, so anything that identifies
	// a column has to see the two as equal — see key.
	origin *Column
}

// Name returns the column's unqualified identifier.
func (c *Column) Name() string { return c.name }

// Table returns the table this column was registered with, or nil
// before registration.
func (c *Column) Table() *Table { return c.table }

// Type returns the column's SQL type.
func (c *Column) Type() ColumnType { return c.typ }

// IsNullable reports whether the column was wrapped in Nullable().
func (c *Column) IsNullable() bool { return c.nullable }

// HasDefault reports whether a DEFAULT clause was set.
func (c *Column) HasDefault() bool { return c.hasDef }

// DefaultSQL returns the raw DEFAULT expression.
func (c *Column) DefaultSQL() string { return c.defSQL }

// Codec returns the CODEC(...) clause, or empty.
func (c *Column) Codec() string { return c.codec }

// TTL returns the per-column TTL expression, or empty.
func (c *Column) TTL() string { return c.ttl }

// Comment returns the column comment, or empty.
func (c *Column) Comment() string { return c.comment }

// Managed marks the column as written by drops rather than by the
// application. NewEntity's drift check skips managed columns.
func (c *Col[T]) Managed() *Col[T] { c.Column.managed = true; return c }

// IsManaged reports whether drops writes this column rather than the
// application.
func (c *Column) IsManaged() bool { return c.managed }

// col is the ColRef implementation; *Col[T] inherits via embedding.
func (c *Column) col() *Column { return c }

// key returns the identity a column is recognised by, collapsing every
// alias copy onto the column it was declared as.
//
// An INSERT names the columns of exactly one table, and a caller who
// has aliased that table for a self-join holds handles from the alias.
// Matching those handles against the declared ones by pointer makes
// them strangers: the row loses its values to the NULL fill in
// alignRow, and a hook's Has answers false for a column that is
// already bound. Both are silent. Aliasing is a query-scope rename, so
// it must not change which column a handle means.
func (c *Column) key() *Column {
	if c.origin != nil {
		return c.origin
	}
	return c
}

// ColRef is implemented by *Column and *Col[T]. Use it where the value
// type doesn't matter (engine ORDER BY / PARTITION BY, index columns,
// SELECT projections).
type ColRef interface {
	drops.Expression
	col() *Column
}

// SQLAtom implements [engine.Atom]: a column reference is one term,
// whatever is written beside it.
func (c *Column) SQLAtom() drops.Expression { return c }

// WriteSQL writes a qualified reference to the column.
func (c *Column) WriteSQL(b *drops.Builder) {
	if b.BareIdents() {
		// DDL that defines this very table cannot qualify the
		// reference — see (*drops.Builder).BareIdents.
		b.WriteIdent(c.name)
		return
	}
	if c.table != nil {
		c.table.writeRef(b)
		b.WriteByte('.')
	}
	b.WriteIdent(c.name)
}

// As / Asc / Desc helpers. Each holds the column rather than closing
// over it, so nothing in this package renders through a func value the
// resolver cannot walk — see opExpr.
func (c *Column) As(alias string) drops.Expression { return aliasExpr(c, alias) }

func (c *Column) Asc() drops.Expression { return suffixExpr(c, " ASC") }

func (c *Column) Desc() drops.Expression { return suffixExpr(c, " DESC") }

// Col is the typed handle for a column whose Go value type is T.
type Col[T any] struct {
	*Column
}

func newCol[T any](name string, typ ColumnType) *Col[T] {
	mustIdent("column", name)
	return &Col[T]{Column: &Column{name: name, typ: typ}}
}

// Builder methods — preserve T through the chain.

// Nullable wraps the column type in Nullable(...).
func (c *Col[T]) Nullable() *Col[T] {
	c.Column.typ = TypeNullable(c.Column.typ)
	c.Column.nullable = true
	return c
}

// LowCardinality wraps the column type in LowCardinality(...).
func (c *Col[T]) LowCardinality() *Col[T] {
	c.Column.typ = TypeLowCardinality(c.Column.typ)
	return c
}

// Default sets a raw SQL default expression (e.g. "0", "now()",
// "'pending'", "uuidv4()"). DEFAULT expressions cannot be parameterised.
func (c *Col[T]) Default(sqlExpr string) *Col[T] {
	c.Column.defSQL = sqlExpr
	c.Column.hasDef = true
	return c
}

// Codec sets the CODEC(...) clause — e.g. Codec("ZSTD(3)"),
// Codec("Delta, LZ4"). Pass the inner text without parentheses.
func (c *Col[T]) Codec(spec string) *Col[T] {
	c.Column.codec = spec
	return c
}

// TTL sets a per-column TTL expression.
func (c *Col[T]) TTL(expr string) *Col[T] {
	c.Column.ttl = expr
	return c
}

// Comment attaches a free-form comment that ends up in the CREATE
// TABLE column definition.
func (c *Col[T]) Comment(text string) *Col[T] {
	c.Column.comment = text
	return c
}

// Comparison operators (type-safe).

func (c *Col[T]) Eq(v T) drops.Expression  { return Eq(c.Column, v) }
func (c *Col[T]) Ne(v T) drops.Expression  { return Ne(c.Column, v) }
func (c *Col[T]) Gt(v T) drops.Expression  { return Gt(c.Column, v) }
func (c *Col[T]) Gte(v T) drops.Expression { return Gte(c.Column, v) }
func (c *Col[T]) Lt(v T) drops.Expression  { return Lt(c.Column, v) }
func (c *Col[T]) Lte(v T) drops.Expression { return Lte(c.Column, v) }

// Column-to-column comparisons.
//
// The operand is a ColRef, not a *Col[T], because the other side of a
// self-join is reached through (*Table).As and (*Table).Col, which
// answer with the type-erased *Column — the two ends of the join are
// the same column of the same table and there is no T left to agree
// on. Matching mysql's EqCol here costs the same-T check on both
// operands; the typed values still flow through Eq and friends.
func (c *Col[T]) EqCol(o ColRef) drops.Expression  { return Eq(c.Column, o.col()) }
func (c *Col[T]) NeCol(o ColRef) drops.Expression  { return Ne(c.Column, o.col()) }
func (c *Col[T]) GtCol(o ColRef) drops.Expression  { return Gt(c.Column, o.col()) }
func (c *Col[T]) GteCol(o ColRef) drops.Expression { return Gte(c.Column, o.col()) }
func (c *Col[T]) LtCol(o ColRef) drops.Expression  { return Lt(c.Column, o.col()) }
func (c *Col[T]) LteCol(o ColRef) drops.Expression { return Lte(c.Column, o.col()) }

// Set / null tests.

func (c *Col[T]) In(values ...T) drops.Expression {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return In(c.Column, out...)
}

func (c *Col[T]) NotIn(values ...T) drops.Expression {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return NotIn(c.Column, out...)
}

func (c *Col[T]) IsNull() drops.Expression          { return IsNull(c.Column) }
func (c *Col[T]) IsNotNull() drops.Expression       { return IsNotNull(c.Column) }
func (c *Col[T]) Between(lo, hi T) drops.Expression { return Between(c.Column, lo, hi) }

// Pattern matching.

func (c *Col[T]) Like(pattern string) drops.Expression  { return Like(c.Column, pattern) }
func (c *Col[T]) ILike(pattern string) drops.Expression { return ILike(c.Column, pattern) }

// Val binds a typed value as the column's payload in an INSERT row.
func (c *Col[T]) Val(v T) ColumnValue { return &valueBinding[T]{col: c.Column, val: v} }

// SetNull binds SQL NULL as the column's value.
//
// It is a parameter placeholder bound to nil, not the literal token,
// so an INSERT that sometimes writes NULL is the same statement as
// one that writes a value, and the NULL travels through the same
// binding every other value does.
//
// It does not refuse a column that was never declared Nullable: that
// violation is one the server reports precisely, and turning it into
// a panic on a request path would trade a good error for a process
// failure.
func (c *Col[T]) SetNull() ColumnValue {
	return &valueBinding[any]{col: c.Column, val: nil}
}

// ValPtr binds *p, or NULL when p is nil. It is the shape an optional
// struct field already has.
func (c *Col[T]) ValPtr(p *T) ColumnValue {
	if p == nil {
		return c.SetNull()
	}
	// Binding *p rather than p keeps the bound argument's Go type
	// identical to what Val would have bound.
	return c.Val(*p)
}

// ValNull binds v.V, or NULL when v is not Valid.
func (c *Col[T]) ValNull(v sql.Null[T]) ColumnValue {
	if !v.Valid {
		return c.SetNull()
	}
	// Unwrapped rather than handed to the driver: sql.Null[T].Value
	// did not convert its payload before Go 1.25.
	return c.Val(v.V)
}

// Expr binds an arbitrary SQL expression to the column in an INSERT.
func (c *Col[T]) Expr(e drops.Expression) ColumnValue {
	return &exprBinding{col: c.Column, expr: e}
}
