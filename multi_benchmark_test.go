package drops_test

import (
	"context"
	"strconv"
	"testing"

	"github.com/bernardoforcillo/drops"
)

// Isolate result bookkeeping from transaction and driver latency.
func BenchmarkMultiResults(b *testing.B) {
	ctx := context.Background()
	for _, n := range []int{8, 128} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			m := drops.NewMulti()
			for i := 0; i < n; i++ {
				m.Run(strconv.Itoa(i), func(_ context.Context, _ drops.Tx, prior drops.Results) (any, error) { return prior.Len(), nil })
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				r, err := m.ExecIn(ctx, nil)
				if err != nil || r.Len() != n {
					b.Fatal(err)
				}
			}
		})
	}
}
