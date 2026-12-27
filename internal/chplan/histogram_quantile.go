package chplan

// HistogramQuantile is the lowered form of PromQL's
// `histogram_quantile(phi, <classic-histogram-selector>)` — and, with
// Fraction set, of `histogram_fraction(lower, upper, <classic buckets>)` —
// against the OTel-CH classic-histogram table.
//
// In the OTel-CH schema, a single histogram row holds the bucket counts
// (BucketCountsColumn, Array(UInt64)) parallel to the explicit upper
// bounds (ExplicitBoundsColumn, Array(Float64)); len(BucketCounts) =
// len(ExplicitBounds)+1 because the trailing bucket is the +Inf overflow.
// This is the inverse of Prometheus's "one row per bucket carrying an `le`
// label" representation; the cerberus emitter therefore does the
// linear-interpolation arithmetic directly over the parallel arrays
// rather than asking the user to pre-aggregate by `le`.
//
// IR contract:
//
//   - Input produces rows that surface BucketCountsColumn and
//     ExplicitBoundsColumn as Array columns.
//   - BucketCountsColumn holds the CUMULATIVE per-`le` ladder (Prometheus's
//     own bucket representation): one count per ExplicitBounds entry plus
//     the trailing +Inf rung. A run of equal bounds is one bucket holding
//     the SUM of the run's counts, as Prometheus's coalesceBuckets adds
//     them (`le="1"` and `le="1.0"` are two series of one bucket).
//   - The emitter prepares the ladder the way Prometheus's BucketQuantile
//     does (promql/quantile.go): it coalesces equal bounds, then applies
//     ensureMonotonicAndIgnoreSmallDeltas — the monotonic repair that also
//     holds a rung within a relative 1e-12 of the kept rung below it at that
//     rung, on a ladder of up to chsql's classicRepairExactRungCap rungs
//     and without the tolerance above it — and reads the observation total
//     off the repaired top rung. A producer hands over its ladder as it is:
//     rungs that went negative through a rate, a merged ladder whose
//     independently folded rungs dip, and float-evaluated rungs all reach
//     the repair. A ladder without its +Inf rung reaches the node as one
//     with no observations (empty arrays), which the emitter answers NaN.
//   - Phi is a scalar literal; PhiExpr is the computed-phi sibling
//     (typically a ScalarSubquery built from `scalar(<vector>)`) and
//     takes precedence over Phi at emit time. A phi outside [0, 1] or NaN
//     answers -Inf / +Inf / NaN before the ladder is read, as
//     BucketQuantile does; a literal phi's answer is resolved at emit
//     time and a computed phi's at run time.
//   - GroupBy + GroupByAliases match the wrapping Aggregate / Project
//     contract used elsewhere in the metrics pipeline (PromQL aggregations
//     drop __name__; the Sample wrapping is the caller's responsibility).
//   - This node handles the classic-histogram path; the exponential-histogram
//     variant (otel_metrics_exponential_histogram) is HistogramQuantileNative,
//     a sibling node, so dispatch stays one switch in lowerCall.
//
// The chsql emitter renders the interpolation as a CH expression chain
// over arrayCumSum / arrayFirstIndex with the standard edge cases
// (phi outside [0, 1], empty, overflow into the +Inf bucket).
type HistogramQuantile struct {
	Input Node
	Phi   float64
	// PhiExpr is the computed-phi alternative to Phi (mutually
	// exclusive; PhiExpr wins when non-nil). See the IR contract above.
	PhiExpr              Expr
	BucketCountsColumn   string
	ExplicitBoundsColumn string

	// BucketCountsSigned declares that the ladder holds evaluated float
	// samples — the `le`-labelled samples of an ordinary float expression,
	// reassembled per series — whose counts may be negative or NaN
	// (`delta`, `deriv`, negation, `0 / 0`, …). The emitter's own kernel
	// answers such a ladder as Prometheus's BucketQuantile does; the
	// lowering keeps it off ClickHouse's native rank walk
	// (UseNativeQuantileAggregate), whose linear scan parts from
	// BucketQuantile's binary search at a NaN rung. Ladders folded from
	// per-bucket counts, or from rates of them, are non-negative and finite,
	// and leave this false.
	BucketCountsSigned bool

	// GroupBy + GroupByAliases name the per-series projection from the
	// inner subquery. The emitter projects each as `<expr> AS <alias>`
	// in the outer SELECT so the wrapping Sample projection can pick
	// them up by name. Typical content: a single MapAccess on the
	// Attributes column when the lowering reads a raw histogram row;
	// expression-shape mirrors chplan.Aggregate.
	GroupBy        []Expr
	GroupByAliases []string

	// MetricNameColumn, AttributesColumn, TimestampColumn are surfaced
	// in the output row for the Sample wrapping that lower.go applies
	// downstream. Wrapping logic in lowerHistogramQuantile fills the
	// Sample contract from these names (mirroring wrapAggregateForSample
	// in lower.go).
	MetricNameColumn string
	AttributesColumn string
	TimestampColumn  string

	// Fraction, when set, makes the node answer Prometheus's BucketFraction
	// (promql/quantile.go) between Fraction.Lower and Fraction.Upper instead
	// of a quantile, over the same prepared ladder: coalesced like the
	// quantile's, without the monotonic repair, which BucketFraction does
	// not apply. Phi and PhiExpr are ignored, and UseNativeQuantileAggregate
	// must be false: ClickHouse has no native fraction aggregate.
	Fraction *HistogramFraction

	// UseNativeQuantileAggregate selects the ClickHouse-native
	// quantilePrometheusHistogram(phi)(le, cum) rank-walk aggregate instead
	// of the hand-rolled arrayCumSum / arrayFirstIndex interpolation chain
	// (chsql.emitHistogramQuantile). Set exactly once at lowering time from
	// the boot-wired promql.QuantileRankWalkLowerer strategy — see
	// [promql.NativeQuantileRankWalkLowerer] — which cmd/cerberus wires ONLY
	// when chopt resolved the quantile_prom_histogram feature (floor 25.10)
	// at boot. Every classic-histogram-quantile shape this codebase builds
	// is eligible (unlike the timeSeries*ToGrid family there is no per-shape
	// fallback), so the field is a plain bool rather than a node-type split.
	UseNativeQuantileAggregate bool

	// NativeKernel, when set, is the name of the ClickHouse function that
	// answers the quantile: xCerbHistogramQuantile, the native kernel of
	// Prometheus's BucketQuantile (internal/xcerb), called once per row over
	// the ladder as the producer hands it over. It takes precedence over
	// UseNativeQuantileAggregate, which stays what it would be without the
	// kernel, so clearing NativeKernel ([WithoutNativeKernels]) leaves the
	// statement a server without the kernel gets. Set at lowering time by
	// [promql.KernelQuantileRankWalkLowerer], and empty on a node with a
	// computed phi or with Fraction set.
	NativeKernel string
}

// HistogramFraction carries histogram_fraction's two bounds, each a
// literal or a computed scalar expression.
type HistogramFraction struct {
	Lower Expr
	Upper Expr
}

// Equal reports whether f and o carry equal bounds; two nil values are equal.
func (f *HistogramFraction) Equal(o *HistogramFraction) bool {
	if f == nil || o == nil {
		return f == o
	}
	return f.Lower.Equal(o.Lower) && f.Upper.Equal(o.Upper)
}

func (*HistogramQuantile) planNode() {}

func (h *HistogramQuantile) Children() []Node { return []Node{h.Input} }

func (h *HistogramQuantile) Equal(other Node) bool {
	o, ok := other.(*HistogramQuantile)
	if !ok {
		return false
	}
	if (h.PhiExpr == nil) != (o.PhiExpr == nil) {
		return false
	}
	if h.PhiExpr != nil && !h.PhiExpr.Equal(o.PhiExpr) {
		return false
	}
	if !h.Fraction.Equal(o.Fraction) {
		return false
	}
	if h.Phi != o.Phi ||
		h.BucketCountsColumn != o.BucketCountsColumn ||
		h.ExplicitBoundsColumn != o.ExplicitBoundsColumn ||
		h.BucketCountsSigned != o.BucketCountsSigned ||
		h.MetricNameColumn != o.MetricNameColumn ||
		h.AttributesColumn != o.AttributesColumn ||
		h.TimestampColumn != o.TimestampColumn ||
		h.UseNativeQuantileAggregate != o.UseNativeQuantileAggregate ||
		h.NativeKernel != o.NativeKernel ||
		len(h.GroupBy) != len(o.GroupBy) ||
		len(h.GroupByAliases) != len(o.GroupByAliases) {
		return false
	}
	for i := range h.GroupBy {
		if !h.GroupBy[i].Equal(o.GroupBy[i]) {
			return false
		}
	}
	for i := range h.GroupByAliases {
		if h.GroupByAliases[i] != o.GroupByAliases[i] {
			return false
		}
	}
	if h.Input == nil || o.Input == nil {
		return h.Input == o.Input
	}
	return h.Input.Equal(o.Input)
}
