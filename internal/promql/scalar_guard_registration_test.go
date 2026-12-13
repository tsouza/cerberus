package promql

import (
	"context"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// guardedLevel is a computed parameter whose own evaluation holds a guarded
// domain: a computed double_exponential_smoothing smoothing factor.
const guardedLevel = `scalar(double_exponential_smoothing(up[5m], scalar(sum(up)), 0.5))`

// guardNames lowers query with a guard sink, in instant mode or over a
// range, and returns the names of the guards it registered, in order.
func guardNames(t *testing.T, query string, rangeMode bool) []string {
	t.Helper()
	end := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	start, step := end, time.Duration(0)
	if rangeMode {
		start, step = end.Add(-time.Hour), time.Minute
	}
	var guards []ScalarGuard
	if _, err := LowerAtRangeOpts(context.Background(), mustParseExperimental(t, query), schema.DefaultOTelMetrics(),
		start, end, step, LowerOpts{Guards: &guards}); err != nil {
		t.Fatalf("lower %q: %v", query, err)
	}
	names := make([]string, len(guards))
	for i, g := range guards {
		names[i] = g.Name
	}
	return names
}

// TestScalarGuards_OnePerDistinctGuard pins the guards a query whose
// parameter nests a guarded domain registers: each distinct guard once, in
// the order reference evaluates them, so the engine runs one statement per
// distinct guard. Every row below lowers the guarded parameter more than
// once — the computed quantile level binds as the aggregate's parameter and
// as the level its out-of-range rules read, and the other shapes try one
// lowering before another — and before guards were recorded by identity
// each lowering added its own copy.
func TestScalarGuards_OnePerDistinctGuard(t *testing.T) {
	t.Parallel()

	const des = holtWintersFactorsGuardName
	for _, c := range []struct {
		query string
		want  []string
	}{
		{`double_exponential_smoothing(up[5m], scalar(sum(up)), 0.5)`, []string{des}},
		{`quantile(` + guardedLevel + `, up)`, []string{des}},
		{`quantile(` + guardedLevel + `, up) by (job)`, []string{des}},
		{`quantile(` + guardedLevel + `, rate(up[5m]))`, []string{des}},
		{`quantile(` + guardedLevel + `, up) + quantile(` + guardedLevel + `, up)`, []string{des}},
		{`topk(` + guardedLevel + `, up)`, []string{"topk K", des}},
		{`limitk(` + guardedLevel + `, up)`, []string{"limitk K", des}},
		{`limit_ratio(` + guardedLevel + `, up)`, []string{"limit_ratio ratio", des}},
		{`max_over_time(limit_ratio(` + guardedLevel + `, up)[10m:1m])`, []string{"limit_ratio ratio", des}},
		{`histogram_quantile(` + guardedLevel + `, rate(h_bucket[5m])) * ` + guardedLevel, []string{des}},
		{`up > bool ` + guardedLevel, []string{des}},
		{`up > ` + guardedLevel, []string{des}},
		{guardedLevel + ` > bool 1`, []string{des}},
		{`scalar(up) * ` + guardedLevel, []string{des}},
		{`time() * ` + guardedLevel, []string{des}},
		{`sum(up) * ` + guardedLevel, []string{des}},
		{`rate(up[5m]) * ` + guardedLevel, []string{des}},
		{`absent(up) * ` + guardedLevel, []string{des}},
		{`count_values("v", up) > ` + guardedLevel, []string{des}},
		{`max_over_time((up * ` + guardedLevel + `)[10m:1m])`, []string{des}},
		// Two different guards of the same kind stay two: the outer
		// smoothing factor and the one nested in it judge different values.
		{`double_exponential_smoothing(up[5m], ` + guardedLevel + `, 0.5)`, []string{des, des}},
	} {
		for _, rangeMode := range []bool{false, true} {
			if got := guardNames(t, c.query, rangeMode); !slices.Equal(got, c.want) {
				t.Errorf("range=%v %s: guards = %q, want %q", rangeMode, c.query, got, c.want)
			}
		}
	}
}

// TestHoltWintersFactorsGuard pins the one guard double_exponential_smoothing
// registers for its two factors: none for in-domain literals; a statement
// over the evaluated steps only when a literal is out of domain, which every
// evaluated step rejects; and otherwise a statement over every step,
// confirmed over the evaluated steps.
func TestHoltWintersFactorsGuard(t *testing.T) {
	t.Parallel()

	end := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		query       string
		wantGuard   bool
		wantConfirm bool
		// wantPlanFactors is how many factor rows per step the guard's
		// first statement projects.
		wantPlanFactors int
	}{
		{`double_exponential_smoothing(up[5m], 0.5, 0.5)`, false, false, 0},
		{`double_exponential_smoothing(up[5m], 0.5, 1)`, true, false, 2},
		{`double_exponential_smoothing(up[5m], scalar(sf_series), 1)`, true, false, 2},
		{`double_exponential_smoothing(up[5m], scalar(sf_series), 0.5)`, true, true, 1},
		{`double_exponential_smoothing(up[5m], 0.5, scalar(tf_series))`, true, true, 1},
		{`double_exponential_smoothing(up[5m], scalar(sf_series), scalar(tf_series))`, true, true, 2},
		{`double_exponential_smoothing(up[5m:1m], scalar(sf_series), 0.5)`, true, true, 1},
	} {
		var guards []ScalarGuard
		if _, err := LowerAtRangeOpts(context.Background(), mustParseExperimental(t, c.query), schema.DefaultOTelMetrics(),
			end.Add(-time.Hour), end, time.Minute, LowerOpts{Guards: &guards}); err != nil {
			t.Fatalf("lower %q: %v", c.query, err)
		}
		if !c.wantGuard {
			if len(guards) != 0 {
				t.Errorf("%s: guards = %d, want none", c.query, len(guards))
			}
			continue
		}
		if len(guards) != 1 || guards[0].Name != holtWintersFactorsGuardName {
			t.Fatalf("%s: guards = %+v, want the one factors guard", c.query, guards)
		}
		if got := guards[0].Confirm != nil; got != c.wantConfirm {
			t.Errorf("%s: Confirm set = %v, want %v", c.query, got, c.wantConfirm)
		}
		if got := factorRows(guards[0].Plan); got != c.wantPlanFactors {
			t.Errorf("%s: Plan projects %d factor rows per step, want %d", c.query, got, c.wantPlanFactors)
		}
		if c.wantConfirm {
			if got := factorRows(guards[0].Confirm); got != len(holtWintersFactorOrder) {
				t.Errorf("%s: Confirm projects %d factor rows per step, want both", c.query, got)
			}
		}
	}
}

// factorRows counts the factor rows a factors-guard statement projects
// per step: the named rows [holtWintersFactorsPlan] builds, one per factor.
func factorRows(n chplan.Node) int {
	count := 0
	chplan.Walk(n, func(n chplan.Node) bool {
		p, ok := n.(*chplan.Project)
		if !ok {
			return true
		}
		for _, proj := range p.Projections {
			if lit, ok := proj.Expr.(*chplan.LitString); ok && (lit.V == holtWintersSmoothingFactor.symbol || lit.V == holtWintersTrendFactor.symbol) {
				count++
			}
		}
		return true
	})
	return count
}

// TestHoltWintersFactorsDomain pins the order the factors guard judges its
// values in: step by step, the smoothing factor before the trend factor, so
// an out-of-domain trend factor at an early step is reported ahead of an
// out-of-domain smoothing factor at a later one — reference's order.
func TestHoltWintersFactorsDomain(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		values []float64
		want   string
	}{
		{[]float64{0.5, 0.5, 0.2, 0.9}, ""},
		{[]float64{0.5, 1, 2, 1}, "invalid trend factor. Expected: 0 < tf < 1, got: 1.000000"},
		{[]float64{0.5, 0.5, 2, 1}, "invalid smoothing factor. Expected: 0 < sf < 1, got: 2.000000"},
		{[]float64{0, 1}, "invalid smoothing factor. Expected: 0 < sf < 1, got: 0.000000"},
		{[]float64{0.5, math.NaN(), math.NaN(), 0.5}, ""},
	} {
		err := holtWintersFactorsDomain(c.values)
		got := ""
		if err != nil {
			got = err.Error()
		}
		if got != c.want {
			t.Errorf("holtWintersFactorsDomain(%v) = %q, want %q", c.values, got, c.want)
		}
	}
}

// TestHoltWintersFactorOrder_IsRowNameOrder pins that the factors guard's
// rows, named by each factor's symbol, sort in the order reference checks
// the factors in: the executor hands a step's values to Check in row-name
// order.
func TestHoltWintersFactorOrder_IsRowNameOrder(t *testing.T) {
	t.Parallel()

	symbols := make([]string, len(holtWintersFactorOrder))
	for i, k := range holtWintersFactorOrder {
		symbols[i] = k.symbol
	}
	if !slices.IsSortedFunc(symbols, strings.Compare) {
		t.Fatalf("factor symbols %q do not sort in reference's check order", symbols)
	}
}
