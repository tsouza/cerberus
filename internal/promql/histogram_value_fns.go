package promql

import (
	"fmt"
	"math"
	"slices"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// isHistogramValueFn reports whether fn is a native-histogram value
// accessor [lowerHistogramValueFn] lowers — the one list of their names,
// which lowerCall dispatches on.
func isHistogramValueFn(fn string) bool {
	switch fn {
	case "histogram_count", "histogram_sum", "histogram_avg",
		"histogram_stddev", "histogram_stdvar", "histogram_fraction":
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
//   - histogram_fraction(l, u, v) → (R(u) − R(l)) / Count, where R(v)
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
func lowerHistogramValueFn(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	vecIdx := 0
	if c.Func.Name == "histogram_fraction" {
		if len(c.Args) != 3 {
			return nil, fmt.Errorf("promql: histogram_fraction expects 3 arguments, got %d", len(c.Args))
		}
		vecIdx = 2
	} else if len(c.Args) != 1 {
		return nil, fmt.Errorf("promql: %s expects 1 argument, got %d", c.Func.Name, len(c.Args))
	}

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
		// lowering errors (emptyVectorFold). The pinned reference's
		// histogram_fraction instead reads a float pipeline's classic
		// `le` buckets (BucketFraction); folding it to the empty vector
		// is cerberus's current behaviour, open as cerberus issue
		// #4215. A mixed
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

// Names the bindings histogramFractionExpr gives the reference's bound
// fractions and each rank's value.
const (
	fractionBoundsTableParam = "_hf_bounds"
	fractionValueParam       = "_hf_v"
)

// histogramFractionExpr renders HistogramFraction's
// (R(upper) − R(lower)) / Count with the reference's guard order:
// Count = 0 or NaN bound → NaN; lower >= upper → 0. Both ranks clamp
// to Count (the reference's trailing `rank > count → count` clamp).
// The reference's bound fractions are bound once for both ranks.
func histogramFractionExpr(s schema.Metrics, lowerE, upperE, countF chplan.Expr) chplan.Expr {
	rUpper := hvCall(chplan.FnLeast, countF, histogramRankExpr(s, upperE, countF))
	rLower := hvCall(chplan.FnLeast, countF, histogramRankExpr(s, lowerE, countF))
	frac := hvDiv(hvSub(rUpper, rLower), countF)
	return chplan.BindExpr(fractionBoundsTableParam, chplan.ExponentialBoundsTableExpr(), &chplan.FuncCall{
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

// histogramRankExpr renders the rank HistogramFraction's bucket walk
// assigns the value v: the count of the buckets the walk passes before
// reaching v, plus the share of the bucket v falls inside that lies below
// v, or countF when the walk ends without reaching v. The walk visits the
// negative buckets most negative first, then the zero bucket when it holds
// observations, then the positive buckets, and stops at the first bucket
// whose lower bound is at or above v or that holds v strictly inside.
//
// Every bucket bound is the reference's own ([chplan.ExponentialBoundExpr],
// fractions read from the binding histogramFractionExpr makes), and the
// share inside an exponential bucket is Bucket.FractionBelow's, over the
// bounds' and v's log2 computed as Go computes them
// ([chplan.GoLog2Expr]); the zero bucket's share is linear over its
// one-sided-clamped band. Negative bucket j spans
// [-bound(NegativeOffset+j+1), -bound(NegativeOffset+j)), positive bucket
// j spans (bound(PositiveOffset+j), bound(PositiveOffset+j+1)].
func histogramRankExpr(s schema.Metrics, v, countF chplan.Expr) chplan.Expr {
	// arraySum over Array(UInt64) is UInt64; every consumer below sits
	// in a multiIf whose other branches are Float64, and CH refuses a
	// UInt64/Float64 supertype — pin Float64 at the source.
	tn := func() chplan.Expr { return hvFloat(hvCall(chplan.FnArraySum, hvCol(s.NegativeBucketCountsColumn))) }
	z := func() chplan.Expr { return hvFloat(hvCol(s.ZeroCountColumn)) }
	nLen := func() chplan.Expr {
		return hvCall(chplan.FnToInt64, hvCall(chplan.FnLength, hvCol(s.NegativeBucketCountsColumn)))
	}
	pLen := func() chplan.Expr {
		return hvCall(chplan.FnToInt64, hvCall(chplan.FnLength, hvCol(s.PositiveBucketCountsColumn)))
	}
	no := func() chplan.Expr { return hvCall(chplan.FnToInt64, hvCol(s.NegativeOffsetColumn)) }
	po := func() chplan.Expr { return hvCall(chplan.FnToInt64, hvCol(s.PositiveOffsetColumn)) }
	scale := func() chplan.Expr { return hvCol(s.ScaleColumn) }
	table := func() chplan.Expr { return hvBare(fractionBoundsTableParam) }
	bound := func(idx func() chplan.Expr) chplan.Expr { return chplan.ExponentialBoundExpr(idx, scale, table()) }
	plus := func(e func() chplan.Expr, k int64) func() chplan.Expr {
		return func() chplan.Expr { return hvAdd(e(), hvInt(k)) }
	}
	val := func() chplan.Expr { return hvBare(fractionValueParam) }
	mag := func() chplan.Expr { return hvCall(chplan.FnAbs, val()) }
	zt := func() chplan.Expr {
		if s.ZeroThresholdColumn == "" {
			return hvLit(0)
		}
		return hvFloat(hvCol(s.ZeroThresholdColumn))
	}
	// clampIndex holds idx inside [lo, hi]: the bound index the walk can
	// stop in, whatever value the estimate reads for a v another branch
	// answers.
	clampIndex := func(idx, lo, hi chplan.Expr) chplan.Expr {
		return hvCall(chplan.FnGreatest, lo, hvCall(chplan.FnLeast, hi, idx))
	}
	// share reads Bucket.FractionBelow inside the exponential bucket whose
	// absolute bounds are bound(k) and bound(k+1): over the log2 of those
	// and of |v|, mirrored on the negative side.
	share := func(k func() chplan.Expr, negative bool) chplan.Expr {
		logV := chplan.GoLog2Expr(mag())
		logK := chplan.GoLog2Expr(bound(k))
		logNext := chplan.GoLog2Expr(bound(plus(k, 1)))
		if negative {
			// Lower is -bound(k+1), Upper is -bound(k).
			return hvSub(hvLit(1), hvDiv(hvSub(logV, logK), hvSub(logNext, logK)))
		}
		return hvDiv(hvSub(logV, logK), hvSub(logNext, logK))
	}

	// Negative side: v below the upper bound of the least negative bucket.
	// The walk stops in bucket j = k - NegativeOffset, k the largest index
	// whose bound lies strictly below |v|, after passing the buckets of
	// higher index; at or below the most negative bucket's lower bound it
	// stops before passing any.
	negIdx := func() chplan.Expr {
		return clampIndex(chplan.ExponentialBoundIndexExpr(mag(), scale, table, true), no(), hvSub(hvAdd(no(), nLen()), hvInt(1)))
	}
	negBefore := func(k func() chplan.Expr) chplan.Expr {
		j := hvAdd(hvSub(k(), no()), hvInt(1))
		return hvSub(tn(), hvFloat(hvSubscript(hvCall(chplan.FnArrayCumSum, hvCol(s.NegativeBucketCountsColumn)), j)))
	}
	negCount := func(k func() chplan.Expr) chplan.Expr {
		return hvFloat(hvSubscript(hvCol(s.NegativeBucketCountsColumn), hvAdd(hvSub(k(), no()), hvInt(1))))
	}
	const negIdxParam = "_hf_nk"
	negK := func() chplan.Expr { return hvBare(negIdxParam) }
	negRank := hvCall(chplan.FnIf,
		hvBin(chplan.OpGe, mag(), bound(func() chplan.Expr { return hvAdd(no(), nLen()) })),
		hvLit(0),
		chplan.BindExpr(negIdxParam, negIdx(), hvAdd(negBefore(negK), hvMul(negCount(negK), share(negK, true)))))
	inNegative := hvAnd(hvBin(chplan.OpGt, nLen(), hvInt(0)), hvBin(chplan.OpLt, val(), hvSub(hvLit(0), bound(no))))

	// Zero bucket, walked only when it holds observations: the band
	// [-ZeroThreshold, ZeroThreshold], narrowed to its observed half when
	// only one side has buckets.
	zeroLower := hvCall(chplan.FnIf, hvAnd(hvBin(chplan.OpEq, nLen(), hvInt(0)), hvBin(chplan.OpGt, pLen(), hvInt(0))), hvLit(0), hvSub(hvLit(0), zt()))
	zeroUpper := hvCall(chplan.FnIf, hvAnd(hvBin(chplan.OpEq, pLen(), hvInt(0)), hvBin(chplan.OpGt, nLen(), hvInt(0))), hvLit(0), zt())
	const zeroLowerParam, zeroUpperParam = "_hf_zl", "_hf_zu"
	zl := func() chplan.Expr { return hvBare(zeroLowerParam) }
	zu := func() chplan.Expr { return hvBare(zeroUpperParam) }
	inZero := hvAnd(hvBin(chplan.OpGt, z(), hvLit(0)), hvOr(hvBin(chplan.OpGt, zu(), val()), hvBin(chplan.OpGe, zl(), val())))
	zeroRank := hvCall(chplan.FnIf, hvBin(chplan.OpGe, zl(), val()), tn(),
		hvAdd(tn(), hvMul(z(), hvDiv(hvSub(val(), zl()), hvSub(zu(), zl())))))

	// Positive side: v below the upper bound of the highest bucket. The
	// walk stops in bucket j = k - PositiveOffset, k the largest index whose
	// bound is at most v, after passing every negative bucket, the zero
	// bucket and the positive buckets below j; at or below the lowest
	// bucket's lower bound it stops before that bucket.
	posIdx := func() chplan.Expr {
		return clampIndex(chplan.ExponentialBoundIndexExpr(val(), scale, table, false), po(), hvSub(hvAdd(po(), pLen()), hvInt(1)))
	}
	const posIdxParam = "_hf_pk"
	posK := func() chplan.Expr { return hvBare(posIdxParam) }
	posBefore := hvAdd(hvAdd(tn(), z()), hvFloat(hvSubscript(
		hvCall(chplan.FnArrayConcat, hvCall(chplan.FnArray, hvCall(chplan.FnToUInt64, hvInt(0))), hvCall(chplan.FnArrayCumSum, hvCol(s.PositiveBucketCountsColumn))),
		hvAdd(hvSub(posK(), po()), hvInt(1)),
	)))
	posCount := hvFloat(hvSubscript(hvCol(s.PositiveBucketCountsColumn), hvAdd(hvSub(posK(), po()), hvInt(1))))
	posRank := hvCall(chplan.FnIf,
		hvBin(chplan.OpLe, val(), bound(po)),
		hvAdd(tn(), z()),
		chplan.BindExpr(posIdxParam, posIdx(), hvAdd(posBefore, hvMul(posCount, share(posK, false)))))
	inPositive := hvAnd(hvBin(chplan.OpGt, pLen(), hvInt(0)), hvBin(chplan.OpLt, val(), bound(func() chplan.Expr { return hvAdd(po(), pLen()) })))

	return chplan.BindExpr(fractionValueParam, v,
		chplan.BindExpr(zeroLowerParam, zeroLower,
			chplan.BindExpr(zeroUpperParam, zeroUpper,
				&chplan.FuncCall{Fn: chplan.FnMultiIf, Args: []chplan.Expr{
					inNegative, negRank,
					inZero, zeroRank,
					inPositive, posRank,
					countF,
				}})))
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
