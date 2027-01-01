package engine

import (
	"context"
	"sync"
)

// CacheOutcome says how the cache took part in a read.
type CacheOutcome uint8

const (
	// CacheHit: answered from the backend.
	CacheHit CacheOutcome = iota
	// CacheMiss: the query ran.
	CacheMiss
	// CacheShared: answered by a query another caller was running.
	CacheShared
	// CacheSkipped: the query ran and its result could not be cached.
	CacheSkipped
	// CacheFailed: the backend failed. In a read the query ran, and the
	// read has an outcome of its own besides; in an invalidation an entry
	// may be stale until its TTL.
	CacheFailed
)

func (o CacheOutcome) String() string {
	return [...]string{"hit", "miss", "shared", "skipped", "failed"}[o]
}

// CacheEvent is one thing a [ResultCache] did.
type CacheEvent struct {
	Table   string
	Outcome CacheOutcome
	// Reason says why, for CacheSkipped. On another outcome it is
	// [ReasonTopicsUnknown] or empty.
	Reason string
	Err    error // the backend's, for CacheFailed
}

const (
	ReasonArgument = "an argument has no stable key"
	ReasonEncoding = "the result does not survive encoding"
	ReasonBackend  = "the backend could not be read"
	// ReasonTopicsUnknown: the tables a query reads could not be told from
	// its text and it declared no topics, so no write makes it stale and
	// the result lives for the TTL.
	ReasonTopicsUnknown = "topics unknown, kept for the TTL"
)

// CacheCounts are the events of one table.
type CacheCounts struct {
	Hits, Misses, Shared, Skipped, Failed uint64
}

// observer is shared by a cache and its namespaces.
type observer struct {
	mu     sync.Mutex
	counts map[string]*CacheCounts
	fn     func(context.Context, CacheEvent)
}

// Observe calls fn for every event, on the goroutine of the query, and
// returns c. A panic in fn is dropped. It replaces an earlier fn, and
// covers c's namespaces.
func (c *ResultCache) Observe(fn func(ctx context.Context, e CacheEvent)) *ResultCache {
	if c != nil {
		c.obs.mu.Lock()
		c.obs.fn = fn
		c.obs.mu.Unlock()
	}
	return c
}

// Stats returns the counts since the cache was made, by table.
func (c *ResultCache) Stats() map[string]CacheCounts {
	out := map[string]CacheCounts{}
	if c == nil {
		return out
	}
	c.obs.mu.Lock()
	defer c.obs.mu.Unlock()
	for table, n := range c.obs.counts {
		out[table] = *n
	}
	return out
}

// Failed reports an error of the backend that the caller is not going to
// return. A nil err reports nothing.
func (c *ResultCache) Failed(ctx context.Context, table string, err error) {
	if c != nil && err != nil {
		c.emit(ctx, CacheEvent{Table: table, Outcome: CacheFailed, Err: err})
	}
}

func (c *ResultCache) emit(ctx context.Context, e CacheEvent) {
	o := c.obs
	o.mu.Lock()
	n := o.counts[e.Table]
	if n == nil {
		n = &CacheCounts{}
		o.counts[e.Table] = n
	}
	switch e.Outcome {
	case CacheHit:
		n.Hits++
	case CacheMiss:
		n.Misses++
	case CacheShared:
		n.Shared++
	case CacheSkipped:
		n.Skipped++
	case CacheFailed:
		n.Failed++
	}
	fn := o.fn
	o.mu.Unlock()
	if fn != nil {
		defer func() { _ = recover() }()
		fn(ctx, e)
	}
}
