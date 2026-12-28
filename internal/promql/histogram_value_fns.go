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
		value, stage, err := histogramRangeValueExpr(c, s, ctx)
		if err != nil {
			return nil, err
		}
		return lowerHistogramValueFnRange(vs, value, stage, s, ctx), nil
	}

	value, err := histogramValueExpr(c, s, ctx)
	if err != nil {
		return nil, err
	}

	// Subquery-inner position: the enclosing Identity RangeWindow owns
	// both the window and the per-anchor newest-sample selection, so this
	// arm hands it one row per stored exp-histogram sample instead.
	if ctx.inRangeVector {
		return lowerHistogramValueFnPerSample(vs, value, s, ctx), nil
	}

	// An absolute `@` pins one window for the whole query, so it is
	// evaluated once and broadcast over the grid.
	if gridShape == gridBroadcast {
		inner, err := lowerHistogramValueFnInstant(vs, value, s, ctx)
		if err != nil {
			return nil, err
		}
		return broadcastHistogramAtPin(inner, s, ctx), nil
	}
	return lowerHistogramValueFnInstant(vs, value, s, ctx)
}

// lowerHistogramValueFnInstant is the instant-mode lowering for the
// native-histogram value functions: one row per series over the newest
// sample within the selector's anchor. It is also the pinned-`@` half of
// the range-mode split, which is why it is a named sibling of
// lowerHistogramValueFnRange rather than the tail of the dispatcher.
func lowerHistogramValueFnInstant(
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
	aggs, guardNameDrop := histogramValueFnAggs(vs, s)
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
	value, err := histogramValueExpr(c, histogramProjectionSchema(s), ctx)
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
// A non-nil stage reduces the fan-out's rows to the columns value reads.
func lowerHistogramValueFnRange(
	vs *parser.VectorSelector,
	value chplan.Expr,
	stage histogramValueStage,
	s schema.Metrics,
	ctx lowerCtx,
) chplan.Node {
	scan := &chplan.Scan{Roles: metricScanRoles(s, s.ExpHistogramTable), Table: s.ExpHistogramTable}
	pred := expHistogramSelectorPredicate(vs, s, ctx)
	anchorRef := &chplan.ColumnRef{Name: stepGridAnchorColumn}

	aggs, guardNameDrop := histogramValueFnAggs(vs, s)
	agg := buildLatestHistogramBucketFanout(
		scan, pred, nil, windowFor(vs, ctx.lookback()),
		[]chplan.Expr{histogramIdentityExpr(s)},
		[]string{s.AttributesColumn},
		aggs, s, ctx,
	)
	if guardNameDrop {
		agg = subqueryNameCollisionFilter(agg, s, ctx)
	}
	if stage != nil {
		agg = stage(agg)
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
func histogramValueFnAggs(vs *parser.VectorSelector, s schema.Metrics) ([]chplan.AggFunc, bool) {
	aggs := histogramValueLatestAggs(s)
	if !hasUnpinnedMetricNameMatcher(vs.LabelMatchers) {
		return aggs, false
	}
	return append(slices.Clone(aggs), subqueryNameCollisionAgg(s)), true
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
		return histogramFractionExpr(s, lowerE, upperE, countF, fractionArrayReads(s)), nil
	}
	return nil, fmt.Errorf("promql: %s is not a native-histogram value function", c.Func.Name)
}

// histogramRangeValueExpr is [histogramValueExpr] over the step grid's rows,
// with the stage those rows go through before it, if any.
func histogramRangeValueExpr(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Expr, histogramValueStage, error) {
	if c.Func.Name == histogramFractionFn {
		return histogramFractionRangeExpr(c, s, ctx)
	}
	value, err := histogramValueExpr(c, s, ctx)
	return value, nil, err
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
//	( Σ_pos c_i·(base^(PO+i-1+0.5) − mean)²
//	+ Σ_neg c_i·(−base^(NO+i-1+0.5) − mean)²
//	+ ZeroCount·(0 − mean)² ) / Count
//
// i is arrayEnumerate's 1-based index, so the absolute bucket index of
// element i is Offset + (i−1) and the geometric midpoint of the
// standard exponential bucket (base^k, base^(k+1)] is base^(k+0.5).
func histogramVarianceExpr(s schema.Metrics, mean, countF chplan.Expr) chplan.Expr {
	sumSide := func(bucketsCol, offsetCol string, negate bool) chplan.Expr {
		// mid = ±pow(base, Offset + (i - 1) + 0.5)
		mid := hvPow(hvBase(s), hvAdd(hvAdd(hvCol(offsetCol), hvSub(hvBare("i"), hvLit(1))), hvLit(0.5)))
		if negate {
			mid = hvSub(hvLit(0), mid)
		}
		delta := hvSub(mid, mean)
		lambda := &chplan.Lambda{
			Params: []string{"c", "i"},
			Body:   hvMul(hvFloat(hvBare("c")), hvMul(delta, delta)),
		}
		return hvCall(chplan.FnArraySum, hvCall(chplan.FnArrayMap, lambda, hvCol(bucketsCol), hvCall(chplan.FnArrayEnumerate, hvCol(bucketsCol))))
	}
	zero := hvMul(hvFloat(hvCol(s.ZeroCountColumn)), hvMul(mean, mean))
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
	fractionEstimateParam  = "_hf_e"
	fractionBoundsParam    = "_hf_b"
	fractionShiftParam     = "_hf_s"
	fractionLogArgParam    = "_hf_x"
	fractionLowerRankIndex = 1
	fractionUpperRankIndex = 2
)

// fractionBoundWindow is how many bounds the rank walk reads around its
// estimate e of v's bucket: indices e-1 through e+2, so the bucket settled
// one index either side of the estimate has both its bounds among them.
// The ladder's first bound and the bound past its last follow.
const fractionBoundWindow = 4

// The fields of the tuple [fractionLocateExpr] answers, 1-based.
const (
	locatedIndex = iota + 1
	locatedShare
	locatedLadderFirst
	locatedLadderPastLast
)

// histogramFractionExpr renders HistogramFraction's
// (R(upper) − R(lower)) / Count with the reference's guard order:
// Count = 0 or NaN bound → NaN; lower >= upper → 0. Both ranks clamp
// to Count (the reference's trailing `rank > count → count` clamp).
//
// Each bound is first located on its side's bucket ladder
// ([fractionLocateExpr]) in one map over [lower, upper] whose lambdas read
// only per-row scalars; the ranks ([histogramRankExpr]) then read the
// bucket arrays outside any lambda but the one binding the located pair.
// ClickHouse copies every array column a lambda body reads once per
// element of the array it maps over, so a bucket array read inside the
// locating chain's nested bindings would be copied at every level.
//
// Everything the expression takes from the bucket arrays it takes through
// reads.
func histogramFractionExpr(s schema.Metrics, lowerE, upperE, countF chplan.Expr, reads fractionReads) chplan.Expr {
	pLen := hvCall(chplan.FnToInt64, reads.positiveLen())
	nLen := hvCall(chplan.FnToInt64, reads.negativeLen())
	located := hvCall(chplan.FnArrayMap,
		&chplan.Lambda{
			Params: []string{fractionValueParam, fractionPosLenParam, fractionNegLenParam},
			Body:   fractionLocateExpr(s, hvBare(fractionValueParam), hvBare(fractionPosLenParam), hvBare(fractionNegLenParam)),
		},
		hvCall(chplan.FnArray, lowerE, upperE),
		hvCall(chplan.FnArray, pLen, chplan.CloneExpr(pLen)),
		hvCall(chplan.FnArray, nLen, chplan.CloneExpr(nLen)))
	rank := func(v chplan.Expr, at int64) chplan.Expr {
		field := func(i int64) chplan.Expr {
			return hvCall(chplan.FnTupleElement, hvSubscript(hvBare(fractionLocatedParam), hvInt(at)), hvInt(i))
		}
		return hvCall(chplan.FnLeast, countF, histogramRankExpr(s, v, countF, field, reads, at))
	}
	frac := hvDiv(hvSub(rank(upperE, fractionUpperRankIndex), rank(lowerE, fractionLowerRankIndex)), countF)
	return chplan.BindExpr(fractionLocatedParam, located, &chplan.FuncCall{
		Fn: chplan.FnMultiIf,
		Args: []chplan.Expr{
			hvOr(hvBin(chplan.OpEq, countF, hvLit(0)), hvOr(isNaNExpr(lowerE), isNaNExpr(upperE))),
			&chplan.LitFloat{V: math.NaN()},
			hvBin(chplan.OpGe, lowerE, upperE),
			hvLit(0),
			frac,
		},
	})
}

// fractionReads is what a histogram_fraction takes from the bucket arrays.
type fractionReads struct {
	// positiveLen and negativeLen are the number of buckets of each side.
	positiveLen, negativeLen func() chplan.Expr
	// negativeTotal is the count of every negative bucket, as Float64.
	negativeTotal func() chplan.Expr
	// passedPositive and passedNegative read, for the bound at position at of
	// [lower, upper], the running count at the 1-based position j of that
	// side's ladder: before bucket j on the positive side, through bucket j
	// on the negative one. count reads the own count of bucket j on the side
	// of the value v, that bound.
	passedPositive, passedNegative func(at int64, j chplan.Expr) chplan.Expr
	count                          func(v chplan.Expr, at int64, j chplan.Expr) chplan.Expr
}

// fractionArrayReads reads a histogram row's bucket array columns.
func fractionArrayReads(s schema.Metrics) fractionReads {
	length := func(col string) func() chplan.Expr {
		return func() chplan.Expr { return hvCall(chplan.FnLength, hvCol(col)) }
	}
	return fractionReads{
		positiveLen: length(s.PositiveBucketCountsColumn),
		negativeLen: length(s.NegativeBucketCountsColumn),
		// arraySum over Array(UInt64) is UInt64; every consumer sits in a
		// multiIf whose other branches are Float64, and CH refuses a
		// UInt64/Float64 supertype — pin Float64 at the source.
		negativeTotal: func() chplan.Expr {
			return hvFloat(hvCall(chplan.FnArraySum, hvCol(s.NegativeBucketCountsColumn)))
		},
		passedPositive: func(_ int64, j chplan.Expr) chplan.Expr {
			return hvSubscript(fractionPassedPositive(s), j)
		},
		passedNegative: func(_ int64, j chplan.Expr) chplan.Expr {
			return hvSubscript(fractionPassedNegative(s), j)
		},
		count: func(v chplan.Expr, _ int64, j chplan.Expr) chplan.Expr {
			return hvSubscript(fractionCountsArray(s, v), j)
		},
	}
}

// fractionPassedPositive is the running count [fractionReads.passedPositive]
// indexes, prefixed with a 0 of the counts' own element type, so the prefix
// holds whether the counts arrive as Array(UInt64) or, out of a mixed-type
// operand, as Array(Float64).
func fractionPassedPositive(s schema.Metrics) chplan.Expr {
	return hvCall(chplan.FnArrayPushFront, hvCall(chplan.FnArrayCumSum, hvCol(s.PositiveBucketCountsColumn)), hvInt(0))
}

// fractionPassedNegative is the running count [fractionReads.passedNegative]
// indexes.
func fractionPassedNegative(s schema.Metrics) chplan.Expr {
	return hvCall(chplan.FnArrayCumSum, hvCol(s.NegativeBucketCountsColumn))
}

// fractionPassedArray is the running count of v's side of the ladder.
func fractionPassedArray(s schema.Metrics, v chplan.Expr) chplan.Expr {
	return fractionBySide(v, fractionPassedPositive(s), fractionPassedNegative(s))
}

// fractionCountsArray is the bucket counts of v's side of the ladder.
func fractionCountsArray(s schema.Metrics, v chplan.Expr) chplan.Expr {
	return fractionBySide(v, hvCol(s.PositiveBucketCountsColumn), hvCol(s.NegativeBucketCountsColumn))
}

// Columns [histogramFractionRangeExpr]'s stage publishes: the bounds a step
// computes, and what takes the place of the bucket arrays. The window columns
// hold one element per bound of [lower, upper].
const (
	fractionLowerAlias         = "_cerb_hf_lower"
	fractionUpperAlias         = "_cerb_hf_upper"
	fractionRowAlias           = "_cerb_hf_row"
	fractionPositiveLenAlias   = "_cerb_hf_positive_len"
	fractionNegativeLenAlias   = "_cerb_hf_negative_len"
	fractionNegativeTotalAlias = "_cerb_hf_negative_total"
	fractionWindowStartsAlias  = "_cerb_hf_starts"
	fractionPrecedingAlias     = "_cerb_hf_passed"
	fractionCountsAlias        = "_cerb_hf_counts"
)

// fractionReadWindow is how many buckets of a ladder a bound's read can land
// in: its estimated bucket and the ones either side ([fractionEstimateExpr]).
const fractionReadWindow = 3

// histogramValueStage reduces a histogram relation to the columns a value
// expression reads.
type histogramValueStage func(chplan.Node) chplan.Node

// histogramFractionRangeExpr is histogram_fraction of a native selector over
// the step grid: the value expression, and the stage the grid's rows go
// through before it. A fraction of any other native argument reads its bucket
// arrays in the value expression itself ([histogramValueExpr]).
//
// A range answer is sorted by label set and step, and ClickHouse computes a
// projected expression the sort does not read after that sort, carrying the
// columns the expression reads through it. Read there, the bucket arrays of
// every series at every step are held together. The stage takes from the
// arrays what the fraction can read of them (the ladder lengths, the
// negative total, and around each bound's estimated bucket a
// [fractionReadWindow] of the running counts and of the counts) and sends
// the row on as one tuple out of an arrayJoin, one output row per input
// row. The sort reads its keys out of that tuple, so the arrays end before
// it. The exact location of each bound and the interpolation stay after the
// sort, where they run over whole blocks and not once per block of the
// aggregation below.
//
// A bound the step computes is computed once per row, in a projection of its
// own under the rest of the stage: the walk reads each bound many times over,
// and ClickHouse analyses an expression at every place it is written out.
func histogramFractionRangeExpr(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Expr, histogramValueStage, error) {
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
	arrays := fractionArrayReads(s)
	// start is the 1-based position in v's ladder of the window's first
	// bucket, one below the estimate and never before the first.
	start := func(v chplan.Expr) chplan.Expr {
		estimate := fractionEstimateExpr(s, v,
			hvCall(chplan.FnToInt64, arrays.positiveLen()), hvCall(chplan.FnToInt64, arrays.negativeLen()))
		return hvCall(chplan.FnGreatest, hvInt(1), hvSub(estimate, fractionOffsetExpr(s, v)))
	}
	startAt := func(at int64) chplan.Expr { return hvSubscript(hvCol(fractionWindowStartsAlias), hvInt(at)) }
	window := func(array func(schema.Metrics, chplan.Expr) chplan.Expr) chplan.Expr {
		slice := func(v chplan.Expr, at int64) chplan.Expr {
			return hvCall(chplan.FnArraySlice, array(s, v), startAt(at), hvInt(fractionReadWindow))
		}
		return hvCall(chplan.FnArray, slice(lowerE, fractionLowerRankIndex), slice(upperE, fractionUpperRankIndex))
	}
	forwarded := func(names ...string) []chplan.Projection {
		out := make([]chplan.Projection, len(names))
		for i, name := range names {
			out[i] = chplan.Projection{Expr: hvCol(name), Alias: name}
		}
		return out
	}
	scalars := []string{
		stepGridAnchorColumn, s.AttributesColumn, s.CountColumn, s.ScaleColumn, s.ZeroCountColumn,
		s.PositiveOffsetColumn, s.NegativeOffsetColumn,
	}
	histogram := append(slices.Clone(scalars), s.PositiveBucketCountsColumn, s.NegativeBucketCountsColumn)
	bounds := append(forwarded(histogram...), computed...)
	for _, bound := range computed {
		scalars, histogram = append(scalars, bound.Alias), append(histogram, bound.Alias)
	}
	starts := append(forwarded(histogram...),
		chplan.Projection{Expr: hvCall(chplan.FnArray, start(lowerE), start(upperE)), Alias: fractionWindowStartsAlias})
	columns := append(
		forwarded(scalars...),
		chplan.Projection{Expr: arrays.positiveLen(), Alias: fractionPositiveLenAlias},
		chplan.Projection{Expr: arrays.negativeLen(), Alias: fractionNegativeLenAlias},
		chplan.Projection{Expr: arrays.negativeTotal(), Alias: fractionNegativeTotalAlias},
		chplan.Projection{Expr: hvCol(fractionWindowStartsAlias), Alias: fractionWindowStartsAlias},
		chplan.Projection{Expr: window(fractionPassedArray), Alias: fractionPrecedingAlias},
		chplan.Projection{Expr: window(fractionCountsArray), Alias: fractionCountsAlias},
	)
	stage := func(input chplan.Node) chplan.Node {
		if len(computed) > 0 {
			input = &chplan.Project{Input: input, Projections: bounds}
		}
		values := make([]chplan.Expr, len(columns))
		fields := make([]chplan.Projection, len(columns))
		for i, column := range columns {
			values[i] = column.Expr
			fields[i] = chplan.Projection{
				Expr:  hvCall(chplan.FnTupleElement, hvCol(fractionRowAlias), hvInt(int64(i+1))),
				Alias: column.Alias,
			}
		}
		row := hvCall(chplan.FnArrayJoin, hvCall(chplan.FnArray, hvCall(chplan.FnTuple, values...)))
		return &chplan.Project{
			Input: &chplan.Project{
				Input:       &chplan.Project{Input: input, Projections: starts},
				Projections: []chplan.Projection{{Expr: row, Alias: fractionRowAlias}},
			},
			Projections: fields,
		}
	}

	column := func(name string) func() chplan.Expr {
		return func() chplan.Expr { return hvCol(name) }
	}
	windowed := func(name string) func(int64, chplan.Expr) chplan.Expr {
		return func(at int64, j chplan.Expr) chplan.Expr {
			return hvSubscript(hvSubscript(hvCol(name), hvInt(at)),
				hvAdd(hvSub(j, startAt(at)), hvInt(1)))
		}
	}
	// The windows hold each bound's own side of the ladder.
	passed, count := windowed(fractionPrecedingAlias), windowed(fractionCountsAlias)
	return histogramFractionExpr(s, lowerE, upperE, hvFloat(hvCol(s.CountColumn)), fractionReads{
		positiveLen:    column(fractionPositiveLenAlias),
		negativeLen:    column(fractionNegativeLenAlias),
		negativeTotal:  column(fractionNegativeTotalAlias),
		passedPositive: passed,
		passedNegative: passed,
		count:          func(_ chplan.Expr, at int64, j chplan.Expr) chplan.Expr { return count(at, j) },
	}), stage, nil
}

// fractionBySide picks what the value v reads on its side of the ladder: the
// positive side for v > 0, the negative one otherwise. A literal v picks here
// rather than in the statement.
func fractionBySide(v, positive, negative chplan.Expr) chplan.Expr {
	if lit, ok := v.(*chplan.LitFloat); ok {
		if lit.V > 0 {
			return positive
		}
		return negative
	}
	return hvCall(chplan.FnIf, hvBin(chplan.OpGt, chplan.CloneExpr(v), hvLit(0)), positive, negative)
}

// fractionOffsetExpr is the bucket offset of the side of the ladder the value
// v lies on: the positive side for v > 0, the negative one otherwise.
func fractionOffsetExpr(s schema.Metrics, v chplan.Expr) chplan.Expr {
	return fractionBySide(v,
		hvCall(chplan.FnToInt64, hvCol(s.PositiveOffsetColumn)),
		hvCall(chplan.FnToInt64, hvCol(s.NegativeOffsetColumn)))
}

// fractionUsableMagnitude is |v| where it is positive and finite, 1 elsewhere.
func fractionUsableMagnitude(v chplan.Expr) chplan.Expr {
	if lit, ok := v.(*chplan.LitFloat); ok {
		if mag := math.Abs(lit.V); mag > 0 && mag < math.Inf(1) {
			return hvLit(mag)
		}
		return hvLit(1)
	}
	mag := func() chplan.Expr { return hvCall(chplan.FnAbs, chplan.CloneExpr(v)) }
	usable := hvAnd(hvBin(chplan.OpGt, mag(), hvLit(0)), hvBin(chplan.OpLt, mag(), hvLit(math.Inf(1))))
	return hvCall(chplan.FnIf, usable, mag(), hvLit(1))
}

// fractionEstimateExpr estimates the absolute index of the bucket holding |v|
// with ClickHouse's own log2, clamped into the indices one past each end of
// its side's ladder, of pLen or nLen buckets. The estimate lies within one
// index of the bucket. A |v| that is zero or not finite reads 1 in its place.
func fractionEstimateExpr(s schema.Metrics, v, pLen, nLen chplan.Expr) chplan.Expr {
	length := fractionBySide(v, chplan.CloneExpr(pLen), chplan.CloneExpr(nLen))
	estimate := hvCall(chplan.FnToInt64, hvCall(chplan.FnFloor, hvMul(
		hvCall(chplan.FnLog2, fractionUsableMagnitude(v)),
		hvPow(hvLit(2), hvFloat(hvCol(s.ScaleColumn))),
	)))
	return hvCall(chplan.FnGreatest, hvSub(fractionOffsetExpr(s, v), hvInt(1)),
		hvCall(chplan.FnLeast, hvAdd(fractionOffsetExpr(s, v), length), estimate))
}

// fractionLocateExpr locates the value v on its side's bucket ladder: the
// positive ladder for v > 0, the negative one over |v| otherwise, of pLen
// and nLen buckets. It answers the tuple (k, share, first, pastLast): the
// absolute index k of the bucket holding |v|, the share of that bucket
// below v as Bucket.FractionBelow computes it, the ladder's first bound
// and the bound past its last. Negative bucket j spans
// [-bound(NegativeOffset+j+1), -bound(NegativeOffset+j)) and positive
// bucket j spans (bound(PositiveOffset+j), bound(PositiveOffset+j+1)],
// each bound the reference's own ([chplan.ExponentialBoundExpr]).
//
// The ladder is read at its first bound, the bound past its last, and the
// four bounds around e = floor(log2|v|·2^Scale), which lies within one
// index of k; k is settled against those bounds, so bound(k) <= |v| <
// bound(k+1) on the positive side and bound(k) < |v| <= bound(k+1) on the
// negative one. The share reads the bounds' and |v|'s log2 computed as Go
// computes them ([chplan.GoLog2Expr]). Every bound comes out of one map
// over its indices and every log2 out of another, so each mirror renders
// once. k, share and the bounds are meaningless when |v| lies off the
// ladder; [histogramRankExpr] reads them only when it does not.
func fractionLocateExpr(s schema.Metrics, v, pLen, nLen chplan.Expr) chplan.Expr {
	val := func() chplan.Expr { return chplan.CloneExpr(v) }
	positive := func() chplan.Expr { return hvBin(chplan.OpGt, val(), hvLit(0)) }
	mag := func() chplan.Expr { return hvCall(chplan.FnAbs, val()) }
	offset := func() chplan.Expr { return fractionOffsetExpr(s, v) }
	length := func() chplan.Expr {
		return hvCall(chplan.FnIf, positive(), chplan.CloneExpr(pLen), chplan.CloneExpr(nLen))
	}
	e := func() chplan.Expr { return hvBare(fractionEstimateParam) }

	// bounds = [bound(e-1), bound(e), bound(e+1), bound(e+2), bound(offset), bound(offset+length)].
	indices := make([]chplan.Expr, 0, fractionBoundWindow+2)
	for d := int64(-1); d < fractionBoundWindow-1; d++ {
		indices = append(indices, hvAdd(e(), hvInt(d)))
	}
	indices = append(indices, offset(), hvAdd(offset(), length()))
	boundsExpr := chplan.ExponentialBoundsExpr(indices, func() chplan.Expr { return hvCol(s.ScaleColumn) })
	bound := func(i chplan.Expr) chplan.Expr { return hvSubscript(hvBare(fractionBoundsParam), i) }
	const (
		atEstimate     = 2 // bound(e)
		pastEstimate   = 3 // bound(e+1)
		ladderFirst    = fractionBoundWindow + 1
		ladderPastLast = fractionBoundWindow + 2
	)
	shift := hvCall(chplan.FnIf, positive(),
		hvCall(chplan.FnMultiIf,
			hvBin(chplan.OpGt, bound(hvInt(atEstimate)), mag()), hvInt(-1),
			hvBin(chplan.OpLe, bound(hvInt(pastEstimate)), mag()), hvInt(1),
			hvInt(0)),
		hvCall(chplan.FnMultiIf,
			hvBin(chplan.OpGe, bound(hvInt(atEstimate)), mag()), hvInt(-1),
			hvBin(chplan.OpLt, bound(hvInt(pastEstimate)), mag()), hvInt(1),
			hvInt(0)))
	sh := func() chplan.Expr { return hvBare(fractionShiftParam) }
	// The settled bucket's bounds sit at positions shift+2 and shift+3 of
	// bounds; logs holds their log2 and |v|'s.
	logs := hvCall(chplan.FnArrayMap,
		&chplan.Lambda{Params: []string{fractionLogArgParam}, Body: chplan.GoLog2Expr(hvBare(fractionLogArgParam))},
		hvCall(chplan.FnArray,
			bound(hvAdd(sh(), hvInt(atEstimate))),
			bound(hvAdd(sh(), hvInt(pastEstimate))),
			mag()))
	const logsParam = "_hf_l"
	logAt := func(i int64) chplan.Expr { return hvSubscript(hvBare(logsParam), hvInt(i)) }
	const logLower, logUpper, logV = 1, 2, 3
	below := hvDiv(hvSub(logAt(logV), logAt(logLower)), hvSub(logAt(logUpper), logAt(logLower)))
	share := hvCall(chplan.FnIf, positive(), below, hvSub(hvLit(1), chplan.CloneExpr(below)))
	return chplan.BindExpr(fractionEstimateParam, fractionEstimateExpr(s, v, pLen, nLen),
		chplan.BindExpr(fractionBoundsParam, boundsExpr,
			chplan.BindExpr(fractionShiftParam, shift,
				chplan.BindExpr(logsParam, logs,
					hvCall(chplan.FnTuple,
						hvAdd(e(), sh()),
						share,
						bound(hvInt(ladderFirst)),
						bound(hvInt(ladderPastLast)))))))
}

// histogramRankExpr renders the rank HistogramFraction's bucket walk
// assigns the value v: the count of the buckets the walk passes before
// reaching v, plus the share of the bucket v falls inside that lies below
// v, or countF when the walk ends without reaching v. The walk visits the
// negative buckets most negative first, then the zero bucket when it holds
// observations, then the positive buckets, and stops at the first bucket
// whose lower bound is at or above v or that holds v strictly inside.
// located reads field i of v's [fractionLocateExpr] tuple, and reads the
// bucket arrays for v, the bound at position at of [lower, upper]. The zero
// bucket's share is linear over its one-sided-clamped band.
func histogramRankExpr(s schema.Metrics, v, countF chplan.Expr, located func(int64) chplan.Expr, reads fractionReads, at int64) chplan.Expr {
	tn := reads.negativeTotal
	z := func() chplan.Expr { return hvFloat(hvCol(s.ZeroCountColumn)) }
	nLen, pLen := reads.negativeLen, reads.positiveLen
	val := func() chplan.Expr { return chplan.CloneExpr(v) }
	mag := func() chplan.Expr { return hvCall(chplan.FnAbs, val()) }
	// j is the located bucket's 1-based position in its ladder's counts.
	j := func() chplan.Expr {
		return hvAdd(hvSub(located(locatedIndex), fractionOffsetExpr(s, v)), hvInt(1))
	}
	// Before the located positive bucket the walk has passed every
	// negative bucket, the zero bucket and the positive buckets below it;
	// before a negative one, the negative buckets of higher index.
	cumBefore := fractionBySide(v,
		hvAdd(hvAdd(tn(), z()), hvFloat(reads.passedPositive(at, j()))),
		hvSub(tn(), hvFloat(reads.passedNegative(at, j()))))
	count := hvFloat(reads.count(v, at, j()))
	interpolated := hvAdd(cumBefore, hvMul(count, located(locatedShare)))

	// Negative side: v below the upper bound of the least negative bucket;
	// at or below the most negative bucket's lower bound the walk stops
	// before passing any. Positive side: v below the upper bound of the
	// highest bucket; at or below the lowest bucket's lower bound the walk
	// stops before that bucket.
	inNegative := func() chplan.Expr {
		return hvAnd(hvBin(chplan.OpGt, nLen(), hvInt(0)), hvAnd(hvBin(chplan.OpLt, val(), hvLit(0)), hvBin(chplan.OpGt, mag(), located(locatedLadderFirst))))
	}
	beyondNegative := func() chplan.Expr { return hvBin(chplan.OpGe, mag(), located(locatedLadderPastLast)) }
	inPositive := func() chplan.Expr {
		return hvAnd(hvBin(chplan.OpGt, pLen(), hvInt(0)), hvBin(chplan.OpLt, val(), fractionBySide(v, located(locatedLadderPastLast), hvLit(math.Inf(1)))))
	}
	belowPositive := func() chplan.Expr {
		return hvBin(chplan.OpLe, val(), fractionBySide(v, located(locatedLadderFirst), hvLit(math.Inf(1))))
	}

	// Zero bucket, walked only when it holds observations: the band
	// [-ZeroThreshold, ZeroThreshold], narrowed to its observed half when
	// only one side has buckets. A schema with no threshold column has a band
	// of no width.
	zl, zu := func() chplan.Expr { return hvLit(0) }, func() chplan.Expr { return hvLit(0) }
	if s.ZeroThresholdColumn != "" {
		zt := func() chplan.Expr { return hvFloat(hvCol(s.ZeroThresholdColumn)) }
		zl = func() chplan.Expr {
			return hvCall(chplan.FnIf, hvAnd(hvBin(chplan.OpEq, nLen(), hvInt(0)), hvBin(chplan.OpGt, pLen(), hvInt(0))), hvLit(0), hvSub(hvLit(0), zt()))
		}
		zu = func() chplan.Expr {
			return hvCall(chplan.FnIf, hvAnd(hvBin(chplan.OpEq, pLen(), hvInt(0)), hvBin(chplan.OpGt, nLen(), hvInt(0))), hvLit(0), zt())
		}
	}
	inZero := func() chplan.Expr {
		return hvAnd(hvBin(chplan.OpGt, z(), hvLit(0)), hvOr(hvBin(chplan.OpGt, zu(), val()), hvBin(chplan.OpGe, zl(), val())))
	}
	zeroRank := hvCall(chplan.FnIf, hvBin(chplan.OpGe, zl(), val()), tn(),
		hvAdd(tn(), hvMul(z(), hvDiv(hvSub(val(), zl()), hvSub(zu(), zl())))))

	var arms []chplan.Expr
	if lit, ok := v.(*chplan.LitFloat); !ok || lit.V < 0 {
		arms = append(arms,
			hvAnd(inNegative(), hvCall(chplan.FnNot, beyondNegative())), interpolated,
			inNegative(), hvLit(0))
	}
	arms = append(arms,
		inZero(), zeroRank,
		inPositive(), hvCall(chplan.FnIf, belowPositive(), hvAdd(tn(), z()), chplan.CloneExpr(interpolated)),
		countF)
	return hvCall(chplan.FnMultiIf, arms...)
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
