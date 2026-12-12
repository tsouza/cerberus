package promql_test

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestLower_ExpHistogram_HistogramBinopIsHistogramValued pins cerberus
// issue #2263: `<exp-hist shape> (+|-) <exp-hist shape>` is answerable
// for the bare-selector, sum()/avg(), and rate()/increase() histogram-
// valued shapes on either side, and composes with the scalar-scaling
// shape (#2087) and a further sum() — the answer is always a
// chplan.HistogramProjection publishing the same thirteen-column
// contract every other histogram-valued shape does.
func TestLower_ExpHistogram_HistogramBinopIsHistogramValued(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := parser.NewParser(parser.Options{EnableExperimentalFunctions: true})
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)

	cases := []struct {
		name  string
		query string
		lower func(parser.Expr) (chplan.Node, error)
	}{
		{name: "two bare selectors, same metric", query: `latency_exp_hist + latency_exp_hist`},
		{name: "two bare selectors, different metrics", query: `latency_exp_hist + other_exp_hist`},
		{name: "subtraction", query: `latency_exp_hist - other_exp_hist`},
		{name: "sum() plus bare selector", query: `sum(latency_exp_hist) + other_exp_hist`},
		{name: "rate() plus rate()", query: `rate(latency_exp_hist[5m]) + rate(other_exp_hist[5m])`},
		{name: "parenthesised", query: `(latency_exp_hist + other_exp_hist)`},
		{name: "composes with scalar scaling", query: `(latency_exp_hist + other_exp_hist) * 2`},
		{name: "composes with sum()", query: `sum(latency_exp_hist + other_exp_hist)`},
		{
			name:  "range query",
			query: `latency_exp_hist + other_exp_hist`,
			lower: func(e parser.Expr) (chplan.Node, error) {
				return promql.LowerAtRange(context.Background(), e, s, start, end, 30*time.Second)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			expr, err := p.ParseExpr(tc.query)
			if err != nil {
				t.Fatalf("ParseExpr(%q): %v", tc.query, err)
			}
			lower := tc.lower
			if lower == nil {
				lower = func(e parser.Expr) (chplan.Node, error) {
					return promql.LowerAt(context.Background(), e, s, end, end)
				}
			}
			plan, err := lower(expr)
			if err != nil {
				t.Fatalf("lower(%q): unexpected error: %v", tc.query, err)
			}
			if shape := chplan.RowShapeOf(plan); shape != chplan.HistogramRowShape {
				t.Fatalf("lower(%q): plan root publishes %s, want histogram", tc.query, shape)
			}
			hp, ok := plan.(*chplan.HistogramProjection)
			if !ok {
				t.Fatalf("lower(%q): plan root is %T, want *chplan.HistogramProjection", tc.query, plan)
			}
			name, ok := hp.GroupBy[0].(*chplan.LitString)
			if !ok || name.V != "" {
				t.Fatalf("lower(%q): metric-name projection is %#v, want empty literal", tc.query, hp.GroupBy[0])
			}
		})
	}
}

// TestLower_ExpHistogram_HistogramBinopSupportsGroupLeftRight pins that
// group_left()/group_right() (many-to-one broadcast) lowers successfully
// (cerberus issue #2328) via a real chplan.HistogramVectorJoin, publishing
// the same histogram-valued contract the one-to-one paths do. See
// [TestLower_ExpHistogram_HistogramBinopSupportsOnIgnoringMatching] for
// the sibling one-to-one on()/ignoring() case.
func TestLower_ExpHistogram_HistogramBinopSupportsGroupLeftRight(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := parser.NewParser(parser.Options{EnableExperimentalFunctions: true})
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	cases := []struct {
		name  string
		query string
		card  chplan.VectorCard
	}{
		{name: "group_left", query: `latency_exp_hist + on(service) group_left() other_exp_hist`, card: chplan.CardManyToOne},
		{name: "group_right", query: `latency_exp_hist + on(service) group_right() other_exp_hist`, card: chplan.CardOneToMany},
		{name: "group_left with include labels", query: `latency_exp_hist + on(service) group_left(region) other_exp_hist`, card: chplan.CardManyToOne},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			expr, err := p.ParseExpr(tc.query)
			if err != nil {
				t.Fatalf("ParseExpr(%q): %v", tc.query, err)
			}
			plan, err := promql.LowerAt(context.Background(), expr, s, at, at)
			if err != nil {
				t.Fatalf("lower(%q): unexpected error: %v", tc.query, err)
			}
			if shape := chplan.RowShapeOf(plan); shape != chplan.HistogramRowShape {
				t.Fatalf("lower(%q): plan root publishes %s, want histogram", tc.query, shape)
			}
			hp, ok := plan.(*chplan.HistogramProjection)
			if !ok {
				t.Fatalf("lower(%q): plan root is %T, want *chplan.HistogramProjection", tc.query, plan)
			}
			join := findHistogramVectorJoin(t, hp)
			if join.Card != tc.card {
				t.Fatalf("lower(%q): HistogramVectorJoin.Card = %v, want %v", tc.query, join.Card, tc.card)
			}
		})
	}
}

// findHistogramVectorJoin walks n's Input chain looking for the
// *chplan.HistogramVectorJoin the group_left()/group_right() card path
// must build, failing the test if none is found.
func findHistogramVectorJoin(t *testing.T, n chplan.Node) *chplan.HistogramVectorJoin {
	t.Helper()
	for cur := n; cur != nil; {
		if j, ok := cur.(*chplan.HistogramVectorJoin); ok {
			return j
		}
		children := cur.Children()
		if len(children) == 0 {
			break
		}
		cur = children[0]
	}
	t.Fatalf("no *chplan.HistogramVectorJoin found in plan rooted at %#v", n)
	return nil
}

// TestLower_ExpHistogram_HistogramBinopSupportsOnIgnoringMatching pins
// cerberus issue #2273's on()/ignoring() gap being closed: `+`/`-`
// between two exponential-histogram selectors lowers successfully under
// a custom matching modifier, publishing the same histogram-valued
// contract the default-matching case does. The merge reads both operands
// through a one-to-one chplan.HistogramVectorJoin, whose duplicate-series
// guard checks each side the way Prometheus's VectorBinop does (#4795).
func TestLower_ExpHistogram_HistogramBinopSupportsOnIgnoringMatching(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := parser.NewParser(parser.Options{EnableExperimentalFunctions: true})
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	queries := []string{
		`latency_exp_hist + on(service) other_exp_hist`,
		`latency_exp_hist + ignoring(service) other_exp_hist`,
		`latency_exp_hist - on(service) other_exp_hist`,
		`latency_exp_hist + on() other_exp_hist`,
	}

	for _, query := range queries {
		t.Run(query, func(t *testing.T) {
			t.Parallel()
			expr, err := p.ParseExpr(query)
			if err != nil {
				t.Fatalf("ParseExpr(%q): %v", query, err)
			}
			plan, err := promql.LowerAt(context.Background(), expr, s, at, at)
			if err != nil {
				t.Fatalf("lower(%q): unexpected error: %v", query, err)
			}
			if shape := chplan.RowShapeOf(plan); shape != chplan.HistogramRowShape {
				t.Fatalf("lower(%q): plan root publishes %s, want histogram", query, shape)
			}
			if _, ok := plan.(*chplan.HistogramProjection); !ok {
				t.Fatalf("lower(%q): plan root is %T, want *chplan.HistogramProjection", query, plan)
			}
			var joins []*chplan.HistogramVectorJoin
			chplan.WalkDeep(plan, func(n chplan.Node) bool {
				if j, ok := n.(*chplan.HistogramVectorJoin); ok {
					joins = append(joins, j)
				}
				return true
			})
			if len(joins) != 1 || joins[0].Card != chplan.CardOneToOne {
				t.Fatalf("lower(%q): want one one-to-one HistogramVectorJoin, got %v", query, joins)
			}
		})
	}
}

// TestLower_ExpHistogram_HistogramBinopMergesViaUnionAllAndCountGuard
// pins the plan SHAPE the merge builds: a chplan.UnionAll of the two
// operands feeding a chplan.Aggregate grouped by Attributes with a
// `count() = 2` Having guard — the stand-in for VectorJoin's INNER JOIN
// default one-to-one matching (see histogram_native_binop.go's doc for
// why that guard alone is sufficient here) — followed by cerberus issue
// #3558's own scale-refinement Project and the bucket-width budget
// guard's Filter, now separate stages rather than a second Having
// conjunct (see mergeTwoHistogramProjections' own comment for why: the
// refinement needs a Project in between, and a Having conjunct on the
// SAME Aggregate that produces the merge's columns cannot see a value a
// LATER Project computes). Subtraction additionally wraps the RHS arm in
// the existing scalar-scaling machinery (issue #2087) with op=Mul,
// scale=-1, negating every count-bearing field before it enters the same
// merge as `+`.
func TestLower_ExpHistogram_HistogramBinopMergesViaUnionAllAndCountGuard(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := parser.NewParser(parser.Options{EnableExperimentalFunctions: true})
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	cases := []struct {
		name       string
		query      string
		rhsNegated bool
	}{
		{name: "addition", query: `latency_exp_hist + other_exp_hist`, rhsNegated: false},
		{name: "subtraction", query: `latency_exp_hist - other_exp_hist`, rhsNegated: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			expr, err := p.ParseExpr(tc.query)
			if err != nil {
				t.Fatalf("ParseExpr(%q): %v", tc.query, err)
			}
			plan, err := promql.LowerAt(context.Background(), expr, s, at, at)
			if err != nil {
				t.Fatalf("LowerAt(%q): %v", tc.query, err)
			}
			hp, ok := plan.(*chplan.HistogramProjection)
			if !ok {
				t.Fatalf("lower(%q): plan root is %T, want *chplan.HistogramProjection", tc.query, plan)
			}
			reshape, ok := hp.Input.(*chplan.Project)
			if !ok {
				t.Fatalf("lower(%q): HistogramProjection.Input is %T, want *chplan.Project", tc.query, hp.Input)
			}
			// Cerberus issue #3558: the bucket-width budget guard is now a
			// Filter wrapping the scale-refinement Project, not a Having
			// conjunct on the Aggregate below.
			guardFilter, ok := reshape.Input.(*chplan.Filter)
			if !ok {
				t.Fatalf("lower(%q): reshape.Input is %T, want *chplan.Filter (the bucket-width budget guard)", tc.query, reshape.Input)
			}
			budgetGuard, ok := guardFilter.Predicate.(*chplan.Binary)
			if !ok || budgetGuard.Op != chplan.OpEq {
				t.Fatalf("lower(%q): Filter.Predicate = %#v, want an Eq Binary (the throwIf(...) = 0 budget guard)", tc.query, guardFilter.Predicate)
			}
			throwIfCall, ok := budgetGuard.Left.(*chplan.FuncCall)
			if !ok || throwIfCall.Fn != chplan.FnThrowIf {
				t.Fatalf("lower(%q): Filter.Predicate.Left = %#v, want a throwIf FuncCall", tc.query, budgetGuard.Left)
			}

			refinement, ok := guardFilter.Input.(*chplan.Project)
			if !ok || len(refinement.Replacements) == 0 {
				t.Fatalf("lower(%q): Filter.Input is %#v, want a *chplan.Project with Replacements (the scale refinement)", tc.query, guardFilter.Input)
			}

			agg, ok := refinement.Input.(*chplan.Aggregate)
			if !ok {
				t.Fatalf("lower(%q): refinement.Input is %T, want *chplan.Aggregate", tc.query, refinement.Input)
			}
			if agg.Having == nil {
				t.Fatalf("lower(%q): Aggregate.Having is nil, want the both-sides-matched count() = 2 guard", tc.query)
			}
			// Having is the bare `count() = 2` guard — see
			// histogramBinopBothSidesMatchedGuard's doc for why the
			// bucket-width budget guard above is no longer folded in here.
			matched, ok := agg.Having.(*chplan.Binary)
			if !ok || matched.Op != chplan.OpEq {
				t.Fatalf("lower(%q): Aggregate.Having = %#v, want an Eq Binary", tc.query, agg.Having)
			}
			if _, ok := matched.Left.(*chplan.FuncCall); !ok {
				t.Fatalf("lower(%q): Aggregate.Having.Left = %#v, want a count() FuncCall", tc.query, matched.Left)
			}
			lit, ok := matched.Right.(*chplan.LitInt)
			if !ok || lit.V != 2 {
				t.Fatalf("lower(%q): Aggregate.Having.Right = %#v, want LitInt(2)", tc.query, matched.Right)
			}

			union, ok := agg.Input.(*chplan.UnionAll)
			if !ok || len(union.Inputs) != 2 {
				t.Fatalf("lower(%q): Aggregate.Input = %#v, want a two-arm UnionAll", tc.query, agg.Input)
			}
			if _, ok := union.Inputs[0].(*chplan.HistogramProjection); !ok {
				t.Fatalf("lower(%q): UnionAll.Inputs[0] is %T, want *chplan.HistogramProjection", tc.query, union.Inputs[0])
			}
			rhsArm, ok := union.Inputs[1].(*chplan.HistogramProjection)
			if !ok {
				t.Fatalf("lower(%q): UnionAll.Inputs[1] is %T, want *chplan.HistogramProjection", tc.query, union.Inputs[1])
			}
			_, rhsWrapped := rhsArm.Input.(*chplan.Project)
			if rhsWrapped != tc.rhsNegated {
				t.Fatalf("lower(%q): RHS arm wrapped in a negating Project = %v, want %v", tc.query, rhsWrapped, tc.rhsNegated)
			}
		})
	}
}

// TestLower_ExpHistogram_IncompatibleHistogramBinopDropsSamples pins
// cerberus issue #2277: `<exp-hist shape> OP <exp-hist shape>` for the
// op family reference Prometheus answers with
// NewIncompatibleTypesInBinOpInfo when BOTH operands carry a
// histogram — MUL/DIV/POW/MOD, every comparison except EQLC/NEQ, and
// ATAN2 — lowers to an empty result (a constant-false Filter over a
// histogram-shaped HistogramProjection) rather than the hard error
// cerberus used to answer via expHistogramSelectorRouting. EQLC/NEQ are
// deliberately excluded from this test — reference answers those with a
// KEPT structural-equality result, tracked separately by #2273.
func TestLower_ExpHistogram_IncompatibleHistogramBinopDropsSamples(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := parser.NewParser(parser.Options{EnableExperimentalFunctions: true})
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)

	cases := []struct {
		name  string
		query string
		lower func(parser.Expr) (chplan.Node, error)
	}{
		{name: "multiplication", query: `latency_exp_hist * other_exp_hist`},
		{name: "division", query: `latency_exp_hist / other_exp_hist`},
		{name: "power", query: `latency_exp_hist ^ other_exp_hist`},
		{name: "modulo", query: `latency_exp_hist % other_exp_hist`},
		{name: "greater", query: `latency_exp_hist > other_exp_hist`},
		{name: "less", query: `latency_exp_hist < other_exp_hist`},
		{name: "greater equal", query: `latency_exp_hist >= other_exp_hist`},
		{name: "less equal", query: `latency_exp_hist <= other_exp_hist`},
		{name: "bool comparison", query: `latency_exp_hist > bool other_exp_hist`},
		{name: "atan2", query: `latency_exp_hist atan2 other_exp_hist`},
		{name: "same metric on both sides", query: `latency_exp_hist * latency_exp_hist`},
		{name: "parenthesised", query: `(latency_exp_hist) * other_exp_hist`},
		{name: "sum() times sum()", query: `sum(latency_exp_hist) * sum(other_exp_hist)`},
		{name: "rate() greater than rate()", query: `rate(latency_exp_hist[5m]) > rate(other_exp_hist[5m])`},
		{
			name:  "range query",
			query: `latency_exp_hist * other_exp_hist`,
			lower: func(e parser.Expr) (chplan.Node, error) {
				return promql.LowerAtRange(context.Background(), e, s, start, end, 30*time.Second)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			expr, err := p.ParseExpr(tc.query)
			if err != nil {
				t.Fatalf("ParseExpr(%q): %v", tc.query, err)
			}
			lower := tc.lower
			if lower == nil {
				lower = func(e parser.Expr) (chplan.Node, error) {
					return promql.LowerAt(context.Background(), e, s, end, end)
				}
			}
			plan, err := lower(expr)
			if err != nil {
				t.Fatalf("lower(%q): unexpected error: %v", tc.query, err)
			}
			filter, ok := plan.(*chplan.Filter)
			if !ok {
				t.Fatalf("lower(%q): plan root is %T, want constant-false *chplan.Filter", tc.query, plan)
			}
			predicate, ok := filter.Predicate.(*chplan.LitBool)
			if !ok || predicate.V {
				t.Fatalf("lower(%q): filter predicate is %#v, want false literal", tc.query, filter.Predicate)
			}
			if shape := chplan.RowShapeOf(filter.Input); shape != chplan.HistogramRowShape {
				t.Fatalf("lower(%q): filtered input publishes %s, want histogram", tc.query, shape)
			}
		})
	}
}
