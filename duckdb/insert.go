package duckdb

import (
	"context"
	"fmt"

	"github.com/bernardoforcillo/drops"
)

// InsertBuilder builds an INSERT. Create one with DB.Insert.
type InsertBuilder struct {
	db        *DB
	table     *Table
	rows      [][]ColumnValue
	query     drops.Expression
	queryCols []*Column
	byName    bool
	or        string
	conflict  *conflictClause
	returning []drops.Expression
}

type conflictClause struct {
	target  []*Column
	where   drops.Expression
	nothing bool
	set     []ColumnValue
	setWhen drops.Expression
}

// Values appends one row. Rows may name different columns; the
// statement's column list is their union in declaration order, and a
// row that does not name a column gets DEFAULT for it.
func (i *InsertBuilder) Values(vals ...ColumnValue) *InsertBuilder {
	i.rows = append(i.rows, vals)
	return i
}

// FromSelect inserts the rows of a query into cols:
//
//	db.Insert(Archive).FromSelect(duckdb.Select(ID, Body).From(Posts), ArchiveID, ArchiveBody)
func (i *InsertBuilder) FromSelect(q *SelectBuilder, cols ...ColRef) *InsertBuilder {
	i.query = q
	i.queryCols = i.table.own("FromSelect", cols)
	return i
}

// FromQueryByName inserts the rows of q matching its result columns to
// the table's by name — INSERT INTO t BY NAME SELECT ... — so a file
// whose columns come in another order, or are a subset, loads without
// a column list:
//
//	db.Insert(Events).FromQueryByName(duckdb.Select().FromExpr(duckdb.ReadParquet(path)))
//
// A column the query does not produce gets its DEFAULT; one the table
// does not have is an error from DuckDB.
func (i *InsertBuilder) FromQueryByName(q *SelectBuilder) *InsertBuilder {
	i.query = q
	i.queryCols = nil
	i.byName = true
	return i
}

// OrIgnore renders INSERT OR IGNORE: a row that would violate a
// PRIMARY KEY or UNIQUE constraint is skipped.
func (i *InsertBuilder) OrIgnore() *InsertBuilder { i.or = " OR IGNORE"; return i }

// OrReplace renders INSERT OR REPLACE: a row that collides on the
// PRIMARY KEY or a UNIQUE constraint replaces the existing row's
// non-key columns. Unlike SQLite's, DuckDB's is an upsert rather than a
// delete-and-insert.
func (i *InsertBuilder) OrReplace() *InsertBuilder { i.or = " OR REPLACE"; return i }

// OnConflict begins an ON CONFLICT clause on target (the PRIMARY KEY
// when none is given):
//
//	db.Insert(Users).Values(...).OnConflict(Email).DoUpdateSet(Name.ValExpr(duckdb.Excluded(Name)))
func (i *InsertBuilder) OnConflict(target ...ColRef) *ConflictBuilder {
	i.conflict = &conflictClause{target: i.table.own("OnConflict", target)}
	return &ConflictBuilder{ins: i}
}

// ConflictBuilder completes an ON CONFLICT clause.
type ConflictBuilder struct{ ins *InsertBuilder }

// Where adds the conflict target's WHERE, for a partial unique index.
func (c *ConflictBuilder) Where(pred drops.Expression) *ConflictBuilder {
	c.ins.conflict.where = pred
	return c
}

// DoNothing renders DO NOTHING.
func (c *ConflictBuilder) DoNothing() *InsertBuilder {
	c.ins.conflict.nothing = true
	return c.ins
}

// DoUpdateSet renders DO UPDATE SET. Use Excluded to refer to the value
// the colliding row proposed.
func (c *ConflictBuilder) DoUpdateSet(vals ...ColumnValue) *InsertBuilder {
	c.ins.conflict.set = vals
	return c.ins
}

// DoUpdateExcluded renders DO UPDATE SET col = EXCLUDED.col for each
// column: the common "overwrite with the new values" upsert.
func (c *ConflictBuilder) DoUpdateExcluded(cols ...ColRef) *InsertBuilder {
	for _, r := range cols {
		col := r.col()
		c.ins.conflict.set = append(c.ins.conflict.set, exprValue{col: col, expr: Excluded(col)})
	}
	return c.ins
}

// DoUpdateWhere restricts DO UPDATE to rows pred accepts.
func (c *ConflictBuilder) DoUpdateWhere(pred drops.Expression) *ConflictBuilder {
	c.ins.conflict.setWhen = pred
	return c
}

// Excluded references the value the conflicting row proposed for c, in
// a DO UPDATE SET.
func Excluded(c ColRef) drops.Expression {
	name := c.col().name
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString("EXCLUDED.")
		b.WriteIdent(name)
	})
}

// Returning adds RETURNING cols; with no columns it returns *.
func (i *InsertBuilder) Returning(cols ...drops.Expression) *InsertBuilder {
	if len(cols) == 0 {
		cols = []drops.Expression{drops.Raw("*")}
	}
	i.returning = cols
	return i
}

// columns returns the union of the columns the rows name, in table
// declaration order.
func (i *InsertBuilder) columns() []*Column {
	named := map[*Column]bool{}
	for _, row := range i.rows {
		for _, v := range row {
			named[i.ownColumn(v.column())] = true
		}
	}
	var out []*Column
	for _, c := range i.table.columns {
		if named[c] {
			out = append(out, c)
		}
	}
	return out
}

// ownColumn maps a handle to the table's declared column, panicking on
// a column of another table — an INSERT naming it would write the
// value into whichever column of this table shares its name.
func (i *InsertBuilder) ownColumn(c *Column) *Column {
	k := c.key()
	mine := i.table.byName[k.name]
	if mine == nil || mine.key() != k {
		panic(fmt.Sprintf("drops/duckdb: INSERT INTO %s binds column %q of %s", i.table.describe(), k.name,
			describeOwner(k)))
	}
	return mine
}

func describeOwner(c *Column) string {
	if c.table == nil {
		return "no table"
	}
	return c.table.describe()
}

// WriteSQL implements drops.Expression.
func (i *InsertBuilder) WriteSQL(b *drops.Builder) {
	b.WriteString("INSERT")
	b.WriteString(i.or)
	b.WriteString(" INTO ")
	i.table.writeName(b)
	switch {
	case i.query != nil && i.byName:
		b.WriteString(" BY NAME ")
		i.query.WriteSQL(b)
	case i.query != nil:
		writeBareCols(b, i.queryCols)
		b.WriteByte(' ')
		i.query.WriteSQL(b)
	case len(i.rows) == 0:
		b.WriteString(" DEFAULT VALUES")
	default:
		cols := i.columns()
		writeBareCols(b, cols)
		b.WriteString(" VALUES ")
		for r, row := range i.rows {
			if r > 0 {
				b.WriteString(", ")
			}
			byCol := make(map[*Column]ColumnValue, len(row))
			for _, v := range row {
				byCol[i.ownColumn(v.column())] = v
			}
			b.WriteByte('(')
			for j, c := range cols {
				if j > 0 {
					b.WriteString(", ")
				}
				if v, ok := byCol[c]; ok {
					v.writeValue(b)
				} else {
					b.WriteString("DEFAULT")
				}
			}
			b.WriteByte(')')
		}
	}
	if cc := i.conflict; cc != nil {
		b.WriteString(" ON CONFLICT")
		if len(cc.target) > 0 {
			writeBareCols(b, cc.target)
			if cc.where != nil {
				b.WriteString(" WHERE ")
				withBare(b, cc.where)
			}
		}
		if cc.nothing || len(cc.set) == 0 {
			b.WriteString(" DO NOTHING")
		} else {
			b.WriteString(" DO UPDATE SET ")
			writeAssignments(b, cc.set)
			if cc.setWhen != nil {
				b.WriteString(" WHERE ")
				cc.setWhen.WriteSQL(b)
			}
		}
	}
	writeReturning(b, i.returning)
}

func writeBareCols(b *drops.Builder, cols []*Column) {
	b.WriteString(" (")
	for j, c := range cols {
		if j > 0 {
			b.WriteString(", ")
		}
		b.WriteIdent(c.name)
	}
	b.WriteByte(')')
}

func withBare(b *drops.Builder, e drops.Expression) {
	prev := b.SetBareIdents(true)
	e.WriteSQL(b)
	b.SetBareIdents(prev)
}

// writeAssignments renders col = value pairs. The target is a bare
// name, as SET requires.
func writeAssignments(b *drops.Builder, vals []ColumnValue) {
	for j, v := range vals {
		if j > 0 {
			b.WriteString(", ")
		}
		b.WriteIdent(v.column().name)
		b.WriteString(" = ")
		v.writeValue(b)
	}
}

func writeReturning(b *drops.Builder, cols []drops.Expression) {
	if len(cols) == 0 {
		return
	}
	b.WriteString(" RETURNING ")
	prev := b.SetBareIdents(true)
	b.AppendList(", ", cols)
	b.SetBareIdents(prev)
}

// ToSQL renders the statement.
func (i *InsertBuilder) ToSQL() (sql string, args []any) { return ToSQL(i) }

// Exec runs the statement.
func (i *InsertBuilder) Exec(ctx context.Context) (drops.Result, error) {
	if i.db == nil {
		return nil, ErrNoDB
	}
	sql, args := i.ToSQL()
	return i.db.Exec(ctx, sql, args...)
}

// Rows runs the statement and returns its RETURNING rows.
func (i *InsertBuilder) Rows(ctx context.Context) (drops.Rows, error) {
	if i.db == nil {
		return nil, ErrNoDB
	}
	if len(i.returning) == 0 {
		return nil, ErrNoReturning
	}
	sql, args := i.ToSQL()
	return i.db.Query(ctx, sql, args...)
}

// Scan runs the statement and scans its RETURNING rows into dest.
func (i *InsertBuilder) Scan(ctx context.Context, dest any) error {
	rows, err := i.Rows(ctx)
	if err != nil {
		return err
	}
	return drops.ScanAll(rows, dest)
}
