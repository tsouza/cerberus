package chplan

import "time"

// RangeWindowAnchorColumn is the column name the matrix-shape RangeWindow
// emitters give the per-step anchor timestamp ("anchor_ts"). It is the IR-level
// contract between the emitter (which produces the column) and the chplan
// Projects / API result adapters that reference it — re-projecting it into the
// TimeUnix slot, offset-relabeling it, or grouping by it. chsql's
// RangeWindowAnchorAlias aliases this so every layer names the column once.
const RangeWindowAnchorColumn = "anchor_ts"

// OffsetReanchoredAnchorExpr builds `anchor_ts + toIntervalNanosecond(offset)`
// — the IR expression that re-anchors a matrix window's offset-SHIFTED
// anchor_ts back onto the unshifted request grid. The fan-out matrix emitters
// keep anchor_ts offset-shifted (chsql gridAnchorFrag), but a reducing window's
// result is reported on the unshifted grid, so the consumers that read the bare
// anchor_ts — the Prom sample-projection adapter (wrapWithSampleProjection) and
// the last/first_over_time preserve-__name__ lowering wrapper — add the offset
// back with this. Offset enters with its sign (a negative/forward offset
// subtracts). Shared so the two call sites cannot drift.
func OffsetReanchoredAnchorExpr(offset time.Duration) Expr {
	return OffsetReanchoredColumnExpr(RangeWindowAnchorColumn, offset)
}

// OffsetReanchoredColumnExpr builds the offset-reanchoring expression for a
// schema-declared anchor column, including a non-canonical alias.
func OffsetReanchoredColumnExpr(column string, offset time.Duration) Expr {
	return &Binary{
		Op:   OpAdd,
		Left: &ColumnRef{Name: column},
		Right: &FuncCall{
			Fn:   FnToIntervalNanosecond,
			Args: []Expr{&LitInt{V: offset.Nanoseconds()}},
		},
	}
}

// RangeWindow is a PromQL-style range-vector aggregation: for each step
// across [Start, End] (inclusive), compute Func over the rows whose
// timestamp lies within [step-Range, step]. Used to lower expressions like
// `rate(metric[5m])` and `sum_over_time(metric[1h])`.
//
// Input shapes (the emitter discriminates at render time):
//
//   - Row-shape relation (PromQL / LogQL): every row carries the
//     per-sample (RoleTimestamp, ValueColumn) pair plus the GroupBy
//     series identity. The emitter (internal/chsql/range_window.go)
//     produces ClickHouse SQL using the windowed-array idiom: GROUP BY
//     series, build a sorted (ts, value) array via groupArray +
//     arraySort, arrayFilter to the per-step window, then apply the
//     function-specific aggregation. Func names the PromQL operator
//     (`rate`, `*_over_time`, …); TimestampColumn is the public output
//     alias and ValueColumn is still the input/output value name.
//
//   - MetricsAggregate input (TraceQL): the underlying relation is a
//     chplan.MetricsAggregate whose Inner is a per-span Scan/Filter
//     tree. Func is ignored — MetricsAggregate.Op carries the
//     per-bucket reducer. The emitter renders a time-bucketed matrix
//     via arrayJoin(range(...)) over [Start, End] spaced by Step,
//     applying the Op-specific CH aggregate per bucket. TimestampColumn
//     is required (it names the per-span Timestamp on Inner);
//     ValueColumn is unused (the metric value is the reduce of Attr).
//     Step must be > 0 in this mode.
type RangeWindow struct {
	Input Node

	// Func is the PromQL range function: "rate", "increase", "delta",
	// "avg_over_time", "sum_over_time", "min_over_time", "max_over_time",
	// "count_over_time", "last_over_time", ...
	Func string

	// Range is the [duration] window from the PromQL source.
	Range time.Duration

	// Step is the evaluation step (the resolution of the produced series).
	// Zero means instant query (a single step at End).
	Step time.Duration

	// OuterRange enables PromQL subquery emission: when non-zero the
	// emitter produces one row per anchor across [End - OuterRange, End]
	// spaced by Step (end-inclusive), rather than the instant single-anchor
	// shape. Set by the subquery lowering for `<expr>[<OuterRange>:<Step>]`.
	// Zero (the default) preserves today's instant semantics.
	//
	// Step must be > 0 whenever OuterRange > 0 — number of anchors is
	// OuterRange/Step + 1.
	OuterRange time.Duration

	// Identity reports whether the range function is the no-op
	// "evaluate the last sample in window" path used by bare-vector
	// subqueries (`up[5m:1m]`). When true, Func is ignored and the
	// emitter renders `if(length(window_vals) > 0,
	// window_vals[length(window_vals)], nan)`. Cleaner than overloading
	// Func with an "identity" sentinel.
	Identity bool

	// Start / End define the eval grid the function is evaluated at.
	// Both zero means the emitter substitutes ClickHouse `now64()` for the
	// query-time anchor, which keeps test fixtures deterministic (the SQL
	// text is the same regardless of wall-clock).
	Start time.Time
	End   time.Time

	// Offset is the PromQL `offset` modifier shifted onto the inner
	// VectorSelector. Subtracted from End at emit time so the window
	// becomes [End - Offset - Range, End - Offset]. Zero means no offset.
	Offset time.Duration

	// StepAlign requests that the matrix anchor grid be snapped so anchors
	// land on absolute-epoch multiples of Step — PromQL subquery
	// inner-sample-grid semantics. Reference Prometheus evaluates a
	// subquery's inner samples at timestamps `interval * ((endTs - offset)
	// / interval)`, i.e. epoch-aligned (phase 0), independent of the outer
	// request's start/step. When true the emitter floors the anchor-grid
	// base to `fromUnixTimestamp64Nano(intDiv(toUnixTimestamp64Nano(End),
	// Step) * Step)` (after offset) so the fan-out lands on phase-0
	// timestamps. The outer query_range eval grid leaves this false — it
	// uses the user-supplied start + k*Step grid (not epoch-aligned).
	StepAlign bool

	// TimestampColumn names the public timestamp output alias. Ordinary
	// range-window emitters resolve physical samples from RoleTimestamp on
	// Input; an outer RangeWindow over a nested matrix RangeWindow resolves
	// window membership from the inner RoleAnchor instead. The special
	// Metrics* dispatches also use it as their nested source name; downsample
	// emission is output-only.
	TimestampColumn string

	// ValueColumn names the column carrying the per-sample float value
	// on Input (typically "Value" for OTel-CH).
	ValueColumn string

	// PredictLinearPairsColumn asks the predict_linear emitter to project
	// the window's (timestamp, value) pairs beside its value. The pinned-range
	// lowering fits the fixed window again at every step of the request grid
	// through FnPromPredictLinearGrid, because Prometheus fits the regression
	// with each step's evaluation instant as the intercept time even though
	// an absolute @ modifier keeps the input window fixed.
	PredictLinearPairsColumn string

	// PredictLinearInterceptShift is the Int64 count of milliseconds from the
	// window's anchor to the intercept time predict_linear fits its
	// regression at: Prometheus's evaluation instant, which an offset or an
	// @ modifier moves away from the window's right edge. nil fits at the
	// anchor.
	PredictLinearInterceptShift Expr

	// TimeShiftMillis is how far, in milliseconds, the instants of the
	// grid this window reads sit after the instants Prometheus evaluated
	// that grid at. The PromQL lowering moves a constant subquery whose
	// instants ClickHouse cannot represent by a multiple of its steps,
	// which leaves every window and grid alignment intact. A function that
	// returns a sample's timestamp as its value (ts_of_*_over_time)
	// subtracts it. Zero for every window over an unshifted grid.
	TimeShiftMillis int64

	// StartBeyond and EndBeyond are how far the start and the end of the
	// window Prometheus reads lie outside the window this node reads, which
	// the PromQL lowering cuts back to the instants a stored timestamp can
	// take. No sample lies in the cut-off parts, so the cut window holds
	// the same samples; rate, increase and delta extrapolate to
	// Prometheus's own edges by adding them to the distances from the
	// window's first and last samples to its edges, and rate divides by
	// the uncut length. Zero for an uncut window.
	StartBeyond, EndBeyond time.Duration

	// IgnoreInputTemporality suppresses the optional RoleTemporality carried
	// by Input. Native strategy clones set this after filtering out DELTA rows;
	// it carries no physical column name and cannot select an input by spelling.
	IgnoreInputTemporality bool

	// DeltaPrefixAggregateInput is the optional second scan side-feeding
	// exact, retention-independent DELTA-temporality prefix reconstruction
	// (cerberus issue #2389). When non-nil it names a Node reading the
	// operator-provisioned DELTA-prefix aggregate table
	// (schema.Metrics.DeltaPrefixTable), already shaped by
	// internal/promql/lower.go's augmentDeltaPrefixAggregateAttributes —
	// the SAME selectorAttributesExpr(ctx, s) tower Input's own Attributes
	// projection uses, just re-hosted over the aggregate table's
	// (MetricName, Attributes, BucketStart, PartialSum) row shape instead
	// of Input's canonical (MetricName, Attributes, TimeUnix, Value[,
	// AggregationTemporality]) quadruple. Because both Projects alias
	// their shaped column to the same name, chsql's existing name-based
	// GroupBy resolution (plainGroupColumnNames / collectGroupByFrags)
	// joins the two sides correctly without any new join-key derivation —
	// see internal/chsql/range_window.go's deltaPrefixAggregateSource.
	//
	// nil (the default) — the pre-#2389 bounded-lookback approximation
	// (CERBERUS_DELTA_PREFIX_LOOKBACK / instantDeltaPrefixSource's single
	// scalar scan over Input alone) remains cerberus's only
	// DELTA-prefix-reconstruction mechanism for this RangeWindow. Only a
	// deployment whose schema names a DeltaPrefixTable gets this field
	// populated at lowering time; the chsql emitter separately gates
	// actually CONSUMING it on the query-path enable flag
	// (config.Config.DeltaPrefixReadEnabled /
	// CERBERUS_DELTA_PREFIX_READ_ENABLED — deliberately a DIFFERENT knob
	// from the schema-provisioning CERBERUS_SCHEMA_DELTA_PREFIX_ENABLED,
	// see that field's doc for why), so populating this field alone changes
	// no emitted SQL.
	//
	// NOTE ON invariant 12 (no result caching): reading this
	// operator-provisioned AggregatingMergeTree table is NOT query-result
	// caching — it is a normal table scan against schema cerberus itself
	// keeps in ClickHouse (mirroring how Input already reads whatever base
	// table the schema names), re-aggregated fresh on every query. No
	// per-query answer is stored or reused across requests.
	DeltaPrefixAggregateInput Node

	// GroupBy lists the expressions that identify a series for grouping
	// (typically `[ColumnRef("Attributes")]` for OTel-CH, since the map
	// column carries all the labels). May be nil/empty, in which case
	// the emitter does not group — all rows are treated as one series.
	GroupBy []Expr

	// Scalars carries the scalar arguments threaded onto the range
	// function by the lowering layer. Used by `predict_linear(v, t)`
	// (single scalar — predict horizon in seconds) and
	// `holt_winters(v, sf, tf)` (smoothing factor + trend factor).
	// Empty for the simpler range functions (rate / increase /
	// *_over_time / log_rate) that take no extra parameters.
	Scalars []float64

	// ScalarExprs is the computed-scalar sibling of Scalars: when
	// non-empty it carries one Expr per scalar argument (typically a
	// ScalarSubquery built from a `scalar(<vector>)` argument, possibly
	// composed with literals through Binary nodes) and takes precedence
	// over Scalars at emit time. Set by the PromQL lowering for
	// `predict_linear(v[r], scalar(x))` and
	// `quantile_over_time(scalar(x), v[r])` — the shapes whose scalar
	// parameter the reference engine computes per evaluation. Mutually
	// exclusive with Scalars: a lowering populates one or the other.
	ScalarExprs []Expr

	// Variants carries the FUSED multi-arm shape: when it holds more than
	// one entry, this single window evaluates every entry's range function
	// over ONE pass of Input and unpivots the results into one row per
	// (series, anchor, variant), stamping the entry's Label into
	// VariantColumn. Func / ValueColumn describe no arm in that mode and
	// are ignored by the emitter; each arm names its own pair.
	//
	// The construct that produces it is LogQL's `variants(m0, m1, …) of
	// ({selector}[r])`, whose arms share a selector by definition — see
	// internal/logql/variants.go. Without fusion each arm lowers to its own
	// Scan/Filter subtree and ClickHouse reads the log table once per arm:
	// a two-arm query measured 10.0M read_rows / 794 MiB against the fused
	// shape's 5.0M / 510 MiB on the same 5M-row table, and a three-arm one
	// 15.0M / 1.27 GiB against the same 5.0M / 510 MiB (issue #1501). A CTE
	// cannot express the saving — ClickHouse inlines a multiply-referenced
	// CTE and re-reads per reference — so the single pass has to be a
	// single aggregation, which is what this field asks the emitter for.
	//
	// Empty (the default) is the ordinary single-arm window. A one-entry
	// Variants is rejected rather than fused: a lone arm has nothing to
	// share a pass with, so it stays on the ordinary path.
	Variants []RangeWindowVariant

	// VariantColumn names the output column carrying the per-row arm Label
	// in the fused shape ("__variant__" for LogQL). Required when Variants
	// is populated, unused otherwise.
	VariantColumn string

	// InstantScanBounded records, as an IR-level property, that this
	// INSTANT (OuterRange == 0) windowed-array leaf RangeWindow has had
	// its scan-prune bound established: the innermost groupArray read is
	// constrained to `TimestampColumn > End - range AND
	// TimestampColumn <= End` (offset-shifted, End-or-now anchored). The
	// predicate text itself is rendered at emit time by the windowed-array
	// emitters (instantWindowScanBoundsFrags / the OverTimeDirect WHERE);
	// this flag is the contract object the optimizer and emit guard verify.
	//
	// Without the bound ClickHouse cannot prune granules: the innermost
	// groupArray materialises the full per-series retention before the
	// post-groupArray arrayFilter discards out-of-window samples.
	//
	// The flag lives on the RangeWindow (not the Scan) because the bound is
	// pushed at the innermost groupArray level — over whatever the windowed
	// Input renders to (a bare Scan, a Filter(Scan), a UnionAll of
	// per-table scans, or another window's per-anchor output) — so it is
	// Input-shape-independent.
	//
	// Established once by AttachInstantScanTimeBounds (and the optimizer's
	// NormalizeScanTimeBound analyzer rule) for the instant windowed-array
	// LEAF shape only (Input is not a MetricsAggregate /
	// MetricsHistogramOverTime / MetricsCompare — those carry their own
	// emit-time bound; the matrix OuterRange>0 paths bound via
	// maybePushInnerScanTimeBounds). false means "not an instant
	// windowed-array leaf, or not yet established". The fail-closed
	// RequireScanTimeBound analyzer rejects an instant windowed-array leaf
	// whose flag is still false, and the emitters fail closed too, turning
	// the recurring unbounded-scan bug class
	// (#1027 / #1048 / #1056 / #1059 / #1080 / #1088 / #1089 / #1098) into
	// an enforced plan-build invariant rather than a per-emitter memory.
	InstantScanBounded bool

	// LagAdjacency asks the matrix-shape (OuterRange > 0) emitter to render
	// changes / resets / irate / idelta via ONE sorted lagInFrame/leadInFrame
	// annotation pass over Input plus fixed-size per-anchor accumulators,
	// instead of the groupArray + arraySort + arrayPopBack/arrayPopFront
	// array fold (cerberus issue #2759). Set only by the boot-wired
	// promql.LagAdjacency{Changes,Resets,Irate,Idelta}Lowerer strategies —
	// never read as a per-query feature flag — and only for the four Func
	// values those strategies own; every other Func ignores it.
	//
	// The array-fold path re-derives each adjacent (prev, curr) sample pair
	// once per COVERING ANCHOR (up to Range/Step+1 times for one pair), since
	// the pair only exists inside the per-anchor groupArray. The annotation
	// pass instead computes each raw sample's (prev_ts, prev_val) ONCE, via a
	// PARTITION BY <series key> ORDER BY ts, value ROWS BETWEEN UNBOUNDED
	// PRECEDING AND CURRENT ROW window, and carries the pair through the
	// existing sample-anchor fan-out (sampleAnchorFanoutFrag) unchanged; the
	// per-(series, anchor) reduction becomes a fixed-size accumulator
	// (sumIf for changes/resets, argMaxIf for irate/idelta) instead of an
	// O(window) array. See chsql/range_window_lag_adjacency.go for the emit
	// side and internal/chplan/sliceinvariant.go's RangeWindow entry for why
	// this remains slice-invariant despite reading a window function.
	//
	// false (the default) keeps the unchanged array-fold emission — the
	// permanent, always-available fallback the FeatureLagInFrameAdjacency
	// chopt kill-switch resolves to.
	LagAdjacency bool

	// FixedAccumulatorExtrapolated asks the matrix-shape (OuterRange > 0)
	// emitter to render rate() / increase() / delta() via per-(series,
	// anchor) fixed-size aggregates (count/min/max/argMin/argMax/sumIf)
	// instead of the groupArray + arraySort + arrayFilter array fold
	// (cerberus issue #2760). Set only by the boot-wired
	// promql.FixedAccumulator{Rate,Increase,Delta}Lowerer strategies — never
	// read as a per-query feature flag.
	//
	// The array-fold path this narrows needs the FIRST and LAST sample of
	// each anchor's window (Prom's extrapolatedRate boundary correction), not
	// merely adjacent pairs, so it cannot reuse LagAdjacency's shape
	// directly. See chsql/range_window_fixed_accumulator.go for the emit
	// side (including the duplicate-timestamp dedup this shape needs that
	// LagAdjacency's own targets never did) and
	// internal/chplan/sliceinvariant.go's RangeWindow entry for why this
	// remains slice-invariant despite reading window functions.
	//
	// false (the default) keeps the unchanged array-fold emission — the
	// permanent, always-available fallback the
	// FeatureFixedAccumulatorExtrapolated chopt kill-switch resolves to.
	FixedAccumulatorExtrapolated bool

	// SortedSlabOverTime asks the matrix-shape (OuterRange > 0) emitter to
	// render sum_over_time() / avg_over_time() / first_over_time() /
	// stddev_over_time() / stdvar_over_time() / mad_over_time() via a single
	// per-series groupArray (the "slab") sliced once per anchor with
	// arrayFilter, instead of the sample-side arrayJoin fan-out +
	// GROUP BY (series, anchor) regroup (cerberus issue #2761, widened to
	// this full set by issue #2804). Peak memory tracks one sorted array per
	// series rather than one per (series, anchor) group. Set only by the
	// boot-wired promql.SortedSlabOverTimeLowerer strategy — never read as a
	// per-query feature flag.
	//
	// Scoped to exactly the six functions above: each one's per-window
	// reducer, evaluated via overTimeArrayValueFrag (chsql/range_window.go),
	// is a pure function of the sliced window's ELEMENT ORDER over an
	// identically-ordered slice — sum_over_time/avg_over_time's arraySum/
	// arrayAvg fold left-to-right (the SAME float-addition order the
	// array-fold's identical reducers over window_vals use);
	// first_over_time picks a fixed POSITION (vals[1]); stddev_over_time/
	// stdvar_over_time run the two-pass moment computation
	// (varPopTwoPassFrag) twice over that same order; mad_over_time's
	// nested medians are order-independent (CH's quantileExactInclusive
	// sorts internally) but still need the SAME element SET, which the
	// order-preserving slice guarantees. See chsql/range_window_sorted_slab.go
	// for the full per-function order/precision argument and the emit side,
	// and internal/chplan/sliceinvariant.go's RangeWindow entry for why this
	// remains slice-invariant regardless of which of the six is chosen.
	// last_over_time is deliberately NOT in this set — see
	// promql.SortedSlabOverTimeLowerer's own doc for why its existing native
	// FeatureTSGridLastOverTime staleness-resample arm already answers the
	// same question with more precise semantics.
	//
	// false (the default) keeps the unchanged array-fold emission — the
	// permanent, always-available fallback the FeatureSortedSlabOverTime
	// chopt kill-switch resolves to.
	SortedSlabOverTime bool

	// DownsampleTierInput is the optional second scan side-feeding the
	// operator-provisioned downsampled long-range tier (cerberus issue
	// #2751): a Scan of schema.DownsampleTierTable, filtered by the SAME
	// label matchers Input's own selector applies, projected under the
	// SAME selectorAttributesExpr(ctx, s) tower Input's own Attributes
	// projection uses — see internal/promql/lower.go's
	// buildDownsampleTierArm, the direct sibling of
	// buildDeltaPrefixAggregateArm. Populated ONLY by the boot-wired
	// promql.DownsampleTier{Irate,Idelta,LastOverTime}Lowerer strategies
	// (chopt.FeatureDownsampleTier) — unlike DeltaPrefixAggregateInput,
	// never by the base lowering unconditionally, because this is a whole
	// alternate lowering the query either takes or does not (see
	// DownsampleTier below), not a supplementary join side every Func
	// value tolerates having populated-but-unconsumed.
	//
	// nil (the default) — every deployment that hasn't wired the feature
	// keeps the pre-existing raw-scan RangeWindow emission, byte-identical
	// to pre-#2751 SQL.
	DownsampleTierInput Node

	// DownsampleTier reports whether the emitter should render this node by
	// reading DownsampleTierInput's bucketed AggregateFunction state instead
	// of windowing Input's raw per-sample rows (cerberus issue #2751). Set
	// ONLY when DownsampleTierInput is non-nil AND the boot-wired
	// DownsampleTier*Lowerer strategy's resolution-aware eligibility check
	// passed (Func is irate/idelta/last_over_time, Range equals the tier's
	// fixed bucket, and the query_range grid is bucket-aligned with
	// Step >= bucket) — never read as a per-query feature flag.
	//
	// false (the default) keeps the unchanged raw-scan emission — the
	// permanent, always-available fallback the FeatureDownsampleTier chopt
	// kill-switch resolves to, and the ONLY path rate() / increase() /
	// delta() ever take (see chopt.FeatureDownsampleTier's own doc for why
	// those three are structurally never eligible).
	DownsampleTier bool

	// NativeGroupArray asks the array-fold emitter to assemble the per-series
	// (timestamp, value) sample array via the native `timeSeriesGroupArray`
	// aggregate instead of `groupArray` + `arraySort` (+, where the site
	// already dedups, the arrayReverse/arrayCompact/arrayReverse dedup
	// triple) — cerberus issue #2749. A plain emission-detail bit, not a
	// swappable strategy: it never changes WHICH Lowerer a rate/increase/
	// delta query resolves to (that stays this family's usual Native /
	// FixedAccumulator / Fanout tiering), only how the innermost array-fold
	// tier — reachable as any of those tiers' ultimate fallback — assembles
	// its sample array. Set unconditionally from the boot-resolved
	// chopt.FeatureTSGridGroupArray verdict wherever the emitter reaches an
	// eligible site; never read as a per-query feature flag.
	//
	// Consulted only at the three sites that already carry the dedup triple
	// and assemble a plain (non-split-window) binary (ts, value) array: the
	// windowed-array instant path, the windowed-array matrix path's
	// non-temporality-split regroup, and the fused multi-anchor slab. The
	// split-window groupArrayIf sites and the fused multi-arm variant tower
	// never read this field — see chopt.FeatureTSGridGroupArray's own doc for
	// why both stay on the hand-rolled idiom.
	//
	// false (the default) keeps the unchanged groupArray+arraySort(+dedup)
	// emission — the permanent, always-available fallback the
	// FeatureTSGridGroupArray chopt kill-switch resolves to.
	NativeGroupArray bool

	// DistinctSampleRows declares that the rows this window reduces are
	// METRIC SAMPLES whose identity is the (timestamp, value) pair, so two
	// stored rows carrying the SAME (timestamp, value) are one sample
	// written twice rather than two observations. Every emitter that
	// materialises this window's sample multiset must then reduce the
	// DISTINCT (timestamp, value) rows in it (cerberus issue #2914).
	//
	// Why that is the right identity, and why it is a per-node declaration
	// rather than an emitter-wide rule:
	//
	//   - For a metric sample it matches Prometheus exactly. Its TSDB
	//     appender (tsdb.memSeries.appendable) accepts a re-append of a
	//     sample it already holds as a silent no-op when the value's bits
	//     match, and REJECTS it with ErrDuplicateSampleForTimestamp when
	//     they differ. So a repeated identical row is storage duplication
	//     that upstream absorbs — cerberus must too — while a same-timestamp
	//     pair with different values is a conflict upstream never stores and
	//     cerberus does not arbitrate here (cerberus issue #2905: both rows
	//     count, and those fixtures are parity-exempt).
	//   - For a LOG LINE or a SPAN it is NOT the right identity. A LogQL
	//     `unwrap` sample's row identity is the log entry, and two different
	//     entries at one timestamp can unwrap to the same value; collapsing
	//     them would drop an event Loki counts. The LogQL and TraceQL heads
	//     therefore leave this false and their windows keep every row.
	//
	// Relationship to the rate family's stronger collapse: rate / increase /
	// delta reduce to ONE sample per distinct TIMESTAMP (keeping the
	// max-valued row) because their extrapolation arithmetic cannot evaluate
	// a zero-length sample interval — chsql's dedupWindowPairsByTsFrag,
	// cerberus issue #1092. That collapse SUBSUMES this one, so the sites
	// carrying it neither set nor read this field; the two rules agree
	// wherever the question has a defined answer (identical rows) and differ
	// only on the conflicting-value shape upstream rejects at ingest.
	//
	// false (the default) keeps every stored row counted.
	DistinctSampleRows bool

	// SeriesKey, when set, adds the [SeriesKeyColumn] per-series key to the
	// output of a range-matrix window (OuterRange > 0): the window's rows
	// are folded into one row per series, the series are ranked, and the
	// rows are restored with their series' key.
	SeriesKey *SeriesKey
}

// RangeWindowVariant is one arm of a fused multi-arm RangeWindow: the range
// function to evaluate, the per-sample value column it reads, and the label
// stamped into RangeWindow.VariantColumn on the rows it produces.
//
// Every arm reduces the SAME window membership. Arms may share a per-row
// value column when they apply different reducers to the same expression, so
// the emitter builds one sorted (timestamp, distinct-value₀, …) array per
// (series, anchor) and maps each arm to its value slot before reducing it.
type RangeWindowVariant struct {
	// Func is the range function, from the same vocabulary as
	// RangeWindow.Func.
	Func string

	// ValueColumn names this arm's per-sample value column on Input. Multiple
	// arms may name one column when they reduce the same value expression.
	ValueColumn string

	// Label is the value stamped into RangeWindow.VariantColumn for the
	// rows this arm produces (LogQL uses the arm's zero-based index
	// rendered as a decimal string).
	Label string
}

// Equal reports structural equality of two fused-window arms.
func (v RangeWindowVariant) Equal(o RangeWindowVariant) bool {
	return v.Func == o.Func && v.ValueColumn == o.ValueColumn && v.Label == o.Label
}

// FusibleWindowFunc reports whether fn is a range function the FUSED
// multi-arm window can reduce out of the shared per-window sample array.
//
// It is the contract between the two sides of the fused shape: a lowering
// consults it BEFORE building a RangeWindow.Variants, so an arm the emitter
// could not render never reaches the emitter as an error — the query stays on
// the correct-but-slower per-arm path instead. The set is exactly the
// *_over_time family whose value is a reduction over the window's values
// array; the functions with their own bespoke emission (rate / increase /
// delta and the pairwise / extrapolating forms, quantile_over_time's sorted
// interpolation, the ts_of_* timestamp pickers) are not members, because they
// read the (timestamp, value) PAIRS rather than a values array.
//
// TestFusibleWindowFuncMatchesEmitter pins this list against the emitter's
// own dispatch in both directions, so neither side can grow a function the
// other does not know about.
func FusibleWindowFunc(fn string) bool {
	switch fn {
	case "sum_over_time",
		"avg_over_time",
		"min_over_time",
		"max_over_time",
		"count_over_time",
		"present_over_time",
		"first_over_time",
		"last_over_time",
		"mad_over_time",
		"stddev_over_time",
		"stdvar_over_time":
		return true
	}
	return false
}

func (*RangeWindow) planNode() {}

// Children returns Input alone, or [Input, DeltaPrefixAggregateInput] when
// the DELTA-prefix aggregate side-scan is populated — mirroring
// MetricsCompare's Inner/optional-RootLookup shape, so every generic tree
// walk (optimizer rewrites, resource-bound accounting, plan Equal via
// recursive Children traversal) reaches the side-scan the same way it
// already reaches Input, rather than silently treating it as an opaque leaf.
func (r *RangeWindow) Children() []Node {
	children := []Node{r.Input}
	if r.DeltaPrefixAggregateInput != nil {
		children = append(children, r.DeltaPrefixAggregateInput)
	}
	if r.DownsampleTierInput != nil {
		children = append(children, r.DownsampleTierInput)
	}
	return children
}

// NumAnchors is the number of subquery anchor points this RangeWindow
// materialises: one row per Step across (End - OuterRange, End], i.e.
// OuterRange/Step + 1, the outer span taken from [RangeWindow.OuterSteps].
// It is the per-series intermediate row count of a PromQL subquery grid
// (the dominant resource axis for a fine-step/long-range subquery like
// `[90d:1s]` = 7.78M). Zero for a non-subquery instant leaf
// (OuterRange == 0) or an unstepped window (Step <= 0). The emitter fans out
// with this same count, so the budget gate and the emit agree on it.
func (r *RangeWindow) NumAnchors() int64 {
	if r.OuterRange <= 0 || r.Step <= 0 {
		return 0
	}
	steps, _ := r.OuterSteps()
	return steps + 1
}

// OuterSteps returns how many whole steps fit in r's outer span and the
// remainder. The outer span is OuterRange, or End − Start when the grid spans
// more than OuterRange, a time.Duration, holds. Step must be positive.
func (r *RangeWindow) OuterSteps() (int64, time.Duration) {
	return SpanSteps(r.OuterRange, r.Start, r.End, r.Step)
}

// InputWindow returns the [start, end) bound r's OWN Input spine must be
// widened to so every anchor r evaluates across [start, end] finds every
// sample its window needs. This is the SINGLE owner of the "how far back
// does a RangeWindow's input need to reach" arithmetic: every re-anchoring /
// widening / grid-prediction pass that walks below a RangeWindow (chplan's
// own ReanchorRange, promql's widenSubquerySpine, and the solver planner's
// grid-prediction walk) calls this instead of re-deriving the formula, so
// the three stay consistent by construction — see issue #1464, where the
// RangeWindow arm of ReanchorRange re-derived `start.Add(-r.Range)` locally
// and silently dropped the Offset term the RangeLWR arm got right.
//
// A matrix-shape window (Step > 0) reduces the samples in
// `(anchor-Offset-Range, anchor-Offset]` at each anchor (the package doc
// above documents the scanned span as [End-Offset-Range, End-Offset]), so
// the union across every anchor in [start, end] needs input covering
// [OffsetSpan] of [start, end]. An instant-shape window (Step <= 0)
// resolves a single anchor itself and is never walked below by these
// passes; InputWindow returns (start, end) unchanged for it so a caller that
// invokes it unconditionally is still safe.
func (r *RangeWindow) InputWindow(start, end time.Time) (time.Time, time.Time) {
	if r.Step <= 0 {
		return start, end
	}
	return OffsetSpan(start, end, r.Offset, r.Range)
}

// OffsetSpan returns the instants a grid of anchors over [start, end] reads
// when each anchor t reads the window (t-offset-reach, t-offset]. The span
// covers that window both for an input that holds absolute instants,
// [start-offset-reach, end-offset], and for an input that applies the same
// offset again itself, [start-reach, end]: a PromQL subquery's RangeWindow
// carries the subquery's offset, as the reducer over it does. For a
// non-negative offset the span is [start-offset-reach, end]; a negative
// offset, which moves every window forward, reaches -offset past end.
func OffsetSpan(start, end time.Time, offset, reach time.Duration) (time.Time, time.Time) {
	return start.Add(-reach).Add(-max(offset, 0)), end.Add(-min(offset, 0))
}

// rangeWindowScalarFieldsEqual compares every flat scalar/bool/string field
// Equal must agree on, split out so Equal's own cyclomatic complexity stays
// under the linter's ceiling (cyclop) — each field this repo adds to
// RangeWindow costs Equal one more branch, and this repo has been adding
// them steadily (LagAdjacency, FixedAccumulatorExtrapolated, ...), so the
// split is the durable fix rather than a one-off dodge.
func rangeWindowScalarFieldsEqual(r, o *RangeWindow) bool {
	if r.Func != o.Func || r.Range != o.Range || r.Step != o.Step || r.Offset != o.Offset {
		return false
	}
	if r.OuterRange != o.OuterRange || r.Identity != o.Identity || r.StepAlign != o.StepAlign ||
		r.IgnoreInputTemporality != o.IgnoreInputTemporality {
		return false
	}
	if r.TimestampColumn != o.TimestampColumn || r.ValueColumn != o.ValueColumn ||
		r.PredictLinearPairsColumn != o.PredictLinearPairsColumn || r.TimeShiftMillis != o.TimeShiftMillis ||
		r.StartBeyond != o.StartBeyond || r.EndBeyond != o.EndBeyond {
		return false
	}
	if r.InstantScanBounded != o.InstantScanBounded || r.LagAdjacency != o.LagAdjacency ||
		r.FixedAccumulatorExtrapolated != o.FixedAccumulatorExtrapolated {
		return false
	}
	if r.SortedSlabOverTime != o.SortedSlabOverTime {
		return false
	}
	if r.DownsampleTier != o.DownsampleTier {
		return false
	}
	if r.NativeGroupArray != o.NativeGroupArray {
		return false
	}
	if r.DistinctSampleRows != o.DistinctSampleRows {
		return false
	}
	return r.VariantColumn == o.VariantColumn
}

func (r *RangeWindow) Equal(other Node) bool {
	o, ok := other.(*RangeWindow)
	if !ok {
		return false
	}
	if !rangeWindowScalarFieldsEqual(r, o) {
		return false
	}
	if !r.Start.Equal(o.Start) || !r.End.Equal(o.End) {
		return false
	}
	if len(r.GroupBy) != len(o.GroupBy) {
		return false
	}
	for i := range r.GroupBy {
		if !r.GroupBy[i].Equal(o.GroupBy[i]) {
			return false
		}
	}
	if len(r.Scalars) != len(o.Scalars) {
		return false
	}
	for i := range r.Scalars {
		if r.Scalars[i] != o.Scalars[i] {
			return false
		}
	}
	if (r.PredictLinearInterceptShift == nil) != (o.PredictLinearInterceptShift == nil) {
		return false
	}
	if r.PredictLinearInterceptShift != nil && !r.PredictLinearInterceptShift.Equal(o.PredictLinearInterceptShift) {
		return false
	}
	if len(r.ScalarExprs) != len(o.ScalarExprs) {
		return false
	}
	for i := range r.ScalarExprs {
		if !r.ScalarExprs[i].Equal(o.ScalarExprs[i]) {
			return false
		}
	}
	if len(r.Variants) != len(o.Variants) {
		return false
	}
	for i := range r.Variants {
		if !r.Variants[i].Equal(o.Variants[i]) {
			return false
		}
	}
	if !optionalNodeEqual(r.DeltaPrefixAggregateInput, o.DeltaPrefixAggregateInput) {
		return false
	}
	if !optionalNodeEqual(r.DownsampleTierInput, o.DownsampleTierInput) {
		return false
	}
	if !r.SeriesKey.Equal(o.SeriesKey) {
		return false
	}
	return r.Input.Equal(o.Input)
}

// optionalNodeEqual compares two possibly-nil optional child nodes (the
// MetricsCompare RootLookup / RangeWindow DeltaPrefixAggregateInput shape):
// equal when both are nil, or both non-nil and structurally Equal. Shared so
// each optional-child Equal method stays a single branch rather than the
// nil-mismatch-check-plus-Equal-call pair inline.
func optionalNodeEqual(a, b Node) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return a == nil || a.Equal(b)
}
