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
//     ExplicitBoundsColumn as Array columns (typically a Scan or Filter
//     over the classic-histogram table; for `sum by(...)` aggregation,
//     a chplan.Aggregate that element-wise-sums the arrays via
//     `sumForEach` and groups by GroupBy).
//   - BucketCountsColumn is PER-BUCKET by default, and the emitter
//     cumulates it itself with arrayCumSum. BucketCountsCumulative flips
//     the contract for Inputs that already carry a per-`le` ladder — see
//     its own doc.
//   - Whatever the input mode, the emitter prepares the ladder the way
//     Prometheus's BucketQuantile does (promql/quantile.go): it coalesces
//     equal bounds, then applies ensureMonotonicAndIgnoreSmallDeltas — the
//     monotonic repair that also snaps a rung within a relative 1e-12 of
//     the one below it — and reads the observation total off the repaired
//     top rung. A producer hands over its ladder as it is: per-bucket
//     counts that went negative through a rate, a merged ladder whose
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

	// BucketCountsCumulative declares that BucketCountsColumn already
	// holds the CUMULATIVE per-`le` ladder (Prometheus's own bucket
	// representation) rather than per-bucket counts, so the emitter must
	// not arrayCumSum it and must read the observation total off the
	// ladder's top rung instead of summing the array.
	//
	// The classic-histogram bucket-layout merge sets this: folding rows
	// whose ExplicitBounds differ is only well-defined in the cumulative
	// domain (a per-bucket count means nothing without the layout it was
	// measured against), so the merge projection emits a ladder over the
	// union of bounds. A run of equal bounds in a cumulative ladder is
	// one bucket holding the SUM of the run's counts, as Prometheus's
	// coalesceBuckets adds them (`le="1"` and `le="1.0"` are two series of
	// one bucket); in a per-bucket array it is one layout entry listed
	// twice, and the run keeps its first rung.
	BucketCountsCumulative bool

	// BucketCountsSigned declares that the cumulative ladder holds
	// evaluated float samples — the `le`-labelled samples of an ordinary
	// float expression, reassembled per series — whose counts may be
	// negative or NaN (`delta`, `deriv`, negation, `0 / 0`, …). Only
	// meaningful with BucketCountsCumulative. The emitter's own kernel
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
		h.BucketCountsCumulative != o.BucketCountsCumulative ||
		h.BucketCountsSigned != o.BucketCountsSigned ||
		h.MetricNameColumn != o.MetricNameColumn ||
		h.AttributesColumn != o.AttributesColumn ||
		h.TimestampColumn != o.TimestampColumn ||
		h.UseNativeQuantileAggregate != o.UseNativeQuantileAggregate ||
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
