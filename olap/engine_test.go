package olap_test

import (
	"cmp"
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/bernardoforcillo/drops/olap"
)

type order struct {
	ID    int
	Cents int64
}
type customer struct {
	ID      int
	Country string
}
type sale struct {
	Country string
	Cents   int64
}

func TestJoinAndAggregate(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	orders := olap.FromSlice([]order{{1, 4}, {2, 10}, {1, 6}, {3, 8}, {4, 7}, {5, 1}, {0, 100}, {99, 100}})
	customers := olap.FromSlice([]customer{{1, "IT"}, {2, "FR"}, {2, "FR"}, {3, "DE"}, {4, "ES"}, {5, "CH"}, {0, "XX"}})
	join := olap.Join[order, customer, int, sale]{
		LeftKey:  func(o order) (int, bool) { return o.ID, o.ID != 0 },
		RightKey: func(c customer) (int, bool) { return c.ID, c.ID != 0 },
		Project: func(o order, c *customer) sale {
			if c == nil {
				return sale{"unknown", o.Cents}
			}
			return sale{c.Country, o.Cents}
		},
	}
	plan := olap.Plan[sale, string, int64]{
		Key:     func(s sale) string { return s.Country },
		Add:     func(total *int64, s sale) error { *total += s.Cents; return nil },
		Having:  func(g olap.Group[string, int64]) bool { return g.Value > 1 },
		Compare: func(a, b olap.Group[string, int64]) int { return cmp.Compare(b.Value, a.Value) },
		Limit:   2,
	}
	want := []olap.Group[string, int64]{{Key: "FR", Value: 20}, {Key: "IT", Value: 10}}
	for _, budget := range []olap.Budget{{}, {MemoryBytes: 256, SpillDir: dir}, {MemoryBytes: 4096}} {
		join.Budget = budget
		plan.Budget = budget
		got, err := plan.Run(ctx, join.Stream(orders, customers))
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("budget %+v: %v %v", budget, got, err)
		}
		assertClean(t, dir)
	}
	join.Budget = olap.Budget{MemoryBytes: 256}
	if got, err := plan.Run(ctx, join.Stream(orders, customers)); !errors.Is(err, olap.ErrMemoryBudget) || got != nil {
		t.Fatal(got, err)
	}
	join.LeftOuter = true
	join.Budget = olap.Budget{MemoryBytes: 256, SpillDir: dir}
	plan.Budget = join.Budget
	got, err := plan.Run(ctx, join.Stream(orders, customers))
	if err != nil || len(got) != 2 || got[0].Key != "unknown" || got[0].Value != 200 {
		t.Fatal(got, err)
	}
	assertClean(t, dir)
}

func TestBudget(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	input := olap.FromSlice([]int{5, 3, 7, 9, 1, 2, 7, 5, 8, 2, 9, 3})
	plan := olap.Plan[int, int, int]{
		Key:   func(n int) int { return n },
		Add:   func(count *int, _ int) error { *count++; return nil },
		Limit: 2,
	}
	want, err := plan.Run(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	plan.Budget = olap.Budget{MemoryBytes: 220, SpillDir: dir}
	got, err := plan.Run(ctx, input)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatal(got, want, err)
	}
	assertClean(t, dir)
	plan.Compare = func(a, b olap.Group[int, int]) int { return cmp.Compare(b.Value, a.Value) }
	got, err = plan.Run(ctx, input)
	if err != nil || !slices.Equal(got, want) {
		t.Fatal(got, want, err)
	}
	assertClean(t, dir)
	plan.Limit = 0
	if got, err := plan.Run(ctx, input); !errors.Is(err, olap.ErrMemoryBudget) || got != nil {
		t.Fatal(got, err)
	}
	assertClean(t, dir)
	plan.Limit = 2
	plan.Budget.DiskBytes = 1
	if got, err := plan.Run(ctx, input); !errors.Is(err, olap.ErrDiskBudget) || got != nil {
		t.Fatal(got, err)
	}
	assertClean(t, dir)
	plan.Budget.DiskBytes = 0
	plan.MaxGroups = 4
	if got, err := plan.Run(ctx, input); !errors.Is(err, olap.ErrGroupLimit) || got != nil {
		t.Fatal(got, err)
	}
	assertClean(t, dir)
	plan.MaxGroups = 0
	plan.Budget.SpillDir = ""
	if got, err := plan.Run(ctx, input); !errors.Is(err, olap.ErrMemoryBudget) || got != nil {
		t.Fatal(got, err)
	}
}

func TestSpillCancellation(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	plan := olap.Plan[int, int, int]{
		Budget: olap.Budget{MemoryBytes: 128, SpillDir: dir},
		Key:    func(v int) int { return v },
		Add: func(n *int, v int) error {
			if v == 4 {
				cancel()
			}
			*n += v
			return nil
		},
	}
	if got, err := plan.Run(ctx, olap.FromSlice([]int{1, 2, 3, 4, 5})); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatal(got, err)
	}
	assertClean(t, dir)
}

func assertClean(t *testing.T, dir string) {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
}
