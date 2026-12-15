package duckdb

import (
	"context"
	"fmt"

	"github.com/bernardoforcillo/drops"
)

// UpdateBuilder builds an UPDATE. Create one with DB.Update.
type UpdateBuilder struct {
	db        *DB
	table     *Table
	set       []ColumnValue
	from      []drops.Expression
	wheres    []drops.Expression
	returning []drops.Expression
	all       bool
	scope     filterScope
}

// Set appends assignments.
func (u *UpdateBuilder) Set(vals ...ColumnValue) *UpdateBuilder {
	for _, v := range vals {
		u.ownColumn(v.column())
	}
	u.set = append(u.set, vals...)
	return u
}

// SetExpr assigns an expression to col: SetExpr(Hits, duckdb.Plus(Hits, 1)).
func (u *UpdateBuilder) SetExpr(col ColRef, e drops.Expression) *UpdateBuilder {
	return u.Set(exprValue{col: col.col(), expr: e})
}

// From adds a FROM list, for an UPDATE that joins against another
// table in its WHERE clause.
func (u *UpdateBuilder) From(t *Table) *UpdateBuilder { u.from = append(u.from, t); return u }

// Where ANDs predicates onto the WHERE clause.
func (u *UpdateBuilder) Where(preds ...drops.Expression) *UpdateBuilder {
	u.wheres = append(u.wheres, dropNil(preds)...)
	return u
}

// All states that the UPDATE is meant to touch every row. Without it,
// an UPDATE with no WHERE clause is refused with ErrUnboundedWrite —
// the predicate that was forgotten is far more common than the table
// that was meant to be rewritten whole.
func (u *UpdateBuilder) All() *UpdateBuilder { u.all = true; return u }

// Returning adds RETURNING cols; with no columns it returns *.
func (u *UpdateBuilder) Returning(cols ...drops.Expression) *UpdateBuilder {
	if len(cols) == 0 {
		cols = []drops.Expression{drops.Raw("*")}
	}
	u.returning = cols
	return u
}

func (u *UpdateBuilder) ownColumn(c *Column) {
	k := c.key()
	mine := u.table.byName[k.name]
	if mine == nil || mine.key() != k {
		panic(fmt.Sprintf("drops/duckdb: UPDATE %s sets column %q of %s", u.table.describe(), k.name, describeOwner(k)))
	}
}

// WriteSQL implements drops.Expression.
func (u *UpdateBuilder) WriteSQL(b *drops.Builder) {
	b.WriteString("UPDATE ")
	u.table.writeFrom(b)
	b.WriteString(" SET ")
	writeAssignments(b, u.set)
	if len(u.from) > 0 {
		b.WriteString(" FROM ")
		b.AppendList(", ", u.from)
	}
	if wheres := u.scope.scopedWheres(u.wheres, append([]drops.Expression{u.table}, u.from...)...); len(wheres) > 0 {
		b.WriteString(" WHERE ")
		And(wheres...).WriteSQL(b)
	}
	writeReturning(b, u.returning)
}

// ToSQL renders the statement.
func (u *UpdateBuilder) ToSQL() (sql string, args []any) { return ToSQL(u) }

func (u *UpdateBuilder) check() error {
	if u.db == nil {
		return ErrNoDB
	}
	if len(u.set) == 0 {
		return ErrEmptyUpdate
	}
	if len(u.wheres) == 0 && !u.all {
		return fmt.Errorf("%w: UPDATE %s", ErrUnboundedWrite, u.table.describe())
	}
	return nil
}

// Exec runs the statement.
func (u *UpdateBuilder) Exec(ctx context.Context) (drops.Result, error) {
	if err := u.check(); err != nil {
		return nil, err
	}
	sql, args := u.ToSQL()
	return u.db.Exec(ctx, sql, args...)
}

// Rows runs the statement and returns its RETURNING rows.
func (u *UpdateBuilder) Rows(ctx context.Context) (drops.Rows, error) {
	if err := u.check(); err != nil {
		return nil, err
	}
	if len(u.returning) == 0 {
		return nil, ErrNoReturning
	}
	sql, args := u.ToSQL()
	return u.db.Query(ctx, sql, args...)
}

// Scan runs the statement and scans its RETURNING rows into dest.
func (u *UpdateBuilder) Scan(ctx context.Context, dest any) error {
	rows, err := u.Rows(ctx)
	if err != nil {
		return err
	}
	return drops.ScanAll(rows, dest)
}

// DeleteBuilder builds a DELETE. Create one with DB.Delete.
type DeleteBuilder struct {
	db        *DB
	table     *Table
	using     []drops.Expression
	wheres    []drops.Expression
	returning []drops.Expression
	all       bool
	scope     filterScope
}

// Using adds a USING list, for a DELETE that joins against another
// table in its WHERE clause.
func (d *DeleteBuilder) Using(t *Table) *DeleteBuilder { d.using = append(d.using, t); return d }

// Where ANDs predicates onto the WHERE clause.
func (d *DeleteBuilder) Where(preds ...drops.Expression) *DeleteBuilder {
	d.wheres = append(d.wheres, dropNil(preds)...)
	return d
}

// All states that the DELETE is meant to remove every row; see
// UpdateBuilder.All.
func (d *DeleteBuilder) All() *DeleteBuilder { d.all = true; return d }

// Returning adds RETURNING cols; with no columns it returns *.
func (d *DeleteBuilder) Returning(cols ...drops.Expression) *DeleteBuilder {
	if len(cols) == 0 {
		cols = []drops.Expression{drops.Raw("*")}
	}
	d.returning = cols
	return d
}

// WriteSQL implements drops.Expression.
func (d *DeleteBuilder) WriteSQL(b *drops.Builder) {
	b.WriteString("DELETE FROM ")
	d.table.writeFrom(b)
	if len(d.using) > 0 {
		b.WriteString(" USING ")
		b.AppendList(", ", d.using)
	}
	if wheres := d.scope.scopedWheres(d.wheres, append([]drops.Expression{d.table}, d.using...)...); len(wheres) > 0 {
		b.WriteString(" WHERE ")
		And(wheres...).WriteSQL(b)
	}
	writeReturning(b, d.returning)
}

// ToSQL renders the statement.
func (d *DeleteBuilder) ToSQL() (sql string, args []any) { return ToSQL(d) }

func (d *DeleteBuilder) check() error {
	if d.db == nil {
		return ErrNoDB
	}
	if len(d.wheres) == 0 && !d.all {
		return fmt.Errorf("%w: DELETE FROM %s", ErrUnboundedWrite, d.table.describe())
	}
	return nil
}

// Exec runs the statement.
func (d *DeleteBuilder) Exec(ctx context.Context) (drops.Result, error) {
	if err := d.check(); err != nil {
		return nil, err
	}
	sql, args := d.ToSQL()
	return d.db.Exec(ctx, sql, args...)
}

// Rows runs the statement and returns its RETURNING rows.
func (d *DeleteBuilder) Rows(ctx context.Context) (drops.Rows, error) {
	if err := d.check(); err != nil {
		return nil, err
	}
	if len(d.returning) == 0 {
		return nil, ErrNoReturning
	}
	sql, args := d.ToSQL()
	return d.db.Query(ctx, sql, args...)
}

// Scan runs the statement and scans its RETURNING rows into dest.
func (d *DeleteBuilder) Scan(ctx context.Context, dest any) error {
	rows, err := d.Rows(ctx)
	if err != nil {
		return err
	}
	return drops.ScanAll(rows, dest)
}
