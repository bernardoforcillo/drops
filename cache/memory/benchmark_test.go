package memory

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"
)

// Measure only the critical section, excluding fixture construction.
func BenchmarkSweep(b *testing.B) {
	ctx := context.Background()
	for _, n := range []int{1000, 10000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			now := time.Unix(1, 0)
			c := New(Options{MaxEntries: n, Clock: func() time.Time { return now }})
			defer c.Close()
			keys := make([]string, n)
			for i := range keys {
				keys[i] = strconv.Itoa(i)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				for _, k := range keys {
					if err := c.Set(ctx, k, nil, time.Second); err != nil {
						b.Fatal(err)
					}
				}
				now = now.Add(2 * time.Second)
				b.StartTimer()
				c.sweep()
			}
			if c.Len() != 0 {
				b.Fatal("expired keys retained")
			}
		})
	}
}

func BenchmarkChurn(b *testing.B) {
	ctx := context.Background()
	for _, limit := range []int{0, 10000} {
		b.Run(fmt.Sprint(limit), func(b *testing.B) {
			c := New(Options{MaxEntries: limit})
			defer c.Close()
			for i := 0; i < 9999; i++ {
				_ = c.Set(ctx, strconv.Itoa(i), nil, 0)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = c.Set(ctx, "changing", nil, 0)
				_, _ = c.Delete(ctx, "changing")
			}
		})
	}
}
