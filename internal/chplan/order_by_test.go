package chplan_test

import (
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

// TestRowsOrdered pins which plans order their own rows: a sort and a value
// ranking, through the projections and filters above them, and nothing else.
func TestRowsOrdered(t *testing.T) {
	t.Parallel()
	scan := &chplan.Scan{Table: "t"}
	value := &chplan.ColumnRef{Name: "Value"}
	order := &chplan.OrderBy{Input: scan, Keys: []chplan.OrderKey{{Expr: value}}}
	by := []chplan.Expr{&chplan.ColumnRef{Name: "job"}}
	for name, c := range map[string]struct {
		plan chplan.Node
		want bool
	}{
		"a scan":                       {scan, false},
		"a sort":                       {order, true},
		"a projection of a sort":       {&chplan.Project{Input: order}, true},
		"a filter of a sort":           {&chplan.Filter{Input: order, Predicate: &chplan.LitBool{V: true}}, true},
		"a projection of a scan":       {&chplan.Project{Input: scan}, false},
		"an aggregate of a sort":       {&chplan.Aggregate{Input: order}, false},
		"a topk":                       {&chplan.TopK{Input: scan, K: 2, SortExpr: value}, true},
		"a grouped topk":               {&chplan.TopK{Input: scan, K: 2, SortExpr: value, By: by}, true},
		"a limitk":                     {&chplan.TopK{Input: scan, K: 2, Unordered: true}, false},
		"a topk of a computed k":       {&chplan.TopK{Input: scan, KExpr: scan, SortExpr: value}, true},
		"a grouped topk, a computed k": {&chplan.TopK{Input: scan, KExpr: scan, SortExpr: value, By: by}, false},
	} {
		if got := chplan.RowsOrdered(c.plan); got != c.want {
			t.Errorf("RowsOrdered(%s) = %v, want %v", name, got, c.want)
		}
	}
}
