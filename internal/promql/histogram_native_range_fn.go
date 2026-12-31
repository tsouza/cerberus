package promql

import (
	"fmt"
	"slices"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// histogram_native_range_fn.go lowers the five histogram-valued PromQL range
// functions — rate, increase, delta, irate and idelta — over an OTel
// exponential (native) histogram into a [chplan.HistogramProjection]. The
// rate/increase path originated in issue #1967; issue #2224 extended the
// same row and wire contract to the gauge-delta and instant-rate families.
//
// Reference Prometheus answers all five with a native histogram, not a
// float. rate/increase/delta use extrapolatedRate; irate/idelta use
// instantValue over the final pair. Both kernels return the whole
// distribution as the sample value rather than collapsing it to a scalar.
//
// The lowering has two stages.
//
//  1. The window reduction — per series, fold the in-window samples into
//     one distribution under the counter-reset rule, then stretch it by
//     the boundary-extrapolation factor. Cerberus already runs exactly
//     this for `histogram_quantile(phi, <agg>(rate(<sel>_exp_hist[w])))`:
//     [expHistogramWindowAggs] + [expHistogramWindowReshape] +
//     [histogramWindowFold], documented against Prometheus's own
//     histogramRate in histogram_quantile_native_window.go. This file
//     reuses that stage rather than re-deriving its arithmetic, the same
//     discipline that let `sum()` land on top of the across-series merge.
//  2. Publishing it — which the quantile path never does, because it
//     consumes the folded distribution with an interpolation kernel.
//
// The shared window stage is widened here for a histogram-VALUED answer:
//
//   - Count and Sum, the two whole-histogram scalars the quantile kernel
//     never reads (it works off the bucket ladder). Reference folds them
//     with everything else — `h.Sub(prev)` subtracts both, `h.Add(prev)`
//     adds both back at a reset, and `h.Mul(factor)` scales both — so
//     they go through the SAME fold as every bucket rather than a
//     separate rule. See [expHistogramValuedWindowScalars].
//   - `rate`'s per-second division. Reference folds it into the same
//     scalar: `factor /= ms.Range.Seconds()` before the single
//     `Mul(factor)`. The quantile path leaves it out deliberately (a
//     per-series constant cancels out of every bucket RATIO), and a
//     published histogram is precisely where it stops cancelling. See
//     [expHistogramValuedWindowFold].
//
// ONE factor for the WHOLE histogram. This is the part a plausible-but-
// wrong implementation gets wrong, so it is worth stating twice:
// reference's extrapolatedRate computes a single scalar from the
// series' own in-window sample timestamps against the requested window
// edges, and multiplies the entire result histogram by it. It does NOT
// extrapolate each bucket independently. Cerberus's fold gets this right
// structurally rather than by convention — [histogramExtrapolationFactorExpr]
// reads only `order` (the per-series timestamp list, which
// [expHistogramWindowBucketsExpr] passes unfiltered for every bucket) and
// `countValues` (the whole-histogram Count series, via
// [expHistogramWindowCountValuesExpr]), so every bucket, the zero bucket,
// Count and Sum all render the identical factor expression and scale
// alike.
//
// Plan shape (instant mode; the range shapes differ only in the anchor
// column threaded through the reduction):
//
//	HistogramProjection [MetricName='', Attributes, now64(9), Value=0, <nine histogram columns>]
//	  Project [Attributes, folded Count / Sum / Scale / ZeroCount /
//	           {Pos,Neg}{Offset,BucketCounts}]
//	    Filter uniqExact(TimeUnix) >= 2                    ← range-function floor
//	      Aggregate groupBy=[series identity] funcs=<expHistogramValuedWindowAggs>
//	        Filter <matchers> AND <window bounds>
//	          Scan(otel_metrics_exponential_histogram)
//
// Unlike `sum()`, there is no second grouping stage: `rate()` reduces
// each series along TIME and emits one row per series, so the across-
// series merge never enters. `sum(rate(<sel>_exp_hist[w]))` — which
// stacks both — is a further shape and stays on
// [expHistogramSelectorRouting]'s explicit rejection.
//
// Counter functions follow reference's whole-histogram reset verdict rather
// than letting each component decide independently. Gauge functions bypass
// that mask: delta/idelta preserve a negative difference, while irate retains
// the current whole histogram when the final pair is a reset.

// hqWindowSumArrayAlias holds the group's groupArray of each row's Sum —
// the total observed VALUE, positionally parallel to the counts / scales
// / offsets / buckets / timestamp lists [expHistogramWindowAggs] already
// collects. It is the one field a histogram-VALUED window answer needs
// that no quantile ever reads, which is why it is appended by
// [expHistogramValuedWindowAggs] rather than added to the shared list:
// the quantile paths would carry it as a dead column in every emitted
// SELECT.
const hqWindowSumArrayAlias = "_hq_sum_list"

// hqWindowAllTsListAlias preserves the full window's timestamps while the
// delta path narrows every histogram field to the first and last samples.
// Prometheus subtracts only those endpoint histograms, but its extrapolation
// factor still divides the endpoint span by the number of gaps across every
// in-window sample.
const hqWindowAllTsListAlias = "_hq_all_ts_list"

const hqWindowAllArrayAliasPrefix = "_hq_all_"

// lastTwoSamplesSliceOffset is ClickHouse arraySlice's negative offset for
// retaining exactly the final pair consumed by irate and idelta.
const lastTwoSamplesSliceOffset int64 = -2

type histogramWindowSampleSelection uint8

const (
	histogramWindowAllSamples histogramWindowSampleSelection = iota
	histogramWindowEndpoints
	histogramWindowLastTwo
)

const (
	paramWindowSelectedValue = "wsv"
	paramWindowSelectedTime  = "wst"
)

// Histogram-valued range functions are spelled once so the matcher and the
// fold dispatch cannot disagree about which functions publish a native
// histogram rather than an ordinary float sample.
const (
	rateWindowFn     = "rate"
	increaseWindowFn = "increase"
	deltaWindowFn    = "delta"
	irateWindowFn    = "irate"
	ideltaWindowFn   = "idelta"
)

// rangeFnOverExpHistogram reports whether expr is one of Prometheus's five
// histogram-valued range functions over a bare exponential-histogram selector,
// returning the matched [histogramAggShape].
//
// Like [bareExpHistogramSelector] and [sumOrAvgOverExpHistogram] it is asked
// only of the ROOT of a query (see [lowerRoot]), and for the same reason:
// the answer is a histogram row, which only the wire can consume.
// `rate(m_exp_hist[5m]) * 2` or `label_replace(rate(m_exp_hist[5m]), ...)`
// reaches lowerVectorSelector through the ordinary descent and is still
// rejected there.
//
// An aggregation wrapper never reaches the direct call assertion above:
// `sum(rate(...))` stacks the window reduction and the across-series merge,
// and admitting it here would answer it with the window reduction alone —
// silently dropping the sum.
//
// A non-positive `[range]` is refused rather than answered: `rate`
// divides by it (see [expHistogramValuedWindowFold]), and falling through
// leaves the shape on the explicit rejection path instead of emitting a
// division by zero.
func rangeFnOverExpHistogram(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (histogramAggShape, bool) {
	if !expHistogramLoweringAvailable(s, ctx) {
		return histogramAggShape{}, false
	}
	call, ok := peelWrappers(expr).(*parser.Call)
	if !ok || len(call.Args) != 1 {
		return histogramAggShape{}, false
	}
	switch call.Func.Name {
	case rateWindowFn, increaseWindowFn, deltaWindowFn, irateWindowFn, ideltaWindowFn:
	default:
		return histogramAggShape{}, false
	}
	ms, ok := peelWrappers(call.Args[0]).(*parser.MatrixSelector)
	if !ok || ms.Range <= 0 {
		return histogramAggShape{}, false
	}
	vs, ok := peelWrappers(ms.VectorSelector).(*parser.VectorSelector)
	if !ok {
		return histogramAggShape{}, false
	}
	shape := histogramAggShape{selector: vs, windowRange: ms.Range, matrix: ms, windowFn: call.Func.Name}
	if !isExpHistogramSelector(shape.selector, s, ctx) {
		return histogramAggShape{}, false
	}
	return shape, true
}

// histogramSubqueryRangeShape is a histogram-valued range function whose
// matrix operand is a subquery rather than a raw selector range. The subquery
// evaluates an already histogram-valued instant expression onto its own
// anchor grid; the outer function then folds those published histogram rows.
type histogramSubqueryRangeShape struct {
	sub      *parser.SubqueryExpr
	windowFn string
}

// rangeFnOverExpHistogramSubquery recognizes rate/increase/delta/irate/
// idelta/sum_over_time/avg_over_time over a subquery whose inner expression
// is already histogram-valued. It deliberately asks the same recursive
// recognizer the lowering uses, so a newly composable histogram producer
// cannot be admitted on one side only.
//
// sum_over_time/avg_over_time joined this switch as part of cerberus issue
// #2545: [expHistogramValuedWindowFold] already special-cased both names
// (the "sum whatever is there" fold [expHistogramValuedOverTimeFold]
// applies, as opposed to rate's boundary-extrapolated counter fold) for
// their BARE-selector sibling [overTimeOverExpHistogram] — this switch
// simply hadn't been widened to let a subquery argument reach that same
// fold, so `sum_over_time((m_exp_hist)[5m:1m])` fell through to
// [lowerOuterRangeFnOverSubquery]'s histogram-shape rejection despite
// [lowerExpHistogramRangeFnOverSubquery] below already being able to answer
// it correctly once matched.
func rangeFnOverExpHistogramSubquery(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (histogramSubqueryRangeShape, bool) {
	call, ok := peelWrappers(expr).(*parser.Call)
	if !ok || len(call.Args) != 1 {
		return histogramSubqueryRangeShape{}, false
	}
	switch call.Func.Name {
	case rateWindowFn, increaseWindowFn, deltaWindowFn, irateWindowFn, ideltaWindowFn, sumOverTimeWindowFn, avgOverTimeWindowFn:
	default:
		return histogramSubqueryRangeShape{}, false
	}
	sub, ok := peelWrappers(call.Args[0]).(*parser.SubqueryExpr)
	if !ok || sub.Range <= 0 || !isExpHistogramValuedShape(sub.Expr, s, ctx) || !subqueryHasEvalAnchor(sub, ctx) {
		return histogramSubqueryRangeShape{}, false
	}
	return histogramSubqueryRangeShape{sub: sub, windowFn: call.Func.Name}, true
}

// subqueryHasEvalAnchor reports whether ctx carries enough query eval-time
// context for [subqueryGridCtx] to resolve sub's own anchor grid — i.e.
// whether the caller reached lowering through [LowerAt] / [LowerAtRange]
// rather than a bare [Lower] with no query time threaded through at all.
//
// Both histogram-native subquery-outer-reducer recognizers
// ([rangeFnOverExpHistogramSubquery] and, for cerberus issue #2545,
// [selectFnOverExpHistogramSubquery]) gate on this so that a bare [Lower]
// call — which cannot resolve ANY subquery's anchor grid, histogram or
// not — falls through to the SAME non-histogram-aware rejection every
// other subquery shape gets under that entry point, rather than a
// confusing "matched but errored" answer from this file's own lowering.
// This mirrors [lowerHistogramNativeSubqueryInner]'s own identical
// convention (see that function's doc): "not matched" when no eval anchor
// is available, not "matched, then hard error".
func subqueryHasEvalAnchor(sub *parser.SubqueryExpr, ctx lowerCtx) bool {
	step := sub.Step
	if step == 0 {
		step = defaultSubqueryStep
	}
	if step < 0 {
		// Let the lowering surface its own "subquery step must be
		// positive" error rather than silently falling through here.
		return true
	}
	_, state, err := subqueryGridCtx(sub, step, ctx)
	// [subqueryGridEmpty] counts as "has an anchor": the question this
	// answers is whether the ENTRY POINT threaded a query time through,
	// not whether the resulting window happens to span an anchor. An
	// empty window is a lowerable answer (the empty matrix) that this
	// file's own lowering below produces correctly; only
	// [subqueryGridUnavailable] has no answer to give.
	return err == nil && state != subqueryGridUnavailable
}

// lowerExpHistogramRangeFnOverSubquery keeps the subquery matrix on the
// public thirteen-column histogram contract. The generic subquery spine is
// intentionally four-column/float-valued, so routing a HistogramProjection
// through it would discard the nine payload columns before this consumer can
// fold them.
func lowerExpHistogramRangeFnOverSubquery(shape histogramSubqueryRangeShape, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	sub := shape.sub
	step := sub.Step
	if step == 0 {
		step = defaultSubqueryStep
	}
	if step < 0 {
		return nil, fmt.Errorf("promql: subquery step must be positive, got %s", sub.Step)
	}
	gridCtx, state, err := subqueryGridCtx(sub, step, ctx)
	if err != nil {
		return nil, err
	}
	if state == subqueryGridUnavailable {
		return nil, fmt.Errorf("promql: histogram-valued subquery requires query eval-time context (use LowerAt)")
	}

	input, matched, err := lowerExpHistogramValuedShape(sub.Expr, s, gridCtx)
	if err != nil {
		return nil, err
	}
	if !matched {
		return nil, fmt.Errorf("promql: internal invariant violated: histogram subquery input matched no histogram-valued shape for %v", sub.Expr)
	}
	if kind := input.RowType().SampleKind(); kind != chplan.SampleKindHistogram {
		return nil, fmt.Errorf("promql: internal invariant violated: histogram subquery input is %T with %s sample kind", input, kind)
	}
	node, err := lowerExpHistogramRangeFnOverSubqueryInput(input, sub, shape.windowFn, s, ctx)
	if err != nil {
		return nil, err
	}
	// Every function [rangeFnOverExpHistogramSubquery] admits (rate,
	// increase, delta, irate, idelta, sum_over_time, avg_over_time) is a
	// per-series fold: an empty subquery matrix carries no series, so the
	// fold emits nothing. Capping the folded result is therefore the same
	// answer as capping the matrix and folding — and unlike the matrix,
	// the folded node is not re-inspected for its histogram row shape by
	// anything below. absent_over_time — the one range-vector function
	// that DOES synthesise a row from an empty matrix, and so could not
	// be capped this way — is not in the recognizer's switch at all.
	if state == subqueryGridEmpty {
		node = emptySubqueryGrid(node)
	}
	return node, nil
}

// lowerExpHistogramRangeFnOverSubqueryInput is
// [lowerExpHistogramRangeFnOverSubquery] split at the one point that
// actually varies by caller — see
// [lowerSelectFnOverExpHistogramSubqueryInput]'s identical doc for why: the
// window fold below depends only on input already being a gridCtx-lowered,
// HistogramRowShape thirteen-column relation, never on how it got that way.
// Cerberus issue #2724 reuses this continuation for a further
// `and`/`unless`/`or` wrapping a histogram-native subquery inner.
func lowerExpHistogramRangeFnOverSubqueryInput(input chplan.Node, sub *parser.SubqueryExpr, windowFn string, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	anchor, err := subqueryAnchor(sub, ctx)
	if err != nil {
		return nil, err
	}
	histSchema := histogramProjectionSchema(s)
	// HistogramProjection is a Prometheus-native value boundary, not a
	// physical OTel row. The OTel temporality column is intentionally absent;
	// the outer PromQL kernel operates on the published cumulative values.
	histSchema.AggregationTemporalityColumn = ""
	windowShape := histogramAggShape{windowRange: sub.Range, windowFn: windowFn}

	// An @-pinned subquery is evaluated once even on query_range, then the
	// same histogram is broadcast across the request grid.
	if ctx.rangeMode() && subqueryPinned(sub) {
		windowed := expHistogramValuedSubqueryWindowStage(input, windowShape, anchor, histSchema, ctx)
		grid := &chplan.StepGrid{Start: ctx.start.UTC(), End: ctx.end.UTC(), Step: ctx.step}
		return aggregatedHistogramProjection(
			&chplan.CrossJoin{Left: grid, Right: windowed},
			&chplan.ColumnRef{Name: stepGridAnchorColumn},
			histSchema,
		), nil
	}

	if ctx.rangeMode() {
		return lowerExpHistogramSubqueryRangeFnRange(input, windowShape, anchor.Offset, histSchema, ctx), nil
	}
	windowed := expHistogramValuedSubqueryWindowStage(input, windowShape, anchor, histSchema, ctx)
	tsExpr := chplan.NowNano()
	if anchor.anchored() {
		tsExpr = windowRightBoundExpr(anchorAt(anchor.End()))
	}
	return aggregatedHistogramProjection(windowed, tsExpr, histSchema), nil
}

// expHistogramValuedSubqueryWindowStage applies the instant outer window to
// histogram rows already evaluated on the subquery grid. The range edges
// include the subquery offset exactly as the ordinary RangeWindow subquery
// path does; the group identity is the published Attributes map rather than
// physical-table resource columns that no longer exist above the projection.
//
// The reduction carries the name-drop collision guard unconditionally
// (guardNameDrop=true): all seven FOLD names drop `__name__`, and the
// SELECT family's own subquery continuations guard on exactly the same
// footing — including underneath a sum()/avg() aggregation, which
// [lowerSumOrAvgMixedOrSubquerySelectFn] has done since cerberus issue
// #3232. The bare-SELECTOR entry point [expHistogramValuedWindowStage]
// is the one that does not, because its key is the raw table's own series
// identity rather than a subquery's published Attributes map.
func expHistogramValuedSubqueryWindowStage(input chplan.Node, shape histogramAggShape, anchor evalAnchor, s schema.Metrics, ctx lowerCtx) chplan.Node {
	rangeEnd := windowRightBoundExpr(anchor)
	rangeStart := windowLeftBoundExpr(anchor, shape.windowRange)
	return expHistogramValuedWindowStageBy(
		input, shape, rangeStart, rangeEnd, s,
		&chplan.ColumnRef{Name: s.AttributesColumn}, true, ctx,
	)
}

// lowerExpHistogramSubqueryRangeFnRange is the query_range sibling of the
// instant subquery fold. RangeBucketFanout accepts the derived histogram
// relation as its input and windows its TimeUnix anchors directly; no raw
// table matcher or canonical-resource overlay belongs above the public row
// boundary.
func lowerExpHistogramSubqueryRangeFnRange(input chplan.Node, shape histogramAggShape, offset time.Duration, s schema.Metrics, ctx lowerCtx) chplan.Node {
	anchorRef := &chplan.ColumnRef{Name: stepGridAnchorColumn}
	win := histogramWindow{lookback: shape.windowRange, offset: offset, minSamples: shape.minSamples()}
	rangeStart, rangeEnd := fanoutWindowBoundsExpr(anchorRef, win)
	fold, winIn := expHistogramValuedWindowFold(shape, rangeStart, rangeEnd, s)
	winIn = winIn.withLowerers(ctx.lowerers)
	aggs := expHistogramValuedWindowAggs(s, shape.windowFn)
	// Fresh slice, not an in-place append: see
	// [expHistogramValuedWindowStageBy]'s own doc for why `aggs` must reach
	// the two stages below exactly as it was built.
	fanoutAggs := make([]chplan.AggFunc, 0, len(aggs)+1)
	fanoutAggs = append(fanoutAggs, aggs...)
	fanoutAggs = append(fanoutAggs, subqueryNameCollisionAgg(s))
	grouped := subqueryNameCollisionFilter(&chplan.RangeBucketFanout{
		Input:          input,
		Start:          ctx.start.UTC(),
		End:            ctx.end.UTC(),
		Step:           ctx.step,
		Lookback:       win.lookback,
		Offset:         win.offset,
		GroupBy:        []chplan.Expr{&chplan.ColumnRef{Name: s.AttributesColumn}},
		GroupByAliases: []string{s.AttributesColumn},
		AggFuncs:       fanoutAggs,
		MinSamples:     win.minSamples,
		AnchorAlias:    stepGridAnchorColumn,
		TimestampCol:   s.TimestampColumn,
	}, s, ctx)
	selected := selectExpHistogramWindowSamples(
		guardExpHistogramWindowReduction(grouped, ctx), aggs,
		[]string{stepGridAnchorColumn, s.AttributesColumn},
		histogramWindowSelectionFor(shape.windowFn),
	)
	perSeries := expHistogramWindowReshape(
		selected,
		aggs,
		[]string{stepGridAnchorColumn, s.AttributesColumn},
		expHistogramResetMaskFor(shape.windowFn),
		fold,
		shape.windowFn,
		winIn,
		s,
	)
	return aggregatedHistogramProjection(perSeries, anchorRef, s)
}

// lowerExpHistogramRangeFn lowers a histogram-valued range function across
// the three evaluation shapes [rangeGridShapeFor] distinguishes, the same
// three its two siblings handle — see [lowerExpHistogramBare] for what each
// one means.
func lowerExpHistogramRangeFn(shape histogramAggShape, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if grid := rangeGridShapeFor(shape.selector, ctx); grid == gridFanout {
		return lowerExpHistogramRangeFnRange(shape, s, ctx), nil
	} else if grid == gridBroadcast {
		windowed, err := expHistogramRangeFnWindowed(shape, s, ctx)
		if err != nil {
			return nil, err
		}
		// Same broadcast placement as the bare and `sum()` paths': the
		// cross join goes UNDER the histogram projection so the plan root
		// stays a HistogramProjection and keeps publishing the
		// thirteen-column contract. The pinned window is reduced ONCE and
		// every step reports that one rate at its own timestamp.
		grid := &chplan.StepGrid{Start: ctx.start.UTC(), End: ctx.end.UTC(), Step: ctx.step}
		return aggregatedHistogramProjection(
			&chplan.CrossJoin{Left: grid, Right: windowed},
			&chplan.ColumnRef{Name: stepGridAnchorColumn},
			s,
		), nil
	}
	windowed, err := expHistogramRangeFnWindowed(shape, s, ctx)
	if err != nil {
		return nil, err
	}
	return aggregatedHistogramProjection(windowed, chplan.NowNano(), s), nil
}

// expHistogramRangeFnWindowed builds the instant-mode subtree beneath the
// histogram projection: the filtered scan reduced, per series, to that
// series' window rate. Its prologue is lowerHistogramQuantileNativeAgg's
// rung for rung — same anchor resolution, same `(anchor - range, anchor]`
// predicate, and the same two bound expressions handed to the fold — for
// the reason [fanoutWindowBoundsExpr]'s doc gives about its range-mode
// twin: the extrapolation correction must read the SAME window edges the
// Filter selects rows against, or the two drift apart.
func expHistogramRangeFnWindowed(shape histogramAggShape, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	vs := shape.selector
	shape = shape.withWindowBeyond(ctx)
	scan := &chplan.Scan{Roles: metricScanRoles(s, s.ExpHistogramTable), Table: s.ExpHistogramTable}
	pred := expHistogramSelectorPredicate(vs, s, ctx)

	anchor, err := anchorFromSelector(vs, ctx)
	if err != nil {
		return nil, err
	}
	if !anchor.anchored() && !ctx.end.IsZero() {
		anchor.setEnd(ctx.end.UTC())
	}
	rangeEnd := windowRightBoundExpr(anchor)
	rangeStart := windowLeftBoundExpr(anchor, shape.windowRange)
	pred = andExpr(pred, timeBoundExpr(s.TimestampColumn, anchor))
	pred = andExpr(pred, stalenessLowerBoundExpr(s.TimestampColumn, anchor, shape.windowRange))
	pred = withHistogramRangeStaleDrop(pred, s)

	var input chplan.Node = scan
	if pred != nil {
		input = &chplan.Filter{Input: scan, Predicate: pred}
	}
	return expHistogramValuedWindowStage(input, shape, rangeStart, rangeEnd, s, ctx), nil
}

// lowerExpHistogramRangeFnRange is the query_range shape: the per-anchor
// [chplan.RangeBucketFanout] the sibling range paths build — one
// `[range]` window per step anchor, keyed on SERIES identity — with the
// window reduction on top and the histogram projection as the cap.
//
// The fan-out owns the range function's two-sample floor natively through
// [chplan.RangeBucketFanout.MinSamples] (emitted as a HAVING), which is
// why this path does not repeat the instant stage's minSamplesFilter.
func lowerExpHistogramRangeFnRange(shape histogramAggShape, s schema.Metrics, ctx lowerCtx) chplan.Node {
	scan := &chplan.Scan{Roles: metricScanRoles(s, s.ExpHistogramTable), Table: s.ExpHistogramTable}
	pred := expHistogramSelectorPredicate(shape.selector, s, ctx)
	win := aggWindowFor(shape)

	anchorRef := &chplan.ColumnRef{Name: stepGridAnchorColumn}
	rangeStart, rangeEnd := fanoutWindowBoundsExpr(anchorRef, win)
	fold, winIn := expHistogramValuedWindowFold(shape, rangeStart, rangeEnd, s)
	winIn = winIn.withLowerers(ctx.lowerers)

	aggs := expHistogramValuedWindowAggs(s, shape.windowFn)
	// The native-histogram half of a split unpinned selector may select
	// several names; the reduction keyed on the label set alone refuses a
	// window fed by more than one, as Prometheus refuses the two series
	// the dropped `__name__` lands on one label set.
	guardNameDrop := ctx.isExpHistogramPart(shape.selector)
	fanoutAggs := aggs
	if guardNameDrop {
		fanoutAggs = append(slices.Clone(aggs), subqueryNameCollisionAgg(s))
	}
	grouped := buildRangeHistogramBucketFanout(
		scan, pred, nil, win,
		[]chplan.Expr{histogramIdentityExpr(s)}, []string{s.AttributesColumn},
		fanoutAggs, s, ctx,
	)
	if guardNameDrop {
		grouped = subqueryNameCollisionFilter(grouped, s, ctx)
	}
	selected := selectExpHistogramWindowSamples(
		guardExpHistogramWindowReduction(grouped, ctx), aggs,
		[]string{stepGridAnchorColumn, s.AttributesColumn},
		histogramWindowSelectionFor(shape.windowFn),
	)
	perSeries := expHistogramWindowReshape(
		selected,
		aggs,
		[]string{stepGridAnchorColumn, s.AttributesColumn},
		expHistogramResetMaskFor(shape.windowFn),
		fold,
		shape.windowFn,
		winIn,
		s,
	)
	return aggregatedHistogramProjection(perSeries, anchorRef, s)
}

// expHistogramValuedWindowStage is [expHistogramWindowStage] widened for
// a histogram-VALUED answer: the same per-series grouping, the same
// two-sample floor, the same reshape — with Sum collected alongside the
// fields the quantile path already collects, and Count / Sum folded into
// the reshaped row.
func expHistogramValuedWindowStage(input chplan.Node, shape histogramAggShape, rangeStart, rangeEnd chplan.Expr, s schema.Metrics, ctx lowerCtx) chplan.Node {
	// The native-histogram half of a split unpinned selector may select
	// several names, which the label-set key would merge.
	guardNameDrop := ctx.isExpHistogramPart(shape.selector)
	return expHistogramValuedWindowStageBy(input, shape, rangeStart, rangeEnd, s, histogramIdentityExpr(s), guardNameDrop, ctx)
}

// expHistogramValuedWindowStageBy reduces one window per series through the
// FOLD family's own aggregate set.
//
// guardNameDrop carries the same decision [selectFnSubqueryAggs] /
// [selectFnSubqueryNameGuard] carry for the SELECT family, and for the same
// reason (cerberus issues #3232, #3253): all seven FOLD names drop
// `__name__`, so a reduction keyed on Attributes ALONE silently merges two
// series that differ only by name into the one label set reference refuses
// to answer. It is a parameter rather than an unconditional widening
// because the bare-selector caller keys on [histogramIdentityExpr] — a raw
// table's own series identity, which is not a subquery's published
// Attributes map and is not what this issue measured.
//
// The guard's own aggregate is appended into a FRESH slice, never onto
// `aggs` in place: `aggs` is handed unchanged to
// [selectExpHistogramWindowSamples] and [expHistogramWindowReshape] below,
// which derive their projections from the list they are given, and two
// appends onto one slice with spare capacity write the same backing slot
// twice.
func expHistogramValuedWindowStageBy(input chplan.Node, shape histogramAggShape, rangeStart, rangeEnd chplan.Expr, s schema.Metrics, identity chplan.Expr, guardNameDrop bool, ctx lowerCtx) chplan.Node {
	fold, winIn := expHistogramValuedWindowFold(shape, rangeStart, rangeEnd, s)
	winIn = winIn.withLowerers(ctx.lowerers)
	aggs := expHistogramValuedWindowAggs(s, shape.windowFn)
	groupAggs := make([]chplan.AggFunc, 0, len(aggs)+2)
	groupAggs = append(groupAggs, aggs...)
	groupAggs = append(groupAggs, windowSampleCountAgg(s))
	if guardNameDrop {
		groupAggs = append(groupAggs, subqueryNameCollisionAgg(s))
	}
	group := chplan.Node(&chplan.Aggregate{
		Roles:              metricRoles(s),
		Input:              input,
		GroupBy:            []chplan.Expr{identity},
		GroupByAliases:     []string{s.AttributesColumn},
		AggFuncs:           groupAggs,
		DropEmptyOnNoGroup: true,
	})
	if guardNameDrop {
		group = subqueryNameCollisionFilter(group, s, ctx)
	}
	selected := selectExpHistogramWindowSamples(
		guardExpHistogramWindowReduction(minSamplesFilter(group, shape.minSamples()), ctx),
		aggs, []string{s.AttributesColumn},
		histogramWindowSelectionFor(shape.windowFn),
	)
	return expHistogramWindowReshape(
		selected,
		aggs,
		[]string{s.AttributesColumn},
		expHistogramResetMaskFor(shape.windowFn),
		fold,
		shape.windowFn,
		winIn,
		s,
	)
}

func histogramWindowSelectionFor(windowFn string) histogramWindowSampleSelection {
	switch windowFn {
	case deltaWindowFn:
		return histogramWindowEndpoints
	case irateWindowFn, ideltaWindowFn:
		return histogramWindowLastTwo
	default:
		return histogramWindowAllSamples
	}
}

// selectExpHistogramWindowSamples narrows the grouped row arrays to the
// histogram samples the reference kernel actually subtracts. delta uses the
// first and last histograms; irate/idelta use the last two. rate/increase keep
// the whole window because reset detection visits every consecutive pair.
func selectExpHistogramWindowSamples(
	input chplan.Node,
	aggs []chplan.AggFunc,
	keyAliases []string,
	selection histogramWindowSampleSelection,
) chplan.Node {
	if selection == histogramWindowAllSamples {
		return input
	}

	input = aliasExpHistogramWindowArrays(input, aggs, keyAliases)
	times := &chplan.ColumnRef{Name: hqWindowAllTsListAlias}
	projs := make([]chplan.Projection, 0, len(keyAliases)+len(aggs)+1)
	for _, alias := range keyAliases {
		projs = append(projs, chplan.Projection{Expr: &chplan.ColumnRef{Name: alias}, Alias: alias})
	}
	projs = append(projs, chplan.Projection{Expr: times, Alias: hqWindowAllTsListAlias})

	for _, agg := range aggs {
		expr := chplan.Expr(&chplan.ColumnRef{Name: agg.Alias})
		switch {
		case agg.Alias == hqAggMergedScaleAlias:
			expr = &chplan.FuncCall{Fn: chplan.FnArrayMin, Args: []chplan.Expr{
				selectExpHistogramValues(&chplan.ColumnRef{Name: fullExpHistogramWindowArrayAlias(hqAggScalesArrayAlias)}, times, selection),
			}}
		case agg.Fn == chplan.FnGroupArray:
			if agg.Alias == hqWindowTsListAlias {
				expr = selectExpHistogramTimes(times, selection)
			} else {
				expr = selectExpHistogramValues(
					&chplan.ColumnRef{Name: fullExpHistogramWindowArrayAlias(agg.Alias)},
					times,
					selection,
				)
			}
		}
		projs = append(projs, chplan.Projection{Expr: expr, Alias: agg.Alias})
	}
	return &chplan.Project{Input: input, Projections: projs}
}

// aliasExpHistogramWindowArrays puts every full groupArray under a name the
// selection Project never overwrites. ClickHouse substitutes SELECT aliases
// across sibling expressions, including forward references; selecting a
// shortened array beside expressions that read its original name would apply
// the selection twice and make arraySort see unequal lengths.
func aliasExpHistogramWindowArrays(input chplan.Node, aggs []chplan.AggFunc, keyAliases []string) chplan.Node {
	projs := make([]chplan.Projection, 0, len(keyAliases)+len(aggs))
	for _, alias := range keyAliases {
		projs = append(projs, chplan.Projection{Expr: &chplan.ColumnRef{Name: alias}, Alias: alias})
	}
	for _, agg := range aggs {
		alias := agg.Alias
		if agg.Fn == chplan.FnGroupArray {
			alias = fullExpHistogramWindowArrayAlias(alias)
		}
		projs = append(projs, chplan.Projection{
			Expr:  &chplan.ColumnRef{Name: agg.Alias},
			Alias: alias,
		})
	}
	return &chplan.Project{Input: input, Projections: projs}
}

func fullExpHistogramWindowArrayAlias(alias string) string {
	if alias == hqWindowTsListAlias {
		return hqWindowAllTsListAlias
	}
	return hqWindowAllArrayAliasPrefix + alias
}

func selectExpHistogramValues(values, times chplan.Expr, selection histogramWindowSampleSelection) chplan.Expr {
	sorted := &chplan.FuncCall{Fn: chplan.FnArraySort, Args: []chplan.Expr{
		&chplan.Lambda{
			Params: []string{paramWindowSelectedValue, paramWindowSelectedTime},
			Body:   &chplan.BareIdent{Name: paramWindowSelectedTime},
		},
		values,
		times,
	}}
	return selectExpHistogramSorted(sorted, selection)
}

func selectExpHistogramTimes(times chplan.Expr, selection histogramWindowSampleSelection) chplan.Expr {
	return selectExpHistogramSorted(
		&chplan.FuncCall{Fn: chplan.FnArraySort, Args: []chplan.Expr{times}},
		selection,
	)
}

func selectExpHistogramSorted(sorted chplan.Expr, selection histogramWindowSampleSelection) chplan.Expr {
	if selection == histogramWindowLastTwo {
		return &chplan.FuncCall{Fn: chplan.FnArraySlice, Args: []chplan.Expr{
			sorted, &chplan.LitInt{V: lastTwoSamplesSliceOffset},
		}}
	}
	return &chplan.FuncCall{Fn: chplan.FnArrayConcat, Args: []chplan.Expr{
		&chplan.FuncCall{Fn: chplan.FnArraySlice, Args: []chplan.Expr{
			sorted, &chplan.LitInt{V: 1}, &chplan.LitInt{V: 1},
		}},
		&chplan.FuncCall{Fn: chplan.FnArraySlice, Args: []chplan.Expr{
			sorted, &chplan.LitInt{V: -1}, &chplan.LitInt{V: 1},
		}},
	}}
}

// expHistogramValuedWindowFold is [histogramWindowFold] over the
// exponential-histogram window — the counter-increase numerator times
// Prometheus's boundary-extrapolation factor — carrying `rate`'s
// per-second division.
//
// Reference applies that division to the SAME scalar the extrapolation
// produces — `factor /= ms.Range.Seconds()`, then ONE `Mul(factor)` over
// the whole histogram — so the divisor is handed to the fold and lands on
// the factor, not on the fold's product. Every bucket, the zero bucket,
// Count and Sum then pass through one multiplication and are scaled
// alike. `increase` passes no divisor at all — it is the same reduction
// WITHOUT the per-second division, which is the entire difference between
// the two functions in reference as well.
//
// Dividing the product instead — which this path did until the
// histogram-valued compat cases caught it — is the same value in exact
// arithmetic and a different one in float64, because (a*b)/c and a*(b/c)
// disagree by an ulp on most inputs. Nothing before those cases could
// see it: a scalar answer is compared against reference under an epsilon,
// a quantile reads ratios this divisor cancels out of, and the txtar
// goldens compare cerberus against its own arithmetic. A histogram-VALUED
// answer is compared bucket by bucket with no epsilon at all, because the
// comparer's approximate-equality option binds float64 while histogram
// counts decode as model.FloatString.
//
// Putting the divisor on the factor also leaves the durationToZero clamp
// reading exactly the quantities reference reads: that clamp weighs the
// first in-window Count against the window's own total increase, both
// pre-factor and pre-division (see [histogramExtrapolationFactorExpr]).
//
// countValues is the whole-histogram Count series rather than any one bucket's
// counts. Its per-series temporality selects the DELTA numerator when needed.
//
// The second return value is the histogramWindowInputs the fold was built
// from (a zero value for the sum_over_time/avg_over_time early return,
// which never reads it — expHistogramValuedOverTimeFold takes no
// histogramWindowInputs at all). Callers thread it, alongside
// shape.windowFn, into [expHistogramWindowReshape], which uses it to
// materialize rate/increase's boundary-extrapolation factor ONCE via
// [expHistogramWindowFactorStage] instead of every downstream projection
// re-deriving it independently — see that function's doc. The fold
// returned here stays the single source of truth for the non-hoistable
// shape; this second value only ever feeds that one hoist decision.
func expHistogramValuedWindowFold(shape histogramAggShape, rangeStart, rangeEnd chplan.Expr, s schema.Metrics) (histogramWindowTimeFold, histogramWindowInputs) {
	if shape.windowFn == sumOverTimeWindowFn || shape.windowFn == avgOverTimeWindowFn {
		return expHistogramValuedOverTimeFold(shape.windowFn), histogramWindowInputs{}
	}
	var factorOrder chplan.Expr
	if shape.windowFn == deltaWindowFn {
		factorOrder = &chplan.ColumnRef{Name: hqWindowAllTsListAlias}
	}
	in := histogramWindowInputs{
		rangeStart:  rangeStart,
		rangeEnd:    rangeEnd,
		startBeyond: shape.startBeyond,
		endBeyond:   shape.endBeyond,
		factorOrder: factorOrder,
		countValues: expHistogramWindowCountValuesExpr(),
		temporality: expHistogramWindowTemporalityExpr(s, shape.windowFn),
		resets:      expHistogramResetMaskFor(shape.windowFn),
		perSecond:   shape.ratePerSecond(),
	}
	return histogramWindowFold(shape.windowFn, in), in
}

// expHistogramValuedWindowAggs is [expHistogramWindowAggs] widened by the
// one field a histogram-VALUED window answer needs and a quantile does
// not: the group's Sum readings, collected in the same row order as every
// other groupArray so the fold can put them in time order. Count is
// already there — the quantile path collects it for the durationToZero
// clamp (see [hqWindowCountArrayAlias]).
func expHistogramValuedWindowAggs(s schema.Metrics, windowFn string) []chplan.AggFunc {
	return append(expHistogramWindowAggs(s, windowFn), chplan.AggFunc{
		Fn:    chplan.FnGroupArray,
		Args:  []chplan.Expr{&chplan.ColumnRef{Name: s.SumColumn}},
		Alias: hqWindowSumArrayAlias,
	})
}

// expHistogramWindowSumFold is fold, a window's reduction, for a histogram's
// Sum: the one field an observation can make infinite or NaN. The reductions
// of the other fields answer NaN over an infinite value where the reference
// answers an infinity.
func expHistogramWindowSumFold(windowFn string, in histogramWindowInputs, fold histogramWindowTimeFold) histogramWindowTimeFold {
	switch windowFn {
	case rateWindowFn, increaseWindowFn:
		in.nonFinite = true
		return histogramWindowFold(windowFn, in)
	case sumOverTimeWindowFn, avgOverTimeWindowFn:
		return expHistogramOverTimeFold(windowFn, nonFiniteKahanSum)
	}
	return fold
}

// nonFiniteKahanSum is the compensated sum of ordered, or its plain sum where
// that is infinite or NaN: the reference drops the compensation there, which
// ClickHouse's sumKahan turns into NaN.
func nonFiniteKahanSum(ordered chplan.Expr) chplan.Expr {
	return hqLet(paramIncreaseSorted, ordered, func(values chplan.Expr) chplan.Expr {
		plain := func() chplan.Expr { return hvCall(chplan.FnArraySum, chplan.CloneExpr(values)) }
		return hvCall(chplan.FnIf, hvOr(hvCall(chplan.FnIsInfinite, plain()), isNaNExpr(plain())), plain(), expHistogramKahanSum(values))
	})
}

// expHistogramValuedWindowScalars is the window-reduced Count and Sum
// [expHistogramWindowReshape] publishes.
//
// Count goes through the reshape's effective `fold`, the one
// [expHistogramWindowReshape] applies to the zero bucket and to both
// signed bucket ladders, and Sum through sumFold, the same reduction where
// a value may be infinite ([expHistogramWindowSumFold]), because reference
// treats both exactly like a bucket: `h.Sub(prev)` subtracts Count and Sum, the reset iteration's
// `h.Add(prev)` adds them back, and `h.Mul(factor)` scales them. Folding
// them any other way (a plain `last - first`, say, or a sum across the
// window) would leave a published histogram whose Count disagreed with
// the bucket counts it publishes alongside.
//
// Both are cast into the float domain first, for the reason
// [expHistogramWindowFloatsExpr] documents: the fold differences
// consecutive readings and a stored UInt64 Count would underflow a
// legitimate negative difference into a colossal positive one.
func expHistogramValuedWindowScalars(fold, sumFold histogramWindowTimeFold, s schema.Metrics) []chplan.Projection {
	tsList := &chplan.ColumnRef{Name: hqWindowTsListAlias}
	return []chplan.Projection{
		{
			Expr:  fold(expHistogramWindowCountValuesExpr(), tsList),
			Alias: s.CountColumn,
		},
		{
			Expr:  sumFold(expHistogramWindowFloatsExpr(&chplan.ColumnRef{Name: hqWindowSumArrayAlias}), tsList),
			Alias: s.SumColumn,
		},
	}
}
