package promql_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestLower_PredictLinear_OK covers the happy-path lowering: an
// instant `predict_linear(metric[range], t)` produces a RangeWindow
// with Func="predict_linear" and Scalars=[t].
func TestLower_PredictLinear_OK(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := parser.NewParser(parser.Options{})

	expr, err := p.ParseExpr(`predict_linear(http_requests_total[5m], 3600)`)
	if err != nil {
		t.Fatalf("ParseExpr: %v", err)
	}
	plan, err := promql.Lower(context.Background(), expr, s)
	if err != nil {
		t.Fatalf("Lower: %v", err)
	}
	rw, ok := plan.(*chplan.RangeWindow)
	if !ok {
		t.Fatalf("expected *chplan.RangeWindow, got %T", plan)
	}
	if rw.Func != "predict_linear" {
		t.Fatalf("Func = %q, want predict_linear", rw.Func)
	}
	if len(rw.Scalars) != 1 || rw.Scalars[0] != 3600 {
		t.Fatalf("Scalars = %v, want [3600]", rw.Scalars)
	}

	// Sanity check that the SQL emitter produces a non-empty query that
	// fits the window with the linearRegression compensated sums.
	sql, _, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if !strings.Contains(sql, "arrayCumSum(") {
		t.Fatalf("emitted SQL does not contain the linearRegression compensated sums:\n%s", sql)
	}
}

// TestLower_PredictLinear_Errors covers the rejected shapes so the
// error messages stay observable as the surface grows.
func TestLower_PredictLinear_Errors(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := parser.NewParser(parser.Options{})

	cases := []struct {
		name    string
		query   string
		wantErr string
	}{
		{
			name:    "missing second arg",
			query:   `predict_linear(http_requests_total[5m])`,
			wantErr: "expects 2 arguments",
		},
		{
			name:    "first arg must be range-vector",
			query:   `predict_linear(up, 60)`,
			wantErr: "must be a range-vector selector",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			expr, err := p.ParseExpr(tc.query)
			if err != nil {
				// Some of these may fail at parse time (predict_linear
				// is a known function so the parser checks arity); treat
				// the parse error as the surfaced error.
				if !strings.Contains(err.Error(), tc.wantErr) &&
					!strings.Contains(err.Error(), "expected") {
					t.Fatalf("ParseExpr: %v", err)
				}
				return
			}
			_, err = promql.Lower(context.Background(), expr, s)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}

// TestLower_PredictLinear_ComputedHorizon pins the computed-horizon
// acceptance: `predict_linear(m[5m], scalar(x))` lowers into a
// RangeWindow whose ScalarExprs slot carries the computed t (a
// chplan.ScalarSubquery) instead of the literal Scalars slot —
// reference Prometheus evaluates the horizon per query, so the old
// scalar-literal-only rejection was a wrong rejection.
func TestLower_PredictLinear_ComputedHorizon(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := parser.NewParser(parser.Options{})

	expr, err := p.ParseExpr(`predict_linear(http_requests_total[5m], scalar(other))`)
	if err != nil {
		t.Fatalf("ParseExpr: %v", err)
	}
	plan, err := promql.Lower(context.Background(), expr, s)
	if err != nil {
		t.Fatalf("Lower: %v", err)
	}
	rw, ok := plan.(*chplan.RangeWindow)
	if !ok {
		t.Fatalf("plan = %T, want *chplan.RangeWindow", plan)
	}
	if len(rw.ScalarExprs) != 1 || len(rw.Scalars) != 0 {
		t.Fatalf("ScalarExprs=%d Scalars=%d, want 1 / 0", len(rw.ScalarExprs), len(rw.Scalars))
	}
	// The horizon is `assumeNotNull(<scalar subquery>)`: ClickHouse types
	// every scalar-subquery position Nullable, and the wrapper strips
	// that inference (see promql.scalarSubqueryValue). Assert both
	// layers, so dropping the wrapper is caught here rather than as a
	// TYPE_MISMATCH from a downstream consumer.
	wrap, ok := rw.ScalarExprs[0].(*chplan.FuncCall)
	if !ok || wrap.Fn != chplan.FnAssumeNotNull || len(wrap.Args) != 1 {
		t.Fatalf("ScalarExprs[0] = %#v, want assumeNotNull(<1 arg>)", rw.ScalarExprs[0])
	}
	if _, ok := wrap.Args[0].(*chplan.ScalarSubquery); !ok {
		t.Fatalf("assumeNotNull arg = %T, want *chplan.ScalarSubquery", wrap.Args[0])
	}
	sql, _, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if !strings.Contains(sql, "arrayCumSum(") {
		t.Fatalf("emitted SQL missing the linearRegression fold:\n%s", sql)
	}
}

func TestLower_PredictLinear_PinnedRangeUsesGridEvalAnchor(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := parser.NewParser(parser.Options{})
	expr, err := p.ParseExpr(`predict_linear(http_requests_total[5m] @ 1767225600, 600)`)
	if err != nil {
		t.Fatalf("ParseExpr: %v", err)
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(5 * time.Minute)
	plan, err := promql.LowerAtRange(context.Background(), expr, s, start, end, time.Minute)
	if err != nil {
		t.Fatalf("LowerAtRange: %v", err)
	}

	project, ok := plan.(*chplan.Project)
	if !ok {
		t.Fatalf("plan = %T, want *chplan.Project", plan)
	}
	inner, ok := project.Input.(*chplan.Project)
	if !ok {
		t.Fatalf("project input = %T, want the grid points' *chplan.Project", project.Input)
	}
	rw, ok := inner.Input.(*chplan.RangeWindow)
	if !ok {
		t.Fatalf("grid points' input = %T, want *chplan.RangeWindow", inner.Input)
	}
	if rw.PredictLinearPairsColumn == "" {
		t.Fatal("pinned predict_linear window does not expose its samples")
	}
	projected := func(p *chplan.Project, alias string) chplan.Expr {
		for _, projection := range p.Projections {
			if projection.Alias == alias {
				return projection.Expr
			}
		}
		t.Fatalf("no %q projection in %v", alias, p.Projections)
		return nil
	}
	// Each row is one grid point: the request grid's every evaluation
	// instant, with the pinned samples fitted there.
	var points *chplan.FuncCall
	for _, projection := range inner.Projections {
		if join, ok := projection.Expr.(*chplan.FuncCall); ok && join.Fn == chplan.FnArrayJoin {
			points, _ = join.Args[0].(*chplan.FuncCall)
			pointColumn := projection.Alias
			for alias, pos := range map[string]int64{chplan.RangeWindowAnchorColumn: 1, s.TimestampColumn: 1, s.ValueColumn: 2} {
				want := &chplan.FuncCall{Fn: chplan.FnTupleElement, Args: []chplan.Expr{
					&chplan.ColumnRef{Name: pointColumn}, &chplan.LitInt{V: pos},
				}}
				if got := projected(project, alias); !got.Equal(want) {
					t.Errorf("%s = %s, want %s", alias, got, want)
				}
			}
		}
	}
	want := &chplan.FuncCall{Fn: chplan.FnPromPredictLinearGrid, Args: []chplan.Expr{
		&chplan.ColumnRef{Name: rw.PredictLinearPairsColumn},
		&chplan.LitFloat{V: 600},
		&chplan.LitInt{V: start.UnixNano()},
		&chplan.LitInt{V: end.UnixNano()},
		&chplan.LitInt{V: time.Minute.Nanoseconds()},
	}}
	if points == nil || !points.Equal(want) {
		t.Fatalf("grid points = %v, want arrayJoin(%s)", points, want)
	}
}

// predictLinearWindows returns every predict_linear RangeWindow on plan's
// node tree.
func predictLinearWindows(plan chplan.Node) []*chplan.RangeWindow {
	var out []*chplan.RangeWindow
	chplan.Walk(plan, func(n chplan.Node) bool {
		if rw, ok := n.(*chplan.RangeWindow); ok && rw.Func == "predict_linear" {
			out = append(out, rw)
		}
		return true
	})
	return out
}

// TestLower_PredictLinear_InterceptAtEvaluationInstant pins the intercept
// time each lowering hands the regression. The emitter anchors the window at
// its right edge, the anchor minus the offset; reference Prometheus fits the
// regression with the evaluation instant as the intercept time
// (`linearRegression(samples.Floats, enh.Ts)`). The lowering shifts the
// intercept time by the distance between the two, in milliseconds, and leaves
// the horizon alone, so `@` and `offset` choose only the samples.
func TestLower_PredictLinear_InterceptAtEvaluationInstant(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := parser.NewParser(parser.Options{})
	const horizon = 60
	// eval is 00:46:10; the pins are 00:45:30.5 and 00:45:30.
	eval := time.Date(2026, 1, 1, 0, 46, 10, 0, time.UTC)
	cases := []struct {
		name       string
		query      string
		step       time.Duration
		wantMillis int64
	}{
		{"no modifier", `predict_linear(m[10m], 60)`, 0, 0},
		{"fractional pin", `predict_linear(m[10m] @ 1767228330.5, 60)`, 0, 39500},
		{"whole pin", `predict_linear(m[10m] @ 1767228330, 60)`, 0, 40000},
		{"fractional pin with offset", `predict_linear(m[10m] @ 1767228330.5 offset 30s, 60)`, 0, 69500},
		{"pin at the evaluation instant", `predict_linear(m[10m] @ end(), 60)`, 0, 0},
		{"offset", `predict_linear(m[10m] offset 30s, 60)`, 0, 30000},
		{"negative offset", `predict_linear(m[10m] offset -30s, 60)`, 0, -30000},
		{"sub-second offset", `predict_linear(m[10m] offset 700ms, 60)`, 0, 700},
		{"offset on the range grid", `predict_linear(m[10m] offset 30s, 60)`, time.Minute, 30000},
		{"subquery offset", `predict_linear(m[10m:1m] offset 30s, 60)`, 0, 30000},
		{"subquery offset on the range grid", `predict_linear(m[10m:1m] offset 30s, 60)`, time.Minute, 30000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			expr, err := p.ParseExpr(tc.query)
			if err != nil {
				t.Fatalf("ParseExpr: %v", err)
			}
			start := eval
			if tc.step > 0 {
				start = eval.Add(-2 * tc.step)
			}
			plan, err := promql.LowerAtRange(context.Background(), expr, s, start, eval, tc.step)
			if err != nil {
				t.Fatalf("LowerAtRange: %v", err)
			}
			windows := predictLinearWindows(plan)
			if len(windows) != 1 {
				t.Fatalf("plan holds %d predict_linear windows, want 1", len(windows))
			}
			if got := windows[0].Scalars; len(got) != 1 || got[0] != horizon {
				t.Fatalf("horizon Scalars = %v (ScalarExprs %v), want [%v]", got, windows[0].ScalarExprs, horizon)
			}
			if got := interceptShiftMillis(t, windows[0]); got != tc.wantMillis {
				t.Fatalf("intercept shift = %d ms, want %d ms", got, tc.wantMillis)
			}
		})
	}
}

// interceptShiftMillis returns rw's literal intercept shift, 0 for none.
func interceptShiftMillis(t *testing.T, rw *chplan.RangeWindow) int64 {
	t.Helper()
	if rw.PredictLinearInterceptShift == nil {
		return 0
	}
	lit, ok := rw.PredictLinearInterceptShift.(*chplan.LitInt)
	if !ok {
		t.Fatalf("intercept shift = %#v, want a literal", rw.PredictLinearInterceptShift)
	}
	return lit.V
}

// TestLower_PredictLinear_ComputedHorizonKeepsItsExpression pins the
// computed-horizon arm: a pinned window's distance to the evaluation instant
// moves the intercept time and leaves the scalar-subquery horizon as written.
func TestLower_PredictLinear_ComputedHorizonKeepsItsExpression(t *testing.T) {
	t.Parallel()

	expr, err := parser.NewParser(parser.Options{}).ParseExpr(`predict_linear(m[10m] @ 1767228330.5, scalar(other))`)
	if err != nil {
		t.Fatalf("ParseExpr: %v", err)
	}
	eval := time.Date(2026, 1, 1, 0, 46, 10, 0, time.UTC)
	plan, err := promql.LowerAtRange(context.Background(), expr, schema.DefaultOTelMetrics(), eval, eval, 0)
	if err != nil {
		t.Fatalf("LowerAtRange: %v", err)
	}
	windows := predictLinearWindows(plan)
	if len(windows) != 1 || len(windows[0].ScalarExprs) != 1 || len(windows[0].Scalars) != 0 {
		t.Fatalf("want one predict_linear window with a single computed horizon, got %d windows", len(windows))
	}
	if sum, ok := windows[0].ScalarExprs[0].(*chplan.Binary); ok && sum.Op == chplan.OpAdd {
		t.Fatalf("horizon = %#v, want the scalar(other) expression unshifted", windows[0].ScalarExprs[0])
	}
	if got := interceptShiftMillis(t, windows[0]); got != 39500 {
		t.Fatalf("intercept shift = %d ms, want 39500 ms", got)
	}
}

// TestLower_PredictLinear_PinWithoutEvaluationInstantReadsNow pins the
// context-free [promql.Lower] arm: with no request instant the evaluation
// instant is ClickHouse's now64(9), so the intercept shift is computed in
// SQL from the pinned window's right edge.
func TestLower_PredictLinear_PinWithoutEvaluationInstantReadsNow(t *testing.T) {
	t.Parallel()

	expr, err := parser.NewParser(parser.Options{}).ParseExpr(`predict_linear(m[10m] @ 1767228330.5, 60)`)
	if err != nil {
		t.Fatalf("ParseExpr: %v", err)
	}
	plan, err := promql.Lower(context.Background(), expr, schema.DefaultOTelMetrics())
	if err != nil {
		t.Fatalf("Lower: %v", err)
	}
	windows := predictLinearWindows(plan)
	if len(windows) != 1 || windows[0].PredictLinearInterceptShift == nil {
		t.Fatalf("want one predict_linear window with a computed intercept shift, got %d windows", len(windows))
	}
	readsNow := false
	chplan.InspectExpr(windows[0].PredictLinearInterceptShift, func(e chplan.Expr) bool {
		if call, ok := e.(*chplan.FuncCall); ok && call.Fn == chplan.FnNow64 {
			readsNow = true
		}
		return true
	})
	if !readsNow {
		t.Fatalf("intercept shift %#v does not read the evaluation instant now64(9)", windows[0].PredictLinearInterceptShift)
	}
}

// TestLower_PredictLinear_PinnedSubqueryForecastsFromEvaluation pins cerberus
// issue #3878: Prometheus wraps only an `@`-pinned subquery's inner
// expression in a StepInvariantExpr, never the subquery itself, so
// predict_linear still fits the pinned window with the evaluation instant as
// the intercept time. An instant lowering shifts the intercept time by the
// distance from the pin to the evaluation instant; a range lowering
// broadcasts the window's samples so every step fits them at its own instant.
func TestLower_PredictLinear_PinnedSubqueryForecastsFromEvaluation(t *testing.T) {
	t.Parallel()

	eval := time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)
	for _, tc := range []struct {
		query string
		// shiftMillis is the instant lowering's intercept shift: the
		// distance from the pin to eval.
		shiftMillis int64
	}{
		{`predict_linear(vector(time())[5m:1m] @ 1767225600, 60)`, 1000},
		{`predict_linear((m[10m:1m] @ 1767225600), 60)`, 1000},
		{`predict_linear(vector(time())[5m:1m] @ end(), 60)`, 0},
	} {
		for _, step := range []time.Duration{0, time.Minute} {
			expr, err := parser.NewParser(parser.Options{}).ParseExpr(tc.query)
			if err != nil {
				t.Fatalf("ParseExpr(%q): %v", tc.query, err)
			}
			start := eval
			if step > 0 {
				start = eval.Add(-5 * step)
			}
			plan, err := promql.LowerAtRange(context.Background(), expr, schema.DefaultOTelMetrics(), start, eval, step)
			if err != nil {
				t.Fatalf("LowerAtRange(%q, step %v): %v", tc.query, step, err)
			}
			windows := predictLinearWindows(plan)
			if len(windows) != 1 {
				t.Fatalf("%q (step %v) lowers %d predict_linear windows, want 1", tc.query, step, len(windows))
			}
			w := windows[0]
			if step > 0 {
				if w.PredictLinearPairsColumn == "" {
					t.Fatalf("%q (step %v): the pinned window projects no samples to fit at each step", tc.query, step)
				}
				continue
			}
			if got := interceptShiftMillis(t, w); got != tc.shiftMillis {
				t.Fatalf("%q (instant): intercept shift %d ms, want %d ms", tc.query, got, tc.shiftMillis)
			}
		}
	}
}
