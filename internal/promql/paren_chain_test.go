package promql

import (
	"context"
	"math"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/promql/promparse"
	"github.com/tsouza/cerberus/internal/schema"
)

// deepParenLevels nests the deep-chain tests a million parentheses deep, the
// depth #4670 reaches through a form body of a few megabytes.
const deepParenLevels = 1 << 20

// deepParenMaxStack caps the goroutine stack while a deep chain is walked.
// Any pass that recurses once per parenthesis needs more than this at
// [deepParenLevels], so it fails here in milliseconds instead of passing on
// Go's default limit or crashing the process minutes later.
const deepParenMaxStack = 8 << 20

// capStack lowers the goroutine stack limit to [deepParenMaxStack] for the
// rest of the test. The limit is process-wide, so a test that calls it must
// not run in parallel.
func capStack(t *testing.T) {
	t.Helper()
	prev := debug.SetMaxStack(deepParenMaxStack)
	t.Cleanup(func() { debug.SetMaxStack(prev) })
}

// nestParens wraps e in n ParenExpr nodes.
func nestParens(e parser.Expr, n int) parser.Expr {
	for range n {
		e = &parser.ParenExpr{Expr: e}
	}
	return e
}

func parens(n int, inner string) string {
	return strings.Repeat("(", n) + inner + strings.Repeat(")", n)
}

func TestCollapseParenChains_CollapsesEveryRun(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{parens(3, "up"), "(up)"},
		{"sum(" + parens(2, "rate("+parens(3, "x[5m]")+")") + ")", "sum((rate((x[5m]))))"},
		{parens(2, "a") + " + " + parens(3, "b"), "(a) + (b)"},
		{parens(2, "up") + "[5m:1m]", "(up)[5m:1m]"},
		{"topk(" + parens(2, "3") + ", " + parens(2, "up") + ")", "topk((3), (up))"},
		{"-" + parens(2, "-"+parens(2, "up")), "-(-(up))"},
		{"count_values(" + parens(2, `"v"`) + ", up)", `count_values(("v"), up)`},
	} {
		t.Run(tc.in, func(t *testing.T) {
			expr := mustParse(t, tc.in)
			before := expr.String()
			if got := CollapseParenChains(expr).String(); got != tc.want {
				t.Errorf("CollapseParenChains(%s) = %s, want %s", tc.in, got, tc.want)
			}
			if after := expr.String(); after != before {
				t.Errorf("CollapseParenChains modified its input: %s became %s", before, after)
			}
		})
	}
}

func TestCollapseParenChains_ReturnsAChainlessQueryAsIs(t *testing.T) {
	t.Parallel()
	for _, q := range []string{"up", "(up)", "sum by (job) (rate(x[5m])) / (2 * (y))", "(-(up))"} {
		expr := mustParse(t, q)
		if got := CollapseParenChains(expr); got != expr {
			t.Errorf("CollapseParenChains(%s) returned a copy; a query with no nested pair is returned as it is", q)
		}
	}
}

// TestCollapseParenChains_DeepChainConstantStack walks a million-level chain,
// under a call argument and a unary minus, with the stack capped.
func TestCollapseParenChains_DeepChainConstantStack(t *testing.T) {
	capStack(t)
	up := mustParse(t, "up")
	deep := &parser.UnaryExpr{Op: parser.SUB, Expr: nestParens(up, deepParenLevels)}
	got := CollapseParenChains(deep)
	if s := got.String(); s != "-(up)" {
		t.Fatalf("collapsed chain = %s, want -(up)", s)
	}
}

// TestLower_DeepParenChain runs preprocessing, the instant-domain fit and the
// lowering over a million-level chain with the stack capped, and pins that the
// plan is the one a single pair of parentheses lowers to.
func TestLower_DeepParenChain(t *testing.T) {
	capStack(t)
	s := schema.DefaultOTelMetrics()
	ts := time.Unix(1700000000, 0).UTC()
	emit := func(expr parser.Expr, step time.Duration) string {
		t.Helper()
		end := ts
		if step > 0 {
			end = ts.Add(10 * step)
		}
		plan, err := LowerAtRangeOpts(context.Background(), expr, s, ts, end, step, LowerOpts{})
		if err != nil {
			t.Fatalf("lower: %v", err)
		}
		sql, _, err := chsql.Emit(context.Background(), plan)
		if err != nil {
			t.Fatalf("emit: %v", err)
		}
		return sql
	}
	for _, step := range []time.Duration{0, time.Minute} {
		want := emit(mustParse(t, "(rate(up[5m]))"), step)
		deep := mustParse(t, "rate(up[5m])")
		if got := emit(nestParens(deep, deepParenLevels), step); got != want {
			t.Errorf("step %s: a million-level chain lowers to\n%s\nwant the single-pair plan\n%s", step, got, want)
		}
	}
}

// linearGrowthGate bounds how much a pass's wall time may grow when its
// input grows [linearGrowthFactor]-fold. Linear work grows about as much as
// the input, 4x; work quadratic in the depth grows by the factor's square,
// 16x. The gate is their geometric midpoint.
const (
	linearGrowthFactor = 4
	linearGrowthGate   = 8
)

// linearGrowthRounds is how many times each size is timed; the fastest round
// counts, which discards scheduler noise.
const linearGrowthRounds = 5

// requireLinearGrowth fails when run's fastest wall time at
// small*[linearGrowthFactor] levels exceeds [linearGrowthGate] times its
// fastest at small levels.
func requireLinearGrowth(t *testing.T, small int, run func(levels int)) {
	t.Helper()
	timed := func(levels int) time.Duration {
		// Start on a collected heap, so a collection the previous run left
		// due is not billed to this one.
		runtime.GC()
		start := time.Now()
		run(levels)
		return time.Since(start)
	}
	// The two sizes alternate, so a burst of load on the host lands on both
	// rather than on one size's rounds.
	base, grown := time.Duration(math.MaxInt64), time.Duration(math.MaxInt64)
	for range linearGrowthRounds {
		base = min(base, timed(small))
		grown = min(grown, timed(small*linearGrowthFactor))
	}
	ratio := float64(grown) / float64(base)
	t.Logf("%dx more levels took %.1fx longer (%s at %d, %s at %d)", linearGrowthFactor, ratio, base, small, grown, small*linearGrowthFactor)
	if ratio > linearGrowthGate {
		t.Fatalf("%dx more levels took %.1fx longer (%s at %d, %s at %d), past the %dx a linear pass stays within",
			linearGrowthFactor, ratio, base, small, grown, small*linearGrowthFactor, linearGrowthGate)
	}
}

// linearGrowthSmall is the smaller depth the linear-cost tests time; four
// times it is still well inside a unit test's budget under the race detector.
const linearGrowthSmall = 1 << 14

func TestParse_DeepParenChainCostIsLinear(t *testing.T) {
	p := promparse.New()
	requireLinearGrowth(t, linearGrowthSmall, func(levels int) {
		if _, err := p.ParseExpr(parens(levels, "up")); err != nil {
			t.Fatal(err)
		}
	})
}

func TestLower_DeepParenChainCostIsLinear(t *testing.T) {
	s := schema.DefaultOTelMetrics()
	ts := time.Unix(1700000000, 0).UTC()
	inner := mustParse(t, "rate(up[5m])")
	requireLinearGrowth(t, linearGrowthSmall*linearGrowthFactor*linearGrowthFactor, func(levels int) {
		if _, err := LowerAtRangeOpts(context.Background(), nestParens(inner, levels), s, ts, ts, 0, LowerOpts{}); err != nil {
			t.Fatal(err)
		}
	})
}
