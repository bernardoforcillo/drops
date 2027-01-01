package olap_test

import (
	"cmp"
	"context"
	"fmt"

	"github.com/bernardoforcillo/drops/olap"
)

func ExamplePlan_Analyze() {
	type Sale struct {
		Country string
		Cents   int64
	}
	plan := olap.Plan[Sale, string, int64]{
		Key: func(s Sale) string { return s.Country },
		Add: func(total *int64, s Sale) error {
			*total += s.Cents
			return nil
		},
		Compare: func(a, b olap.Group[string, int64]) int {
			if byRevenue := cmp.Compare(b.Value, a.Value); byRevenue != 0 {
				return byRevenue
			}
			return cmp.Compare(a.Key, b.Key)
		},
		Limit: 2,
	}
	paid := olap.FromSlice([]Sale{{"IT", 300}, {"FR", 500}, {"DE", 50}})
	pending := olap.FromSlice([]Sale{{"IT", 200}})
	top, report, err := plan.Analyze(context.Background(), paid, pending)
	if err != nil {
		fmt.Println(err)
		return
	}
	for _, group := range top {
		fmt.Println(group.Key, group.Value)
	}
	for _, op := range report.Operators {
		fmt.Println(op.Name, op.InputRows, op.OutputRows, op.Spilled)
	}
	// Output:
	// FR 500
	// IT 500
	// aggregate 4 2 false
}
