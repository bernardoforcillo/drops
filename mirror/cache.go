package mirror

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/bernardoforcillo/drops/engine"
)

// CacheSink invalidates cached SELECT results for tables changed in a batch.
// Use it with [LogicalSource] and a shared backend. It invalidates table and
// unscoped topics, including those used by scoped queries. It does not touch
// entries keyed only by a TTL or by an entity's primary key.
type CacheSink struct {
	results *engine.ResultCache
}

// NewCacheSink connects a pump to the result cache used by the readers.
// Readers in other processes must use the same backend and key prefix.
func NewCacheSink(results *engine.ResultCache) (*CacheSink, error) {
	if results == nil {
		return nil, errors.New("drops/mirror: NewCacheSink needs a result cache")
	}
	return &CacheSink{results: results}, nil
}

// Name implements [Sink].
func (s *CacheSink) Name() string { return "cache" }

// Apply invalidates each distinct table once. A qualified relation also
// touches its bare name because engine.TablesIn strips the schema.
// A failed invalidation must reach the pump before it acknowledges the WAL.
func (s *CacheSink) Apply(ctx context.Context, changes []Change) error {
	if s == nil || s.results == nil {
		return errors.New("drops/mirror: cache sink has no result cache")
	}
	seen := make(map[string]bool)
	var tables []string
	for _, ch := range changes {
		if ch.Table == "" {
			return errors.New("drops/mirror: cache sink needs a table for every change")
		}
		if seen[ch.Table] {
			continue
		}
		seen[ch.Table] = true
		tables = append(tables, ch.Table)
		if _, bare, qualified := strings.Cut(ch.Table, "."); qualified && bare != "" && !seen[bare] {
			seen[bare] = true
			tables = append(tables, bare)
		}
	}
	for _, table := range tables {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.results.InvalidateTable(ctx, table); err != nil {
			return fmt.Errorf("drops/mirror: invalidate table %q: %w", table, err)
		}
	}
	return nil
}
