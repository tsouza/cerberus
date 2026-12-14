package promql

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// lowerPredictLinear handles `predict_linear(v range-vector, t scalar)`:
// fits a simple linear regression to the samples in the lookback window
// and projects the line t seconds past the evaluation instant, which `@`
// and `offset` move away from the window's right edge (see
// [instantPredictLinearShift]).
//
// IR: a RangeWindow with Func="predict_linear" and Scalars=[t_seconds].
// The chsql emitter renders Prometheus's linearRegression over the
// window's samples, which answers a (slope, intercept) tuple.
func lowerPredictLinear(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if len(c.Args) != 2 {
		return nil, fmt.Errorf("promql: predict_linear expects 2 arguments, got %d", len(c.Args))
	}
	var (
		tSeconds float64
		tExpr    chplan.Expr
	)
	if t, ok := tryScalarLiteral(c.Args[1]); ok {
		tSeconds = t
	} else {
		// Computed horizon (`predict_linear(v[r], scalar(x))`): bind t
		// as a scalar-subquery expression on RangeWindow.ScalarExprs.
		// A NaN t (scalar() over 0 / many series) propagates NaN
		// through `intercept + slope * t`, matching Prom's arithmetic.
		// A chplan.RangeWindow scalar argument is evaluated inside the
		// windowed-array emitter, whose scope carries the window's own arrays
		// rather than a per-row evaluation anchor, so the value binds once per
		// statement here.
		computed, err := lowerScalarArg(c.Args[1], s, ctx.withPinnedScalars())
		if err != nil {
			return nil, err
		}
		tExpr = computed
	}
	ms, vs, err := matrixAndSelector(c, c.Args[0])
	if err != nil {
		return nil, err
	}
	// Reference Prometheus's funcPredictLinear reads only the window's
	// float samples (`samples.Floats`) and answers an empty vector — no
	// error — when the window holds exclusively histogram samples; see
	// [dropExpHistogramSamplesForRangeVector].
	if node, matched, err := dropExpHistogramSamplesForRangeVector(ms, s, ctx); matched {
		return node, err
	}

	anchor, err := anchorFromSelector(vs, ctx)
	if err != nil {
		return nil, err
	}
	vsNoModifier := *vs
	vsNoModifier.Timestamp = nil
	vsNoModifier.OriginalOffset = 0
	vsNoModifier.Offset = 0
	vsNoModifier.StartOrEnd = 0
	rangeCtx := ctx
	rangeCtx.inRangeVector = true
	inner, err := lowerVectorSelector(&vsNoModifier, s, rangeCtx)
	if err != nil {
		return nil, err
	}
	rw := &chplan.RangeWindow{
		Input:           inner,
		Func:            fnPredictLinear,
		Range:           ms.Range,
		End:             anchor.End(),
		Offset:          anchor.Offset,
		TimestampColumn: s.TimestampColumn,
		ValueColumn:     s.ValueColumn,
		GroupBy:         []chplan.Expr{&chplan.ColumnRef{Name: s.AttributesColumn}},
	}
	if tExpr != nil {
		rw.ScalarExprs = []chplan.Expr{tExpr}
	} else {
		rw.Scalars = []float64{tSeconds}
	}
	switch rangeGridShapeFor(vs, ctx) {
	case gridFanout:
		// Fan across the request's step grid so each anchor in
		// [start, end] emits its own per-window prediction. Without this
		// the outer `RangeWindow` defaults to Step=0 and the matrix pivot
		// collapses every step bucket onto a single anchor at end_ts.
		// Every step forecasts from its own evaluation instant, which an
		// offset puts past the window's right edge.
		applyStepGridFanout(rw, ctx)
		shiftPredictLinearIntercept(rw, offsetMillisExpr(anchor.Offset))
	case gridBroadcast:
		// The sample window stays pinned, but Prometheus fits it again at
		// each request-grid evaluation instant.
		return wrapPredictLinearAtBroadcast(rw, ctx, s, nil), nil
	case gridSingleAnchor:
		// A range evaluation of one instant keeps any strategy its one-step
		// grid takes (lowerCtx.rangeInstantWindow).
		if grid := ctx.rangeInstantWindow(rw); grid != nil {
			shiftPredictLinearIntercept(grid, offsetMillisExpr(anchor.Offset))
			if picked := ctx.lowerers.PredictLinear.LowerPredictLinear(grid, s); rangeInstantStrategy(picked, grid) {
				return picked, nil
			}
		}
		shiftPredictLinearIntercept(rw, instantPredictLinearShift(anchor, ctx))
	}
	// Route through the boot-wired PredictLinear strategy: the native impl
	// emits a RangeWindowGridNative (timeSeriesPredictLinearToGrid) for an eligible
	// range-mode window with a whole-second literal horizon, the fan-out impl
	// returns rw unchanged. The feature/version decision lives in WHICH strategy
	// cmd/cerberus wired — there is NO feature-flag / version read here, and the
	// strategy always returns a valid lowering (never nil). Mirrors the
	// rate/changes/resets dispatch in lowerRangeVectorCall.
	return ctx.lowerers.PredictLinear.LowerPredictLinear(rw, s), nil
}

// Columns of a broadcast predict_linear: the pinned window's samples, and
// one (evaluation instant, forecast) point of the request grid.
const (
	predictLinearPairsColumn = "predict_pairs"
	predictLinearPointColumn = "predict_point"
)

// Positions in a predict_linear grid point (chplan.FnPromPredictLinearGrid).
const (
	predictLinearPointAnchor   = 1
	predictLinearPointForecast = 2
)

// wrapPredictLinearAtBroadcast broadcasts an `@`-pinned predict_linear
// window rw across the request's step grid, as [wrapRangeWindowAtBroadcast]
// broadcasts any other pinned range function, with the same output columns.
// The window's samples stay pinned, but Prometheus fits them again at every
// evaluation instant, with that instant as the intercept time, so each step
// forecasts from its own fit rather than sharing one value: rw projects its
// samples, and chplan.FnPromPredictLinearGrid fits them at every grid
// instant in one pass per series. name is projected as the MetricName
// column, or nil to omit it.
func wrapPredictLinearAtBroadcast(rw *chplan.RangeWindow, ctx lowerCtx, s schema.Metrics, name chplan.Expr) chplan.Node {
	rw.PredictLinearPairsColumn = predictLinearPairsColumn
	var horizon chplan.Expr
	if len(rw.ScalarExprs) == 1 {
		horizon = rw.ScalarExprs[0]
	} else {
		horizon = &chplan.LitFloat{V: rw.Scalars[0]}
	}
	points := &chplan.FuncCall{Fn: chplan.FnPromPredictLinearGrid, Args: []chplan.Expr{
		&chplan.ColumnRef{Name: predictLinearPairsColumn},
		horizon,
		&chplan.LitInt{V: ctx.start.UnixNano()},
		&chplan.LitInt{V: ctx.end.UnixNano()},
		&chplan.LitInt{V: ctx.step.Nanoseconds()},
	}}
	inner := make([]chplan.Projection, 0, 3)
	outer := make([]chplan.Projection, 0, 5)
	if name != nil {
		inner = append(inner, chplan.Projection{Expr: name, Alias: s.MetricNameColumn})
		outer = append(outer, chplan.Projection{Expr: &chplan.ColumnRef{Name: s.MetricNameColumn}, Alias: s.MetricNameColumn})
	}
	inner = append(inner,
		chplan.Projection{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
		chplan.Projection{
			Expr:  &chplan.FuncCall{Fn: chplan.FnArrayJoin, Args: []chplan.Expr{points}},
			Alias: predictLinearPointColumn,
		})
	point := func(pos int64) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnTupleElement, Args: []chplan.Expr{
			&chplan.ColumnRef{Name: predictLinearPointColumn}, &chplan.LitInt{V: pos},
		}}
	}
	outer = append(
		outer,
		chplan.Projection{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
		chplan.Projection{Expr: point(predictLinearPointAnchor), Alias: chplan.RangeWindowAnchorColumn},
		chplan.Projection{Expr: point(predictLinearPointAnchor), Alias: s.TimestampColumn},
		chplan.Projection{Expr: point(predictLinearPointForecast), Alias: s.ValueColumn},
	)
	return &chplan.Project{
		Roles:       metricRoles(s),
		Input:       &chplan.Project{Input: rw, Projections: inner},
		Projections: outer,
	}
}

// instantPredictLinearShift returns the milliseconds from the right edge of
// an instant predict_linear window, anchored by a, to the evaluation instant.
//
// Reference Prometheus's funcPredictLinear fits its regression with the
// evaluation instant as the intercept time (`linearRegression(samples.Floats,
// enh.Ts)`), whatever `@` and `offset` did to the window: they only choose
// which samples it holds. The windowed-array emitter anchors the window at
// its right edge, `anchor - offset`, so the intercept time sits the distance
// between the two past that anchor. Without a pin the evaluation instant is
// the anchor and the distance is the offset. With a pin it is the request's
// evaluation instant, in milliseconds as Prometheus's own timestamps are, or
// ClickHouse's now64(9) for a lowering that carries none.
func instantPredictLinearShift(a evalAnchor, ctx lowerCtx) chplan.Expr {
	switch {
	case !a.anchored() || a.End().Equal(ctx.end):
		return offsetMillisExpr(a.Offset)
	case ctx.end.IsZero():
		return &chplan.Binary{
			Op:    chplan.OpSub,
			Left:  &chplan.FuncCall{Fn: chplan.FnToUnixMillis, Args: []chplan.Expr{chplan.NowNano()}},
			Right: &chplan.FuncCall{Fn: chplan.FnToUnixMillis, Args: []chplan.Expr{windowRightBoundExpr(a)}},
		}
	}
	edgeMillis := a.End().UnixMilli() - promDurationMilliseconds(a.Offset)
	return &chplan.LitInt{V: ctx.end.UnixMilli() - edgeMillis}
}

// offsetMillisExpr renders an `offset` as the milliseconds it moves a
// window's right edge before the evaluation instant, at Prometheus's
// millisecond resolution.
func offsetMillisExpr(offset time.Duration) chplan.Expr {
	return &chplan.LitInt{V: promDurationMilliseconds(offset)}
}

// shiftPredictLinearIntercept moves the intercept time the predict_linear
// window rw fits its regression at by byMillis milliseconds past where it
// was, folding two literal shifts into one; a zero literal leaves rw
// untouched.
func shiftPredictLinearIntercept(rw *chplan.RangeWindow, byMillis chplan.Expr) {
	lit, isLit := byMillis.(*chplan.LitInt)
	switch prior, priorLit := rw.PredictLinearInterceptShift.(*chplan.LitInt); {
	case isLit && lit.V == 0:
		return
	case rw.PredictLinearInterceptShift == nil:
		rw.PredictLinearInterceptShift = byMillis
	case isLit && priorLit:
		rw.PredictLinearInterceptShift = &chplan.LitInt{V: prior.V + lit.V}
	default:
		rw.PredictLinearInterceptShift = &chplan.Binary{Op: chplan.OpAdd, Left: rw.PredictLinearInterceptShift, Right: byMillis}
	}
}

// lowerHoltWinters handles `holt_winters(v range-vector, sf scalar, tf
// scalar)`: applies double-exponential (Holt-Winters) smoothing to the
// samples in the lookback window and returns the smoothed value at the
// window's anchor.
//
// IR: a RangeWindow with Func="holt_winters" and Scalars=[sf, tf], or
// ScalarExprs=[sfExpr, tfExpr] when either factor is computed. The chsql
// emitter renders the recurrence as an arrayFold over the windowed array.
//
// Factor domain: reference Prometheus's funcDoubleExponentialSmoothing
// requires 0 < sf < 1 and 0 < tf < 1, and errors the QUERY when a factor
// falls outside while it evaluates a series. Both the literal and the
// computed spelling run that rule — see [holtWintersFactors] — so
// `double_exponential_smoothing(v[5m], scalar(x), 0.3)` with an
// out-of-domain x fails the query exactly as the literal `1.5` does,
// rather than answering with NaN, and neither fails a query whose range
// argument matches nothing.
func lowerHoltWinters(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if len(c.Args) != 3 {
		return nil, fmt.Errorf("promql: holt_winters expects 3 arguments, got %d", len(c.Args))
	}
	sf, tf, sfExpr, tfExpr, err := holtWintersFactors(c.Args[0], c.Args[1], c.Args[2], s, ctx)
	if err != nil {
		return nil, err
	}
	ms, vs, err := matrixAndSelector(c, c.Args[0])
	if err != nil {
		return nil, err
	}
	// Reference Prometheus's funcDoubleExponentialSmoothing reads only the
	// window's float samples and answers an empty vector — no error —
	// when the window holds exclusively histogram samples; see
	// [dropExpHistogramSamplesForRangeVector].
	if node, matched, err := dropExpHistogramSamplesForRangeVector(ms, s, ctx); matched {
		return node, err
	}

	anchor, err := anchorFromSelector(vs, ctx)
	if err != nil {
		return nil, err
	}
	vsNoModifier := *vs
	vsNoModifier.Timestamp = nil
	vsNoModifier.OriginalOffset = 0
	vsNoModifier.Offset = 0
	vsNoModifier.StartOrEnd = 0
	rangeCtx := ctx
	rangeCtx.inRangeVector = true
	inner, err := lowerVectorSelector(&vsNoModifier, s, rangeCtx)
	if err != nil {
		return nil, err
	}
	rw := &chplan.RangeWindow{
		Input: inner,
		// Use the canonical "holt_winters" name in the IR regardless
		// of whether the source query used the legacy name or the new
		// `double_exponential_smoothing` alias — the emitter switches
		// on the IR name only.
		Func:            fnHoltWinters,
		Range:           ms.Range,
		End:             anchor.End(),
		Offset:          anchor.Offset,
		TimestampColumn: s.TimestampColumn,
		ValueColumn:     s.ValueColumn,
		GroupBy:         []chplan.Expr{&chplan.ColumnRef{Name: s.AttributesColumn}},
	}
	bindHoltWintersFactors(rw, sf, tf, sfExpr, tfExpr)
	switch rangeGridShapeFor(vs, ctx) {
	case gridFanout:
		// Fan across the request's step grid so each anchor in
		// [start, end] emits its own per-window smoothed value.
		applyStepGridFanout(rw, ctx)
	case gridBroadcast:
		// `@`-pinned: smooth the pinned window once, broadcast the
		// per-series result across the grid.
		return wrapRangeWindowAtBroadcast(rw, ctx, s, nil, &chplan.ColumnRef{Name: s.ValueColumn}), nil
	case gridSingleAnchor:
	}
	return rw, nil
}

// holtWintersFactors resolves the smoothing and trend arguments of
// `double_exponential_smoothing` (and its legacy `holt_winters`
// spelling) to either a literal pair (sf, tf — both scalar-foldable) or
// a computed pair (sfExpr, tfExpr — scalar-subquery expressions). The
// two forms are mutually exclusive per factor slot, but the RangeWindow
// carries the pair as a unit, so ONE computed factor promotes BOTH to
// the expression binding: [chplan.RangeWindow.ScalarExprs] is positional
// and the emitter reads index 0 as sf and index 1 as tf.
//
// The factor domain is [holtWintersFactorDomain], applied where reference
// applies it: funcDoubleExponentialSmoothing checks the factors only when
// it evaluates a series, which it does at a step whose window holds at
// least one sample of that series, and it checks both at that step,
// smoothing factor first. A query whose range argument matches nothing
// therefore answers empty whatever its factors, and an out-of-domain
// factor fails the query as soon as one series is evaluated. See
// [registerHoltWintersFactorsGuard] for the guard that judges it.
//
// Shared by [lowerHoltWinters] (matrix-selector argument) and
// threadOuterRangeFnScalars (subquery argument) so the two argument
// forms cannot drift apart; rangeArg is the call's range-vector argument.
func holtWintersFactors(rangeArg, sfArg, tfArg parser.Expr, s schema.Metrics, ctx lowerCtx) (sf, tf float64, sfExpr, tfExpr chplan.Expr, err error) {
	sf, okSf := tryScalarLiteral(sfArg)
	tf, okTf := tryScalarLiteral(tfArg)
	if !okSf || !okTf {
		// At least one factor is computed: lower BOTH into the expression
		// slots so the positional ScalarExprs pair stays complete. A
		// literal alongside a computed sibling lowers through the same
		// scalar-argument path, which folds it straight back to a literal.
		// A chplan.RangeWindow scalar argument is evaluated inside the
		// windowed-array emitter, whose scope carries the window's own
		// arrays rather than a per-row evaluation anchor, so the value
		// binds once per statement here.
		//
		// Lowered before the factor guard below is registered: reference
		// evaluates each factor expression before the function body checks
		// either factor, so a guard nested inside a factor (registered by
		// this lowering) runs first.
		if sfExpr, err = lowerScalarArg(sfArg, s, ctx.withPinnedScalars()); err != nil {
			return 0, 0, nil, nil, err
		}
		if tfExpr, err = lowerScalarArg(tfArg, s, ctx.withPinnedScalars()); err != nil {
			return 0, 0, nil, nil, err
		}
	}
	factors := []holtWintersFactorArg{
		{kind: holtWintersSmoothingFactor, arg: sfArg, literal: sf, isLiteral: okSf},
		{kind: holtWintersTrendFactor, arg: tfArg, literal: tf, isLiteral: okTf},
	}
	if err := registerHoltWintersFactorsGuard(factors, rangeArg, s, ctx); err != nil {
		return 0, 0, nil, nil, err
	}
	if okSf && okTf {
		return sf, tf, nil, nil, nil
	}
	return 0, 0, sfExpr, tfExpr, nil
}

// holtWintersFactorArg is one factor argument of double_exponential_smoothing.
type holtWintersFactorArg struct {
	kind holtWintersFactorKind
	arg  parser.Expr
	// literal is the factor's value when isLiteral.
	literal   float64
	isLiteral bool
}

// holtWintersFactorsGuardName names the guard [registerHoltWintersFactorsGuard]
// registers.
const holtWintersFactorsGuardName = "double_exponential_smoothing sf, tf"

// registerHoltWintersFactorsGuard registers the ONE [ScalarGuard] that
// judges both factors of a double_exponential_smoothing call, in the
// order factors lists them, per evaluated step: the statement projects
// each factor at each step as a row named by its symbol, and
// [holtWintersFactorsDomain] judges the rows step by step.
//
//   - With an out-of-domain literal factor, every evaluated step rejects,
//     so the guard projects the factors at the evaluated steps only
//     ([holtWintersFactorsPlan] with the range argument): it rejects
//     exactly when a series is evaluated.
//   - Otherwise, when a factor is computed, the guard projects the
//     computed factors at every step, the cheap check every in-domain
//     query passes, and confirms a rejection against both factors at the
//     evaluated steps before failing the query ([ScalarGuard.Confirm]).
//     The cheap check leaves out an in-domain literal, which cannot fail.
//     Both factors share the domain (0, 1), so its verdict does not
//     depend on which factor a value belongs to; the error the query
//     fails with comes from the confirming statement, which projects both
//     in reference's order.
//   - Two in-domain literals need no guard.
//
// A lowering without a guard sink cannot defer the check to execution,
// so it rejects an out-of-domain literal on the spot.
func registerHoltWintersFactorsGuard(factors []holtWintersFactorArg, rangeArg parser.Expr, s schema.Metrics, ctx lowerCtx) error {
	computed := false
	var literalErr error
	for _, f := range factors {
		if !f.isLiteral {
			computed = true
			continue
		}
		if literalErr == nil {
			literalErr = holtWintersFactorDomain(f.kind, []float64{f.literal})
		}
	}
	if ctx.guards == nil {
		return literalErr
	}
	if literalErr == nil && !computed {
		return nil
	}
	evaluated, err := holtWintersFactorsPlan(factors, rangeArg, s, ctx)
	if err != nil {
		return err
	}
	guard := ScalarGuard{Name: holtWintersFactorsGuardName, Plan: evaluated, Check: holtWintersFactorsDomain}
	if literalErr == nil {
		guard.Confirm = evaluated
		computedFactors := slices.DeleteFunc(slices.Clone(factors), func(f holtWintersFactorArg) bool { return f.isLiteral })
		if guard.Plan, err = holtWintersFactorsPlan(computedFactors, nil, s, ctx); err != nil {
			return err
		}
	}
	appendScalarGuard(ctx.guards, guard)
	return nil
}

// holtWintersFactorsPlan projects every factor at every step, as one row
// per factor named by its symbol, in canonical Sample shape. With a
// range argument it keeps only the steps reference evaluates
// double_exponential_smoothing over it at:
//
//	<factor rows> and on() count(count_over_time(rangeArg))
//
// Reference's engine evaluates a range function for a series at a step
// only when the series has a sample in that step's window, and
// count_over_time answers a series at exactly those steps, so the count
// has a row at a step exactly when at least one series is evaluated. The
// count is read once for all the factors.
func holtWintersFactorsPlan(factors []holtWintersFactorArg, rangeArg parser.Expr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	guardCtx := scalarGuardCtx(ctx)
	rows := make([]chplan.Node, 0, len(factors))
	for _, f := range factors {
		value, err := lowerScalarArg(f.arg, s, guardCtx)
		if err != nil {
			return nil, err
		}
		rows = append(rows, namedSyntheticScalarVector(f.kind.symbol, value, s, ctx))
	}
	plan := rows[0]
	if len(rows) > 1 {
		// The rows are re-projected over the union so the statement is
		// one SELECT, as every other statement the executor runs is.
		plan = &chplan.Project{
			Roles: metricRoles(s),
			Input: &chplan.UnionAll{Inputs: rows},
			Projections: []chplan.Projection{
				{Expr: &chplan.ColumnRef{Name: s.MetricNameColumn}, Alias: s.MetricNameColumn},
				{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
				{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
				{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
			},
		}
	}
	if rangeArg == nil {
		return plan, nil
	}
	evaluated, err := lowerScalarVectorArg(&parser.AggregateExpr{
		Op:   parser.COUNT,
		Expr: &parser.Call{Func: parser.Functions[countOverTimeWindowFn], Args: parser.Expressions{rangeArg}},
	}, s, guardCtx)
	if err != nil {
		return nil, err
	}
	return &chplan.VectorSetOp{
		Left:             plan,
		Right:            evaluated,
		Op:               chplan.VectorSetAnd,
		Match:            chplan.VectorMatch{On: true},
		StepAligned:      ctx.step > 0,
		MetricNameColumn: s.MetricNameColumn,
		AttributesColumn: s.AttributesColumn,
		TimestampColumn:  s.TimestampColumn,
		ValueColumn:      s.ValueColumn,
	}, nil
}

// bindHoltWintersFactors writes the factor pair [holtWintersFactors]
// resolved onto the RangeWindow, choosing the literal Scalars slot or
// the computed ScalarExprs slot. Extracted so the matrix-selector and
// subquery lowerings bind the IR identically.
func bindHoltWintersFactors(rw *chplan.RangeWindow, sf, tf float64, sfExpr, tfExpr chplan.Expr) {
	if sfExpr != nil {
		rw.ScalarExprs = []chplan.Expr{sfExpr, tfExpr}
		rw.Scalars = nil
		return
	}
	rw.Scalars = []float64{sf, tf}
	rw.ScalarExprs = nil
}

// lowerQuantileOverTime handles `quantile_over_time(phi, v[range])`:
// PromQL's range-vector quantile reducer with phi as a scalar-literal
// first argument and the range vector as the second. CH emits it as
// `quantile(phi)(window_vals)` inside the standard windowed-array
// idiom.
//
// IR: a RangeWindow with Func="quantile_over_time" and
// Scalars=[phi]. The chsql emitter switches on Func and reads
// Scalars[0] for the quantile parameter.
//
// Out-of-range phi: PromQL's funcQuantileOverTime delegates to the
// shared `quantile()` helper, which returns -Inf for phi < 0 and +Inf
// for phi > 1 (see prometheus/promql/quantile.go). ClickHouse's
// `quantile` aggregate rejects phi outside [0, 1], so the lowerer
// detects the out-of-range case at compile time, builds the
// RangeWindow with phi clamped to a valid sentinel (0.5 — the actual
// computed value is discarded), and post-Projects the Value column to
// +Inf / -Inf. The empty-window branch still produces NaN per Prom
// semantics (matching the unconditional `if(length(...) > 0, ..., nan)`
// the emitter already writes).
func lowerQuantileOverTime(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if len(c.Args) != 2 {
		return nil, fmt.Errorf("promql: quantile_over_time expects 2 arguments, got %d", len(c.Args))
	}
	var (
		phi     float64
		phiOK   bool
		phiExpr chplan.Expr
	)
	if v, ok := tryScalarLiteral(c.Args[0]); ok {
		phi, phiOK = v, true
	} else {
		// Computed phi (`quantile_over_time(scalar(x), v[r])`): bind
		// phi as a scalar-subquery expression on
		// RangeWindow.ScalarExprs. The emitter switches to a manual
		// arraySort interpolation (Prom's quantile() formula) with the
		// NaN / out-of-range domain rules resolved at runtime — CH's
		// parameterised `quantile(<literal>)` arrayReduce spelling
		// can't bind a computed parameter.
		// A chplan.RangeWindow scalar argument is evaluated inside the
		// windowed-array emitter, whose scope carries the window's own arrays
		// rather than a per-row evaluation anchor, so the value binds once per
		// statement here.
		computed, err := lowerScalarArg(c.Args[0], s, ctx.withPinnedScalars())
		if err != nil {
			return nil, err
		}
		phiExpr = computed
	}
	ms, vs, err := matrixAndSelector(c, c.Args[1])
	if err != nil {
		return nil, err
	}
	// Reference Prometheus's funcQuantileOverTime checks the window's
	// float-sample count BEFORE it even looks at phi, and answers an
	// empty vector — no error, no out-of-range-phi annotation — when the
	// window holds exclusively histogram samples; see
	// [dropExpHistogramSamplesForRangeVector].
	if node, matched, err := dropExpHistogramSamplesForRangeVector(ms, s, ctx); matched {
		return node, err
	}

	anchor, err := anchorFromSelector(vs, ctx)
	if err != nil {
		return nil, err
	}
	vsNoModifier := *vs
	vsNoModifier.Timestamp = nil
	vsNoModifier.OriginalOffset = 0
	vsNoModifier.Offset = 0
	vsNoModifier.StartOrEnd = 0
	rangeCtx := ctx
	rangeCtx.inRangeVector = true
	inner, err := lowerVectorSelector(&vsNoModifier, s, rangeCtx)
	if err != nil {
		return nil, err
	}

	window := &chplan.RangeWindow{
		Input:           inner,
		Func:            fnQuantileOverTime,
		Range:           ms.Range,
		End:             anchor.End(),
		Offset:          anchor.Offset,
		TimestampColumn: s.TimestampColumn,
		ValueColumn:     s.ValueColumn,
		GroupBy:         []chplan.Expr{&chplan.ColumnRef{Name: s.AttributesColumn}},
	}

	// Literal phi: detect compile-time out-of-range phi. PromQL's
	// quantile() returns -Inf for phi<0, +Inf for phi>1, NaN for NaN.
	// For an OUT-OF-RANGE / NaN literal the inner aggregate is fed a
	// safe sentinel phi (0.5 — value discarded) and the Value column is
	// post-Projected to the PromQL-spec constant; empty windows still
	// produce `nan` via the emitter's length-guarded `if`.
	//
	// For an IN-RANGE literal phi we route through the SAME exact
	// arraySort + linear-interpolation branch the computed-phi path
	// uses (RangeWindow.ScalarExprs), materialising phi as a LitFloat.
	// This replaces CH's approximate t-digest `quantile()` aggregate —
	// which diverges from reference PromQL on larger windows — with
	// Prometheus's exact `quantile()` formula (rank = phi*(N-1), linear
	// interpolation between the two nearest ranks). The emitter's
	// multiIf domain guards (isNaN / <0 / >1) are constant-folded by CH
	// for the literal; the single-sample window falls out naturally
	// (rank=0 → sorted[0]).
	//
	// Computed phi: the emitter's ScalarExprs path embeds the runtime
	// domain rules (multiIf over isNaN / <0 / >1) directly in the
	// per-window value expression, so no post-Project is needed.
	var (
		infValue     float64
		replaceValue bool
	)
	if phiOK {
		infValue, replaceValue = outOfRangePhiInf(phi)
		if replaceValue {
			// Out-of-range / NaN literal: feed a safe sentinel to the
			// inner aggregate and fold the spec value via post-Project.
			window.Scalars = []float64{0.5}
		} else {
			// In-range literal: exact interpolation via ScalarExprs.
			window.ScalarExprs = []chplan.Expr{&chplan.LitFloat{V: phi}}
		}
	} else {
		window.ScalarExprs = []chplan.Expr{phiExpr}
	}
	// The Value column the output carries: the window's own quantile, or
	// the PromQL-spec ±Inf / NaN constant for an out-of-range literal phi
	// (the sentinel-phi window still decides WHICH series exist, only its
	// computed value is discarded).
	value := chplan.Expr(&chplan.ColumnRef{Name: s.ValueColumn})
	if replaceValue {
		value = &chplan.LitFloat{V: infValue}
	}
	switch rangeGridShapeFor(vs, ctx) {
	case gridFanout:
		// Fan across the request's step grid so each anchor in
		// [start, end] emits its own per-window quantile.
		applyStepGridFanout(window, ctx)
	case gridBroadcast:
		// `@`-pinned: one quantile over the pinned window, broadcast
		// across the grid. The value substitution folds into the
		// broadcast projection rather than going through
		// projectValueOverInner, which has no branch for that shape.
		return wrapRangeWindowAtBroadcast(window, ctx, s, nil, value), nil
	case gridSingleAnchor:
	}
	if !replaceValue {
		return window, nil
	}
	return projectValueOverInner(window, s, derivedSampleProjectionLayout(window), func(sampleRoleRefs) chplan.Expr { return value }), nil
}

// outOfRangePhiInf reports whether phi falls outside PromQL's valid
// quantile range [0, 1] and returns the PromQL-spec replacement value:
//
//   - phi < 0  → (-Inf, true)
//   - phi > 1  → (+Inf, true)
//   - NaN       → (NaN,  true)   (mirrors Prom's `quantile()` helper)
//   - otherwise → (0,    false)
//
// Callers fold a `true` result into a post-Project on the aggregate /
// range-window output so CH's `quantile()` aggregate never sees an
// out-of-range phi (CH errors on phi outside [0, 1]). The two phi-
// taking call sites — `quantile_over_time(phi, v[range])` and
// `quantile(phi, V)` aggregator — share this single fold.
func outOfRangePhiInf(phi float64) (float64, bool) {
	switch {
	case math.IsNaN(phi):
		return math.NaN(), true
	case phi < 0:
		return math.Inf(-1), true
	case phi > 1:
		return math.Inf(+1), true
	}
	return 0, false
}

// matrixAndSelector extracts the *parser.MatrixSelector and inner
// *parser.VectorSelector from a function call's first arg, with the
// canonical error messages the other range-vector functions use.
func matrixAndSelector(c *parser.Call, arg parser.Expr) (*parser.MatrixSelector, *parser.VectorSelector, error) {
	arg = peelWrappers(arg)
	ms, ok := arg.(*parser.MatrixSelector)
	if !ok {
		return nil, nil, fmt.Errorf("promql: %s first argument must be a range-vector selector, got %T",
			c.Func.Name, arg)
	}
	vs, ok := ms.VectorSelector.(*parser.VectorSelector)
	if !ok {
		return nil, nil, fmt.Errorf("promql: matrix selector's inner must be a VectorSelector, got %T",
			ms.VectorSelector)
	}
	return ms, vs, nil
}

// rangeVectorFloatOnlyDropFuncs is the subset of range-vector reducers
// dispatched through lowerRangeVectorCall's GENERIC fallthrough (i.e. not
// predict_linear / holt_winters / quantile_over_time, which each resolve
// their MatrixSelector argument at their own call site) whose reference
// window walk (tsouza/prometheus's promql/functions.go) reads Point.F
// exclusively and answers an empty vector — no error, no annotation —
// when the lookback window holds only histogram samples: funcDeriv and
// varianceOverTime (stddev_over_time / stdvar_over_time, via
// funcStddevOverTime / funcStdvarOverTime) both early-return `enh.Out, nil`
// on `len(samples.Floats) == 0`. mad_over_time's funcMadOverTime does the
// identical `len(samples.Floats) == 0` early return. compareOverTime
// (min_over_time / max_over_time, and — cerberus issue #2482 — their
// timestamp-reporting siblings ts_of_max_over_time / ts_of_min_over_time,
// which route through the SAME compareOverTime with returnTimestamp=true)
// does too — verified directly against tsouza/prometheus's
// promql/functions.go (cerberus issues #2480 and #2482): `if
// len(samples.Floats) == 0 { return enh.Out, nil }` runs before
// compareOverTime ever looks at samples.Histograms, so an all-histogram
// window answers empty exactly like the other five here, regardless of
// whether the caller wants the extreme VALUE or its TIMESTAMP.
//
// last_over_time / first_over_time are deliberately EXCLUDED: reference
// Prometheus (funcLastOverTime / funcFirstOverTime) reads the window's
// raw H/F Point directly and PRESERVES a histogram sample rather than
// dropping it, so admitting them here would silently discard a value
// Prom actually returns — they get their own histogram-passthrough
// lowering in histogram_native_last_first_over_time.go instead. rate /
// increase / delta / irate / idelta / changes / resets / sum_over_time /
// avg_over_time never reach this generic path for a histogram selector at
// all: lowerRoot's earlier histogram-valued recognisers
// (histogram_native_range_fn.go, histogram_native_over_time.go,
// histogram_native_resets.go) claim those shapes first. count_over_time /
// present_over_time are ALSO excluded — reference's funcCountOverTime /
// funcPresentOverTime (aggrOverTime) never guard on
// `len(samples.Floats) == 0` at all, so an all-histogram window answers a
// non-empty count / presence value, not empty; the DROP treatment here
// would be wrong for them, so they get their own windowed-count lowering
// in histogram_native_count_present_over_time.go (cerberus issue #2480).
var rangeVectorFloatOnlyDropFuncs = map[string]bool{
	"deriv":               true,
	"mad_over_time":       true,
	"stddev_over_time":    true,
	"stdvar_over_time":    true,
	"min_over_time":       true,
	"max_over_time":       true,
	"ts_of_max_over_time": true,
	"ts_of_min_over_time": true,
	fnIntegral:            true,
}

// dropExpHistogramSamplesForRangeVector recognises a range-vector
// reducer's MatrixSelector argument as a bare exp-histogram selector and,
// if so, answers the canonical drop-and-empty plan
// [dropExpHistogramSamples] wraps: reference Prometheus's float-only
// range-vector reducers read only the window's float samples and answer
// an empty vector — never an error — when the window holds exclusively
// histogram samples (see [rangeVectorFloatOnlyDropFuncs] and the
// predict_linear / double_exponential_smoothing / quantile_over_time
// call sites in this file for the per-function evidence).
//
// matched is false whenever ms's inner selector is not itself an
// exp-histogram-valued shape, in which case callers fall through to
// their ordinary lowering unchanged.
func dropExpHistogramSamplesForRangeVector(ms *parser.MatrixSelector, s schema.Metrics, ctx lowerCtx) (node chplan.Node, matched bool, err error) {
	hist, ok, err := lowerExpHistogramValuedShape(ms.VectorSelector, s, ctx)
	if !ok {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	return dropExpHistogramSamples(hist, s), true, nil
}
