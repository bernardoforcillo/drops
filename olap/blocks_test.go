package olap_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/bernardoforcillo/drops/olap"
)

func TestBlockAggregate(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	rows := make([]int, 4000)
	for i := range rows {
		rows[i] = i
	}
	calls := 0
	plan := olap.Plan[int, int, string]{
		BlockSpill: true,
		Key:        func(i int) int { return i % 1000 },
		Add: func(state *string, i int) error {
			calls++
			*state += fmt.Sprint(i)
			return nil
		},
		Limit: 3,
	}
	src := olap.FromSlice(rows)
	want, err := plan.Run(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	calls = 0
	plan.Budget = olap.Budget{MemoryBytes: 1800, SpillDir: dir}
	got, stats, err := plan.Analyze(ctx, src)
	if err != nil || !slices.Equal(got, want) || calls != len(rows) {
		t.Fatal(got, want, err, calls)
	}
	if stats.PeakMemoryBytes > 1800 || stats.Operators[0].SpillFiles > 32 || stats.Operators[0].ReadOps == 0 {
		t.Fatal(stats)
	}
	assertClean(t, dir)
	plan.MaxGroups = 999
	if got, err := plan.Run(ctx, src); !errors.Is(err, olap.ErrGroupLimit) || got != nil {
		t.Fatal(got, err)
	}
	assertClean(t, dir)
}

func TestBlockJoin(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	left := olap.FromSlice([]order{{ID: 1}, {ID: 99}, {ID: -1}, {ID: 2}, {ID: 2}})
	rows := make([]customer, 2000)
	for i := range rows {
		rows[i] = customer{ID: i % 3, Country: fmt.Sprint(i)}
	}
	right := olap.FromSlice(rows)
	join := olap.Join[order, customer, int, string]{
		Unordered: true, LeftOuter: true,
		LeftKey:  func(o order) (int, bool) { return o.ID, o.ID >= 0 },
		RightKey: func(c customer) (int, bool) { return c.ID, c.ID != 0 },
		Project: func(o order, c *customer) string {
			if c == nil {
				return fmt.Sprint(o.ID, " missing")
			}
			return c.Country
		},
	}
	run := func() []string {
		var got []string
		if err := join.Stream(left, right)(ctx, func(s string) error { got = append(got, s); return nil }); err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		return got
	}
	want := run()
	join.Budget = olap.Budget{MemoryBytes: 512, SpillDir: dir}
	if got := run(); !slices.Equal(got, want) {
		t.Fatal("block join changed the result multiset")
	}
	assertClean(t, dir)
	stop := errors.New("stop")
	if err := join.Stream(left, right)(ctx, func(string) error { return stop }); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	assertClean(t, dir)
	join.Budget.DiskBytes = 100
	if err := join.Stream(left, right)(ctx, func(string) error { return nil }); !errors.Is(err, olap.ErrDiskBudget) {
		t.Fatal(err)
	}
	assertClean(t, dir)
}
