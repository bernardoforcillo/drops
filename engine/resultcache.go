package engine

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"time"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/cache"
)

// ResultCache answers queries from a [cache.Cache]. It is the one
// implementation behind every dialect's entity cache and behind
// SelectBuilder.Cached, and it knows nothing about SQL beyond the text
// and the arguments it makes a key from.
//
// Concurrent misses on one key run one query. The rows a caller gets are
// always its own copy.
//
// A backend that fails is skipped: the query runs, and no error is
// reported. A nil *ResultCache caches nothing, so caching can be turned
// off where the cache is built rather than at every query.
type ResultCache struct {
	backend cache.Cache
	ttl     time.Duration
	prefix  string
	topics  *TopicIndex

	mu    sync.Mutex
	calls map[string]*call
}

// NewResultCache caches results in backend for ttl. A zero ttl never
// expires, which is only right for queries that declare topics. A nil
// backend returns a nil cache, which caches nothing.
func NewResultCache(backend cache.Cache, ttl time.Duration) *ResultCache {
	if backend == nil {
		return nil
	}
	return &ResultCache{backend: backend, ttl: ttl, topics: NewTopicIndex(backend, 0), calls: map[string]*call{}}
}

// Namespace returns a cache over the same backend whose keys do not meet
// c's. A key holds the statement and not the database it ran on, so two
// databases sharing a backend need a namespace each. Topics are shared:
// an invalidation reaches every namespace.
func (c *ResultCache) Namespace(name string) *ResultCache {
	if c == nil {
		return nil
	}
	out := NewResultCache(c.backend, c.ttl)
	out.prefix = c.prefix + name + "/"
	out.topics = c.topics
	return out
}

// Invalidate makes every result that declared one of topics unreachable.
// Call it after a write commits.
func (c *ResultCache) Invalidate(ctx context.Context, topics ...Topic) error {
	if c == nil {
		return nil
	}
	return c.topics.Invalidate(ctx, topics...)
}

// InvalidateTable makes every result that depends on table unreachable,
// however it was scoped. See [TopicIndex.InvalidateTable].
func (c *ResultCache) InvalidateTable(ctx context.Context, table string) error {
	if c == nil {
		return nil
	}
	return c.topics.InvalidateTable(ctx, table)
}

// Statement is a query as the server will see it: request filters
// resolved, arguments bound. A key made from anything less would be one
// key for every tenant.
type Statement struct {
	Table string // names the key; may be empty
	SQL   string
	Args  []any

	// Topics are what the result depends on. Without any, the result
	// lives until the cache's TTL.
	Topics []Topic
	// Index keeps the generations of Topics; nil is the cache's own.
	Index *TopicIndex
}

// Query fills dest with st's result, from the cache or by calling read.
// dest is a pointer, and what it pointed at is replaced.
//
// read is called directly, and nothing is cached, when st has an
// argument no stable key can be made from or its topics cannot be read.
func (c *ResultCache) Query(ctx context.Context, st Statement, dest any, read func(ctx context.Context, dest any) error) error {
	t := reflect.TypeOf(dest)
	if c == nil || t == nil || t.Kind() != reflect.Pointer {
		return read(ctx, dest)
	}
	key, ok := ResultKey(st.Table, st.SQL, st.Args)
	if !ok {
		return read(ctx, dest)
	}
	key += ":" + shapeOf(t.Elem()).id[:16]
	if len(st.Topics) > 0 {
		index := st.Index
		if index == nil {
			index = c.topics
		}
		stamp, err := index.Stamp(ctx, st.Topics...)
		if err != nil {
			// Serving from a key whose freshness cannot be
			// established is worse than not caching.
			return read(ctx, dest)
		}
		key += ":" + stamp
	}
	return c.Load(ctx, key, dest, read)
}

// call is one read in progress, shared by everyone who asked for its key
// meanwhile.
type call struct {
	done chan struct{}
	typ  reflect.Type

	// Written by the leader before done is closed.
	data   []byte
	err    error
	solved bool // false when the leader gave up and a waiter should try
	lone   bool // the value cannot be encoded, so there is nothing to share

	// stale is set, under the cache's mutex, when the key was written
	// or deleted while the read was running: what it read may be older.
	stale bool
}

// Load is [ResultCache.Query] for a key the caller chose.
func (c *ResultCache) Load(ctx context.Context, key string, dest any, read func(ctx context.Context, dest any) error) error {
	dv := reflect.ValueOf(dest)
	if c == nil || dv.Kind() != reflect.Pointer || dv.IsNil() {
		return read(ctx, dest)
	}
	t := dv.Type().Elem()
	key = backendKey(c.prefix + key)
	for {
		c.mu.Lock()
		running := c.calls[key]
		if running == nil {
			running = &call{done: make(chan struct{}), typ: t}
			c.calls[key] = running
			c.mu.Unlock()
			return c.lead(ctx, key, running, dv.Elem(), read)
		}
		c.mu.Unlock()
		if running.typ != t {
			return read(ctx, dest)
		}
		select {
		case <-running.done:
		case <-ctx.Done():
			return ctx.Err()
		}
		switch {
		case running.lone:
			return read(ctx, dest)
		case !running.solved:
			continue
		case running.err != nil:
			return running.err
		}
		return decodeResult(running.data, dv.Elem())
	}
}

func (c *ResultCache) lead(ctx context.Context, key string, run *call, dest reflect.Value, read func(context.Context, any) error) error {
	// Deferred so that a panicking read releases those waiting on it.
	defer func() {
		c.mu.Lock()
		if c.calls[key] == run {
			delete(c.calls, key)
		}
		c.mu.Unlock()
		close(run.done)
	}()

	data, err := c.backend.Get(ctx, key)
	if err == nil && decodeResult(data, dest) == nil {
		run.data, run.solved = data, true
		return nil
	}
	reachable := err == nil || errors.Is(err, cache.ErrNotFound)

	fresh := reflect.New(run.typ)
	if err := read(ctx, fresh.Interface()); err != nil {
		// The leader's own deadline says nothing about the others.
		run.err, run.solved = err, ctx.Err() == nil
		return err
	}
	dest.Set(fresh.Elem())
	data, err = encodeResult(fresh.Elem())
	if err != nil {
		run.lone = true
		return nil
	}
	run.data, run.solved = data, true
	if !reachable || c.isStale(run) {
		return nil
	}
	_ = c.backend.Set(ctx, key, data, c.ttl)
	if c.isStale(run) {
		// Written between the check and the Set.
		_, _ = c.backend.Delete(ctx, key)
	}
	return nil
}

func (c *ResultCache) isStale(run *call) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return run.stale
}

// forget detaches the reads in progress for keys: a later caller starts
// its own, and what they read is not stored.
func (c *ResultCache) forget(keys []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range keys {
		if run := c.calls[k]; run != nil {
			run.stale = true
			delete(c.calls, k)
		}
	}
}

// Store puts v, a pointer to a value, under key. A value that cannot be
// stored removes the entry instead of leaving the old one.
func (c *ResultCache) Store(ctx context.Context, key string, v any) {
	if c == nil {
		return
	}
	data, err := encodeResult(reflect.ValueOf(v).Elem())
	if err != nil {
		c.Delete(ctx, key)
		return
	}
	key = backendKey(c.prefix + key)
	c.forget([]string{key})
	if c.backend.Set(ctx, key, data, c.ttl) != nil {
		// Too large for the backend, or it is out of memory. Either way
		// the old entry may still be there.
		_, _ = c.backend.Delete(ctx, key)
	}
}

// Delete removes keys. Like every write to the cache it is best effort:
// an entry that could not be removed lives until its TTL.
func (c *ResultCache) Delete(ctx context.Context, keys ...string) {
	if c == nil || len(keys) == 0 {
		return
	}
	full := make([]string, len(keys))
	for i, k := range keys {
		full[i] = backendKey(c.prefix + k)
	}
	c.forget(full)
	_, _ = c.backend.Delete(ctx, full...)
}

// InTransaction reports whether drv is a transaction. Queries on one
// must not go through a cache: they see rows nobody else may see yet,
// and have to see the transaction's own writes.
func InTransaction(drv drops.Driver) bool {
	_, ok := drv.(drops.Tx)
	return ok
}

// AfterCommit holds the invalidations of a transaction. An entry removed
// while the transaction is open can be filled again, with the old row,
// by a reader that does not see the change yet; removing it once more
// after the commit is what makes it stay gone.
type AfterCommit struct {
	mu  sync.Mutex
	fns []func(context.Context)
}

// Add queues fn.
func (a *AfterCommit) Add(fn func(context.Context)) {
	a.mu.Lock()
	a.fns = append(a.fns, fn)
	a.mu.Unlock()
}

// Run calls what was queued. ctx may already be cancelled: the commit
// happened, so the invalidations have to as well.
func (a *AfterCommit) Run(ctx context.Context) {
	a.mu.Lock()
	fns := a.fns
	a.fns = nil
	a.mu.Unlock()
	if len(fns) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	for _, fn := range fns {
		fn(ctx)
	}
}
