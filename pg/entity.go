package pg

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/internal/drift"
)

// Entity binds a Go struct T to a Table and precomputes the metadata
// the CRUD shortcuts need: the column-to-field index path, the
// primary-key column, and the PK's field path inside T. It is the
// entry point for type-safe CRUD operations that scan into T directly,
// without the caller having to declare scan targets.
//
// Declare an Entity once at package level alongside its table:
//
//	type User struct {
//	    ID    int64  `drop:"id"`
//	    Name  string `drop:"name"`
//	    Email string `drop:"email"`
//	}
//
//	var (
//	    Users      = pg.NewTable("users")
//	    UserID     = pg.Add(Users, pg.BigSerial("id").PrimaryKey())
//	    UserName   = pg.Add(Users, pg.Text("name").NotNull())
//	    UserEmail  = pg.Add(Users, pg.Text("email").NotNull().Unique())
//	    UserEntity = pg.NewEntity[User](Users)
//	)
//
// All Entity methods take *DB as their first argument so the same
// entity can be reused across transactions and connection pools:
//
//	u, err := UserEntity.Get(db, ctx, 42)
//	err  = UserEntity.Create(db, ctx, &u)
//	err  = UserEntity.Update(db, ctx, &u)
//	err  = UserEntity.Save(db, ctx, &u) // INSERT or UPDATE depending on PK
//	res, err := UserEntity.Delete(db, ctx, 42)
//
// Entity composes with Phase-1 features: lifecycle hooks (Timestamps,
// SoftDelete, …) registered on the table fire normally because every
// operation routes through the underlying Insert / Update / Delete
// builders.
//
// The write paths return a constraint violation as a
// [drops.FieldError] naming the struct field the database refused —
// see [Entity.FieldError] for the mapping and [Entity.MapConstraint]
// for the constraints whose names do not follow from the table.
type Entity[T any] struct {
	table *Table

	// pk / pkField describe the primary key when it is a single
	// column and are nil for a composite one, so the paths that
	// cannot generalise can branch on them. pks / pkFields are
	// always populated, in the table's declaration order.
	pk       *Column
	pkField  []int
	pks      []*Column
	pkFields [][]int

	colFields  []entityColField // columns that map to a struct field
	validators []Validator[T]

	// constraintFields maps a database constraint name to the
	// struct field a violation of it is reported against. Filled by
	// MapConstraint; the conventional names PostgreSQL generates
	// are derived rather than stored — see (*Entity[T]).FieldError.
	constraintFields map[string]string

	versionCol   *Column // optimistic-locking version column, nil if none
	versionField []int   // field path on T for the version value

	// fastScan is the optional zero-reflection row scanner — usually
	// supplied by cmd/dropsgen-emitted Register<T>() at init time.
	// When set, the SELECT executors (Get / Query.All / Query.One)
	// skip the reflection path entirely.
	fastScan func(Scanner, *T) error

	// fastCols are the columns fastScan was generated for, in the
	// order it reads them. A generated scanner calls Scan with one
	// destination per mapped field and in its own order, and a
	// SELECT * hands it the TABLE's columns instead: an unmapped
	// column, or one added to the middle of the table, shifts every
	// value one field along and the mismatch is silent whenever the
	// neighbouring types agree. So the statement projects this list —
	// see projectFast.
	fastCols []string

	// cache, when set via WithCache, makes Get / Query.All /
	// Query.One read-through and Update / Save / Delete
	// write-invalidate. Provides single-flight protection for the
	// PK-by-cache-miss path so a thundering herd resolves to one DB
	// query.
	cache *EntityCache

	// topics, when set via WithTopics, gives the query cache
	// something better than a TTL: a query's key embeds the
	// generations of the topics it declared, and a write invalidates
	// the topics it touched. See pg/topics.go.
	topics *TopicIndex

	// topicCols names the columns a write reports value topics for —
	// the ones queries scope by. Set with WithTopics.
	topicCols []string

	// budget, when configured via WithBudget, caps the cost of each
	// Entity operation (max args, max rows, max duration). The zero
	// Budget disables every limit.
	budget Budget

	// audit, when attached via WithAudit, records who-changed-what
	// rows in the same transaction as every Create / Update /
	// Delete.
	audit *auditWiring

	// tenantCol / tenantField, when set by ScopeByTenant, makes
	// the entity tenant-aware: every Get / Query / Update / Delete
	// auto-injects WHERE tenantCol = $ctx-tenant; Create stamps
	// the tenant onto r before binding.
	tenantCol   *Column
	tenantField []int

	// guard, when set by AuthorizeWith, injects an
	// authorisation predicate into every Get / Query / Update /
	// Delete. The subject lives on ctx (WithSubject); missing
	// subject errors out.
	guard Guard

	// rowType is T with its pointers stripped — the type NewEntity
	// mapped the columns against. It is held rather than recomputed
	// because it is the key an entity's row-scope filters are
	// registered under: see rowScopeFilterKey, which needs the type's
	// import path and name to keep two entities over one table from
	// replacing each other's guard.
	rowType reflect.Type
}

// Scanner mirrors the subset of drops.Rows the fast scan helpers
// need: one Scan call per row. Generated code is written against
// this narrower interface so it does not depend on drops internals.
type Scanner interface {
	Scan(dest ...any) error
}

// Validator is called before Create / Update / Save with a pointer
// to the candidate row. Returning a non-nil error aborts the
// operation before any SQL is issued. Validators compose: register
// as many as you need, the first to fail wins.
type Validator[T any] func(*T) error

// entityColField bundles a column with its field-index path inside T.
type entityColField struct {
	col   *Column
	field []int
}

// NewEntity validates that T has a field bound to every primary-key
// column on t and precomputes the column ↔ field mapping. It panics
// on misalignment because schemas are typically declared in package
// init blocks — bad config should fail at startup, not at the first
// query.
//
// Field matching rules mirror the row scanner: `drop:"colname"` tag
// wins; otherwise the field name and its snake_case form are tried.
// Fields tagged `drop:"-"` are skipped.
func NewEntity[T any](t *Table, opts ...EntityOption) *Entity[T] {
	var cfg entityConfig
	for _, o := range opts {
		o(&cfg)
	}

	var zero T
	rt := reflect.TypeOf(zero)
	for rt.Kind() == reflect.Pointer {
		rt = rt.Elem()
	}
	if rt.Kind() != reflect.Struct {
		panic(fmt.Sprintf("drops/pg: NewEntity requires T to be a struct, got %s", rt.Kind()))
	}
	fields := fieldMap(rt)

	pks := t.primaryKeyColumns()
	if len(pks) == 0 {
		panic(fmt.Sprintf("drops/pg: NewEntity[%s]: table %q has no PRIMARY KEY column; CRUD shortcuts require one", rt.Name(), t.Name()))
	}
	pkFields := make([][]int, len(pks))
	for i, c := range pks {
		idx, ok := lookupField(fields, c.Name())
		if !ok {
			panic(fmt.Sprintf("drops/pg: NewEntity[%s]: no struct field bound to PK column %q on table %q", rt.Name(), c.Name(), t.Name()))
		}
		pkFields[i] = idx
	}
	// pk / pkField stay set only for a single-column key, so the
	// paths that genuinely cannot generalise — an ON CONFLICT target,
	// the cache's per-row key — can branch on them rather than
	// pretending a composite key is one value.
	var pk *Column
	var pkField []int
	if len(pks) == 1 {
		pk, pkField = pks[0], pkFields[0]
	}

	colFields := make([]entityColField, 0, len(t.Columns()))
	var versionCol *Column
	var versionField []int
	for _, c := range t.Columns() {
		idx, ok := lookupField(fields, c.Name())
		if !ok {
			continue
		}
		colFields = append(colFields, entityColField{col: c, field: idx})
		if c.IsOptimisticVersion() {
			if versionCol != nil {
				panic(fmt.Sprintf("drops/pg: NewEntity[%s]: table %q declares more than one OptimisticLock column", rt.Name(), t.Name()))
			}
			versionCol = c
			versionField = idx
		}
	}
	if versionCol == nil {
		// Catch the misconfiguration where the version column exists
		// but has no matching struct field — the loop above would
		// silently skip it.
		for _, c := range t.Columns() {
			if c.IsOptimisticVersion() {
				panic(fmt.Sprintf("drops/pg: NewEntity[%s]: OptimisticLock column %q has no matching struct field", rt.Name(), c.Name()))
			}
		}
	}

	if err := checkDrift(rt, t, colFields, cfg); err != nil {
		panic(err.Error())
	}

	return &Entity[T]{
		table:        t,
		pk:           pk,
		pkField:      pkField,
		pks:          pks,
		pkFields:     pkFields,
		colFields:    colFields,
		versionCol:   versionCol,
		versionField: versionField,
		rowType:      rt,
	}
}

// fieldFor returns the field-index path bound to c, and whether T has
// one at all.
//
// The match is by [Column.key], so a handle taken off an alias of the
// table finds the field its declared column is bound to. A column the
// table declares and the struct does not map is not an error — see
// [Entity.tenantWriteAxis], where it is the difference between
// stamping the row and stamping the binding.
func (e *Entity[T]) fieldFor(c *Column) ([]int, bool) {
	if c == nil {
		return nil, false
	}
	for _, cf := range e.colFields {
		if cf.col.key() == c.key() {
			return cf.field, true
		}
	}
	return nil, false
}

// hasRowScope reports whether which rows this entity can see depends on
// the request: a tenant axis, an authorisation guard, or a context
// filter registered on its table by anything at all.
//
// It is the question the cache asks before writing a row into the PK
// namespace, which has no room for the scope in its key — see
// refreshPK. Asking the table as well as the entity is the half that is
// easy to leave out: a table scoped with Table.ContextFilter alone has
// no entity-level axis to find, and the rows it answers with are as
// per-request as any.
func (e *Entity[T]) hasRowScope() bool {
	return e.tenantCol != nil || e.guard != nil || e.table.hasContextFilters()
}

// EntityOption configures [NewEntity].
type EntityOption func(*entityConfig)

type entityConfig struct {
	allowUnmapped map[string]bool
	allowAny      bool
	allowNullable map[string]bool
	allowAnyNull  bool
}

// AllowUnmappedColumns exempts the named columns from the check that
// every column has a struct field.
//
// Use it for columns the database owns and the application never
// writes — a trigger-maintained tsvector, a generated column, a
// counter another service updates. Naming them is the point: an
// exemption you have to type is one you have thought about, unlike
// the silent skip this replaces.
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

// AllowAnyUnmappedColumn disables the check entirely. It exists for
// migrating an existing codebase that has too many gaps to name at
// once; prefer [AllowUnmappedColumns], which keeps the check working
// for the columns you have not exempted.
func AllowAnyUnmappedColumn() EntityOption {
	return func(c *entityConfig) { c.allowAny = true }
}

// AllowNullableColumns exempts the named columns from the check that
// a column admitting NULL is bound to a field that can receive one.
//
// Use it where the database will never actually produce a NULL and
// the constraint cannot say so — a column another writer keeps
// populated, a view whose outer join can never miss. Naming the
// columns is the point: the exemption applies to those and leaves the
// check working everywhere else.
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

// AllowAnyNullableColumn disables the nullability check entirely. It
// exists for migrating an existing codebase that has too many
// mismatches to fix at once; prefer [AllowNullableColumns], which
// keeps the check working for the columns you have not exempted.
func AllowAnyNullableColumn() EntityOption {
	return func(c *entityConfig) { c.allowAnyNull = true }
}

// checkDrift reports columns that no struct field is bound to.
//
// Such a column is dropped from every INSERT and UPDATE the entity
// builds, so a renamed field or a mistyped `drop:` tag stops
// persisting it while everything else keeps working. This panics
// rather than returning an error, matching how NewEntity already
// treats a missing primary key: schemas are declared in package init
// blocks, and startup is where bad configuration should surface.
func checkDrift(rt reflect.Type, t *Table, colFields []entityColField, cfg entityConfig) error {
	if cfg.allowAny {
		return nil
	}
	mapped := make(map[string]bool, len(colFields))
	bound := make(map[string]bool, len(colFields))
	for _, cf := range colFields {
		mapped[cf.col.Name()] = true
		bound[drift.FieldKey(cf.field)] = true
	}
	var missing []string
	for _, c := range t.Columns() {
		if mapped[c.Name()] || c.IsManaged() || cfg.allowUnmapped[c.Name()] {
			continue
		}
		missing = append(missing, c.Name())
	}
	if err := drift.Report("drops/pg", rt.Name(), t.Name(), missing,
		drift.SpareFields(rt, bound), "pg.AllowUnmappedColumns"); err != nil {
		return err
	}
	return checkNullability(rt, t, colFields, cfg)
}

// checkNullability reports columns that admit NULL bound to a field
// that cannot receive one.
//
// The mismatch is invisible to the compiler — a column's T is the
// type its comparisons take, and the scan destination is a field
// drops reaches only by reflection — and invisible at run time too,
// until the first row that happens to be NULL. NewEntity is the one
// place both types are in scope.
//
// It fires on whether the column admits NULL, not on whether it said
// so. A bare pg.Text("bio") is exactly the shape that has been
// accepting NULLs nobody declared, and a check that only questioned
// columns which had already thought about it would protect nobody.
func checkNullability(rt reflect.Type, t *Table, colFields []entityColField, cfg entityConfig) error {
	if cfg.allowAnyNull {
		return nil
	}
	// A PRIMARY KEY column does not admit NULL whatever its own flag
	// says. (*Col[T]).PrimaryKey sets notNull, but the composite
	// spelling — Table.PrimaryKey(cols...) — records the key on the
	// table and leaves the columns alone, so a perfectly ordinary join
	// table would otherwise be refused and its caller told to make the
	// key fields pointers.
	inKey := make(map[string]bool)
	for _, c := range t.primaryKeyColumns() {
		inKey[c.Name()] = true
	}
	var bad []drift.NullMismatch
	for _, cf := range colFields {
		c := cf.col
		if !c.IsNullable() || inKey[c.Name()] || cfg.allowNullable[c.Name()] {
			continue
		}
		ft := drift.FieldTypeAt(rt, cf.field)
		if ft == nil || drift.AcceptsNull(ft) {
			continue
		}
		bad = append(bad, drift.NullMismatch{
			Column:    c.Name(),
			Field:     drift.FieldPath(rt, cf.field),
			FieldType: ft.String(),
			Stated:    c.nullStated,
		})
	}
	return drift.ReportNullable("drops/pg", rt.Name(), t.Name(), bad, "pg.AllowNullableColumns")
}

// Validate registers a validator that runs before Create / Update /
// Save. Validators are invoked in registration order; the first to
// return a non-nil error aborts the operation. Returns the entity so
// the call can be chained next to NewEntity.
func (e *Entity[T]) Validate(v Validator[T]) *Entity[T] {
	e.validators = append(e.validators, v)
	return e
}

// SetFastScan registers a zero-reflection per-row scanner — the
// generated Scan<T> helper from cmd/dropsgen is the canonical
// implementation. When set, Get / Query.One / Query.All consume rows
// directly through scan instead of routing through the reflection
// scanner. Eager-loaded relations still fall back to the reflection
// path because they rely on field-map introspection of the loaded
// slice.
// cols are the columns scan reads, in the order it reads them; the
// generated Register<T> passes the list it emitted the scanner from.
// Every executor that takes the fast path projects exactly those
// columns rather than SELECT *, which is what keeps the values and the
// destinations aligned — see Entity.fastCols. Passing none leaves the
// projection alone, which is the older behaviour and safe only while
// the struct maps every column of the table in declaration order.
func (e *Entity[T]) SetFastScan(cols []string, scan func(Scanner, *T) error) *Entity[T] {
	if len(cols) == 0 {
		panic(fmt.Sprintf("drops/pg: SetFastScan on %q needs the column list the scanner was generated for: without it the statement projects SELECT * and the scanner reads the table's columns instead of its own",
			e.table.Name()))
	}
	for _, name := range cols {
		if e.table.Col(name) == nil {
			panic(fmt.Sprintf("drops/pg: SetFastScan on %q: table has no column %q — the generated scanner and this schema have diverged, and the alternative to failing here is scanning rows into the wrong fields for the life of the process",
				e.table.Name(), name))
		}
	}
	e.fastScan = scan
	e.fastCols = cols
	return e
}

// projectFast narrows sel to the columns the fast scanner was
// generated for.
//
// It leaves a statement that projects something of its own alone: a
// caller who named columns has said what they want, and the fast
// scanner is not what will read them.
//
// Every name in the list is a column of the table: SetFastScan refuses
// a list that names anything else, so the divergence is a panic at
// declaration time rather than a row scanned into the wrong fields at
// request time.
func (e *Entity[T]) projectFast(sel *SelectBuilder) *SelectBuilder {
	if len(e.fastCols) == 0 || sel == nil || len(sel.columns) > 0 {
		return sel
	}
	cols := make([]drops.Expression, 0, len(e.fastCols))
	for _, name := range e.fastCols {
		cols = append(cols, e.table.Col(name))
	}
	sel.columns = cols
	return sel
}

// HasFastScan reports whether a zero-reflection scanner is wired up.
func (e *Entity[T]) HasFastScan() bool { return e.fastScan != nil }

// runValidators runs every registered validator in order. Returns
// the first non-nil error.
func (e *Entity[T]) runValidators(r *T) error {
	for _, v := range e.validators {
		if err := v(r); err != nil {
			return err
		}
	}
	return nil
}

// lookupField resolves a column name to a field index path using the
// scanner's fieldMap. It tries the exact name first, then the
// snake_case form, then the PascalCase form — the same triple-rule
// the scanner uses.
func lookupField(fields map[string][]int, name string) ([]int, bool) {
	if idx, ok := fields[name]; ok {
		return idx, true
	}
	return nil, false
}

// Table returns the table the entity is bound to.
func (e *Entity[T]) Table() *Table { return e.table }

// PK returns the entity's primary-key column.
func (e *Entity[T]) PK() *Column { return e.pk }

// PKs returns the primary-key columns in declaration order. For a
// single-column key it holds the one column [Entity.PK] returns; for
// a composite key PK is nil and this is the whole story.
func (e *Entity[T]) PKs() []*Column {
	out := make([]*Column, len(e.pks))
	copy(out, e.pks)
	return out
}

// ErrKeyArity is returned when a key is given the wrong number of
// values for the entity's primary key.
var ErrKeyArity = errors.New("drops/pg: wrong number of primary-key values")

// pkPredicate builds the WHERE clause addressing one row by key.
//
// The values are positional and must match [Entity.PKs] in order,
// which is the table's declaration order. Getting the count wrong is
// an error rather than a silent partial match: a composite key
// addressed by one of its two columns would happily update every row
// sharing that column.
func (e *Entity[T]) pkPredicate(key []any) (drops.Expression, error) {
	if len(key) != len(e.pks) {
		return nil, fmt.Errorf("%w: table %q has %d key column(s) (%s), got %d value(s)",
			ErrKeyArity, e.table.Name(), len(e.pks), strings.Join(colNames(e.pks), ", "), len(key))
	}
	if len(key) == 1 {
		return Eq(e.pks[0], key[0]), nil
	}
	preds := make([]drops.Expression, len(key))
	for i, c := range e.pks {
		preds[i] = Eq(c, key[i])
	}
	return And(preds...), nil
}

// pkValuesOf reads the key out of a row, in [Entity.PKs] order.
func (e *Entity[T]) pkValuesOf(r *T) []any {
	v := reflect.ValueOf(r).Elem()
	out := make([]any, len(e.pkFields))
	for i, idx := range e.pkFields {
		out[i] = v.FieldByIndex(idx).Interface()
	}
	return out
}

// pkIsZero reports whether every key field is the zero value — the
// test Save uses to decide between insert and update.
func (e *Entity[T]) pkIsZero(r *T) bool {
	v := reflect.ValueOf(r).Elem()
	for _, idx := range e.pkFields {
		if !v.FieldByIndex(idx).IsZero() {
			return false
		}
	}
	return true
}

// isKeyColumn reports whether c is part of the primary key.
//
// Compared by Column.key, not by handle: the entity's pks can come
// from Table.PrimaryKey(cols...) while colFields come from Columns(),
// and on an aliased table those are two handles on one column. Missing
// the overlap puts the key columns into the SET list of every UPDATE
// and stops Create from letting the database fill a defaulted key.
func (e *Entity[T]) isKeyColumn(c *Column) bool {
	for _, k := range e.pks {
		if k.key() == c.key() {
			return true
		}
	}
	return false
}

func colNames(cols []*Column) []string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = c.Name()
	}
	return out
}

// ----------------------------------------------------------------------
// CRUD operations
// ----------------------------------------------------------------------

// ErrPKNotSet is returned by Update / Save when r's primary-key
// field is the zero value but the operation requires it to be set.
var ErrPKNotSet = errors.New("drops/pg: primary key field is the zero value")

// ErrStaleObject is returned by Update on an entity whose table
// declares an OptimisticLock column when no row matches both the PK
// and the supplied version — another transaction has bumped the
// version, or the row was deleted between read and write.
var ErrStaleObject = errors.New("drops/pg: stale object — optimistic-lock version mismatch")

// Get fetches the row addressed by key. Returns ErrNoRows if no row
// matches, and [ErrKeyArity] if the number of values does not match
// the table's primary key.
//
// key is variadic to carry a composite primary key, whose values are
// positional and follow [Entity.PKs] — the table's declaration order.
// A single-column key reads exactly as it always did:
//
//	u, err := UserEntity.Get(db, ctx, 42)
//	m, err := MembershipEntity.Get(db, ctx, orgID, userID)
//
// When a cache is attached via WithCache, Get serves hits from the
// cache and dedupes concurrent cache misses via single-flight so a
// thundering herd resolves to one DB query.
func (e *Entity[T]) Get(db *DB, ctx context.Context, key ...any) (T, error) {
	pred, err := e.pkPredicate(key)
	if err != nil {
		return *new(T), err
	}
	ctx, cancel := e.budgetCtx(ctx)
	defer cancel()
	// The tenant axis and the authorisation guard are context filters
	// on the table now, and the executors resolve them — nothing
	// injects them here. Two places building the same predicate
	// eventually disagree, and the way they disagree is that one of
	// them stops being applied to a path somebody added later.
	if e.cache != nil && !e.hasRowScope() {
		return e.getCached(db, ctx, key, pred)
	}
	var out T
	if e.fastScan != nil {
		err := e.scanOneFast(ctx, db.Select().From(e.table).Where(pred), &out)
		return out, err
	}
	// Get addresses a row by primary key and has no vocabulary for
	// loading a relation, so the strict-loading check would be an
	// unconditional refusal rather than a signal about this query.
	// Query(db) is the strict-checked path — see strict.go.
	fb := db.Find(e.table).Where(pred)
	fb.strict = false
	err = fb.One(ctx, &out)
	return out, err
}

// getCached is the cache-aware implementation of Get.
func (e *Entity[T]) getCached(db *DB, ctx context.Context, pkValues []any, pred drops.Expression) (T, error) {
	var out T
	key := e.pkKey(pkValues)

	// 1. Cache lookup.
	if hit, err := e.cache.readPK(ctx, key, &out); err == nil && hit {
		return out, nil
	}
	// 2. Single-flight to dedupe concurrent misses on the same key.
	v, err := e.cache.sf.do(key, func() (any, error) {
		// Re-check the cache: another caller may have populated it
		// while we were queued.
		var t T
		if hit, err := e.cache.readPK(ctx, key, &t); err == nil && hit {
			return t, nil
		}
		var err error
		if e.fastScan != nil {
			err = e.scanOneFast(ctx, db.Select().From(e.table).Where(pred), &t)
		} else {
			fb := db.Find(e.table).Where(pred)
			fb.strict = false // as in Get: no relations to load here
			err = fb.One(ctx, &t)
		}
		if err != nil {
			return t, err
		}
		_ = e.cache.writeKey(ctx, key, t)
		return t, nil
	})
	if err != nil {
		return out, err
	}
	return v.(T), nil
}

// scanOneFast runs sel and decodes the first row via fastScan.
// Returns ErrNoRows when sel produces no rows.
func (e *Entity[T]) scanOneFast(ctx context.Context, sel *SelectBuilder, dest *T) error {
	rows, err := e.projectFast(sel).Rows(ctx)
	if err != nil {
		return err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return ErrNoRows
	}
	if err := e.fastScan(rows, dest); err != nil {
		return err
	}
	return rows.Err()
}

// scanAllFast runs sel and appends every row to dest via fastScan.
func (e *Entity[T]) scanAllFast(ctx context.Context, sel *SelectBuilder, dest *[]T) error {
	rows, err := e.projectFast(sel).Rows(ctx)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r T
		if err := e.fastScan(rows, &r); err != nil {
			return err
		}
		*dest = append(*dest, r)
	}
	return rows.Err()
}

// CreateMany INSERTs every row in rs in a single statement. Compared
// to looping over Create, this batches the round-trip cost — large
// payloads stay one network hop. RETURNING is not used (refreshing N
// rows is rarely what callers want), so generated PKs and
// hook-supplied values do not flow back into rs; use Create when you
// need the post-INSERT row.
func (e *Entity[T]) CreateMany(db *DB, ctx context.Context, rs []T) (drops.Result, error) {
	if len(rs) == 0 {
		return nil, ErrNoRowsToInsert
	}
	for i := range rs {
		// Every row, as Create stamps its one: a bulk write is the
		// same write repeated, and a row carrying somebody else's
		// tenant is refused here rather than bound.
		if err := e.stampTenant(ctx, &rs[i]); err != nil {
			return nil, err
		}
		if err := e.runValidators(&rs[i]); err != nil {
			return nil, err
		}
	}
	ins := db.Insert(e.table)
	for i := range rs {
		v := reflect.ValueOf(&rs[i]).Elem()
		ins.Row(e.collectInsertBindings(v)...)
	}
	res, err := ins.Exec(ctx)
	return res, e.FieldError(err)
}

// UpsertMany INSERTs rs and, on PK conflict, updates every non-PK
// column with the new row's value (ON CONFLICT (pk) DO UPDATE SET
// col = EXCLUDED.col). Returns the underlying Result so callers can
// inspect rows-affected; row values are not refreshed.
//
// Useful for idempotent ingestion: the same set of rows can be
// replayed safely without producing duplicates.
func (e *Entity[T]) UpsertMany(db *DB, ctx context.Context, rs []T) (drops.Result, error) {
	if len(rs) == 0 {
		return nil, ErrNoRowsToInsert
	}
	for i := range rs {
		// Every row, as Create stamps its one: a bulk write is the
		// same write repeated, and a row carrying somebody else's
		// tenant is refused here rather than bound.
		if err := e.stampTenant(ctx, &rs[i]); err != nil {
			return nil, err
		}
		if err := e.runValidators(&rs[i]); err != nil {
			return nil, err
		}
	}
	ins := db.Insert(e.table)
	for i := range rs {
		v := reflect.ValueOf(&rs[i]).Elem()
		ins.Row(e.collectInsertBindings(v)...)
	}
	keyCols := make([]ColRef, len(e.pks))
	for i, c := range e.pks {
		keyCols[i] = c
	}
	cu := ins.OnConflictUpdate(keyCols...)
	for _, cf := range e.colFields {
		if e.isKeyColumn(cf.col) {
			continue
		}
		cu = cu.Set(&exprBinding{col: cf.col, expr: Excluded(cf.col)})
	}
	res, err := cu.Done().Exec(ctx)
	return res, e.FieldError(err)
}

// EntityQuery is the typed counterpart of FindBuilder — same shape,
// but its executors return ([]T, error) and (T, error) directly.
type EntityQuery[T any] struct {
	e  *Entity[T]
	fb *FindBuilder

	// deps are the topics this query declared with DependsOn. Empty
	// means the query cache falls back to TTL-only behaviour for it,
	// which is what it did before topics existed.
	deps []Topic
}

// Stream iterates the matching rows one at a time, invoking fn for
// each. Memory stays bounded — Stream never buffers the full result
// set — which matters for batch jobs and exports. Returning an error
// from fn aborts the iteration and propagates the error to the
// caller. Eager-loaded relations are not supported in Stream
// (relation loaders need the populated parent slice).
//
// Stream carries the entity's scoping like every other read: the
// tenant axis and the authorisation guard both narrow what it
// iterates, and a missing ctx tenant or subject fails the call rather
// than widening it.
func (q *EntityQuery[T]) Stream(ctx context.Context, fn func(*T) error) error {
	if q.fb.HasEagerLoads() {
		return errors.New("drops/pg: Stream is incompatible with eager-loaded relations; use Query.All instead")
	}
	// A relation name nothing answered to, from a WhereHas. Stream
	// renders the SelectBuilder itself and never reaches
	// FindBuilder.All, where this is otherwise surfaced — and the query
	// it would fall back to is the whole table, with the predicate the
	// caller asked for simply absent.
	if q.fb.relErr != nil {
		return q.fb.relErr
	}
	// Stream is a read like any other, so it owes the same scoping.
	// Reaching straight for the SelectBuilder used to skip both, which
	// made a batch job or an export the one way to read every tenant's
	// rows at once without asking.
	sel := q.fb.Select()
	if q.e.HasFastScan() {
		// Stream reads through the fast scanner, so it owes the
		// projection that scanner was generated for — see
		// Entity.projectFast. Rendering SELECT * here handed it the
		// table's columns and shifted every value one field along.
		sel = q.e.projectFast(sel)
	}
	rows, err := sel.Rows(ctx)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	var sample T
	fields := fieldMap(reflect.TypeOf(sample))
	for rows.Next() {
		var t T
		if q.e.fastScan != nil {
			if err := q.e.fastScan(rows, &t); err != nil {
				return err
			}
		} else {
			if err := scanRowInto(rows, reflect.ValueOf(&t).Elem(), cols, fields); err != nil {
				return err
			}
		}
		if err := fn(&t); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Create INSERTs r and refreshes it from the RETURNING row — useful
// for picking up generated PKs, server-side defaults, and hook-added
// values (e.g. createdAt = now()).
//
// Columns whose Go field is the zero value are omitted from the
// INSERT when the column either has a declared DEFAULT or is the
// primary key — letting the DB generate the value. To override that
// behaviour for a specific field, set it to a non-zero value before
// calling Create.
func (e *Entity[T]) Create(db *DB, ctx context.Context, r *T) error {
	if err := e.stampTenant(ctx, r); err != nil {
		return err
	}
	if err := e.runValidators(r); err != nil {
		return err
	}
	v := reflect.ValueOf(r).Elem()
	bindings := e.collectInsertBindings(v)
	if len(bindings) == 0 {
		return errors.New("drops/pg: Create has nothing to insert")
	}
	return e.createWith(db, ctx, r, bindings)
}

// CreateCols INSERTs r binding exactly the named columns, whatever
// they hold, and nothing else at all.
//
// It is the per-call form of what [Col.AlwaysInsert] declares once. The
// skip rule Create applies — a zero value on a column with a DEFAULT is
// left to the server — is right for the row a form filled in and wrong
// for the row a caller assembled deliberately: "set tier back to the
// empty string" and "say nothing about tier" are the same struct, and
// only the call site knows which one it meant.
//
// Every named column has to be one this entity can bind, and the whole
// call is refused before any statement is issued when one is not: a
// column of another table, a column with no struct field behind it, or
// a handle from a second table object naming the same relation, which
// renders identically and is bound to nothing here. Writing the columns
// that were understood and dropping the rest would store a row nobody
// asked for.
//
// A tenant-scoped entity refuses a list that leaves its axis out, for
// the same reason: the row would be written outside every tenant, and
// so be visible to none of them.
func (e *Entity[T]) CreateCols(db *DB, ctx context.Context, r *T, cols ...ColRef) error {
	if len(cols) == 0 {
		return fmt.Errorf("drops/pg: CreateCols on %q requires at least one column", e.table.Name())
	}
	named := make([]*Column, 0, len(cols))
	for _, ref := range cols {
		if ref == nil {
			return fmt.Errorf("drops/pg: CreateCols on %q was given a nil column", e.table.Name())
		}
		c := ref.col()
		if c.table != nil && c.table.Name() != e.table.Name() {
			return fmt.Errorf("drops/pg: CreateCols on %q: column %q belongs to table %q",
				e.table.Name(), c.Name(), c.table.Name())
		}
		if _, ok := e.fieldFor(c); !ok {
			return fmt.Errorf("drops/pg: CreateCols on %q: no struct field bound to column %q",
				e.table.Name(), c.Name())
		}
		named = append(named, c)
	}
	if axis, ok := e.tenantAxisColumn(); ok {
		found := false
		for _, c := range named {
			if c.key() == axis.key() {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("drops/pg: CreateCols on %q: tenant column %q is missing from the column list; a row written without it belongs to no tenant and is visible to none",
				e.table.Name(), axis.Name())
		}
	}
	if err := e.stampTenant(ctx, r); err != nil {
		return err
	}
	if err := e.runValidators(r); err != nil {
		return err
	}
	v := reflect.ValueOf(r).Elem()
	bindings := make([]ColumnValue, 0, len(named))
	for _, c := range named {
		idx, _ := e.fieldFor(c)
		bindings = append(bindings, &exprBinding{col: c, expr: e.bindValue(c, v.FieldByIndex(idx))})
	}
	return e.createWith(db, ctx, r, bindings)
}

// createWith runs the INSERT both create paths share: RETURNING every
// column, the audit record in the same transaction, and the cache and
// topic bookkeeping a new row allows.
func (e *Entity[T]) createWith(db *DB, ctx context.Context, r *T, bindings []ColumnValue) error {
	doCreate := func(tx *DB) error {
		ins := tx.Insert(e.table).Row(bindings...)
		for _, c := range e.table.Columns() {
			ins.Returning(c)
		}
		if err := ins.One(ctx, r); err != nil {
			return err
		}
		return e.recordAudit(tx, ctx, "create", r, e.pkValue(r))
	}
	var err error
	if e.audit != nil {
		err = db.InTx(ctx, doCreate)
	} else {
		err = doCreate(db)
	}
	if err != nil {
		return e.FieldError(err)
	}
	// A new row can only enter a list by its own values, so a create
	// can name exactly what it touched. This is the one write that
	// invalidates precisely; see invalidateTopicsConservatively for
	// why the others cannot.
	e.invalidateTopics(ctx, nil, e.topicRow(r))
	// Through refreshPK rather than straight into the cache: the PK
	// namespace is keyed by id alone and has no room for the scope, so
	// a row this request may see is not a row the next request may. An
	// unscoped entity stores it and the next Get hits; a scoped one
	// deletes whatever is under the key. See refreshPK.
	e.refreshPK(ctx, e.pkValuesOf(r), *r)
	return nil
}

// Update writes r's current field values to the row whose PK equals
// r's PK and refreshes r from the RETURNING row. ErrPKNotSet is
// returned if r's PK is the zero value.
//
// All non-PK columns mapped to fields on T are included in the SET
// list — the typical "blind UPDATE" semantics. Change-tracking is
// out of scope for now; callers needing finer control use db.Update
// directly.
func (e *Entity[T]) Update(db *DB, ctx context.Context, r *T) error {
	// Before the validators and before anything is bound. This writes
	// every mapped column of the row, the tenant axis among them, and
	// what the struct carries there came from wherever the caller got
	// it — a form, a JSON body, another request. Stamping makes the
	// assignment a restatement of the ctx tenant, which is what
	// checkAxisAssignment then lets through, and refuses a row that
	// already carries somebody else's.
	if err := e.stampTenant(ctx, r); err != nil {
		return err
	}
	if err := e.runValidators(r); err != nil {
		return err
	}
	v := reflect.ValueOf(r).Elem()
	if e.pkIsZero(r) {
		return ErrPKNotSet
	}
	pred, err := e.pkPredicate(e.pkValuesOf(r))
	if err != nil {
		return err
	}
	doUpdate := func(tx *DB) error {
		upd := tx.Update(e.table)
		wroteSet := false
		for _, cf := range e.colFields {
			if e.isKeyColumn(cf.col) {
				continue
			}
			if e.versionCol != nil && cf.col.key() == e.versionCol.key() {
				continue
			}
			val := v.FieldByIndex(cf.field).Interface()
			var expr drops.Expression
			if cf.col.IsPII() {
				expr = PIIParam{Value: val}
			} else {
				expr = drops.Param{Value: val}
			}
			upd.Set(&exprBinding{col: cf.col, expr: expr})
			wroteSet = true
		}
		if e.versionCol != nil {
			upd.Set(&exprBinding{
				col: e.versionCol,
				expr: drops.ExprFunc(func(b *drops.Builder) {
					b.WriteIdent(e.versionCol.Name())
					b.WriteString(" + 1")
				}),
			})
			wroteSet = true
		}
		if !wroteSet && !e.table.hasUpdateHooks() {
			return errors.New("drops/pg: Update has no fields to set")
		}
		upd.Where(pred)
		if e.versionCol != nil {
			curVer := v.FieldByIndex(e.versionField).Interface()
			upd.Where(Eq(e.versionCol, curVer))
		}
		for _, c := range e.table.Columns() {
			upd.Returning(c)
		}
		upderr := upd.One(ctx, r)
		if upderr == ErrNoRows && e.versionCol != nil {
			return ErrStaleObject
		}
		if upderr != nil {
			return upderr
		}
		return e.recordAudit(tx, ctx, "update", r, e.pkValue(r))
	}
	if e.audit != nil {
		err = db.InTx(ctx, doUpdate)
	} else {
		err = doUpdate(db)
	}
	if err == nil {
		e.invalidateTopicsConservatively(ctx)
	}
	if err == nil {
		e.refreshPK(ctx, e.pkValuesOf(r), *r)
	}
	return e.FieldError(err)
}

// Save inserts r if its primary-key field is the zero value, or
// updates it otherwise. Compared to a single ON CONFLICT statement,
// this incurs an extra branch in Go but keeps the generated SQL
// straightforward; switch to a hand-written upsert when the
// race-window between the read and the write matters.
func (e *Entity[T]) Save(db *DB, ctx context.Context, r *T) error {
	// Validators run inside Create/Update, no double-call needed here.
	if e.pkIsZero(r) {
		return e.Create(db, ctx, r)
	}
	return e.Update(db, ctx, r)
}

// Delete removes the row whose primary key equals id. The table's
// DeleteHooks (e.g. SoftDelete) fire normally — so on a soft-deleted
// table this rewrites to UPDATE deletedAt = now() instead.
func (e *Entity[T]) Delete(db *DB, ctx context.Context, key ...any) (drops.Result, error) {
	pred, err := e.pkPredicate(key)
	if err != nil {
		return nil, err
	}
	var res drops.Result
	doDelete := func(tx *DB) error {
		del := tx.Delete(e.table).Where(pred)
		r, derr := del.Exec(ctx)
		if derr != nil {
			return derr
		}
		res = r
		return e.recordAudit(tx, ctx, "delete", nil, auditKey(key))
	}
	if e.audit != nil {
		err = db.InTx(ctx, doDelete)
	} else {
		err = doDelete(db)
	}
	if err == nil {
		e.invalidatePK(ctx, key)
		e.invalidateTopicsConservatively(ctx)
	}
	return res, e.FieldError(err)
}

// auditKey renders a key for the audit trail's single rowID column.
// A composite key is joined so the trail stays queryable by a
// human-readable value rather than losing all but the first column.
func auditKey(values []any) any {
	if len(values) == 1 {
		return values[0]
	}
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = fmt.Sprintf("%v", v)
	}
	return strings.Join(parts, "|")
}

// bindValue wraps a field's value as the expression that binds it,
// redacting a PII column so a hook or a tracer formatting the argument
// sees "<redacted>" rather than the value.
func (e *Entity[T]) bindValue(c *Column, fv reflect.Value) drops.Expression {
	val := fv.Interface()
	if c.IsPII() {
		return PIIParam{Value: val}
	}
	return drops.Param{Value: val}
}

// collectInsertBindings extracts column values from r. Columns whose
// Go field is the zero value are omitted when they have a DEFAULT or
// are the primary key — letting the DB fill them in. PII-flagged
// columns get their values wrapped in pg.PIIParam so any
// hook / tracer formatting them sees "<redacted>".
func (e *Entity[T]) collectInsertBindings(v reflect.Value) []ColumnValue {
	out := make([]ColumnValue, 0, len(e.colFields))
	for _, cf := range e.colFields {
		fv := v.FieldByIndex(cf.field)
		if fv.IsZero() && !cf.col.alwaysInsert &&
			(cf.col.HasDefault() || e.isKeyColumn(cf.col) || isImplicitDefault(cf.col)) {
			// AlwaysInsert is the column saying its zero value is a
			// value: a bool with DEFAULT true takes the default from
			// every row that left the field false, and comes back
			// true. See (*Col[T]).AlwaysInsert.
			continue
		}
		out = append(out, &exprBinding{col: cf.col, expr: e.bindValue(cf.col, fv)})
	}
	return out
}

// isImplicitDefault reports whether a column's SQL type implies a
// server-side default value (serial families). These columns aren't
// flagged by HasDefault() because their default lives in the type
// declaration, not in a DEFAULT clause.
func isImplicitDefault(c *Column) bool {
	switch c.Type().TypeSQL() {
	case "serial", "bigserial", "smallserial":
		return true
	}
	return false
}

// ----------------------------------------------------------------------
// Querying
// ----------------------------------------------------------------------

// Query returns a typed query builder for ad-hoc Where / OrderBy /
// Limit / Offset / With chains that scan into T or []T.
//
// When the entity is tenant-scoped the caller must use the ctx-aware
// All / One / Stream methods so the tenant predicate can be
// injected; using the builder methods without a ctx-bound tenant
// returns ErrTenantMissing.
func (e *Entity[T]) Query(db *DB) *EntityQuery[T] {
	return &EntityQuery[T]{e: e, fb: db.Find(e.table)}
}

// Where appends predicates joined by AND.
func (q *EntityQuery[T]) Where(preds ...drops.Expression) *EntityQuery[T] {
	q.fb.Where(preds...)
	return q
}

// OrderBy appends ORDER BY expressions.
func (q *EntityQuery[T]) OrderBy(exprs ...drops.Expression) *EntityQuery[T] {
	q.fb.OrderBy(exprs...)
	return q
}

// Limit sets the LIMIT.
func (q *EntityQuery[T]) Limit(n int64) *EntityQuery[T] { q.fb.Limit(n); return q }

// Offset sets the OFFSET.
func (q *EntityQuery[T]) Offset(n int64) *EntityQuery[T] { q.fb.Offset(n); return q }

// Strict turns the strict-loading check on for this query alone — see
// [DB.StrictLoading].
func (q *EntityQuery[T]) Strict() *EntityQuery[T] {
	q.fb.Strict()
	return q
}

// NoLoad declares that this query deliberately does not load rels, so
// the strict-loading check lets it through — see [FindBuilder.NoLoad].
func (q *EntityQuery[T]) NoLoad(rels ...*Relation) *EntityQuery[T] {
	q.fb.NoLoad(rels...)
	return q
}

// Without is [EntityQuery.NoLoad] taking relation names (dot paths
// included) rather than handles.
func (q *EntityQuery[T]) Without(names ...string) *EntityQuery[T] {
	q.fb.Without(names...)
	return q
}

// checkStrict runs the strict-loading check against T. The fast-scan
// and cache paths never reach FindBuilder.All, so the check has to be
// stated here too or it would apply to some queries and not others.
//
// The deferred relation-path error is surfaced here for the same
// reason: a name no relation on the table answers to — in a With, or in
// a WhereHas, where dropping the predicate would silently widen the
// result — must not be swallowed by whichever path happens to run.
func (q *EntityQuery[T]) checkStrict() error {
	if q.fb.relErr != nil {
		return q.fb.relErr
	}
	return q.fb.checkStrictLoading(reflect.TypeOf((*T)(nil)).Elem())
}

// With eager-loads the named relations (see FindBuilder.With).
func (q *EntityQuery[T]) With(names ...string) *EntityQuery[T] {
	q.fb.With(names...)
	return q
}

// WithRel eager-loads a relation with per-edge configuration.
func (q *EntityQuery[T]) WithRel(name string, fn func(*RelConfig)) *EntityQuery[T] {
	q.fb.WithRel(name, fn)
	return q
}

// Load eager-loads relations given as handles — see [FindBuilder.Load]
// for why both this and the string-taking With exist.
func (q *EntityQuery[T]) Load(rels ...*Relation) *EntityQuery[T] {
	q.fb.Load(rels...)
	return q
}

// LoadRel eager-loads a relation by handle with per-edge
// configuration.
func (q *EntityQuery[T]) LoadRel(rel *Relation, fn func(*RelConfig)) *EntityQuery[T] {
	q.fb.LoadRel(rel, fn)
	return q
}

// Unscoped opts out of every global filter registered on the table —
// the blunt instrument; see [SelectBuilder.Unscoped]. The tenant guard
// [Entity.ScopeByTenant] installs is deliberately out of its reach: it
// is built from the ctx, not from the table, and losing customer
// isolation as a side effect of asking for soft-deleted rows is the
// accident this API exists to prevent. Drop it by naming it —
// IgnoreFilters(pg.FilterTenant).
func (q *EntityQuery[T]) Unscoped() *EntityQuery[T] {
	q.fb.UnscopedDefaults()
	return q
}

// IgnoreFilters bypasses the named global filters and leaves every
// other one standing:
//
//	// this tenant's rows, deleted ones included
//	Posts.Query(db).IgnoreFilters(pg.FilterSoftDelete).All(ctx)
//
// Beyond the table's own filters ([Table.AddFilter]) it also accepts
// [FilterTenant], which drops the isolation predicate
// [Entity.ScopeByTenant] injects — a cross-tenant admin report is a
// real need, and one that should read as one at the call site rather
// than fall out of an unrelated Unscoped.
func (q *EntityQuery[T]) IgnoreFilters(names ...string) *EntityQuery[T] {
	q.fb.IgnoreFilters(names...)
	return q
}

// All executes the query and returns the matching rows as a typed
// slice. Uses the fast-scan path (zero reflection) when available
// and no eager-loaded relations are queued. When the entity has a
// cache attached and the query has no eager-loaded relations, the
// result is cached under sha256(SQL+args) with the cache's TTL.
func (q *EntityQuery[T]) All(ctx context.Context) ([]T, error) {
	if err := q.checkStrict(); err != nil {
		return nil, err
	}
	ctx, cancel := q.e.budgetCtx(ctx)
	defer cancel()
	if q.e.budget.MaxRows > 0 {
		// Apply the row-cap LIMIT before rendering. Honour the
		// user's tighter Limit by leaving it alone.
		applyBudgetLimit(q.fb.Select(), q.e.budget.MaxRows)
	}
	if q.e.budget.MaxArgs > 0 {
		_, args, err := q.fb.Select().ToSQLCtx(ctx)
		if err != nil {
			return nil, err
		}
		if err := q.e.checkArgs(args); err != nil {
			return nil, err
		}
	}
	if q.cacheable() {
		return q.allCached(ctx)
	}
	if q.e.fastScan != nil && !q.fb.HasEagerLoads() {
		var out []T
		err := q.e.scanAllFast(ctx, q.fb.Select(), &out)
		return out, err
	}
	var out []T
	err := q.fb.All(ctx, &out)
	return out, err
}

// One executes the query and returns the first matching row. Returns
// ErrNoRows if the query produces no rows. Honours the entity cache
// the same way All does.
func (q *EntityQuery[T]) One(ctx context.Context) (T, error) {
	if err := q.checkStrict(); err != nil {
		return *new(T), err
	}
	ctx, cancel := q.e.budgetCtx(ctx)
	defer cancel()
	if q.cacheable() {
		return q.oneCached(ctx)
	}
	if q.e.fastScan != nil && !q.fb.HasEagerLoads() {
		var out T
		err := q.e.scanOneFast(ctx, q.fb.Select(), &out)
		return out, err
	}
	var out T
	err := q.fb.One(ctx, &out)
	return out, err
}

// cacheable reports whether this query can be served from cache —
// the entity must have a cache, and the query must not pull in
// eager-loaded relations (those need the reflection-populated slice
// for stitching).
func (q *EntityQuery[T]) cacheable() bool {
	return q.e.cache != nil && !q.fb.HasEagerLoads()
}

func (q *EntityQuery[T]) allCached(ctx context.Context) ([]T, error) {
	// The RESOLVED statement, because that is the one the server sees:
	// the tenant axis and the authorisation guard arrive as context
	// filters, so a key taken from ToSQL is the same key for every
	// tenant — one customer's rows answered from another's entry.
	sql, args, err := q.fb.Select().ToSQLCtx(ctx)
	if err != nil {
		return nil, err
	}
	key, ok, err := q.cacheKey(ctx, sql, args)
	if err != nil {
		return nil, err
	}
	if !ok {
		// The scan fills rs through the pointer, so it has to finish
		// before rs is read. Go orders the calls in a return
		// statement but leaves the plain operand beside them
		// unordered, so `return rs, scan(&rs)` reads a slice header
		// the compiler is free to have copied first — today it does
		// not, and nothing would say so if that changed.
		var rs []T
		var err error
		if q.e.fastScan != nil {
			err = q.e.scanAllFast(ctx, q.fb.Select(), &rs)
		} else {
			err = q.fb.All(ctx, &rs)
		}
		return rs, err
	}
	var out []T
	if hit, err := q.e.cache.readPK(ctx, key, &out); err == nil && hit {
		return out, nil
	}
	v, err := q.e.cache.sf.do(key, func() (any, error) {
		var hits []T
		if hit, err := q.e.cache.readPK(ctx, key, &hits); err == nil && hit {
			return hits, nil
		}
		var rs []T
		var rerr error
		if q.e.fastScan != nil {
			rerr = q.e.scanAllFast(ctx, q.fb.Select(), &rs)
		} else {
			rerr = q.fb.All(ctx, &rs)
		}
		if rerr != nil {
			return rs, rerr
		}
		_ = q.e.cache.writeKey(ctx, key, rs)
		return rs, nil
	})
	if err != nil {
		return out, err
	}
	return v.([]T), nil
}

func (q *EntityQuery[T]) oneCached(ctx context.Context) (T, error) {
	sql, args, err := q.fb.Select().ToSQLCtx(ctx)
	if err != nil {
		return *new(T), err
	}
	base, ok, err := q.cacheKey(ctx, sql, args)
	if err != nil {
		return *new(T), err
	}
	if !ok {
		// Sequenced for the reason [EntityQuery.allCached] gives: the
		// scan writes through the pointer, so it must happen before
		// the value beside it is read.
		var t T
		var err error
		if q.e.fastScan != nil {
			err = q.e.scanOneFast(ctx, q.fb.Select(), &t)
		} else {
			err = q.fb.One(ctx, &t)
		}
		return t, err
	}
	key := base + ":one"
	var out T
	if hit, err := q.e.cache.readPK(ctx, key, &out); err == nil && hit {
		return out, nil
	}
	v, err := q.e.cache.sf.do(key, func() (any, error) {
		var t T
		if hit, err := q.e.cache.readPK(ctx, key, &t); err == nil && hit {
			return t, nil
		}
		var rerr error
		if q.e.fastScan != nil {
			rerr = q.e.scanOneFast(ctx, q.fb.Select(), &t)
		} else {
			rerr = q.fb.One(ctx, &t)
		}
		if rerr != nil {
			return t, rerr
		}
		_ = q.e.cache.writeKey(ctx, key, t)
		return t, nil
	})
	if err != nil {
		return out, err
	}
	return v.(T), nil
}

// DependsOn declares the topics whose invalidation must evict this
// query's cached result.
//
// Without it a cached query expires on its TTL and nothing else,
// which is what [EntityCache] has always done and is often the right
// trade. With it the entry is also dropped the moment a write touches
// one of the topics — see pg/topics.go for how to pick them, and for
// the one rule that keeps it safe: a filtered query declares
// [UnscopedTopic] plus its [ValueTopic]s, and an unfiltered one
// declares [TableTopic].
//
//	Orders.Query().
//	    Where(pg.Eq(OrderCustomer, id)).
//	    DependsOn(
//	        pg.UnscopedTopic("orders"),
//	        pg.ValueTopic("orders", "customer_id", id),
//	    ).
//	    All(ctx)
//
// It has no effect unless the entity has both a cache
// ([Entity.WithCache]) and an index ([Entity.WithTopics]).
func (q *EntityQuery[T]) DependsOn(topics ...Topic) *EntityQuery[T] {
	q.deps = append(q.deps, topics...)
	return q
}

// cacheKey builds the key for a cached query, and reports whether the
// query may be served from cache at all.
//
// ok is false when the query declared topics and their generations
// could not be read. Serving from a key whose freshness cannot be
// established is the one outcome that is worse than not caching, so
// the read falls through to the database instead.
func (q *EntityQuery[T]) cacheKey(ctx context.Context, sql string, args []any) (key string, ok bool, err error) {
	base := queryKey(q.e.table.Name(), sql, args)
	if len(q.deps) == 0 || q.e.topics == nil {
		return base, true, nil
	}
	stamp, err := q.e.topics.Stamp(ctx, q.deps...)
	if err != nil {
		return "", false, nil
	}
	return base + ":" + stamp, true, nil
}

// WithTopics attaches a [TopicIndex] so queries on this entity can
// declare dependencies with [EntityQuery.DependsOn] and writes
// announce what they touched.
//
// columns names the columns a write reports value topics for: the
// foreign keys, the tenant id, the columns queries are scoped by.
// Naming a column that no query scopes by costs one wasted
// invalidation per write; omitting one that a query does scope by
// leaves that query's entry alive until its TTL, which is the failure
// this is meant to prevent — so err towards naming more.
//
// Every write through the entity (Create, Update, Save, Delete) then
// invalidates [TableTopic] plus the value topics of the named
// columns, on both sides of the change. A statement that bypasses the
// entity layer announces nothing, and owes the cache a
// [TopicIndex.InvalidateTable].
func (e *Entity[T]) WithTopics(idx *TopicIndex, columns ...string) *Entity[T] {
	e.topics = idx
	e.topicCols = append([]string(nil), columns...)
	return e
}

// invalidateTopics announces a row change to the entity's topic
// index. before and after may each be nil (an insert has no before,
// a delete no after).
//
// Failures are swallowed the way the primary-key invalidation above
// swallows them: a cache that could not be told about a write serves
// stale rows until their TTL, and turning that into a failed write
// would take the application down for a cache outage.
func (e *Entity[T]) invalidateTopics(ctx context.Context, before, after map[string]any) {
	if e.topics == nil {
		return
	}
	_ = e.topics.InvalidateRow(ctx, e.table.Name(), before, after, e.topicCols...)
}

// topicRow renders the entity's topic columns out of a value, for the
// invalidation announcement. Columns the struct does not map are
// absent rather than nil — see [TopicIndex.InvalidateRow] for why the
// difference matters.
func (e *Entity[T]) topicRow(v *T) map[string]any {
	if e.topics == nil || v == nil || len(e.topicCols) == 0 {
		return nil
	}
	row := make(map[string]any, len(e.topicCols))
	for _, name := range e.topicCols {
		for _, cf := range e.colFields {
			if cf.col.Name() != name {
				continue
			}
			rv := reflect.Indirect(reflect.ValueOf(v))
			if rv.Kind() == reflect.Struct {
				row[name] = rv.FieldByIndex(cf.field).Interface()
			}
			break
		}
	}
	return row
}

// invalidateTopicsConservatively announces a change to the entity's
// table that cannot name the values it affected.
//
// Update, Save, Delete and Patch all land here, and the reason is the
// same for each: drops does not read a row before writing it, so it
// knows what the row became and not what it was. An update that moves
// an order from customer 7 to customer 9 changes the answer to both
// "orders of 7" and "orders of 9", and an invalidation built from the
// new value alone would leave customer 7's cached list holding a row
// that has left it. Reading the old row first would make every write
// two round trips to buy precision most callers do not need.
//
// So these writes reach every query on the table, which is correct
// and blunt. Two ways to get the precision back when it matters:
//
//   - Call [TopicIndex.InvalidateRow] directly with the before-image
//     you already have.
//   - Drive invalidation from the change stream instead. A logical
//     replication consumer is handed both images by the server (see
//     [ReplicaIdentityFull]), so it can be exact without any extra
//     read — which is how InstantDB does it, and the reason its
//     invalidation is precise where a write-path hook cannot be.
func (e *Entity[T]) invalidateTopicsConservatively(ctx context.Context) {
	if e.topics == nil {
		return
	}
	_ = e.topics.InvalidateTable(ctx, e.table.Name())
}
