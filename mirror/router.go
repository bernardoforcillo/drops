package mirror

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// TableRouter is a [Sink] that sends each change to the sink of its
// [Change.Table].
//
// One logical stream carries every table in its publication, and one
// slot per table costs one WAL decoder per table on the server. The
// router lets one [LogicalSource] and one [Pump] feed one sink per
// table:
//
//	src, _ := mirror.NewLogicalSource(stream, mirror.LogicalOptions{
//	    Tables: map[string]string{"orders": "id", "lines": "id"},
//	})
//	router, _ := mirror.NewTableRouter(map[string]mirror.Sink{
//	    "orders": ordersSink,
//	    "lines":  linesSink,
//	})
//	pump, _ := mirror.NewPump(src, router)
//
// The route names are the [LogicalOptions.Tables] keys, exactly as
// written there. A reseed builds changes without a table, so point a
// [Reseeder] at the table's own sink rather than at the router.
//
// A change for a table with no route is an error, not a drop: the
// source was told to mirror that table, so losing its changes would
// leave a copy that is silently wrong.
//
// Apply splits a batch by table and keeps source order within each
// table. The sinks run one after another. When one fails the whole
// batch is retried, so sinks that already took their part see it
// again; that is the at-least-once contract every [Sink] already
// meets.
type TableRouter struct {
	routes map[string]Sink
	order  []string
}

// NewTableRouter returns a router over routes, keyed by table name.
func NewTableRouter(routes map[string]Sink) (*TableRouter, error) {
	if len(routes) == 0 {
		return nil, errors.New("drops/mirror: NewTableRouter needs at least one route")
	}
	r := &TableRouter{routes: make(map[string]Sink, len(routes))}
	for table, sink := range routes {
		if table == "" {
			return nil, errors.New("drops/mirror: NewTableRouter: empty table name")
		}
		if sink == nil {
			return nil, fmt.Errorf("drops/mirror: NewTableRouter: table %q has a nil sink", table)
		}
		r.routes[table] = sink
		r.order = append(r.order, table)
	}
	sort.Strings(r.order)
	return r, nil
}

// Name implements [Sink].
func (r *TableRouter) Name() string {
	names := make([]string, len(r.order))
	for i, t := range r.order {
		names[i] = t + "=" + r.routes[t].Name()
	}
	return "router(" + strings.Join(names, ",") + ")"
}

// VersionAware reports whether every routed sink is a
// [VersionAwareSink]. The router itself compares nothing.
func (r *TableRouter) VersionAware() bool {
	for _, s := range r.routes {
		if !sinkHonoursVersion(s) {
			return false
		}
	}
	return true
}

// Apply implements [Sink].
func (r *TableRouter) Apply(ctx context.Context, changes []Change) error {
	if len(changes) == 0 {
		return nil
	}
	parts := make(map[string][]Change, len(r.routes))
	var seen []string
	for _, ch := range changes {
		if _, ok := r.routes[ch.Table]; !ok {
			if ch.Table == "" {
				return fmt.Errorf("drops/mirror: %s: change for key %q names no table", r.Name(), ch.Key)
			}
			return fmt.Errorf("drops/mirror: %s: no route for table %q", r.Name(), ch.Table)
		}
		if _, ok := parts[ch.Table]; !ok {
			seen = append(seen, ch.Table)
		}
		parts[ch.Table] = append(parts[ch.Table], ch)
	}
	for _, table := range seen {
		sink := r.routes[table]
		if err := sink.Apply(ctx, parts[table]); err != nil {
			return fmt.Errorf("drops/mirror: %s: table %q: %w", r.Name(), table, err)
		}
	}
	return nil
}
