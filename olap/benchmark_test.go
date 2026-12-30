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
				LeftKey:  func(o order) (int, bool) { return o.ID, true },
				RightKey: func(c customer) (int, bool) { return c.ID, true },
				Project:  func(o order, c *customer) sale { return sale{Country: c.Country, Cents: o.Cents} },
			}
			input := join.Stream(olap.FromSlice(left), olap.FromSlice(right))
			plan := olap.Plan[sale, string, int64]{
				Key:     func(s sale) string { return s.Country },
				Add:     func(total *int64, s sale) error { *total += s.Cents; return nil },
				Compare: func(a, b olap.Group[string, int64]) int { return cmp.Compare(b.Value, a.Value) },
				Limit:   10,
			}
			want, err := plan.Run(ctx, input)
			if err != nil {
				b.Fatal(err)
			}
			for _, mode := range []string{"unbounded", "budget", "spill"} {
				b.Run(mode, func(b *testing.B) {
					query := plan
					switch mode {
					case "budget":
						query.Budget.MemoryBytes = int64(keys) * 512
					case "spill":
						query.Budget = olap.Budget{MemoryBytes: int64(keys) * 8, SpillDir: b.TempDir()}
					}
					got, report, err := query.Analyze(ctx, input)
					if err != nil || !slices.Equal(got, want) {
						b.Fatal(got, err)
					}
					files := 0
					var read, written int64
					for _, op := range report.Operators {
						files += op.SpillFiles
						read += op.BytesRead
						written += op.BytesWritten
					}
					if (mode == "spill") != (files > 0) {
						b.Fatalf("unexpected spill count %d", files)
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
					b.ReportMetric(float64(files), "files/op")
					b.ReportMetric(float64(report.PeakMemoryBytes), "peak-state-B")
					b.ReportMetric(float64(report.PeakDiskBytes), "peak-disk-B")
					b.ReportMetric(float64(read), "read-B/op")
					b.ReportMetric(float64(written), "write-B/op")
				})
			}
		})
	}
}
