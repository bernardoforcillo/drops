package duckdb

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/internal/drift"
)

// ErrPKNotSet is returned by Entity.Update when the row's primary key
// is still the zero value: there is no row to address.
var ErrPKNotSet = errors.New("drops/duckdb: primary key is not set")

// ErrKeyArity is returned when Get or Delete is given a different
// number of key values than the table's primary key has columns.
var ErrKeyArity = errors.New("drops/duckdb: wrong number of primary-key values")

// Entity maps a struct type T onto a table for CRUD by primary key.
//
// Fields bind to columns by the `drop:"name"` tag, else by field name,
// else by its camelCase form — the rules of drops.ScanOne. NewEntity
// checks the binding both ways at startup: a column no field receives,
// a field no column fills, and a nullable column bound to a field that
// cannot hold NULL are all reported there rather than on the first row
// that exposes them.
type Entity[T any] struct {
	table     *Table
	pks       []*Column
	pkFields  [][]int
	colFields []entityColField
	rowType   reflect.Type
}

type entityColField struct {
	col   *Column
	field []int
}

// EntityOption configures NewEntity.
type EntityOption func(*entityConfig)

type entityConfig struct {
	allowUnmapped map[string]bool
	allowAny      bool
	allowNullable map[string]bool
	allowAnyNull  bool
}

// AllowUnmappedColumns exempts the named columns from the check that
// every column is bound to a field.
func AllowUnmappedColumns(names ...string) EntityOption {
	return func(c *entityConfig) {
		if c.allowUnmapped == nil {
			c.allowUnmapped = map[string]bool{}
		}
		for _, n := range names {
			c.allowUnmapped[n] = true
		}
	}
}

// AllowAnyUnmappedColumn turns the column-binding check off.
func AllowAnyUnmappedColumn() EntityOption { return func(c *entityConfig) { c.allowAny = true } }

// AllowNullableColumns exempts the named columns from the check that a
// column admitting NULL is bound to a field that can hold one.
func AllowNullableColumns(names ...string) EntityOption {
	return func(c *entityConfig) {
		if c.allowNullable == nil {
			c.allowNullable = map[string]bool{}
		}
		for _, n := range names {
			c.allowNullable[n] = true
		}
	}
}

// AllowAnyNullableColumn turns the nullability check off.
func AllowAnyNullableColumn() EntityOption { return func(c *entityConfig) { c.allowAnyNull = true } }

// NewEntity binds T to t. It panics on a misconfiguration — T not a
// struct, a table with no primary key, a key column with no field, a
// binding the drift checks reject — because schemas are declared at
// startup, where a panic is a failed deploy rather than a failed
// request.
func NewEntity[T any](t *Table, opts ...EntityOption) *Entity[T] {
	var cfg entityConfig
	for _, o := range opts {
		o(&cfg)
	}
	var zero T
	rt := reflect.TypeOf(zero)
	for rt != nil && rt.Kind() == reflect.Pointer {
		rt = rt.Elem()
	}
	if rt == nil || rt.Kind() != reflect.Struct {
		panic("drops/duckdb: NewEntity requires T to be a struct")
	}
	fields := drops.StructFields(rt)

	pks := t.primaryKeyColumns()
	if len(pks) == 0 {
		panic(fmt.Sprintf("drops/duckdb: NewEntity[%s]: %s has no PRIMARY KEY", rt.Name(), t.describe()))
	}
	pkFields := make([][]int, len(pks))
	for i, c := range pks {
		idx, ok := fields[c.name]
		if !ok {
			panic(fmt.Sprintf("drops/duckdb: NewEntity[%s]: no struct field bound to key column %q", rt.Name(), c.name))
		}
		pkFields[i] = idx
	}
	var colFields []entityColField
	for _, c := range t.columns {
		if idx, ok := fields[c.name]; ok {
			colFields = append(colFields, entityColField{col: c, field: idx})
		}
	}
	if err := checkDrift(rt, t, colFields, cfg); err != nil {
		panic(err.Error())
	}
	return &Entity[T]{table: t, pks: pks, pkFields: pkFields, colFields: colFields, rowType: rt}
}

func checkDrift(rt reflect.Type, t *Table, colFields []entityColField, cfg entityConfig) error {
	if !cfg.allowAny {
		mapped := map[string]bool{}
		bound := map[string]bool{}
		for _, cf := range colFields {
			mapped[cf.col.name] = true
			bound[drift.FieldKey(cf.field)] = true
		}
		var missing []string
		for _, c := range t.columns {
			if !mapped[c.name] && !cfg.allowUnmapped[c.name] && !c.managed {
				missing = append(missing, c.name)
			}
		}
		if err := drift.Report("drops/duckdb", rt.Name(), t.name, missing,
			drift.SpareFields(rt, bound), "duckdb.AllowUnmappedColumns"); err != nil {
			return err
		}
	}
	if cfg.allowAnyNull {
		return nil
	}
	var bad []drift.NullMismatch
	for _, cf := range colFields {
		c := cf.col
		if !c.IsNullable() || cfg.allowNullable[c.name] {
			continue
		}
		ft := drift.FieldTypeAt(rt, cf.field)
		if ft == nil || drift.AcceptsNull(ft) {
			continue
		}
		bad = append(bad, drift.NullMismatch{
			Column: c.name, Field: drift.FieldPath(rt, cf.field), FieldType: ft.String(), Stated: c.nullStated,
		})
	}
	return drift.ReportNullable("drops/duckdb", rt.Name(), t.name, bad, "duckdb.AllowNullableColumns")
}

// Table returns the entity's table.
func (e *Entity[T]) Table() *Table { return e.table }

// PKs returns the primary-key columns in key order.
func (e *Entity[T]) PKs() []*Column { return e.pks }

func (e *Entity[T]) selectCols() []drops.Expression {
	out := make([]drops.Expression, len(e.colFields))
	for i, cf := range e.colFields {
		out[i] = cf.col
	}
	return out
}

func (e *Entity[T]) pkPredicate(key []any) (drops.Expression, error) {
	if len(key) != len(e.pks) {
		return nil, fmt.Errorf("%w: %s has %d key column(s), got %d value(s)", ErrKeyArity, e.table.describe(), len(e.pks), len(key))
	}
	preds := make([]drops.Expression, len(key))
	for i, c := range e.pks {
		preds[i] = Eq(c, drops.Param{Value: key[i]})
	}
	return And(preds...), nil
}

func (e *Entity[T]) isKey(c *Column) bool {
	for _, k := range e.pks {
		if k == c {
			return true
		}
	}
	return false
}

// Get returns the row whose primary key equals key — one value per key
// column — or ErrNoRows.
func (e *Entity[T]) Get(db *DB, ctx context.Context, key ...any) (T, error) {
	var out T
	pred, err := e.pkPredicate(key)
	if err != nil {
		return out, err
	}
	err = db.Select(e.selectCols()...).From(e.table).Where(pred).Limit(1).ScanOne(ctx, &out)
	return out, err
}

// bindings returns r's column values. On insert, a column whose field
// is still the zero value and which the database fills itself — it has
// a DEFAULT, or is a key — is left out so the database fills it; on
// update, key columns are left out because the statement addresses the
// row by them.
func (e *Entity[T]) bindings(rv reflect.Value, update bool) (vals []ColumnValue, omitted []entityColField) {
	for _, cf := range e.colFields {
		if update && e.isKey(cf.col) {
			continue
		}
		fv := rv.FieldByIndex(cf.field)
		if !update && fv.IsZero() && (cf.col.hasDefault || e.isKey(cf.col)) {
			omitted = append(omitted, cf)
			continue
		}
		vals = append(vals, columnValue{col: cf.col, val: fv.Interface()})
	}
	return vals, omitted
}

// Create inserts r. Columns the database filled — a key drawn from a
// sequence, a DEFAULT current_timestamp — are read back into r with
// RETURNING, so r afterwards is the row as stored.
func (e *Entity[T]) Create(db *DB, ctx context.Context, r *T) error {
	rv := reflect.ValueOf(r).Elem()
	vals, omitted := e.bindings(rv, false)
	ins := db.Insert(e.table).Values(vals...)
	if len(omitted) == 0 {
		_, err := ins.Exec(ctx)
		return err
	}
	ret := make([]drops.Expression, len(omitted))
	dests := make([]any, len(omitted))
	for i, cf := range omitted {
		ret[i] = cf.col
		dests[i] = rv.FieldByIndex(cf.field).Addr().Interface()
	}
	rows, err := ins.Returning(ret...).Rows(ctx)
	if err != nil {
		return err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return fmt.Errorf("drops/duckdb: INSERT ... RETURNING into %s produced no row", e.table.describe())
	}
	if err := rows.Scan(dests...); err != nil {
		return err
	}
	return rows.Err()
}

// CreateMany inserts rows in one multi-row INSERT. Values the database
// fills are not read back; use Create per row, or Insert with
// Returning, when they are needed.
func (e *Entity[T]) CreateMany(db *DB, ctx context.Context, rows []T) (drops.Result, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	ins := db.Insert(e.table)
	for i := range rows {
		vals, _ := e.bindings(reflect.ValueOf(&rows[i]).Elem(), false)
		ins.Values(vals...)
	}
	return ins.Exec(ctx)
}

// Update writes every non-key column of r to the row its key names.
// It returns ErrNoRows when no row has that key.
func (e *Entity[T]) Update(db *DB, ctx context.Context, r *T) error {
	rv := reflect.ValueOf(r).Elem()
	key := make([]any, len(e.pks))
	for i, idx := range e.pkFields {
		fv := rv.FieldByIndex(idx)
		if fv.IsZero() {
			return ErrPKNotSet
		}
		key[i] = fv.Interface()
	}
	pred, err := e.pkPredicate(key)
	if err != nil {
		return err
	}
	vals, _ := e.bindings(rv, true)
	if len(vals) == 0 {
		return nil
	}
	res, err := db.Update(e.table).Set(vals...).Where(pred).Exec(ctx)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNoRows
	}
	return nil
}

// Delete removes the row whose primary key equals key.
func (e *Entity[T]) Delete(db *DB, ctx context.Context, key ...any) (drops.Result, error) {
	pred, err := e.pkPredicate(key)
	if err != nil {
		return nil, err
	}
	return db.Delete(e.table).Where(pred).Exec(ctx)
}

// Query begins an entity-typed query.
func (e *Entity[T]) Query(db *DB) *EntityQuery[T] {
	return &EntityQuery[T]{e: e, sb: db.Select(e.selectCols()...).From(e.table)}
}

// EntityQuery is a SELECT over an entity's table that scans into T.
type EntityQuery[T any] struct {
	e  *Entity[T]
	sb *SelectBuilder
}

// Where ANDs predicates onto the query.
func (q *EntityQuery[T]) Where(preds ...drops.Expression) *EntityQuery[T] {
	q.sb.Where(preds...)
	return q
}

// OrderBy appends ORDER BY terms.
func (q *EntityQuery[T]) OrderBy(exprs ...drops.Expression) *EntityQuery[T] {
	q.sb.OrderBy(exprs...)
	return q
}

// Limit sets LIMIT.
func (q *EntityQuery[T]) Limit(n int64) *EntityQuery[T] { q.sb.Limit(n); return q }

// Offset sets OFFSET.
func (q *EntityQuery[T]) Offset(n int64) *EntityQuery[T] { q.sb.Offset(n); return q }

// ToSQL renders the query.
func (q *EntityQuery[T]) ToSQL() (string, []any) { return q.sb.ToSQL() }

// All returns every matching row.
func (q *EntityQuery[T]) All(ctx context.Context) ([]T, error) {
	var out []T
	if err := q.sb.Scan(ctx, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// One returns the first matching row, or ErrNoRows.
func (q *EntityQuery[T]) One(ctx context.Context) (T, error) {
	var out T
	cp := *q.sb
	err := cp.Limit(1).ScanOne(ctx, &out)
	return out, err
}

// Count returns the number of matching rows, ignoring any LIMIT,
// OFFSET and ORDER BY.
func (q *EntityQuery[T]) Count(ctx context.Context) (int64, error) {
	cp := *q.sb
	cp.columns = []drops.Expression{CountAll()}
	cp.orderBy, cp.limit, cp.offset = nil, nil, nil
	var n int64
	err := cp.ScanOne(ctx, &n)
	return n, err
}
