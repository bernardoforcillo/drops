package olap_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/bernardoforcillo/drops/olap"
)

func TestSharedBudget(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	left := olap.FromSlice([]order{{1, 4}, {2, 8}, {1, 6}})
	right := olap.FromSlice([]customer{{1, "IT"}, {2, "FR"}})
	join := olap.Join[order, customer, int, sale]{
		LeftKey:  func(o order) (int, bool) { return o.ID, true },
		RightKey: func(c customer) (int, bool) { return c.ID, true },
		Project:  func(o order, c *customer) sale { return sale{c.Country, o.Cents} },
	}
	plan := olap.Plan[sale, string, int64]{
		Key: func(s sale) string { return s.Country },
		Add: func(total *int64, s sale) error { *total += s.Cents; return nil },
	}
	src := join.Stream(left, right)
	want, report, err := plan.Analyze(ctx, src)
	if err != nil || len(want) != 2 || len(report.Operators) != 2 {
		t.Fatal(want, report, err)
	}
	build, agg := report.Operators[0], report.Operators[1]
	if build.InputRows != 5 || build.OutputRows != 3 || agg.InputRows != 3 || agg.OutputRows != 2 {
		t.Fatal(report)
	}
	limit := max(build.PeakMemoryBytes, agg.PeakMemoryBytes)
	if report.PeakMemoryBytes <= limit {
		t.Fatalf("expected overlapping operators: %+v", report)
	}
	plan.Budget = olap.Budget{MemoryBytes: limit}
	if got, stats, err := plan.Analyze(ctx, src); !errors.Is(err, olap.ErrMemoryBudget) || got != nil || stats.PeakMemoryBytes > limit {
		t.Fatal(got, stats, err)
	}
	plan.Budget.SpillDir = dir
	got, stats, err := plan.Analyze(ctx, src)
	if err != nil || !slices.Equal(got, want) || stats.PeakMemoryBytes > limit {
		t.Fatal(got, stats, err)
	}
	if !stats.Operators[0].Spilled || stats.Operators[0].BytesWritten == 0 || stats.Operators[0].BytesRead == 0 || stats.PeakDiskBytes == 0 {
		t.Fatal(stats)
	}
	assertClean(t, dir)
	plan.Budget.DiskBytes = stats.PeakDiskBytes - 1
	if got, err := plan.Run(ctx, src); !errors.Is(err, olap.ErrDiskBudget) || got != nil {
		t.Fatal(got, err)
	}
	assertClean(t, dir)
}
