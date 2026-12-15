package duckdb

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/bernardoforcillo/drops"
)

// Plan is what it takes to move a database from one snapshot to
// another: the statements DuckDB can run, and the changes it cannot.
//
// A refusal is not a failure to plan. DuckDB's ALTER TABLE can add,
// drop, rename and retype a column and change its NULL-ability and
// default, and nothing else: a primary key, a UNIQUE, a CHECK or a
// foreign key exists only as it was declared in CREATE TABLE. Changing
// one means rebuilding the table and copying its rows, which is a data
// migration with decisions in it — what happens to the rows a new
// constraint rejects — and not something to do behind a schema push.
type Plan struct {
	Statements []string
	Refusals   []Refusal
}

// Refusal is one change a Plan could not express as DDL.
type Refusal struct {
	Object string // "main.users", "main.users.email", "enum mood"
	Reason string
}

func (r Refusal) String() string { return r.Object + ": " + r.Reason }

// Empty reports whether the plan changes nothing and refuses nothing.
func (p Plan) Empty() bool { return len(p.Statements) == 0 && len(p.Refusals) == 0 }

// ErrRefused is returned by Push when the plan has refusals.
var ErrRefused = errors.New("drops/duckdb: the schema change needs more than ALTER TABLE can do")

// ErrDestructive is returned by Push when the plan drops a table or a
// column and the caller did not allow it.
var ErrDestructive = errors.New("drops/duckdb: the schema change drops data")

// Diff plans the move from `from` to `to`.
//
// The statements come in an order DuckDB can run: new schemas, enum
// types and sequences first, then new tables in dependency order, then
// changes to existing tables, then dropped tables, sequences and enum
// types last. A table whose columns are altered has its indexes
// dropped first and re-created after, because DuckDB refuses to alter
// a column of a table that has any index on it.
func Diff(from, to *Snapshot) Plan {
	if from == nil {
		from = EmptySnapshot()
	}
	if to == nil {
		to = EmptySnapshot()
	}
	var p Plan

	// Schemas.
	have := map[string]bool{}
	for _, t := range from.Tables {
		have[t.Schema] = true
	}
	for _, s := range from.Sequences {
		have[s.Schema] = true
	}
	have[DefaultSchema] = true
	var newSchemas []string
	for _, t := range to.Tables {
		if !have[t.Schema] {
			have[t.Schema] = true
			newSchemas = append(newSchemas, t.Schema)
		}
	}
	for _, s := range to.Sequences {
		if !have[s.Schema] {
			have[s.Schema] = true
			newSchemas = append(newSchemas, s.Schema)
		}
	}
	sort.Strings(newSchemas)
	for _, s := range newSchemas {
		p.Statements = append(p.Statements, "CREATE SCHEMA IF NOT EXISTS "+qi(s))
	}

	// Enum types.
	for _, name := range sortedKeys(to.Enums) {
		e := to.Enums[name]
		old, ok := from.Enums[name]
		switch {
		case !ok:
			p.Statements = append(p.Statements, enumDDL(e))
		case !equalStrings(old.Labels, e.Labels):
			p.Refusals = append(p.Refusals, Refusal{"enum " + name,
				"its labels changed; DuckDB cannot alter an ENUM type in place, and every column of it would need rewriting"})
		}
	}

	// Sequences.
	for _, key := range sortedKeys(to.Sequences) {
		s := to.Sequences[key]
		old, ok := from.Sequences[key]
		switch {
		case !ok:
			stmt := "CREATE SEQUENCE " + qq(s.Schema, s.Name)
			if s.Increment != 1 && s.Increment != 0 {
				stmt += " INCREMENT BY " + strconv.FormatInt(s.Increment, 10)
			}
			p.Statements = append(p.Statements, stmt)
		case old.Increment != s.Increment:
			p.Refusals = append(p.Refusals, Refusal{"sequence " + key,
				"its increment changed; DuckDB cannot alter a sequence, and re-creating it would restart it"})
		}
	}

	// New tables, in dependency order.
	var added []*TableSnapshot
	for _, key := range sortedKeys(to.Tables) {
		if _, ok := from.Tables[key]; !ok {
			added = append(added, to.Tables[key])
		}
	}
	for _, t := range orderSnapshots(added) {
		p.Statements = append(p.Statements, createTableDDL(t))
		for _, name := range sortedKeys(t.Indexes) {
			p.Statements = append(p.Statements, indexDDL(t, t.Indexes[name]))
		}
	}

	// Changed tables. Which tables are referenced is read from `from`,
	// the database as it stands, because that is what DuckDB checks.
	referencedBy := map[string][]string{}
	for _, key := range sortedKeys(from.Tables) {
		for _, fk := range from.Tables[key].ForeignKeys {
			ref := tableKey(fk.RefSchema, fk.RefTable)
			if ref != key {
				referencedBy[ref] = append(referencedBy[ref], key)
			}
		}
	}
	for _, key := range sortedKeys(to.Tables) {
		old, ok := from.Tables[key]
		if !ok {
			continue
		}
		diffTable(&p, key, old, to.Tables[key], referencedBy[key])
	}

	// Dropped tables, referencing tables before the ones they reference.
	var dropped []*TableSnapshot
	for _, key := range sortedKeys(from.Tables) {
		if _, ok := to.Tables[key]; !ok {
			dropped = append(dropped, from.Tables[key])
		}
	}
	ordered := orderSnapshots(dropped)
	for i := len(ordered) - 1; i >= 0; i-- {
		p.Statements = append(p.Statements, "DROP TABLE "+qq(ordered[i].Schema, ordered[i].Name))
	}

	for _, key := range sortedKeys(from.Sequences) {
		if _, ok := to.Sequences[key]; !ok {
			s := from.Sequences[key]
			p.Statements = append(p.Statements, "DROP SEQUENCE "+qq(s.Schema, s.Name))
		}
	}
	for _, name := range sortedKeys(from.Enums) {
		if _, ok := to.Enums[name]; !ok {
			p.Statements = append(p.Statements, "DROP TYPE "+qi(name))
		}
	}
	return p
}

// diffTable plans one table's changes.
//
// DuckDB sorts ALTER TABLE into two kinds. Adding a nullable column and
// setting or dropping a default always work. Everything else — NOT NULL
// either way, a new type, a dropped column — is refused with a
// "Dependency Error" while anything depends on the table: an index on
// it, or a foreign key in another table referencing it. An index can be
// dropped and re-created around the change, and the plan does that. A
// referencing foreign key cannot be, short of rebuilding the
// referencing table, so those changes are refused here rather than
// planned into a statement DuckDB will reject.
func diffTable(p *Plan, key string, old, cur *TableSnapshot, referencedBy []string) {
	table := qq(cur.Schema, cur.Name)
	var adds, defaults, alters []string

	for _, c := range cur.Columns {
		oc := old.column(c.Name)
		if oc == nil {
			stmt := "ALTER TABLE " + table + " ADD COLUMN " + qi(c.Name) + " " + c.Type
			if c.Default != nil {
				stmt += " DEFAULT " + *c.Default
			}
			adds = append(adds, stmt)
			if c.NotNull {
				alters = append(alters, "ALTER TABLE "+table+" ALTER COLUMN "+qi(c.Name)+" SET NOT NULL")
			}
			continue
		}
		if oc.Type != c.Type {
			alters = append(alters, "ALTER TABLE "+table+" ALTER COLUMN "+qi(c.Name)+" SET DATA TYPE "+c.Type)
		}
		if !equalDefault(oc.Default, c.Default) {
			if c.Default == nil {
				alters = append(alters, "ALTER TABLE "+table+" ALTER COLUMN "+qi(c.Name)+" DROP DEFAULT")
			} else {
				alters = append(alters, "ALTER TABLE "+table+" ALTER COLUMN "+qi(c.Name)+" SET DEFAULT "+*c.Default)
			}
		}
		if oc.NotNull != c.NotNull {
			verb := " DROP NOT NULL"
			if c.NotNull {
				verb = " SET NOT NULL"
			}
			alters = append(alters, "ALTER TABLE "+table+" ALTER COLUMN "+qi(c.Name)+verb)
		}
	}
	for _, oc := range old.Columns {
		if cur.column(oc.Name) == nil {
			alters = append(alters, "ALTER TABLE "+table+" DROP COLUMN "+qi(oc.Name))
		}
	}

	if len(alters) > 0 && len(referencedBy) > 0 {
		for _, stmt := range alters {
			p.Refusals = append(p.Refusals, Refusal{key, fmt.Sprintf(
				"%s: DuckDB refuses this while a foreign key references the table (from %s)",
				strings.TrimPrefix(stmt, "ALTER TABLE "+table+" "), strings.Join(referencedBy, ", "))})
		}
		alters = nil
	}

	if !equalStrings(old.PrimaryKey, cur.PrimaryKey) {
		p.Refusals = append(p.Refusals, Refusal{key, fmt.Sprintf("primary key changes from (%s) to (%s)",
			strings.Join(old.PrimaryKey, ", "), strings.Join(cur.PrimaryKey, ", "))})
	}
	refuseSetChange(p, key, "UNIQUE", joinAll(old.Uniques), joinAll(cur.Uniques))
	refuseSetChange(p, key, "CHECK", old.Checks, cur.Checks)
	refuseSetChange(p, key, "FOREIGN KEY", fkKeys(old.ForeignKeys), fkKeys(cur.ForeignKeys))

	// Indexes. One that changed shape is dropped and re-created; every
	// other existing one is too when the table has column alterations,
	// which DuckDB refuses while any index is on the table.
	var dropIdx, createIdx []string
	for _, name := range sortedKeys(old.Indexes) {
		oi := old.Indexes[name]
		ni, keep := cur.Indexes[name]
		if !keep || !sameIndex(oi, ni) || len(alters) > 0 {
			dropIdx = append(dropIdx, "DROP INDEX "+qq(old.Schema, name))
		}
		if keep && (!sameIndex(oi, ni) || len(alters) > 0) {
			createIdx = append(createIdx, indexDDL(cur, ni))
		}
	}
	for _, name := range sortedKeys(cur.Indexes) {
		if _, had := old.Indexes[name]; !had {
			createIdx = append(createIdx, indexDDL(cur, cur.Indexes[name]))
		}
	}

	p.Statements = append(p.Statements, dropIdx...)
	p.Statements = append(p.Statements, adds...)
	p.Statements = append(p.Statements, defaults...)
	p.Statements = append(p.Statements, alters...)
	p.Statements = append(p.Statements, createIdx...)
}

func refuseSetChange(p *Plan, key, kind string, old, cur []string) {
	oldSet, curSet := setOf(old), setOf(cur)
	for _, s := range cur {
		if !oldSet[s] {
			p.Refusals = append(p.Refusals, Refusal{key, kind + " (" + s + ") is new; DuckDB can only declare it in CREATE TABLE"})
		}
	}
	for _, s := range old {
		if !curSet[s] {
			p.Refusals = append(p.Refusals, Refusal{key, kind + " (" + s + ") is gone; DuckDB cannot drop it without rebuilding the table"})
		}
	}
}

func sameIndex(a, b *IndexSnapshot) bool {
	return a.Unique == b.Unique && equalStrings(a.Columns, b.Columns)
}

func equalDefault(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func setOf(xs []string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

func joinAll(xss [][]string) []string {
	out := make([]string, len(xss))
	for i, xs := range xss {
		out[i] = strings.Join(xs, ", ")
	}
	return out
}

func fkKeys(fks []*ForeignKeySnapshot) []string {
	out := make([]string, len(fks))
	for i, fk := range fks {
		out[i] = fk.key()
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// orderSnapshots sorts tables so each follows the tables in the set it
// references.
func orderSnapshots(ts []*TableSnapshot) []*TableSnapshot {
	byKey := map[string]*TableSnapshot{}
	for _, t := range ts {
		byKey[tableKey(t.Schema, t.Name)] = t
	}
	state := map[string]int{}
	var out []*TableSnapshot
	var visit func(*TableSnapshot)
	visit = func(t *TableSnapshot) {
		k := tableKey(t.Schema, t.Name)
		if state[k] != 0 {
			return
		}
		state[k] = 1
		for _, fk := range t.ForeignKeys {
			if d, ok := byKey[tableKey(fk.RefSchema, fk.RefTable)]; ok && d != t {
				visit(d)
			}
		}
		state[k] = 2
		out = append(out, t)
	}
	for _, t := range ts {
		visit(t)
	}
	return out
}

func qi(name string) string { return drops.StdQuoteIdent(name) }

func qq(schema, name string) string {
	if schema == "" || schema == DefaultSchema {
		return qi(name)
	}
	return qi(schema) + "." + qi(name)
}

func qiList(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = qi(n)
	}
	return strings.Join(q, ", ")
}

func enumDDL(e *EnumSnapshot) string {
	lits := make([]string, len(e.Labels))
	for i, l := range e.Labels {
		lits[i] = quoteLiteral(l)
	}
	return "CREATE TYPE " + qi(e.Name) + " AS ENUM (" + strings.Join(lits, ", ") + ")"
}

func indexDDL(t *TableSnapshot, ix *IndexSnapshot) string {
	verb := "CREATE INDEX "
	if ix.Unique {
		verb = "CREATE UNIQUE INDEX "
	}
	return verb + qi(ix.Name) + " ON " + qq(t.Schema, t.Name) + " (" + qiList(ix.Columns) + ")"
}

// createTableDDL renders CREATE TABLE from a snapshot — the form Diff
// needs, since a snapshot read back from a database has no *Table.
//
// A CHECK is rendered from its normalised text, which has lost its
// parentheses (see normaliseCheck) and may no longer parse or mean the
// same; so a new table with checks is created from the snapshot only
// when the snapshot came from declarations, where Push renders the
// declared text instead.
func createTableDDL(t *TableSnapshot) string {
	var parts []string
	for _, c := range t.Columns {
		s := qi(c.Name) + " " + c.Type
		if c.NotNull {
			s += " NOT NULL"
		}
		if c.Default != nil {
			s += " DEFAULT " + *c.Default
		}
		parts = append(parts, s)
	}
	if len(t.PrimaryKey) > 0 {
		parts = append(parts, "PRIMARY KEY ("+qiList(t.PrimaryKey)+")")
	}
	for _, u := range t.Uniques {
		parts = append(parts, "UNIQUE ("+qiList(u)+")")
	}
	for _, ch := range t.Checks {
		parts = append(parts, "CHECK ("+ch+")")
	}
	for _, fk := range t.ForeignKeys {
		parts = append(parts, "FOREIGN KEY ("+qiList(fk.Columns)+") REFERENCES "+qq(fk.RefSchema, fk.RefTable)+
			" ("+qiList(fk.RefColumns)+")")
	}
	return "CREATE TABLE " + qq(t.Schema, t.Name) + " (" + strings.Join(parts, ", ") + ")"
}

// DriftReport is the two-way gap between the schema a repository
// declares and the one a database has.
type DriftReport struct {
	// Pending is what would bring the database up to the repository.
	Pending Plan
	// Unauthorized is what would bring the repository up to the
	// database: changes made to the database that no declaration
	// records.
	Unauthorized Plan
	// InSync is true when both plans are empty.
	InSync bool
}

// DetectDrift compares the repository's snapshot with a live one.
func DetectDrift(repo, live *Snapshot) DriftReport {
	pending, unauthorized := Diff(live, repo), Diff(repo, live)
	return DriftReport{Pending: pending, Unauthorized: unauthorized, InSync: pending.Empty() && unauthorized.Empty()}
}

// CheckDrift introspects the schemas s declares and reports the drift
// against its declarations.
func CheckDrift(ctx context.Context, db *DB, s *Schema) (DriftReport, error) {
	repo := BuildSnapshot(s)
	live, err := Introspect(ctx, db, snapshotSchemas(repo)...)
	if err != nil {
		return DriftReport{}, err
	}
	return DetectDrift(repo, live), nil
}

func snapshotSchemas(s *Snapshot) []string {
	set := map[string]bool{DefaultSchema: true}
	for _, t := range s.Tables {
		set[t.Schema] = true
	}
	for _, q := range s.Sequences {
		set[q.Schema] = true
	}
	return sortedKeys(set)
}

// PushOption configures Push.
type PushOption func(*pushConfig)

type pushConfig struct {
	allowDrops bool
	dryRun     bool
}

// AllowDrops lets Push drop tables, columns, sequences and enum types
// the schema no longer declares. Without it a plan that drops anything
// is refused with ErrDestructive: a table missing from the declarations
// is more often one somebody else owns than one meant to go.
func AllowDrops() PushOption { return func(c *pushConfig) { c.allowDrops = true } }

// DryRun plans without executing.
func DryRun() PushOption { return func(c *pushConfig) { c.dryRun = true } }

// Push brings the database in line with s: it introspects the schemas
// s uses, plans the difference, and runs the plan in one transaction —
// DuckDB's DDL is transactional, so a statement that fails leaves
// nothing half-applied.
//
// It refuses, running nothing, when the plan has refusals (ErrRefused)
// or drops something without AllowDrops (ErrDestructive). The plan is
// returned either way.
//
// Tables new to the database are created from their declarations
// rather than from the snapshot, so CHECK expressions are sent as they
// were written.
func Push(ctx context.Context, db *DB, s *Schema, opts ...PushOption) (Plan, error) {
	var cfg pushConfig
	for _, o := range opts {
		o(&cfg)
	}
	repo := BuildSnapshot(s)
	live, err := Introspect(ctx, db, snapshotSchemas(repo)...)
	if err != nil {
		return Plan{}, err
	}
	plan := Diff(live, repo)

	// Swap snapshot-rendered CREATE TABLEs for declaration-rendered ones.
	declared := map[string]string{}
	for _, t := range s.tables {
		sql, _ := ToSQL(CreateTable(t))
		declared[createTableDDL(snapshotTable(t))] = sql
	}
	for i, stmt := range plan.Statements {
		if d, ok := declared[stmt]; ok {
			plan.Statements[i] = d
		}
	}

	if len(plan.Refusals) > 0 {
		msgs := make([]string, len(plan.Refusals))
		for i, r := range plan.Refusals {
			msgs[i] = r.String()
		}
		return plan, fmt.Errorf("%w:\n  %s", ErrRefused, strings.Join(msgs, "\n  "))
	}
	if !cfg.allowDrops {
		var drops []string
		for _, stmt := range plan.Statements {
			if isDestructive(stmt) {
				drops = append(drops, stmt)
			}
		}
		if len(drops) > 0 {
			return plan, fmt.Errorf("%w; pass AllowDrops to run:\n  %s", ErrDestructive, strings.Join(drops, "\n  "))
		}
	}
	if cfg.dryRun || len(plan.Statements) == 0 {
		return plan, nil
	}
	err = db.InTx(ctx, func(tx *DB) error {
		for _, stmt := range plan.Statements {
			if _, err := tx.Exec(ctx, stmt); err != nil {
				return fmt.Errorf("drops/duckdb: push: %s: %w", stmt, err)
			}
		}
		return nil
	})
	return plan, err
}

func isDestructive(stmt string) bool {
	return strings.HasPrefix(stmt, "DROP TABLE ") || strings.HasPrefix(stmt, "DROP SEQUENCE ") ||
		strings.HasPrefix(stmt, "DROP TYPE ") || strings.Contains(stmt, " DROP COLUMN ")
}
