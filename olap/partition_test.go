package olap_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/bernardoforcillo/drops/olap"
)

func TestPartitionedSpill(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	// Hot keys must keep the original order, even after the build index spills.
	right := make([]customer, 0, 6000)
	for i := 0; i < 3000; i++ {
		right = append(right, customer{ID: i + 1, Country: fmt.Sprint(i)}, customer{ID: 0, Country: fmt.Sprint(i)})
	}
	left := olap.FromSlice([]order{{ID: 0}, {ID: 99}, {ID: -1}, {ID: 0}})
	join := olap.Join[order, customer, int, string]{
		LeftKey:   func(row order) (int, bool) { return row.ID, true },
		RightKey:  func(row customer) (int, bool) { return row.ID, true },
		LeftOuter: true,
		Project: func(_ order, c *customer) string {
			if c == nil {
				return "missing"
			}
			return c.Country
		},
	}
	read := func() []string {
		var values []string
		if err := join.Stream(left, olap.FromSlice(right))(ctx, func(s string) error { values = append(values, s); return nil }); err != nil {
			t.Fatal(err)
		}
		return values
	}
	want := read()
	join.Budget = olap.Budget{MemoryBytes: 512, SpillDir: dir}
	if got := read(); !slices.Equal(got, want) {
		t.Fatal("partitioned join changed order or multiplicity")
	}
	assertClean(t, dir)
	stop := errors.New("stop")
	if err := join.Stream(left, olap.FromSlice(right))(ctx, func(string) error { return stop }); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	assertClean(t, dir)
}

func TestPartitionedGrowth(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	plan := olap.Plan[int, int, string]{
		Key:     func(v int) int { return v % 257 },
		Add:     func(state *string, v int) error { *state += fmt.Sprint(v); return nil },
		Compare: func(a, b olap.Group[int, string]) int { return cmp.Compare(len(b.Value), len(a.Value)) },
		Limit:   4,
	}
	values := make([]int, 2000)
	for i := range values {
		values[i] = i
	}
	src := olap.FromSlice(values)
	want, err := plan.Run(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	plan.Budget = olap.Budget{MemoryBytes: 1024, SpillDir: dir}
	got, stats, err := plan.Analyze(ctx, src)
	if err != nil || !slices.Equal(got, want) {
		t.Fatal(got, want, err)
	}
	if files := stats.Operators[0].SpillFiles; files < 1 || files > 32 {
		t.Fatalf("unexpected partition count %d", files)
	}
	if stats.PeakMemoryBytes > plan.Budget.MemoryBytes {
		t.Fatal(stats)
	}
	assertClean(t, dir)
}
