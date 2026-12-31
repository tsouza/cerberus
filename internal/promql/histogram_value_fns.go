package promql

import (
	"fmt"
	"math"
	"slices"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// The two functions that read a classic-bucket ladder, by their PromQL
// names. lowerHistogramQuantile dispatches both.
const (
	histogramQuantileFn = "histogram_quantile"
	histogramFractionFn = "histogram_fraction"
)

// isHistogramValueFn reports whether fn is a native-histogram value
// accessor [lowerHistogramValueFn] lowers — the one list of their names,
// which lowerCall dispatches on.
func isHistogramValueFn(fn string) bool {
	switch fn {
	case "histogram_count", "histogram_sum", "histogram_avg",
		"histogram_stddev", "histogram_stdvar", histogramFractionFn:
		return true
	}
	return false
}

// This file lowers PromQL's native-histogram value functions —
// histogram_count / histogram_sum / histogram_avg / histogram_stddev /
// histogram_stdvar / histogram_fraction — against the OTel-CH
// exponential-histogram table.
//
// Reference semantics (tsouza/prometheus@cerberus-parser
// promql/functions.go, simpleHistogramFunc + histogramVariance +
// funcHistogramFraction): each function maps native-histogram samples
// to a float and SKIPS float samples entirely, so a float-only input
// evaluates to an empty vector (never an error). In cerberus's OTel-CH
// model native histograms live exclusively in the exp-histogram table:
//
//   - a bare VectorSelector argument scans that table (matchers
//     applied verbatim — non-native metric names simply match no
//     rows, the reference's empty result);
//   - every other argument shape (aggregations, arithmetic, …) is a
//     float pipeline by construction and folds to a constant-false
//     Filter over its own lowering: these functions skip every float
//     sample, whatever its labels.
//
// Per-function value, computed per row from the exp-histogram columns
// (Count, Sum, Scale, ZeroCount, Positive/Negative Offset+BucketCounts;
// base = 2^(2^-Scale)):
//
//   - histogram_count → Count;  histogram_sum → Sum;
//     histogram_avg → Sum / Count.
//   - histogram_stddev / histogram_stdvar → the bucket-midpoint
//     variance estimate (histogramVariance): each standard
//     exponential bucket contributes count·(mid − mean)² with the
//     GEOMETRIC midpoint mid = ±√(lower·upper) = ±base^(k+0.5)
//     (absolute bucket index k), the zero bucket contributes at
//     mid = 0, and the total divides by Count (population variance).
//   - histogram_fraction(l, u, v) over a native histogram → (R(u) − R(l)) / Count, where R(v)
//     is the interpolated rank of v across the bucket walk
//     (promql/quantile.go::HistogramFraction): NaN when Count = 0 or
//     either bound is NaN; 0 when l >= u; exponential (log-scale)
//     interpolation inside the bucket containing a bound. The default
//     OTel-CH schema does not persist zero_threshold, so the zero
//     bucket is a point at 0 and no finite bound can fall inside it —
//     the zeroBucket linear-interpolation branch is unreachable here.
//
// Output rows follow the native histogram_quantile path's Sample
// contract: MetricName=” (derived samples drop __name__), Attributes
// passthrough, Value as above. Sample selection mirrors the native
// histogram_quantile scaffold exactly:
//
//   - Instant ([gridSingleAnchor]): the filtered exp-hist
//     scan is aggregated with `argMax(<col>, TimeUnix)` GROUP BY
//     Attributes, picking the newest sample per series before the
//     value math runs. TimeUnix surfaces as now64(9) (instant eval
//     anchor). Without this the bare scan emits every historical
//     sample per series instead of the latest.
//   - Range, unpinned ([gridFanout]): the scan cross-joins a
//     StepGrid, each (sample, anchor) pair is filtered to the
//     per-anchor lookback window (instantLookback = 5m, shifted by any
//     `offset`), and `argMax(<col>, TimeUnix)` GROUP BY [anchor_ts,
//     Attributes] selects the newest sample per (series, anchor).
//     TimeUnix surfaces as anchor_ts so the matrix pivot sees one row
//     per (series, step) rather than N rows all stamped now64(9).
//   - Range, `@`-pinned ([gridBroadcast]): the instant selection above
//     runs ONCE at the pinned anchor and [broadcastHistogramAtPin] fans
//     its per-series value across the grid, since the pin fixes the
//     window for every step and only the output timestamp varies.
//
// histogram_fraction additionally reads classic `le` buckets, as the
// reference's funcHistogramFraction answers BucketFraction over float
// samples grouped by their `le` label. Its argument therefore goes through
// histogram_quantile's dispatch (lowerHistogramQuantile), which hands the
// classic-bucket inputs to the shared classic kernel and every
// native-histogram input back to lowerNativeHistogramValueFn.
func lowerHistogramValueFn(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if c.Func.Name == histogramFractionFn {
		if len(c.Args) != 3 {
			return nil, fmt.Errorf("promql: histogram_fraction expects 3 arguments, got %d", len(c.Args))
		}
		return lowerHistogramQuantile(c, s, ctx)
	}
	if len(c.Args) != 1 {
		return nil, fmt.Errorf("promql: %s expects 1 argument, got %d", c.Func.Name, len(c.Args))
	}
	return lowerNativeHistogramValueFn(c, s, ctx)
}

// histogramValueFnPerSample reports whether the native-histogram value
// function c answers one row for each stored sample in a subquery's inner
// position ([lowerHistogramValueFnPerSample]): its argument is a bare
// selector, and, for histogram_fraction, one that reads no classic histogram
// ([histogramFractionKinds]). Over any other argument, and over the bucket
// arrays of a classic histogram, the function answers the evaluation instants
// it is lowered for.
func histogramValueFnPerSample(c *parser.Call, s schema.Metrics, ctx lowerCtx) bool {
	vs, bare := unwrapVectorSelector(histogramKernelVectorArg(c))
	if !bare {
		return false
	}
	if c.Func.Name != histogramFractionFn {
		return true
	}
	classic, _ := histogramFractionKinds(vs, s, ctx)
	return !classic
}

// lowerNativeHistogramValueFn lowers a native-histogram value function over
// the native-histogram half of its argument; see lowerHistogramValueFn.
func lowerNativeHistogramValueFn(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	vecIdx := len(c.Args) - 1
	arg := unwrapParens(c.Args[vecIdx])
	vs, ok := arg.(*parser.VectorSelector)
	if !ok {
		// The argument may itself be one of the HISTOGRAM-VALUED shapes
		// this package already knows how to lower — sum()/avg() over a
		// native histogram, rate()/increase() over one, a
		// histogram-histogram binop, a scalar-scaled histogram, …
		// (isExpHistogramValuedShape / lowerExpHistogramValuedShape,
		// histogram_native_float_fn.go). Those shapes carry exactly the
		// merged distribution a bare selector does — sum(m), avg(m),
		// rate(m[5m]) all answer histogram-valued under reference
		// Prometheus — so this function reads it the same way a bare
		// selector's own newest-sample collapse does, rather than
		// treating it as a provably-float pipeline (cerberus issue
		// #2554).
		if node, matched, err := lowerHistogramValueFnHistogramValuedArg(c, c.Args[vecIdx], s, ctx); matched {
			return node, err
		}

		// Float pipelines (aggregations, arithmetic, vector(), …)
		// provably carry no native-histogram samples. The reference's
		// histogram_count / histogram_sum / histogram_avg /
		// histogram_stddev / histogram_stdvar skip float samples, so
		// fold to the empty vector while preserving the argument's own
		// lowering errors (emptyVectorFold). histogram_fraction never
		// reaches this fold: lowerHistogramQuantile reads its float
		// pipelines' classic buckets instead. A mixed
		// relation an intermediate wrapper already lowered (cerberus
		// issue #3562: `histogram_count(sort_by_label(h or f, l))`) is
		// not a float pipeline: its histogram partition is read exactly
		// as the direct mixed `or`'s is above.
		inner, err := lower(c.Args[vecIdx], s, ctx)
		if err != nil {
			return nil, err
		}
		if err := requireMixedPlanPolicy(inner, mixedHistogramValueFamily, mixedBespoke); err != nil {
			return nil, err
		}
		if mixedRowsNeedPreparation(inner) {
			return lowerHistogramValueFnOverProjection(c, wrapMixedHistogramPartition(inner, s), s, ctx)
		}
		return emptyVectorFold(s, ctx)
	}

	// Range mode: fan the per-series newest-sample selection across the
	// request's step grid so the matrix pivot sees one row per (series,
	// step) instead of N now64(9) rows, through the same
	// [rangeGridShapeFor] decision the native quantile path takes.
	gridShape := rangeGridShapeFor(vs, ctx)
	if !ctx.inRangeVector && gridShape == gridFanout {
		value, bounds, err := histogramRangeValueExpr(c, s, ctx)
		if err != nil {
			return nil, err
		}
		if c.Func.Name == histogramFractionFn && len(bounds) == 0 && ctx.step*perSampleFractionMinSteps <= ctx.lookback() {
			if value, err = histogramValueExpr(c, s, ctx); err != nil {
				return nil, err
			}
			return lowerHistogramFractionPerSampleRange(vs, value, s, ctx), nil
		}
		return lowerHistogramValueFnRange(c, vs, value, bounds, s, ctx), nil
	}

	// Subquery-inner position: the enclosing Identity RangeWindow owns
	// both the window and the per-anchor newest-sample selection, so this
	// arm hands it one row per stored exp-histogram sample instead.
	if ctx.inRangeVector {
		value, err := histogramValueExpr(c, s, ctx)
		if err != nil {
			return nil, err
		}
		return lowerHistogramValueFnPerSample(vs, value, s, ctx), nil
	}

	value, err := histogramLatestValueExpr(c, s, ctx)
	if err != nil {
		return nil, err
	}

	// An absolute `@` pins one window for the whole query, so it is
	// evaluated once and broadcast over the grid.
	if gridShape == gridBroadcast {
		inner, err := lowerHistogramValueFnInstant(c, vs, value, s, ctx)
		if err != nil {
			return nil, err
		}
		return broadcastHistogramAtPin(inner, s, ctx), nil
	}
	return lowerHistogramValueFnInstant(c, vs, value, s, ctx)
}

// lowerHistogramValueFnInstant is the instant-mode lowering for the
// native-histogram value functions: one row per series over the newest
// sample within the selector's anchor. It is also the pinned-`@` half of
// the range-mode split, which is why it is a named sibling of
// lowerHistogramValueFnRange rather than the tail of the dispatcher.
func lowerHistogramValueFnInstant(
	c *parser.Call,
	vs *parser.VectorSelector,
	value chplan.Expr,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	// Instant mode: aggregate the filtered exp-hist scan with
	// argMax(<col>, TimeUnix) GROUP BY Attributes so the value math
	// reads the newest sample per series, then surface now64(9) as the
	// instant eval anchor. Without the aggregation the bare scan emits
	// every historical sample per series.
	scan := &chplan.Scan{Roles: metricScanRoles(s, s.ExpHistogramTable), Table: s.ExpHistogramTable}
	pred := expHistogramSelectorPredicate(vs, s, ctx)
	pred, err := andInstantWindow(pred, vs, s.TimestampColumn, ctx)
	if err != nil {
		return nil, err
	}
	var input chplan.Node = scan
	if pred != nil {
		input = &chplan.Filter{Input: scan, Predicate: pred}
	}

	// Identical collapse to the quantile paths' — share it rather than
	// re-deriving the group key, so the canonicalisation it applies can
	// never be true on one path and forgotten on the other.
	aggs, guardNameDrop := histogramValueFnAggs(c, vs, s)
	agg := latestSampleAgg(input, aggs, s)
	if guardNameDrop {
		agg = subqueryNameCollisionFilter(agg, s, ctx)
	}

	return &chplan.Project{
		Roles: metricRoles(s),
		Input: agg,
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: chplan.NowNano(), Alias: s.TimestampColumn},
			{Expr: value, Alias: s.ValueColumn},
		},
	}, nil
}

// lowerHistogramValueFnPerSample is the subquery-inner lowering for the
// native-histogram value functions: one output row per stored
// exp-histogram sample, carrying that sample's OWN TimeUnix.
//
// It differs from the instant and range shapes in the two things it
// deliberately omits, both of which the enclosing Identity RangeWindow
// already performs and neither of which is idempotent:
//
//   - no instant-window predicate — the wrapper filters each anchor's
//     own lookback window, and a second anchor-relative bound here would
//     be the request anchor's window, not the subquery anchor's;
//   - no argMax(<col>, TimeUnix) collapse — collapsing to the newest
//     sample per series before the wrapper runs would leave every
//     subquery anchor selecting from a single row.
//
// The value math is unchanged: histogramValueExpr reads schema-canonical
// column names, which the raw scan supplies directly (the collapse paths
// only alias them back to those same names).
func lowerHistogramValueFnPerSample(
	vs *parser.VectorSelector,
	value chplan.Expr,
	s schema.Metrics,
	ctx lowerCtx,
) chplan.Node {
	var input chplan.Node = &chplan.Scan{Roles: metricScanRoles(s, s.ExpHistogramTable), Table: s.ExpHistogramTable}
	if pred := expHistogramSelectorPredicate(vs, s, ctx); pred != nil {
		input = &chplan.Filter{Input: input, Predicate: pred}
	}
	// Each inner step is an instant selection, so a stale-marker row is
	// carried as the encoded marker, which the enclosing subquery drops at
	// the steps it wins (see [subqueryIdentityEncodesStaleMarker]).
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: input,
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
			{Expr: staleMarkerValueExpr(value, histogramInstantStaleMode(s), s), Alias: s.ValueColumn},
		},
	}
}

// lowerHistogramValueFnHistogramValuedArg is lowerHistogramValueFn's own
// "try the HISTOGRAM-VALUED retry" opt-in, factored out of that function's
// non-bare-selector branch to keep it a single flat check — mirroring the
// `if node, ok, err := lowerExpHistogramArgAsCanonicalFloat(...); ok { … }`
// shape every float-only wrapper in this package already uses at its own
// callsite (e.g. lowerInstantFn in instant_fns.go) — rather than nesting
// the match/error/shape checks inline, which golangci-lint's nestif gate
// flags past a threshold. matched=false leaves the caller's own
// float-pipeline fallback untouched.
func lowerHistogramValueFnHistogramValuedArg(
	c *parser.Call,
	arg parser.Expr,
	s schema.Metrics,
	ctx lowerCtx,
) (node chplan.Node, matched bool, err error) {
	hist, matched, err := lowerExpHistogramValuedShape(arg, s, ctx)
	if !matched {
		// A mixed float/histogram `or` argument (cerberus issue #2618) —
		// see histogram_native_mixed_or_value_fn.go's own doc for why
		// reference's "skip every non-histogram row" rule composes by
		// reducing to just the mixed shape's histogram partition.
		b, ok := mixedOrHistogramValuedArg(arg, s, ctx)
		if !ok {
			return nil, false, nil
		}
		hist, err = lowerWithBespokeMixedOperandPolicy(mixedHistogramValueFamily, mixedOperandAdmission, func() (chplan.Node, error) {
			return lowerMixedOrHistogramValuedArg(b, s, ctx)
		})
	}
	if err != nil {
		return nil, true, err
	}
	// SampleKind, not a *chplan.HistogramProjection type assertion: a
	// set-op operand (histogram_native_set_op.go) answers histogram-valued
	// as a *chplan.VectorSetOp with Histogram=true, publishing the
	// identical nine-column contract under a different node type, and
	// the schema classifier is the shared validation of that histogram
	// contract across every such producer
	// (mirrors lowerExpHistogramCountOrGroupOverPlan's identical check).
	if kind := hist.RowType().SampleKind(); kind != chplan.SampleKindHistogram {
		return nil, true, fmt.Errorf("promql: internal invariant violated: exp-histogram lowering produced %s sample kind (%T), want histogram", kind, hist)
	}
	node, err = lowerHistogramValueFnOverProjection(c, hist, s, ctx)
	return node, true, err
}

// lowerHistogramValueFnOverProjection is the nested-argument counterpart
// to lowerHistogramValueFnInstant / lowerHistogramValueFnRange: hp is an
// ALREADY-lowered histogram-valued plan (sum()/avg()/rate()/a
// histogram-histogram binop/a set-op/…), whose own lowering already
// resolved instant-vs-range mode, the newest-sample collapse, and (for a
// merging shape) the cross-series distribution add. Every
// [chplan.HistogramRowShape] producer (HistogramProjection, a
// Histogram-flagged VectorSetOp, …) publishes its nine structural
// columns under the FIXED chplan.Histogram*Column aliases rather than
// the schema's own raw column names (see chsql's emitHistogramProjection
// / emitVectorSetOp) — so histogramValueExpr's column references must
// resolve against [histogramProjectionSchema], not s itself, or they'd
// name columns hp never publishes. MetricName/Attributes/Timestamp/Value
// stay under s's own names: those come from hp's GroupByAliases, which
// every histogram-valued lowering threads from the ORIGINAL schema
// unchanged (see nativeHistogramProjection).
func lowerHistogramValueFnOverProjection(
	c *parser.Call,
	hp chplan.Node,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Node, error) {
	value, err := histogramValueExpr(c, storedThresholdSchema(histogramProjectionSchema(s), s), ctx)
	if err != nil {
		return nil, err
	}
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: hp,
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
			{Expr: value, Alias: s.ValueColumn},
		},
	}, nil
}

// histogramValueLatestAggs renders the per-series newest-sample
// selection shared by the instant and range value-fn paths: one
// argMax(<col>, TimeUnix) per exp-histogram column the value math
// reads, each aliased back to its schema-canonical name so
// histogramValueExpr's column references resolve unchanged.
//
// The column set is the union read across all six value functions
// (Count/Sum for count/sum/avg, plus Scale/ZeroCount/Positive &
// Negative Offset+BucketCounts for the stddev/stdvar variance and the
// histogram_fraction rank walk). histogram_fraction's scalar bounds
// (args 0/1) are not exp-hist columns and stay inside
// histogramValueExpr.
func histogramValueLatestAggs(s schema.Metrics) []chplan.AggFunc {
	cols := []string{
		s.CountColumn,
		s.SumColumn,
		s.ScaleColumn,
		s.ZeroCountColumn,
		s.PositiveOffsetColumn,
		s.PositiveBucketCountsColumn,
		s.NegativeOffsetColumn,
		s.NegativeBucketCountsColumn,
	}
	if s.ZeroThresholdColumn != "" {
		cols = append(cols, s.ZeroThresholdColumn)
	}
	aggs := make([]chplan.AggFunc, 0, len(cols))
	for _, col := range cols {
		aggs = append(aggs, chplan.AggFunc{
			Fn: chplan.FnArgMax,
			Args: []chplan.Expr{
				&chplan.ColumnRef{Name: col},
				&chplan.ColumnRef{Name: s.TimestampColumn},
			},
			Alias: col,
		})
	}
	return aggs
}

// lowerHistogramValueFnRange builds the range-mode plan tree for a
// native-histogram value function over a bare exp-hist VectorSelector.
//
// It reuses the single-pass bounded sample-side fan-out
// (buildHistogramBucketFanout) shared with the histogram-quantile range
// paths, collapsing the newest exp-hist sample per (series, anchor) via
// argMax(<col>, TimeUnix) GROUP BY [anchor_ts, Attributes], then
// projects the value math with anchor_ts surfaced as TimeUnix.
//
// Plan shape (in chsql output order):
//
//	Project [MetricName='', Attributes, anchor_ts AS TimeUnix, Value]
//	  RangeBucketFanout groupBy=[Attributes] funcs=[argMax(<col>, TimeUnix)…]
//	    Filter(Scan, <matchers>)
//
// bounds are the columns value reads beside the fan-out's own
// ([histogramRangeValueExpr]), computed in a projection of their own between
// the two.
func lowerHistogramValueFnRange(
	c *parser.Call,
	vs *parser.VectorSelector,
	value chplan.Expr,
	bounds []chplan.Projection,
	s schema.Metrics,
	ctx lowerCtx,
) chplan.Node {
	scan := &chplan.Scan{Roles: metricScanRoles(s, s.ExpHistogramTable), Table: s.ExpHistogramTable}
	pred := expHistogramSelectorPredicate(vs, s, ctx)
	anchorRef := &chplan.ColumnRef{Name: stepGridAnchorColumn}

	aggs, guardNameDrop := histogramValueFnAggs(c, vs, s)
	agg := buildLatestHistogramBucketFanout(
		scan, pred, nil, windowFor(vs, ctx.lookback()),
		[]chplan.Expr{histogramIdentityExpr(s)},
		[]string{s.AttributesColumn},
		aggs, s, ctx,
	)
	if guardNameDrop {
		agg = subqueryNameCollisionFilter(agg, s, ctx)
	}
	if len(bounds) > 0 {
		columns := []chplan.Projection{
			{Expr: anchorRef, Alias: stepGridAnchorColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
		}
		for _, latest := range histogramValueFnLatestAggs(c, s) {
			columns = append(columns, chplan.Projection{Expr: &chplan.ColumnRef{Name: latest.Alias}, Alias: latest.Alias})
		}
		agg = &chplan.Project{Input: agg, Projections: append(columns, bounds...)}
	}

	return &chplan.Project{
		Roles: metricRoles(s),
		Input: agg,
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: anchorRef, Alias: s.TimestampColumn},
			{Expr: value, Alias: s.ValueColumn},
		},
	}
}

// histogramValueFnAggs returns the newest-sample aggregates a
// native-histogram function's collapse of selector vs publishes, and
// whether they count its names. A selector with no pinned name may select
// several native histograms; the collapse keyed on the label set alone
// would merge two of them that differ only by name into one sample, where
// Prometheus refuses the two series the function's dropped `__name__`
// lands on one label set ([subqueryNameCollisionFilter]).
func histogramValueFnAggs(c *parser.Call, vs *parser.VectorSelector, s schema.Metrics) ([]chplan.AggFunc, bool) {
	return withNameCollisionAgg(histogramValueFnLatestAggs(c, s), vs, s)
}

// withNameCollisionAgg is aggs with the count of names where vs pins none,
// and whether it was added.
func withNameCollisionAgg(aggs []chplan.AggFunc, vs *parser.VectorSelector, s schema.Metrics) ([]chplan.AggFunc, bool) {
	if !hasUnpinnedMetricNameMatcher(vs.LabelMatchers) {
		return aggs, false
	}
	return append(slices.Clone(aggs), subqueryNameCollisionAgg(s)), true
}

// histogramValueFnLatestAggs is [histogramValueLatestAggs] as c's value reads
// it. histogram_fraction reads of Sum only whether it is NaN, and takes it as
// the sign of Count: a newest-sample state of its own for Sum, one for each
// series and step, would be held for one bit.
func histogramValueFnLatestAggs(c *parser.Call, s schema.Metrics) []chplan.AggFunc {
	aggs := histogramValueLatestAggs(s)
	if c.Func.Name != histogramFractionFn {
		return aggs
	}
	aggs = slices.DeleteFunc(aggs, func(agg chplan.AggFunc) bool { return agg.Alias == s.SumColumn })
	for i, agg := range aggs {
		if agg.Alias == s.CountColumn {
			count := func() chplan.Expr { return hvFloat(hvCol(s.CountColumn)) }
			aggs[i].Args = []chplan.Expr{
				hvCall(chplan.FnIf, isNaNExpr(hvCol(s.SumColumn)), hvSub(hvLit(0), count()), count()),
				&chplan.ColumnRef{Name: s.TimestampColumn},
			}
		}
	}
	return aggs
}

// histogramLatestValueExpr is [histogramValueExpr] over the columns
// [histogramValueFnLatestAggs] publishes.
func histogramLatestValueExpr(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Expr, error) {
	if c.Func.Name != histogramFractionFn {
		return histogramValueExpr(c, s, ctx)
	}
	lowerE, upperE, err := histogramFractionBounds(c, s, ctx)
	if err != nil {
		return nil, err
	}
	return histogramFractionExpr(s, lowerE, upperE, latestFractionCount(s)), nil
}

// perSampleFractionMinSteps is how many steps of the grid a sample's lookback
// window must cover for a range histogram_fraction to be computed over the
// samples ([lowerHistogramFractionPerSampleRange]) rather than over each
// step's newest one. Computing it over a sample costs about what carrying its
// buckets through three steps' newest-sample states does, so from three
// steps on the samples are the cheaper side however often a series is
// scraped, and below that only where scrapes are as rare as steps.
const perSampleFractionMinSteps = 3

// lowerHistogramFractionPerSampleRange is the range-mode lowering of a
// histogram_fraction() whose bounds are the same at every step:
//
//	Project [MetricName='', Attributes, anchor_ts AS TimeUnix, Value]
//	  RangeBucketFanout groupBy=[Attributes] funcs=[argMax(Value, TimeUnix)…]
//	    Project [TimeUnix, <identity columns>, value AS Value]
//	      Filter(Scan, <matchers>)
//
// The value is then a function of the sample alone, so it is computed once a
// sample, and the newest-sample state of a series and step holds one number
// rather than the histogram's bucket arrays.
func lowerHistogramFractionPerSampleRange(vs *parser.VectorSelector, value chplan.Expr, s schema.Metrics, ctx lowerCtx) chplan.Node {
	scan := &chplan.Scan{Roles: metricScanRoles(s, s.ExpHistogramTable), Table: s.ExpHistogramTable}
	aggs, guardNameDrop := withNameCollisionAgg([]chplan.AggFunc{latestArgMax(s.ValueColumn, s)}, vs, s)
	aggs = withStaleLatestAgg(aggs, s)
	groupBy := canonicalGroupKeyExprs([]chplan.Expr{histogramIdentityExpr(s)}, s)

	rows := closeRangeBucketFanoutInput(
		histogramBucketFanoutRows(scan, expHistogramSelectorPredicate(vs, s, ctx), nil, s),
		s.TimestampColumn, groupBy, aggs,
	)
	for i, projection := range rows.Projections {
		if projection.Alias == s.ValueColumn {
			rows.Projections[i].Expr = value
		}
	}
	latest := dropStaleLatestHistograms(
		rangeBucketFanoutOver(rows, windowFor(vs, ctx.lookback()), groupBy, []string{s.AttributesColumn}, aggs, s, ctx), s,
	)
	if guardNameDrop {
		latest = subqueryNameCollisionFilter(latest, s, ctx)
	}
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: latest,
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: stepGridAnchorColumn}, Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
		},
	}
}

// histogramValueExpr builds the per-row Value expression for one of
// the six native-histogram value functions.
func histogramValueExpr(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Expr, error) {
	countF := hvFloat(hvCol(s.CountColumn))
	sum := hvCol(s.SumColumn)
	mean := hvDiv(sum, countF)

	switch c.Func.Name {
	case "histogram_count":
		return countF, nil
	case "histogram_sum":
		return sum, nil
	case "histogram_avg":
		return mean, nil
	case "histogram_stddev":
		return hvCall(chplan.FnSqrt, histogramVarianceExpr(s, mean, countF)), nil
	case "histogram_stdvar":
		return histogramVarianceExpr(s, mean, countF), nil
	case "histogram_fraction":
		lowerE, upperE, err := histogramFractionBounds(c, s, ctx)
		if err != nil {
			return nil, err
		}
		return histogramFractionExpr(s, lowerE, upperE, storedFractionCount(s)), nil
	}
	return nil, fmt.Errorf("promql: %s is not a native-histogram value function", c.Func.Name)
}

// Columns [histogramRangeValueExpr] publishes the bounds a step computes under.
const (
	fractionLowerAlias = "_cerb_hf_lower"
	fractionUpperAlias = "_cerb_hf_upper"
)

// histogramRangeValueExpr is [histogramValueExpr] over the step grid's rows,
// and the columns it reads beside a histogram's own: each bound of a
// histogram_fraction that a step computes. The walk reads a bound many times
// over, and ClickHouse analyses an expression at every place it is written
// out, so the value reads such a bound by name.
func histogramRangeValueExpr(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Expr, []chplan.Projection, error) {
	if c.Func.Name != histogramFractionFn {
		value, err := histogramValueExpr(c, s, ctx)
		return value, nil, err
	}
	lowerE, upperE, err := histogramFractionBounds(c, s, ctx.withStepGridAnchor())
	if err != nil {
		return nil, nil, err
	}
	var computed []chplan.Projection
	for _, bound := range []struct {
		expr  *chplan.Expr
		alias string
	}{{&lowerE, fractionLowerAlias}, {&upperE, fractionUpperAlias}} {
		if _, literal := (*bound.expr).(*chplan.LitFloat); !literal {
			computed = append(computed, chplan.Projection{Expr: *bound.expr, Alias: bound.alias})
			*bound.expr = hvCol(bound.alias)
		}
	}
	return histogramFractionExpr(s, lowerE, upperE, latestFractionCount(s)), computed, nil
}

// histogramFractionBounds lowers histogram_fraction's two scalar bounds.
func histogramFractionBounds(c *parser.Call, s schema.Metrics, ctx lowerCtx) (lowerE, upperE chplan.Expr, err error) {
	if lowerE, err = histogramFractionBound(c.Args[0], s, ctx); err != nil {
		return nil, nil, err
	}
	if upperE, err = histogramFractionBound(c.Args[1], s, ctx); err != nil {
		return nil, nil, err
	}
	return lowerE, upperE, nil
}

// histogramFractionBound lowers one of histogram_fraction's scalar
// bounds: literal trees fold; computed scalars bind via lowerScalarArg.
func histogramFractionBound(e parser.Expr, s schema.Metrics, ctx lowerCtx) (chplan.Expr, error) {
	if v, ok := tryScalarLiteral(e); ok {
		return &chplan.LitFloat{V: v}, nil
	}
	return lowerScalarArg(e, s, ctx)
}

// histogramVarianceExpr renders the bucket-midpoint variance estimate
// (reference histogramVariance, promql/functions.go):
//
//	( Σ_pos c_i·(√base^(2(PO+i)-1) − mean)²
//	+ Σ_neg c_i·(−√base^(2(NO+i)-1) − mean)²
//	+ ZeroCount·(0 − mean)² ) / Count
//
// i is arrayEnumerate's 1-based index, so the absolute bucket index k of
// element i is Offset + i − 1 and the geometric midpoint of the
// standard exponential bucket (base^k, base^(k+1)] is the root of its two
// bounds' product base^(2k+1), infinite as the reference's is where that
// product overflows, which base^(k+0.5) does not. An empty
// bucket adds nothing, as the reference skips it: beside an infinite
// mean, 0·(m − mean)² would be NaN.
//
// The deviations m − mean are an array of their own, so the midpoint is
// computed once per bucket and written once.
func histogramVarianceExpr(s schema.Metrics, mean, countF chplan.Expr) chplan.Expr {
	weighted := func(count func() chplan.Expr, deviation chplan.Expr) chplan.Expr {
		return hvCall(chplan.FnIf, hvBin(chplan.OpEq, count(), &chplan.LitInt{V: 0}), hvLit(0), hvMul(hvFloat(count()), hvMul(deviation, deviation)))
	}
	sumSide := func(bucketsCol, offsetCol string, negate bool) chplan.Expr {
		doubled := hvMul(hvLit(2), hvAdd(hvCol(offsetCol), hvBare("i")))
		mid := hvCall(chplan.FnSqrt, hvPow(hvBase(s), hvSub(doubled, hvLit(1))))
		if negate {
			mid = hvSub(hvLit(0), mid)
		}
		deviations := hvCall(chplan.FnArrayMap,
			&chplan.Lambda{Params: []string{"i"}, Body: hvSub(mid, mean)},
			hvCall(chplan.FnArrayEnumerate, hvCol(bucketsCol)))
		return hvCall(chplan.FnArraySum, hvCall(chplan.FnArrayMap,
			&chplan.Lambda{
				Params: []string{"c", "d"},
				Body:   weighted(func() chplan.Expr { return hvBare("c") }, hvBare("d")),
			},
			hvCol(bucketsCol), deviations))
	}
	zero := weighted(func() chplan.Expr { return hvCol(s.ZeroCountColumn) }, mean)
	total := hvAdd(hvAdd(sumSide(s.PositiveBucketCountsColumn, s.PositiveOffsetColumn, false),
		sumSide(s.NegativeBucketCountsColumn, s.NegativeOffsetColumn, true)), zero)
	return hvDiv(total, countF)
}

// Names the lambda parameters and bindings histogramFractionExpr's rank
// walk reads.
const (
	fractionValueParam     = "_hf_v"
	fractionPosLenParam    = "_hf_pl"
	fractionNegLenParam    = "_hf_nl"
	fractionLocatedParam   = "_hf_w"
	fractionLowerParam     = "_hf_lo"
	fractionUpperParam     = "_hf_up"
	fractionEstimateParam  = "_hf_e"
	fractionBoundsParam    = "_hf_b"
	fractionShiftParam     = "_hf_s"
	fractionRungParam      = "_hf_r"
	fractionLogArgParam    = "_hf_x"
	fractionLowerRankIndex = 1
	fractionUpperRankIndex = 2
)

// fractionBoundWindow is how many bounds the rank walk reads around its
// estimate e of v's bucket: indices e-1 through e+2, so the bucket settled
// one index either side of the estimate has both its bounds among them.
// The bound past the ladder's last follows.
const fractionBoundWindow = 4

// The fields of the tuple [fractionLocateExpr] answers, 1-based.
const (
	locatedPlace = iota + 1
	locatedShare
)

// fractionCount is what [histogramFractionExpr] reads of a histogram beside
// its buckets: its Count, and whether its Sum is NaN.
type fractionCount struct{ count, nanSum chplan.Expr }

// storedFractionCount reads both off a histogram's own columns.
func storedFractionCount(s schema.Metrics) fractionCount {
	return fractionCount{count: hvFloat(hvCol(s.CountColumn)), nanSum: isNaNExpr(hvCol(s.SumColumn))}
}

// latestFractionCount reads both off the signed Count
// [histogramValueFnLatestAggs] publishes. An empty histogram's has no sign,
// and answers NaN whatever its Sum is.
func latestFractionCount(s schema.Metrics) fractionCount {
	return fractionCount{
		count:  hvCall(chplan.FnAbs, hvCol(s.CountColumn)),
		nanSum: hvBin(chplan.OpLt, hvCol(s.CountColumn), hvLit(0)),
	}
}

// histogramFractionExpr renders HistogramFraction's
// (R(upper) − R(lower)) / Count with the reference's guard order:
// Count = 0 or NaN bound → NaN; lower >= upper → 0. Both ranks clamp to the
// observations the histogram's buckets account for: Count, except that a NaN
// Sum marks observations Count holds and no bucket does, and the reference
// then clamps to the buckets' own total. The divisor is Count either way.
//
// Each bound is first located in the bucket walk ([fractionLocateExpr]) in
// one map over [lower, upper] whose lambdas read only per-row scalars; the
// ranks then read the bucket arrays in the one binding they share. ClickHouse
// copies every array column a lambda body reads once per element of the
// array it maps over, so a bucket array read inside the locating chain's
// nested bindings would be copied at every level.
//
// The guards read the bounds as parameters of the lambda the ranks are read
// in, so the lambda is the same whatever the bounds are.
func histogramFractionExpr(s schema.Metrics, lowerE, upperE chplan.Expr, read fractionCount) chplan.Expr {
	countF := read.count
	pLen := hvCall(chplan.FnToInt64, hvCall(chplan.FnLength, hvCol(s.PositiveBucketCountsColumn)))
	nLen := hvCall(chplan.FnToInt64, hvCall(chplan.FnLength, hvCol(s.NegativeBucketCountsColumn)))
	located := hvCall(chplan.FnArrayMap,
		&chplan.Lambda{
			Params: []string{fractionValueParam, fractionPosLenParam, fractionNegLenParam},
			Body:   fractionLocateExpr(s, hvBare(fractionValueParam), hvBare(fractionPosLenParam), hvBare(fractionNegLenParam)),
		},
		hvCall(chplan.FnArray, lowerE, upperE),
		hvCall(chplan.FnArray, pLen, chplan.CloneExpr(pLen)),
		hvCall(chplan.FnArray, nLen, chplan.CloneExpr(nLen)))
	// The running counts of the reference's walk, which passes the negative
	// buckets most negative first, then the zero bucket, then the positive
	// ones, summed in that order. negatives[i] counts the first i buckets and
	// positives[j] every bucket before positive bucket j, so its last element
	// counts them all. One array over the whole walk would be held beside both
	// ladders for every row of a block.
	negatives := func() chplan.Expr {
		return hvCall(chplan.FnArrayCumSum, hvCall(chplan.FnArrayReverse, hvCol(s.NegativeBucketCountsColumn)))
	}
	positives := func() chplan.Expr {
		return hvCall(chplan.FnArrayCumSum, hvCall(chplan.FnArrayPushFront, hvCol(s.PositiveBucketCountsColumn),
			hvAdd(hvSubscript(negatives(), chplan.CloneExpr(nLen)), hvCol(s.ZeroCountColumn))))
	}
	accounted := hvCall(chplan.FnIf, read.nanSum,
		hvFloat(hvSubscript(positives(), hvAdd(chplan.CloneExpr(pLen), hvInt(1)))),
		countF)
	// rank is the rank the walk assigns the bound at: the count of the
	// buckets it passes before reaching the bound, plus the share of the
	// bucket the bound falls inside that lies below it, or every accounted
	// observation when the walk ends without reaching the bound.
	rank := func(at int64) chplan.Expr {
		field := func(i int64) chplan.Expr {
			return hvCall(chplan.FnTupleElement, hvSubscript(hvBare(fractionLocatedParam), hvInt(at)), hvInt(i))
		}
		place := func() chplan.Expr { return field(locatedPlace) }
		passed := hvFloat(hvCall(chplan.FnIf, hvBin(chplan.OpGt, place(), hvInt(0)),
			hvSubscript(positives(), place()),
			hvSubscript(negatives(), hvAdd(chplan.CloneExpr(nLen), place()))))
		inside := hvFloat(hvCall(chplan.FnMultiIf,
			hvBin(chplan.OpGt, place(), hvInt(0)), hvSubscript(hvCol(s.PositiveBucketCountsColumn), place()),
			hvBin(chplan.OpLt, place(), hvInt(0)), hvSubscript(hvCol(s.NegativeBucketCountsColumn), hvSub(hvInt(0), place())),
			hvCol(s.ZeroCountColumn)))
		return hvCall(chplan.FnLeast, chplan.CloneExpr(accounted),
			hvCall(chplan.FnIf, hvBin(chplan.OpGt, place(), chplan.CloneExpr(pLen)),
				hvLit(math.Inf(1)),
				hvAdd(passed, hvMul(inside, field(locatedShare)))))
	}
	frac := hvDiv(hvSub(rank(fractionUpperRankIndex), rank(fractionLowerRankIndex)), countF)
	lower, upper := hvBare(fractionLowerParam), hvBare(fractionUpperParam)
	return chplan.BindExprs(
		[]string{fractionLocatedParam, fractionLowerParam, fractionUpperParam},
		[]chplan.Expr{located, lowerE, upperE},
		&chplan.FuncCall{
			Fn: chplan.FnMultiIf,
			Args: []chplan.Expr{
				hvOr(hvBin(chplan.OpEq, countF, hvLit(0)), hvOr(isNaNExpr(lower), isNaNExpr(upper))),
				&chplan.LitFloat{V: math.NaN()},
				hvBin(chplan.OpGe, lower, upper),
				hvLit(0),
				frac,
			},
		},
	)
}

// fractionLocateExpr locates the value v in the reference's bucket walk over
// ladders of pLen positive and nLen negative buckets: the negative buckets
// most negative first, then the zero bucket when it holds observations, then
// the positive buckets. The walk stops at the first bucket whose lower bound
// is at or above v or that holds v strictly inside. The answer is the tuple
// (place, share): that bucket's place counted from the zero bucket, -j for
// negative bucket j, 0 for the zero bucket and j for positive bucket j, or
// pLen+1 where the walk ends without reaching v, and the share of the bucket below v as Bucket.FractionBelow computes it, 0 where v
// lies at or below the bucket.
//
// v is looked up on its side's ladder, the positive one for v > 0 and the
// negative one over |v| otherwise. Negative bucket j spans
// [-bound(NegativeOffset+j+1), -bound(NegativeOffset+j)) and positive
// bucket j spans (bound(PositiveOffset+j), bound(PositiveOffset+j+1)],
// each bound the reference's own ([chplan.ExponentialBoundExpr]). The rung of
// v is k less the ladder's offset, k the index of the bucket v lies in,
// and negative where no bucket reaches down to v.
//
// k is the last index with bound(k) < v on the positive side and with
// bound(k) <= |v| on the negative one: the walk passes every bucket before
// it, and the next one starts at or above v. That the bounds repeat, as they
// do where several indices round to one subnormal, to 0 or to +Inf, does not
// change it.
//
// The ladder is read at the bound past its last and the four bounds around
// e = floor(log2|v|·2^Scale), which lies within one index of k; k is settled
// against those bounds. Below the smallest normal float64, where an index
// rounds to the nearest unit in the last place, the first index to reach |v|
// is the first past half a unit under it, and the first to pass it the first
// past half a unit over it, so the estimate reads the log2 of that.
//
// The share reads the bounds' and |v|'s log2 computed as Go computes them
// ([chplan.GoLog2Expr]), unless the bound nearer zero underflowed to 0: such
// a bucket touches zero, and the reference interpolates it linearly. Where
// the schema stores a zero threshold, a bound nearer zero that lies inside
// the zero bucket is moved out to the threshold, as the reference's bucket
// iterator moves it. Every bound comes out of one map over its indices and
// every log2 out of another, so each mirror renders once.
func fractionLocateExpr(s schema.Metrics, v, pLen, nLen chplan.Expr) chplan.Expr {
	val := func() chplan.Expr { return chplan.CloneExpr(v) }
	positive := func() chplan.Expr { return hvBin(chplan.OpGt, val(), hvLit(0)) }
	mag := func() chplan.Expr { return hvCall(chplan.FnAbs, val()) }
	offset := func() chplan.Expr {
		return hvCall(chplan.FnIf, positive(),
			hvCall(chplan.FnToInt64, hvCol(s.PositiveOffsetColumn)),
			hvCall(chplan.FnToInt64, hvCol(s.NegativeOffsetColumn)))
	}
	length := func() chplan.Expr {
		return hvCall(chplan.FnIf, positive(), chplan.CloneExpr(pLen), chplan.CloneExpr(nLen))
	}

	// e estimates k with ClickHouse's own log2, clamped into the indices
	// one past each end of the ladder. An infinite |v| is located at the first
	// index past the largest finite bound.
	units := hvMul(hvMul(mag(), hvLit(subnormalUnitsRoot)), hvLit(subnormalUnitsRoot))
	estimate := hvCall(chplan.FnToInt64, hvCall(chplan.FnFloor, hvMul(
		hvCall(chplan.FnIf,
			hvBin(chplan.OpLt, mag(), hvLit(smallestNormalFloat64)),
			hvSub(hvCall(chplan.FnLog2, hvAdd(units, hvCall(chplan.FnIf, positive(), hvLit(-halfUnit), hvLit(halfUnit)))), hvLit(subnormalUnitsLog2)),
			hvCall(chplan.FnLeast, hvCall(chplan.FnLog2, mag()), hvLit(pastFiniteLog2))),
		hvPow(hvLit(2), hvFloat(hvCol(s.ScaleColumn))),
	)))
	e := func() chplan.Expr { return hvBare(fractionEstimateParam) }
	clampedEstimate := hvCall(chplan.FnGreatest, hvSub(offset(), hvInt(1)), hvCall(chplan.FnLeast, hvAdd(offset(), length()), estimate))

	// bounds = [bound(e-1), bound(e), bound(e+1), bound(e+2), bound(offset+length)].
	indices := make([]chplan.Expr, 0, fractionBoundWindow+1)
	for d := int64(-1); d < fractionBoundWindow-1; d++ {
		indices = append(indices, hvAdd(e(), hvInt(d)))
	}
	indices = append(indices, hvAdd(offset(), length()))
	boundsExpr := chplan.ExponentialBoundsExpr(indices, func() chplan.Expr { return hvCol(s.ScaleColumn) })
	bound := func(i chplan.Expr) chplan.Expr { return hvSubscript(hvBare(fractionBoundsParam), i) }
	const (
		atEstimate     = 2 // bound(e)
		pastEstimate   = 3 // bound(e+1)
		ladderPastLast = fractionBoundWindow + 1
	)
	reaches := func(at int64) chplan.Expr {
		return hvCall(chplan.FnIf, positive(),
			hvBin(chplan.OpGe, bound(hvInt(at)), mag()),
			hvBin(chplan.OpGt, bound(hvInt(at)), mag()))
	}
	shift := hvCall(chplan.FnMultiIf,
		reaches(atEstimate), hvInt(-1),
		reaches(pastEstimate), hvInt(0),
		hvInt(1))
	sh := func() chplan.Expr { return hvBare(fractionShiftParam) }
	// The settled bucket's bounds sit at positions shift+2 and shift+3 of
	// bounds; logs holds their log2 and |v|'s.
	clamped := func(b func() chplan.Expr) chplan.Expr { return thresholdClampedExpr(s, b) }
	nearer := func() chplan.Expr { return bound(hvAdd(sh(), hvInt(atEstimate))) }
	farther := func() chplan.Expr { return bound(hvAdd(sh(), hvInt(pastEstimate))) }
	logs := hvCall(chplan.FnArrayMap,
		&chplan.Lambda{Params: []string{fractionLogArgParam}, Body: chplan.GoLog2Expr(hvBare(fractionLogArgParam))},
		hvCall(chplan.FnArray, clamped(nearer), farther(), mag()))
	const logsParam = "_hf_l"
	logAt := func(i int64) chplan.Expr { return hvSubscript(hvBare(logsParam), hvInt(i)) }
	const logLower, logUpper, logV = 1, 2, 3
	below := hvDiv(hvSub(logAt(logV), logAt(logLower)), hvSub(logAt(logUpper), logAt(logLower)))
	k := hvAdd(e(), sh())
	// The part of the bucket's width below v, linear in v where the bucket
	// touches zero. A bucket ending at v, as one reaching +Inf does, holds its
	// whole width below it.
	share := hvCall(chplan.FnMultiIf,
		hvBin(chplan.OpEq, mag(), farther()), hvLit(1),
		hvBin(chplan.OpEq, nearer(), hvLit(0)),
		hvDiv(hvCall(chplan.FnIf, positive(), mag(), hvSub(farther(), mag())), farther()),
		positive(), below,
		hvSub(hvLit(1), chplan.CloneExpr(below)))
	// passesWhole reports that the bucket ends at v or, moved out to the zero
	// threshold, past it. A negative bucket then lies wholly below v, and the
	// ladder does where it is the least negative one. A positive one, as every
	// one below it, then starts at or above v.
	passesWhole := func() chplan.Expr { return hvBin(chplan.OpLe, mag(), clamped(nearer)) }
	under := hvAnd(hvCall(chplan.FnNot, positive()), hvAnd(passesWhole(), hvBin(chplan.OpEq, chplan.CloneExpr(k), offset())))
	if s.ZeroThresholdColumn != "" {
		share = hvCall(chplan.FnIf, hvAnd(hvCall(chplan.FnNot, positive()), passesWhole()), hvLit(1), share)
		under = hvOr(under, hvAnd(positive(), passesWhole()))
	}
	rungExpr := hvCall(chplan.FnIf, under, hvInt(-1), hvSub(k, offset()))

	rung := func() chplan.Expr { return hvBare(fractionRungParam) }
	pastLast := func() chplan.Expr { return bound(hvInt(ladderPastLast)) }
	pLength := func() chplan.Expr { return chplan.CloneExpr(pLen) }
	nLength := func() chplan.Expr { return chplan.CloneExpr(nLen) }
	inNegative := func() chplan.Expr {
		return hvAnd(hvBin(chplan.OpGt, nLength(), hvInt(0)), hvAnd(hvCall(chplan.FnNot, positive()), hvBin(chplan.OpGe, rung(), hvInt(0))))
	}
	hasPositive := func() chplan.Expr { return hvBin(chplan.OpGt, pLength(), hvInt(0)) }
	holdsZeros := hvBin(chplan.OpGt, hvCol(s.ZeroCountColumn), hvInt(0))

	// v lies inside a bucket of its side's ladder, or past its last one.
	share = hvCall(chplan.FnIf,
		hvAnd(hvBin(chplan.OpGe, rung(), hvInt(0)), hvOr(positive(), hvBin(chplan.OpLt, mag(), pastLast()))),
		share, hvLit(0))

	// Without a stored threshold the zero bucket is the point 0. With one it
	// is the band [-threshold, threshold], narrowed to its observed half when
	// only one side has buckets, and v's share of it is linear.
	inZero := hvAnd(holdsZeros, hvCall(chplan.FnNot, positive()))
	if s.ZeroThresholdColumn != "" {
		zt := func() chplan.Expr { return hvFloat(hvCol(s.ZeroThresholdColumn)) }
		only := func(some, none func() chplan.Expr) chplan.Expr {
			return hvAnd(hvBin(chplan.OpEq, none(), hvInt(0)), hvBin(chplan.OpGt, some(), hvInt(0)))
		}
		zl := func() chplan.Expr {
			return hvCall(chplan.FnIf, only(pLength, nLength), hvLit(0), hvSub(hvLit(0), zt()))
		}
		zu := func() chplan.Expr { return hvCall(chplan.FnIf, only(nLength, pLength), hvLit(0), zt()) }
		inZero = hvAnd(holdsZeros, hvOr(hvBin(chplan.OpGt, zu(), val()), hvBin(chplan.OpGe, zl(), val())))
		zeroShare := hvCall(chplan.FnIf, hvBin(chplan.OpGe, zl(), val()), hvLit(0), hvDiv(hvSub(val(), zl()), hvSub(zu(), zl())))
		share = hvCall(chplan.FnIf, hvAnd(chplan.CloneExpr(inZero), hvCall(chplan.FnNot, inNegative())), zeroShare, share)
	}
	place := hvCall(chplan.FnMultiIf,
		inNegative(), hvCall(chplan.FnIf, hvBin(chplan.OpGe, mag(), pastLast()), hvSub(hvInt(0), nLength()), hvSub(hvInt(-1), rung())),
		inZero, hvInt(0),
		hvAnd(hasPositive(), hvOr(hvCall(chplan.FnNot, positive()), hvBin(chplan.OpLt, rung(), hvInt(0)))), hvInt(1),
		// The last bucket reaches past its last bound where that is +Inf.
		hvAnd(hasPositive(), hvOr(hvBin(chplan.OpLt, val(), pastLast()), hvBin(chplan.OpLt, rung(), hvSub(pLength(), hvInt(1))))),
		hvAdd(rung(), hvInt(1)),
		hvAdd(pLength(), hvInt(1)))
	return chplan.BindExpr(fractionEstimateParam, clampedEstimate,
		chplan.BindExpr(fractionBoundsParam, boundsExpr,
			chplan.BindExpr(fractionShiftParam, shift,
				chplan.BindExprs([]string{logsParam, fractionRungParam}, []chplan.Expr{logs, rungExpr},
					hvCall(chplan.FnTuple, place, share)))))
}

// The binary64 values [fractionLocateExpr] places |v| with:
// subnormalUnitsRoot² counts units in the last place of a subnormal, each
// 2^-subnormalUnitsLog2.
const (
	smallestNormalFloat64 = 0x1p-1022
	subnormalUnitsLog2    = 1074
	subnormalUnitsRoot    = 0x1p537
	halfUnit              = 0.5
	// pastFiniteLog2 is the log2 of the first power of two past the largest
	// finite float64.
	pastFiniteLog2 = 1024
)

// thresholdClampedExpr is the magnitude of a bucket's bound nearer zero as
// the reference's bucket iterator reports it: b, moved out to the zero
// threshold where it lies inside the zero bucket. A bound of 0 stays.
func thresholdClampedExpr(s schema.Metrics, b func() chplan.Expr) chplan.Expr {
	if s.ZeroThresholdColumn == "" {
		return b()
	}
	zt := hvFloat(hvCol(s.ZeroThresholdColumn))
	return hvCall(chplan.FnIf, hvAnd(hvBin(chplan.OpGt, b(), hvLit(0)), hvBin(chplan.OpLt, b(), zt)), chplan.CloneExpr(zt), b())
}

// hv* are terse constructors for the deeply-nested chplan.Expr trees
// the histogram value functions build. Local to this file by design —
// the rest of the package writes its (much shallower) trees longhand.
func hvCol(name string) chplan.Expr  { return &chplan.ColumnRef{Name: name} }
func hvBare(name string) chplan.Expr { return &chplan.BareIdent{Name: name} }
func hvLit(v float64) chplan.Expr    { return &chplan.LitFloat{V: v} }
func hvInt(v int64) chplan.Expr      { return &chplan.LitInt{V: v} }

func hvCall(fn chplan.Fn, args ...chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: fn, Args: args}
}

func hvFloat(e chplan.Expr) chplan.Expr { return hvCall(chplan.FnToFloat64, e) }

func hvBin(op chplan.BinaryOp, l, r chplan.Expr) chplan.Expr {
	return &chplan.Binary{Op: op, Left: l, Right: r}
}

func hvAdd(l, r chplan.Expr) chplan.Expr { return hvBin(chplan.OpAdd, l, r) }
func hvSub(l, r chplan.Expr) chplan.Expr { return hvBin(chplan.OpSub, l, r) }
func hvMul(l, r chplan.Expr) chplan.Expr { return hvBin(chplan.OpMul, l, r) }
func hvDiv(l, r chplan.Expr) chplan.Expr { return hvBin(chplan.OpDiv, l, r) }
func hvOr(l, r chplan.Expr) chplan.Expr  { return hvBin(chplan.OpOr, l, r) }
func hvAnd(l, r chplan.Expr) chplan.Expr { return hvBin(chplan.OpAnd, l, r) }

func hvPow(l, r chplan.Expr) chplan.Expr { return hvCall(chplan.FnPow, l, r) }

func hvSubscript(container, key chplan.Expr) chplan.Expr {
	return &chplan.Subscript{Container: container, Key: key}
}

// hvBase renders base = pow(2, pow(2, -Scale)).
func hvBase(s schema.Metrics) chplan.Expr {
	return hvPow(hvLit(2), hvPow(hvLit(2), hvSub(hvLit(0), hvFloat(hvCol(s.ScaleColumn)))))
}
