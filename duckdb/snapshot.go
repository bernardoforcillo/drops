package duckdb

import (
	"fmt"
	"sort"
	"strings"
)

// Schema is a registered set of tables, sequences, enum types and
// indexes — the declared side of CreateAll, BuildSnapshot, Diff and
// Push.
type Schema struct {
	tables    []*Table
	sequences []*Sequence
	enums     []*EnumType
	indexes   []*IndexDef
}

// IndexDef is an index declared on a Schema, so Diff and Push can
// compare and create it.
type IndexDef struct {
	Name    string
	Table   *Table
	Columns []*Column
	Unique  bool
}

// NewSchema returns a Schema holding tables.
func NewSchema(tables ...*Table) *Schema {
	return &Schema{tables: append([]*Table(nil), tables...)}
}

// Add registers more tables.
func (s *Schema) Add(tables ...*Table) *Schema { s.tables = append(s.tables, tables...); return s }

// AddSequence registers sequences.
func (s *Schema) AddSequence(seqs ...*Sequence) *Schema {
	s.sequences = append(s.sequences, seqs...)
	return s
}

// AddEnum registers enum types.
func (s *Schema) AddEnum(enums ...*EnumType) *Schema { s.enums = append(s.enums, enums...); return s }

// AddIndex registers an index on t.
func (s *Schema) AddIndex(name string, t *Table, cols ...ColRef) *Schema {
	mustIdent("index", name)
	s.indexes = append(s.indexes, &IndexDef{Name: name, Table: t, Columns: t.own("AddIndex", cols)})
	return s
}

// AddUniqueIndex registers a unique index on t.
func (s *Schema) AddUniqueIndex(name string, t *Table, cols ...ColRef) *Schema {
	mustIdent("index", name)
	s.indexes = append(s.indexes, &IndexDef{Name: name, Table: t, Columns: t.own("AddUniqueIndex", cols), Unique: true})
	return s
}

// Tables returns the registered tables in registration order.
func (s *Schema) Tables() []*Table { return s.tables }

// tablesInDependencyOrder orders the tables so each comes after every
// table it references. A cycle — which DuckDB cannot create anyway,
// having no ALTER TABLE ADD FOREIGN KEY — falls back to registration
// order for the tables caught in it.
func (s *Schema) tablesInDependencyOrder() []*Table {
	index := map[*Table]int{}
	for i, t := range s.tables {
		index[t] = i
	}
	deps := func(t *Table) []*Table {
		var out []*Table
		for _, c := range t.columns {
			if c.ref != nil {
				out = append(out, c.ref.Target.key().table)
			}
		}
		for _, fk := range t.foreignKeys {
			out = append(out, fk.TargetTable)
		}
		return out
	}
	state := map[*Table]int{} // 0 unvisited, 1 visiting, 2 done
	var out []*Table
	var visit func(*Table)
	visit = func(t *Table) {
		if state[t] != 0 {
			return
		}
		state[t] = 1
		for _, d := range deps(t) {
			if _, registered := index[d]; registered && d != t {
				visit(d)
			}
		}
		state[t] = 2
		out = append(out, t)
	}
	for _, t := range s.tables {
		visit(t)
	}
	return out
}

// DefaultSchema is the schema DuckDB puts a table in when none is
// named, and the one Introspect reads when none is given.
const DefaultSchema = "main"

// Snapshot is the shape of a DuckDB schema in a form two revisions can
// be compared in: BuildSnapshot makes one from declarations, Introspect
// from a live database, and Diff turns the difference into statements.
//
// It is normalised rather than verbatim. DuckDB does not keep the name
// a constraint was declared with, reports type aliases by their
// canonical names (TEXT is VARCHAR, INT is INTEGER) and rewrites CHECK
// expressions, so constraints are keyed by what they constrain, types
// are canonicalised, and expressions are compared after normalisation.
type Snapshot struct {
	Dialect   string                       `json:"dialect"`
	Tables    map[string]*TableSnapshot    `json:"tables"`
	Sequences map[string]*SequenceSnapshot `json:"sequences"`
	Enums     map[string]*EnumSnapshot     `json:"enums"`
}

// TableSnapshot is one table. Its key in Snapshot.Tables is
// "schema.name".
type TableSnapshot struct {
	Schema      string                    `json:"schema"`
	Name        string                    `json:"name"`
	Columns     []*ColumnSnapshot         `json:"columns"`
	PrimaryKey  []string                  `json:"primaryKey,omitempty"`
	Uniques     [][]string                `json:"uniques,omitempty"`
	Checks      []string                  `json:"checks,omitempty"`
	ForeignKeys []*ForeignKeySnapshot     `json:"foreignKeys,omitempty"`
	Indexes     map[string]*IndexSnapshot `json:"indexes,omitempty"`
}

// ColumnSnapshot is one column, in table order.
type ColumnSnapshot struct {
	Name    string  `json:"name"`
	Type    string  `json:"type"`
	NotNull bool    `json:"notNull"`
	Default *string `json:"default,omitempty"`
}

// ForeignKeySnapshot is one foreign key, keyed by what it links.
type ForeignKeySnapshot struct {
	Columns    []string `json:"columns"`
	RefSchema  string   `json:"refSchema"`
	RefTable   string   `json:"refTable"`
	RefColumns []string `json:"refColumns"`
}

// IndexSnapshot is one explicitly created index.
type IndexSnapshot struct {
	Name    string   `json:"name"`
	Unique  bool     `json:"unique"`
	Columns []string `json:"columns"`
}

// SequenceSnapshot is one sequence.
type SequenceSnapshot struct {
	Schema    string `json:"schema"`
	Name      string `json:"name"`
	Increment int64  `json:"increment"`
}

// EnumSnapshot is one enum type.
type EnumSnapshot struct {
	Name   string   `json:"name"`
	Labels []string `json:"labels"`
}

// EmptySnapshot returns a snapshot of a database with nothing in it.
func EmptySnapshot() *Snapshot {
	return &Snapshot{
		Dialect:   "duckdb",
		Tables:    map[string]*TableSnapshot{},
		Sequences: map[string]*SequenceSnapshot{},
		Enums:     map[string]*EnumSnapshot{},
	}
}

func tableKey(schema, name string) string {
	if schema == "" {
		schema = DefaultSchema
	}
	return schema + "." + name
}

func (ts *TableSnapshot) column(name string) *ColumnSnapshot {
	for _, c := range ts.Columns {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// BuildSnapshot captures the declared schema.
func BuildSnapshot(s *Schema) *Snapshot {
	snap := EmptySnapshot()
	enumNames := map[string]bool{}
	for _, e := range s.enums {
		snap.Enums[e.name] = &EnumSnapshot{Name: e.name, Labels: append([]string(nil), e.labels...)}
		enumNames[strings.ToUpper(e.name)] = true
	}
	for _, q := range s.sequences {
		schema := q.schema
		if schema == "" {
			schema = DefaultSchema
		}
		snap.Sequences[tableKey(q.schema, q.name)] = &SequenceSnapshot{Schema: schema, Name: q.name, Increment: q.increment}
	}
	for _, t := range s.tables {
		key := tableKey(t.schema, t.name)
		if _, dup := snap.Tables[key]; dup {
			panic(fmt.Sprintf("drops/duckdb: the schema registers %s twice", t.describe()))
		}
		snap.Tables[key] = snapshotTable(t)
	}
	for _, ix := range s.indexes {
		ts := snap.Tables[tableKey(ix.Table.schema, ix.Table.name)]
		if ts == nil {
			panic(fmt.Sprintf("drops/duckdb: index %q is on %s, which the schema does not register", ix.Name, ix.Table.describe()))
		}
		if ts.Indexes == nil {
			ts.Indexes = map[string]*IndexSnapshot{}
		}
		ts.Indexes[ix.Name] = &IndexSnapshot{Name: ix.Name, Unique: ix.Unique, Columns: colNames(ix.Columns)}
	}
	return snap
}

func snapshotTable(t *Table) *TableSnapshot {
	schema := t.schema
	if schema == "" {
		schema = DefaultSchema
	}
	ts := &TableSnapshot{Schema: schema, Name: t.name}
	for _, c := range t.columns {
		cs := &ColumnSnapshot{Name: c.name, Type: snapshotTypeOf(c.typ), NotNull: c.notNull}
		if c.hasDefault {
			d := normaliseExpr(c.defaultSQL)
			cs.Default = &d
		}
		ts.Columns = append(ts.Columns, cs)
		if c.unique {
			ts.Uniques = append(ts.Uniques, []string{c.name})
		}
		if c.check != "" {
			ts.Checks = append(ts.Checks, normaliseCheck(c.check))
		}
		if c.ref != nil {
			target := c.ref.Target.key()
			ts.ForeignKeys = append(ts.ForeignKeys, &ForeignKeySnapshot{
				Columns:    []string{c.name},
				RefSchema:  schemaOrDefault(target.table.schema),
				RefTable:   target.table.name,
				RefColumns: []string{target.name},
			})
		}
	}
	ts.PrimaryKey = colNames(t.primaryKeyColumns())
	for _, u := range t.uniques {
		ts.Uniques = append(ts.Uniques, colNames(u.cols))
	}
	for _, ch := range t.checks {
		ts.Checks = append(ts.Checks, normaliseCheck(ch.expr))
	}
	for _, fk := range t.foreignKeys {
		ts.ForeignKeys = append(ts.ForeignKeys, &ForeignKeySnapshot{
			Columns:    colNames(fk.Columns),
			RefSchema:  schemaOrDefault(fk.TargetTable.schema),
			RefTable:   fk.TargetTable.name,
			RefColumns: colNames(fk.TargetColumns),
		})
	}
	ts.normalise()
	return ts
}

// normalise sorts the order-free parts so two snapshots of the same
// table compare equal whatever order their constraints were declared
// or catalogued in.
func (ts *TableSnapshot) normalise() {
	sort.Slice(ts.Uniques, func(i, j int) bool { return strings.Join(ts.Uniques[i], ",") < strings.Join(ts.Uniques[j], ",") })
	sort.Strings(ts.Checks)
	sort.Slice(ts.ForeignKeys, func(i, j int) bool { return ts.ForeignKeys[i].key() < ts.ForeignKeys[j].key() })
}

func (fk *ForeignKeySnapshot) key() string {
	return strings.Join(fk.Columns, ",") + "->" + fk.RefSchema + "." + fk.RefTable + "(" + strings.Join(fk.RefColumns, ",") + ")"
}

func schemaOrDefault(s string) string {
	if s == "" {
		return DefaultSchema
	}
	return s
}

func colNames(cols []*Column) []string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = c.name
	}
	return out
}

// typeAliases maps every alias DuckDB accepts to the name its catalogue
// reports, so a declared Custom("x", "INT") compares equal to the
// INTEGER the database answers with.
var typeAliases = map[string]string{
	"INT": "INTEGER", "INT4": "INTEGER", "SIGNED": "INTEGER", "INT32": "INTEGER",
	"INT8": "BIGINT", "LONG": "BIGINT", "INT64": "BIGINT",
	"INT2": "SMALLINT", "SHORT": "SMALLINT", "INT16": "SMALLINT",
	"INT1":   "TINYINT",
	"INT128": "HUGEINT",
	"UINT8":  "UTINYINT", "UINT16": "USMALLINT", "UINT32": "UINTEGER", "UINT64": "UBIGINT",
	"BOOL": "BOOLEAN", "LOGICAL": "BOOLEAN",
	"REAL": "FLOAT", "FLOAT4": "FLOAT",
	"FLOAT8": "DOUBLE",
	"STRING": "VARCHAR", "TEXT": "VARCHAR", "CHAR": "VARCHAR", "BPCHAR": "VARCHAR", "NVARCHAR": "VARCHAR",
	"BYTEA": "BLOB", "BINARY": "BLOB", "VARBINARY": "BLOB",
	"DATETIME":    "TIMESTAMP",
	"TIMESTAMPTZ": "TIMESTAMP WITH TIME ZONE",
	"NUMERIC":     "DECIMAL",
}

// snapshotTypeOf returns the type as the catalogue will report it.
func snapshotTypeOf(t ColumnType) string {
	if st, ok := t.(interface{ snapshotType() string }); ok {
		return st.snapshotType()
	}
	return normaliseType(t.TypeSQL())
}

// formatEnumType renders the canonical ENUM('a','b') form.
func formatEnumType(labels []string) string {
	var sb strings.Builder
	sb.WriteString("ENUM(")
	for i, l := range labels {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(quoteLiteral(l))
	}
	sb.WriteByte(')')
	return sb.String()
}

// parseEnumType reads the labels out of the catalogue's
// ENUM('a', 'b') form.
func parseEnumType(t string) ([]string, bool) {
	if len(t) < 6 || !strings.EqualFold(t[:5], "ENUM(") || !strings.HasSuffix(t, ")") {
		return nil, false
	}
	body := t[5 : len(t)-1]
	var labels []string
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case ' ', ',':
			continue
		case '\'':
			var sb strings.Builder
			j := i + 1
			for ; j < len(body); j++ {
				if body[j] == '\'' {
					if j+1 < len(body) && body[j+1] == '\'' {
						sb.WriteByte('\'')
						j++
						continue
					}
					break
				}
				sb.WriteByte(body[j])
			}
			labels = append(labels, sb.String())
			i = j
		default:
			return nil, false
		}
	}
	return labels, true
}

// normaliseType canonicalises a type declaration: upper case, aliases
// resolved, a VARCHAR length dropped (DuckDB does not keep it), the
// default DECIMAL precision made explicit, quotes around a user type
// removed.
func normaliseType(t string) string {
	t = strings.TrimSpace(t)
	if labels, ok := parseEnumType(t); ok {
		return formatEnumType(labels)
	}
	if strings.HasPrefix(t, `"`) && strings.HasSuffix(t, `"`) && len(t) >= 2 && !strings.Contains(t[1:len(t)-1], `"`) {
		return t[1 : len(t)-1]
	}
	// Array suffixes — [], [3] — come off first, so the element type
	// below them is normalised on its own.
	suffix := ""
	for strings.HasSuffix(t, "]") {
		i := strings.LastIndexByte(t, '[')
		if i < 0 || i < strings.LastIndexByte(t, ')') {
			break
		}
		suffix = strings.ReplaceAll(t[i:], " ", "") + suffix
		t = strings.TrimSpace(t[:i])
	}
	if i := strings.IndexByte(t, '('); i > 0 && strings.HasSuffix(t, ")") {
		if b := strings.ToUpper(strings.TrimSpace(t[:i])); b == "STRUCT" || b == "MAP" {
			return normaliseNested(b, t[i+1:len(t)-1]) + suffix
		}
	}
	u := strings.ToUpper(t)
	base, args := u, ""
	if i := strings.IndexByte(u, '('); i >= 0 && strings.HasSuffix(u, ")") {
		base, args = strings.TrimSpace(u[:i]), strings.ReplaceAll(u[i:], " ", "")
	}
	if canon, ok := typeAliases[base]; ok {
		base = canon
	}
	switch base {
	case "VARCHAR", "BLOB":
		args = ""
	case "DECIMAL":
		if args == "" {
			args = "(18,3)"
		} else if !strings.Contains(args, ",") {
			args = strings.TrimSuffix(args, ")") + ",0)"
		}
	}
	return base + args + suffix
}

// normaliseNested canonicalises the inside of a STRUCT or a MAP — the
// field and element types — so an alias nested in one compares equal
// to the catalogue's name for it: STRUCT(a INT, b TEXT[]) and
// STRUCT(a INTEGER, b VARCHAR[]) meet. A STRUCT field name is kept as
// written, unquoted: DuckDB quotes one only when it has to, and drops
// always quotes, so the quotes are the one difference to drop.
func normaliseNested(base, inner string) string {
	parts := splitTopLevel(inner)
	for i, p := range parts {
		p = strings.TrimSpace(p)
		if base == "STRUCT" {
			name, rest := splitFieldName(p)
			p = name + " " + normaliseType(rest)
		} else {
			p = normaliseType(p)
		}
		parts[i] = p
	}
	return base + "(" + strings.Join(parts, ",") + ")"
}

// splitFieldName splits a STRUCT field declaration into its (unquoted)
// name and its type.
func splitFieldName(p string) (name, typ string) {
	if strings.HasPrefix(p, `"`) {
		var sb strings.Builder
		for i := 1; i < len(p); i++ {
			if p[i] == '"' {
				if i+1 < len(p) && p[i+1] == '"' {
					sb.WriteByte('"')
					i++
					continue
				}
				return sb.String(), strings.TrimSpace(p[i+1:])
			}
			sb.WriteByte(p[i])
		}
		return sb.String(), ""
	}
	if j := strings.IndexByte(p, ' '); j > 0 {
		return p[:j], strings.TrimSpace(p[j+1:])
	}
	return p, ""
}

// normaliseExpr canonicalises a default or CHECK expression enough
// that DuckDB's rewriting of it compares equal to the declaration:
// whitespace and the outer parentheses go, keywords and identifiers
// outside string literals are lower-cased, and identifier quotes are
// dropped.
func normaliseExpr(e string) string {
	var sb strings.Builder
	inStr := false
	for i := 0; i < len(e); i++ {
		c := e[i]
		switch {
		case inStr:
			sb.WriteByte(c)
			if c == '\'' {
				if i+1 < len(e) && e[i+1] == '\'' {
					sb.WriteByte('\'')
					i++
				} else {
					inStr = false
				}
			}
		case c == '\'':
			inStr = true
			sb.WriteByte(c)
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '"':
		case c >= 'A' && c <= 'Z':
			sb.WriteByte(c + ('a' - 'A'))
		default:
			sb.WriteByte(c)
		}
	}
	out := sb.String()
	for len(out) >= 2 && out[0] == '(' && out[len(out)-1] == ')' && balanced(out[1:len(out)-1]) {
		out = out[1 : len(out)-1]
	}
	return out
}

// normaliseCheck is normaliseExpr with every parenthesis outside a
// string literal removed as well. DuckDB stores a CHECK fully
// parenthesised — a > 0 AND a < 10 comes back as
// ((a > 0) AND (a < 10)) — and no amount of stripping the outer pair
// recovers the declaration. Dropping them all makes (a + b) * c and
// a + b * c compare equal, which is the price: a CHECK edited only in
// its grouping is not seen as drift.
func normaliseCheck(e string) string {
	n := normaliseExpr(e)
	var sb strings.Builder
	inStr := false
	for i := 0; i < len(n); i++ {
		c := n[i]
		if c == '\'' {
			inStr = !inStr
		}
		if !inStr && (c == '(' || c == ')') {
			continue
		}
		sb.WriteByte(c)
	}
	return sb.String()
}

// balanced reports whether the parentheses outside string literals in
// s pair up — whether stripping an outer pair left a well-formed
// expression rather than "a) + (b".
func balanced(s string) bool {
	depth, inStr := 0, false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\'':
			inStr = !inStr
		case inStr:
		case c == '(':
			depth++
		case c == ')':
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	return depth == 0
}
