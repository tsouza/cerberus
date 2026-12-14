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

	// Range mode: fan the per-series newest-sample selection across the
	// request's step grid so the matrix pivot sees one row per (series,
	// step) instead of N now64(9) rows. An absolute `@` pins one window
	// for the whole query, so it is evaluated once and broadcast over the
	// grid — mirrors the native quantile path, through the same
	// [rangeGridShapeFor] decision.
	switch rangeGridShapeFor(vs, ctx) {
	case gridFanout:
		return lowerHistogramValueFnRange(vs, value, s, ctx), nil
	case gridBroadcast:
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
func lowerHistogramValueFnRange(
	vs *parser.VectorSelector,
	value chplan.Expr,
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
		lowerE, err := histogramFractionBound(c.Args[0], s, ctx)
		if err != nil {
			return nil, err
		}
		upperE, err := histogramFractionBound(c.Args[1], s, ctx)
		if err != nil {
			return nil, err
		}
		return histogramFractionExpr(s, lowerE, upperE, countF), nil
	}
	return nil, fmt.Errorf("promql: %s is not a native-histogram value function", c.Func.Name)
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

// histogramFractionExpr renders HistogramFraction's
// (R(upper) − R(lower)) / Count with the reference's guard order:
// Count = 0 or NaN bound → NaN; lower >= upper → 0. Both ranks clamp
// to Count (the reference's trailing `rank > count → count` clamp).
func histogramFractionExpr(s schema.Metrics, lowerE, upperE, countF chplan.Expr) chplan.Expr {
	rUpper := hvCall(chplan.FnLeast, countF, histogramRankExpr(s, upperE))
	rLower := hvCall(chplan.FnLeast, countF, histogramRankExpr(s, lowerE))
	frac := hvDiv(hvSub(rUpper, rLower), countF)
	return &chplan.FuncCall{
		Fn: chplan.FnMultiIf,
		Args: []chplan.Expr{
			hvOr(hvBin(chplan.OpEq, countF, hvLit(0)), hvOr(isNaNExpr(lowerE), isNaNExpr(upperE))),
			&chplan.LitFloat{V: math.NaN()},
			hvBin(chplan.OpGe, lowerE, upperE),
			hvLit(0),
			frac,
		},
	}
}

// histogramRankExpr renders R(v): the interpolated count of
// observations the bucket walk places before value v —
// HistogramFraction's lowerRank/upperRank closed form for standard
// exponential buckets with a point zero bucket:
//
//	v > 0: TN + Z + S_pos(p),  p = log2(v)·2^Scale − PositiveOffset
//	v = 0: TN
//	v < 0: S_neg(q),           q = log2(−v)·2^Scale − NegativeOffset
//
// where S_pos walks the positive buckets with exponential
// interpolation inside the covering bucket (p ∈ (j, j+1] ⇒ full
// counts of buckets ≤ j plus a (p−j) share of bucket j+1) and S_neg
// mirrors it from the most-negative end (the walk iterates negative
// buckets most-negative first, so the rank before bucket index j is
// the count of buckets with HIGHER index, and the in-bucket share is
// (ceil(q) − q)).
func histogramRankExpr(s schema.Metrics, v chplan.Expr) chplan.Expr {
	// arraySum over Array(UInt64) is UInt64; every consumer below sits
	// in a multiIf whose other branches are Float64, and CH refuses a
	// UInt64/Float64 supertype — pin Float64 at the source.
	tn := hvFloat(hvCall(chplan.FnArraySum, hvCol(s.NegativeBucketCountsColumn)))
	z := hvFloat(hvCol(s.ZeroCountColumn))
	tp := hvFloat(hvCall(chplan.FnArraySum, hvCol(s.PositiveBucketCountsColumn)))

	// log-index of |v| in bucket units: log2(|v|) · 2^Scale.
	logIdx := hvMul(hvCall(chplan.FnLog2, hvCall(chplan.FnAbs, v)), hvPow(hvLit(2), hvFloat(hvCol(s.ScaleColumn))))

	// Positive side: p = logIdx − PositiveOffset.
	p := hvSub(logIdx, hvFloat(hvCol(s.PositiveOffsetColumn)))
	pbcLen := hvFloat(hvCall(chplan.FnLength, hvCol(s.PositiveBucketCountsColumn)))
	cumP := hvCall(chplan.FnArrayCumSum, hvCol(s.PositiveBucketCountsColumn))
	posFull := hvFloat(hvSubscript(cumP, hvCall(chplan.FnToUInt32, hvCall(chplan.FnFloor, p))))
	posPartial := hvMul(
		hvFloat(hvSubscript(hvCol(s.PositiveBucketCountsColumn), hvAdd(hvCall(chplan.FnToUInt32, hvCall(chplan.FnFloor, p)), hvInt(1)))),
		hvSub(p, hvCall(chplan.FnFloor, p)),
	)
	sPos := &chplan.FuncCall{
		Fn: chplan.FnMultiIf,
		Args: []chplan.Expr{
			hvBin(chplan.OpLe, p, hvLit(0)), hvLit(0),
			hvBin(chplan.OpGe, p, pbcLen), tp,
			hvAdd(posFull, posPartial),
		},
	}

	// Negative side: q = logIdx − NegativeOffset; covering bucket index
	// j = ceil(q) − 1 (0-based); rank = (TN − cum[ceil(q)]) +
	// NBC[ceil(q)]·(ceil(q) − q).
	q := hvSub(logIdx, hvFloat(hvCol(s.NegativeOffsetColumn)))
	nbcLen := hvFloat(hvCall(chplan.FnLength, hvCol(s.NegativeBucketCountsColumn)))
	cumN := hvCall(chplan.FnArrayCumSum, hvCol(s.NegativeBucketCountsColumn))
	ceilQ := hvCall(chplan.FnCeil, q)
	negRank := hvAdd(
		hvSub(tn, hvFloat(hvSubscript(cumN, hvCall(chplan.FnToUInt32, ceilQ)))),
		hvMul(
			hvFloat(hvSubscript(hvCol(s.NegativeBucketCountsColumn), hvCall(chplan.FnToUInt32, ceilQ))),
			hvSub(ceilQ, q),
		),
	)
	sNeg := &chplan.FuncCall{
		Fn: chplan.FnMultiIf,
		Args: []chplan.Expr{
			hvBin(chplan.OpGe, q, nbcLen), hvLit(0),
			hvBin(chplan.OpLe, q, hvLit(0)), tn,
			negRank,
		},
	}

	return &chplan.FuncCall{
		Fn: chplan.FnMultiIf,
		Args: []chplan.Expr{
			hvBin(chplan.OpGt, v, hvLit(0)), hvAdd(hvAdd(tn, z), sPos),
			hvBin(chplan.OpLt, v, hvLit(0)), sNeg,
			tn,
		},
	}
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
