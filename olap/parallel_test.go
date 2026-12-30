package olap_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bernardoforcillo/drops/olap"
)

type hit struct{ Left, Right int }

func hitJoin(workers int) olap.Join[int, int, int, hit] {
	return olap.Join[int, int, int, hit]{
		Workers:   workers,
		LeftKey:   func(l int) (int, bool) { return l % 1000, l%11 != 0 },
		RightKey:  func(r int) (int, bool) { return r * r % 900, r%13 != 0 },
		LeftOuter: true,
		Project: func(l int, r *int) hit {
			if r == nil {
				return hit{l, -1}
			}
			return hit{l, *r}
		},
	}
}

func numbers(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// Workers must leave no goroutine behind, including after a failure.
func checkGoroutines(t *testing.T) {
	before := runtime.NumGoroutine()
	t.Cleanup(func() {
		for range 100 {
			if runtime.NumGoroutine() <= before {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Errorf("goroutines: %d before, %d after", before, runtime.NumGoroutine())
	})
}

func TestParallelJoin(t *testing.T) {
	checkGoroutines(t)
	left, right := olap.FromSlice(numbers(5000)), olap.FromSlice(numbers(4000))
	collect := func(workers int, budget olap.Budget) (out []hit) {
		join := hitJoin(workers)
		join.Budget = budget
		if err := join.Stream(left, right)(context.Background(), func(h hit) error { out = append(out, h); return nil }); err != nil {
			t.Fatal(err)
		}
		return out
	}
	want := collect(0, olap.Budget{})
	for _, workers := range []int{1, 2, 3, 8} {
		for _, budget := range []olap.Budget{{}, {MemoryBytes: 1 << 20}, {MemoryBytes: 1 << 15, SpillDir: t.TempDir()}} {
			if got := collect(workers, budget); !slices.Equal(got, want) {
				t.Fatal(workers, budget, len(got), len(want))
			}
		}
	}
}

func TestParallelPlan(t *testing.T) {
	checkGoroutines(t)
	source := olap.FromSlice(numbers(20000))
	again := olap.FromSlice(numbers(20000))
	add := func(s *string, i int) error { *s = strconv.Itoa(len(*s)*31+i) + (*s)[:min(len(*s), 3)]; return nil }
	having := func(g olap.Group[int, string]) bool { return g.Key%3 != 0 }
	compare := func(a, b olap.Group[int, string]) int { return cmp.Compare(len(a.Value), len(b.Value)) }
	for _, order := range []func(a, b olap.Group[int, string]) int{nil, compare} {
		for _, filter := range []func(olap.Group[int, string]) bool{nil, having} {
			for _, limit := range []int{0, 1, 10, 500, 100000} {
				plan := olap.Plan[int, int, string]{
					Where: func(i int) bool { return i%7 != 0 },
					Key:   func(i int) int { return i * i % 7001 },
					Add:   add, Having: filter, Compare: order, Limit: limit,
				}
				want, wantReport, err := plan.Analyze(context.Background(), source, again)
				if err != nil {
					t.Fatal(err)
				}
				for _, workers := range []int{2, 5} {
					plan.Workers = workers
					got, err := plan.Run(context.Background(), source, again)
					if err != nil || !slices.Equal(got, want) {
						t.Fatal("run", workers, limit, len(got), len(want), err)
					}
					plan.Budget.MemoryBytes = 1 << 22
					got, report, err := plan.Analyze(context.Background(), source, again)
					if err != nil || !slices.Equal(got, want) {
						t.Fatal("analyze", workers, limit, len(got), len(want), err)
					}
					a, b := report.Operators[0], wantReport.Operators[0]
					if a.InputRows != b.InputRows || a.OutputRows != b.OutputRows || a.PeakMemoryBytes == 0 {
						t.Fatal(a, b)
					}
					plan.Budget = olap.Budget{}
				}
			}
		}
	}
}

func TestParallelErrors(t *testing.T) {
	checkGoroutines(t)
	ctx := context.Background()
	source := olap.FromSlice(numbers(50000))
	base := olap.Plan[int, int, int]{
		Workers: 4,
		Key:     func(i int) int { return i },
		Add:     func(n *int, i int) error { *n = i; return nil },
	}

	plan := base
	plan.Add = func(_ *int, i int) error {
		if i >= 20000 {
			return fmt.Errorf("row %d", i)
		}
		return nil
	}
	for range 20 {
		if _, err := plan.Run(ctx, source); err == nil || err.Error() != "row 20000" {
			t.Fatal(err)
		}
	}

	plan = base
	plan.MaxGroups = 49999
	if _, err := plan.Run(ctx, source); !errors.Is(err, olap.ErrGroupLimit) {
		t.Fatal(err)
	}
	plan.MaxGroups = 50000
	if got, err := plan.Run(ctx, source); err != nil || len(got) != 50000 {
		t.Fatal(len(got), err)
	}
	plan.Budget.MemoryBytes = 100000
	if _, err := plan.Run(ctx, source); !errors.Is(err, olap.ErrMemoryBudget) {
		t.Fatal(err)
	}
	plan.Workers = -1
	if _, err := plan.Run(ctx, source); err == nil {
		t.Fatal("negative workers")
	}

	canceled, cancel := context.WithCancel(ctx)
	plan = base
	plan.Key = func(i int) int {
		if i == 30000 {
			cancel()
		}
		return i
	}
	if _, err := plan.Run(canceled, source); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}

	recovered := func(run func()) (value any) {
		defer func() { value = recover() }()
		run()
		return nil
	}
	plan = base
	plan.Add = func(*int, int) error { panic("add") }
	if v := recovered(func() { _, _ = plan.Run(ctx, source) }); v != "add" {
		t.Fatal(v)
	}
	join := hitJoin(4)
	join.Project = func(int, *int) hit { panic("project") }
	if v := recovered(func() { _ = join.Stream(source, source)(ctx, func(hit) error { return nil }) }); v != "project" {
		t.Fatal(v)
	}

	// A visitor error stops at once. A source error follows earlier matches.
	stop := errors.New("stop")
	join = hitJoin(4)
	seen := 0
	err := join.Stream(source, source)(ctx, func(hit) error {
		if seen++; seen == 1000 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) || seen != 1000 {
		t.Fatal(seen, err)
	}
	broken := func(ctx context.Context, visit func(int) error) error {
		if err := olap.FromSlice(numbers(700))(ctx, visit); err != nil {
			return err
		}
		return stop
	}
	last := 0
	err = join.Stream(broken, source)(ctx, func(h hit) error { last = h.Left; return nil })
	if !errors.Is(err, stop) || last != 699 {
		t.Fatal(last, err)
	}
	if err := join.Stream(source, broken)(ctx, func(hit) error { return nil }); !errors.Is(err, stop) {
		t.Fatal(err)
	}
}

// Scaling of the same query over the number of workers.
func BenchmarkWorkers(b *testing.B) {
	keys := 1 << 17
	if raw := os.Getenv("DROPS_OLAP_BENCH_KEYS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1024 || n > 10000000 {
			b.Fatal("DROPS_OLAP_BENCH_KEYS must be between 1024 and 10000000")
		}
		keys = n
	}
	left, right := make([]order, keys), make([]customer, keys)
	for i := range left {
		left[i] = order{ID: i, Cents: int64(i%97 + 1)}
		right[i] = customer{ID: i, Country: strconv.Itoa(i)}
	}
	join := olap.Join[order, customer, int, sale]{
		LeftKey:  func(o order) (int, bool) { return o.ID, true },
		RightKey: func(c customer) (int, bool) { return c.ID, true },
		Project:  func(o order, c *customer) sale { return sale{Country: c.Country, Cents: o.Cents} },
	}
	plan := olap.Plan[sale, string, int64]{
		Key:     func(s sale) string { return s.Country },
		Add:     func(total *int64, s sale) error { *total += s.Cents; return nil },
		Compare: func(a, b olap.Group[string, int64]) int { return cmp.Compare(b.Value, a.Value) },
		Limit:   10,
	}
	for _, mode := range []string{"unbounded", "budget"} {
		for _, workers := range []int{1, 2, 4, 8, 16} {
			b.Run(fmt.Sprintf("%s/%d", mode, workers), func(b *testing.B) {
				join, plan := join, plan
				join.Workers, plan.Workers = workers, workers
				plan.Budget = benchmarkBudget(b, mode, keys)
				input := join.Stream(olap.FromSlice(left), olap.FromSlice(right))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if got, err := plan.Run(context.Background(), input); err != nil || len(got) != 10 {
						b.Fatal(got, err)
					}
				}
			})
		}
	}
}

// Large rows must hit the budget well before a full batch is retained.
func TestParallelBudgetGranularity(t *testing.T) {
	const size, limit = 64 << 10, 4 << 20
	row := strings.Repeat("x", size)
	source := olap.FromSlice(numbers(400)) // less than one batch per worker
	var added atomic.Int64
	plan := olap.Plan[int, int, string]{
		Workers: 2,
		Budget:  olap.Budget{MemoryBytes: limit},
		Key:     func(i int) int { return i },
		Add:     func(s *string, _ int) error { added.Add(1); *s = row; return nil },
	}
	if _, err := plan.Run(context.Background(), source); !errors.Is(err, olap.ErrMemoryBudget) {
		t.Fatal(err)
	}
	if n := added.Load(); n > limit/size*5/4 {
		t.Fatal("retained rows", n)
	}
}
