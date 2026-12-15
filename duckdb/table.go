package duckdb

import (
	"fmt"
	"strings"

	"github.com/bernardoforcillo/drops"
)

// Table is a DuckDB table declaration: its name, optional schema, and
// columns, plus the table-level constraints the column handles cannot
// express on their own.
type Table struct {
	catalog string
	schema  string
	name    string
	alias   string
	columns []*Column
	byName  map[string]*Column

	compositePK []*Column
	uniques     []*namedCols
	checks      []namedCheck
	foreignKeys []*CompositeFK

	filters *filterSet
}

type namedCols struct {
	name string
	cols []*Column
}

type namedCheck struct {
	name string
	expr string
}

// CompositeFK is a table-level (possibly multi-column) foreign key.
type CompositeFK struct {
	Name          string
	Columns       []*Column
	TargetTable   *Table
	TargetColumns []*Column
	OnDelete      string
	OnUpdate      string
}

// NewTable declares a table in the connection's default schema.
func NewTable(name string) *Table {
	mustIdent("table", name)
	return &Table{name: name, byName: map[string]*Column{}, filters: &filterSet{}}
}

// NewSchemaTable declares a table in a named schema; it renders as
// "schema"."name".
func NewSchemaTable(schema, name string) *Table {
	mustIdent("schema", schema)
	t := NewTable(name)
	t.schema = schema
	return t
}

// NewCatalogTable declares a table in another database — one attached
// with Attach — rendered "catalog"."schema"."name". schema "" means
// main.
//
// Such a table is for querying and writing. Introspect, CheckDrift and
// Push read the current database only, so a schema registering one
// compares it against nothing.
func NewCatalogTable(catalog, schema, name string) *Table {
	mustIdent("catalog", catalog)
	if schema == "" {
		schema = DefaultSchema
	}
	t := NewSchemaTable(schema, name)
	t.catalog = catalog
	return t
}

// Catalog returns the database the table lives in, or "" for the
// current one.
func (t *Table) Catalog() string { return t.catalog }

// Add attaches c to t and returns it, so a column can be declared and
// kept in one expression:
//
//	var UserID = duckdb.Add(Users, duckdb.BigInt("id").PrimaryKey())
//
// It panics on a second column of the same name.
func Add[T any](t *Table, c *Col[T]) *Col[T] {
	t.add(c.Column)
	return c
}

func (t *Table) add(c *Column) {
	if _, dup := t.byName[c.name]; dup {
		panic(fmt.Sprintf("drops/duckdb: %s already has a column %q", t.describe(), c.name))
	}
	if c.table != nil {
		panic(fmt.Sprintf("drops/duckdb: column %q already belongs to %s", c.name, c.table.describe()))
	}
	c.table = t
	t.columns = append(t.columns, c)
	t.byName[c.name] = c
}

// Name returns the table name.
func (t *Table) Name() string { return t.name }

// Schema returns the table's schema, or "" for the default one.
func (t *Table) Schema() string { return t.schema }

// Alias returns the query-scope alias, or "" for the table itself.
func (t *Table) Alias() string { return t.alias }

// Columns returns the columns in declaration order.
func (t *Table) Columns() []*Column { return t.columns }

// Col returns the column named name, or nil.
func (t *Table) Col(name string) *Column { return t.byName[name] }

// As returns an aliased copy of the table for self-joins and
// readability. Its columns render qualified by the alias; use
// (*Col[T]).Of to reach one through a typed handle.
func (t *Table) As(alias string) *Table {
	mustIdent("alias", alias)
	cp := *t
	cp.alias = alias
	cp.columns = make([]*Column, len(t.columns))
	cp.byName = make(map[string]*Column, len(t.columns))
	for i, c := range t.columns {
		a := *c
		a.table = &cp
		a.origin = c.key()
		cp.columns[i] = &a
		cp.byName[a.name] = &a
	}
	return &cp
}

// PrimaryKey declares a composite primary key. Each member becomes NOT
// NULL, as it is in the database. For a single column,
// (*Col[T]).PrimaryKey reads better and means the same.
func (t *Table) PrimaryKey(cols ...ColRef) *Table {
	if len(cols) == 0 {
		panic(fmt.Sprintf("drops/duckdb: %s: PrimaryKey needs at least one column", t.describe()))
	}
	t.compositePK = t.own("PrimaryKey", cols)
	for _, c := range t.compositePK {
		c.notNull, c.nullStated = true, true
	}
	return t
}

// AddUnique declares a named, possibly multi-column, UNIQUE constraint.
//
// DuckDB names constraints itself and does not keep a name given in
// CREATE TABLE, so name is drops' own handle for the constraint — it
// keys the snapshot — rather than something the catalogue reports.
func (t *Table) AddUnique(name string, cols ...ColRef) *Table {
	mustIdent("constraint", name)
	t.uniques = append(t.uniques, &namedCols{name: name, cols: t.own("AddUnique", cols)})
	return t
}

// AddCheck declares a named table-level CHECK constraint. expr is SQL
// text written verbatim.
func (t *Table) AddCheck(name, expr string) *Table {
	mustIdent("constraint", name)
	t.checks = append(t.checks, namedCheck{name: name, expr: expr})
	return t
}

// ForeignKey declares a single-column foreign key at table level —
// the same constraint (*Col[T]).References declares, for a column whose
// typed handle is not to hand.
func (t *Table) ForeignKey(col, target ColRef, opts ...func(*FK)) *Table {
	return t.ForeignKeyN([]ColRef{col}, target.col().table, []ColRef{target}, opts...)
}

// ForeignKeyN declares a multi-column foreign key referencing
// targetCols of target, which have to be its primary key or a UNIQUE
// set of it — DuckDB requires the referenced columns be one.
func (t *Table) ForeignKeyN(cols []ColRef, target *Table, targetCols []ColRef, opts ...func(*FK)) *Table {
	if len(cols) == 0 || len(cols) != len(targetCols) {
		panic(fmt.Sprintf("drops/duckdb: %s: ForeignKeyN needs as many target columns as local ones", t.describe()))
	}
	var fk FK
	for _, o := range opts {
		o(&fk)
	}
	local := t.own("ForeignKeyN", cols)
	remote := target.own("ForeignKeyN target", targetCols)
	t.foreignKeys = append(t.foreignKeys, &CompositeFK{
		Name:          fkName(t.name, local, target.name, remote),
		Columns:       local,
		TargetTable:   target,
		TargetColumns: remote,
		OnDelete:      fk.OnDelete,
		OnUpdate:      fk.OnUpdate,
	})
	return t
}

// CompositePrimaryKey returns the columns declared with PrimaryKey.
func (t *Table) CompositePrimaryKey() []*Column { return t.compositePK }

// ForeignKeys returns the table-level foreign keys.
func (t *Table) ForeignKeys() []*CompositeFK { return t.foreignKeys }

// own resolves cols to t's declared columns, panicking on a handle of
// another table: a constraint naming a column the table does not have
// is a schema the database would refuse, and refusing it here says
// which declaration was wrong.
func (t *Table) own(what string, cols []ColRef) []*Column {
	out := make([]*Column, len(cols))
	for i, r := range cols {
		c := r.col().key()
		mine := t.byName[c.name]
		if mine == nil || mine.key() != c {
			panic(fmt.Sprintf("drops/duckdb: %s.%s: column %q is not a column of this table", t.describe(), what, c.name))
		}
		out[i] = mine.key()
	}
	return out
}

// primaryKeyColumns returns the key columns in key order, whichever of
// the two spellings declared them.
func (t *Table) primaryKeyColumns() []*Column {
	if len(t.compositePK) > 0 {
		return t.compositePK
	}
	var out []*Column
	for _, c := range t.columns {
		if c.primary {
			out = append(out, c.key())
		}
	}
	return out
}

// writeName writes the (schema-qualified) table name.
func (t *Table) writeName(b *drops.Builder) {
	if t.catalog != "" {
		b.WriteQualified(t.catalog, t.schema, t.name)
		return
	}
	if t.schema != "" {
		b.WriteQualified(t.schema, t.name)
		return
	}
	b.WriteIdent(t.name)
}

// writeFrom writes the table as a FROM or JOIN entry, with its alias.
func (t *Table) writeFrom(b *drops.Builder) {
	t.writeName(b)
	if t.alias != "" {
		b.WriteString(" AS ")
		b.WriteIdent(t.alias)
	}
}

// writeRef writes the identifier that qualifies the table's columns.
func (t *Table) writeRef(b *drops.Builder) {
	if t.alias != "" {
		b.WriteIdent(t.alias)
		return
	}
	t.writeName(b)
}

// WriteSQL implements drops.Expression with the FROM form.
func (t *Table) WriteSQL(b *drops.Builder) { t.writeFrom(b) }

func (t *Table) describe() string {
	s := "table " + t.name
	if t.schema != "" {
		s = "table " + t.schema + "." + t.name
	}
	if t.catalog != "" {
		s = "table " + t.catalog + "." + t.schema + "." + t.name
	}
	if t.alias != "" {
		s += " (as " + t.alias + ")"
	}
	return s
}

// Sequence is a DuckDB sequence — the generator behind an
// auto-incrementing key, which DuckDB spells as
// DEFAULT nextval('seq') rather than SERIAL. See
// (*Col[T]).DefaultNextval.
type Sequence struct {
	schema    string
	name      string
	start     int64
	increment int64
}

// NewSequence declares a sequence starting at 1 and counting by 1.
func NewSequence(name string) *Sequence {
	mustIdent("sequence", name)
	return &Sequence{name: name, start: 1, increment: 1}
}

// NewSchemaSequence declares a sequence in a named schema.
func NewSchemaSequence(schema, name string) *Sequence {
	mustIdent("schema", schema)
	s := NewSequence(name)
	s.schema = schema
	return s
}

// StartWith sets the first value the sequence hands out.
func (s *Sequence) StartWith(n int64) *Sequence { s.start = n; return s }

// IncrementBy sets the step between values; it must not be zero.
func (s *Sequence) IncrementBy(n int64) *Sequence {
	if n == 0 {
		panic(fmt.Sprintf("drops/duckdb: sequence %q: INCREMENT BY 0 never advances", s.name))
	}
	s.increment = n
	return s
}

// Name returns the sequence name.
func (s *Sequence) Name() string { return s.name }

// Nextval renders nextval('<seq>'), for a statement that draws a value
// explicitly.
func (s *Sequence) Nextval() drops.Expression {
	return drops.Raw("nextval(" + quoteLiteral(s.qualifiedName()) + ")")
}

func (s *Sequence) qualifiedName() string {
	if s.schema != "" {
		return s.schema + "." + s.name
	}
	return s.name
}

func (s *Sequence) writeName(b *drops.Builder) {
	if s.schema != "" {
		b.WriteQualified(s.schema, s.name)
		return
	}
	b.WriteIdent(s.name)
}

// EnumType is a named DuckDB ENUM. Declare columns of it with Enum, and
// create it with CreateEnum before the tables that use it.
type EnumType struct {
	name   string
	labels []string
}

// NewEnum declares an ENUM type with the given labels, in order.
func NewEnum(name string, labels ...string) *EnumType {
	mustIdent("enum", name)
	if len(labels) == 0 {
		panic(fmt.Sprintf("drops/duckdb: enum %q needs at least one label", name))
	}
	seen := map[string]bool{}
	for _, l := range labels {
		if seen[l] {
			panic(fmt.Sprintf("drops/duckdb: enum %q repeats the label %q", name, l))
		}
		seen[l] = true
	}
	return &EnumType{name: name, labels: append([]string(nil), labels...)}
}

// Name returns the type name.
func (e *EnumType) Name() string { return e.name }

// Labels returns the labels in declaration order.
func (e *EnumType) Labels() []string { return append([]string(nil), e.labels...) }

// fkName builds the foreign-key name drops uses as the snapshot key:
// <table>_<cols>_<target>_<cols>_fkey.
func fkName(from string, cols []*Column, to string, targetCols []*Column) string {
	var sb strings.Builder
	sb.WriteString(from)
	for _, c := range cols {
		sb.WriteByte('_')
		sb.WriteString(c.name)
	}
	sb.WriteByte('_')
	sb.WriteString(to)
	for _, c := range targetCols {
		sb.WriteByte('_')
		sb.WriteString(c.name)
	}
	sb.WriteString("_fkey")
	return sb.String()
}

// mustIdent refuses an identifier no statement could carry. Quoting
// makes every other string safe to send; an empty name or one holding
// a NUL byte is not one DuckDB can store.
func mustIdent(what, name string) {
	if name == "" {
		panic("drops/duckdb: empty " + what + " name")
	}
	if strings.IndexByte(name, 0) >= 0 {
		panic(fmt.Sprintf("drops/duckdb: %s name %q contains a NUL byte", what, name))
	}
}

// quoteLiteral renders s as a SQL string literal.
func quoteLiteral(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// quoteTypeName renders a user-defined type name for a column
// declaration.
func quoteTypeName(name string) string { return drops.StdQuoteIdent(name) }
