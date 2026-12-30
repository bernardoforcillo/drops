package olap_test

import (
	"cmp"
	"context"
	"slices"
	"testing"

	"github.com/bernardoforcillo/drops/olap"
)

// Duplicates must keep input order across chunks, in memory, after a build
// overflow, and when an aggregate evicts the index in the middle of a key.
func TestJoinDuplicateOrder(t *testing.T) {
	type pair struct{ Left, Right int }
	const rows, keys = 2500, 7
	left, right := make([]int, 20), make([]int, rows)
	for i := range left {
		left[i] = i % (keys + 1) // the last key has no match
	}
	for i := range right {
		right[i] = i
	}
	var want []pair
	for _, l := range left {
		found := false
		for _, r := range right {
			if r%keys == l {
				want = append(want, pair{l, r})
				found = true
			}
		}
		if !found {
			want = append(want, pair{l, -1})
		}
	}
	join := olap.Join[int, int, int, pair]{
		LeftKey:   func(l int) (int, bool) { return l, true },
		RightKey:  func(r int) (int, bool) { return r % keys, true },
		LeftOuter: true,
		Project: func(l int, r *int) pair {
			if r == nil {
				return pair{l, -1}
			}
			return pair{l, *r}
		},
	}
	for _, budget := range []olap.Budget{{}, {MemoryBytes: 1 << 20}, {MemoryBytes: 20000, SpillDir: t.TempDir()}} {
		join.Budget = budget
		var got []pair
		err := join.Stream(olap.FromSlice(left), olap.FromSlice(right))(context.Background(), func(p pair) error {
			got = append(got, p)
			return nil
		})
		if err != nil || !slices.Equal(got, want) {
			t.Fatal(budget, len(got), len(want), err)
		}
	}

	join.Budget = olap.Budget{}
	var got []pair
	plan := olap.Plan[pair, pair, int]{
		// The index fits alone, but not together with the groups.
		Budget: olap.Budget{MemoryBytes: 200000, SpillDir: t.TempDir()},
		Key:    func(p pair) pair { got = append(got, p); return p },
		Add:    func(n *int, _ pair) error { *n++; return nil },
		Limit:  1,
	}
	_, report, err := plan.Analyze(context.Background(), join.Stream(olap.FromSlice(left), olap.FromSlice(right)))
	if err != nil || !slices.Equal(got, want) {
		t.Fatal(len(got), len(want), err)
	}
	if op := report.Operators[0]; op.Name != "hash_join" || !op.Spilled {
		t.Fatal("join was not evicted", report)
	}
}

func TestTopKHaving(t *testing.T) {
	input := make([]int, 5000)
	for i := range input {
		input[i] = i
	}
	plan := olap.Plan[int, int, int]{
		Key:     func(i int) int { return i },
		Add:     func(n *int, i int) error { *n = i * 7919 % 101; return nil },
		Having:  func(g olap.Group[int, int]) bool { return g.Key%50 == 3 },
		Compare: func(a, b olap.Group[int, int]) int { return cmp.Compare(a.Value, b.Value) },
	}
	src := olap.FromSlice(input)
	want, err := plan.Run(context.Background(), src)
	if err != nil || len(want) != 100 {
		t.Fatal(len(want), err)
	}
	for _, limit := range []int{1, 9, 100, 120} {
		for _, budget := range []int64{0, 1 << 20} {
			plan.Limit, plan.Budget.MemoryBytes = limit, budget
			got, err := plan.Run(context.Background(), src)
			if err != nil || !slices.Equal(got, want[:min(limit, len(want))]) {
				t.Fatal(limit, budget, got, err)
			}
		}
	}
}
