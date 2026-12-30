package mirror

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/duckdb"
	"github.com/bernardoforcillo/drops/pg"
)

// DuckDBOption configures [DeriveDuckDB].
type DuckDBOption func(*duckConfig)

type duckConfig struct {
	name   string
	schema string
}

// WithDuckDBName overrides the derived table's name. Defaults to the
// source table's.
func WithDuckDBName(name string) DuckDBOption {
	return func(c *duckConfig) { c.name = name }
}

// WithDuckDBSchema places the derived table in a DuckDB schema other
// than main.
func WithDuckDBSchema(schema string) DuckDBOption {
	return func(c *duckConfig) { c.schema = schema }
}

// DeriveDuckDB builds the DuckDB table that mirrors a Postgres one:
// the source's columns with their types mapped (see [MapDuckDBType]),
// the source's primary key as the primary key, and [VersionColumn] and
// [DeletedColumn] for bookkeeping.
//
// It is the same idea as [DeriveClickHouse] with a different store
// underneath, and the difference shows in how the mirror is read.
// DuckDB has real upserts, so the mirror holds exactly one row per key
// and needs no FINAL and no merge: [DuckDBSink] writes each change as
// an INSERT … ON CONFLICT DO UPDATE that only takes effect when the
// change's version is above the stored one. A delete leaves a
// tombstone rather than removing the row — the stored version is what
// stops an older write arriving later from resurrecting the row — so
// reads filter with [NotDeletedDuckDB]:
//
//	db.Select().From(docs).Where(mirror.NotDeletedDuckDB(docs))
//
// Every column but the key is nullable in the mirror, whatever it is
// at the source: a tombstone for a key the mirror has never seen
// carries nothing but the key. For the same reason the derived table
// evolves without ceremony — a column added at the source is a
// nullable ADD COLUMN, which DuckDB's ALTER TABLE always accepts — so
// [duckdb.Push] of the derived table is the whole migration story:
//
//	docs, _ := mirror.DeriveDuckDB(pgDocs)
//	_, err := duckdb.Push(ctx, ddb, duckdb.NewSchema(docs))
func DeriveDuckDB(src *pg.Table, opts ...DuckDBOption) (*duckdb.Table, error) {
	if src == nil {
		return nil, fmt.Errorf("drops/mirror: DeriveDuckDB needs a source table")
	}
	cfg := duckConfig{name: src.Name()}
	for _, o := range opts {
		o(&cfg)
	}
	pk, err := mirrorKey(src)
	if err != nil {
		return nil, err
	}
	out := duckdb.NewTable(cfg.name)
	if cfg.schema != "" {
		out = duckdb.NewSchemaTable(cfg.schema, cfg.name)
	}
	for _, c := range src.Columns() {
		if err := addDuckMapped(out, c, c == pk); err != nil {
			return nil, fmt.Errorf("drops/mirror: column %q: %w", c.Name(), err)
		}
	}
	duckdb.Add(out, duckdb.UBigInt(VersionColumn).NotNull())
	duckdb.Add(out, duckdb.Boolean(DeletedColumn).NotNull())
	return out, nil
}

// mirrorKey returns the single primary-key column every derived
// mirror deduplicates on, refusing a table the mirror could not
// converge, or whose columns collide with the bookkeeping ones.
func mirrorKey(src *pg.Table) (*pg.Column, error) {
	var pk *pg.Column
	for _, c := range src.Columns() {
		switch c.Name() {
		case VersionColumn, DeletedColumn:
			return nil, fmt.Errorf("drops/mirror: source table %q already has a column named %q, which the mirror needs for its own bookkeeping",
				src.Name(), c.Name())
		}
		if c.IsPrimaryKey() {
			if pk != nil {
				return nil, fmt.Errorf("drops/mirror: source table %q has a composite primary key; mirroring needs a single key column to deduplicate on", src.Name())
			}
			pk = c
		}
	}
	if pk == nil {
		return nil, fmt.Errorf("drops/mirror: source table %q has no primary key, so mirrored rows have nothing to converge on", src.Name())
	}
	return pk, nil
}

// NotDeletedDuckDB renders the predicate that hides tombstoned rows of
// a table built by [DeriveDuckDB].
func NotDeletedDuckDB(t *duckdb.Table) drops.Expression {
	return duckdb.Eq(t.Col(DeletedColumn), false)
}

// MapDuckDBType returns the DuckDB type that mirrors a PostgreSQL one.
//
// DuckDB has a counterpart for nearly everything Postgres has, so the
// mapping is close to the identity and much less lossy than
// [MapType]'s ClickHouse one: time, interval, json and bytea keep
// their meaning (TIME, INTERVAL, JSON, BLOB), and timestamptz stays an
// instant. The two exceptions are numeric: a bare numeric has no
// precision to carry over and a numeric wider than DuckDB's 38 digits
// does not fit, and both become VARCHAR so the value is kept exactly
// rather than rounded into a DECIMAL that happens to exist.
func MapDuckDBType(pgType string) (string, error) {
	base, args := splitType(pgType)
	switch base {
	case "smallint", "smallserial":
		return "SMALLINT", nil
	case "integer", "serial":
		return "INTEGER", nil
	case "bigint", "bigserial":
		return "BIGINT", nil
	case "real":
		return "FLOAT", nil
	case "double precision":
		return "DOUBLE", nil
	case "boolean":
		return "BOOLEAN", nil
	case "uuid":
		return "UUID", nil
	case "date":
		return "DATE", nil
	case "time":
		return "TIME", nil
	case "timestamp":
		return "TIMESTAMP", nil
	case "timestamptz":
		return "TIMESTAMPTZ", nil
	case "interval":
		return "INTERVAL", nil
	case "json", "jsonb":
		return "JSON", nil
	case "bytea":
		return "BLOB", nil
	case "text", "varchar", "char":
		return "VARCHAR", nil
	case "numeric":
		if args == "" {
			return "VARCHAR", nil
		}
		p, s, ok := numericArgs(args)
		if !ok || p > 38 {
			return "VARCHAR", nil
		}
		return "DECIMAL(" + strconv.Itoa(p) + "," + strconv.Itoa(s) + ")", nil
	}
	return "", fmt.Errorf("drops/mirror: no DuckDB equivalent for PostgreSQL type %q", pgType)
}

// numericArgs parses "p" or "p,s".
func numericArgs(args string) (p, s int, ok bool) {
	ps, ss, two := strings.Cut(args, ",")
	p, err := strconv.Atoi(strings.TrimSpace(ps))
	if err != nil || p < 1 {
		return 0, 0, false
	}
	if two {
		if s, err = strconv.Atoi(strings.TrimSpace(ss)); err != nil || s < 0 || s > p {
			return 0, 0, false
		}
	}
	return p, s, true
}

// addDuckMapped appends the DuckDB counterpart of a Postgres column,
// typed so that an entity over the mirror scans the way it would over
// a hand-declared table.
func addDuckMapped(dst *duckdb.Table, c *pg.Column, key bool) error {
	typ, err := MapDuckDBType(c.Type().TypeSQL())
	if err != nil {
		return err
	}
	name := c.Name()
	switch typ {
	case "SMALLINT":
		addDuckCol(dst, duckdb.Custom[int16](name, typ), key)
	case "INTEGER":
		addDuckCol(dst, duckdb.Custom[int32](name, typ), key)
	case "BIGINT":
		addDuckCol(dst, duckdb.Custom[int64](name, typ), key)
	case "FLOAT":
		addDuckCol(dst, duckdb.Custom[float32](name, typ), key)
	case "DOUBLE":
		addDuckCol(dst, duckdb.Custom[float64](name, typ), key)
	case "BOOLEAN":
		addDuckCol(dst, duckdb.Custom[bool](name, typ), key)
	case "UUID":
		addDuckCol(dst, duckdb.UUID(name), key)
	case "JSON":
		addDuckCol(dst, duckdb.JSON(name), key)
	case "BLOB":
		addDuckCol(dst, duckdb.Custom[[]byte](name, typ), key)
	case "DATE", "TIMESTAMP", "TIMESTAMPTZ", "TIME":
		addDuckCol(dst, duckdb.Custom[time.Time](name, typ), key)
	default:
		if strings.HasPrefix(typ, "DECIMAL") {
			addDuckCol(dst, duckdb.Custom[float64](name, typ), key)
		} else {
			addDuckCol(dst, duckdb.Custom[string](name, typ), key)
		}
	}
	return nil
}

func addDuckCol[T any](dst *duckdb.Table, c *duckdb.Col[T], key bool) {
	if key {
		c.PrimaryKey()
	}
	duckdb.Add(dst, c)
}

// DuckDBSink writes mirrored changes into a table built by
// [DeriveDuckDB].
type DuckDBSink struct {
	db      *duckdb.DB
	table   *duckdb.Table
	key     *duckdb.Column
	version *duckdb.Column
	deleted *duckdb.Column
	cols    []*duckdb.Column
}

// NewDuckDBSink returns a [Sink] that upserts changes into t.
//
// DuckDB is embedded: one process owns a database file for writing.
// The sink is that process's writer, so run the [Pump] in the program
// that opened the file, and give readers in other processes a
// read-only attachment or a copy.
func NewDuckDBSink(db *duckdb.DB, t *duckdb.Table) (*DuckDBSink, error) {
	if db == nil || t == nil {
		return nil, fmt.Errorf("drops/mirror: NewDuckDBSink needs a db and a table")
	}
	s := &DuckDBSink{db: db, table: t, version: t.Col(VersionColumn), deleted: t.Col(DeletedColumn)}
	if s.version == nil || s.deleted == nil {
		return nil, fmt.Errorf("drops/mirror: table %q is missing the %q/%q columns — build it with DeriveDuckDB",
			t.Name(), VersionColumn, DeletedColumn)
	}
	for _, c := range t.Columns() {
		if c.IsPrimaryKey() {
			if s.key != nil {
				return nil, fmt.Errorf("drops/mirror: table %q has a composite primary key — build it with DeriveDuckDB", t.Name())
			}
			s.key = c
		}
		if c != s.version && c != s.deleted {
			s.cols = append(s.cols, c)
		}
	}
	if s.key == nil {
		return nil, fmt.Errorf("drops/mirror: table %q has no primary key to upsert on — build it with DeriveDuckDB", t.Name())
	}
	return s, nil
}

func (s *DuckDBSink) Name() string { return "duckdb:" + s.table.Name() }

// VersionAware reports true: this sink is a [VersionAwareSink].
//
// Unlike [ClickHouseSink], which leaves the comparison to the engine's
// merges, this one makes it in the statement: the upsert's DO UPDATE
// runs only WHERE the incoming version is above the stored one, and a
// delete keeps the row (as a tombstone) precisely so that there is a
// stored version for a late, older write to lose against.
func (s *DuckDBSink) VersionAware() bool { return true }

// Apply upserts the batch, in one statement per set of unchanged
// columns (one statement when no change has any).
//
// Two changes to one key in a batch are collapsed to the one with the
// higher version before the statement is built (the later one, on a
// tie, since the batch is in source order): within a single INSERT,
// DuckDB does not promise which of two conflicting rows it applies
// last, and the version guard only compares against what was stored
// before the statement began. When the winner has [Change.Unchanged]
// columns and the other change carries values for them, those values
// fill the gap, because "unchanged" means "as the previous change left
// it".
//
// A column in [Change.Unchanged] keeps the value the mirror already
// stores: the DO UPDATE leaves it out. If the mirror has no row for the
// key yet, the column is NULL until a later change sends it.
func (s *DuckDBSink) Apply(ctx context.Context, changes []Change) error {
	if len(changes) == 0 {
		return nil
	}
	latest := make(map[string]Change, len(changes))
	order := make([]string, 0, len(changes))
	for _, ch := range changes {
		if err := ch.Validate(); err != nil {
			return err
		}
		prev, seen := latest[ch.Key]
		if !seen {
			order = append(order, ch.Key)
			latest[ch.Key] = ch
			continue
		}
		if ch.Version >= prev.Version {
			latest[ch.Key] = fillUnchanged(ch, prev)
		} else {
			latest[ch.Key] = fillUnchanged(prev, ch)
		}
	}

	// Group the keys by their unchanged columns. Each group needs its
	// own DO UPDATE SET, so it is its own statement.
	groups := make(map[string][]string)
	var groupOrder []string
	for _, key := range order {
		g := strings.Join(latest[key].Unchanged, "\x00")
		if _, ok := groups[g]; !ok {
			groupOrder = append(groupOrder, g)
		}
		groups[g] = append(groups[g], key)
	}
	for _, g := range groupOrder {
		keys := groups[g]
		if err := s.upsert(ctx, latest, keys, latest[keys[0]].Unchanged); err != nil {
			return err
		}
	}
	return nil
}

// upsert writes the collapsed changes of keys, which share the same
// unchanged columns, as one INSERT … ON CONFLICT DO UPDATE.
func (s *DuckDBSink) upsert(ctx context.Context, latest map[string]Change, keys []string, unchanged []string) error {
	keep := make(map[string]bool, len(unchanged))
	for _, name := range unchanged {
		keep[name] = true
	}
	ins := s.db.Insert(s.table)
	for _, key := range keys {
		ch := latest[key]
		vals := make([]duckdb.ColumnValue, 0, len(s.cols)+2)
		for _, col := range s.cols {
			v, err := s.valueFor(col, ch)
			if err != nil {
				return fmt.Errorf("drops/mirror: %s: key %q, column %q: %w", s.Name(), ch.Key, col.Name(), err)
			}
			vals = append(vals, bindAs(col, v))
		}
		// database/sql refuses a uint64 with the top bit set, which is
		// every version in the live band; DuckDB parses it from text.
		vals = append(vals,
			bindAs(s.version, strconv.FormatUint(ch.Version, 10)),
			bindAs(s.deleted, ch.IsDelete()))
		ins.Values(vals...)
	}
	set := make([]duckdb.ColumnValue, 0, len(s.cols)+1)
	for _, col := range append(append([]*duckdb.Column{}, s.cols...), s.version, s.deleted) {
		if col == s.key || keep[col.Name()] {
			continue
		}
		set = append(set, duckdb.Assign(col, duckdb.Excluded(col)))
	}
	ins.OnConflict(s.key).
		DoUpdateWhere(duckdb.Gt(duckdb.Excluded(s.version), s.version)).
		DoUpdateSet(set...)
	_, err := ins.Exec(ctx)
	return err
}

// fillUnchanged returns winner with the unchanged columns that other
// has values for filled in from other, and removed from the
// unchanged list. A delete carries no values, so it fills nothing.
func fillUnchanged(winner, other Change) Change {
	if len(winner.Unchanged) == 0 || other.IsDelete() {
		return winner
	}
	row := make(map[string]any, len(winner.Row)+len(winner.Unchanged))
	for k, v := range winner.Row {
		row[k] = v
	}
	var still []string
	for _, name := range winner.Unchanged {
		if v, ok := other.Row[name]; ok {
			row[name] = v
		} else {
			still = append(still, name)
		}
	}
	winner.Row = row
	winner.Unchanged = still
	return winner
}

// valueFor picks the value a column takes for one change. A delete
// carries no row: the key column takes the change's key and every
// other column NULL, so a deleted row's data does not linger in the
// mirror.
func (s *DuckDBSink) valueFor(col *duckdb.Column, ch Change) (any, error) {
	if ch.IsDelete() {
		if col == s.key {
			return ch.Key, nil
		}
		return nil, nil
	}
	v, ok := ch.Row[col.Name()]
	if !ok {
		if col == s.key {
			return ch.Key, nil
		}
		return nil, nil
	}
	return duckValue(col.Type().TypeSQL(), v)
}

// duckValue adapts a value as a change carries it — a Go value from a
// reseed, or what encoding/json made of one on its way through the
// outbox — to something the CAST in [bindAs] can take.
func duckValue(typ string, v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch typ {
	case "UUID":
		if k, ok := v.([16]byte); ok {
			// pgx scans a uuid as 16 bytes, which DuckDB cannot bind.
			return fmt.Sprintf("%x-%x-%x-%x-%x", k[0:4], k[4:6], k[6:8], k[8:10], k[10:16]), nil
		}
	case "JSON":
		switch x := v.(type) {
		case string:
			return x, nil
		case []byte:
			return string(x), nil
		case json.RawMessage:
			return string(x), nil
		}
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		return string(b), nil
	case "BLOB":
		if s, ok := v.(string); ok {
			// encoding/json writes a []byte as base64, and that is the
			// form a bytea value has after the outbox.
			b, err := base64.StdEncoding.DecodeString(s)
			if err != nil {
				return nil, fmt.Errorf("a BLOB value arrived as a string that is not base64: %w", err)
			}
			return b, nil
		}
	}
	return v, nil
}

// bindAs binds v as CAST($n AS col's type). The cast is what lets a
// value arrive in whatever shape the change carries it — a float64
// for an integer, an RFC 3339 string for a timestamp, a string for a
// UUID — the way an untyped literal would be read, rather than failing
// the driver's stricter type check.
func bindAs(col *duckdb.Column, v any) duckdb.ColumnValue {
	return duckdb.Assign(col, duckdb.Cast(drops.Param{Value: v}, col.Type().TypeSQL()))
}
