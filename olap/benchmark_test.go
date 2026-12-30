package olap_test

import (
	"cmp"
	"context"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/bernardoforcillo/drops/olap"
)

// Use the same input and ranking for every budget. The untimed execution
// checks results and captures operator statistics. Timings use Run so the
// unbounded path does not pay for Analyze's extra accounting.
func BenchmarkPartitionedSpill(b *testing.B) {
	benchmarkSpill(b, false)
}

func BenchmarkBlockSpill(b *testing.B) {
	benchmarkSpill(b, true)
}

func benchmarkSpill(b *testing.B, blocks bool) {
	keys := 16384
	if raw := os.Getenv("DROPS_OLAP_BENCH_KEYS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1024 || n > 1000000 {
			b.Fatal("DROPS_OLAP_BENCH_KEYS must be between 1024 and 1000000")
		}
		keys = n
	}
	ctx := context.Background()
	for _, distribution := range []string{"uniform", "skewed"} {
		b.Run(distribution, func(b *testing.B) {
			left := make([]order, keys)
			right := make([]customer, keys)
			for i := range left {
				left[i] = order{ID: i, Cents: int64(i%97 + 1)}
				right[i] = customer{ID: i, Country: strconv.Itoa(i)}
			}
			if distribution == "skewed" {
				// One probe of the hot key matches half of the build side.
				for i := keys / 2; i < keys; i++ {
					right[i].ID = 0
					right[i].Country = "0"
				}
			}
			join := olap.Join[order, customer, int, sale]{
				Unordered: blocks,
				LeftKey:   func(o order) (int, bool) { return o.ID, true },
				RightKey:  func(c customer) (int, bool) { return c.ID, true },
				Project:   func(o order, c *customer) sale { return sale{Country: c.Country, Cents: o.Cents} },
			}
			input := join.Stream(olap.FromSlice(left), olap.FromSlice(right))
			plan := olap.Plan[sale, string, int64]{
				BlockSpill: blocks,
				Key:        func(s sale) string { return s.Country },
				Add:        func(total *int64, s sale) error { *total += s.Cents; return nil },
				Compare: func(a, b olap.Group[string, int64]) int {
					if order := cmp.Compare(b.Value, a.Value); order != 0 {
						return order
					}
					return cmp.Compare(a.Key, b.Key)
				},
				Limit: 10,
			}
			want, err := plan.Run(ctx, input)
			if err != nil {
				b.Fatal(err)
			}
			if blocks {
				b.Run("join", func(b *testing.B) { benchmarkJoin(b, join, left, right) })
				b.Run("aggregate", func(b *testing.B) {
					rows := make([]sale, 0, keys)
					if err := input(ctx, func(s sale) error { rows = append(rows, s); return nil }); err != nil {
						b.Fatal(err)
					}
					benchmarkPlan(b, plan, olap.FromSlice(rows), want, keys)
				})
				b.Run("query", func(b *testing.B) { benchmarkPlan(b, plan, input, want, keys) })
				return
			}
			benchmarkPlan(b, plan, input, want, keys)
		})
	}
}

func benchmarkPlan(b *testing.B, plan olap.Plan[sale, string, int64], input olap.Stream[sale], want []olap.Group[string, int64], keys int) {
	ctx := context.Background()
	for _, mode := range []string{"unbounded", "budget", "spill"} {
		b.Run(mode, func(b *testing.B) {
			query := plan
			query.Budget = benchmarkBudget(b, mode, keys)
			got, report, err := query.Analyze(ctx, input)
			if err != nil || !slices.Equal(got, want) {
				b.Fatal(got, err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				got, err := query.Run(ctx, input)
				if err != nil || !slices.Equal(got, want) {
					b.Fatal(got, err)
				}
			}
			b.StopTimer()
			reportMetrics(b, mode, report)
		})
	}
}

func benchmarkBudget(b *testing.B, mode string, keys int) olap.Budget {
	switch mode {
	case "budget":
		return olap.Budget{MemoryBytes: int64(keys) * 512}
	case "spill":
		return olap.Budget{MemoryBytes: int64(keys) * 8, SpillDir: b.TempDir()}
	default:
		return olap.Budget{}
	}
}

func reportMetrics(b *testing.B, mode string, report olap.Report) {
	files := 0
	var read, written, reads, writes int64
	for _, op := range report.Operators {
		files += op.SpillFiles
		read += op.BytesRead
		written += op.BytesWritten
		reads += op.ReadOps
		writes += op.WriteOps
	}
	if (mode == "spill") != (files > 0) {
		b.Fatalf("unexpected spill count %d", files)
	}
	b.ReportMetric(float64(files), "files/op")
	b.ReportMetric(float64(report.PeakMemoryBytes), "peak-state-B")
	b.ReportMetric(float64(report.PeakDiskBytes), "peak-disk-B")
	b.ReportMetric(float64(read), "read-B/op")
	b.ReportMetric(float64(written), "write-B/op")
	b.ReportMetric(float64(reads), "reads/op")
	b.ReportMetric(float64(writes), "writes/op")
}

func benchmarkJoin(b *testing.B, join olap.Join[order, customer, int, sale], left []order, right []customer) {
	ctx := context.Background()
	for _, mode := range []string{"unbounded", "budget", "spill"} {
		b.Run(mode, func(b *testing.B) {
			join.Budget = benchmarkBudget(b, mode, len(left))
			input := join.Stream(olap.FromSlice(left), olap.FromSlice(right))
			var count int
			visit := func(s sale) error { count++; return nil }
			report, err := olap.AnalyzeStream(ctx, input, visit)
			if err != nil || count != len(left) {
				b.Fatal(count, err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				count = 0
				if err := input(ctx, visit); err != nil || count != len(left) {
					b.Fatal(count, err)
				}
			}
			b.StopTimer()
			reportMetrics(b, mode, report)
		})
	}
}
