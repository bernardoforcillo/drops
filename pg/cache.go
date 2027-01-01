package pg

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/cache"
	"github.com/bernardoforcillo/drops/engine"
)

// EntityCache is the cache behind (*Entity[T]).WithCache. The reading,
// storing and key building are [engine.ResultCache]'s, the same on every
// dialect; this file says what an entity keeps in it and when a write
// takes it out.
//
// Cache key conventions:
//
//	drops:<table>:pk:<id>          — Get by primary key
//	drops:<table>:q:<sql-hash>...  — query results
//
// Primary-key entries are invalidated by every write that addresses a
// row by key. Query entries live for the TTL, or until a write touches a
// table they read or a topic they declared: see [EntityQuery.DependsOn].
//
// The two namespaces are not equally safe to fill, and the difference
// is the tenant. A query entry is keyed by the statement the ctx
// resolved to, so the tenant and the subject are hashed into it and two
// tenants asking one question get two entries. A primary-key entry has
// room for the id and nothing else. So an entity whose rows are scoped
// — by a tenant axis, an authorisation guard, or a context filter on
// its table — never writes a PK entry and never reads one; it keeps the
// query cache and loses the PK cache. See (*Entity).hasRowScope for
// what goes wrong when a scoped row reaches that namespace.
//
// Inside a transaction nothing is read from the cache or put in it. A
// write there removes its entries at once, and again after [DB.InTx]
// commits. With [DB.Begin] only the first happens.
type EntityCache = engine.ResultCache

// WithCache attaches c to the entity. ttl=0 means "no expiry" — the
// entries live until evicted by the backend (memory LRU) or until
// the cache backend's own policy kicks in. A non-zero ttl is
// recommended for query-result caching. A nil c attaches nothing.
func (e *Entity[T]) WithCache(c cache.Cache, ttl time.Duration) *Entity[T] {
	e.cache = engine.NewResultCache(c, ttl)
	if c != nil && e.topics == nil {
		e.topics = engine.NewTopicIndex(c, 0)
	}
	return e
}

// Cache returns the cache [Entity.WithCache] made, nil without one. Its
// Observe and Stats say what the cache does.
func (e *Entity[T]) Cache() *EntityCache { return e.cache }

// HasCache reports whether a cache is wired up.
func (e *Entity[T]) HasCache() bool { return e.cache != nil }

// cacheFor returns the cache a read on db may use, nil in a transaction.
func (e *Entity[T]) cacheFor(db *DB) *EntityCache {
	if e.cache == nil || engine.InTransaction(db.drv) {
		return nil
	}
	return e.cache
}

// pkKey builds the cache key for a primary-key lookup, the values of a
// composite key joined with the unit separator.
func (e *Entity[T]) pkKey(values []any) string {
	var sb strings.Builder
	sb.WriteString("drops:")
	sb.WriteString(e.table.Name())
	sb.WriteString(":pk:")
	for i, v := range values {
		if i > 0 {
			sb.WriteByte(0x1f) // unit separator
		}
		fmt.Fprintf(&sb, "%v", v)
	}
	return sb.String()
}

// invalidate runs fn now and, in a transaction, again once it commits.
// See [engine.AfterCommit] for why once is not enough.
func (db *DB) invalidate(ctx context.Context, fn func(context.Context)) {
	fn(ctx)
	if db.afterCommit != nil {
		db.afterCommit.Add(fn)
	}
}

// refreshPK reconciles the PK namespace with a row this entity has
// just written. An unscoped entity stores the row, so the next Get by
// that id hits; a scoped entity deletes whatever is under the key, and
// so does a write in a transaction, whose row is not committed yet.
//
// The deletion is the half that is easy to leave out. Refusing to write
// keeps this entity from *adding* a scoped row to a namespace with no
// room for the scope. It says nothing about an entry that is already
// there — left by a build from before the table was scoped, or by a
// sibling entity over the same table that is not — which would then
// answer with old values for as long as the backend keeps it. So: gate
// what goes in, never what comes out.
func (e *Entity[T]) refreshPK(db *DB, ctx context.Context, values []any, row *T) {
	c := e.cacheFor(db)
	if c == nil || e.hasRowScope() {
		e.invalidatePK(db, ctx, values)
		return
	}
	c.Store(ctx, e.table.Name(), e.pkKey(values), row)
}

// invalidatePK deletes the PK entries of the rows with these keys. Safe
// to call when no cache is attached (no-op).
//
// It is not gated on (*Entity).hasRowScope. A scoped entity is not
// supposed to have an entry under that key at all, and deleting one that
// is not there costs a round trip and cannot leak anything; deleting one
// that *is* there — left by an older build, or by a sibling entity over
// the same table that is not scoped — is exactly what should happen.
// Gates belong on the paths that put rows in, never on the path that
// takes them out.
func (e *Entity[T]) invalidatePK(db *DB, ctx context.Context, keys ...[]any) {
	if e.cache == nil || len(keys) == 0 {
		return
	}
	names := make([]string, len(keys))
	for i, k := range keys {
		names[i] = e.pkKey(k)
	}
	db.invalidate(ctx, func(ctx context.Context) { e.cache.Delete(ctx, e.table.Name(), names...) })
}

// invalidateRows is for a bulk write that may have changed rows.
func (e *Entity[T]) invalidateRows(db *DB, ctx context.Context, rows []T) {
	if e.cache != nil {
		keys := make([][]any, len(rows))
		for i := range rows {
			keys[i] = e.pkValuesOf(&rows[i])
		}
		e.invalidatePK(db, ctx, keys...)
	}
	e.invalidateTopicsConservatively(db, ctx)
}

// Topic names data a cached query read or a write touched. See
// [engine.Topic].
type Topic = engine.Topic

// TopicIndex keeps the generation of every topic. See
// [engine.TopicIndex].
type TopicIndex = engine.TopicIndex

// TableTopic returns the topic every change to table touches.
func TableTopic(table string) Topic { return engine.TableTopic(table) }

// UnscopedTopic returns the topic touched only by a change to table that
// cannot name the values it affected.
func UnscopedTopic(table string) Topic { return engine.UnscopedTopic(table) }

// ValueTopic returns the topic for the rows of table where column equals
// value.
func ValueTopic(table, column string, value any) Topic {
	return engine.ValueTopic(table, column, value)
}

// TTLOnly declares that no write makes a query's result stale. See
// [engine.TTLOnly].
func TTLOnly() Topic { return engine.TTLOnly() }

// NewTopicIndex returns an index over backend. ttl has to outlive the
// query entries that depend on it; 0 means no expiry.
func NewTopicIndex(backend cache.Cache, ttl time.Duration) *TopicIndex {
	return engine.NewTopicIndex(backend, ttl)
}

// DependsOn declares the topics whose invalidation must evict this
// query's cached result.
//
// Without it a query depends on every table it reads, and any write to
// one of them drops its entry. Declaring topics narrows that: an entry
// outlives the writes that cannot have changed it. [TTLOnly] drops the
// dependency altogether. See [engine.Topic] for how to pick them, and for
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
// It has no effect unless the entity has a cache ([Entity.WithCache]), and
// a [ValueTopic] needs its column named in [Entity.WithTopics].
func (q *EntityQuery[T]) DependsOn(topics ...Topic) *EntityQuery[T] {
	q.deps = append(q.deps, topics...)
	return q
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
// Every write through the entity then invalidates what it may have
// changed: a Create names the values of the new row, and the others
// reach the whole table. A statement that bypasses the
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
func (e *Entity[T]) invalidateTopics(db *DB, ctx context.Context, before, after map[string]any) {
	if e.topics == nil {
		return
	}
	db.invalidate(ctx, func(ctx context.Context) {
		e.cache.Failed(ctx, e.table.Name(), e.topics.InvalidateRow(ctx, e.table.Name(), before, after, e.topicCols...))
	})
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
// Update, Save, Delete, Patch and the bulk writes all land here, and the reason is the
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
func (e *Entity[T]) invalidateTopicsConservatively(db *DB, ctx context.Context) {
	if e.topics == nil {
		return
	}
	db.invalidate(ctx, func(ctx context.Context) {
		e.cache.Failed(ctx, e.table.Name(), e.topics.InvalidateTable(ctx, e.table.Name()))
	})
}

// attachCache makes sel read through the entity's cache, or not at all
// inside a transaction. The topics a query declared count only when the
// entity has an index for writes to announce them on.
func (e *Entity[T]) attachCache(sel *SelectBuilder, deps []Topic) {
	sel.results, sel.topics, sel.topicIndex = e.cacheFor(sel.db), nil, nil
	if e.topics != nil {
		sel.topics, sel.topicIndex = deps, e.topics
	}
}

// Cached answers this SELECT from c, and fills c with what it read:
//
//	results := engine.NewResultCache(redis, time.Minute)
//	err := db.Select().From(Orders).Where(OrderCustomer.Eq(id)).
//	    Cached(results,
//	        engine.UnscopedTopic("orders"),
//	        engine.ValueTopic("orders", "customer_id", id)).
//	    All(ctx, &orders)
//
// topics say which writes make the result stale. Without any they are the
// tables the statement reads; with [engine.TTLOnly] it lives for the TTL. See [engine.ResultCache.Invalidate].
//
// It covers All, One and Count. The key is made from the statement this request
// sends, its filters included, so two tenants never share an entry. What
// dest pointed at is replaced. A query in a transaction, or one that locks rows, is not
// cached, and neither is any query when c is nil.
func (s *SelectBuilder) Cached(c *engine.ResultCache, topics ...engine.Topic) *SelectBuilder {
	s.results, s.topics = c, topics
	return s
}

// read runs one rendered statement and scans it into dest, through the
// cache when there is one.
func (s *SelectBuilder) read(ctx context.Context, sql string, args []any, dest any, scan func(drops.Rows, any) error) error {
	c := s.results
	if c != nil && (engine.InTransaction(s.db.drv) || s.forUpdate) {
		c = nil
	}
	st := engine.Statement{SQL: sql, Args: args, Topics: s.topics, Index: s.topicIndex}
	if s.from != nil {
		st.Table = s.from.Name()
	}
	return c.Query(ctx, st, dest, func(ctx context.Context, dest any) error {
		rows, err := s.db.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		return scan(rows, dest)
	})
}
