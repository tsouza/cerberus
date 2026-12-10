package promql

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// splitTestEnd is the evaluation instant of the split tests.
var splitTestEnd = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// splitTestCtx is the lowering context of an instant query at splitTestEnd
// with every table present.
func splitTestCtx() lowerCtx {
	return lowerCtx{
		start:          splitTestEnd,
		end:            splitTestEnd,
		lowerers:       RangeLowerers{}.withDefaults(),
		resourceBounds: ResourceBounds{}.withDefaults(),
	}
}

func parseSplitTestExpr(t *testing.T, q string) parser.Expr {
	t.Helper()
	expr, err := parser.NewParser(parser.Options{}).ParseExpr(q)
	if err != nil {
		t.Fatalf("parse %q: %v", q, err)
	}
	return expr
}

// TestLowerSplitOrUnsplit_FallsBackOnlyForAnUnconsumedHalf pins that a split
// query is lowered unsplit only when its native-histogram half reached the
// float selector lowering: the unsplit form reads no native histogram, so
// falling back on any other error would answer without them. Every other
// error of the split lowering is the query's.
func TestLowerSplitOrUnsplit_FallsBackOnlyForAnUnconsumedHalf(t *testing.T) {
	s := schema.DefaultOTelMetrics()
	expr := parseSplitTestExpr(t, `up`)
	ctx := splitTestCtx()
	unsplit, err := lowerFittedOnce(expr, s, ctx)
	if err != nil {
		t.Fatalf("lower %s: %v", expr, err)
	}

	t.Run("a half no native-histogram lowering consumes", func(t *testing.T) {
		vs := parseSplitTestExpr(t, `{__name__=~"x.*"}`).(*parser.VectorSelector)
		var sp expHistogramSplitter
		// changes() reads its range selector through the float lowering.
		split := &parser.Call{Func: parser.Functions["changes"], Args: parser.Expressions{
			&parser.MatrixSelector{VectorSelector: sp.part(vs), Range: 5 * time.Minute},
		}}
		plan, err := lowerSplitOrUnsplit(split, expr, sp.parts, s, ctx)
		if err != nil {
			t.Fatalf("lowerSplitOrUnsplit: %v", err)
		}
		if !plan.Equal(unsplit) {
			t.Errorf("plan is not %s lowered unsplit", expr)
		}
	})

	t.Run("any other error", func(t *testing.T) {
		vs := parseSplitTestExpr(t, `{__name__=~"x.*"}`).(*parser.VectorSelector)
		var sp expHistogramSplitter
		union := sp.union(vs, sp.part(vs)).(*parser.ParenExpr)
		// `bool` is a comparison modifier: the mixed `or` lowering refuses it.
		union.Expr.(*parser.BinaryExpr).ReturnBool = true
		plan, err := lowerSplitOrUnsplit(union, expr, sp.parts, s, ctx)
		if err == nil {
			t.Fatalf("lowerSplitOrUnsplit = %v, want the split lowering's error", plan)
		}
		if errors.Is(err, errExpHistogramPartUnconsumed) || !strings.Contains(err.Error(), "'bool' modifier") {
			t.Errorf("lowerSplitOrUnsplit error = %v, want the mixed `or` lowering's own", err)
		}
	})
}

// TestLowerAtRangeOpts_NarrowsASplitQuery pins the [Narrowing] a query
// split into the float series and the native histograms of an unpinned
// selector offers: a probe of at most one row of the exponential histogram
// table, and the query lowered unsplit, which reads no exponential
// histogram table. A selector with no regex `__name__` matcher offers none:
// its probe would test the window's every row by its labels.
func TestLowerAtRangeOpts_NarrowsASplitQuery(t *testing.T) {
	s := schema.DefaultOTelMetrics()
	for _, step := range []time.Duration{0, time.Minute} {
		start := splitTestEnd
		if step > 0 {
			start = splitTestEnd.Add(-time.Hour)
		}
		for _, q := range []string{
			`{__name__=~"req_.*"}`,
			`rate({__name__=~"req_.*"}[5m])`,
			`sum by (job) (rate({__name__=~"req_.*"}[5m]))`,
			`count({__name__=~"req_.*"})`,
			`histogram_count(rate({__name__=~"req_.*"}[5m]))`,
		} {
			var narrowing Narrowing
			plan, err := LowerAtRangeOpts(context.Background(), parseSplitTestExpr(t, q), s, start, splitTestEnd, step, LowerOpts{Narrowing: &narrowing})
			if err != nil {
				t.Fatalf("%s (step %s): %v", q, step, err)
			}
			if !readsTable(plan, s.ExpHistogramTable) {
				t.Errorf("%s (step %s): the split plan reads no %s", q, step, s.ExpHistogramTable)
			}
			limit, ok := narrowing.Probe.(*chplan.Limit)
			if !ok || limit.Count != 1 || !readsTable(limit, s.ExpHistogramTable) {
				t.Errorf("%s (step %s): probe %v, want at most one row of %s", q, step, narrowing.Probe, s.ExpHistogramTable)
			}
			if narrowing.Plan == nil || readsTable(narrowing.Plan, s.ExpHistogramTable) {
				t.Errorf("%s (step %s): narrowed plan %v, want one reading no %s", q, step, narrowing.Plan, s.ExpHistogramTable)
			}
		}
	}

	var narrowing Narrowing
	if _, err := LowerAtRangeOpts(context.Background(), parseSplitTestExpr(t, `{job="req"}`), s, splitTestEnd, splitTestEnd, 0, LowerOpts{Narrowing: &narrowing}); err != nil {
		t.Fatalf(`{job="req"}: %v`, err)
	}
	if narrowing.Probe != nil || narrowing.Plan != nil {
		t.Errorf(`{job="req"} offers narrowing %+v, want none`, narrowing)
	}
}

// readsTable reports whether a scan of plan, its expressions' subqueries
// included, reads table.
func readsTable(plan chplan.Node, table string) bool {
	found := false
	chplan.WalkDeep(plan, func(n chplan.Node) bool {
		if sc, ok := n.(*chplan.Scan); ok && (sc.Table == table || slices.Contains(sc.UnionTables, table)) {
			found = true
		}
		return true
	})
	return found
}
