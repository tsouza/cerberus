package promql

import (
	"context"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/costtest"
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

// The linear-cost tests measure a pass at two depths, the larger
// [linearGrowthFactor] times the smaller, and compare its cost per level. Each
// sample runs the pass over [linearGrowthSampleLevels] levels in total, as many
// runs as that takes at either depth, so a linear pass costs about the same per
// sample at both, and a pass quadratic in the depth costs linearGrowthFactor
// times as much at the larger. A sample's cost is the CPU time of the thread
// the pass runs on (costtest.OnThread), which counts no other thread's work.
const (
	linearGrowthFactor = 4
	// linearGrowthGate is the geometric midpoint of the linear ratio, 1, and
	// the quadratic one, [linearGrowthFactor].
	linearGrowthGate = 2
	// linearGrowthRounds is how many samples each depth takes; the least
	// counts.
	linearGrowthRounds = 5
)

// requireLinearGrowth fails when run's cost per level at
// small*[linearGrowthFactor] levels exceeds [linearGrowthGate] times its cost
// at small levels. prepare builds a run's input outside the measured region.
func requireLinearGrowth[In any](t *testing.T, small, sampleLevels int, prepare func(levels int) In, run func(In)) {
	t.Helper()
	baseIn, grownIn := prepare(small), prepare(small*linearGrowthFactor)
	sample := func(in In, levels int) time.Duration {
		return costtest.OnThread(t, func() {
			for range sampleLevels / levels {
				run(in)
			}
		})
	}
	// The two depths alternate, so a burst of load on the host, which slows
	// even the measured thread on the cores it shares, lands on both rather
	// than on one depth's samples.
	base, grown := sample(baseIn, small), sample(grownIn, small*linearGrowthFactor)
	for range linearGrowthRounds - 1 {
		base = min(base, sample(baseIn, small))
		grown = min(grown, sample(grownIn, small*linearGrowthFactor))
	}
	ratio := float64(grown) / float64(base)
	t.Logf("%d levels at a time cost %.2fx per level what %d did (%s against %s for %d levels)",
		small*linearGrowthFactor, ratio, small, grown, base, sampleLevels)
	if ratio > linearGrowthGate {
		t.Fatalf("%d levels at a time cost %.2fx per level what %d did (%s against %s for %d levels), past the %dx a linear pass stays within",
			small*linearGrowthFactor, ratio, small, grown, base, sampleLevels, linearGrowthGate)
	}
}

// The parser is timed at shallower depths than the lowering: it is the slower
// per level of the two, and both stay well inside a unit test's budget under
// the race detector.
const (
	parseGrowthSmall        = 1 << 12
	parseGrowthSampleLevels = 1 << 16
	lowerGrowthSmall        = 1 << 14
	lowerGrowthSampleLevels = 1 << 20
)

// The linear-cost tests run with the stack capped, so a per-level recursion
// fails them outright rather than only costing time.
func TestParse_DeepParenChainCostIsLinear(t *testing.T) {
	capStack(t)
	p := promparse.New()
	requireLinearGrowth(t, parseGrowthSmall, parseGrowthSampleLevels,
		func(levels int) string { return parens(levels, "up") },
		func(q string) {
			if _, err := p.ParseExpr(q); err != nil {
				t.Fatal(err)
			}
		})
}

func TestLower_DeepParenChainCostIsLinear(t *testing.T) {
	capStack(t)
	s := schema.DefaultOTelMetrics()
	ts := time.Unix(1700000000, 0).UTC()
	inner := mustParse(t, "rate(up[5m])")
	requireLinearGrowth(t, lowerGrowthSmall, lowerGrowthSampleLevels,
		func(levels int) parser.Expr { return nestParens(inner, levels) },
		func(e parser.Expr) {
			if _, err := LowerAtRangeOpts(context.Background(), e, s, ts, ts, 0, LowerOpts{}); err != nil {
				t.Fatal(err)
			}
		})
}
