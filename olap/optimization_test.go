package olap_test

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/bernardoforcillo/drops/olap"
)

func TestTopKStable(t *testing.T) {
	input := make([]int, 200)
	for i := range input {
		input[i] = i
	}
	plan := olap.Plan[int, int, int]{
		Key:     func(i int) int { return i },
		Add:     func(state *int, i int) error { *state = i % 11; return nil },
		Compare: func(a, b olap.Group[int, int]) int { return cmp.Compare(a.Value, b.Value) },
	}
	src := olap.FromSlice(input)
	want, err := plan.Run(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{1, 7, 30, 99, 100} {
		plan.Limit = limit
		got, err := plan.Run(context.Background(), src)
		if err != nil || !slices.Equal(got, want[:limit]) {
			t.Fatal(limit, got, err)
		}
	}
}

func TestBlockEncoding(t *testing.T) {
	dir := t.TempDir()
	plan := olap.Plan[string, int, int]{
		Budget:     olap.Budget{MemoryBytes: 200, SpillDir: dir},
		BlockSpill: true,
		Key:        func(s string) int { return len(s) },
		Add:        func(n *int, _ string) error { *n++; return nil },
		Limit:      1,
	}
	input := []string{"a", "bb", "ccc", "dddd", strings.Repeat("x", 8192)}
	got, err := plan.Run(context.Background(), olap.FromSlice(input))
	if err != nil || len(got) != 1 || got[0].Key != 1 {
		t.Fatal(got, err)
	}
	input[4] = "\xff"
	if _, err := plan.Run(context.Background(), olap.FromSlice(input)); !errors.Is(err, olap.ErrSpillValue) {
		t.Fatal(err)
	}
	assertClean(t, dir)
}
