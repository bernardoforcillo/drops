package duckdb

import (
	"strconv"

	"github.com/bernardoforcillo/drops"
)

// CreateTable renders CREATE TABLE for t: its columns, primary key,
// uniques, checks and foreign keys.
//
// Everything is declared inline, because that is the only place DuckDB
// takes most of it: ALTER TABLE can add a column but not a foreign key,
// a UNIQUE or a CHECK. A constraint missing from CREATE TABLE cannot be
// added afterwards without rebuilding the table, which is why Diff
// refuses rather than plans such a change.
//
// Sequences named by DefaultNextval and enum types named by Enum have
// to exist first: CreateSequence and CreateEnum, or CreateAll, which
// orders all of it.
func CreateTable(t *Table) drops.Expression { return createTable(t, "CREATE TABLE ") }

// CreateTableIfNotExists renders CREATE TABLE IF NOT EXISTS.
func CreateTableIfNotExists(t *Table) drops.Expression {
	return createTable(t, "CREATE TABLE IF NOT EXISTS ")
}

// CreateOrReplaceTable renders CREATE OR REPLACE TABLE, which drops any
// existing table of the name — and its rows — first.
func CreateOrReplaceTable(t *Table) drops.Expression {
	return createTable(t, "CREATE OR REPLACE TABLE ")
}

func createTable(t *Table, verb string) drops.Expression {
	return drops.ExprFunc(func(b *drops.Builder) {
		defer b.SetBareIdents(b.SetBareIdents(true))
		b.WriteString(verb)
		t.writeName(b)
		b.WriteString(" (")
		pk := t.primaryKeyColumns()
		inlinePK := len(pk) == 1 && len(t.compositePK) == 0
		for i, c := range t.columns {
			if i > 0 {
				b.WriteString(", ")
			}
			writeColumnDef(b, c, inlinePK)
		}
		if !inlinePK && len(pk) > 0 {
			b.WriteString(", PRIMARY KEY")
			writeBareCols(b, pk)
		}
		for _, u := range t.uniques {
			b.WriteString(", UNIQUE")
			writeBareCols(b, u.cols)
		}
		for _, ch := range t.checks {
			b.WriteString(", CHECK (")
			b.WriteString(ch.expr)
			b.WriteByte(')')
		}
		for _, fk := range t.foreignKeys {
			b.WriteString(", FOREIGN KEY")
			writeBareCols(b, fk.Columns)
			b.WriteString(" REFERENCES ")
			fk.TargetTable.writeName(b)
			writeBareCols(b, fk.TargetColumns)
			writeRefActions(b, fk.OnDelete, fk.OnUpdate)
		}
		b.WriteByte(')')
	})
}

func writeColumnDef(b *drops.Builder, c *Column, inlinePK bool) {
	b.WriteIdent(c.name)
	b.WriteByte(' ')
	b.WriteString(c.typ.TypeSQL())
	switch {
	case c.primary && inlinePK:
		b.WriteString(" PRIMARY KEY")
	case c.notNull:
		b.WriteString(" NOT NULL")
	}
	if c.unique {
		b.WriteString(" UNIQUE")
	}
	if c.hasDefault {
		b.WriteString(" DEFAULT ")
		b.WriteString(c.defaultSQL)
	}
	if c.check != "" {
		b.WriteString(" CHECK (")
		b.WriteString(c.check)
		b.WriteByte(')')
	}
	if c.ref != nil {
		b.WriteString(" REFERENCES ")
		c.ref.Target.key().table.writeName(b)
		b.WriteString(" (")
		b.WriteIdent(c.ref.Target.name)
		b.WriteByte(')')
		writeRefActions(b, c.ref.OnDelete, c.ref.OnUpdate)
	}
}

func writeRefActions(b *drops.Builder, onDelete, onUpdate string) {
	if onDelete != "" {
		b.WriteString(" ON DELETE ")
		b.WriteString(onDelete)
	}
	if onUpdate != "" {
		b.WriteString(" ON UPDATE ")
		b.WriteString(onUpdate)
	}
}

// DropTable renders DROP TABLE.
func DropTable(t *Table) drops.Expression { return dropTable(t, "DROP TABLE ") }

// DropTableIfExists renders DROP TABLE IF EXISTS.
func DropTableIfExists(t *Table) drops.Expression { return dropTable(t, "DROP TABLE IF EXISTS ") }

func dropTable(t *Table, verb string) drops.Expression {
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString(verb)
		t.writeName(b)
	})
}

// CreateIndex renders CREATE INDEX name ON t (cols...).
//
// DuckDB's indexes are ART indexes, and they help a point lookup or a
// highly selective filter — not the scan-and-aggregate queries DuckDB
// is usually for, which its min-max zone maps already prune. An index
// also makes every write to the table slower. Declare one for a key
// you look rows up by, not by habit.
func CreateIndex(name string, t *Table, cols ...ColRef) drops.Expression {
	return createIndex(name, t, "CREATE INDEX ", cols)
}

// CreateUniqueIndex renders CREATE UNIQUE INDEX.
func CreateUniqueIndex(name string, t *Table, cols ...ColRef) drops.Expression {
	return createIndex(name, t, "CREATE UNIQUE INDEX ", cols)
}

// CreateIndexIfNotExists renders CREATE INDEX IF NOT EXISTS.
func CreateIndexIfNotExists(name string, t *Table, cols ...ColRef) drops.Expression {
	return createIndex(name, t, "CREATE INDEX IF NOT EXISTS ", cols)
}

func createIndex(name string, t *Table, verb string, cols []ColRef) drops.Expression {
	mustIdent("index", name)
	own := t.own("CreateIndex", cols)
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString(verb)
		b.WriteIdent(name)
		b.WriteString(" ON ")
		t.writeName(b)
		writeBareCols(b, own)
	})
}

// DropIndex renders DROP INDEX.
func DropIndex(name string) drops.Expression { return dropNamed("DROP INDEX ", name) }

// DropIndexIfExists renders DROP INDEX IF EXISTS.
func DropIndexIfExists(name string) drops.Expression { return dropNamed("DROP INDEX IF EXISTS ", name) }

func dropNamed(verb, name string) drops.Expression {
	mustIdent("object", name)
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString(verb)
		b.WriteIdent(name)
	})
}

// CreateSequence renders CREATE SEQUENCE.
func CreateSequence(s *Sequence) drops.Expression { return createSequence(s, "CREATE SEQUENCE ") }

// CreateSequenceIfNotExists renders CREATE SEQUENCE IF NOT EXISTS.
func CreateSequenceIfNotExists(s *Sequence) drops.Expression {
	return createSequence(s, "CREATE SEQUENCE IF NOT EXISTS ")
}

func createSequence(s *Sequence, verb string) drops.Expression {
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString(verb)
		s.writeName(b)
		if s.start != 1 {
			b.WriteString(" START WITH ")
			b.WriteString(strconv.FormatInt(s.start, 10))
		}
		if s.increment != 1 {
			b.WriteString(" INCREMENT BY ")
			b.WriteString(strconv.FormatInt(s.increment, 10))
		}
	})
}

// DropSequence renders DROP SEQUENCE.
func DropSequence(s *Sequence) drops.Expression {
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString("DROP SEQUENCE ")
		s.writeName(b)
	})
}

// DropSequenceIfExists renders DROP SEQUENCE IF EXISTS.
func DropSequenceIfExists(s *Sequence) drops.Expression {
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString("DROP SEQUENCE IF EXISTS ")
		s.writeName(b)
	})
}

// CreateEnum renders CREATE TYPE name AS ENUM (...).
func CreateEnum(e *EnumType) drops.Expression {
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString("CREATE TYPE ")
		b.WriteIdent(e.name)
		b.WriteString(" AS ENUM (")
		for i, l := range e.labels {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(quoteLiteral(l))
		}
		b.WriteByte(')')
	})
}

// DropEnum renders DROP TYPE.
func DropEnum(e *EnumType) drops.Expression { return dropNamed("DROP TYPE ", e.name) }

// CreateSchema renders CREATE SCHEMA IF NOT EXISTS.
func CreateSchema(name string) drops.Expression {
	return dropNamed("CREATE SCHEMA IF NOT EXISTS ", name)
}

// AddColumn renders ALTER TABLE t ADD COLUMN c.
//
// DuckDB refuses to add a column with a constraint other than NOT NULL
// and DEFAULT — PRIMARY KEY, UNIQUE, CHECK and REFERENCES all need the
// table rebuilt — so those parts of c are not rendered here; Diff
// reports a column that carries them as a refusal instead.
func AddColumn(t *Table, c ColRef) drops.Expression {
	col := c.col()
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString("ALTER TABLE ")
		t.writeName(b)
		b.WriteString(" ADD COLUMN ")
		b.WriteIdent(col.name)
		b.WriteByte(' ')
		b.WriteString(col.typ.TypeSQL())
		if col.hasDefault {
			b.WriteString(" DEFAULT ")
			b.WriteString(col.defaultSQL)
		}
	})
}

// DropColumn renders ALTER TABLE t DROP COLUMN name.
func DropColumn(t *Table, name string) drops.Expression {
	return alterTable(t, " DROP COLUMN ", name, "")
}

// RenameColumn renders ALTER TABLE t RENAME COLUMN from TO to.
func RenameColumn(t *Table, from, to string) drops.Expression {
	mustIdent("column", to)
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString("ALTER TABLE ")
		t.writeName(b)
		b.WriteString(" RENAME COLUMN ")
		b.WriteIdent(from)
		b.WriteString(" TO ")
		b.WriteIdent(to)
	})
}

// RenameTable renders ALTER TABLE t RENAME TO to.
func RenameTable(t *Table, to string) drops.Expression {
	mustIdent("table", to)
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString("ALTER TABLE ")
		t.writeName(b)
		b.WriteString(" RENAME TO ")
		b.WriteIdent(to)
	})
}

func alterTable(t *Table, op, col, tail string) drops.Expression {
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString("ALTER TABLE ")
		t.writeName(b)
		b.WriteString(op)
		b.WriteIdent(col)
		b.WriteString(tail)
	})
}

// CreateAll renders, in dependency order, every statement that creates
// the schema from nothing: schemas, enum types, sequences, then tables
// with each table after the tables it references.
func CreateAll(s *Schema) []drops.Expression {
	var out []drops.Expression
	seen := map[string]bool{}
	for _, t := range s.tables {
		if t.schema != "" && !seen[t.schema] {
			seen[t.schema] = true
			out = append(out, CreateSchema(t.schema))
		}
	}
	for _, e := range s.enums {
		out = append(out, CreateEnum(e))
	}
	for _, q := range s.sequences {
		out = append(out, CreateSequence(q))
	}
	for _, t := range s.tablesInDependencyOrder() {
		out = append(out, CreateTable(t))
	}
	return out
}
