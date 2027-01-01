package duckdb

import (
	"context"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/engine"
)

// Cached answers this SELECT from c, and fills c with what it read:
//
//	results := engine.NewResultCache(redis, time.Minute)
//	err := db.Select().From(Orders).Where(OrderCustomer.Eq(id)).
//	    Cached(results,
//	        engine.UnscopedTopic("orders"),
//	        engine.ValueTopic("orders", "customer_id", id)).
//	    Scan(ctx, &orders)
//
// topics say which writes make the result stale. Without any they are the
// tables the statement reads; with [engine.TTLOnly] it lives for the TTL. See [engine.ResultCache.Invalidate].
//
// It covers Scan and ScanOne. The key is made from the statement this request
// sends, its filters included, so two tenants never share an entry. What
// dest pointed at is replaced. A query in a transaction is not
// cached, and neither is any query when c is nil.
func (s *SelectBuilder) Cached(c *engine.ResultCache, topics ...engine.Topic) *SelectBuilder {
	s.results, s.topics = c, topics
	return s
}

// read runs one rendered statement and scans it into dest, through the
// cache when there is one.
func (s *SelectBuilder) read(ctx context.Context, sql string, args []any, dest any, scan func(drops.Rows, any) error) error {
	c := s.results
	if c != nil && (engine.InTransaction(s.db.drv)) {
		c = nil
	}
	st := engine.Statement{SQL: sql, Args: args, Topics: s.topics}
	if t, ok := s.from.(*Table); ok && t != nil {
		st.Table = t.Name()
	}
	return c.Query(ctx, st, dest, func(ctx context.Context, dest any) error {
		rows, err := s.db.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		return scan(rows, dest)
	})
}
