package promql

import (
	"fmt"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// defaultSubqueryStep is the step cerberus substitutes when a subquery
// omits an explicit `step` (`expr[5m:]`). Prom defines empty-step
// semantics as "use the engine's eval step"; cerberus doesn't thread
// that through lowering, so we hardcode 1m, which matches Prom's
// default eval step.
const defaultSubqueryStep = time.Minute

// lowerSubquery handles `<expr>[<range>:<step>]`. Supports VectorSelector
// inners (`up[5m:1m]`), inner Call shapes (`rate(m[5m])[1h:5m]`), and
// outer range-vector functions over a subquery
// (`max_over_time(...)[1h:5m]`) via the switch below.
//
// The lowered shape is a matrix-mode RangeWindow with Identity=true
// (the "last value in window" emission). Each anchor across
// `[End-OuterRange, End]` evaluates the inner selector by picking the
// last sample whose timestamp falls within `[anchor-Step, anchor]`.
func lowerSubquery(e *parser.SubqueryExpr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	ctx = ctx.atNode(e)
	if e.Range <= 0 {
		return nil, fmt.Errorf("promql: subquery range must be positive, got %s", e.Range)
	}
	if e.Step < 0 {
		return nil, fmt.Errorf("promql: subquery step must be positive, got %s", e.Step)
	}
	step := e.Step
	if step == 0 {
		step = defaultSubqueryStep
	}
	if ev, ok := ctx.domain.isolation(e); ok {
		return lowerIsolatedSubquery(e, ev, step, s, ctx)
	}

	// A subquery's inner expression is re-evaluated at every one of its own
	// grid anchors — the identical thing a query's own root is evaluated
	// once at — so it gets the identical first chance at histogram-native
	// routing lowerRoot gives a query's root, before any of the
	// lowerSubqueryOver* helpers below fall back to their own generic
	// lowering entry point (cerberus issue #2543). See
	// [lowerHistogramNativeSubqueryInner]'s own doc for the shapes this
	// covers and why none of them needed a per-helper change.
	if plan, matched, err := lowerHistogramNativeSubqueryInner(e, step, s, ctx); matched {
		return plan, err
	}
	if plan, matched, err := lowerSubqueryInnerInContext(e, step, s, ctx); matched {
		return plan, err
	}

	switch inner := e.Expr.(type) {
	case *parser.VectorSelector:
		return lowerSubqueryOverVectorSelector(e, inner, step, s, ctx)
	case *parser.Call:
		return lowerSubqueryOverCall(e, inner, step, s, ctx)
	case *parser.ParenExpr:
		// `(<expr>)[5m:1m]` — unwrap and retry with the same subquery.
		// Build a synthetic SubqueryExpr around the inner expr so the
		// modifiers + range/step are preserved.
		inner2 := *e
		inner2.Expr = inner.Expr
		return lowerSubquery(&inner2, s, ctx)
	case *parser.AggregateExpr:
		return lowerSubqueryOverAggregate(e, inner, step, s, ctx)
	case *parser.BinaryExpr:
		return lowerSubqueryOverBinary(e, inner, step, s, ctx)
	case *parser.UnaryExpr:
		return lowerSubqueryOverUnary(e, inner, step, s, ctx)
	case *parser.SubqueryExpr:
		return lowerSubqueryOverSubquery(e, inner, step, s, ctx)
	}
	return nil, fmt.Errorf("promql: subquery over %T is unsupported", e.Expr)
}

// lowerSubqueryInnerInContext lowers the inner expression of sub at sub's
// own grid ([subqueryGridCtx]) when that expression carries evaluation
// context of its own: an `@` pin (a literal, `@ start()` or `@ end()`), an
// offset, or a nested subquery anywhere below sub.
//
// Prometheus evaluates the inner expression of a subquery as an instant
// query at every step of the subquery's grid, and each node below carries
// its own modifiers into that evaluation (setOffsetForAtModifier and
// subqueryTimes, mirrored in prom_at_offset.go): a pin fixes the node's
// instant whatever the step, an offset moves it, and a nested subquery
// lays its own step-aligned grid back from each step it is evaluated at.
// The grid lowering hands the inner expression a range-mode context whose
// steps are exactly sub's grid, so the ordinary range-mode lowering
// applies every one of those rules, as it does for a range query.
//
// The per-shape lowerings below it ([lowerSubqueryOverVectorSelector],
// [lowerSubqueryOverCall], [lowerSubqueryOverCallSubquery]) fold the inner
// expression into one window anchored at sub's own anchor. That fold is
// exact only for an inner expression with no context of its own: it
// drops the inner modifiers and widens a nested subquery across the
// outer range instead of anchoring it at each outer step.
//
// matched is false when the inner expression carries no context, when no
// eval anchor exists ([subqueryGridUnavailable]), and when any node of the
// inner lowering may carry histogram rows ([subtreeMayContainHistograms]),
// whose compositions the histogram-native per-shape lowerings own.
func lowerSubqueryInnerInContext(sub *parser.SubqueryExpr, step time.Duration, s schema.Metrics, ctx lowerCtx) (chplan.Node, bool, error) {
	if !carriesEvalContext(sub.Expr) {
		return nil, false, nil
	}
	inner, state, err := lowerSubqueryInnerOnGrid(sub, step, ctx, func(grid lowerCtx) (chplan.Node, error) {
		return lower(sub.Expr, s, grid)
	})
	if err != nil {
		return nil, true, err
	}
	if state == subqueryGridUnavailable || subtreeMayContainHistograms(inner) {
		return nil, false, nil
	}
	return subqueryAnchorShape(inner, s), true, nil
}

// subtreeMayContainHistograms reports whether n may carry histogram rows
// ([rowsMayContainHistograms]) or any node below it, including one reached
// through an expression, carries histogram or mixed rows. A float-valued
// call over a histogram subquery, such as count_over_time, answers floats
// while its input does not. Below the root, only a schema that names a
// histogram payload counts: a raw scan or a grid has no sample schema yet.
func subtreeMayContainHistograms(n chplan.Node) bool {
	if rowsMayContainHistograms(n) {
		return true
	}
	found := false
	chplan.WalkDeep(n, func(c chplan.Node) bool {
		switch chplan.LiveSampleKind(c) {
		case chplan.SampleKindHistogram, chplan.SampleKindMixed:
			found = true
		}
		return !found
	})
	return found
}

// carriesEvalContext reports whether e holds a node that fixes or moves
// its own evaluation instant: a selector or subquery with an `@` pin or an
// offset, or any subquery, which lays its own grid back from the instant
// it is evaluated at.
func carriesEvalContext(e parser.Expr) bool {
	found := false
	parser.Inspect(e, func(node parser.Node, _ []parser.Node) error {
		switch n := node.(type) {
		case *parser.VectorSelector:
			found = found || pinned(n.Timestamp, n.StartOrEnd) || n.OriginalOffset != 0
		case *parser.SubqueryExpr:
			found = true
		}
		return nil
	})
	return found
}

// lowerSubqueryInnerOnGrid lowers the inner expression of sub with
// lowerInner at sub's own grid ([subqueryGridCtx]). The returned state
// tells the caller what it got: no node when the grid is unavailable, and
// a node capped to answer no rows ([emptySubqueryGrid]) when the grid
// holds no step.
func lowerSubqueryInnerOnGrid(
	sub *parser.SubqueryExpr,
	step time.Duration,
	ctx lowerCtx,
	lowerInner func(grid lowerCtx) (chplan.Node, error),
) (chplan.Node, subqueryGridState, error) {
	grid, state, err := subqueryGridCtx(sub, step, ctx)
	if err != nil || state == subqueryGridUnavailable {
		return nil, state, err
	}
	inner, err := lowerInner(grid)
	if err != nil {
		return nil, state, err
	}
	if err := requireMixedPlanPolicy(inner, mixedSubqueryFamily, mixedBespoke); err != nil {
		return nil, state, err
	}
	if state == subqueryGridEmpty {
		inner = emptySubqueryGrid(inner)
	}
	return inner, state, nil
}

// lowerHistogramNativeSubqueryInner tries [lowerHistogramNativeRoot]'s
// entire histogram-native recognizer chain against sub's OWN inner
// expression, evaluated at the subquery's own per-anchor grid
// ([subqueryGridCtx]) rather than the raw sample stream every
// lowerSubqueryOver* helper otherwise falls back to (cerberus issue
// #2543).
//
// It composes with the SAME machinery a non-subquery histogram-native
// query already uses in range mode: every histogram-native lowering
// ([lowerExpHistogramBare] and its siblings) fans its own output across
// ctx.start/ctx.end/ctx.step whenever they are set ([rangeGridShapeFor]),
// and [subqueryGridCtx] sets exactly those three fields to the
// subquery's OWN anchor grid. The histogram-native result therefore
// already carries one row per (series, subquery anchor) with no further
// RangeWindow wrap needed — unlike the Sample-shape siblings
// [wrapSubqueryIdentity] windows, which start from an UNBOUNDED raw
// selector and need the wrapper to do the per-anchor windowing itself.
// This mirrors [lowerExpHistogramRangeFnOverSubquery]'s own existing use
// of the identical subqueryGridCtx + histogram-lowering pattern for
// `rate(<histogram-valued-subquery>)` — the OUTER-wraps-subquery
// composition; this function is its BARE (no outer wrapper) sibling.
//
// matched is false whenever sub's inner is not one of the recognized
// shapes (the caller keeps its own per-shape lowering unchanged) or when
// no eval anchor is available at all ([subqueryGridCtx] returns ok=false
// — only reachable from a bare [Lower] call with no query time threaded
// through at all; every real HTTP entry point uses [LowerAt] /
// [LowerAtRange] and always has one). A [subqueryGridCtx] error is
// likewise treated as "not matched" rather than surfaced directly: the
// caller's own per-shape lowering recomputes the identical anchor below
// and will raise the same error itself, so there is exactly one place
// that error message is spelled.
//
// When matched, plan is returned exactly as the histogram-native
// recognizer built it EXCEPT for its live sample kind:
//
//   - A histogram-valued or live mixed-`or` result is returned AS-IS.
//     Re-projecting it through [subqueryAnchorShape]'s four-column
//     Sample quartet would silently drop the nine Histogram*Column
//     outputs (or the mixed shape's discriminator column) — the exact
//     hazard [chplan.HistogramRowShape]'s own doc comment warns every
//     generic forwarder about.
//   - Anything else (including a discriminator-zero physical mixed payload,
//     the "drop" family's always-empty float quartet, or an ordinary sample)
//     gets the SAME [subqueryAnchorShape] wrap the non-histogram arithmetic
//     siblings already apply, so a wrapping outer range-vector function can
//     still read the `anchor_ts` alias.
//
// A histogram-native shape reached from an OUTER range-vector function
// wrapping this subquery (`max_over_time((m_exp_hist)[5m:1m])`) is a
// separate, deliberately unsupported composition:
// [lowerOuterRangeFnOverSubquery] rejects a [chplan.HistogramRowShape] /
// [chplan.MixedRowShape] result from this function explicitly, because
// its own RangeWindow wrapper reduces over the placeholder `Value`
// column a histogram-shaped row does not meaningfully carry.
func lowerHistogramNativeSubqueryInner(sub *parser.SubqueryExpr, step time.Duration, s schema.Metrics, ctx lowerCtx) (chplan.Node, bool, error) {
	grid, state, err := subqueryGridCtx(sub, step, ctx)
	if err != nil || state == subqueryGridUnavailable {
		return nil, false, nil
	}
	// The subquery's window spans no anchor at all: whatever the inner
	// lowers to, its row set is reference's empty matrix. Applied to the
	// inner relation (not to this function's caller's outer wrapper) so
	// an enclosing reducer still folds over an EMPTY matrix rather than
	// disappearing itself — see [emptySubqueryGrid].
	capEmpty := func(n chplan.Node) chplan.Node { return n }
	if state == subqueryGridEmpty {
		capEmpty = emptySubqueryGrid
	}

	innerExpr := sub.Expr
	// The subquery's own modifiers shadow a directly-nested selector's —
	// mirrors lowerSubqueryOverVectorSelector's identical strip, applied
	// here so a bare histogram selector under a subquery sees the same
	// anchor its Sample-shape sibling does rather than double-applying
	// its own `@`/`offset` on top of the grid subqueryGridCtx already
	// derived from the subquery's modifiers.
	if vs, ok := unwrapVectorSelector(innerExpr); ok {
		vsNoModifier, _ := stripSelectorModifierForRangeVector(vs, grid)
		innerExpr = &vsNoModifier
	}

	plan, matched, herr := lowerHistogramNativeRoot(innerExpr, s, grid)
	if matched {
		if herr != nil {
			return nil, true, herr
		}
		if err := requireMixedPlanPolicy(plan, mixedSubqueryFamily, mixedBespoke); err != nil {
			return nil, true, err
		}
		if rowsMayContainHistograms(plan) {
			return capEmpty(plan), true, nil
		}
		return subqueryAnchorShape(capEmpty(plan), s), true, nil
	}
	// The eleven-function drop-family range-vector reducer vocabulary
	// (max_over_time, min_over_time, deriv, predict_linear,
	// double_exponential_smoothing, quantile_over_time, stddev_over_time,
	// stdvar_over_time, mad_over_time, ts_of_max_over_time,
	// ts_of_min_over_time) whose OWN MatrixSelector argument is a bare
	// exp-histogram selector never reaches [lowerHistogramNativeRoot]'s
	// chain above — none of its recognisers key off a bare *parser.Call
	// wrapping a MatrixSelector, only [lowerRangeVectorCall] and the
	// three dedicated range_fns.go lowerers do, via
	// dropExpHistogramSamplesForRangeVector, and neither is reached from
	// here. Without this second check, `max_over_time(demo_latency_exp_hist[5m])[10m:1m]`
	// fell through to [lowerSubqueryOverCall]'s own generic
	// RangeWindow-reducer path, which calls lowerVectorSelector directly
	// on the bare selector with no histogram opt-in and hits
	// expHistogramSelectorRouting's catch-all rejection (cerberus issue
	// #2590) — the SUBQUERY-INNER sibling of cerberus issue #2563's
	// [lowerOuterRangeFnOverSubquery] handling for the mirror-image
	// "outer wraps subquery" composition.
	if plan, matched, err := dropFamilyRangeVectorCallOverExpHistogramSubqueryInner(innerExpr, s, grid); matched {
		if err != nil {
			return nil, true, err
		}
		return subqueryAnchorShape(capEmpty(plan), s), true, nil
	}
	return nil, false, nil
}

// dropFamilyRangeVectorCallOverExpHistogramSubqueryInner recognises a
// SUBQUERY's own inner expression as a bare Call to one of
// [histogramSubqueryFloatOnlyDropFunc]'s eleven float-only range-vector
// reducers, wrapping a MatrixSelector argument whose selector is itself
// a bare exp-histogram metric — see
// [lowerHistogramNativeSubqueryInner]'s own doc for why this needs a
// dedicated check rather than composing through
// [lowerHistogramNativeRoot] (cerberus issue #2590).
//
// matched is false whenever expr is not such a Call, its argument count
// doesn't match the function's own arity (the caller's ordinary
// [lowerSubqueryOverCall] path then raises the identical arity error
// itself), or its MatrixSelector argument's selector is not
// exp-histogram-valued — in every case the caller falls through to its
// own unchanged lowering.
func dropFamilyRangeVectorCallOverExpHistogramSubqueryInner(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (chplan.Node, bool, error) {
	call, ok := peelWrappers(expr).(*parser.Call)
	if !ok || !histogramSubqueryFloatOnlyDropFunc(call.Func.Name) {
		return nil, false, nil
	}
	arity, matrixArg := subqueryInnerRangeFnShape(call)
	if len(call.Args) != arity {
		return nil, false, nil
	}
	ms, ok := peelWrappers(call.Args[matrixArg]).(*parser.MatrixSelector)
	if !ok {
		return nil, false, nil
	}
	node, matched, err := dropExpHistogramSamplesForRangeVector(ms, s, ctx)
	if !matched {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	// Validate the call's own scalar parameter(s) — predict_linear's
	// horizon, holt_winters' smoothing factors, quantile_over_time's phi
	// — before answering empty: reference validates them BEFORE ever
	// walking the window's samples, mirroring
	// [lowerOuterRangeFnOverSubquery]'s identical param-before-drop
	// discipline for the mirror-image composition. A throwaway
	// RangeWindow absorbs the mutation since nothing downstream reads it
	// — the result is unconditionally empty either way.
	if _, _, err := threadOuterRangeFnScalars(call, &chplan.RangeWindow{}, s, ctx); err != nil {
		return nil, true, err
	}
	return node, true, nil
}

// lowerSubqueryOverUnary — `(-<expr>)[range:step]` / `(+<expr>)[range:step]`.
// Same Identity-wrap pattern as lowerSubqueryOverBinary: the UnaryExpr
// lowers in range-vector context (LWR suppressed so every in-window
// sample reaches the matrix wrapper; unary minus is a per-sample value
// rewrite via projectValueOverInner) and the wrapping RangeWindow
// picks the most recent rewritten sample per anchor — reference
// Prometheus re-evaluates `-expr` at each subquery step, and negation
// commutes with "latest sample in window".
func lowerSubqueryOverUnary(
	sub *parser.SubqueryExpr,
	u *parser.UnaryExpr,
	step time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	inner, state, err := lowerSubqueryInnerOnGrid(sub, step, ctx, func(grid lowerCtx) (chplan.Node, error) {
		return lowerUnary(u, s, grid)
	})
	if err != nil {
		return nil, err
	}
	if state != subqueryGridUnavailable {
		return subqueryAnchorShape(inner, s), nil
	}

	// Mirrors lowerSubqueryOverBinary's synthetic-operand offset shift (PR
	// #1418): a subquery offset must shift a synthetic source's (e.g.
	// time()) own evaluation grid along with its window, or it evaluates at
	// the outer grid while the enclosing RangeWindow reads the shifted
	// subquery grid.
	rangeCtx := subqueryOffsetCtx(sub, ctx)
	rangeCtx.inRangeVector = true
	inner, err = lowerUnary(u, s, rangeCtx)
	if err != nil {
		return nil, err
	}
	if err := requireMixedPlanPolicy(inner, mixedSubqueryFamily, mixedBespoke); err != nil {
		return nil, err
	}
	return wrapSubqueryIdentity(sub, inner, step, s, ctx)
}

// wrapSubqueryIdentity wraps an already-lowered per-sample relation in
// the Identity matrix RangeWindow every "re-evaluate per anchor"
// subquery shape shares: one row per (series, anchor) across
// [End - sub.Range, End] spaced by step, each carrying the most recent
// in-window sample. Factored out of the VectorSelector / Binary /
// Unary / instant-call paths — the wrapper is identical, only the
// inner lowering differs.
func wrapSubqueryIdentity(
	sub *parser.SubqueryExpr,
	inner chplan.Node,
	step time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	rw, _, err := subqueryIdentityWindow(sub, inner, step, s, ctx)
	if err != nil {
		return nil, err
	}
	return rw, nil
}

// subqueryIdentityWindow is [wrapSubqueryIdentity] for a caller that goes
// on to adjust the window itself. It also returns the subquery's anchor.
func subqueryIdentityWindow(
	sub *parser.SubqueryExpr,
	inner chplan.Node,
	step time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (*chplan.RangeWindow, evalAnchor, error) {
	anchor, err := subqueryAnchor(sub, ctx)
	if err != nil {
		return nil, evalAnchor{}, err
	}
	inner, err = declareSubqueryTimestampRole(inner, s.TimestampColumn)
	if err != nil {
		return nil, evalAnchor{}, err
	}
	return &chplan.RangeWindow{
		Input:           inner,
		Identity:        true,
		Range:           subqueryStalenessLookback,
		OuterRange:      sub.Range,
		Step:            step,
		StepAlign:       true, // epoch-align inner subquery sample grid (PromQL)
		End:             anchor.End(),
		Offset:          anchor.Offset,
		TimestampColumn: s.TimestampColumn,
		ValueColumn:     s.ValueColumn,
		GroupBy:         []chplan.Expr{&chplan.ColumnRef{Name: s.AttributesColumn}},
	}, anchor, nil
}

// subqueryIdentityValuePreserving reports whether an instantTransformFns
// member never rewrites Value, so a stale marker's [value.StaleNaN]
// encoding (stale_marker.go) survives the transform bit-for-bit:
// label_replace / label_join / info rewrite Attributes only, and the
// sort family rewrites neither column (see instantTransformFns's own
// membership doc). Every other member goes through
// [lowerSubqueryIdentityMathReorder] or [lowerSubqueryIdentityDateReorder]
// instead: encoding a marker into their Value unreordered hands the
// transform a NaN it must never see — the date kernel reads it as Go's
// `int64(NaN)` second count and answers a real-looking date for a sample
// Prometheus drops — so this deliberately excludes them.
func subqueryIdentityValuePreserving(fn string) bool {
	switch fn {
	case fnLabelReplace, fnLabelJoin, "info",
		"sort", "sort_desc", fnSortByLabel, fnSortByLabelDesc:
		return true
	}
	return false
}

// lowerSubqueryIdentityMathReorder implements the reorder issue #3655's
// path 1 calls for: `abs(x)[2m:30s]` (and the rest of instantFnCH, plus
// clamp/clamp_min/clamp_max and the 2-arg round(v, to_nearest) form)
// lowers its argument over raw rows and only then wraps the Identity
// window, so a stale marker's encoded Value ([staleMarkerValueExpr])
// reaches the transform BEFORE [dropStaleLatestSamples] ever gets to
// check it. Verified against ClickHouse directly (reinterpreting
// [value.StaleNaN]'s bits, running each function, and reinterpreting the
// result back): `abs` happens to preserve the exact bit pattern, but
// `round`, `ceil`, `sqrt`, `exp` and every other instantFnCH entry
// canonicalize a NaN operand to a DIFFERENT bit pattern, and
// `least(NaN, bound)` — clamp_max's kernel — resolves to the bound
// itself, not NaN at all. Any of these silently turns a marker into an
// ordinary sample the drop check no longer recognises.
//
// instantTransformFns's own membership rule is exactly the fact that
// makes reordering sound: every member is a per-sample Value/Attributes
// map that commutes with "take the latest sample in window", so
// transform-then-select and select-then-transform must agree for every
// REAL sample. The fix windows the BARE argument first — through
// [lowerSubqueryOverVectorSelector], the identical pipeline a
// bare-selector subquery uses, which encodes the marker, picks the
// per-anchor latest sample, and drops the anchor a marker wins — and
// applies the transform on the survivors, so a marker's encoded NaN is
// never handed to a corrupting function at all.
//
// matched is false for a call shape this reorder doesn't cover — its
// value argument is not vs at all (a nested composition such as
// `abs(clamp_max(x,5))[5m:1m]` recurses through a Call, not a
// VectorSelector, at c.Args[0]) or its function isn't in the
// math/clamp/round family — and the caller keeps its existing lowering.
func lowerSubqueryIdentityMathReorder(
	sub *parser.SubqueryExpr,
	call *parser.Call,
	vs *parser.VectorSelector,
	step time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, bool, error) {
	rangeCtx := ctx
	rangeCtx.inRangeVector = true
	load := func() (chplan.Node, error) { return lowerSubqueryOverVectorSelector(sub, vs, step, s, ctx) }

	// round's 2-arg (to_nearest) form takes this branch first — same
	// precedence [lowerMathCall] itself gives it over the generic
	// instantFnCH tail — so it reaches [lowerRoundOverInput] rather than
	// being rejected by the arity check below.
	switch call.Func.Name {
	case "clamp", fnClampMin, fnClampMax:
		plan, err := lowerClampOverInput(call, s, rangeCtx, load, ordinaryGuarded)
		return plan, true, err
	case "round":
		if len(call.Args) == 2 {
			plan, err := lowerRoundOverInput(call, s, rangeCtx, load, ordinaryGuarded)
			return plan, true, err
		}
	}
	if chFn, ok := instantFnCH[call.Func.Name]; ok {
		if len(call.Args) != 1 {
			return nil, false, nil
		}
		plan, err := lowerMathCall(call, s, rangeCtx, chFn, load, ordinaryGuarded)
		return plan, true, err
	}
	return nil, false, nil
}

// lowerSubqueryIdentityDateReorder implements the same reorder
// [lowerSubqueryIdentityMathReorder] applies to the math/clamp/round
// family, for the date-component family (`year`, `month`, `day_of_month`,
// `day_of_week`, `day_of_year`, `days_in_month`, `hour`, `minute`)
// — issue #3692. Windows the BARE argument first through
// [lowerSubqueryOverVectorSelector], the identical pipeline a
// bare-selector subquery uses, which encodes the stale marker, picks
// each anchor's own latest sample, and drops the anchor a marker wins —
// and only then applies the date-component kernel
// ([projectDateFnOverInner]) to the survivors, so a marker's encoded NaN
// is never handed to the kernel, which would answer a date for it (see
// [subqueryIdentityValuePreserving]'s own doc).
//
// The window stamps TimeUnix with the evaluation anchor. Date-component
// functions read Value, so this preserves their input. timestamp(selector)
// instead needs the original sample time and is routed through the
// per-anchor selector lowering by lowerSubqueryOverCall.
//
// matched is false for a call shape this reorder doesn't cover — its
// value argument is not vs at all, or its function isn't a
// date-component function — and the caller keeps its existing lowering.
func lowerSubqueryIdentityDateReorder(
	sub *parser.SubqueryExpr,
	call *parser.Call,
	vs *parser.VectorSelector,
	step time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, bool, error) {
	if !isDateComponentFn(call.Func.Name) || len(call.Args) != 1 {
		return nil, false, nil
	}
	rangeCtx := ctx
	rangeCtx.inRangeVector = true
	windowed, err := lowerSubqueryOverVectorSelector(sub, vs, step, s, ctx)
	if err != nil {
		return nil, true, err
	}
	plan, err := projectDateFnOverInner(call, windowed, s, rangeCtx)
	return plan, true, err
}

// isDateComponentFn reports whether name is one of the date-component
// functions [dateFnExpr] recognises (including `timestamp`), reusing that
// function's own name switch rather than duplicating the name list.
func isDateComponentFn(name string) bool {
	return dateFnExpr(name, nil, nil) != nil
}

// declareSubqueryTimestampRole closes the lowering-owned boundary between an
// arbitrary instant expression and the identity RangeWindow that re-evaluates
// it on the subquery grid. Some aggregate/arithmetic compositions retain the
// canonical timestamp column by name while losing its semantic role. Re-state
// that role without changing any expression or output name.
func declareSubqueryTimestampRole(inner chplan.Node, timestamp string) (chplan.Node, error) {
	row := inner.RowType()
	if column, ok := row.Find(chplan.RoleTimestamp); ok && column.Name == timestamp {
		return inner, nil
	}
	if row.Open {
		return nil, fmt.Errorf("promql: subquery identity input requires a closed schema")
	}
	projections := make([]chplan.Projection, len(row.Columns))
	roles := make([]chplan.Column, len(row.Columns))
	found := false
	for i, column := range row.Columns {
		if column.Name == "" {
			return nil, fmt.Errorf("promql: subquery identity input has an unnamed column")
		}
		projections[i] = chplan.Projection{Expr: &chplan.ColumnRef{Name: column.Name}, Alias: column.Name}
		roles[i] = column
		if roles[i].Role == chplan.RoleTimestamp {
			roles[i].Role = chplan.RoleOpaque
		}
		if column.Name == timestamp {
			roles[i].Role = chplan.RoleTimestamp
			found = true
		}
	}
	if !found {
		return nil, fmt.Errorf("promql: subquery identity input is missing timestamp column %q", timestamp)
	}
	return &chplan.Project{Input: inner, Projections: projections, Roles: roles}, nil
}

// subqueryGridCtx builds the lowering context a subquery's inner
// expression is evaluated in when that inner is an ARITHMETIC shape
// (binary / unary) rather than a bare selector.
//
// PromQL defines `<expr>[<range>:<step>]` as "re-evaluate <expr> as an
// INSTANT query at every grid anchor". For a bare selector that is
// indistinguishable from "attribute the raw samples to anchors
// afterwards", which is what [wrapSubqueryIdentity] does. For an
// arithmetic inner it is NOT: every anchor-dependent sub-expression —
// `time()`, an aggregation's per-step bucket, a comparison filter —
// must see the ANCHOR, not the scrape timestamp of whichever sample
// happens to sit in the window. Lowering the inner over the raw sample
// stream binds them to the sample grid instead, which is how
// `(time() - max(m) < 1000)[5m:10s]` came out quantised to the 15s
// scrape grid rather than the 10s subquery grid.
//
// The fix is to hand the inner a plain RANGE-MODE context whose grid IS
// the subquery's anchor grid. Every existing range-mode seam then does
// the right thing with no subquery awareness of its own: the selector
// seam emits one canonical Sample row per (series, anchor) with
// `TimeUnix` = anchor and the standard 5m staleness lookback,
// aggregations bucket by that `TimeUnix`, vector joins step-align on
// it, and the synthetic `time()` fold rebinds to it.
//
// Grid derivation mirrors reference `evalSubquery` (promql/engine.go):
// anchors are absolute-epoch multiples of `step` (phase 0), the window
// is left-OPEN, and `offset` shifts the whole grid (so the reported
// timestamps shift too — matching the anchors the enclosing
// [subqueryAnchorShape] / outer reducer read).
//
//   - `@`-pinned subqueries and instant eval anchor on the subquery's
//     own `[End - Range, End]` window.
//   - Range mode widens the grid to `[start - Range, end]` up front —
//     the same window [widenSubquerySpine] would otherwise have to push
//     down — so every outer anchor's `(t - Range, t]` lookback finds
//     inner anchors. Doing it here keeps the whole inner subtree
//     (selector seams, synthetic StepGrids, join arms) on ONE grid;
//     widenSubquerySpine only walks RangeWindow spines and cannot reach
//     across a join.
//
// The returned [subqueryGridState] distinguishes the three answers a
// caller must tell apart — see that type's own doc.
func subqueryGridCtx(sub *parser.SubqueryExpr, step time.Duration, ctx lowerCtx) (lowerCtx, subqueryGridState, error) {
	anchor, err := subqueryAnchor(sub, ctx)
	if err != nil {
		return lowerCtx{}, subqueryGridUnavailable, err
	}
	var windowEnd, windowStart time.Time
	switch {
	case subqueryPinned(sub):
		windowEnd = anchor.End()
		windowStart = anchor.End().Add(-sub.Range)
	case ctx.rangeMode():
		windowEnd = ctx.end
		windowStart = ctx.start.Add(-sub.Range)
	case anchor.anchored():
		windowEnd = anchor.End()
		windowStart = anchor.End().Add(-sub.Range)
	default:
		return lowerCtx{}, subqueryGridUnavailable, nil
	}

	// `offset` shifts WHICH instants are evaluated; the grid is snapped
	// after the shift so anchors stay on phase 0 (reference snaps
	// `interval * ((endTs - offsetMillis) / interval)`).
	gridEnd := epochFloor(windowEnd.Add(-anchor.Offset), step)
	// The window is left-OPEN, so the first anchor is the first grid
	// point STRICTLY after the lower bound — and since epochFloor never
	// overshoots, that is always floor + one step. Reference lands on the
	// same instant from the other side: its truncating division leaves a
	// pre-1970 bound above the floor, so it bumps only when the snapped
	// value is not already past the bound.
	gridStart := epochFloor(windowStart.Add(-anchor.Offset), step).Add(step)
	state := subqueryGridDerived
	if gridStart.After(gridEnd) {
		// The window spans no grid multiple at all. Reference does NOT
		// clamp: `newEv.endTimestamp` stays the raw (unsnapped) window end
		// while `newEv.startTimestamp` is the bumped snapped base
		// (`promql/engine.go`'s `eval`, in its `*parser.SubqueryExpr` arm),
		// and the very first thing the sub-evaluator does is
		// `if ev.endTimestamp < ev.startTimestamp { return Matrix{}, nil }`
		// (`promql/engine.go`'s `eval`, its opening guard). So the subquery
		// answers the EMPTY matrix, not one anchor at the snapped base.
		//
		// gridStart is a grid multiple, so `gridStart > epochFloor(rawEnd)`
		// holds exactly when `gridStart > rawEnd` — this comparison IS
		// reference's, expressed on the snapped end.
		//
		// The bounds are still clamped to a single degenerate anchor so the
		// caller can lower the inner for its COLUMN SHAPE and cap the row
		// set with [emptySubqueryGrid]; the grid itself is never read.
		gridStart = gridEnd
		state = subqueryGridEmpty
	}

	out := ctx.onGrid(gridStart.UTC(), gridEnd.UTC(), step)
	out.inRangeVector = false
	out.stepAligned = true
	return out, state, nil
}

// subqueryGridState is [subqueryGridCtx]'s three-way answer.
//
// The two non-derived states are NOT interchangeable: one says "this
// lowering entry point cannot see a query time at all", the other says
// "the query time is known and it makes the subquery's answer empty".
// Collapsing them is how `up[1s:1m]` came back with one sample where
// reference Prometheus returns none.
type subqueryGridState int

const (
	// subqueryGridUnavailable — no eval anchor is available (a bare
	// [Lower] with no query time threaded through). The caller keeps its
	// raw-stream lowering, which is grid-free.
	subqueryGridUnavailable subqueryGridState = iota
	// subqueryGridDerived — a real anchor grid spanning at least one
	// anchor. The returned context is the grid to lower the inner over.
	subqueryGridDerived
	// subqueryGridEmpty — the anchor grid is known and holds NO anchor:
	// the window is narrower than one step and spans no grid multiple.
	// Reference answers the empty matrix (`promql/engine.go`'s `eval`,
	// its opening guard). The
	// returned context carries a degenerate single-anchor grid so the
	// caller can still lower the inner for its column shape; the caller
	// MUST cap the result with [emptySubqueryGrid].
	subqueryGridEmpty
)

// emptySubqueryGrid caps an already-lowered subquery inner so it answers
// no rows at all, keeping every column the inner publishes.
//
// This is the plan-level spelling of reference's
// `if ev.endTimestamp < ev.startTimestamp { return Matrix{}, nil }`
// (`promql/engine.go`'s `eval`, its opening guard) — the answer is the
// EMPTY matrix, not "no
// result", so the relation must still publish its full column list for
// whatever composes on top (an outer `*_over_time` reducer folds nothing
// and emits nothing; `absent_over_time` reads the same emptiness and
// correctly reports 1). It reuses the constant-false Filter idiom
// [dropExpHistogramSamples] already establishes. Filter's physical schema
// is its Input's schema even when this predicate proves that no rows survive.
func emptySubqueryGrid(inner chplan.Node) chplan.Node {
	return &chplan.Filter{
		Input:     inner,
		Predicate: &chplan.LitBool{V: false},
	}
}

// epochFloor snaps t down to the nearest absolute-epoch multiple of
// step (phase 0) — the SQL-side twin of chsql's epochAlignedEndFrag.
// The multiple may lie before the Int64 nanoseconds, up to a step below
// an instant near their start, so it is found with time.Time's own
// arithmetic, which spans every year: the multiples of step from the
// Unix epoch are those from Go's zero time moved by the epoch's
// remainder.
func epochFloor(t time.Time, step time.Duration) time.Time {
	epoch := time.Unix(0, 0).UTC()
	phase := epoch.Sub(epoch.Truncate(step))
	return t.UTC().Add(-phase).Truncate(step).Add(phase)
}

// subqueryAnchorShape re-exposes a grid-evaluated subquery inner under
// the matrix column contract the enclosing reducer expects:
// `(Attributes, anchor_ts, TimeUnix, Value)`. The inner's rows already
// sit exactly on the subquery anchors (see [subqueryGridCtx]), so this
// is a pure rename — no second windowing pass, which is what keeps a
// comparison filter's dropped anchors dropped instead of letting a
// staleness lookback carry the previous anchor's value forward.
//
// `TimeUnix` is kept alongside `anchor_ts` so the shape is ALSO a valid
// top-level answer (`(time() - m)[1m:10s]` evaluated on its own) rather
// than only an input to an outer `*_over_time`.
//
// `MetricName` leads the projection whenever the inner relation still
// holds a real per-series name. Arithmetic inners never do — PromQL
// drops `__name__` on every binary/unary value rewrite, and
// `projectValueOverInner` materialises that as the empty literal — but
// the SET operators do: `or` / `and` / `unless` filter and union
// existing samples rather than deriving new ones, so each surviving
// row keeps its own name. Omitting the column there is what left
// `(a or b)[10m:1m]` (and any outer reducer over it) reporting no
// `__name__` at all, since the enclosing reducer reads its name off
// THIS relation.
func subqueryAnchorShape(inner chplan.Node, s schema.Metrics) chplan.Node {
	return subqueryMatrixShape(inner, s, true)
}

// subqueryMatrixShape is [subqueryAnchorShape]'s projection with the
// grid marker left to the caller. onOwnGrid is true for a relation
// already evaluated at the subquery's own grid, which a re-anchoring pass
// ([widenSubquerySpine]) must leave as it is, and false for one whose
// windowing spine below this projection is still re-anchored to the
// enclosing window, as an OuterRange-mode [chplan.RangeBucketFanout] is.
func subqueryMatrixShape(inner chplan.Node, s schema.Metrics, onOwnGrid bool) chplan.Node {
	projections := make([]chplan.Projection, 0, subqueryAnchorShapeMaxCols)
	if nodeCarriesMetricName(inner, s) {
		projections = append(projections, chplan.Projection{
			Expr:  &chplan.ColumnRef{Name: s.MetricNameColumn},
			Alias: s.MetricNameColumn,
		})
	}
	return &chplan.Project{
		Roles:        metricRoles(s),
		Input:        inner,
		SubqueryGrid: onOwnGrid,
		Projections: append(
			projections,
			chplan.Projection{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			chplan.Projection{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: chplan.RangeWindowAnchorColumn},
			chplan.Projection{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
			chplan.Projection{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
		),
	}
}

// subqueryAnchorShapeMaxCols is the widest [subqueryAnchorShape]
// projection: the four matrix-contract columns plus the optional
// leading MetricName.
const subqueryAnchorShapeMaxCols = 5

// lowerSubqueryOverInstantTransform is [lowerSubqueryOverCall]'s
// sample-preserving-transform arm, split out to keep that function's own
// nesting flat: `call` is a member of instantTransformFns whose argument
// subtree [subqueryInstantSafe] already cleared.
//
// The math/clamp/round-to-nearest corner of instantTransformFns does not
// merely risk dropping the marker at the scan (the mode fix below) —
// ClickHouse does not preserve [value.StaleNaN]'s exact bit pattern
// through those functions at all, so encoding the marker into Value and
// running the transform on it first is unsound regardless of mode. See
// [lowerSubqueryIdentityMathReorder]'s own doc for the verified
// per-function evidence and the reorder that sidesteps it. The
// date-component family has the same unsoundness for a different reason
// — the date kernel turns a NaN operand into a date rather than dropping
// it — and the same reorder, [lowerSubqueryIdentityDateReorder].
//
// The remaining instantTransformFns members that never rewrite Value
// (label_replace / label_join / info rewrite Attributes only; the sort
// family rewrites neither column) can safely encode the marker at the
// scan and drop it after the window, the same rule
// [lowerSubqueryOverVectorSelector] applies to a bare selector. See
// [subqueryIdentityValuePreserving].
func lowerSubqueryOverInstantTransform(
	sub *parser.SubqueryExpr,
	call *parser.Call,
	step time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	if vs, ok := call.Args[0].(*parser.VectorSelector); ok {
		if plan, matched, err := lowerSubqueryIdentityMathReorder(sub, call, vs, step, s, ctx); matched {
			return plan, err
		}
		if plan, matched, err := lowerSubqueryIdentityDateReorder(sub, call, vs, step, s, ctx); matched {
			return plan, err
		}
	}
	rangeCtx := ctx
	rangeCtx.inRangeVector = true
	valuePreserving := subqueryIdentityValuePreserving(call.Func.Name)
	if valuePreserving {
		rangeCtx.latestSampleWindow = true
	}
	inner, err := lowerCall(call, s, rangeCtx)
	if err != nil {
		return nil, err
	}
	windowed, anchor, err := subqueryIdentityWindow(sub, inner, step, s, ctx)
	if err != nil {
		return nil, err
	}
	if valuePreserving {
		boundStaleMarkerLayoutsToIdentity(windowed, anchor)
	}
	if valuePreserving || subqueryIdentityEncodesStaleMarker(call.Func.Name) {
		return dropStaleLatestSamples(windowed, s), nil
	}
	return windowed, nil
}

// subqueryIdentityEncodesStaleMarker reports whether an instantTransformFns
// member's own subquery-inner arm writes the encoded stale marker as each
// marker row's Value: the native-histogram value accessors, whose per-row
// arm ([lowerHistogramValueFnPerSample]) reads the Flags column itself
// rather than transforming an already-encoded Value.
func subqueryIdentityEncodesStaleMarker(fn string) bool {
	return isHistogramValueFn(fn)
}

// lowerSubqueryOverCall — `<range-vector-fn>(<inner>[<inner_range>])[<outer_range>:<step>]`.
// The most common shape is `rate(m[5m])[1h:5m]`. Lowers to a single
// matrix-shape RangeWindow where:
//
//   - Func    = the inner range function (rate / increase / *_over_time)
//   - Range   = the inner matrix selector's range (the 5m in `rate(m[5m])`)
//   - OuterRange / Step come from the subquery
//
// I.e. the same RangeWindow IR that lowerRangeVectorCall produces for
// instant rate, but with OuterRange + Step populated to fan out N anchors.
func lowerSubqueryOverCall(
	sub *parser.SubqueryExpr,
	call *parser.Call,
	step time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	// Instant-vector transforms (`label_replace(up, ...)[5m:1m]`,
	// `abs(up)[5m:1m]`, the clamp family, …) are sample-preserving:
	// re-evaluating them per anchor commutes with "latest sample in
	// window", so the Identity wrap over the rewritten samples matches
	// reference semantics exactly. Gated on subqueryInstantSafe — the
	// transform's argument subtree must itself be sample-preserving
	// (no range windows, aggregations, or synthetic time-anchored
	// sources, whose instant lowerings collapse the per-sample
	// timestamps the Identity wrapper needs).
	if isInstantTransformCall(call) && subqueryInstantSafe(call) {
		return lowerSubqueryOverInstantTransform(sub, call, step, s, ctx)
	}
	// `absent(<v>)[range:step]` — per-anchor absence indicator; needs
	// the StepGrid-fanned absent lowering, not the Identity wrap (the
	// synthesised row only exists when data is missing).
	if call.Func.Name == "absent" {
		return lowerSubqueryOverAbsent(sub, call, step, s, ctx)
	}
	// Everything below models a RangeWindow reducer over a range vector,
	// so the shape table may only be consulted for a call the reducer
	// table actually owns. Every OTHER call is an instant-vector shape
	// whose argument is not a range vector at all — a differently-arity'd
	// instant fn (`histogram_quantile(0.9, m)`), an anchor-synthesising
	// zero-arg form (`day_of_month()`, `vector(1)`), or a transform over a
	// collapsing subtree (`sort(sum(m))`). Reading those through
	// [subqueryInnerRangeFnShape] rejected them on arity or on "must wrap
	// a MatrixSelector" while reference Prometheus simply evaluates them
	// at each anchor, so they route to the per-anchor grid lowering
	// instead (issue #1866).
	//
	// `absent_over_time` is the one range-vector function deliberately
	// outside the range-window vocabulary ([chplan.IsPromQLRangeWindowFunc])
	// — it lowers to its own chplan.AbsentOverTime
	// node rather than a RangeWindow — and it takes the same exit: the
	// reducer path used to build a RangeWindow the emitter has no case
	// for, which failed at emit time with `unsupported: range function
	// "absent_over_time"` for the plain-matrix form and at lowering with
	// "does not accept a subquery argument" for the nested subquery form
	// (issue #1867). Routing through lowerCall reaches the dedicated
	// absent lowerings for BOTH argument shapes.
	if !chplan.IsPromQLRangeWindowFunc(canonicalRangeWindowFunc(call.Func.Name)) {
		return lowerSubqueryOverInstantCall(sub, call, step, s, ctx)
	}
	arity, matrixArg := subqueryInnerRangeFnShape(call)
	if len(call.Args) != arity {
		return nil, fmt.Errorf("promql: subquery inner %s expects exactly %d argument(s), got %d",
			call.Func.Name, arity, len(call.Args))
	}
	// Parentheses are transparent grouping — peel them (and any
	// step-invariant wrapper) before deciding whether this argument is a
	// nested subquery or a matrix selector, so `rate((m[5m]))[10m:1m]`
	// routes identically to `rate(m[5m])[10m:1m]`.
	matrixArgExpr := peelWrappers(call.Args[matrixArg])
	if innerSub, ok := matrixArgExpr.(*parser.SubqueryExpr); ok {
		// Nested subquery: `<fn>(<inner-sub>)[<outer-range>:<step>]`.
		// e.g. `max_over_time(rate(m[1m])[5m:30s])[1h:5m]`.
		return lowerSubqueryOverCallSubquery(sub, call, innerSub, step, s, ctx)
	}
	ms, ok := matrixArgExpr.(*parser.MatrixSelector)
	if !ok {
		return nil, fmt.Errorf("promql: subquery inner %s must wrap a MatrixSelector, got %T",
			call.Func.Name, matrixArgExpr)
	}
	vs, ok := ms.VectorSelector.(*parser.VectorSelector)
	if !ok {
		return nil, fmt.Errorf("promql: subquery inner matrix selector must wrap a VectorSelector, got %T",
			ms.VectorSelector)
	}

	// Strip the inner VS modifier — the subquery's own modifier shadows it.
	// inRangeVector also suppresses the bare-selector LWR wrap so every
	// in-window sample reaches the surrounding RangeWindow.
	vsNoModifier, rangeCtx := stripSelectorModifierForRangeVector(vs, ctx)
	// A subquery's inner counter function reads the SAME stored samples the
	// un-nested call does, so it owes the same DELTA-vs-CUMULATIVE runtime
	// branch: `max_over_time(rate(m[5m])[1h:1m])` over a DELTA-temporality
	// counter was reading every window through Prometheus's counter-reset
	// rule, the exact bug #1628 fixed one level up (issue #1963, item 2).
	// Resolved through the same helper — and BEFORE lowerVectorSelector, for
	// the same narrowing-Project reason — as lowerRangeVectorCall's site.
	var temporalityCol string
	if counterTemporalityRangeFn(call.Func.Name) {
		temporalityCol = rangeVectorCounterTemporalityColumn(vs, s, rangeCtx)
	}
	rangeCtx.wantsTemporalityColumn = temporalityCol != ""
	inner, err := lowerVectorSelector(&vsNoModifier, s, rangeCtx)
	if err != nil {
		return nil, err
	}

	anchor, err := subqueryAnchor(sub, ctx)
	if err != nil {
		return nil, err
	}

	rw := &chplan.RangeWindow{
		Input:           inner,
		Func:            canonicalRangeWindowFunc(call.Func.Name),
		Range:           ms.Range,
		OuterRange:      sub.Range,
		Step:            step,
		StepAlign:       true, // epoch-align inner subquery sample grid (PromQL)
		End:             anchor.End(),
		Offset:          anchor.Offset,
		TimestampColumn: s.TimestampColumn,
		ValueColumn:     s.ValueColumn,
		GroupBy:         []chplan.Expr{&chplan.ColumnRef{Name: s.AttributesColumn}},
	}
	// predict_linear / double_exponential_smoothing / quantile_over_time
	// carry extra scalar arguments; bind them exactly as the outer-reducer
	// path does (see lowerOuterRangeFnOverSubquery).
	value, replaceValue, err := threadOuterRangeFnScalars(call, rw, s, ctx)
	if err != nil {
		return nil, err
	}
	// Same name-drop collision boundary lowerRangeVectorCall guards, one
	// level in: `rate({__name__=~"a|b"}[5m])[10m:1m]` strips `__name__` from
	// two series that share an attribute set exactly as the un-nested call
	// does. Guarding here rather than only at the top level is what makes
	// the abort reach an OUTER reducer's input — once the inner window has
	// merged the two series there is no identity left for any later stage to
	// notice, which is why upstream errors at the inner call too.
	//
	// The value expression folds through the guard's OWN projection rather
	// than a projectValueOverInner layer stacked on top of it: the guard
	// returns a Project, so that helper would take its non-RangeWindow branch
	// and drop the `anchor_ts` column a matrix-shaped window owes its
	// enclosing reducer. wrapRangeWindowAtBroadcast folds the same
	// substitution into its own projection for the `@`-pinned shape, and for
	// the same reason.
	if rangeFnCollidesOnNameDrop(call.Func.Name, vs.LabelMatchers, inner, s) {
		appendNameGroupKey(rw, s)
		return wrapDropNameCollisionGuard(rw, s, ctx, dropNameGuardAnchor(rw, rw), value), nil
	}
	if replaceValue {
		// quantile_over_time's out-of-range literal phi: the inner
		// aggregate ran on the in-domain sentinel and the spec's ±Inf /
		// NaN constant replaces the Value column. rw.OuterRange > 0 here,
		// so the Project keeps the matrix (Attributes, anchor_ts,
		// TimeUnix, Value) shape the enclosing reducer reads.
		return projectValueOverInner(rw, s, derivedSampleProjectionLayout(rw), func(sampleRoleRefs) chplan.Expr { return value }), nil
	}
	return rw, nil
}

// subqueryInnerRangeFnShape answers, for a range-vector function used as
// a SUBQUERY INNER, how many arguments the call carries and which
// position holds the range vector. Everything not listed is a plain
// one-argument reducer (`rate(m[5m])[1h:5m]`).
//
// The positions are the PromQL signatures themselves:
// `predict_linear(v[r], t)` and
// `double_exponential_smoothing(v[r], sf, tf)` put the range vector
// first with the scalars after it, while `quantile_over_time(phi, v[r])`
// puts phi first. [threadOuterRangeFnScalars] reads those SAME positions
// off the SAME *parser.Call, which is what lets the subquery-inner and
// outer-reducer paths share one scalar binder — and what keeps
// `double_exponential_smoothing(m[5m], 0.5, 0.5)[10m:1m]` (a shape
// reference Prometheus answers) from being rejected as "expects exactly
// 1 argument".
func subqueryInnerRangeFnShape(call *parser.Call) (arity, matrixArg int) {
	switch call.Func.Name {
	case fnPredictLinear:
		return 2, 0
	case fnHoltWinters, "double_exponential_smoothing":
		return 3, 0
	case fnQuantileOverTime:
		return 2, 1
	case fnIntegral:
		// The strategy argument is optional.
		if len(call.Args) == integralWithStrategyArity {
			return integralWithStrategyArity, 0
		}
	}
	return 1, 0
}

// lowerSubqueryOverInstantCall — `<call>[<range>:<step>]` for every call
// that is neither sample-preserving (the Identity wrap of
// [lowerSubqueryOverCall]'s first arm) nor a RangeWindow reducer over a
// range vector.
//
// PromQL defines `<expr>[<range>:<step>]` as "re-evaluate <expr> as an
// INSTANT query at every grid anchor", and for these calls that is the
// only faithful reading: `histogram_quantile(0.9, m)` fans in across the
// `le` series at a shared anchor, `vector(1)` and the zero-arg date
// forms synthesise a row stamped with the anchor itself, and
// `sort(sum(m))` collapses many samples into one row per anchor. None of
// them carries a stored sample's timestamp forward, so the Identity wrap
// has nothing to select on — and none of them takes a range vector, so
// the reducer path's "must wrap a MatrixSelector" contract never applied
// to them in the first place.
//
// The lowering is the same two-step every arithmetic subquery inner
// takes ([lowerSubqueryOverUnary], [lowerSubqueryOverBinary]): hand the
// call a plain instant-mode context whose grid IS the subquery's anchor
// grid ([subqueryGridCtx]), lower it there through the ordinary
// [lowerCall] dispatch — which is what routes `absent_over_time` to its
// own plan node for both the matrix-selector and the nested-subquery
// argument shapes — and re-expose the result under the matrix column
// contract an enclosing reducer reads ([subqueryAnchorShape]).
//
// A missing eval anchor is a hard error rather than a fallback: these
// shapes are defined ONLY relative to the grid, so with no query time
// threaded through there is no set of anchors to evaluate at. The
// sample-preserving arms can fall back to the raw stream precisely
// because they are grid-free; this one cannot.
func lowerSubqueryOverInstantCall(
	sub *parser.SubqueryExpr,
	call *parser.Call,
	step time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	inner, state, err := lowerSubqueryInnerOnGrid(sub, step, ctx, func(grid lowerCtx) (chplan.Node, error) {
		return lowerCall(call, s, grid)
	})
	if err != nil {
		return nil, err
	}
	if state == subqueryGridUnavailable {
		return nil, fmt.Errorf(
			"promql: subquery inner %s is evaluated per anchor and requires a query evaluation time (use LowerAt)",
			call.Func.Name,
		)
	}
	return subqueryAnchorShape(inner, s), nil
}

// lowerSubqueryOverBinary — `(<vec> op <scalar>)[range:step]` /
// `(<vec> op <vec>)[range:step]` lowering. The inner BinaryExpr is
// lowered in range-vector context so the LWR collapse is suppressed
// and every in-window sample reaches the wrapping matrix RangeWindow.
// The wrapping RangeWindow uses `Identity=true` — same shape as the
// bare-vector subquery case — to emit the "last value in window" per
// anchor across `[End - sub.Range, End]` spaced by `step`. Subquery
// `@`/`offset` modifiers thread onto the wrapper via subqueryAnchor.
//
// PromQL evaluates `(<expr>)[range:step]` by re-evaluating `<expr>`
// at each anchor; the BinaryExpr's per-sample `(Value op scalar)` /
// `(Value_L op Value_R)` rewrite or comparison-Filter drop is applied
// to every sample inside the window, and the wrapper picks the most
// recent one. Comparison ops without `bool` modifier still resolve to
// a Filter on the un-projected value, so the matrix RangeWindow sees
// only samples that satisfied the predicate — matching Prom's "drop
// non-matching samples then take the latest" semantics for
// `(up > 0.5)[5m:1m]`.
//
// A `b` shaped as `and`/`or`/`unless` between a histogram-valued (or
// mixed float/histogram) operand and a plain float operand is NOT
// caught by [lowerHistogramNativeSubqueryInner]'s own dispatch table
// (cerberus issue #2589): [expHistogramSetOp] only recognises BOTH
// operands histogram-valued, and [mixedExpHistogramSetOp] only
// recognises `or` — neither covers a mixed-type `and`/`unless`. That
// recognition lives only in [lowerVectorSetOpOperand]
// (histogram_native_set_op.go), reachable exclusively through the
// generic [lowerBinary] → [lowerVectorSetOp] path this function itself
// calls below — so `lowerBinary(b, s, grid)` CAN and DOES return a
// genuinely [chplan.HistogramRowShape] / [chplan.MixedRowShape] node
// for that shape. Re-projecting such a node through
// [subqueryAnchorShape]'s four-column Sample quartet would silently
// discard its nine Histogram*Column outputs (or the Mixed
// discriminator) and leave every consumer reading the meaningless
// placeholder Value column instead — the exact silent-wrong-answer
// class cerberus issue #2543 fixed for the bare-subquery-inner case.
// The guard below asks the same live-sample-kind question
// [lowerHistogramNativeSubqueryInner] applies to its own result, so a
// histogram/mixed-valued set-op composes exactly like a pure
// histogram-native subquery inner does without mistaking retained physical
// payload columns for live histograms.
func lowerSubqueryOverBinary(
	sub *parser.SubqueryExpr,
	b *parser.BinaryExpr,
	step time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	inner, state, err := lowerSubqueryInnerOnGrid(sub, step, ctx, func(grid lowerCtx) (chplan.Node, error) {
		return lowerBinary(b, s, grid)
	})
	if err != nil {
		return nil, err
	}
	if state != subqueryGridUnavailable {
		if rowsMayContainHistograms(inner) {
			return inner, nil
		}
		return subqueryAnchorShape(inner, s), nil
	}

	// Synthetic operands such as time() materialize their own StepGrid.
	// A subquery offset shifts that evaluation grid along with its window;
	// leaving the original request bounds here evaluates time() at the outer
	// grid while the enclosing RangeWindow reads the shifted subquery grid.
	rangeCtx := subqueryOffsetCtx(sub, ctx)
	rangeCtx.inRangeVector = true
	inner, err = lowerBinary(b, s, rangeCtx)
	if err != nil {
		return nil, err
	}
	// No query eval-time context is threaded through (a bare [Lower] call,
	// never a real HTTP entry point — see [subqueryHasEvalAnchor]'s doc):
	// [wrapSubqueryIdentity] below re-projects through the same lossy
	// Sample quartet [subqueryAnchorShape] does above, so a
	// histogram/mixed-shaped result must be rejected rather than silently
	// collapsed. This branch has no grid to evaluate a per-anchor
	// composition against even in principle, so there is no sound
	// alternative to offer here.
	if rowsMayContainHistograms(inner) {
		return nil, fmt.Errorf("promql: histogram-valued subquery set operator requires query eval-time context (use LowerAt)")
	}
	return wrapSubqueryIdentity(sub, inner, step, s, ctx)
}

// subqueryOffsetCtx shifts range-mode synthetic sources onto a subquery's
// relative evaluation grid. Selector-backed inputs receive the offset from
// the surrounding RangeWindow, but synthetic inputs have no selector and
// therefore need the shifted bounds while they are lowered.
func subqueryOffsetCtx(sub *parser.SubqueryExpr, ctx lowerCtx) lowerCtx {
	if sub.OriginalOffset == 0 {
		return ctx
	}
	start, end := ctx.start, ctx.end
	if !start.IsZero() {
		start = start.Add(-sub.OriginalOffset)
	}
	if !end.IsZero() {
		end = end.Add(-sub.OriginalOffset)
	}
	return ctx.onGrid(start, end, ctx.step)
}

// lowerSubqueryOverVectorSelector — `metric[range:step]` lowering.
//
// The subquery's own modifiers (offset, @) shadow any modifiers on the
// inner VectorSelector — Prom evaluates `up[5m:1m] offset 10m` as the
// subquery anchored at `now - 10m`, NOT at the inner VS's modifier
// (which is illegal on a subquery's inner anyway). We strip the
// inner's modifier before lowering and apply the subquery's own.
func lowerSubqueryOverVectorSelector(
	sub *parser.SubqueryExpr,
	vs *parser.VectorSelector,
	step time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	vsNoModifier, rangeCtx := stripSelectorModifierForRangeVector(vs, ctx)
	// Each inner step is an instant selection of the latest sample, so a
	// stale marker must reach the Identity window as a marker and end the
	// series at the steps it wins, not vanish at the scan.
	rangeCtx.latestSampleWindow = true
	inner, err := lowerVectorSelector(&vsNoModifier, s, rangeCtx)
	if err != nil {
		return nil, err
	}

	anchor, err := subqueryAnchor(sub, ctx)
	if err != nil {
		return nil, err
	}

	rw := &chplan.RangeWindow{
		Input:           inner,
		Identity:        true,
		Range:           subqueryStalenessLookback,
		OuterRange:      sub.Range,
		Step:            step,
		StepAlign:       true, // epoch-align inner subquery sample grid (PromQL)
		End:             anchor.End(),
		Offset:          anchor.Offset,
		TimestampColumn: s.TimestampColumn,
		ValueColumn:     s.ValueColumn,
		GroupBy:         []chplan.Expr{&chplan.ColumnRef{Name: s.AttributesColumn}},
	}
	boundStaleMarkerLayoutsToIdentity(rw, anchor)
	return dropStaleLatestSamples(rw, s), nil
}

// callSubqueryMatrix shapes the answer of
// [lowerHistogramOrMixedCallSubqueryInput] as the relation lowerSubquery
// returns. A float-valued answer (count_over_time, present_over_time,
// resets, changes, ts_of_first/last_over_time) leaves that continuation as
// a plain sample quartet whose TimeUnix is the outer-subquery anchor, with
// no anchor_ts column. Every other float relation lowerSubquery returns
// publishes the matrix contract an enclosing reducer folds over, anchor_ts
// included, so this one is shaped the same way. Its OuterRange-mode fanout
// is not on its own grid yet: an enclosing range query re-anchors it
// through this projection. A histogram or mixed answer passes through.
func callSubqueryMatrix(node chplan.Node, err error, s schema.Metrics) (chplan.Node, error) {
	if err != nil || rowsMayContainHistograms(node) {
		return node, err
	}
	return subqueryMatrixShape(node, s, false), nil
}

// lowerOuterRangeFnOverSubquery — `max_over_time(rate(m[5m])[1h:5m])`,
// the canonical Grafana subquery shape. The outer call is a
// range-vector function reducing over the inner matrix output.
//
// IR is a chained RangeWindow:
//
//	RangeWindow{
//	  Func:       <outer fn name>,      // "max_over_time", "sum_over_time", …
//	  Range:      <subquery range>,     // the full inner matrix lookback
//	  Step:       0,                    // instant — single value per series
//	  Input:      RangeWindow{          // matrix from lowerSubquery
//	    Func:       <inner fn name>,
//	    Range:      <inner matrix range>,
//	    OuterRange: <subquery range>,
//	    Step:       <subquery step>,
//	    ...,
//	  },
//	  TimestampColumn: "anchor_ts",     // inner matrix's per-row anchor
//	  ValueColumn:     s.ValueColumn,   // inner matrix emits s.ValueColumn
//	}
//
// The outer's TimestampColumn / ValueColumn point at the inner matrix
// output columns rather than the underlying table's TimeUnix/Value.
// The inner matrix uses `anchor_ts` for the per-row anchor and emits
// the per-window value under `s.ValueColumn` (the schema's canonical
// PascalCase `Value` — the windowed-array emitter projects `r.ValueColumn`
// at every outer SELECT site).
func lowerOuterRangeFnOverSubquery(
	outer *parser.Call,
	sub *parser.SubqueryExpr,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	// absent_over_time is a range-vector function but not a RangeWindow
	// reducer — it lowers to its own plan node, so it branches before the
	// reducer table is consulted.
	if outer.Func.Name == "absent_over_time" {
		return lowerAbsentOverTimeOverSubquery(outer, sub, s, ctx)
	}
	if !chplan.IsPromQLRangeWindowFunc(canonicalRangeWindowFunc(outer.Func.Name)) {
		return nil, fmt.Errorf("promql: %s does not accept a subquery argument", outer.Func.Name)
	}

	inner, err := lowerSubquery(sub, s, ctx)
	if err != nil {
		return nil, err
	}
	// A subquery whose OWN inner expression resolved histogram-native
	// (cerberus issue #2543, [lowerHistogramNativeSubqueryInner]) reaches
	// this reducer's RangeWindow below, which folds over TimestampColumn
	// "anchor_ts" / ValueColumn s.ValueColumn — columns a histogram-shaped
	// row publishes neither meaningfully. See
	// [lowerOuterRangeFnOverHistogramSubquery]'s own doc for the full
	// per-function histogram-semantics breakdown; this branch only routes
	// to it.
	if rowsMayContainHistograms(inner) {
		return lowerOuterRangeFnOverHistogramSubquery(outer, sub, inner, s, ctx)
	}

	anchor, err := subqueryAnchor(sub, ctx)
	if err != nil {
		return nil, err
	}
	// Resolve and widen the name-bearing spine before the schema-only
	// timestamp projection snapshots inner.RowType(). Otherwise that Project
	// omits MetricName, permanently hiding the key from the preserving outer
	// reducer even though the RangeWindow below is widened afterwards.
	nameExpr := subqueryPreservedNameExpr(inner, outer.Func.Name, s)
	inner, err = declareSubqueryTimestampRole(inner, "anchor_ts")
	if err != nil {
		return nil, err
	}

	rw := &chplan.RangeWindow{
		Input: inner,
		// Use the canonical "holt_winters" IR name regardless of whether
		// the source query used the legacy name or the
		// `double_exponential_smoothing` alias — the chsql emitter
		// switches on the IR name only, mirroring lowerHoltWinters's
		// same canonicalization in range_fns.go.
		Func:            canonicalRangeWindowFunc(outer.Func.Name),
		Range:           sub.Range,
		Offset:          anchor.Offset,
		TimestampColumn: "anchor_ts",
		ValueColumn:     s.ValueColumn,
		GroupBy:         []chplan.Expr{&chplan.ColumnRef{Name: s.AttributesColumn}},
	}
	rw.TimeShiftMillis = ctx.domain.gridShift(sub)

	// predict_linear / holt_winters / quantile_over_time carry extra
	// scalar arguments beyond the subquery itself; thread them onto rw
	// the same way the non-subquery lowerers in range_fns.go do
	// (Scalars for a literal, ScalarExprs for a computed scalar()
	// expression). value is ordinarily rw's own Value column;
	// quantile_over_time's out-of-range literal phi folds it to the
	// PromQL-spec ±Inf/NaN constant instead, mirroring
	// lowerQuantileOverTime's post-Project fold (#1456).
	value, replaceValue, err := threadOuterRangeFnScalars(outer, rw, s, ctx)
	if err != nil {
		return nil, err
	}
	rangeMode := ctx.rangeMode()
	pinned := subqueryPinned(sub)
	if rw.Func == fnPredictLinear && !pinned {
		// Prometheus forecasts from the evaluation instant, which the
		// subquery's offset puts past the right edge of the window the
		// regression is fitted at (see [instantPredictLinearShift]). A
		// pinned subquery shifts its horizon in the pinned arms below:
		// Prometheus wraps only the subquery's inner expression in a
		// StepInvariantExpr, never the subquery itself, so the pinned
		// window is still fitted and forecast from each evaluation instant.
		advancePredictLinearHorizon(rw, offsetSecondsExpr(rw.Offset))
	}

	// Resolve the per-series `__name__` ONCE, before the arms split: all
	// three need the same answer, and the spine widening it performs must
	// happen before widenSubquerySpine narrows the same windows' time
	// bounds (the two touch disjoint fields, but one pass is one pass).
	// Non-nil means every RangeWindow from here down to the name-bearing
	// relation now groups on MetricName — including this outer reducer,
	// which has to group on the key it is about to project.
	if nameExpr != nil {
		appendNameGroupKey(rw, s)
	}

	switch {
	case rangeMode && pinned:
		// `@`-pinned subquery under query_range
		// (`max_over_time(rate(m[5m])[10m:1m] @ <ts>)`,
		// `... @ start()` / `@ end()`). The `@` fixes the WHOLE subquery
		// evaluation at the anchor, so every output step reduces the SAME
		// pinned window `(anchor - sub.Range, anchor]` and emits an
		// identical per-series value. The bare matrix fan-out below would
		// instead re-anchor the outer reducer onto each step grid point
		// (overwriting rw.End with ctx.end) AND widen the inner grid out
		// to ctx.end — so the pin is lost and later-than-anchor inner
		// samples leak into the reduction. Keep the outer reducer as the
		// INSTANT shape (Step=0, End=anchor.End, OuterRange=0) — it
		// reduces the pinned window once per series — widen the inner
		// spine to exactly the pinned window, then broadcast the single
		// per-series value across the step grid. The range-vector sibling
		// of this guard lives in `lowerRangeVectorCall`.
		rw.End = anchor.End()
		// Widen by Offset+Range, matching RangeWindow.InputWindow (#1464) —
		// rw.Step is still 0 here (this branch keeps the outer reducer
		// instant-shaped), so InputWindow's Step<=0 guard can't be reused
		// directly; the same Offset+Range arithmetic is inlined instead.
		widenSubquerySpineReadBy(inner, anchor.End(), anchor.End(), rw.Offset, sub.Range)
		// A preserving outer fn over a name-dropping spine still projects
		// the EMPTY LITERAL rather than nothing, so the API handler's own
		// canonical-shape branch finds the MetricName output it is about
		// to read. (This used to carry a second reason —
		// [chplan.IsDerivedShape] had no *chplan.CrossJoin arm, so a
		// four-column broadcast Project was misclassified as canonical and
		// a consumer emitted `SELECT MetricName` over a scope that has
		// none, real CH code 47. Cerberus issue #2728 gave the classifier
		// that arm, so the misclassification is gone; the handler-side
		// reason above stands on its own.)
		broadcastName := nameExpr
		if broadcastName == nil && rangeFnPreservesName(outer.Func.Name) {
			broadcastName = &chplan.LitString{V: ""}
		}
		if rw.Func == fnPredictLinear {
			// Fit the pinned window once and broadcast it, then forecast
			// from each request-grid evaluation instant, as the
			// pinned-matrix arm of [lowerPredictLinear] does.
			value = predictLinearBroadcastValue(rw, anchor, s)
		}
		return wrapRangeWindowAtBroadcast(rw, ctx, s, broadcastName, value), nil
	case rangeMode:
		// Range mode: the outer reducer in `max_over_time(rate(m[5m])[1h:5m])`
		// must fan across the request's step grid so each anchor in
		// [start, end] emits its own per-window reduction. Without this the
		// outer RangeWindow keeps Step=0 and collapses to a single anchor at
		// end_ts (compat-lane: 502 / single-point matrix). Mirrors the
		// `lowerRangeVectorCall` matrix fan-out introduced for bare
		// range-vector calls — the same gate (ctx.step > 0 with start/end
		// threaded through LowerAtRange) applies here.
		rw.Start = ctx.start.UTC()
		rw.End = ctx.end.UTC()
		rw.Step = ctx.step
		rw.OuterRange = ctx.end.Sub(ctx.start)
		// Widen the inner subquery's anchor grid so it covers the union
		// of the outer evaluation window plus one full subquery range.
		// Without this, the inner stays anchored at `now64(9) - sub.Range`
		// (`lowerSubqueryOverCall`'s `End` defaults to zero because
		// `subqueryAnchor` only honours `@start()` / `@end()`). For every
		// outer anchor `t` in `[ctx.start, ctx.end]` the outer's
		// per-anchor filter `(t - sub.Range, t]` reads the inner's
		// `anchor_ts` column — so the inner anchor grid must extend
		// across `[ctx.start - sub.Range, ctx.end]` or the filter falls
		// outside the emitted inner anchors and the matrix collapses to
		// an empty matrix. Compat-lane manifestation:
		// `avg_over_time(rate(demo_cpu_usage_seconds_total[1m])[2m:10s])`
		// returned [] vs Prom's populated matrix (`#400` Bucket 3).
		//
		// The widening walks the SPINE of the lowered inner plan rather
		// than type-asserting a bare RangeWindow: subquery inners over
		// aggregations (Project[Aggregate[matrix]]), topk (TopK[matrix]),
		// count_values (Project[Aggregate[matrix]]) and the empty-K fold
		// (Filter[matrix]) all wrap their matrix RangeWindow, and nested
		// subqueries stack matrix RangeWindows whose grids must widen
		// cumulatively (each level's child needs a further `Range`
		// of lookback). Compat-lane manifestation of the missing walk:
		// `max_over_time(sum(demo_memory_usage_bytes + ...)[5m:1m])`
		// (and the stddev / quantile / nested-irate siblings) returned
		// [] on query_range while instant answers were correct.
		// Widen by Offset+Range, matching RangeWindow.InputWindow (#1464):
		// the outer's own Offset (rw.Offset, from the subquery's `offset`
		// modifier) shifts every anchor's window back by that much too.
		widenSubquerySpineReadBy(inner, ctx.start, ctx.end, rw.Offset, sub.Range)
	default:
		// Instant eval (no query_range grid): the outer reducer collapses to a
		// single anchor at anchor.End (now concrete via subqueryAnchor's eval-ts
		// fill). Bound the inner subquery scan to the grid window
		// [anchor.End - sub.Range, anchor.End] — symmetric with the range-mode
		// widenSubquerySpine above. Without it the inner leaf reads FULL
		// RETENTION (#1109 GAP-2 axis-1: max_over_time(rate(m[1m])[90d:1s])
		// scanned the whole table). Reuses the same spine walk + the existing
		// maybePushInnerScanTimeBounds emit path; anchoring rw.End on the eval
		// ts keeps the outer reducer and the widened inner grid on one base.
		if anchor.anchored() {
			rw.End = anchor.End()
			if rw.Func == fnPredictLinear && pinned {
				advancePredictLinearHorizon(rw, instantPredictLinearShift(anchor, ctx))
			}
			// Widen by Offset+Range, matching RangeWindow.InputWindow and the
			// range-mode branch above (#1464).
			widenSubquerySpineReadBy(inner, anchor.End(), anchor.End(), rw.Offset, sub.Range)
		}
	}
	if replaceValue {
		// quantile_over_time's out-of-range-phi fold. That fn drops
		// `__name__`, so nameExpr is nil here by construction.
		return projectValueOverInner(rw, s, derivedSampleProjectionLayout(rw), func(sampleRoleRefs) chplan.Expr { return value }), nil
	}
	if nameExpr != nil {
		// The subquery sibling of the matrix/instant name-preservation wrap
		// in lowerRangeVectorCall. Without it the bare RangeWindow reaches
		// the handler as a derived shape and `wrapWithSampleProjection`
		// synthesises `'' AS MetricName`, discarding the name the spine now
		// carries. The wrap's tsExpr rule (`anchor_ts`, re-anchored when
		// `Offset != 0 && !Identity`, else the synthesised instant anchor)
		// reproduces that handler's `matrixWindowOffset` / `synthesizedAnchor`
		// choice exactly, so no reported timestamp moves.
		return wrapRangeWindowPreserveName(rw, s, nameExpr), nil
	}
	return rw, nil
}

// lowerOuterRangeFnOverHistogramSubquery handles lowerOuterRangeFnOverSubquery's
// histogram/mixed-shape arm: inner's rows may carry native histogram samples,
// which the plain float-only RangeWindow path below it must never be built
// over (a ClickHouse "Unknown identifier" 502 — TimestampColumn "anchor_ts" /
// ValueColumn s.ValueColumn name columns a histogram-shaped row publishes
// neither meaningfully; see chplan.HistogramProjection's own doc comment).
//
// Cerberus issue #2545 gave the functions that DO have real histogram
// semantics — count_over_time, present_over_time, last_over_time,
// first_over_time, resets, changes, ts_of_first_over_time,
// ts_of_last_over_time — their own dedicated lowering
// ([selectFnOverExpHistogramSubquery] / [lowerSelectFnOverExpHistogramSubquery],
// histogram_native_subquery_select.go), dispatched from
// [lowerHistogramNativeRoot] ahead of the generic `lower()` path that reaches
// this function, so none of those eight names can reach here any more.
// rate/increase/delta/irate/idelta/sum_over_time/avg_over_time are
// intercepted the same way, one level earlier still, by
// [rangeFnOverExpHistogramSubquery] / [lowerExpHistogramRangeFnOverSubquery]
// (histogram_native_range_fn.go).
//
// The REMAINING functions — max_over_time, min_over_time, stddev_over_time,
// stdvar_over_time, quantile_over_time, mad_over_time, deriv, predict_linear,
// double_exponential_smoothing (holt_winters), ts_of_max_over_time,
// ts_of_min_over_time — are the ones reference Prometheus itself defines no
// real histogram semantics for: each reads only `matrixVal[0].Floats` in
// reference (tsouza/prometheus's promql/functions.go), so an all-histogram
// window has nothing for them to answer and reference itself answers EMPTY
// (annotated with a "histogram(s) ignored" warning cerberus has no wire
// channel for), never an error. [histogramSubqueryFloatOnlyDropFunc] names
// exactly this eleven-function set — cerberus issue #2563, the
// subquery-composition sibling of [rangeVectorFloatOnlyDropFuncs] /
// [dropExpHistogramSamplesForRangeVector]'s identical plain MatrixSelector
// coverage (range_fns.go) — and the tail of this function answers the
// canonical drop-and-empty plan [dropExpHistogramSamples] builds, after
// validating the outer call's own scalar parameter(s) exactly as the
// plain-matrix siblings do: reference validates predict_linear's horizon /
// holt_winters' smoothing factors / quantile_over_time's phi BEFORE ever
// walking the window's samples, so an invalid parameter must still surface
// as an error even though every window is about to answer empty (mirrors
// [validateHistogramDroppingAggregationParam]'s identical param-before-drop
// discipline, histogram_native_drop_aggregation.go). A throwaway RangeWindow
// absorbs [threadOuterRangeFnScalars]'s mutations since nothing downstream
// ever reads them: an empty result has no row for any Value expression —
// original or phi-folded — to appear on.
func lowerOuterRangeFnOverHistogramSubquery(
	outer *parser.Call,
	sub *parser.SubqueryExpr,
	inner chplan.Node,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	kind := liveSampleKind(inner)
	// Cerberus issue #2724: inner may have reached this Histogram/Mixed
	// shape via a further and/unless/or wrapping a mixed `or`, a bare
	// and/unless-forwarded histogram selector, or (since cerberus issue
	// #3227) a bare mixed `or` — any shape [lowerSubquery]'s ordinary
	// dispatch resolves this way, and the validated physical row shape
	// says which continuation applies, so no AST recognizer is needed.
	// [lowerHistogramOrMixedSubqueryOuterFnInput] answers every one of
	// the fifteen SELECT/FOLD-family names for it; anything else
	// (deriv, predict_linear, ...) falls through unmatched to this
	// function's own existing float-only-drop / rejection handling
	// below, unchanged.
	if err := requireMixedPlanPolicy(inner, mixedSubqueryFamily, mixedBespoke); err != nil {
		return nil, err
	}
	if node, matched, err := lowerHistogramOrMixedSubqueryOuterFnInput(inner, kind, outer.Func.Name, sub, s, ctx); matched {
		return node, err
	}
	if !histogramSubqueryFloatOnlyDropFunc(outer.Func.Name) {
		return nil, fmt.Errorf("promql: %s over a subquery wrapping a native-histogram-valued shape is unsupported", outer.Func.Name)
	}
	if _, _, err := threadOuterRangeFnScalars(outer, &chplan.RangeWindow{}, s, ctx); err != nil {
		return nil, err
	}
	return dropExpHistogramSamples(inner, s), nil
}

// subqueryPreservedNameExpr resolves the expression an outer
// `last_over_time` / `first_over_time` over a SUBQUERY projects as the
// MetricName column, and — as its one side effect — widens the subquery
// spine so that expression has something to read.
//
// It returns nil when the name must be dropped, which the caller renders
// as "no MetricName projection at all" (matrix / instant arms) or as the
// empty literal (the `@`-pinned broadcast arm, see the call site).
//
// Why there is no matcher shortcut here: reference Prometheus never
// derives `__name__` from a selector's matchers. promql/engine.go
// computes `dropName := (fn != "last_over_time" && fn != "first_over_time")`
// for the OUTER call, ORs it per series with the INPUT series' own drop
// bit, and then reads the name off `selVS.Series[i].Labels()`. For a
// subquery the input series come from `evalSubquery`, so the outer reducer
// reads whatever name the inner produced — per series. Cerberus reproduces
// that by carrying the name as a COLUMN, never as a constant: a regex
// `__name__` matcher, a selector with no name matcher at all, a nested
// `last_over_time`, and a multi-table fan-out are then all the same case.
//
// The input drop bit needs no separate IR: cerberus already materialises
// it as the VALUE of the MetricName column. `projectValueOverInner`
// stamps `” AS MetricName` for every derived-sample shape, and
// internal/api/format/metric.go's `WithMetricName` omits `__name__`
// entirely for the empty string — so "empty string" IS "name dropped",
// end to end, and `dropName || inputDropName` falls out of carrying the
// column and letting the outer function decide whether to project it.
// wrapBareSubqueryName re-attaches `__name__` to a BARE subquery — one
// with no outer range function to consume it, e.g. `up[5m:1m]` posted
// straight at /api/v1/query.
//
// A bare subquery is a RAW range vector: reference Prometheus applies no
// reducer to it, so there is no `dropName` to apply either and every
// series keeps its own name (`promql/engine.go` only computes
// `dropName` for a *Call over a matrix). Cerberus lowers the shape to an
// Identity RangeWindow whose grouping key is Attributes alone; the
// windowed-array emitter projects exactly the grouping keys, so
// MetricName never reaches the emitted relation and the HTTP layer's
// `isDerivedShape` branch stamps `” AS MetricName` over it. The result
// is a wire answer with no `__name__` — and, worse, two metrics sharing
// an attribute set collapsed into one series.
//
// The fix is the same two-step the outer-reducer path already uses:
// widen every window between here and the name-bearing relation onto the
// MetricName key, then re-expose the canonical 4-column Sample shape so
// `wrapWithSampleProjection` takes its canonical branch instead. Only
// the RangeWindow root is handled: the grid-evaluated inner
// ([subqueryAnchorShape]) already projects MetricName itself, and every
// other bare shape (absent, aggregate) genuinely has no per-series name.
//
// Name-DROPPING inners fall out for free — `rate(m[5m])[1h:5m]` roots at
// a reducing window and `(a - b)[5m:1m]` at a Project holding the empty
// literal, both of which [subquerySpineNameWindows] declines.
//
// A Filter over the root window — the stale-marker drop a subquery over a
// bare selector ends with — stays on top of the re-exposed shape.
func wrapBareSubqueryName(plan chplan.Node, s schema.Metrics) chplan.Node {
	if f, ok := plan.(*chplan.Filter); ok {
		if wrapped := wrapBareSubqueryName(f.Input, s); wrapped != f.Input {
			return &chplan.Filter{Input: wrapped, Predicate: f.Predicate}
		}
		return plan
	}
	rw, ok := plan.(*chplan.RangeWindow)
	if !ok || s.MetricNameColumn == "" {
		return plan
	}
	windows, ok := subquerySpineNameWindows(rw, s)
	if !ok {
		return plan
	}
	for _, w := range windows {
		appendNameGroupKey(w, s)
	}
	return wrapRangeWindowPreserveName(rw, s, &chplan.ColumnRef{Name: s.MetricNameColumn})
}

func subqueryPreservedNameExpr(inner chplan.Node, outerFn string, s schema.Metrics) chplan.Expr {
	if !rangeFnPreservesName(outerFn) {
		return nil
	}
	return subqueryMatrixNameExpr(inner, s)
}

// subqueryMatrixNameExpr is subqueryPreservedNameExpr minus the outer
// reducer's drop-name decision: it answers only "can this lowered
// subquery relation deliver a per-series `__name__`?", widening the
// spine's RangeWindow grouping keys when it can and returning the
// MetricName ColumnRef to read it with (nil when it cannot).
//
// Split out because the drop-name gate is the OUTER function's
// business, and not every consumer has one. `limit_ratio` inside a
// subquery reads the name to reproduce `labels.Hash()` over the INNER
// series' own label set — a question the wrapping reducer never enters
// into.
func subqueryMatrixNameExpr(inner chplan.Node, s schema.Metrics) chplan.Expr {
	if s.MetricNameColumn == "" {
		// A schema with no metric-name column has no per-series name to
		// carry — same branch preservedNameExpr takes at the leaf.
		return nil
	}
	windows, ok := subquerySpineNameWindows(inner, s)
	if !ok {
		return nil
	}
	for _, rw := range windows {
		appendNameGroupKey(rw, s)
	}
	return &chplan.ColumnRef{Name: s.MetricNameColumn}
}

// subquerySpineNameWindows answers, in ONE walk, both halves of the
// name-carrying decision: whether a lowered subquery plan can deliver a
// per-series `__name__` to an outer reducer, and — when it can — every
// RangeWindow between that reducer and the name-bearing relation whose
// windowed-array `GROUP BY` must gain the MetricName key for the name to
// survive.
//
// One walk is the whole point. A separate predicate and mutator would
// have to enumerate the same node set twice, and the emitter punishes any
// disagreement with a hard failure rather than a wrong number:
// internal/chsql/range_window.go projects exactly the grouping keys, so a
// window the predicate accepted but the mutator skipped yields a relation
// with no MetricName while the caller's wrap emits `SELECT MetricName` /
// `GROUP BY MetricName` over it — ClickHouse answers `Unknown identifier`
// (a 502). Returning the windows from the accepting walk makes that
// divergence unrepresentable: a window is widened exactly when the walk
// that found it also accepted the relation beneath it.
//
// Nothing is mutated here, so a spine that turns out to be name-dropping
// is never left half-widened; the caller applies the keys only after the
// walk has accepted the whole spine.
//
// Walking top-down, the arms are:
//
//   - RangeWindow — an Identity wrapper (`Func == ""`, the bare-selector /
//     arithmetic subquery shape) inherits the answer from below. A
//     REDUCING window is upstream's `inputDropName`: `last_over_time` and
//     `first_over_time` keep the name, every other reducer (rate,
//     max_over_time, …) drops it and terminates the walk. Either way the
//     window groups, so an accepted one joins the returned set.
//   - Filter — transparent; the modifier time-bound and the empty-K fold
//     reshape no columns, and a Filter has no grouping key of its own.
//   - UnionAll — a multi-table selector (regex `__name__`, histogram
//     fan-out) unions one arm per physical layout. Every arm must carry a
//     name or the union's MetricName column is only partly populated, and
//     an arm's own windows are spine windows too: this is the arm whose
//     absence from a separate mutator would emit the unknown-identifier
//     SQL above.
//   - Project — terminal ACCEPT when the relation already exposes a
//     name-bearing MetricName output (see [projectCarriesMetricName]).
//     This is the leaf selector Project, the histogram fan-out's
//     `concat(MetricName, '_sum')` arms, and label_replace. It groups
//     nothing, so it contributes no window.
//   - everything else (Aggregate, TopK, count_values, AbsentOverTime,
//     CrossJoin, StepGrid, VectorSetOp, …) — false. Those nodes reshape
//     labels in ways cerberus does not yet carry a name through; their
//     wrapping Project simply has no MetricName slot.
func subquerySpineNameWindows(n chplan.Node, s schema.Metrics) ([]*chplan.RangeWindow, bool) {
	switch v := n.(type) {
	case *chplan.RangeWindow:
		if v.Func != "" && !rangeFnPreservesName(v.Func) {
			return nil, false
		}
		below, ok := subquerySpineNameWindows(v.Input, s)
		if !ok {
			return nil, false
		}
		return append([]*chplan.RangeWindow{v}, below...), true
	case *chplan.Filter:
		return subquerySpineNameWindows(v.Input, s)
	case *chplan.Project:
		if !projectCarriesMetricName(v, s) {
			return nil, false
		}
		// declareSubqueryTimestampRole inserts a schema-only identity
		// projection. It must remain transparent to this walk: terminating at
		// it would accept MetricName while failing to widen the RangeWindow
		// below, so the emitter would group two equally-labelled metrics into
		// one unnamed series.
		if projectIsIdentity(v) {
			return subquerySpineNameWindows(v.Input, s)
		}
		return nil, true
	case *chplan.UnionAll:
		if len(v.Inputs) == 0 {
			return nil, false
		}
		var windows []*chplan.RangeWindow
		for _, in := range v.Inputs {
			armWindows, ok := subquerySpineNameWindows(in, s)
			if !ok {
				return nil, false
			}
			windows = append(windows, armWindows...)
		}
		return windows, true
	}
	// Grouping-free relations that still expose a name — the set
	// operators and the LWR collapse — answer through the shared
	// predicate. They contribute no window because they have no
	// grouping key to widen.
	return nil, nodeCarriesMetricName(n, s)
}

func projectIsIdentity(p *chplan.Project) bool {
	if len(p.Projections) == 0 || len(p.Replacements) != 0 {
		return false
	}
	for _, projection := range p.Projections {
		ref, ok := projection.Expr.(*chplan.ColumnRef)
		if !ok || ref.Name == "" || chplan.ProjectionOutputName(projection) != ref.Name {
			return false
		}
	}
	return true
}

// nodeCarriesMetricName reports whether n's output relation exposes a
// MetricName column holding a REAL per-series name (as opposed to the
// empty string every derived-sample shape stamps, which internal/api/
// format/metric.go reads as "no `__name__`").
//
// It answers for the GROUPING-FREE half of the plan vocabulary — the
// nodes that pass rows through without re-keying them:
//
//   - Scan — the base metrics relation; MetricName is one of its own
//     columns, so a selector that reaches the emitter without a shaping
//     Project (the native-eligible shape) still carries the name.
//   - Filter / RangeLWR / RangeWindowStaleResample — transparent; none
//     reshapes the column set. RangeLWR and RangeWindowStaleResample are the
//     fan-out and native (timeSeriesResampleToGridWithStaleness) halves of
//     the SAME staleness lowering, chosen per deployment by
//     [RangeLowerers.Staleness], and the native emitter selects and groups
//     by MetricName exactly as the fan-out one does. Listing only one of
//     them would make `__name__` survive a subquery on a ClickHouse old
//     enough to lack ts_grid and vanish on a newer one — the same query,
//     two answers, decided by the server version.
//   - Project — terminal, via [projectCarriesMetricName]. A Project that
//     names MetricName with the empty literal has dropped it and is NOT
//     walked through; one that names it at all is authoritative.
//   - UnionAll — every arm must carry a name, or the union's column is
//     only partly populated.
//   - VectorSetOp / NaryVectorSetOp — set operators forward each
//     surviving row's own labels, so the name survives exactly when the
//     arms that CONTRIBUTE rows carry one. `or` unions both sides; `and`
//     and `unless` emit LHS rows only, so the RHS is irrelevant there.
//     internal/chsql/vector_set_op.go's `vectorSetOpArmIsDerivedShape`
//     makes the same call on the emit side — an arm it classifies as
//     derived gets `” AS MetricName` stamped, which is why a
//     RangeWindow / Aggregate arm is rejected here rather than walked.
//
// Everything else — RangeWindow, Aggregate, TopK, CrossJoin, StepGrid,
// … — reshapes labels in ways that either group the name away or need a
// window widened first, which is [subquerySpineNameWindows]'s job.
func nodeCarriesMetricName(n chplan.Node, s schema.Metrics) bool {
	if s.MetricNameColumn == "" {
		return false
	}
	switch v := n.(type) {
	case *chplan.Scan:
		return true
	case *chplan.Filter:
		return nodeCarriesMetricName(v.Input, s)
	case *chplan.RangeLWR:
		return nodeCarriesMetricName(v.Input, s)
	case *chplan.RangeWindowStaleResample:
		return nodeCarriesMetricName(v.Input, s)
	case *chplan.Project:
		return projectCarriesMetricName(v, s)
	case *chplan.UnionAll:
		if len(v.Inputs) == 0 {
			return false
		}
		for _, in := range v.Inputs {
			if !nodeCarriesMetricName(in, s) {
				return false
			}
		}
		return true
	case *chplan.VectorSetOp:
		if v.Op == chplan.VectorSetOr && !nodeCarriesMetricName(v.Right, s) {
			return false
		}
		return nodeCarriesMetricName(v.Left, s)
	case *chplan.NaryVectorSetOp:
		if len(v.Arms) == 0 {
			return false
		}
		if v.Op != chplan.VectorSetOr {
			return nodeCarriesMetricName(v.Arms[0], s)
		}
		for _, arm := range v.Arms {
			if !nodeCarriesMetricName(arm, s) {
				return false
			}
		}
		return true
	}
	return false
}

// projectCarriesMetricName reports whether p outputs a MetricName column
// that names a real metric.
//
// A `LitString{V: ""}` output is `projectValueOverInner`'s (and
// lowerAggregate's) already-dropped name — upstream's `inputDropName=true`
// — so it is rejected and the outer reducer falls back to the empty
// literal, which is both the correct answer and the narrower plan. A
// NON-empty literal is a genuine constant name (the histogram companion
// arm's `'<base>_count'`) and is accepted. A Projections-less Project
// passes its input's columns through under `SELECT *`, but its
// Replacements may rebind MetricName, so it is not walked through.
func projectCarriesMetricName(p *chplan.Project, s schema.Metrics) bool {
	for _, proj := range p.Projections {
		if chplan.ProjectionOutputName(proj) != s.MetricNameColumn {
			continue
		}
		lit, isLit := proj.Expr.(*chplan.LitString)
		return !isLit || lit.V != ""
	}
	return false
}

// canonicalRangeWindowFunc maps a parsed PromQL function name to the
// name the chsql emitter's RangeWindow dispatch switches on. Only
// holt_winters / double_exponential_smoothing need this: the upstream
// parser only recognises the `double_exponential_smoothing` spelling
// (the legacy `holt_winters` name was removed upstream and is rejected
// at parse time), but the emitter's dispatch — and the shared vocabulary
// [chplan.IsPromQLRangeWindowFunc] reads — key on the IR's "holt_winters"
// name regardless of source spelling. Every gate that asks whether a
// function is a range-vector reducer canonicalises through here first, so
// the vocabulary carries one entry per reducer rather than one per
// spelling.
func canonicalRangeWindowFunc(name string) string {
	if name == "double_exponential_smoothing" {
		return fnHoltWinters
	}
	return name
}

// histogramSubqueryFloatOnlyDropFunc answers whether outerFn is one of the
// eleven range-vector reducers reference Prometheus defines no real
// histogram semantics for — the subquery-composition sibling of
// [rangeVectorFloatOnlyDropFuncs] (range_fns.go), which names the identical
// vocabulary for the plain-MatrixSelector shape (cerberus issue #2563).
//
// Eight names (deriv, mad_over_time, stddev_over_time, stdvar_over_time,
// min_over_time, max_over_time, ts_of_max_over_time, ts_of_min_over_time)
// are exactly [rangeVectorFloatOnlyDropFuncs]'s own vocabulary, reused
// directly rather than duplicated. The remaining three — predict_linear,
// holt_winters (and its `double_exponential_smoothing` parse spelling,
// hence the [canonicalRangeWindowFunc] normalisation), quantile_over_time —
// are excluded from that map only because they resolve their own
// MatrixSelector argument at their own dedicated call site rather than
// through lowerRangeVectorCall's generic fallthrough (see that map's own
// doc); range_fns.go's own [dropExpHistogramSamplesForRangeVector] call
// sites for those three establish the identical Floats-only read for their
// plain-matrix-selector form, which this widens to the
// subquery-wraps-subquery composition.
func histogramSubqueryFloatOnlyDropFunc(outerFn string) bool {
	if rangeVectorFloatOnlyDropFuncs[outerFn] {
		return true
	}
	switch canonicalRangeWindowFunc(outerFn) {
	case fnPredictLinear, fnHoltWinters, fnQuantileOverTime:
		return true
	default:
		return false
	}
}

// threadOuterRangeFnScalars extracts and validates the extra scalar
// argument(s) an outer range-vector function over a subquery requires,
// beyond the subquery itself — mirroring lowerPredictLinear /
// lowerHoltWinters / lowerQuantileOverTime's literal-vs-computed
// extraction in range_fns.go, adapted for the arg POSITIONS this call
// shape uses: predict_linear / holt_winters carry the subquery at
// outer.Args[0] with the trailing scalar(s) after it; quantile_over_time
// carries phi at outer.Args[0] with the subquery at outer.Args[1] (its
// PromQL signature is `quantile_over_time(phi, v[range])`).
//
// Functions outside this set (rate, *_over_time without extra scalars,
// …) fall through untouched: value is rw's own Value column and
// replaceValue is false.
//
// The returned value is the expression the caller should ultimately
// project as the Value column: ordinarily rw's own Value column, or —
// for quantile_over_time with an out-of-range literal phi —
// PromQL-spec's ±Inf / NaN constant, with replaceValue=true telling the
// caller to fold it in via projectValueOverInner /
// wrapRangeWindowAtBroadcast instead of forwarding rw's own aggregate.
func threadOuterRangeFnScalars(
	outer *parser.Call, rw *chplan.RangeWindow, s schema.Metrics, ctx lowerCtx,
) (value chplan.Expr, replaceValue bool, err error) {
	value = &chplan.ColumnRef{Name: s.ValueColumn}
	switch outer.Func.Name {
	case fnPredictLinear:
		if len(outer.Args) != 2 {
			return nil, false, fmt.Errorf("promql: predict_linear expects 2 arguments, got %d", len(outer.Args))
		}
		if t, ok := tryScalarLiteral(outer.Args[1]); ok {
			rw.Scalars = []float64{t}
		} else {
			// A chplan.RangeWindow scalar argument is evaluated inside the
			// windowed-array emitter, whose scope carries the window's own arrays
			// rather than a per-row evaluation anchor, so the value binds once per
			// statement here.
			computed, cerr := lowerScalarArg(outer.Args[1], s, ctx.withPinnedScalars())
			if cerr != nil {
				return nil, false, cerr
			}
			rw.ScalarExprs = []chplan.Expr{computed}
		}
	case "holt_winters", "double_exponential_smoothing":
		if len(outer.Args) != 3 {
			return nil, false, fmt.Errorf("promql: holt_winters expects 3 arguments, got %d", len(outer.Args))
		}
		sf, tf, sfExpr, tfExpr, ferr := holtWintersFactors(outer.Args[0], outer.Args[1], outer.Args[2], s, ctx)
		if ferr != nil {
			return nil, false, ferr
		}
		bindHoltWintersFactors(rw, sf, tf, sfExpr, tfExpr)
	case fnIntegral:
		if len(outer.Args) != integralWithStrategyArity {
			// The one-argument form: the emitter's default strategy.
			return value, false, nil
		}
		if strategy, ok := tryScalarLiteral(outer.Args[1]); ok {
			rw.Scalars = []float64{strategy}
		} else {
			// A chplan.RangeWindow scalar argument is evaluated inside the
			// windowed-array emitter, whose scope carries the window's own arrays
			// rather than a per-row evaluation anchor, so the value binds once per
			// statement here.
			computed, cerr := lowerScalarArg(outer.Args[1], s, ctx.withPinnedScalars())
			if cerr != nil {
				return nil, false, cerr
			}
			rw.ScalarExprs = []chplan.Expr{computed}
		}
	case "quantile_over_time":
		if len(outer.Args) != 2 {
			return nil, false, fmt.Errorf("promql: quantile_over_time expects 2 arguments, got %d", len(outer.Args))
		}
		if phi, ok := tryScalarLiteral(outer.Args[0]); ok {
			if infValue, replace := outOfRangePhiInf(phi); replace {
				// Out-of-range / NaN literal: feed the same in-domain
				// sentinel the non-subquery lowering uses to the inner
				// aggregate and fold the spec value on the way out.
				rw.Scalars = []float64{quantileSentinelPhi}
				return &chplan.LitFloat{V: infValue}, true, nil
			}
			rw.ScalarExprs = []chplan.Expr{&chplan.LitFloat{V: phi}}
		} else {
			// A chplan.RangeWindow scalar argument is evaluated inside the
			// windowed-array emitter, whose scope carries the window's own arrays
			// rather than a per-row evaluation anchor, so the value binds once per
			// statement here.
			computed, cerr := lowerScalarArg(outer.Args[0], s, ctx.withPinnedScalars())
			if cerr != nil {
				return nil, false, cerr
			}
			rw.ScalarExprs = []chplan.Expr{computed}
		}
	}
	return value, false, nil
}

// widenSubquerySpineReadBy widens the spine n to everything a reducer
// anchored over [start, end] reads through windows of the given range
// moved back by offset: the reducer reads the spine rows anchored in
// (t - offset - rng, t - offset] for every anchor t.
//
// A spine RangeWindow is laid exactly over that span, in the frame its
// anchors are published in ([subquerySpineReadSpan]), so a far offset
// moves the grid back rather than stretching it across the whole offset. Any other
// spine node keeps [chplan.OffsetSpan]'s cover of the span.
func widenSubquerySpineReadBy(n chplan.Node, start, end time.Time, offset, rng time.Duration) {
	widenSubquerySpineTo(n, func(node chplan.Node) (time.Time, time.Time) {
		if rw, ok := node.(*chplan.RangeWindow); ok {
			return subquerySpineReadSpan(rw, start, end, offset, rng)
		}
		return chplan.OffsetSpan(start, end, offset, rng)
	})
}

// subquerySpineReadSpan is the [Start, End] grid rw must span so the
// anchors it publishes cover (start - offset - rng, end - offset].
//
// Every subquery lowering publishes its per-row anchor under `anchor_ts`,
// which is what the reducer reads, and a window's `anchor_ts` is its
// offset-shifted grid point, End - rw.Offset - i·step (chsql's
// gridAnchorFrag). The grid therefore moves back by the reducer's offset
// less the shift rw's own anchors already carry.
func subquerySpineReadSpan(rw *chplan.RangeWindow, start, end time.Time, offset, rng time.Duration) (time.Time, time.Time) {
	shift := offset - rw.Offset
	return start.Add(-rng).Add(-shift), end.Add(-shift)
}

// spineSpan names the [start, end] span a spine windowing node is
// re-anchored to.
type spineSpan func(chplan.Node) (time.Time, time.Time)

// widenSubquerySpine threads the range-mode evaluation window down a
// lowered subquery plan's spine: every matrix RangeWindow / RangeBucketFanout
// on the spine is re-anchored to emit one row per anchor across [start, end],
// and its OWN input spine widens per its own InputWindow (Offset+Range /
// Offset+Lookback of lookback) so each of its anchors finds the samples it
// needs. Wrapper nodes the subquery lowerings interpose (Project / Aggregate
// / TopK / Filter / HistogramProjection) pass the requirement through
// unchanged — they reshape rows per anchor but don't move time. VectorSetOp
// widens both of its arms unconditionally, reaching both the flat node
// combineMixedAggregateBranches emits and the 2-level nesting composers
// like lowerSumOrAvgMixedOrSubqueryFoldFnRange (cerberus issue #2715) build
// from independent mixedOrShadowUnless arms.
//
// Instant-shape RangeWindows / RangeBucketFanouts (Step == 0) terminate the
// walk: they resolve a single anchor themselves and appear only below
// shapes (e.g. the scalar-argument subplans) whose evaluation is
// per-statement by contract.
func widenSubquerySpine(n chplan.Node, start, end time.Time) {
	widenSubquerySpineTo(n, func(chplan.Node) (time.Time, time.Time) { return start, end })
}

// widenSubquerySpineTo is [widenSubquerySpine] with each spine windowing
// node's span chosen by span; the inputs below those nodes widen per
// their own InputWindow.
func widenSubquerySpineTo(n chplan.Node, span spineSpan) {
	switch v := n.(type) {
	case *chplan.RangeWindow:
		if v.Step <= 0 {
			return
		}
		start, end := span(v)
		v.Start = start.UTC()
		v.End = end.UTC()
		// A span longer than a time.Duration saturates here;
		// chplan.SpanSteps then counts the grid from Start and End.
		v.OuterRange = end.Sub(start)
		// PromQL evaluates a subquery's inner samples on an
		// absolute-epoch grid (phase 0), independent of the outer
		// query_range start/step. This is the single choke point that
		// re-anchors every inner matrix grid in range mode (incl. nested
		// subqueries — the recursion below re-enters this arm for each
		// stacked inner RangeWindow), so snapping the grid base here
		// covers them all. The outer reducer built in
		// lowerOuterRangeFnOverSubquery is NOT walked by this function, so
		// it correctly keeps StepAlign=false (the outer query_range grid
		// uses user start + k*step, not epoch-aligned).
		v.StepAlign = true
		// Widen by Offset+Range of lookback (the window is
		// [End-Offset-Range, End-Offset]) via the single shared owner of this
		// arithmetic — chplan.ReanchorRange and the solver planner's grid
		// prediction call the same method so all three stay consistent (#1464).
		inStart, inEnd := v.InputWindow(start, end)
		// A stale-marker bucket layout beneath this window reads the same
		// widened input, one step earlier for the epoch-aligned grid.
		rebindStaleMarkerLayouts(v.Input, staleLayoutWindowBound(v.TimestampColumn, inStart.Add(-v.Step), inEnd))
		widenSubquerySpine(v.Input, inStart, inEnd)
	case *chplan.RangeBucketFanout:
		// Gated on OuterRange > 0 (already-set, not merely Step > 0): a
		// RangeBucketFanout in the CLASSIC (Start, End, Step) grid mode —
		// the histogram-quantile / histogram-value-fn bucket fan-out, or
		// the ambient-grid subquery-inner continuations
		// (histogram_native_subquery_select.go /
		// histogram_native_range_fn.go's own RangeBucketFanout builders) —
		// is NOT part of this subquery's OWN outer-range widening chain
		// even when it appears somewhere inside wideInner (cerberus issue
		// #2726's doubly-nested composition re-lowers innerSub.Expr
		// through the ordinary histogram-native machinery, which builds
		// exactly this classic shape for a bare/value-fn selector). That
		// node was already correctly gridded at ITS OWN lowering time
		// (ctx.start/ctx.end there already account for the widened
		// Range); blindly re-gridding it here — as an earlier version of
		// this arm did — silently OVERWROTE that already-correct grid
		// with values derived from a completely unrelated step/lookback,
		// a shape-confusion bug this gate exists to prevent. Only a
		// fanout already IN OuterRange mode (built by this issue's own
		// buildOuterRangeSubqueryFanout) is re-anchored, mirroring the
		// RangeWindow arm immediately above exactly.
		if v.Step <= 0 || v.OuterRange <= 0 {
			return
		}
		start, end := span(v)
		v.Start = start.UTC()
		v.End = end.UTC()
		v.OuterRange = end.Sub(start)
		v.StepAlign = true
		inStart, inEnd := v.InputWindow(start, end)
		widenSubquerySpine(v.Input, inStart, inEnd)
	case *chplan.HistogramProjection:
		widenSubquerySpineTo(v.Input, span)
	case *chplan.VectorSetOp:
		// combineMixedAggregateBranches (post the MixedDropCollisions
		// refactor) always emits exactly one flat VectorSetOp, so this arm
		// is not walking shared node pointers under a single instance.
		// Genuine 2-level nesting comes from composers like
		// lowerSumOrAvgMixedOrSubqueryFoldFnRange, which builds its
		// histPure/floatPure arms via two independent
		// mixedOrShadowUnless-produced VectorSetOps and then wraps THOSE in
		// one more via combineMixedAggregateBranches — three distinct nodes,
		// not shared references. Visiting both arms unconditionally is what
		// reaches every windowed leaf in either the flat or the nested case.
		widenSubquerySpineTo(v.Left, span)
		widenSubquerySpineTo(v.Right, span)
	case *chplan.Project:
		if v.SubqueryGrid {
			return
		}
		widenSubquerySpineTo(v.Input, span)
	case *chplan.Aggregate:
		widenSubquerySpineTo(v.Input, span)
	case *chplan.TopK:
		widenSubquerySpineTo(v.Input, span)
	case *chplan.Filter:
		widenSubquerySpineTo(v.Input, span)
	}
}

// instantTransformFns is the set of sample-preserving instant-vector
// transforms whose subquery lowering rides the Identity wrap.
//
// Membership rule — a function belongs here iff BOTH hold:
//
//  1. cerberus already lowers it in instant position (surface parity),
//     and its lowering is a PER-SAMPLE MAP: exactly one output row per
//     input sample, carrying that sample's OWN timestamp, with Value
//     and/or Attributes computed from that row alone. A pure reordering
//     of the sample set counts — reference builds a matrix from each
//     anchor's instant result, which discards order, so `sort` and its
//     siblings are observationally identity here.
//  2. re-evaluating it at every anchor therefore commutes with "take the
//     latest sample in the anchor's window": transform-then-select and
//     select-then-transform agree row for row, which is exactly what the
//     Identity RangeWindow computes.
//
// Three families are excluded because they break (1):
//
//   - COLLAPSING — instant aggregations, `absent`, `scalar`, and the
//     latest-per-series collapse: many samples in, one row out, so the
//     per-sample timestamps the Identity wrap selects on are gone.
//   - ANCHOR-SYNTHESISING — `time`, `vector`, `range`/`step`/`start`/`end`
//     and the ZERO-ARG date forms: their row is stamped with the
//     evaluation anchor rather than a stored sample's timestamp, so
//     there is nothing for the wrap to carry forward. This is why the
//     predicate is call-shaped rather than name-only ([isInstantTransformCall]):
//     `hour(v)` is admissible, `hour()` is not.
//   - CROSS-SAMPLE — `histogram_quantile` / `histogram_quantiles` fan in
//     across the `le` series at a shared anchor: they read rows other than
//     the sample being mapped, so "latest per series first" is not the
//     same query.
//
// The `histogram_*` VALUE accessors are admissible under (1) — each is
// arithmetic over one exp-histogram row's own columns — but only through
// [lowerHistogramValueFnPerSample], the inRangeVector arm that skips the
// argMax collapse the instant and range shapes apply.
var instantTransformFns = map[string]struct{}{
	// Unary math + the multi-arg clamp/round shapes: pure Value maps.
	"abs":      {},
	"ceil":     {},
	"floor":    {},
	"round":    {},
	"sqrt":     {},
	"exp":      {},
	"ln":       {},
	"log2":     {},
	"log10":    {},
	"sgn":      {},
	"clamp":    {},
	fnClampMin: {},
	fnClampMax: {},

	// Trigonometric family + degree/radian conversion — the same
	// per-row Value map as the block above (instantFnCH).
	"acos":  {},
	"acosh": {},
	"asin":  {},
	"asinh": {},
	"atan":  {},
	"atanh": {},
	"cos":   {},
	"cosh":  {},
	"sin":   {},
	"sinh":  {},
	"tan":   {},
	"tanh":  {},
	"deg":   {},
	"rad":   {},

	// Label rewrites: per-sample Attributes maps, Value untouched.
	fnLabelReplace: {},
	fnLabelJoin:    {},
	// `info(v[, {matchers}])` joins identity-matched labels off the
	// info metric onto each of v's samples. It rewrites Attributes and
	// leaves TimeUnix / Value untouched — the same sample-preserving
	// contract label_replace / label_join satisfy — so the Identity wrap
	// models `info(m)[5m:1m]` exactly as it models `label_replace(m,…)[5m:1m]`.
	"info": {},

	// Date components, in their ONE-ARGUMENT form only.
	// `year(v)` maps the row's Value to a float; the zero-arg forms synthesise an
	// anchor-stamped row instead and are rejected by the arity half of
	// [isInstantTransformCall]. timestamp is evaluated through the grid
	// lowering: the identity window stamps TimeUnix with its anchor and
	// cannot preserve the original sample time that timestamp(selector) reads.
	"year":          {},
	"month":         {},
	"day_of_month":  {},
	"day_of_week":   {},
	"day_of_year":   {},
	"days_in_month": {},
	"hour":          {},
	"minute":        {},

	// Sorting: reference discards the ordering when it folds each
	// anchor's instant result into the subquery's matrix, so these are
	// identity on the sample set.
	"sort":            {},
	"sort_desc":       {},
	fnSortByLabel:     {},
	fnSortByLabelDesc: {},

	// Native-histogram value accessors: arithmetic over a single
	// exp-histogram row's own columns.
	"histogram_count":    {},
	"histogram_sum":      {},
	"histogram_avg":      {},
	"histogram_stddev":   {},
	"histogram_stdvar":   {},
	"histogram_fraction": {},
}

func isInstantTransformFn(name string) bool {
	_, ok := instantTransformFns[name]
	return ok
}

// isInstantTransformCall applies the membership rule of
// [instantTransformFns] to a concrete call site rather than to a bare
// name. Every admissible member is a map over an instant-vector
// argument, so a member invoked with NO arguments is by construction the
// anchor-synthesising form (the zero-arg date functions, whose lowering
// is [lowerDateFnNoArg]) and is not admissible.
func isInstantTransformCall(c *parser.Call) bool {
	return len(c.Args) > 0 && isInstantTransformFn(c.Func.Name)
}

// subqueryInstantSafe reports whether every node in the call's subtree
// is sample-preserving under the Identity-wrap subquery lowering:
//
//   - no MatrixSelector / SubqueryExpr (range windows collapse the
//     per-sample timestamps);
//   - no AggregateExpr (instant aggregation collapses to one
//     eval-anchored row — the aggregate path owns those shapes);
//   - no Calls outside the instant-transform set except `pi()`
//     (a parse-time constant). `time()` / `vector()` / zero-arg date fns
//     synthesise eval-anchored rows; `scalar()` binds an
//     instant-anchored constant — all of which would diverge from the
//     per-anchor re-evaluation reference performs.
//
// Nested calls are checked with the same call-shaped predicate the top
// level uses, so `hour(hour(v))` is safe while `hour(hour())` is not.
func subqueryInstantSafe(call *parser.Call) bool {
	safe := true
	parser.Inspect(call, func(n parser.Node, _ []parser.Node) error {
		switch v := n.(type) {
		case *parser.MatrixSelector, *parser.SubqueryExpr, *parser.AggregateExpr:
			safe = false
		case *parser.Call:
			if !isInstantTransformCall(v) && v.Func.Name != "pi" {
				safe = false
			}
		}
		return nil
	})
	return safe
}

// subqueryStalenessLookback is the per-anchor lookback every subquery
// lowering applies: reference Prometheus evaluates the subquery's inner
// expression as an instant query at each anchor, and instant selector
// evaluation uses the engine's lookback delta — 5 minutes by default
// (promql.defaultLookbackDelta). It is the same window the top-level
// instant selector seam uses, hence the alias rather than a second
// literal: an anchor carries forward the last sample within 5m of it,
// and an anchor with no sample in that window emits nothing.
//
// Deriving the lookback from the subquery STEP instead (the shape this
// replaced) is wrong in both directions — a step shorter than the
// scrape interval silently drops anchors that reference carries a value
// forward to, and a step longer than 5m resurrects samples reference
// considers stale.
const subqueryStalenessLookback = instantLookback

// lowerSubqueryOverAbsent — `absent(<v>)[<range>:<step>]`, typically
// under an outer reducer (`max_over_time(absent(up)[5m:1m])`).
//
// absent() is not sample-preserving — the synthesised `{} 1` row only
// exists where data is MISSING — so the Identity wrap can't model it.
//
// Bare-selector arguments ride the AbsentOverTime machinery on the
// SUBQUERY's anchor grid: one row per anchor across
// [end − sub.Range, end] spaced by step (widened to
// [start − sub.Range, end] in range mode so every outer anchor's
// lookback finds inner anchors) whose `(anchor − 5m, anchor]`
// staleness window holds zero matching samples. That is exactly
// reference Prometheus's evaluation — `absent(v)` at each subquery
// step is an instant eval with the default 5m lookback — including
// the window-edge behaviour where anchors preceding the series' first
// sample report 1 (compat-lane manifestation: cerberus's previous
// global table-emptiness check returned [] for
// `max_over_time(absent(demo_memory_usage_bytes)[5m:1m])` while the
// reference emitted 1 for the leading anchors of the window). The
// synthesised labels come from the matcher-equality rule the instant
// absent shares (synthLabelsFromMatchers).
//
// Non-selector arguments (`absent(sum(up))[5m:1m]`) keep the instant
// lowering's documented global-emptiness posture, fanned across the
// grid via lowerAbsent's StepGrid range mode.
//
// An `@`-pinned subquery (`absent(v)[5m:1m] @ <ts>`) evaluates its own
// [pin-Range, pin] window once, overriding range mode wherever the two
// disagree — the same precedence subqueryGridCtx applies to every other
// subquery inner shape (#2071).
//
// A zero eval anchor (plain Lower() without LowerAt* threading) cannot
// materialise the grid's literal timestamps; the wire handlers always
// thread eval times, so the guard is unreachable via HTTP.
func lowerSubqueryOverAbsent(
	sub *parser.SubqueryExpr,
	call *parser.Call,
	step time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	if ctx.end.IsZero() {
		return nil, fmt.Errorf("promql: subquery over absent() requires query eval-time context (use LowerAt)")
	}
	anchor, err := subqueryAnchor(sub, ctx)
	if err != nil {
		return nil, err
	}
	// An `@`-pinned subquery (`@ <ts>` / `@ start()` / `@ end()`) evaluates
	// its OWN window once, at the pin, overriding range mode wherever the
	// two disagree — mirrors subqueryGridCtx's precedence for every other
	// subquery inner shape. Absent no `@` pin: range mode fans one absence
	// indicator per outer anchor, so the grid reaches back a full subquery
	// range before the QUERY start — the leading anchors otherwise have no
	// inner anchors to reduce. Instant eval has no query start and reaches
	// back from the eval timestamp. (ctx.end is non-zero here by the guard
	// above, so the unpinned range check is exactly ctx.rangeMode().)
	var gridStart, gridEnd time.Time
	switch {
	case subqueryPinned(sub):
		gridEnd = anchor.End()
		gridStart = anchor.End().Add(-sub.Range)
	case ctx.rangeMode():
		gridEnd = ctx.end
		gridStart = ctx.start.Add(-sub.Range)
	default:
		gridEnd = ctx.end
		gridStart = ctx.end.Add(-sub.Range)
	}

	// The SUBQUERY's own `offset` shifts WHICH instants it evaluates, so
	// the whole anchor grid moves back with it — and the emitted anchor
	// timestamps move too, because a subquery's samples ARE its evaluation
	// instants. This mirrors subqueryGridCtx, which shifts the grid the
	// same way for every other subquery inner.
	//
	// It deliberately does NOT ride chplan.AbsentOverTime.Offset, even
	// though the node has that field. That field carries the opposite
	// output contract: its emitter shifts the internal grid but adds the
	// offset back on the OUTPUT timestamp (chsql's absentGridAnchorFrag),
	// so `absent_over_time(v[5m] offset 10m)` reports at the request's own
	// anchors. That is right for a range-vector function over an
	// offset-carrying selector and wrong here, where an enclosing reducer
	// selects inner anchors BY their timestamps and already applies the
	// same offset to its own window — using both applies the shift twice
	// and the two anchor ranges come out disjoint (empty result).
	gridStart = gridStart.Add(-anchor.Offset)
	gridEnd = gridEnd.Add(-anchor.Offset)

	matrixShape := func(inner chplan.Node) chplan.Node {
		return &chplan.Project{
			Roles: metricRoles(s),
			Input: inner,
			Projections: []chplan.Projection{
				{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
				{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: "anchor_ts"},
				{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
			},
		}
	}

	if len(call.Args) == 1 {
		if vs, ok := unwrapParens(call.Args[0]).(*parser.VectorSelector); ok {
			vsNoMod, rangeCtx := stripSelectorModifierForRangeVector(vs, ctx)
			// lowerAbsencePresenceSelector, not lowerVectorSelector: this
			// AbsentOverTime.Input only ever needs the row's existence
			// (its TimestampColumn), never s.ValueColumn, so an
			// exponential-histogram selector — which has no Value column
			// to route through the ordinary Sample-shape pipeline — must
			// bypass expHistogramSelectorRouting the same way the instant
			// absent() and absent_over_time() bare-selector arms already
			// do (cerberus issue #2602, the subquery sibling of #2443).
			inner, err := lowerAbsencePresenceSelector(&vsNoMod, s, rangeCtx)
			if err != nil {
				return nil, err
			}
			return matrixShape(&chplan.AbsentOverTime{
				Input:            inner,
				SynthLabels:      synthLabelsFromMatchers(vs.LabelMatchers),
				Range:            subqueryStalenessLookback,
				Start:            gridStart.UTC(),
				End:              gridEnd.UTC(),
				Step:             step,
				TimestampColumn:  s.TimestampColumn,
				ValueColumn:      s.ValueColumn,
				MetricNameColumn: s.MetricNameColumn,
				AttributesColumn: s.AttributesColumn,
			}), nil
		}
	}

	inner, err := lowerAbsent(call, s, ctx.onGrid(gridStart.UTC(), gridEnd.UTC(), step))
	if err != nil {
		return nil, err
	}
	return matrixShape(inner), nil
}

// lowerAbsentOverTimeOverSubquery — `absent_over_time(<inner>[<range>:<step>])`.
//
// Reference semantics (promql/engine.go, funcAbsentOverTime): the
// argument is evaluated to a MATRIX first — for a subquery, by
// re-evaluating `<inner>` as an instant query at every anchor of the
// subquery's own grid — and the function emits `1` at each outer step
// whose matrix came back empty. "Absent at outer anchor t" is therefore
// exactly "the subquery produced no row in `(t − <range>, t]`", which is
// the AbsentOverTime node's own contract with the subquery's matrix
// relation standing in for the scan it usually reads.
//
// The synthesised series carries NO labels: upstream's
// createLabelsForAbsentFunction lifts matchers only off a VectorSelector
// or MatrixSelector argument and returns labels.EmptyLabels() for every
// other shape, a SubqueryExpr included.
func lowerAbsentOverTimeOverSubquery(
	outer *parser.Call,
	sub *parser.SubqueryExpr,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	if len(outer.Args) != 1 {
		return nil, fmt.Errorf("promql: absent_over_time() expects 1 argument, got %d", len(outer.Args))
	}
	inner, err := lowerSubquery(sub, s, ctx)
	if err != nil {
		return nil, err
	}
	anchor, err := subqueryAnchor(sub, ctx)
	if err != nil {
		return nil, err
	}

	a := &chplan.AbsentOverTime{
		// Every subquery lowering reports its per-row anchor under
		// `anchor_ts`; rename it to the schema timestamp column so the
		// emitter's own `anchor_ts` output aliases cannot collide with —
		// or cyclically self-reference — the input relation's column of
		// the same name.
		Input: &chplan.Project{
			Roles: metricRoles(s),
			Input: inner,
			Projections: []chplan.Projection{
				{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
				{Expr: &chplan.ColumnRef{Name: chplan.RangeWindowAnchorColumn}, Alias: s.TimestampColumn},
				{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
			},
		},
		SynthLabels:      nil,
		Range:            sub.Range,
		End:              anchor.End(),
		Offset:           anchor.Offset,
		TimestampColumn:  s.TimestampColumn,
		ValueColumn:      s.ValueColumn,
		MetricNameColumn: s.MetricNameColumn,
		AttributesColumn: s.AttributesColumn,
	}

	// Grid selection mirrors lowerOuterRangeFnOverSubquery's three arms:
	// an `@`-pinned subquery evaluates ONE window and broadcasts the
	// verdict, range mode fans one verdict per request step, instant mode
	// keeps the single anchor. Each arm widens the inner spine by
	// Offset+Range so every outer anchor's lookback finds inner anchors.
	switch {
	case ctx.rangeMode() && subqueryPinned(sub):
		widenSubquerySpineReadBy(a.Input, anchor.End(), anchor.End(), a.Offset, sub.Range)
		return wrapAbsentOverTimeAtBroadcast(a, ctx, s), nil
	case ctx.rangeMode():
		a.Start = ctx.start.UTC()
		a.End = ctx.end.UTC()
		a.Step = ctx.step
		widenSubquerySpineReadBy(a.Input, ctx.start, ctx.end, a.Offset, sub.Range)
	default:
		if a.End.IsZero() && !ctx.end.IsZero() {
			a.End = ctx.end.UTC()
		}
		if !a.End.IsZero() {
			widenSubquerySpineReadBy(a.Input, a.End, a.End, a.Offset, sub.Range)
		}
	}
	return a, nil
}

// subqueryPinned reports whether an `@` modifier fixes the subquery's
// evaluation instant (`@ <ts>`, `@ start()`, `@ end()`). A pinned
// subquery evaluates its own window once, at that anchor, instead of
// following the enclosing query's grid — so it overrides range mode
// wherever the two disagree. `offset` alone does NOT pin: it shifts the
// grid rather than replacing it. A pinned subquery's [subqueryAnchor]
// always carries a non-zero End: `@ start()` / `@ end()` fail without the
// request instant they name, and `@ <ts>` names one itself.
func subqueryPinned(sub *parser.SubqueryExpr) bool {
	return sub.Timestamp != nil || sub.StartOrEnd != 0
}

// subqueryAnchor reads the subquery's `@` + `offset` modifiers into an
// evalAnchor. Mirrors anchorFromSelector for SubqueryExpr's identical
// modifier fields.
func subqueryAnchor(e *parser.SubqueryExpr, ctx lowerCtx) (evalAnchor, error) {
	a := evalAnchor{Offset: e.OriginalOffset}
	switch e.StartOrEnd {
	case parser.START:
		if ctx.requestStart().IsZero() {
			return evalAnchor{}, fmt.Errorf("promql: subquery `@ start()` modifier requires query range context (use LowerAt)")
		}
		a.setEnd(ctx.requestStart().UTC())
	case parser.END:
		if ctx.requestEnd().IsZero() {
			return evalAnchor{}, fmt.Errorf("promql: subquery `@ end()` modifier requires query range context (use LowerAt)")
		}
		a.setEnd(ctx.requestEnd().UTC())
	case 0:
		// no start/end modifier
	default:
		return evalAnchor{}, fmt.Errorf("promql: unexpected subquery StartOrEnd token %v", e.StartOrEnd)
	}
	if e.Timestamp != nil {
		a.setEnd(time.UnixMilli(*e.Timestamp).UTC())
	}
	// Instant eval (step == 0): with no `@` pin (offset alone sets no anchor),
	// anchor the subquery on the query's eval timestamp (ctx.end) — the same fill the non-subquery
	// instant path does in anchorFromSelector. Leaving the anchor unset anchors the
	// grid on now64(9) at execution time (silently ignoring `?time=`) AND
	// leaves the inner scan unbounded, since maybePushInnerScanTimeBounds
	// no-ops on a zero End — the #1109 GAP-2 instant-subquery full-retention
	// read. Range mode (step > 0) sets rw.End/rw.Start + widens the inner spine
	// itself (lowerOuterRangeFnOverSubquery), so the fill is gated off there to
	// keep range-mode lowering byte-identical.
	if ctx.step == 0 && !a.anchored() && !ctx.end.IsZero() {
		a.setEnd(ctx.end.UTC())
	}
	return a, nil
}

// lowerSubqueryOverAggregate — `<agg>(<inner>)[<outer_range>:<step>]`.
//
// The canonical Grafana shape is
// `max_over_time(sum by(job)(rate(http_requests_total[1m]))[1h:30s])` —
// at each anchor `t` across `[End - sub.Range, End]` spaced by `step`,
// evaluate `<agg>(<inner>)` at `t`.
//
// For per-bucket reducers (sum / count / avg / min / max / quantile)
// the lowered tree is a Project[Aggregate[matrix-RangeWindow]]:
//
//	Project[Attributes = map('<label>', gkey_0, ...), anchor_ts, value]
//	  Aggregate[GroupBy: [<by/without-keys>, anchor_ts], AggFuncs: [<op>(value) AS value]]
//	    RangeWindow[matrix shape: per-(series, anchor) Inner-call output]
//	      <Filter/Scan from the AggregateExpr.Expr lowering>
//
// The outer Project re-exposes the canonical (Attributes, anchor_ts,
// value) shape so a wrapping RangeWindow (the `max_over_time(...)`)
// can group by Attributes and window over anchor_ts/value without
// caring that the underlying series identity came from a `by(...)` /
// `without(...)` clause rather than the raw scan's Attributes map.
//
// Shape-changing aggregations (`topk` / `bottomk` / `limitk` /
// `limit_ratio` / `count_values`) are dispatched to dedicated helpers —
// topk/bottomk/limitk preserve every input label and emit a TopK plan
// node (limitk via the Unordered LIMIT-K-BY shape, no ranking),
// limit_ratio filters whole series by their label hash, and
// count_values builds a synthetic label from the per-bucket value via
// toString().
func lowerSubqueryOverAggregate(
	sub *parser.SubqueryExpr,
	agg *parser.AggregateExpr,
	step time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	switch agg.Op {
	case parser.TOPK, parser.BOTTOMK, parser.LIMITK:
		return lowerSubqueryOverTopK(sub, agg, step, s, ctx)
	case parser.COUNT_VALUES:
		return lowerSubqueryOverCountValues(sub, agg, step, s, ctx)
	case parser.LIMIT_RATIO:
		return lowerSubqueryOverLimitRatio(sub, agg, step, s, ctx)
	case parser.SUM, parser.COUNT, parser.AVG, parser.MIN, parser.MAX,
		parser.STDDEV, parser.STDVAR, parser.GROUP, parser.QUANTILE:
		// Per-bucket reducers — one value per (anchor, group-tuple) row.
		// stddev/stdvar map to CH's population estimators (stddevPop /
		// varPop — Prometheus divides by N, not N-1) and group emits the
		// constant 1 per group, all mirroring lower.go's instant
		// buildAggFunc.
	default:
		return nil, fmt.Errorf("promql: subquery over %s aggregation is not supported",
			agg.Op.String())
	}

	// Lower the aggregate's inner argument as a matrix-shape subquery
	// (OuterRange + Step set). Produces (Attributes, anchor_ts, value)
	// rows — one per (series, anchor) bucket — that the wrapping
	// Aggregate groups across.
	matrix, err := lowerSubqueryInnerMatrix(sub, agg.Expr, step, s, ctx)
	if err != nil {
		return nil, err
	}

	// Build the Aggregate's GroupBy. For `by(l1, l2, ...)` one MapAccess
	// per named label; for `without(l1, l2, ...)` a single MapWithoutKeys
	// spanning the full Attributes map. Plus the per-anchor key so the
	// reducer fires once per (anchor, group-tuple). Mirrors lower.go's
	// `aggregateGroupBy` for the basic / `without` symmetry.
	groupBy, groupAliases, err := subqueryAggregateGroupBy(agg, s)
	if err != nil {
		return nil, err
	}
	const anchorAlias = "anchor_ts"
	groupBy = append(groupBy, &chplan.ColumnRef{Name: anchorAlias})
	groupAliases = append(groupAliases, anchorAlias)

	// Build the AggFunc. The matrix RangeWindow emits its windowed
	// value under `s.ValueColumn` (the schema's canonical PascalCase
	// `Value`); the Aggregate's output column reuses the same alias so
	// the outer RangeWindow can reference it transparently via its
	// `ValueColumn = s.ValueColumn`.
	aggFunc, err := buildSubqueryAggFunc(agg, s.ValueColumn)
	if err != nil {
		return nil, err
	}

	innerAgg := &chplan.Aggregate{
		Roles:              metricRoles(s),
		Input:              matrix,
		GroupBy:            groupBy,
		GroupByAliases:     groupAliases,
		AggFuncs:           []chplan.AggFunc{aggFunc},
		DropEmptyOnNoGroup: true,
	}

	// Rebuild Attributes from the gkey aliases so the outer
	// RangeWindow's `GroupBy: [ColumnRef("Attributes")]` lights up
	// without further plumbing. anchor_ts + s.ValueColumn pass through
	// as matching aliases. Value is cast to Float64 so the outer
	// RangeWindow's counter_delta arithmetic (always emitted even by
	// arrayAvg / arrayMax / arrayMin reducers) can do `c - p` without
	// hitting CH's NO_COMMON_TYPE error on count's UInt64 result.
	groupKeyAliases := groupAliases[:len(groupAliases)-1]
	attrsExpr := buildAttributesFromAggregate(agg, groupKeyAliases)
	var value chplan.Expr = &chplan.FuncCall{
		Fn:   chplan.FnToFloat64,
		Args: []chplan.Expr{&chplan.ColumnRef{Name: s.ValueColumn}},
	}
	if agg.Op == parser.QUANTILE && quantilePhiComputed(agg) {
		// A computed phi: Value is the group's values
		// (buildSubqueryAggFunc), which wrapSubqueryQuantilePhiGuard
		// quantiles once this Project has published the step timestamp
		// the phi reads.
		value = &chplan.ColumnRef{Name: s.ValueColumn}
	}
	wrapped := chplan.Node(&chplan.Project{
		Roles: metricRoles(s),
		Input: innerAgg,
		Projections: []chplan.Projection{
			{Expr: attrsExpr, Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: anchorAlias}, Alias: anchorAlias},
			// The anchor doubles as the row's timestamp. An outer
			// reducer reads `anchor_ts`, but a BARE subquery-over-
			// aggregate (`max(m)[1m:10s]`) is itself the answer, and
			// without this slot the response layer had no TimeUnix to
			// read and stamped every point with wall-clock now64(9).
			{Expr: &chplan.ColumnRef{Name: anchorAlias}, Alias: s.TimestampColumn},
			{Expr: value, Alias: s.ValueColumn},
		},
	})
	// `quantile(phi, V)` with phi outside [0, 1] is well-defined in
	// PromQL — phi<0 → -Inf, phi>1 → +Inf. CH's `quantile` aggregate
	// rejects out-of-range phi at the wire layer, so buildSubqueryAggFunc
	// has already clamped the emitted phi to 0.5; wrap the Project's
	// Value column in the PromQL-spec Inf constant so the per-bucket
	// output matches Prom's funcQuantile semantics. Mirrors
	// `lowerAggregate`'s `projectValueOverInner` shim — the subquery
	// aggregate's 3-column output (Attributes, anchor_ts, Value) needs a
	// matching 3-column wrap rather than the instant-mode 4-column
	// (MetricName, Attributes, TimeUnix, Value) shape.
	if agg.Op == parser.QUANTILE {
		return wrapSubqueryQuantilePhiGuard(wrapped, sub, agg, step, anchorAlias, s, ctx)
	}
	return wrapped, nil
}

// wrapSubqueryQuantilePhiGuard applies PromQL's quantile phi-domain
// rules to the subquery aggregate's matrix output — the 3-column
// (Attributes, anchor_ts, Value) sibling of lower.go's
// wrapQuantilePhiGuard. A literal out-of-range phi folds to the ±Inf
// constant at lowering time. A computed phi is evaluated on the
// subquery's own step grid, where each row's timestamp is its subquery
// step, and the quantile is applied to the group's values at that level
// ([perStepQuantileValueExpr]).
func wrapSubqueryQuantilePhiGuard(
	wrapped chplan.Node,
	sub *parser.SubqueryExpr,
	agg *parser.AggregateExpr,
	step time.Duration,
	anchorAlias string,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	matrixValueWrap := func(value chplan.Expr) chplan.Node {
		return &chplan.Project{
			Roles: metricRoles(s),
			Input: wrapped,
			Projections: []chplan.Projection{
				{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
				{Expr: &chplan.ColumnRef{Name: anchorAlias}, Alias: anchorAlias},
				{Expr: &chplan.ColumnRef{Name: anchorAlias}, Alias: s.TimestampColumn},
				{Expr: value, Alias: s.ValueColumn},
			},
		}
	}
	if quantilePhiComputed(agg) {
		gridCtx, state, err := subqueryGridCtx(sub, step, ctx)
		if err != nil {
			return nil, err
		}
		if state == subqueryGridUnavailable {
			// No query time to derive the grid from (a timeless Lower):
			// the phi binds on the caller's context.
			gridCtx = ctx
		}
		phiE, err := lowerScalarArg(agg.Param, s, gridCtx)
		if err != nil {
			return nil, err
		}
		return matrixValueWrap(perStepQuantileValueExpr(&chplan.ColumnRef{Name: s.ValueColumn}, phiE)), nil
	}
	phi, _ := tryScalarLiteral(agg.Param)
	if infValue, outOfRange := outOfRangePhiInf(phi); outOfRange {
		return matrixValueWrap(&chplan.LitFloat{V: infValue}), nil
	}
	return wrapped, nil
}

// subqueryAggregateGroupBy returns the (GroupBy, aliases) pair for the
// subquery-over-aggregate's inner Aggregate. Mirrors lower.go's
// `aggregateGroupBy` shape so the by / without symmetry stays
// consistent: `by(l1, l2)` produces N `Attributes[lN] AS gkey_N`
// columns; `without(l1, l2)` produces a single `MapWithoutKeys(...) AS
// gkey_0` column; `without()` (empty Grouping) collapses to a bare
// `Attributes AS gkey_0` reference because CH's `mapFilter(_ -> NOT (k
// IN ()))` rejects an empty IN-list.
func subqueryAggregateGroupBy(agg *parser.AggregateExpr, s schema.Metrics) ([]chplan.Expr, []string, error) {
	switch {
	case agg.Without && len(agg.Grouping) == 0:
		return []chplan.Expr{&chplan.ColumnRef{Name: s.AttributesColumn}}, []string{"gkey_0"}, nil
	case agg.Without:
		return []chplan.Expr{&chplan.MapWithoutKeys{
				Map:  &chplan.ColumnRef{Name: s.AttributesColumn},
				Keys: append([]string(nil), agg.Grouping...),
			}},
			[]string{"gkey_0"}, nil
	}
	groupBy := make([]chplan.Expr, 0, len(agg.Grouping))
	aliases := make([]string, 0, len(agg.Grouping))
	for i, label := range agg.Grouping {
		groupBy = append(groupBy, attributeLookup(s.AttributesColumn, label))
		aliases = append(aliases, fmt.Sprintf("gkey_%d", i))
	}
	return groupBy, aliases, nil
}

// lowerSubqueryOverTopK — `(topk|bottomk)(K, <inner>)[<outer_range>:<step>]`.
//
// topk/bottomk preserve every input label — `by(...)` / `without(...)`
// only partitions. The lowered tree is a TopK over the matrix
// RangeWindow, with the partition key including the per-anchor column
// so K series are selected per (group-tuple, anchor) bucket. The
// matrix already emits the canonical (Attributes, anchor_ts, Value)
// row shape; TopK preserves those columns so a wrapping RangeWindow
// (`max_over_time(topk(3, rate(m[1m]))[5m:30s])`) can window over
// anchor_ts / Value without further reshaping.
func lowerSubqueryOverTopK(
	sub *parser.SubqueryExpr,
	agg *parser.AggregateExpr,
	step time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	// K binds either as a lowering-time constant (the literal fast path,
	// which keeps CH's `LIMIT K BY`) or as a one-row relation the emitter
	// compares the window rank against — the same two shapes lowerTopK
	// and lowerTopKComputed split on in instant position, so a computed K
	// is no less supported under a subquery than over a bare selector.
	var (
		k     int64
		empty bool
		kExpr chplan.Node
	)
	if kF, ok := tryScalarLiteral(agg.Param); ok {
		var err error
		if k, empty, err = topKDomain(kF); err != nil {
			return nil, err
		}
	} else {
		// Same K domain, same guard, as the non-subquery path
		// ([lowerTopKComputed]): the subquery spelling of the same
		// aggregation must reject exactly what the bare spelling rejects.
		if err := registerScalarGuard(ctx, agg.Op.String()+" K", agg.Param, s, func(values []float64) error {
			_, err := aggregationParamDomain(values)
			return err
		}); err != nil {
			return nil, err
		}
		// Instant context for the K subtree: one value per evaluation,
		// read once by the emitter's K subquery (see lowerTopKComputed).
		kCtx := ctx.withPinnedScalars()
		kCtx.step = 0
		kValue, err := lowerScalarArg(agg.Param, s, kCtx)
		if err != nil {
			return nil, fmt.Errorf("promql: subquery over %s K: %w", agg.Op.String(), err)
		}
		kExpr = &chplan.Project{
			Roles: metricRoles(s),
			Input: &chplan.OneRow{},
			Projections: []chplan.Projection{
				{Expr: topKDomainExpr(kValue), Alias: s.ValueColumn},
			},
		}
	}

	matrix, err := lowerSubqueryInnerMatrix(sub, agg.Expr, step, s, ctx)
	if err != nil {
		return nil, err
	}
	if empty {
		// K < 1 → empty result per reference semantics (topKDomain).
		// Filter the matrix to zero rows so the plan keeps the
		// (Attributes, anchor_ts, Value) shape the wrapping reducer
		// expects — same posture as lowerTopK's instant-mode fold.
		return &chplan.Filter{
			Input:     matrix,
			Predicate: &chplan.LitBool{V: false},
		}, nil
	}

	by := subqueryTopKPartition(agg, s)
	columns := subqueryTopKColumns(s)

	if agg.Op == parser.LIMITK {
		// limitk: K arbitrary series per (partition, anchor) — no
		// ranking. Unordered emits `LIMIT K BY <by>` with no ORDER BY
		// and a nil SortExpr (mirrors lower.go's lowerLimitK).
		return &chplan.TopK{
			Input:     matrix,
			K:         k,
			KExpr:     kExpr,
			By:        by,
			Unordered: true,
			Columns:   columns,
		}, nil
	}

	return &chplan.TopK{
		Input:    matrix,
		K:        k,
		KExpr:    kExpr,
		By:       by,
		SortExpr: &chplan.ColumnRef{Name: s.ValueColumn},
		Desc:     agg.Op == parser.TOPK,
		Columns:  columns,
	}, nil
}

// subqueryTopKPartition builds the TopK partition list for a
// topk/bottomk/limitk inside a subquery: the by/without keys (in TopK
// form — see lower.go's lowerTopK) PLUS anchor_ts so the per-partition
// truncation fires per outer-anchor bucket. Without the anchor key, K
// series would be selected once across the whole matrix instead of K
// per evaluation step.
func subqueryTopKPartition(agg *parser.AggregateExpr, s schema.Metrics) []chplan.Expr {
	var by []chplan.Expr
	switch {
	case agg.Without && len(agg.Grouping) == 0:
		by = []chplan.Expr{&chplan.ColumnRef{Name: s.AttributesColumn}}
	case agg.Without:
		by = []chplan.Expr{&chplan.MapWithoutKeys{
			Map:  &chplan.ColumnRef{Name: s.AttributesColumn},
			Keys: append([]string(nil), agg.Grouping...),
		}}
	default:
		by = make([]chplan.Expr, 0, len(agg.Grouping))
		for _, label := range agg.Grouping {
			by = append(by, attributeLookup(s.AttributesColumn, label))
		}
	}
	const anchorAlias = "anchor_ts"
	return append(by, &chplan.ColumnRef{Name: anchorAlias})
}

// subqueryTopKColumns is the canonical matrix row shape a subquery
// TopK forwards, so a wrapping RangeWindow can window over anchor_ts /
// Value without further reshaping.
func subqueryTopKColumns(s schema.Metrics) []string {
	const anchorAlias = "anchor_ts"
	return []string{
		s.AttributesColumn,
		anchorAlias,
		s.ValueColumn,
	}
}

// lowerSubqueryOverLimitRatio — `limit_ratio(r, <inner>)[<outer_range>:<step>]`.
//
// limit_ratio keeps a deterministic ratio-sized subset of the input
// SERIES: a series survives when `float64(labels.Hash())/2^64` falls in
// the half-open interval `r` selects (see lower.go's `lowerLimitRatio`
// for the exact reference rule). The predicate is per-series and
// step-independent, so over a subquery matrix it is exactly a row
// filter — the same series survive at every anchor, which is what the
// reference engine does when it re-evaluates the aggregation per step.
//
// Unlike topk/bottomk/limitk there is no per-anchor partitioning to add:
// nothing is ranked and nothing is counted, so `by(...)` / `without(...)`
// are inert here (upstream's limit_ratio takes a grouping clause only
// because every AggregateExpr does; the sampler hashes the FULL label
// set regardless).
//
// The lowered tree is Project[Filter[matrix-RangeWindow]]. The Project
// restores the canonical (Attributes, anchor_ts, TimeUnix, Value) shape
// after the filter, dropping the MetricName column that name-carrying
// spines gain — a wrapping reducer groups on Attributes and would
// otherwise see an arity it does not expect.
func lowerSubqueryOverLimitRatio(
	sub *parser.SubqueryExpr,
	agg *parser.AggregateExpr,
	step time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	matrix, err := lowerSubqueryInnerMatrix(sub, agg.Expr, step, s, ctx)
	if err != nil {
		return nil, err
	}

	// Resolve `__name__` off the matrix spine. A name-preserving inner
	// (bare selector, `last_over_time`) widens its windows to carry
	// MetricName and hashes `Attributes + __name__`; a name-dropping
	// inner (`rate(…)`, `sum(…)`) yields nil and hashes Attributes
	// alone — which is precisely the label set the reference engine's
	// series carries after the same drop.
	carriesName := subqueryMatrixNameExpr(matrix, s) != nil
	offset := func() chplan.Expr {
		if !carriesName {
			return ratioOffsetExpr(s, nil)
		}
		// Fresh ColumnRef per call — sibling predicate arms must not
		// share chplan Expr pointers (the IR is a tree, not a DAG).
		return ratioOffsetExpr(s, &chplan.ColumnRef{Name: s.MetricNameColumn})
	}

	pred, err := limitRatioPredicate(agg.Param, offset, s, ctx)
	if err != nil {
		return nil, err
	}

	const anchorAlias = "anchor_ts"
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: &chplan.Filter{Input: matrix, Predicate: pred},
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: anchorAlias}, Alias: anchorAlias},
			{Expr: &chplan.ColumnRef{Name: anchorAlias}, Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
		},
	}, nil
}

// lowerSubqueryOverCountValues — `count_values("label", <inner>) [by/without (g)] [<outer_range>:<step>]`.
//
// For each distinct value of `<inner>` (within each partition + anchor)
// emit a row whose Attributes carry the unique value as a synthetic
// label binding (`<label>=<stringified value>`) plus the preserved
// per-partition labels, and whose Value is the count of input series
// hitting that value at the anchor. Mirrors lower.go's
// `lowerCountValues` but adds the per-anchor column to the GROUP BY so
// the reducer fires once per (anchor, partition, distinct value).
func lowerSubqueryOverCountValues(
	sub *parser.SubqueryExpr,
	agg *parser.AggregateExpr,
	step time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	label, err := countValuesLabel(agg)
	if err != nil {
		return nil, err
	}

	matrix, err := lowerSubqueryInnerMatrix(sub, agg.Expr, step, s, ctx)
	if err != nil {
		return nil, err
	}

	const (
		valueKeyAlias = "cv_val"
		countAlias    = "cv_count"
		anchorAlias   = "anchor_ts"
	)

	// Partition-key list (matches lower.go's lowerCountValues by/without
	// branches), followed by the synthetic value-as-label key and the
	// per-anchor key so the count reducer fires once per (partition,
	// distinct value, anchor).
	groupBy, aliases, err := subqueryAggregateGroupBy(agg, s)
	if err != nil {
		return nil, err
	}
	groupBy = append(groupBy, promFixedFloatStringExpr(&chplan.ColumnRef{Name: s.ValueColumn}))
	aliases = append(aliases, valueKeyAlias)
	groupBy = append(groupBy, &chplan.ColumnRef{Name: anchorAlias})
	aliases = append(aliases, anchorAlias)

	innerAgg := &chplan.Aggregate{
		Roles:          metricRoles(s),
		Input:          matrix,
		GroupBy:        groupBy,
		GroupByAliases: aliases,
		// Alias count() as cv_count (not Value) so CH's name resolution
		// in the GROUP BY clause doesn't pick up the aggregate alias
		// when it sees `toString(Value)` — CH otherwise errors with
		// `Aggregate function count() AS Value is found in GROUP BY`.
		// The outer Project re-aliases cv_count back to Value.
		AggFuncs: []chplan.AggFunc{
			{Fn: chplan.FnCount, Args: []chplan.Expr{}, Alias: countAlias},
		},
		// count_values returns one row per distinct value per anchor;
		// empty input naturally produces no rows.
		DropEmptyOnNoGroup: false,
	}

	// Build the Attributes expression for the wrapping Project.
	// Mirrors lower.go's lowerCountValues: `without(...)` overlays the
	// synthetic binding onto the partition map via mapConcat;
	// `by(...)` / no grouping rebuilds the partition map by string-
	// literal pairs and wraps with MapWithoutEmptyValues to drop
	// unset-label slots.
	var attrs chplan.Expr
	switch {
	case agg.Without:
		attrs = &chplan.FuncCall{
			Fn: chplan.FnMapMerge,
			Args: []chplan.Expr{
				&chplan.ColumnRef{Name: "gkey_0"},
				&chplan.FuncCall{
					Fn: chplan.FnMap,
					Args: []chplan.Expr{
						&chplan.LitString{V: label},
						&chplan.ColumnRef{Name: valueKeyAlias},
					},
				},
			},
		}
	default:
		mapArgs := make([]chplan.Expr, 0, (len(agg.Grouping)+1)*2)
		for i, lbl := range agg.Grouping {
			mapArgs = append(
				mapArgs,
				&chplan.LitString{V: lbl},
				&chplan.ColumnRef{Name: aliases[i]},
			)
		}
		mapArgs = append(
			mapArgs,
			&chplan.LitString{V: label},
			&chplan.ColumnRef{Name: valueKeyAlias},
		)
		attrs = &chplan.MapWithoutEmptyValues{
			Map: &chplan.FuncCall{Fn: chplan.FnMap, Args: mapArgs},
		}
	}

	return &chplan.Project{
		Roles: metricRoles(s),
		Input: innerAgg,
		Projections: []chplan.Projection{
			{Expr: attrs, Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: anchorAlias}, Alias: anchorAlias},
			{
				Expr: &chplan.FuncCall{
					Fn:   chplan.FnToFloat64,
					Args: []chplan.Expr{&chplan.ColumnRef{Name: countAlias}},
				},
				Alias: s.ValueColumn,
			},
		},
	}, nil
}

// lowerSubqueryInnerMatrix produces a matrix-shape relation —
// (Attributes, anchor_ts, Value), one row per (series, anchor) — for
// the expression that lives inside an `<agg>(...)[range:step]`
// clause's aggregate. Recurses through ParenExpr; dispatches every
// expression shape to the same matrix-emitting helpers the top-level
// subquery dispatch uses:
//
//   - Call → lowerSubqueryOverCall (range reducers, instant
//     transforms, absent);
//   - VectorSelector / BinaryExpr / UnaryExpr → the Identity wrap;
//   - AggregateExpr → lowerSubqueryOverAggregate (recursion — nested
//     aggregations like `sum(sum(up))[5m:1m]` produce a matrix whose
//     Attributes carry the inner grouping, which the outer aggregate
//     then re-groups per anchor).
func lowerSubqueryInnerMatrix(
	sub *parser.SubqueryExpr,
	expr parser.Expr,
	step time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	switch inner := expr.(type) {
	case *parser.ParenExpr:
		return lowerSubqueryInnerMatrix(sub, inner.Expr, step, s, ctx)
	case *parser.Call:
		return lowerSubqueryOverCall(sub, inner, step, s, ctx)
	case *parser.VectorSelector:
		return lowerSubqueryOverVectorSelector(sub, inner, step, s, ctx)
	case *parser.BinaryExpr:
		return lowerSubqueryOverBinary(sub, inner, step, s, ctx)
	case *parser.UnaryExpr:
		return lowerSubqueryOverUnary(sub, inner, step, s, ctx)
	case *parser.AggregateExpr:
		return lowerSubqueryOverAggregate(sub, inner, step, s, ctx)
	}
	return nil, fmt.Errorf("promql: subquery over aggregation of %T is unsupported", expr)
}

// buildSubqueryAggFunc maps a PromQL AggregateExpr to the chplan
// AggFunc that runs INSIDE the subquery-over-aggregate pipeline.
// Mirrors buildAggFunc but takes the value column name as a parameter
// — used for both the input (the matrix RangeWindow's emitted value
// column) and the output alias (so a wrapping RangeWindow can
// reference the aggregate output via its ValueColumn). Callers pass
// `s.ValueColumn` (the schema-canonical `Value`) so the inner / outer
// references stay consistent end-to-end.
func buildSubqueryAggFunc(a *parser.AggregateExpr, valCol string) (chplan.AggFunc, error) {
	valueArg := &chplan.ColumnRef{Name: valCol}
	switch a.Op {
	case parser.SUM:
		return chplan.AggFunc{Fn: chplan.FnSum, Args: []chplan.Expr{valueArg}, Alias: valCol}, nil
	case parser.COUNT:
		return chplan.AggFunc{Fn: chplan.FnCount, Args: []chplan.Expr{valueArg}, Alias: valCol}, nil
	case parser.AVG:
		return chplan.AggFunc{Fn: chplan.FnAvg, Args: []chplan.Expr{valueArg}, Alias: valCol}, nil
	case parser.MIN:
		return chplan.AggFunc{Fn: chplan.FnMin, Args: []chplan.Expr{valueArg}, Alias: valCol}, nil
	case parser.MAX:
		return chplan.AggFunc{Fn: chplan.FnMax, Args: []chplan.Expr{valueArg}, Alias: valCol}, nil
	case parser.STDDEV:
		// Population stddev (divides by N) — matches Prometheus's
		// stddev aggregator; mirrors lower.go's plainAggCH.
		return chplan.AggFunc{Fn: chplan.FnStddevPop, Args: []chplan.Expr{valueArg}, Alias: valCol}, nil
	case parser.STDVAR:
		return chplan.AggFunc{Fn: chplan.FnVarPop, Args: []chplan.Expr{valueArg}, Alias: valCol}, nil
	case parser.GROUP:
		// `group(...)` is the constant 1 per group; the toFloat64 wrap
		// keeps the wire shape Float64 (see lower.go's GROUP arm for
		// the UInt8-narrowing rationale).
		return chplan.AggFunc{
			Fn: chplan.FnAny,
			Args: []chplan.Expr{
				&chplan.FuncCall{
					Fn:   chplan.FnToFloat64,
					Args: []chplan.Expr{&chplan.LitInt{V: 1}},
				},
			},
			Alias: valCol,
		}, nil
	case parser.QUANTILE:
		if phi, ok := tryScalarLiteral(a.Param); ok {
			// CH's `quantile(phi)` aggregate errors on phi outside [0, 1].
			// The lowerSubqueryOverAggregate caller post-Projects the Value
			// column to ±Inf for out-of-range phi (matching Prom's
			// funcQuantile semantics) so the clamped value here is never
			// observed in the final output. Mirrors lower.go's buildAggFunc.
			emitPhi := phi
			if _, outOfRange := outOfRangePhiInf(phi); outOfRange {
				emitPhi = 0.5
			}
			return chplan.AggFunc{
				Fn:     chplan.FnQuantile,
				Params: []chplan.Expr{&chplan.LitFloat{V: emitPhi}},
				Args:   []chplan.Expr{valueArg},
				Alias:  valCol,
			}, nil
		}
		// Computed phi (`quantile(scalar(x), v)[r:s]`). A subquery evaluates its inner aggregate at every subquery step,
		// and ClickHouse's parameterised `quantile(<phi>)(Value)` takes only
		// a statement-wide constant level, so the group collects its values
		// and wrapSubqueryQuantilePhiGuard applies the quantile at each
		// step's level ([perStepQuantileAggFunc]).
		return perStepQuantileAggFunc(valueArg, valCol), nil
	}
	return chplan.AggFunc{}, fmt.Errorf("promql: subquery over %s aggregation is not supported", a.Op.String())
}

// buildAttributesFromAggregate rebuilds an Attributes map literal from
// the gkey_N aliases produced by the subquery's inner Aggregate. The
// result lets a wrapping RangeWindow group by `Attributes` without
// needing to know that the underlying identity came from a `by(...)`
// or `without(...)` clause.
//
// `by(label1, label2)` → `map('label1', gkey_0, 'label2', gkey_1)`.
// `by()` (no labels) → empty `Map(String,String)` literal.
// `without(...)` / `without()` → bare `gkey_0` (the single
// MapWithoutKeys-derived column already carries the partition map).
func buildAttributesFromAggregate(agg *parser.AggregateExpr, gkeyAliases []string) chplan.Expr {
	if agg.Without {
		// `without(...)` / `without()` — partition map is the single
		// MapWithoutKeys / bare Attributes column at gkey_0.
		return &chplan.ColumnRef{Name: gkeyAliases[0]}
	}
	if len(agg.Grouping) == 0 {
		return &chplan.FuncCall{
			Fn: chplan.FnCast,
			Args: []chplan.Expr{
				&chplan.FuncCall{Fn: chplan.FnMap, Args: nil},
				&chplan.LitString{V: "Map(String,String)"},
			},
		}
	}
	args := make([]chplan.Expr, 0, len(agg.Grouping)*2)
	for i, label := range agg.Grouping {
		args = append(
			args,
			&chplan.LitString{V: label},
			&chplan.ColumnRef{Name: gkeyAliases[i]},
		)
	}
	return &chplan.FuncCall{Fn: chplan.FnMap, Args: args}
}

// lowerSubqueryOverSubquery handles `<inner-sub>[<outer-range>:<step>]` —
// a SubqueryExpr whose body is itself a *parser.SubqueryExpr.
//
// PromQL's parser type system forbids this shape: SubqueryExpr.Expr
// must evaluate to an instant vector and a SubqueryExpr produces a
// range vector. So a parser-produced AST will never reach here.
// We still handle the shape defensively to keep the lowering pipeline
// total over the AST node space (e.g. for AST built programmatically
// by an optimizer rewrite, or for any future parser change that
// relaxes the type check).
//
// Semantics: the inner subquery's matrix is treated as the source of
// per-(series, t_inner) samples; the outer subquery picks the latest
// in-window sample per outer anchor. We widen the inner's `Range` to
// cover the union of outer + inner ranges so every outer anchor's
// lookback finds inner anchors (same trick as
// `lowerSubqueryOverCallSubquery`), then wrap with an Identity-mode
// RangeWindow on the outer's step grid (same shape as
// `lowerSubqueryOverVectorSelector`).
// requirePositiveInnerRange rejects a nested subquery whose inner range
// is not positive. Both nested shapes widen the inner range to
// `sub.Range + innerSub.Range`, and a non-positive inner range would
// make that widening silently swallow the inner window — the inner
// matrix would span the outer range alone, so every outer anchor would
// reduce over the same samples instead of its own lookback slice.
func requirePositiveInnerRange(innerSub *parser.SubqueryExpr) error {
	if innerSub.Range <= 0 {
		return fmt.Errorf("promql: inner subquery range must be positive, got %s", innerSub.Range)
	}
	return nil
}

func lowerSubqueryOverSubquery(
	sub *parser.SubqueryExpr,
	innerSub *parser.SubqueryExpr,
	step time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	if err := requirePositiveInnerRange(innerSub); err != nil {
		return nil, err
	}

	// The un-shifted `ctx` and the unset rw.Start below are the same
	// deliberate division of labour lowerSubqueryOverCallSubquery documents
	// at length: the re-anchoring pass owns both, and carries this node's
	// Offset into the inner spine through RangeWindow.InputWindow. This
	// branch is additionally unreachable through parsed PromQL — a
	// SubqueryExpr's body must be an instant vector, pinned by
	// TestParserShape_NestedSubqueryRejected — so it exists only to keep
	// the lowering total over the AST node space.
	widened := *innerSub
	widened.Range = sub.Range + innerSub.Range
	wideInner, err := lowerSubquery(&widened, s, ctx)
	if err != nil {
		return nil, err
	}

	anchor, err := subqueryAnchor(sub, ctx)
	if err != nil {
		return nil, err
	}

	return &chplan.RangeWindow{
		Input:           wideInner,
		Identity:        true,
		Range:           subqueryStalenessLookback,
		OuterRange:      sub.Range,
		Step:            step,
		StepAlign:       true, // epoch-align inner subquery sample grid (PromQL)
		End:             anchor.End(),
		Offset:          anchor.Offset,
		TimestampColumn: "anchor_ts",
		ValueColumn:     s.ValueColumn,
		GroupBy:         []chplan.Expr{&chplan.ColumnRef{Name: s.AttributesColumn}},
	}, nil
}

// lowerSubqueryOverCallSubquery handles the nested-subquery shape
// `<outer-fn>(<inner-sub>)[<outer-range>:<step>]`. Canonical example:
// `max_over_time(rate(m[1m])[5m:30s])[1h:5m]`.
//
// Conceptual evaluation: at each outer anchor `t_outer` ∈
// `[End - sub.Range, End]` spaced by `step`, evaluate
// `<outer-fn>(<inner-sub>)` at `t_outer` — which is itself
// `<outer-fn>` over `<inner-sub>` evaluated at the inner anchors
// across `[t_outer - innerSub.Range, t_outer]` spaced by
// `innerSub.Step`.
//
// We widen the inner subquery's `Range` to cover the union of both
// outer + inner ranges, then wrap with a matrix RangeWindow that
// reduces per outer anchor. The widened inner emits one row per
// (series, t_inner) at innerSub.Step resolution across
// `[End - (sub.Range + innerSub.Range), End]`; the outer matrix
// groupArrays per Attributes and arrayFilters to
// `[t_outer - innerSub.Range, t_outer]` per outer anchor before
// applying the outer-fn reducer.
func lowerSubqueryOverCallSubquery(
	sub *parser.SubqueryExpr,
	call *parser.Call,
	innerSub *parser.SubqueryExpr,
	step time.Duration,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	if !chplan.IsPromQLRangeWindowFunc(canonicalRangeWindowFunc(call.Func.Name)) {
		return nil, fmt.Errorf("promql: %s does not accept a subquery argument", call.Func.Name)
	}
	if err := requirePositiveInnerRange(innerSub); err != nil {
		return nil, err
	}

	// Widen the inner subquery to cover the outer range PLUS the inner
	// range so every outer anchor's lookback finds inner anchors. Each
	// per-outer-anchor reduction then arrayFilters to the inner-range
	// window — see emitWindowedArrayMatrix.
	//
	// `ctx` is deliberately NOT pre-shifted by THIS subquery's own Offset
	// before gridding the inner, which reads locally like the defect-D2
	// family and was audited as such (issue #1732 item 4). It is not: this
	// lowering is never the last pass over the spine. Every reachable path
	// re-anchors it afterwards, and the re-anchoring carries the Offset via
	// chplan.RangeWindow.InputWindow — a bare top-level instant subquery
	// through lower()'s SubqueryExpr arm, and a subquery under an outer
	// range-vector reducer through lowerOuterRangeFnOverSubquery; both call
	// widenSubquerySpine, whose RangeWindow arm overwrites the bounds set
	// here and then recurses on `start - Offset - Range`. So the outer
	// offset reaches the inner grid through the returned node's OWN Offset,
	// one level down, rather than through the ctx used here — which is also
	// why rw.Start is left unset below, exactly as the
	// lowerSubqueryOverVectorSelector sibling leaves it.
	// TestLowerNestedSubquery_OuterOffsetReachesInnerSpine pins the whole
	// chain, including that the middle node's oldest EMITTED anchor finds
	// its full window on the inner spine.
	widened := *innerSub
	widened.Range = sub.Range + innerSub.Range

	// A pinned `sub` (`@ <ts>`) fixes ITS OWN evaluation window regardless
	// of the ambient ctx or query_range grid — cascade that fixed window
	// into the ctx used to grid wideInner too, mirroring
	// [subqueryGridCtx]'s own priority (a pin wins over both range mode
	// and the ambient instant fill). Forcing wideCtx to look instant
	// (step=0) is what makes that priority apply: [subqueryGridCtx] checks
	// `subqueryPinned` against innerSub's OWN modifiers, which are almost
	// never pinned themselves, so its `ctx.rangeMode()` branch would
	// otherwise fire first and grid off the ambient request window instead.
	//
	// Left unshifted, an UNPINNED innerSub reaching the classic ambient-grid
	// histogram-native continuation ([lowerHistogramNativeSubqueryInner])
	// resolves its own window against ctx.start/ctx.end directly — wrong
	// whenever `sub` overrides them — and [widenSubquerySpine]'s
	// RangeBucketFanout arm deliberately never re-anchors a classic
	// ambient-mode fanout (OuterRange == 0) once built, so nothing
	// downstream ever corrects it. This is a safe no-op for a
	// SampleRowShape wideInner (a plain RangeWindow): the caller's own
	// widenSubquerySpine pass unconditionally overwrites a RangeWindow's
	// Start/End/OuterRange regardless of what ctx built it with. Cerberus
	// issue #2728's own investigation surfaced this via a MixedRowShape
	// wideInner; the identical gap already existed in this composition's
	// own bare HistogramRowShape case — it just never had Pinned+Mixed
	// coverage (TestSubqueryCallSubquery_HistAnd_LastOverTime_Pinned_ChDB
	// only pins a pure-histogram `and`, which an OLDER single-level
	// recognizer intercepts before this function is ever reached).
	wideCtx := ctx
	anchor, err := subqueryAnchor(sub, ctx)
	if err != nil {
		return nil, err
	}
	if subqueryPinned(sub) {
		wideCtx = ctx.onGrid(ctx.start, anchor.End(), 0)
	}

	wideInner, err := lowerSubquery(&widened, s, wideCtx)
	if err != nil {
		return nil, err
	}

	// A nested subquery whose OWN inner expression resolved
	// histogram-native reaches the RangeWindow below, which folds over
	// TimestampColumn "anchor_ts" / ValueColumn s.ValueColumn — columns a
	// histogram-shaped row publishes neither meaningfully. Building that
	// RangeWindow over one is a ClickHouse "Unknown identifier" 502
	// instead of the clean rejection/empty-drop the one-level-shallower
	// composition (lowerOuterRangeFnOverSubquery, whose identical guard
	// this mirrors) already gets for
	// `<outer-fn>(<bare-histogram-selector>[range:step])`.
	if rowsMayContainHistograms(wideInner) {
		kind := liveSampleKind(wideInner)
		// Cerberus issue #2726: wideInner may be histogram/mixed-shaped
		// because innerSub's OWN inner expression resolved histogram-native
		// (or a further and/unless/or wrapping one, cerberus issue #2724).
		// lowerHistogramOrMixedCallSubqueryInput answers every one of the
		// fifteen SELECT/FOLD-family names for this doubly-nested
		// composition; anything else (deriv, predict_linear, ...) falls
		// through unmatched to the existing float-only-drop / rejection
		// handling below, unchanged.
		if err := requireMixedPlanPolicy(wideInner, mixedSubqueryFamily, mixedBespoke); err != nil {
			return nil, err
		}
		if node, matched, err := lowerHistogramOrMixedCallSubqueryInput(wideInner, kind, call.Func.Name, sub, innerSub, step, s, ctx); matched {
			return callSubqueryMatrix(node, err, s)
		}
		if !histogramSubqueryFloatOnlyDropFunc(call.Func.Name) {
			return nil, fmt.Errorf("promql: %s over a subquery wrapping a native-histogram-valued shape is unsupported", call.Func.Name)
		}
		if _, _, err := threadOuterRangeFnScalars(call, &chplan.RangeWindow{}, s, ctx); err != nil {
			return nil, err
		}
		return dropExpHistogramSamples(wideInner, s), nil
	}

	rw := &chplan.RangeWindow{
		Input:           wideInner,
		Func:            canonicalRangeWindowFunc(call.Func.Name),
		Range:           innerSub.Range,
		OuterRange:      sub.Range,
		Step:            step,
		StepAlign:       true, // epoch-align inner subquery sample grid (PromQL)
		End:             anchor.End(),
		Offset:          anchor.Offset,
		TimestampColumn: "anchor_ts",
		ValueColumn:     s.ValueColumn,
		GroupBy:         []chplan.Expr{&chplan.ColumnRef{Name: s.AttributesColumn}},
	}
	rw.TimeShiftMillis = ctx.domain.gridShift(innerSub)
	// Same extra-scalar binding as the matrix-selector sibling: the fn of
	// a nested subquery (`quantile_over_time(0.5,
	// rate(m[1m])[5m:30s])[1h:5m]`) carries its scalars in the same
	// argument positions.
	value, replaceValue, err := threadOuterRangeFnScalars(call, rw, s, ctx)
	if err != nil {
		return nil, err
	}
	if replaceValue {
		return projectValueOverInner(rw, s, derivedSampleProjectionLayout(rw), func(sampleRoleRefs) chplan.Expr { return value }), nil
	}
	return rw, nil
}
