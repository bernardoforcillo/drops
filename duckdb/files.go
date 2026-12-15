package duckdb

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/bernardoforcillo/drops"
)

// FileSource is a table function over files — read_parquet, read_csv,
// read_json — usable wherever a table is: FROM, JOIN, a CTE body, an
// INSERT ... SELECT.
//
//	src := duckdb.ReadParquet("s3://bucket/events/*.parquet").HivePartitioning()
//	db.Select(duckdb.CountAll()).FromExpr(src)
//
// The paths are bound as parameters, never written into the SQL, so a
// path built from input cannot break out of its string. Options are
// written as literals, because DuckDB requires them to be constants
// when the statement is bound.
type FileSource struct {
	fn    string
	paths []string
	opts  []fileOption
	alias string
}

type fileOption struct {
	name  string
	value string // rendered literal
}

// ReadParquet reads one or more Parquet files. A path may be a glob.
func ReadParquet(paths ...string) *FileSource { return newFileSource("read_parquet", paths) }

// ReadCSV reads one or more CSV files, sniffing the dialect and column
// types unless options say otherwise.
func ReadCSV(paths ...string) *FileSource { return newFileSource("read_csv", paths) }

// ReadJSON reads one or more JSON or newline-delimited JSON files.
func ReadJSON(paths ...string) *FileSource { return newFileSource("read_json", paths) }

func newFileSource(fn string, paths []string) *FileSource {
	if len(paths) == 0 {
		panic("drops/duckdb: " + fn + " needs at least one path")
	}
	return &FileSource{fn: fn, paths: append([]string(nil), paths...)}
}

// Option sets a named option of the table function: Option("header",
// true), Option("delim", "|"), Option("columns", map[string]string{...}).
//
// value may be a bool, an integer, a float, a string, a []string (a
// LIST literal) or a map[string]string (a STRUCT literal, keys sorted).
// The name is checked to be a plain identifier; anything else panics,
// because it would be SQL text.
func (s *FileSource) Option(name string, value any) *FileSource {
	s.opts = append(s.opts, fileOption{name: optionName(name), value: optionLiteral(name, value)})
	return s
}

// Filename adds a filename column holding the file each row came from.
func (s *FileSource) Filename() *FileSource { return s.Option("filename", true) }

// HivePartitioning reads key=value directories in the path as columns.
func (s *FileSource) HivePartitioning() *FileSource { return s.Option("hive_partitioning", true) }

// UnionByName matches columns across files by name rather than by
// position, filling a column one file lacks with NULL.
func (s *FileSource) UnionByName() *FileSource { return s.Option("union_by_name", true) }

// Header states whether a CSV file's first line is a header.
func (s *FileSource) Header(on bool) *FileSource { return s.Option("header", on) }

// Delim sets a CSV file's delimiter.
func (s *FileSource) Delim(d string) *FileSource { return s.Option("delim", d) }

// As names the source in the query, so its columns can be referenced
// as alias.col — through Col, or through a declared table's handles
// with Shaped.
func (s *FileSource) As(alias string) *FileSource {
	mustIdent("alias", alias)
	cp := *s
	cp.alias = alias
	return &cp
}

// Shaped names the source after t, so t's typed column handles refer
// to the file's columns:
//
//	src := duckdb.ReadParquet(path).Shaped(Events)
//	db.Select(EventKind, duckdb.CountAll()).FromExpr(src).Where(EventAt.Gte(since)).GroupBy(EventKind)
//
// It is the typed query over a file: the file is expected to have the
// table's columns, and a query naming one it lacks fails in the
// binder. A table in a named schema renders its columns as
// "schema"."table"."col", which no alias can satisfy; give such a
// table an alias with t.As first.
func (s *FileSource) Shaped(t *Table) *FileSource {
	if t.alias == "" && t.schema != "" {
		panic(fmt.Sprintf("drops/duckdb: Shaped(%s): a schema-qualified table cannot name a file source; use Shaped(t.As(...))",
			t.describe()))
	}
	name := t.alias
	if name == "" {
		name = t.name
	}
	return s.As(name)
}

// Col references a column of the source by name, qualified by its
// alias when it has one.
func (s *FileSource) Col(name string) drops.Expression {
	alias := s.alias
	return drops.ExprFunc(func(b *drops.Builder) {
		if alias != "" {
			b.WriteQualified(alias, name)
			return
		}
		b.WriteIdent(name)
	})
}

// WriteSQL implements drops.Expression.
func (s *FileSource) WriteSQL(b *drops.Builder) {
	b.WriteString(s.fn)
	b.WriteByte('(')
	if len(s.paths) == 1 {
		b.AddArg(s.paths[0])
	} else {
		b.WriteByte('[')
		for i, p := range s.paths {
			if i > 0 {
				b.WriteString(", ")
			}
			b.AddArg(p)
		}
		b.WriteByte(']')
	}
	for _, o := range s.opts {
		b.WriteString(", ")
		b.WriteString(o.name)
		b.WriteString(" = ")
		b.WriteString(o.value)
	}
	b.WriteByte(')')
	if s.alias != "" {
		b.WriteString(" AS ")
		b.WriteIdent(s.alias)
	}
}

// optionName accepts a plain lower-case identifier — the shape every
// DuckDB option name has — and refuses anything else.
func optionName(name string) string {
	if name == "" {
		panic("drops/duckdb: empty option name")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || i > 0 && c >= '0' && c <= '9') {
			panic(fmt.Sprintf("drops/duckdb: option name %q is not a plain identifier", name))
		}
	}
	return name
}

// optionLiteral renders an option value as a SQL literal. Only types
// whose literal form cannot be confused for anything else are taken.
func optionLiteral(name string, v any) string {
	switch x := v.(type) {
	case bool:
		if x {
			return "true"
		}
		return "false"
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			panic(fmt.Sprintf("drops/duckdb: option %s: %v has no literal", name, x))
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	case string:
		return quoteLiteral(x)
	case []string:
		lits := make([]string, len(x))
		for i, s := range x {
			lits[i] = quoteLiteral(s)
		}
		return "[" + strings.Join(lits, ", ") + "]"
	case map[string]string:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = quoteLiteral(k) + ": " + quoteLiteral(x[k])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	panic(fmt.Sprintf("drops/duckdb: option %s: a %T has no literal form here", name, v))
}

// CopyBuilder builds a COPY statement: a table or a query out to a
// file, or a file into a table.
type CopyBuilder struct {
	src      drops.Expression // *Table or *SelectBuilder (TO), or *Table (FROM)
	to       bool
	path     string
	opts     []fileOption
	partCols []string
}

// CopyTo writes a table or a query's result to path:
//
//	duckdb.CopyTo(db.Select().From(Events).Where(...), "events.parquet").Parquet()
//	duckdb.CopyTo(Events, "out/").Parquet().PartitionBy(EventDay)
func CopyTo(src drops.Expression, path string) *CopyBuilder {
	switch src.(type) {
	case *Table, *SelectBuilder:
	default:
		panic(fmt.Sprintf("drops/duckdb: CopyTo takes a *Table or a *SelectBuilder, got %T", src))
	}
	return &CopyBuilder{src: src, to: true, path: path}
}

// CopyFrom loads path into t. The file's columns are matched to t's by
// position, as COPY does; to match by name, insert from a FileSource
// with InsertBuilder.FromQueryByName.
func CopyFrom(t *Table, path string) *CopyBuilder {
	return &CopyBuilder{src: t, path: path}
}

// Format sets FORMAT: "parquet", "csv" or "json".
func (c *CopyBuilder) Format(f string) *CopyBuilder { return c.Option("format", f) }

// Parquet, CSV and JSON set the format.
func (c *CopyBuilder) Parquet() *CopyBuilder { return c.Format("parquet") }
func (c *CopyBuilder) CSV() *CopyBuilder     { return c.Format("csv") }
func (c *CopyBuilder) JSON() *CopyBuilder    { return c.Format("json") }

// Header states whether a CSV file has (or gets) a header line.
func (c *CopyBuilder) Header(on bool) *CopyBuilder { return c.Option("header", on) }

// Delimiter sets a CSV file's delimiter.
func (c *CopyBuilder) Delimiter(d string) *CopyBuilder { return c.Option("delimiter", d) }

// Compression sets the codec: "zstd", "snappy", "gzip", ...
func (c *CopyBuilder) Compression(codec string) *CopyBuilder { return c.Option("compression", codec) }

// Overwrite replaces what is already at the destination — for a
// partitioned write, the whole directory.
func (c *CopyBuilder) Overwrite() *CopyBuilder { return c.Option("overwrite", true) }

// PartitionBy writes one directory per value of cols, key=value style,
// which ReadParquet(...).HivePartitioning() reads back as columns.
func (c *CopyBuilder) PartitionBy(cols ...ColRef) *CopyBuilder {
	for _, r := range cols {
		c.partCols = append(c.partCols, r.col().name)
	}
	return c
}

// Option sets any other COPY option. Values take the forms
// FileSource.Option takes.
func (c *CopyBuilder) Option(name string, value any) *CopyBuilder {
	c.opts = append(c.opts, fileOption{name: strings.ToUpper(optionName(name)), value: optionLiteral(name, value)})
	return c
}

// WriteSQL implements drops.Expression.
func (c *CopyBuilder) WriteSQL(b *drops.Builder) {
	b.WriteString("COPY ")
	switch s := c.src.(type) {
	case *Table:
		s.writeName(b)
	case *SelectBuilder:
		b.WriteByte('(')
		s.WriteSQL(b)
		b.WriteByte(')')
	}
	if c.to {
		b.WriteString(" TO ")
	} else {
		b.WriteString(" FROM ")
	}
	b.AddArg(c.path)
	if len(c.opts) == 0 && len(c.partCols) == 0 {
		return
	}
	b.WriteString(" (")
	for i, o := range c.opts {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(o.name)
		b.WriteByte(' ')
		b.WriteString(o.value)
	}
	if len(c.partCols) > 0 {
		if len(c.opts) > 0 {
			b.WriteString(", ")
		}
		b.WriteString("PARTITION_BY (")
		for i, n := range c.partCols {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteIdent(n)
		}
		b.WriteByte(')')
	}
	b.WriteByte(')')
}

// ToSQL renders the statement.
func (c *CopyBuilder) ToSQL() (string, []any) { return ToSQL(c) }

// Attach renders ATTACH path AS alias, making another database file —
// or, with AttachType, a SQLite, PostgreSQL or MySQL database through
// the matching extension — queryable as alias.schema.table. Reach its
// tables with NewCatalogTable.
func Attach(path, alias string, opts ...AttachOption) drops.Expression {
	mustIdent("database alias", alias)
	var cfg attachConfig
	for _, o := range opts {
		o(&cfg)
	}
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString("ATTACH ")
		if cfg.ifNotExists {
			b.WriteString("IF NOT EXISTS ")
		}
		b.AddArg(path)
		b.WriteString(" AS ")
		b.WriteIdent(alias)
		var parts []string
		if cfg.typ != "" {
			parts = append(parts, "TYPE "+cfg.typ)
		}
		if cfg.readOnly {
			parts = append(parts, "READ_ONLY")
		}
		if len(parts) > 0 {
			b.WriteString(" (")
			b.WriteString(strings.Join(parts, ", "))
			b.WriteByte(')')
		}
	})
}

// AttachOption configures Attach.
type AttachOption func(*attachConfig)

type attachConfig struct {
	typ         string
	readOnly    bool
	ifNotExists bool
}

// ReadOnly attaches the database read-only.
func ReadOnly() AttachOption { return func(c *attachConfig) { c.readOnly = true } }

// AttachIfNotExists makes attaching an alias already in use a no-op.
func AttachIfNotExists() AttachOption { return func(c *attachConfig) { c.ifNotExists = true } }

// AttachType names the kind of database: "sqlite", "postgres", "mysql".
// The matching DuckDB extension has to be installed; DuckDB loads it
// on first use where autoloading is enabled.
func AttachType(kind string) AttachOption {
	return func(c *attachConfig) { c.typ = optionName(kind) }
}

// Detach renders DETACH alias.
func Detach(alias string) drops.Expression { return dropNamed("DETACH ", alias) }

// DetachIfExists renders DETACH IF EXISTS alias.
func DetachIfExists(alias string) drops.Expression { return dropNamed("DETACH IF EXISTS ", alias) }

// Use renders USE alias, switching the connection's default database.
// It is per connection: with a pool, run it on the connection that
// will run the statements that depend on it — inside InTx, or on a
// pool of one.
func Use(alias string) drops.Expression { return dropNamed("USE ", alias) }

// Summarize renders SUMMARIZE over a table or a query: one row per
// column with its type, min, max, approximate distinct count, average,
// standard deviation, quartiles, count and NULL percentage.
func Summarize(src drops.Expression) drops.Expression {
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString("SUMMARIZE ")
		switch s := src.(type) {
		case *Table:
			s.writeName(b)
		default:
			src.WriteSQL(b)
		}
	})
}
