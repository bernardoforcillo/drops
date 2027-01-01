package duckdb

import (
	"database/sql"
	"fmt"

	"github.com/bernardoforcillo/drops"
)

// ColumnType is anything that can render a DuckDB type declaration.
type ColumnType interface{ TypeSQL() string }

type simpleType string

func (s simpleType) TypeSQL() string { return string(s) }

// Column is the type-erased column AST node. Most user code holds a
// *Col[T]; the untyped Column lets a table's column list be
// heterogeneous.
type Column struct {
	name       string
	table      *Table
	typ        ColumnType
	notNull    bool
	nullStated bool // NotNull, PrimaryKey or Nullable was called
	primary    bool
	unique     bool
	defaultSQL string
	hasDefault bool
	ref        *FK
	check      string

	// origin is the column this one is an alias copy of, and nil for a
	// declared column. See key.
	origin *Column

	// managed marks a column drops maintains itself (SoftDelete's
	// deletedAt): an entity need not bind a field to it.
	managed bool
}

// key returns the declared column an alias copy stands for, so a
// handle taken off Users.As("u") and the handle declared on Users are
// recognised as the same column wherever the question is "which column
// is this" — an INSERT column list, an entity's key — while still
// rendering as "u"."id" in a SELECT.
func (c *Column) key() *Column {
	if c.origin != nil {
		return c.origin
	}
	return c
}

// FK is a single-column foreign-key reference.
//
// DuckDB accepts ON DELETE / ON UPDATE only as NO ACTION or RESTRICT —
// it has no cascading actions — so OnDelete and OnUpdate exist for the
// one action it does take and for symmetry with the other dialects.
// CreateTable renders whatever is set and DuckDB rejects what it does
// not support, which is a better error than any drops could write.
type FK struct {
	Target   *Column
	OnDelete string
	OnUpdate string
}

// OnDelete sets the FK's ON DELETE action.
func OnDelete(action string) func(*FK) { return func(fk *FK) { fk.OnDelete = action } }

// OnUpdate sets the FK's ON UPDATE action.
func OnUpdate(action string) func(*FK) { return func(fk *FK) { fk.OnUpdate = action } }

// Name returns the column name.
func (c *Column) Name() string { return c.name }

// Table returns the table the column belongs to (the alias copy, for a
// handle taken off an alias).
func (c *Column) Table() *Table { return c.table }

// Type returns the column's declared type.
func (c *Column) Type() ColumnType { return c.typ }

// IsNotNull reports whether the column is declared NOT NULL (a primary
// key column is).
func (c *Column) IsNotNull() bool { return c.notNull }

// IsNullable reports whether the column admits NULL.
func (c *Column) IsNullable() bool { return !c.notNull }

// IsPrimaryKey reports whether the column was marked PrimaryKey.
func (c *Column) IsPrimaryKey() bool { return c.primary }

// IsUnique reports whether the column carries a single-column UNIQUE.
func (c *Column) IsUnique() bool { return c.unique }

// HasDefault reports whether the column declares a DEFAULT.
func (c *Column) HasDefault() bool { return c.hasDefault }

// DefaultSQL returns the column's DEFAULT expression, or "".
func (c *Column) DefaultSQL() string { return c.defaultSQL }

// ForeignKey returns the column's REFERENCES clause, or nil.
func (c *Column) ForeignKey() *FK { return c.ref }

// col implements ColRef for *Column; *Col[T] inherits it by embedding.
func (c *Column) col() *Column { return c }

// ColRef is implemented by *Column and *Col[T]: a type-erased column
// reference for APIs that do not depend on the Go value type.
type ColRef interface {
	drops.Expression
	col() *Column
}

// SQLAtom implements [engine.Atom]: a column reference is one term,
// whatever is written beside it.
func (c *Column) SQLAtom() drops.Expression { return c }

// WriteSQL writes a table-qualified column reference, or a bare one
// while the builder is rendering DDL for the table itself.
func (c *Column) WriteSQL(b *drops.Builder) {
	if b.BareIdents() {
		b.WriteIdent(c.name)
		return
	}
	if c.table != nil {
		c.table.writeRef(b)
		b.WriteByte('.')
	}
	b.WriteIdent(c.name)
}

// Asc and Desc produce ORDER BY terms.
func (c *Column) Asc() drops.Expression  { return suffixed(c, " ASC") }
func (c *Column) Desc() drops.Expression { return suffixed(c, " DESC") }

// AscNullsFirst and its siblings produce ORDER BY terms with an
// explicit NULL placement. DuckDB sorts NULLs last by default in both
// directions, unlike PostgreSQL, so a query ported from pg that relied
// on DESC putting NULLs first has to say so.
func (c *Column) AscNullsFirst() drops.Expression  { return suffixed(c, " ASC NULLS FIRST") }
func (c *Column) AscNullsLast() drops.Expression   { return suffixed(c, " ASC NULLS LAST") }
func (c *Column) DescNullsFirst() drops.Expression { return suffixed(c, " DESC NULLS FIRST") }
func (c *Column) DescNullsLast() drops.Expression  { return suffixed(c, " DESC NULLS LAST") }

func suffixed(e drops.Expression, s string) drops.Expression {
	return drops.ExprFunc(func(b *drops.Builder) {
		e.WriteSQL(b)
		b.WriteString(s)
	})
}

// As aliases the column in a SELECT projection.
func (c *Column) As(alias string) drops.Expression { return aliasExpr(c, alias) }

// Col is the typed column handle whose Go value type is T.
type Col[T any] struct{ *Column }

func newCol[T any](name string, typ ColumnType) *Col[T] {
	mustIdent("column", name)
	return &Col[T]{Column: &Column{name: name, typ: typ}}
}

// NotNull marks the column NOT NULL.
func (c *Col[T]) NotNull() *Col[T] { c.Column.notNull, c.Column.nullStated = true, true; return c }

// Nullable states that the column admits NULL. It is the default; the
// call exists so a schema can say so out loud, which is what an
// entity's nullability check reads as a decision rather than an
// oversight.
func (c *Col[T]) Nullable() *Col[T] { c.Column.notNull, c.Column.nullStated = false, true; return c }

// Managed marks the column as maintained by drops rather than by the
// application — SoftDelete's deletedAt — so NewEntity does not require
// a field for it. A field that does bind to it still reads it.
func (c *Col[T]) Managed() *Col[T] { c.Column.managed = true; return c }

// IsManaged reports whether the column is Managed.
func (c *Column) IsManaged() bool { return c.managed }

// PrimaryKey marks the column as the table's (single-column) primary
// key. It implies NOT NULL. For a composite key use Table.PrimaryKey.
func (c *Col[T]) PrimaryKey() *Col[T] {
	c.Column.primary = true
	c.Column.notNull, c.Column.nullStated = true, true
	return c
}

// Unique adds a single-column UNIQUE constraint.
func (c *Col[T]) Unique() *Col[T] { c.Column.unique = true; return c }

// Default sets the column's DEFAULT to a SQL expression, written
// verbatim: Default("0"), Default("current_timestamp"),
// Default("'draft'"). It is SQL text, not a value — quote string
// literals yourself.
func (c *Col[T]) Default(sqlExpr string) *Col[T] {
	c.Column.defaultSQL, c.Column.hasDefault = sqlExpr, true
	return c
}

// DefaultNextval sets the column's DEFAULT to nextval('<seq>'), which
// is how DuckDB spells an auto-incrementing key: it has no SERIAL and
// no AUTOINCREMENT, only sequences. The sequence has to exist before
// the table does — CreateSequence(seq) first.
//
//	var usersID = duckdb.NewSequence("users_id_seq")
//	duckdb.BigInt("id").PrimaryKey().DefaultNextval(usersID)
func (c *Col[T]) DefaultNextval(seq *Sequence) *Col[T] {
	return c.Default("nextval(" + quoteLiteral(seq.qualifiedName()) + ")")
}

// Check adds a column-level CHECK constraint. expr is SQL text written
// verbatim.
func (c *Col[T]) Check(expr string) *Col[T] { c.Column.check = expr; return c }

// References adds a single-column foreign key to target.
func (c *Col[T]) References(target *Col[T], opts ...func(*FK)) *Col[T] {
	fk := &FK{Target: target.Column}
	for _, o := range opts {
		o(fk)
	}
	c.Column.ref = fk
	return c
}

// Of returns c as seen through t, an alias of the table c was declared
// on, so a typed comparison can name the aliased instance:
//
//	u := Users.As("u")
//	UserID.Of(u).Eq(7) // "u"."id" = $1
//
// It panics when t has no column of that name: the handle and the
// table do not belong together, and the statement could not run.
func (c *Col[T]) Of(t *Table) *Col[T] {
	other := t.Col(c.name)
	if other == nil || other.key() != c.Column.key() {
		panic(fmt.Sprintf("drops/duckdb: column %q is not a column of %s", c.name, t.describe()))
	}
	return &Col[T]{Column: other}
}

// Eq and its siblings compare the column with a bound value.
func (c *Col[T]) Eq(v T) drops.Expression  { return binOp(c.Column, "=", drops.Param{Value: v}) }
func (c *Col[T]) Ne(v T) drops.Expression  { return binOp(c.Column, "<>", drops.Param{Value: v}) }
func (c *Col[T]) Gt(v T) drops.Expression  { return binOp(c.Column, ">", drops.Param{Value: v}) }
func (c *Col[T]) Gte(v T) drops.Expression { return binOp(c.Column, ">=", drops.Param{Value: v}) }
func (c *Col[T]) Lt(v T) drops.Expression  { return binOp(c.Column, "<", drops.Param{Value: v}) }
func (c *Col[T]) Lte(v T) drops.Expression { return binOp(c.Column, "<=", drops.Param{Value: v}) }

// EqCol compares the column with another column — the usual JOIN ... ON.
func (c *Col[T]) EqCol(other ColRef) drops.Expression { return binOp(c.Column, "=", other) }

// IsNull and IsNotNull test the column for NULL.
func (c *Col[T]) IsNull() drops.Expression    { return IsNull(c.Column) }
func (c *Col[T]) IsNotNull() drops.Expression { return IsNotNull(c.Column) }

// In renders col IN ($1, $2, ...). An empty list matches nothing and
// renders FALSE rather than the "IN ()" DuckDB would reject.
func (c *Col[T]) In(values ...T) drops.Expression {
	vs := make([]any, len(values))
	for i, v := range values {
		vs[i] = v
	}
	return In(c.Column, vs...)
}

// NotIn renders col NOT IN (...). An empty list excludes nothing and
// renders TRUE.
func (c *Col[T]) NotIn(values ...T) drops.Expression {
	vs := make([]any, len(values))
	for i, v := range values {
		vs[i] = v
	}
	return NotIn(c.Column, vs...)
}

// Between renders col BETWEEN lo AND hi.
func (c *Col[T]) Between(lo, hi T) drops.Expression { return Between(c.Column, lo, hi) }

// Val binds a typed value for INSERT or UPDATE.
func (c *Col[T]) Val(v T) ColumnValue { return columnValue{col: c.Column, val: v} }

// SetNull binds SQL NULL as the column's value, through a parameter
// like any other value.
func (c *Col[T]) SetNull() ColumnValue { return columnValue{col: c.Column, val: nil} }

// ValPtr binds *p, or NULL when p is nil.
func (c *Col[T]) ValPtr(p *T) ColumnValue {
	if p == nil {
		return c.SetNull()
	}
	return c.Val(*p)
}

// ValNull binds v.V, or NULL when v is not Valid.
func (c *Col[T]) ValNull(v sql.Null[T]) ColumnValue {
	if !v.Valid {
		return c.SetNull()
	}
	return c.Val(v.V)
}

// ValExpr sets the column to a SQL expression rather than a bound
// value — col = now(), col = col + 1.
func (c *Col[T]) ValExpr(e drops.Expression) ColumnValue { return exprValue{col: c.Column, expr: e} }

// Assign sets a column to an expression whatever its Go value type —
// the untyped form of ValExpr, for code that holds columns as
// *Column (a table walked with Columns, a schema built at runtime).
func Assign(c ColRef, e drops.Expression) ColumnValue {
	return exprValue{col: c.col(), expr: e}
}

// ColumnValue is one column's value in an INSERT row or an UPDATE SET.
type ColumnValue interface {
	column() *Column
	writeValue(b *drops.Builder)
}

type columnValue struct {
	col *Column
	val any
}

func (v columnValue) column() *Column { return v.col }
func (v columnValue) writeValue(b *drops.Builder) {
	if x, ok := v.val.(valueExpr); ok {
		x.valueExpr(v.col).WriteSQL(b)
		return
	}
	b.AddArg(v.val)
}

type exprValue struct {
	col  *Column
	expr drops.Expression
}

func (v exprValue) column() *Column             { return v.col }
func (v exprValue) writeValue(b *drops.Builder) { b.Append(v.expr) }
