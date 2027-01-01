package chopt

// The structural feature table in docs/clickhouse-optimizations.md (id /
// minVersion / stability) is generated from this registry. Regenerate it with
// `just gen-opt-docs`; CI fails any PR whose generated block drifts. See
// the optdocs subcommand under cmd/cerberus.
//go:generate go run github.com/tsouza/cerberus/cmd/cerberus optdocs -doc ../../docs/clickhouse-optimizations.md

// Feature id constants. Exported so internal/config and internal/engine
// reference the registry by symbol rather than a stringly-typed literal that
// could drift between the registry, the resolver, and the consumers.
const (
	// FeatureAggregationInOrder stamps optimize_aggregation_in_order=1 on a
	// query whose Aggregate GROUP BY is a bare-column prefix of the scanned
	// table's sorting key. Result-equivalent, 24.8-safe (the migration of the
	// dark optimize_aggregation_in_order rule into the registry).
	FeatureAggregationInOrder = "aggregation_in_order"

	// FeatureConditionCache stamps use_query_condition_cache=1 on a
	// predicate-stable read path when the server is >= 25.3. The query
	// condition cache is a cache, so it ships under auto for supporting
	// servers; below 25.3 it is absent from the set (no-op). Two upstream
	// defects make the cache return WRONG RESULTS on most builds between 25.3
	// and the 26.x backports — see conditionCacheUnsafeBuilds — so the feature
	// is withheld there and the client forces the setting to 0.
	FeatureConditionCache = "condition_cache"

	// FeatureTSGridRange opts eligible rate(<counter>[<range>]) query_range
	// shapes onto the native timeSeriesRateToGrid aggregate. Its maturity is
	// Experimental, but it is AUTO-SELECTED on capable servers: the native path
	// is result-correct and runs at flat memory, so auto picks it whenever the
	// server can run it. It is also reachable by the legacy
	// CERBERUS_EXPERIMENTAL_TS_GRID_RANGE alias.
	//
	// IMPORTANT — the floor is 25.9, NOT the 25.6 the aggregate first shipped in.
	// timeSeriesRateToGrid was introduced in 25.6, but it used a CLOSED
	// [anchor-window, anchor] membership window until ClickHouse 25.9 (PR #86588,
	// merged 2025-09-08, "Make the staleness window in timeSeries*() functions
	// left-open and right-closed"). PromQL's range selector is half-open
	// (anchor-window, anchor], matching the fan-out. On a grid-aligned corpus
	// (scrape interval == range) the closed left edge is NOT measure-zero: it
	// admits the sample sitting exactly on anchor-window, so the native path
	// emits a rate at every grid point where reference Prometheus (and the
	// fan-out) emit nothing (< 2 in-window samples). Empirically confirmed wrong
	// on the 25.8 chDB substrate. A 25.6 floor would auto-enable a path that
	// systematically diverges from Prometheus on 25.6-25.8; 25.9 is the first
	// release whose window is Prometheus-equivalent.
	//
	// KNOWN DIVERGENCE, NOT REPAIRABLE HERE — a duplicate (series, timestamp)
	// pair where one sample is NaN collapses inside ClickHouse's own builtin:
	// by scan order before ClickHouse #115920, and to the finite sample from
	// 26.8.1.2041 on, while cerberus's array-fold fan-out elects the NaN on
	// every build. An order-independent scan-side gate exists and is sound,
	// but was measured (cerberus issue #2924) at a ~2.1-2.4x wall-clock tax on
	// this exact path even under the best-case ORDER BY alignment, for no
	// memory benefit — see chsql.nativeTSGridFn's own duplicate-timestamp and
	// "Verdict on the scan-order gate" sections. Aligning the fan-out's rule
	// with #115920's is https://github.com/tsouza/cerberus/issues/3648.
	FeatureTSGridRange = "ts_grid_range"

	// FeatureTSGridResample opts the eligible range-mode instant-vector
	// selection / staleness shape (the query_range bare-selector LWR) onto the
	// native timeSeriesResampleToGridWithStaleness aggregate, retiring the
	// argMax sample-fan-out (internal/chsql.emitRangeLWR). Like ts_grid_range its
	// maturity is Experimental but it is AUTO-SELECTED on capable servers (no
	// legacy env alias — auto picks it, or list it in CERBERUS_CH_OPTIMIZATIONS).
	// It shares the timeSeries*ToGrid family's 25.9 floor (the left-open window
	// fix, PR #86588 — see FeatureTSGridRange) and the same experimental
	// allow_experimental_time_series_aggregate_functions gate. Below 25.9 the
	// closed-left staleness window admits a sample landing exactly on
	// anchor-lookback, diverging from the fan-out's half-open membership.
	FeatureTSGridResample = "ts_grid_resample"

	// FeatureColumnarResultDecode routes the four-column query_range matrix
	// projection through a dedicated ch-go (low-level) columnar decode path
	// instead of the per-row clickhouse-go/v2 Scan path, building each series'
	// label map once per contiguous run rather than once per row. It is a
	// CLIENT-SIDE decode optimization: it touches no server setting and works
	// on any native-protocol server, so it carries NO version floor
	// (AlwaysAvailable). It is opt-in-only (AutoSelect=false): a perf TRADEOFF (a
	// second ch-go dial, not a version-gated win), so auto MUST NEVER select it;
	// it engages only when listed explicitly in CERBERUS_CH_OPTIMIZATIONS —
	// typically alongside auto (`auto,columnar_result_decode`) to keep the
	// version-gated picks. This is the one feature auto leaves to the operator.
	FeatureColumnarResultDecode = "columnar_result_decode"

	// FeatureTSGridChanges opts eligible changes(<v>[<range>]) query_range
	// shapes onto the native timeSeriesChangesToGrid aggregate (the per-window
	// value-change count), retiring the arrayPopBack/arrayPopFront `c != p`
	// fan-out (internal/chsql.emitRangeWindowChanges).
	//
	// IMPORTANT — the floor is 25.9, shared with the rest of the family.
	// timeSeriesChangesToGrid/ResetsToGrid shipped a full quarter after the
	// 25.6 rate/resample aggregates (PR #86010, merged 2025-09-08, ClickHouse
	// 25.9), empirically confirmed ABSENT on the 25.8 chDB substrate. A 25.6
	// floor here would mis-advertise support on 25.6-25.8 servers and 502 with
	// UNKNOWN_AGGREGATE_FUNCTION. (rate/resample share the 25.9 floor for a
	// different reason — the left-open window fix, PR #86588; both PRs landed in
	// 25.9.) The experimental allow_experimental_time_series_aggregate_functions
	// gate is shared with the rest of the family.
	//
	// IMPORTANT — unlike the rest of the timeSeries*ToGrid family, this one is
	// NOT auto-selected. The native builtin overcounts by exactly 1 whenever a
	// window's chronologically-earliest in-window sample is NaN (#1721), and
	// separately implements no NaN-both-sides carve-out at all, so it diverges
	// from reference Prometheus's funcChanges on any NaN-adjacent window —
	// exactly the divergence #1489 fixed in the fan-out kernel
	// (internal/chsql.emitRangeWindowChanges) but cannot patch inside a
	// ClickHouse builtin. Confirmed against a real reference Prometheus on the
	// compatibility/prometheus substrate (ClickHouse 26.5, well above the 25.9
	// floor): auto-selecting this feature emits a wrong answer the instant a
	// NaN-bearing series is queried. AutoSelect is false — like
	// FeatureColumnarResultDecode, it's reachable only via an explicit
	// CERBERUS_CH_OPTIMIZATIONS=ts_grid_changes listing. The gate is
	// ClickHouse's own NaN handling inside the builtin: the posture lifts
	// when a ClickHouse release fixes it, not on any cerberus-side change.
	// Cerberus issue #1721 records the divergence and the reproduction.
	// Re-measured on pinned builds: 26.7.1.1315 onward no longer overcounts
	// a window whose earliest sample is NaN (a lone NaN counts 0, NaN then
	// 40 counts 1, matching funcChanges), but 26.7.13.12 and 26.8.1.2041
	// still count a NaN followed by a NaN as one change where funcChanges
	// counts none, so the posture stands on every current build.
	FeatureTSGridChanges = "ts_grid_changes"

	// FeatureTSGridResets opts eligible resets(<counter>[<range>]) query_range
	// shapes onto the native timeSeriesResetsToGrid aggregate (the per-window
	// counter-reset count), retiring the arrayPopBack/arrayPopFront `c < p`
	// fan-out (internal/chsql.emitRangeWindowResets). Experimental maturity but
	// AUTO-SELECTED on capable servers, same 25.9 floor and same experimental
	// gate as FeatureTSGridChanges (the two are siblings from PR #86010).
	FeatureTSGridResets = "ts_grid_resets"

	// FeatureTSGridDeriv opts eligible deriv(<gauge>[<range>]) query_range
	// shapes onto the native timeSeriesDerivToGrid aggregate (the per-window
	// simple-linear-regression slope), in place of the linearRegression
	// fan-out (internal/chsql.emitRangeWindowDeriv). Experimental maturity but
	// AUTO-SELECTED on capable servers, same experimental gate and the same
	// 25.9 floor as the rest of the family.
	//
	// IMPORTANT — the floor is 25.9, shared with the family. The deriv/
	// predict_linear ToGrid aggregates first shipped in ClickHouse 25.8
	// (PR #84328); the registry pins them to the family's 25.9 floor for
	// consistency (the shared left-open-window fix, PR #86588), so a single
	// probed capability verdict governs every timeSeries*ToGrid member.
	FeatureTSGridDeriv = "ts_grid_deriv"

	// FeatureTSGridPredictLinear opts eligible predict_linear(<gauge>[<range>], t)
	// query_range shapes onto the native timeSeriesPredictLinearToGrid aggregate
	// (the per-window slope*t + intercept forecast), in place of the
	// linearRegression fan-out
	// (internal/chsql.emitRangeWindowPredictLinear). The native path only fires
	// for a single whole-second literal horizon t (the aggregate's 5th
	// parametric arg); computed/fractional horizons stay on the fan-out.
	// Experimental maturity, AUTO-SELECTED on capable servers, same 25.9 floor
	// and same experimental gate as FeatureTSGridDeriv (the two are siblings
	// from PR #84328).
	FeatureTSGridPredictLinear = "ts_grid_predict_linear"

	// FeatureTSGridInstant opts each of rate() / changes() / resets() /
	// deriv() / predict_linear()'s ALREADY-ENABLED native MATRIX strategy
	// (ts_grid_range / ts_grid_changes / ts_grid_resets / ts_grid_deriv /
	// ts_grid_predict_linear) to ALSO cover the INSTANT (single-anchor, Step
	// == 0) query shape — the alerting/recording-rule path, which today
	// always falls back to emitWindowedArrayExtrapolated's per-series
	// groupArray, unbounded on this axis for a wide lookback (`rate(m[1d])`,
	// `rate(m[30d])`; cerberus issue #2748). The emitter feeds the SAME
	// timeSeries*ToGrid aggregate a DEGENERATE one-point grid (start == end
	// == the query's single eval instant), so the flat-memory native
	// aggregation applies to the instant shape exactly as it already does to
	// the matrix one.
	//
	// It is a pure NARROWING of each function's own matrix feature, mirroring
	// FeatureTSGridRecollapse's own relationship to ts_grid_range: with a
	// function's matrix feature off there is no native strategy to extend, so
	// cmd/cerberus only consults ts_grid_instant INSIDE that function's own
	// "matrix feature enabled" branch (nativeRangeLowerers sets a
	// Native*Lowerer's Instant field to `optSet.Has(FeatureTSGridInstant)`
	// only when it is ALSO building that lowerer). This is deliberately a
	// SINGLE feature governing all five functions together — cerberus issue
	// #2748 scoped it that way — rather than five per-function siblings the
	// way changes/resets/deriv/predict_linear split out from ts_grid_range:
	// the instant arm's SQL shape and eligibility contract are identical
	// across all five (nativeTSGridInstantNode), so there is no per-function
	// divergence for a split to encode. changes() nonetheless keeps ITS OWN
	// #1721 carve-out intact: ts_grid_changes stays AutoSelect=false, and the
	// instant arm only fires when ts_grid_changes is ALSO present in
	// EnabledSet (the AND-composition above), so an operator who has not
	// opted into the buggy matrix changes() path never gets the identical
	// bug through the instant one either — the NaN-adjacent overcount lives
	// in timeSeriesChangesToGrid itself, the SAME aggregate the instant arm
	// reads.
	//
	// IMPORTANT — the floor is 26.5, HIGHER than the matrix family's shared
	// 25.9. A degenerate one-point (start == end) grid is exactly the
	// "extreme parameter" shape ClickHouse/ClickHouse#103223 (an overflow in
	// timeSeries*ToGrid's internal grid-index arithmetic for boundary
	// parameter combinations, fixed in 26.5) and #105319 (a staleness-window
	// overflow, backported through 25.8 and 26.3-26.5) both describe; a 25.9
	// floor — correct for the LEFT-OPEN WINDOW fix the matrix family rests
	// on — would auto-reach a server that still carries either overflow.
	// 26.5 is the first release verified to carry BOTH fixes. The boot
	// version probe resolves at (Major, Minor) granularity fine enough to
	// express this floor precisely (see chopt.FeatureTSGridLastOverTime's own
	// 26.6 floor for the identical mechanism), so there is no probe-precision
	// reason to fall back to a coarser number here.
	//
	// AutoSelect is false: 26.5 is a brand-new floor with no fielded
	// validation yet, the same conservative posture
	// FeatureTSGridLastOverTime's own 26.6 bump took — opt-in only via
	// CERBERUS_CH_OPTIMIZATIONS=ts_grid_instant until the floor earns auto
	// promotion. Shares the family's RequiresExperimentalTSGrid gate
	// (allow_experimental_time_series_aggregate_functions).
	//
	// increase() and delta() are OUT OF SCOPE for this feature even though
	// their own native matrix features (ts_grid_increase, ts_grid_delta)
	// already exist: cerberus issue #2748 explicitly defers their instant
	// coverage to a follow-up once each has separately earned it — a scope
	// decision, not a technical gap. No Native{Increase,Delta}Lowerer carries
	// an Instant field.
	FeatureTSGridInstant = "ts_grid_instant"

	// FeatureTSGridRecollapse defers the OTel -> Prometheus label-shaping tower
	// (the mapSort/mapConcat/mapUpdate reshape of the Attributes map) PAST an
	// eligible native rate grid aggregate, so it evaluates once per raw series
	// instead of once per raw sample row. The aggregate runs on the RAW keys
	// under the -State combinator and a second grouping level re-collapses the
	// partial states onto the shaped keys with -Merge (label shaping is
	// non-injective, so several raw series can land on one output series and
	// their samples must be POOLED, not combined arithmetically).
	//
	// It is a pure narrowing of FeatureTSGridRange: with ts_grid_range off
	// there is no native node to defer anything past, so cmd/cerberus only
	// consults this feature inside the ts_grid_range branch. The registry
	// cannot express that dependency directly, so the two carry the same 25.9
	// floor and the same experimental gate and are therefore resolved
	// identically by a single probed capability verdict.
	//
	// The 25.9 floor is therefore INHERITED, not independently derived: it is
	// whatever ts_grid_range pins, and nothing about the re-collapse itself
	// raises it. Merge exactness is not the binding constraint — merged partial
	// states are bit-identical to a single pooled pass at every server version
	// the aggregate is reachable on, across time-disjoint, interleaved, and
	// counter-reset-straddling series regimes (see docs/clickhouse-optimizations.md
	// for the probe shape and the versions it was executed against).
	FeatureTSGridRecollapse = "ts_grid_recollapse"

	// FeatureTSGridVectorAgg folds an element-wise-correct outer PromQL vector
	// aggregation (`sum`/`min`/`max`/`avg`/`count` by/without) directly into an
	// eligible native rate grid's own pre-explode per-series grid, via
	// ClickHouse's `-ForEach` combinator (sumForEach / minForEach / maxForEach
	// / avgForEach / countForEach), instead of exploding every per-series grid
	// to (series, anchor) rows FIRST and re-aggregating with a second,
	// blocking GROUP BY (cerberus issue #2763 — the second axis of the
	// ~33.5M-row hard cliff #2651 documents, internal/chsql/
	// range_bucket_grid_native_bound.go). Only the resulting
	// ALREADY-AGGREGATED per-OUTPUT-series grid is exploded, once, at the
	// very end — dropping the row count entering that explode from
	// (series x anchors) to (outSeries x anchors).
	//
	// It is a pure narrowing of FeatureTSGridRange, exactly the relationship
	// FeatureTSGridRecollapse has to it: with ts_grid_range off there is no
	// native per-series grid to fold an outer aggregation into, so
	// internal/promql only consults this feature (via RangeLowerers.VectorAgg)
	// inside code paths ts_grid_range has already activated. The registry
	// cannot express that dependency directly, so the two carry the same 25.9
	// floor and the same experimental gate and are therefore resolved
	// identically by a single probed capability verdict — the floor is
	// INHERITED from ts_grid_range, not independently derived: the `-ForEach`
	// combinator itself is AlwaysAvailable (no version floor of its own,
	// already proven in-tree by the classic-histogram bucket-array-sum path,
	// chplan.FnSumForEach), so nothing about the combine raises the floor
	// past whatever ts_grid_range already pins.
	//
	// It is a SINGLE feature governing all five outer aggregations together
	// (sum/min/max/avg/count), the same one-feature-many-functions shape
	// FeatureTSGridInstant uses for its own five range functions: the
	// eligibility contract and SQL restructuring are identical across all
	// five outer Fns (chplan.RangeWindowGridNativeVectorAgg), so there is no
	// per-Fn divergence a split into five siblings would encode. A non-
	// element-wise outer aggregation (stddev/stdvar/quantile/group/topk/
	// bottomk/count_values/limitk/limit_ratio) is OUT OF SCOPE by
	// construction — internal/promql's lowerAggregate only ever builds a
	// RangeWindowGridNativeVectorAgg for the five Fns this feature covers,
	// never a broader dispatch this registry entry would have to narrow
	// further.
	//
	// This SAME flag additionally governs a narrower composition (cerberus
	// issue #2852): rate()/increase() against a schema with a per-row
	// AggregationTemporality column always lower to a temporality-split
	// UnionAll{RangeWindowGridNative, RangeWindow} (issue #2843), never a
	// bare RangeWindowGridNative, so the plain branch above never fires for
	// them. internal/promql's lowerAggregate recognizes that UnionAll shape
	// too and folds the outer aggregation into just its CUMULATIVE
	// RangeWindowGridNative arm — but ONLY for sum/min/max there, not the
	// full five-Fn set: avg/count cannot correctly re-combine the native
	// arm's single already-reduced row with the DELTA arm's raw per-series
	// rows by re-applying the same Fn (see internal/promql's
	// nativeGridVectorAggUnionFns for the full argument). This does not
	// split the flag in two — it is the same boot-resolved verdict, still
	// consulted through the same RangeLowerers.VectorAgg field, just with a
	// per-shape Fn-set narrowing lowerAggregate itself applies.
	//
	// AutoSelect is false: unlike FeatureTSGridRecollapse (whose merge
	// exactness was checked across time-disjoint, interleaved, and
	// counter-reset-straddling regimes before shipping auto-on), this is a
	// brand-new code path with no fielded validation yet — the same
	// conservative posture FeatureTSGridInstant's own new-floor bump took.
	// Opt-in only via CERBERUS_CH_OPTIMIZATIONS=ts_grid_vector_agg until it
	// earns auto promotion. Shares the family's RequiresExperimentalTSGrid
	// gate (allow_experimental_time_series_aggregate_functions) because it
	// only ever narrows an already-experimental ts_grid_range node.
	FeatureTSGridVectorAgg = "ts_grid_vector_agg"

	// FeatureTSGridIncrease opts eligible increase(<counter>[<range>])
	// query_range shapes onto the native timeSeriesRateToGrid aggregate,
	// retiring the arrayJoin sample-per-anchor fan-out
	// (internal/chsql.emitWindowedArrayExtrapolatedMatrix) that increase()
	// otherwise shares with rate(). There is no dedicated
	// timeSeriesIncreaseToGrid aggregate upstream, so this reuses
	// timeSeriesRateToGrid and multiplies its per-grid-point result back by
	// the window's range in seconds: Prometheus's `increase()` IS
	// `extrapolatedRate()` with the final `/range` divide left out, so
	// `rate * range` recovers the undivided extrapolated increase in real
	// arithmetic. The same round-trip already backs
	// FeatureTSGridHistogram's classic-histogram ladder (see
	// internal/chsql/range_bucket_grid_native.go's own "multiplied back by
	// the window seconds" note).
	//
	// The floor is 25.9, shared with the rest of the family for the same
	// reason FeatureTSGridRange is: increase() rides the same
	// timeSeriesRateToGrid aggregate, whose membership window was CLOSED
	// (wrong) until the left-open / right-closed fix (PR #86588, ClickHouse
	// 25.9).
	//
	// AutoSelect is true, unlike FeatureTSGridChanges: the division-then-
	// multiply round trip introduces only a documented, measured 1-ULP
	// float64 rounding divergence from the fan-out's direct
	// multiply-then-sum (proven by a dual-emit chDB parity test against the
	// SAME fixture the fan-out's own Prometheus-pinned golden covers — see
	// internal/chsql/range_window_grid_native_increase_chdb_test.go), never a
	// wrong ANSWER the way ts_grid_changes' NaN-adjacent-window overcount is.
	FeatureTSGridIncrease = "ts_grid_increase"

	// FeatureTSGridHistogram opts the per-series `rate` window stage under the
	// range-mode classic-histogram quantile idiom
	// `histogram_quantile(phi, <agg> by(le) (rate(<bucket>[range])))` onto a
	// native timeSeriesRateToGrid ladder, retiring the array-expression fold
	// (internal/promql.classicBucketWindowRunsExpr).
	//
	// The fold it replaces is the sort-and-split array fold
	// (internal/promql/classic_bucket_bound_runs.go), linear in the bucket
	// entries it reads but still an array expression: it collects every
	// in-window sample's bound and count arrays per series into one array
	// and sorts them. The timeSeries*ToGrid family are AGGREGATE functions
	// that consume rows through addBatch, so expressing the same arithmetic
	// as an aggregate over the UNNESTED ladder (one scalar counter series
	// per `le` rung, which is exactly what reference Prometheus models
	// `<name>_bucket{le="X"}` as) keeps one scalar state per rung instead of
	// the collected arrays. The measurement below predates the sort-and-split
	// fold: it compares the native aggregate with the earlier per-rung
	// `arrayMap(u -> …)` rescan, which ClickHouse's per-element replication
	// of a lambda's captured columns (upstream issue #54967) made quadratic.
	// Against a real ClickHouse 26.6 at realistic scale, same rows read
	// (~88-89k), 121 anchors, 5m window: 4,123 ms / 3.411 GB peak /
	// 51.5 CPU-s for that rescan against 148 ms / 0.130 GB peak / 0.4 CPU-s
	// for the native aggregate — 28x faster, 26x less memory, 129x less CPU.
	//
	// The 25.9 floor is INHERITED from the rest of the timeSeries*ToGrid
	// family, not independently derived: this shape rides the SAME
	// timeSeriesRateToGrid FeatureTSGridRange pins, so it inherits that
	// feature's binding constraint — the left-open / right-closed membership
	// window (upstream PR #86588, first released in 25.9). Below 25.9 the
	// window's closed left edge admits the sample sitting exactly on
	// anchor-window, so every rung would emit where reference Prometheus emits
	// nothing. It additionally reads timeSeriesResetsToGrid purely as a
	// per-grid-point PRESENCE signal (see internal/chsql's bucketGridSeenFn),
	// which is a FeatureTSGridResets sibling from PR #86010 — released in the
	// same 25.9, so the floor is unchanged either way. Both share the one
	// allow_experimental_time_series_aggregate_functions gate cerberus already
	// stamps for this family, so no new experimental setting is introduced.
	FeatureTSGridHistogram = "ts_grid_histogram"

	// FeatureQuantilePromHistogram opts the classic (non-native-histogram)
	// `histogram_quantile(phi, <classic-selector>)` rank walk onto
	// ClickHouse's own quantilePrometheusHistogram(phi)(le, cum) aggregate,
	// retiring the hand-rolled arrayCumSum / arrayFirstIndex / linear-
	// interpolation chain (internal/chsql/histogram_quantile.go) for every
	// shape that node handles — see chplan.HistogramQuantile.
	// UseNativeQuantileAggregate and its boot-wired seam,
	// promql.QuantileRankWalkLowerer.
	//
	// quantilePrometheusHistogram shipped non-experimental, no setting gate,
	// in ClickHouse 25.10 — confirmed present in system.functions on a real
	// 25.10.7.6 server (probed directly; it is NOT documented as of this
	// writing). Its sibling multi-phi form, quantilesPrometheusHistogram,
	// was probed present too, but nothing in this codebase's IR carries more
	// than one phi per classic-histogram-quantile node, so it has no
	// consumer and this feature does not reach for it.
	//
	// The aggregate reproduces reference Prometheus's bucketQuantile
	// natively — including the first-bucket non-positive-upper-bound
	// short-circuit and the phi==1 highest-explicit-bound answer — so the
	// native emission needs NONE of the existing emitter's edge-case
	// branches (hasOverflowRung / firstBucketNonPositive / the interpolation
	// formula). A real-CH differential sweep (25.10.7.6) against the
	// existing rank walk, across a normal crossing, a duplicate-bound
	// layout, the equal-length (no-overflow-rung) shape, an empty
	// histogram, and a negative-bound first bucket, matched exactly (0 ULP
	// difference) at every phi tested, including phi in {0, 1} and the
	// out-of-range / NaN phi guards — see the quantile_prom_histogram
	// real-CH integration test.
	//
	// Two input-contract quirks the emission MUST honor, both confirmed
	// against the real server rather than assumed:
	//
	//   - The aggregate returns nan whenever no row carries le = +Inf, even
	//     when every finite bucket is populated and phi is well within
	//     range — there is no total-from-last-row inference. The emitter
	//     therefore ALWAYS appends a terminal (+Inf, total) pair: the
	//     genuine overflow rung when the row carries one, or a synthetic
	//     tie-cum entry (le=+Inf, cum=<last coalesced cum>) when it does
	//     not — verified to reproduce the existing emitter's equal-length
	//     (no-overflow) shape exactly, including at phi == 1.
	//   - Feeding raw (possibly duplicate-le) rows answers WRONG (confirmed:
	//     a coalesced-vs-raw differential on a [1,1,5]-bound layout diverged
	//     by more than 3x). The emitter therefore keeps the existing Stage-1
	//     duplicate-bound coalescing (keptBoundIdx) ahead of the aggregate —
	//     the one piece of the legacy walk this path does not delete.
	//   - The parametric phi argument must be a compile-time-constant
	//     expression in [0, 1]: passing it a value outside that range, or
	//     NaN, throws PARAMETER_OUT_OF_BOUND and fails the WHOLE query — an
	//     aggregate's parametric argument is evaluated regardless of which
	//     branch of an enclosing scalar if() would select its result. The
	//     emitter clamps the argument itself
	//     (greatest(0, least(1, if(isNaN(phi), 0, phi)))) so the aggregate
	//     is always called with a safe value, and wraps the call in the
	//     SAME phi < 0 / phi > 1 / isNaN(phi) outer branch the existing
	//     emitter already uses to answer -inf / inf / nan — reference
	//     Prometheus's contract, not the aggregate's.
	//
	// AutoSelect is false. Correctness parity is proven by the sweep above,
	// but a real-scale measurement (25.10.7.6, a real OTel classic-histogram
	// export aggregated to one row per series, 12-bucket layout) found a
	// genuine PERFORMANCE TRADEOFF, not just an unproven new floor: the
	// emission's ARRAY JOIN multiplies row count by the bucket-ladder length
	// before GROUP BY collapses it back down, which the legacy walk never
	// does (every quantity it computes stays inside array-valued expressions
	// on the original one-row-per-series input). At real-world dashboard
	// scale (3,677 series) the native path was ~2x FASTER at EQUAL memory;
	// at high series cardinality (73,540 series, ~880k post-unnest rows, a
	// 20x synthetic fan-out of the same real seed) wall time stayed roughly
	// even but memory grew ~3.3x (219 MiB vs 66 MiB, reproduced across
	// repeated runs via system.query_log.memory_usage). Issue #2790's PR 1
	// narrowed that crossover to real-CH-measured ~18,000-22,000 series and
	// documented an operator-facing ~15,000-series ceiling; PR 2 (see
	// internal/chsql/histogram_quantile_rankwalk_native.go's own header
	// doc) then closed most of the gap itself: the emission was rewritten
	// to ARRAY JOIN a BOUNDED window (at most 3 rungs per row, not the
	// whole ladder), which a real-CH remeasurement found cuts the native
	// path's OWN peak memory by roughly 1.5x-2x at every cardinality point
	// tested (3,677 through 73,540 series) relative to the pre-#2790-PR-2
	// unbounded ARRAY JOIN, moving the crossover to roughly double the
	// originally-measured point. The tradeoff is therefore smaller, not
	// eliminated — a per-row rank search plus a second small ARRAY JOIN
	// still costs more than the classic walk's pure array-expression form
	// at very high cardinality — so this stays opt-in with an
	// operator-facing ceiling rather than flipping to AutoSelect: true; see
	// https://github.com/tsouza/cerberus/issues/2790 for the full numbers
	// from both PRs. Combined with the 25.10 floor being very new (no
	// fielded deployment history yet) and this repo's own testcontainers
	// substrate for real-CH tests being pinned to 25.9-alpine elsewhere in
	// the suite — below this feature's own floor — the feature is
	// reachable only by explicit
	// CERBERUS_CH_OPTIMIZATIONS=quantile_prom_histogram listing, mirroring
	// FeatureColumnarResultDecode's same conservative posture for a
	// different reason (there a client-side tradeoff, here a genuine
	// memory-vs-cardinality one).
	FeatureQuantilePromHistogram = "quantile_prom_histogram"

	// FeatureTSGridDelta opts eligible delta(<gauge>[<range>]) query_range
	// shapes onto the native timeSeriesDeltaToGrid aggregate, retiring the
	// arrayPopBack/arrayPopFront extrapolated-difference fan-out
	// (internal/chsql.emitRangeWindowDelta, extrapolationKindDelta). The
	// floor is 25.9, shared with the rest of the family: timeSeriesDeltaToGrid
	// shipped in the same 25.6 release as timeSeriesRateToGrid and inherits
	// the identical left-open/right-closed membership-window fix (PR #86588,
	// ClickHouse 25.9) FeatureTSGridRange's own doc explains.
	//
	// cerberus issue #2745 ran the differential sweep #2744's own delta()
	// TODO deferred (internal/promql/lower.go and internal/config/config.go
	// both used to record it verbatim): a battery of chDB probes against
	// timeSeriesDeltaToGrid directly, isolating each rule the doc
	// (https://clickhouse.com/docs/sql-reference/aggregate-functions/reference/timeSeriesDeltaToGrid)
	// leaves underspecified.
	//
	//   - DECISIVE counter-reset probe: two samples strictly inside the
	//     window whose value DECREASES (100 -> 10). A counter-repairing
	//     implementation (rate/increase's own extrapolatedRate(isCounter=true))
	//     would add the pre-drop value back, yielding +30 after
	//     extrapolation; the raw, non-repairing PromQL delta() answer is
	//     -270. ClickHouse returned exactly -270 — proof the aggregate does
	//     NOT counter-correct, matching PromQL's
	//     extrapolatedRate(isCounter=false, isRate=false) exactly, the
	//     central risk the issue named.
	//   - Left-open window membership, the >= 2 samples NULL rule, and the
	//     full Prometheus extrapolation formula INCLUDING the
	//     averageDurationBetweenSamples/2 clamp branch (not just the common
	//     "extrapolate fully" branch) were probed with hand-computed
	//     reference values and matched exactly, to the same floating-point
	//     bit pattern the closed-form arithmetic predicts.
	//   - The doc's duplicate-timestamp "highest value wins, NaN loses
	//     unless all NaN" rule matches for two real values. For a real-vs-NaN
	//     duplicate pair the builds before ClickHouse #115920 are
	//     ORDER-DEPENDENT (the aggregate's internal dedup folds pairwise in
	//     encounter order); from 26.8.1.2041 on the NaN loses in either
	//     order. Either way the survivor is FAMILY-WIDE, not delta-specific:
	//     the identical probe against the already-shipped, auto-selected
	//     timeSeriesRateToGrid gives the same survivor on every build
	//     (chsql.nativeTSGridFn's duplicate-timestamp section states the
	//     per-build contract), so it does not single out delta() for a
	//     different AutoSelect posture than its siblings.
	//
	// AutoSelect is true: the sweep found no delta-specific divergence from
	// PromQL — the one real gap it surfaced is a pre-existing, family-wide
	// ClickHouse tie-break bug already accepted for the auto-selected
	// rate/increase/resets/deriv/predict_linear siblings, not a reason to
	// treat delta differently from them.
	FeatureTSGridDelta = "ts_grid_delta"

	// FeatureTSGridIrate opts eligible irate(<counter>[<range>]) query_range
	// shapes onto the native timeSeriesInstantRateToGrid aggregate, retiring
	// the window_pairs[length]/[length-1] trailing-pair fan-out
	// (internal/chsql.emitRangeWindowIRate) for the shapes that reach it —
	// changes/resets/irate/idelta ALSO fall back to the lagInFrame annotation
	// (FeatureLagInFrameAdjacency) before the array-fold fan-out, so this
	// feature narrows an already-improved fallback rather than the raw
	// array-fold directly. Same 25.9 floor as the rest of the family:
	// timeSeriesInstantRateToGrid shipped in the same 25.6 release as
	// timeSeriesRateToGrid and inherits the identical left-open/right-closed
	// membership-window fix (PR #86588, ClickHouse 25.9).
	//
	// cerberus issue #2746 ran the differential sweep the issue named as its
	// precondition: a battery of chDB probes against
	// timeSeriesInstantRateToGrid directly on a real 26.5.1.1 substrate
	// (well above the 25.9 floor), isolating each rule the doc
	// (https://clickhouse.com/docs/sql-reference/aggregate-functions/reference/timeSeriesInstantRateToGrid)
	// leaves underspecified.
	//
	//   - DECISIVE counter-reset probe: a strictly-decreasing trailing pair
	//     (100 -> 10, 60 seconds apart). Prometheus's funcIrate DOES
	//     counter-repair the trailing pair (unlike delta/idelta) — the
	//     REPAIRED answer is the raw last value over the interval,
	//     10 / 60 = 0.1(6); the un-repaired raw answer would be
	//     (10-100)/60 = -1.5. ClickHouse returned exactly 0.16666666666666666
	//     — proof the aggregate DOES counter-correct, matching PromQL's
	//     funcIrate (CounterOrDeltaPairDelta's CUMULATIVE branch) exactly,
	//     the central risk the issue named.
	//   - Trailing-pair-only selection: a 3-sample window (1000, 10, 40)
	//     returned the rate implied by ONLY the last two samples (10 -> 40),
	//     ignoring the much larger first sample entirely — matching the
	//     fan-out's own window_pairs[length]/[length-1] selection, not a
	//     whole-window fold.
	//   - The >= 2 samples NULL rule and the left-open window-membership fix
	//     were probed directly: a sample sitting exactly on the window's
	//     trailing edge (anchor - staleness) is excluded, matching
	//     FeatureTSGridRange's own left-open fix.
	//   - The doc's duplicate-timestamp "highest value wins, NaN loses"
	//     rule holds for a real-vs-NaN duplicate pair only from ClickHouse
	//     #115920 (26.8.1.2041) on. On the earlier builds (measured at this
	//     feature's own 25.9 floor and on 26.7.13.12 by internal/chsql's
	//     TestTSGridFamily_DuplicateSurvivor_RealCH) irate INVERTS the
	//     whole-window members' scan order: the finite sample survives when
	//     the NaN reaches the fold first, the NaN survives when it reaches
	//     the fold second. Unlike rate/delta, irate reduces every window to
	//     its trailing pair, so a duplicate-timestamp trailing pair is not a
	//     rare edge of a summed window but the whole answer.
	//   - The array-fold fan-out this feature displaces does NOT share that
	//     exposure, and the asymmetry is real rather than a wash: the
	//     pairs-shaped fan-out carries no dedup layer for a duplicate-ts
	//     trailing pair, but arraySort orders Float64 totally with NaN
	//     ranked greatest, so the pair it selects is a function of the
	//     sample multiset alone. Switching irate to the native aggregate
	//     therefore trades that answer for a scan-order-dependent one on the
	//     builds before #115920, and for the opposite (finite) survivor
	//     after it. internal/chsql.dedupWindowPairsByTsFrag's doc states the
	//     rule and names the tests that execute both sides.
	//
	// AutoSelect is true, and the reason is exposure rather than harmlessness.
	// The shape needed to reach the divergence is doubly degenerate — two
	// samples at one series' exact timestamp, one of them NaN — and it is
	// the FAMILY's shape, shared verbatim by the already-auto-selected
	// rate/increase/resets/deriv/predict_linear/delta siblings; nothing about
	// irate makes it likelier or worse there. The two family members that DO
	// carry AutoSelect: false carry it for divergences ordinary data reaches:
	// FeatureTSGridChanges diverges on any NaN-adjacent window with no
	// duplicate involved at all (#1721), and FeatureTSGridGroupArray is a
	// pure SQL-shape swap whose only effect would be to import this same
	// nondeterminism into paths that today do not have it (#2749). Treating
	// irate differently from its siblings would single out the member whose
	// evidence is strongest, not the risk.
	FeatureTSGridIrate = "ts_grid_irate"

	// FeatureTSGridIdelta is FeatureTSGridIrate's sibling for
	// idelta(<gauge>[<range>]), mapping onto native
	// timeSeriesInstantDeltaToGrid (internal/chsql.emitRangeWindowIDelta's
	// native competitor). Same 25.9 floor, same lagInFrame-then-fan-out
	// fallback chain, same family-wide duplicate-timestamp survivor.
	//
	// The same cerberus issue #2746 sweep found idelta applies NO
	// counter-reset correction: the identical strictly-decreasing trailing
	// pair (100 -> 10) returned the raw -90, matching PromQL's funcIdelta
	// (which — unlike irate — never counter-repairs, the same posture as
	// delta() versus rate()/increase()). The trailing-pair-only selection,
	// >= 2 samples NULL rule, and left-open window-membership fix all
	// reproduced identically to irate's own probes.
	//
	// AutoSelect is true, for the same reason FeatureTSGridIrate's is.
	FeatureTSGridIdelta = "ts_grid_idelta"

	// FeatureLagInFrameAdjacency opts eligible query_range
	// changes()/resets()/irate()/idelta() matrix shapes onto a single sorted
	// lagInFrame/leadInFrame annotation pass with fixed-size per-anchor
	// accumulators, retiring the arrayPopBack/arrayPopFront /
	// window_pairs[length]/[length-1] array-fold fan-out
	// (internal/chsql.emitRangeWindowChanges/Resets/IRate/IDelta) for those
	// four functions (cerberus issue #2759).
	//
	// Unlike the timeSeries*ToGrid family this is a pure SQL-SHAPE
	// optimization — lagInFrame/leadInFrame are long-standing ClickHouse
	// window functions (present well below the 25.9 floor the ts_grid family
	// needs), so it carries NO version gate (AlwaysAvailable) and no
	// allow_experimental_* setting. It is registered as a chopt feature
	// purely for the boot-wired kill-switch this repo's optimization
	// features all share (one lifecycle, no per-query branch) — see
	// docs/clickhouse-optimizations.md.
	//
	// AutoSelect is true: the annotation pass carries the SAME kernels the
	// fan-out does (curr < prev for resets; curr != prev AND NOT
	// both-NaN for changes, #1489's carve-out; CounterOrDeltaPairDelta's
	// DELTA/CUMULATIVE branch for irate, with AggregationTemporality riding
	// the argMax tuple so the branch survives the annotation stage) and every
	// pair whose prev falls outside the anchor's window is excluded BY
	// CONSTRUCTION, so a shard's lagInFrame seed can never differ from route
	// A's (see internal/chplan/sliceinvariant.go's RangeWindow entry) —
	// proven bit-identical against the fan-out by dual-emit parity
	// (internal/chsql/range_window_lag_adjacency_chdb_test.go), not merely
	// asserted. It complements FeatureTSGridChanges (permanently opt-in,
	// #1721), FeatureTSGridResets, FeatureTSGridIrate, and FeatureTSGridIdelta
	// (all 25.9+ only): all four functions fall back to this improved fan-out
	// on any server their own native path does not cover — irate/idelta
	// gained their native timeSeries*ToGrid member (timeSeriesInstantRateToGrid
	// / timeSeriesInstantDeltaToGrid) in cerberus issue #2746; before that
	// this annotation pass was their ONLY non-fan-out strategy.
	FeatureLagInFrameAdjacency = "laginframe_adjacency"

	// FeatureFixedAccumulatorExtrapolated opts eligible query_range
	// rate()/increase()/delta() matrix shapes onto per-(series, anchor)
	// fixed-size aggregates (count/min/max/argMin/argMax/sumIf), retiring the
	// groupArray/arraySort/arrayFilter array-fold fan-out
	// (internal/chsql.emitWindowedArrayExtrapolatedMatrix) for those shapes
	// (cerberus issue #2760) — the FALLBACK path for the extrapolated family
	// when the native timeSeries*ToGrid grid path (ts_grid_range /
	// ts_grid_increase) isn't eligible: below the 25.9 floor, capability-
	// forbidden, or a temporality-bearing window (the native aggregate has no
	// DELTA-temporality arm, see nativeTSGridMatrixNode). This is issue
	// #2759's own direct sibling/precedent — the timeSeries*ToGrid family
	// needs the FIRST and LAST sample of each anchor's window (Prom's
	// extrapolatedRate boundary correction), which #2759's own lagInFrame
	// shape does not compute, so this is a SEPARATE registration rather than
	// a narrowing of laginframe_adjacency; its counter-reset term reuses
	// that feature's own lagInFrame kernel and validity check directly (see
	// internal/chsql/range_window_fixed_accumulator.go), without depending
	// on laginframe_adjacency being independently enabled — the two resolve
	// as SEPARATE floor-independent client-side SQL-shape optimizations,
	// composed by which fallback each Native*Lowerer wraps at the
	// cmd/cerberus wiring site (mirroring how laginframe_adjacency itself
	// narrows the changes/resets fallback there).
	//
	// Like laginframe_adjacency this is a pure SQL-SHAPE optimization —
	// argMin/argMax/uniqExact/count/lagInFrame are all long-standing
	// ClickHouse primitives present well below the 25.9 floor the ts_grid
	// family needs — so it carries NO version gate (AlwaysAvailable) and no
	// allow_experimental_* setting.
	//
	// AutoSelect is false, unlike laginframe_adjacency — NOT pending
	// measurement (cerberus#2894 ran the optcorpus A/B and closed that gap):
	// the reset-correction term's summation runs in ClickHouse's own
	// non-deterministic aggregation order, unlike the array-fold's strict
	// time-ordered fold — proven algebraically equivalent and verified
	// bit-identical on the dual-emit parity corpus. But a real ClickHouse
	// 26.6.4.55 optcorpus A/B (query_range rate()/increase(), 2,200 series,
	// 1h span / 60 anchors / 5m window — matching #2429's own
	// resource-bound calibration scale) measured this shape reading HALF
	// the source rows and ~20% fewer bytes at roughly neutral wall-clock
	// (within ~10%), but at ~1.8-2x the incumbent array-fold's PEAK MEMORY
	// (six concurrent per-group accumulators — count/min/max/argMin/
	// argMax/sumIf — against the array-fold's single groupArrayIf pass).
	// Trading a real memory increase for no consistent wall-clock win is
	// not worth the OOM-risk uplift on every default rate/increase/delta
	// query_range request, so this stays opt-in — a measured "no", not an
	// unfinished "pending" (see #2768 and #2750 for this repo's other
	// negative-result precedent). Reachable only via an explicit
	// CERBERUS_CH_OPTIMIZATIONS=fixed_accumulator_extrapolated listing.
	//
	// cerberus#3556 investigated widening AutoSelect narrowly for a
	// multi-name / high-fan-out selector's rate()/increase() (the shape that
	// times out on the ClickHouse-24.8-pinned compatibility/prometheus-floor
	// lane below 25.9). A real ClickHouse A/B at the SAME 2,200-series scale
	// this doc's own measurement uses, built from a multi-name selector
	// spanning two GAUGE metric families, reproduced the identical
	// memory-vs-wall-clock trade (~1.6x peak memory for a real but
	// inconsistent wall-clock win) — no narrower rule changes the verdict,
	// since every server this fallback is ever chosen on (sub-25.9, or
	// capability-forbidden) is already the population this measurement
	// covers. AutoSelect stays false; #3556 widened the
	// compatibility/prometheus-floor harness's own per-comparison timeout
	// instead (test-infra accommodation, not a production change — see
	// .github/scripts/run-prometheus-compatibility.mjs's patchComparer()).
	//
	// That investigation also found and fixed a real correctness bug this
	// feature shipped with: fixedAccumCounterDeltaFrag's counter-delta term
	// rendered unparenthesized wherever the underlying Scan carried no
	// TemporalityColumn (every GAUGE selector, since PromQL applies
	// rate()/increase()'s counter-reset rule regardless of declared metric
	// type) — silently dropping the extrapolation factor from the result
	// whenever explicitly enabled via CERBERUS_CH_OPTIMIZATIONS. Fixed in
	// internal/chsql/range_window_fixed_accumulator.go; the dual-emit parity
	// corpus's own "bit-identical" claim above only ever covered the
	// Sum-table (temporality-bearing) fixture, which happened to route
	// through a DIFFERENT, already-safe code shape — see
	// TestFixedAccumulatorRateIncrease_GaugeNoTemporality_DualEmitParity for
	// the regression this added.
	//
	// Scope: eligible for a temporality-bearing counter window too — the
	// DELTA/CUMULATIVE runtime branch and the reconstructed counter
	// zero-clamp are both decomposed into fixed accumulators, reusing
	// range_window.go's deltaMatrixLevelSource / deltaFirstValFrag
	// UNCHANGED (see internal/chsql/range_window_fixed_accumulator.go's own
	// doc, "Temporality-bearing counters"). This includes the EXACT,
	// retention-independent DELTA-prefix aggregate mechanism (issue #2389,
	// RangeWindow.DeltaPrefixAggregateInput != nil) — cerberus issue #2797
	// closed the gap that used to exclude that narrower, opt-in-only
	// population.
	FeatureFixedAccumulatorExtrapolated = "fixed_accumulator_extrapolated"

	// FeatureSortedSlabOverTime opts eligible query_range sum_over_time() /
	// avg_over_time() matrix shapes onto a per-series sorted slab (one
	// groupArray per series), with each anchor's window sliced out of that
	// ONE array via arrayFilter instead of a fresh per-(series, anchor)
	// regroup, retiring the arrayJoin fan-out + GROUP BY (series, anchor)
	// regroup (internal/chsql.emitWindowedArrayMatrix) for those two shapes
	// (cerberus issue #2761). The regroup's per-(series, anchor) window
	// array is an UNGUARDED fan-out axis — unlike rate/increase/delta
	// (#2429) it carries no size guard at all — so peak memory scales with
	// samples * anchors; the sorted-slab shape bounds it to samples per
	// series, independent of anchor count, PROVIDED the mandatory
	// max_block_size=1 companion setting rides every dispatch of this shape
	// (internal/engine.applySortedSlabOverTimeMemoryBound) — real
	// ClickHouse 26.6.4.55 profiling (cerberus issue #3046) found the SQL
	// shape alone does not bound memory this way; ClickHouse's vectorized
	// block execution retained the per-anchor intermediates across an
	// entire block of series rows rather than one row at a time, an
	// O(block-width x samples) footprint that OOMed a 6 GiB container at
	// 500 series / 480 anchors. The engine rule stamps the fix
	// unconditionally whenever this feature's shape is chosen; see
	// range_window_sorted_slab.go's own doc for the full profiling
	// evidence and the block-size-vs-memory sweep that pinned the cause.
	//
	// Originally scoped to sum_over_time / avg_over_time only (#2761 shipped
	// only these two: the ones whose byte-identical contract with the
	// array-fold was the SIMPLEST to state and verify — arraySum / arrayAvg
	// over the sliced window fold in the same left-to-right float order the
	// array-fold's identical reducers already use, see
	// chplan.RangeWindow.SortedSlabOverTime's own doc). Widened by cerberus
	// issue #2804 to the REST of the array-path family
	// overTimeArrayValueFrag's switch already dispatched:
	// first_over_time (a POSITION pick — vals[1] — rather than a reduction;
	// order preservation is the correctness argument itself, not just a
	// precision nicety) and stddev_over_time / stdvar_over_time /
	// mad_over_time (two-pass moment computations over the sliced array;
	// see range_window_sorted_slab.go's own doc for the per-function
	// order/precision argument). min/max/count/present_over_time still skip
	// the array-fold entirely (overTimeDirectAggFrag's direct CH group
	// aggregate) and never reach this shape either way. last_over_time is
	// deliberately EXCLUDED even though overTimeArrayValueFrag's switch also
	// dispatches it — see FeatureTSGridLastOverTime's own doc and
	// promql.SortedSlabOverTimeLowerer's doc for why its own native
	// staleness-resample arm already answers the identical question with
	// more precise semantics than a second, competing sorted-slab arm
	// would. quantile_over_time is also excluded: it has no sorted-slab
	// reducer in overTimeArrayValueFrag's switch at all.
	//
	// Like fixed_accumulator_extrapolated this is a pure SQL-SHAPE
	// optimization — groupArray/arraySort/arrayFilter/arraySum/arrayAvg are
	// all long-standing ClickHouse primitives — so it carries NO version gate
	// (AlwaysAvailable) and no allow_experimental_* setting.
	//
	// AutoSelect is false — NOT pending measurement (cerberus#2894 ran the
	// optcorpus A/B and closed that gap), and more decisively so than
	// fixed_accumulator_extrapolated's sibling finding: a real ClickHouse
	// 26.6.4.55 A/B found this shape's own "peak memory is O(samples-in-
	// range) per series, independent of anchor count" design claim (see
	// this file's own doc above) did NOT hold AS SHIPPED AT THE TIME. At
	// typical anchor density (60-240 anchors) it used 6-9x the incumbent
	// array-fold's peak memory for no wall-clock win; at 500 series / 480
	// anchors / 5m window — inside #2429's own resource-bound calibration
	// scale (3,740 real series) — it OOMed a 6 GiB cap outright while the
	// array-fold it exists to replace finished comfortably at 535 MiB.
	// Only at extreme anchor density (1,440+ anchors, well past any
	// query_range panel step this codebase's own perf corpus samples) did
	// it become faster, and even there at 2.6x the array-fold's own
	// (already elevated) memory. A shape whose OWN motivating case can OOM
	// where the incumbent does not must not reach the default path — a
	// measured "no", not an unfinished "pending" (see #2768 and #2750 for
	// this repo's other negative-result precedent).
	//
	// cerberus#3046 — the follow-up investigation this same #2894 PR filed
	// — found and fixed the root cause: ClickHouse's vectorized block
	// execution was retaining the per-anchor arrayFilter/arrayMap
	// intermediates across an entire block of series rows rather than
	// freeing them row-by-row, an O(block-width x samples) footprint the
	// design never accounted for.
	// internal/engine.applySortedSlabOverTimeMemoryBound now stamps
	// max_block_size=1 on every dispatch of this shape, and re-measured at
	// the SAME data points every case now beats the array-fold on memory —
	// including the 500-series/480-anchor case that previously OOMed.
	//
	// AutoSelect stays false regardless: #3046 closed the SPECIFIC memory
	// defect this A/B tripped over, but the negative measurement above was
	// taken under the UNFIXED shape, so it is now stale evidence rather
	// than a verdict on the fixed one — promoting to auto-selected needs
	// its own FRESH optcorpus A/B against the fixed shape, not a flip as a
	// side effect of the #3046 fix. That fresh A/B should also include
	// mixed-shape queries (a sorted-slab branch combined with an
	// unrelated, otherwise-cheap sibling via a binary op), since
	// applySortedSlabOverTimeMemoryBound's own doc records that its
	// max_block_size=1 stamp applies to the WHOLE dispatched query, not
	// just the sorted-slab subtree — currently low-blast-radius only
	// because this feature is opt-in-only. Reachable only via an explicit
	// CERBERUS_CH_OPTIMIZATIONS=sorted_slab_over_time listing.
	FeatureSortedSlabOverTime = "sorted_slab_over_time"

	// FeatureTSGridGroupArray swaps the fan-out window-assembly idiom's
	// `groupArray((ts,value))` + `arraySort` (+, at four sites, the
	// `arrayReverse`/`arrayCompact`/`arrayReverse` last-of-run dedup triple,
	// dedupWindowPairsByTsFrag) for the native
	// `timeSeriesGroupArray(ts, value)` aggregate, which sorts AND collapses
	// duplicate timestamps in one pass (cerberus issue #2749). Scoped to the
	// three plain (non-split-window) sites that already carry the dedup
	// triple: emitWindowedArrayExtrapolated's instant-path per-series array,
	// emitWindowedArrayExtrapolatedMatrix's non-temporality-split regroup
	// branch, and the fused multi-anchor slab (range_window_fused.go).
	// Downstream Frag towers (window_pairs, window_vals, counter_delta, …)
	// are unchanged either way.
	//
	// Explicitly OUT of scope, verified rather than assumed:
	//   - The split-window groupArrayIf sites (range_window.go's
	//     needsDeltaFirstLevel branch) and deltaPrefixSumFrag, which
	//     exclusively consumes that branch's output: a plain
	//     timeSeriesGroupArrayIf(ts, value, cond) DOES work (measured against
	//     a real 26.6.3 server, contradicting the "no -If variant" premise),
	//     but these sites are deliberately left on the hand-rolled idiom to
	//     keep this cut to the four sites the dedup triple already touches —
	//     tracked as a follow-up, https://github.com/tsouza/cerberus/issues/2862.
	//   - The fused multi-arm variant tower (groupArrayVariantTupleFrag):
	//     genuinely inexpressible, not just out of scope — it carries N
	//     distinct value columns per sample in one tuple array, while
	//     timeSeriesGroupArray is a fixed binary (timestamp, value)
	//     aggregate (confirmed against system.functions and by direct call).
	//   - Every site that sorts WITHOUT already deduping today (the
	//     `*_over_time` array path, holt_winters, subquery interiors, the
	//     pairs shapes irate/deriv/predict_linear/timestamp): OTel/ClickHouse
	//     ingestion can genuinely write two rows with the same (Attributes,
	//     TimeUnix) (dedupWindowPairsByTsFrag's own doc, the reason the four
	//     dedup sites exist at all), so swapping any of these would SILENTLY
	//     introduce duplicate-timestamp collapsing where the fan-out
	//     currently sums/counts/tie-breaks every duplicate — a behavior
	//     change this issue has no evidence to justify site-by-site.
	//
	// Timestamp-type precondition (measured against a real ClickHouse 26.6.3
	// server): timeSeriesGroupArray(DateTime64(9), Float64) is accepted
	// DIRECTLY and LOSSLESSLY, full nanosecond precision round-tripping, the
	// result typed exactly Array(Tuple(DateTime64(9), Float64)) — byte-
	// identical to window_pairs' existing element type — contradicting the
	// function's own documented UInt32/DateTime/UInt64 signature. No
	// toUnixTimestamp64Nano wrap-and-arrayMap-back pass is needed (and none
	// is implemented): UInt64 was tried too, for comparison, and is REJECTED
	// outright (ILLEGAL_TYPE_OF_ARGUMENT), so the documented UInt64
	// alternative is not even reachable as a fallback shape.
	//
	// NaN precondition (measured, the reason AutoSelect is false): the
	// existing dedupWindowPairsByTsFrag idiom is deterministic on a
	// duplicate-timestamp NaN — it ranks NaN LOWEST (cerberus issue #3648),
	// so it keeps the greatest FINITE duplicate and survives NaN only when
	// every duplicate at that timestamp is NaN, independent of insertion
	// order. timeSeriesGroupArray's own collapse keeps the true max of
	// finite duplicates in any order, but on a NaN-bearing duplicate it
	// follows the family's per-build rule: before ClickHouse #115920 it is
	// a running "replace current-best only when candidate > current-best"
	// fold, so a NaN landing FIRST can never be replaced and a NaN landing
	// after any non-NaN can never displace it — the survivor depends on
	// which row a (possibly multi-threaded, multi-part) scan visits first;
	// from 26.8.1.2041 on the NaN loses in either order, the SAME rule
	// dedupWindowPairsByTsFrag now states. Swapping the assembly would
	// therefore import nondeterminism on a pre-#115920 server (the native
	// fold's scan-order dependence), even though it would agree with the
	// fan-out's own answer from 26.8.1.2041 on. This codebase already
	// forced ts_grid_changes into AutoSelect: false for an analogous
	// NaN-adjacent native/fan-out divergence (#1721); this feature follows
	// the identical posture for the pre-#115920 case that divergence still
	// covers. Both the plain and the -If form are measured on every pinned
	// build by
	// internal/chsql's TestTSGridFamily_DuplicateSurvivor_RealCH.
	//
	// Shares the timeSeries*ToGrid family's registry gate
	// (allow_experimental_time_series_aggregate_functions) and 25.9 floor —
	// timeSeriesGroupArray itself shipped in 25.8, but the family's single
	// capability probe only ever ran against the left-open/right-closed
	// staleness-window fix (PR #86588, landed 25.9); pinning this feature to
	// 25.8 would let it auto-fire on a probe verdict that never actually
	// exercised it, the same reasoning ts_grid_deriv / ts_grid_predict_linear
	// give for their own 25.9 floor despite shipping in 25.8.
	FeatureTSGridGroupArray = "ts_grid_group_array"

	// FeatureMapBucketedSerialization stamps
	// map_serialization_version='with_buckets' on the logs table and the
	// traces spans table's CREATE TABLE SETTINGS tail (cerberus issue #2774).
	// ClickHouse's bucketed Map serialization distributes a Map column's
	// entries across N independent sub-streams by a hash of the key, so a
	// read that only touches one key (a PromQL/LogQL/TraceQL label matcher,
	// a tempo tag_values scan) decompresses just that key's bucket instead
	// of the whole map — see
	// https://clickhouse.com/blog/clickhouse-vs-promethous-high-cardinality-part-2-cardinality-in-clickhouse.
	// It is a TABLE-level MergeTree setting (not per-column, not an ALTER
	// target): confirmed against the ClickHouse docs
	// (https://clickhouse.com/docs/sql-reference/data-types/map) that
	// max_buckets_in_map already DEFAULTS to 32 and map_buckets_strategy to
	// 'sqrt' — the two knobs the issue's proposal names as "tuned" are
	// already ClickHouse's own defaults, so this feature stamps ONLY
	// map_serialization_version and leaves both alone rather than
	// re-asserting values that would already apply.
	//
	// The read side needs NO change. Bucketing is a storage/serialization
	// detail the ClickHouse Map reader resolves internally: `m['key']` and
	// mapContains(m, 'key') already compute the same key hash to pick a
	// bucket whether or not with_buckets is active, and a full-map read
	// (`SELECT m`, mapConcat, stream-label rendering) reassembles every
	// bucket transparently. Every place cerberus reads a single Attributes
	// key today (LogQL matcherLHS, TraceQL FieldAccess, tempo
	// tag_values' mapContains/subscript scan) already emits exactly that
	// subscript/mapContains SQL shape — none of it needs to compute a
	// bucket index itself, so no internal/chsql / internal/chplan / lowering
	// change accompanies this feature. (Confirmed against the ClickHouse docs
	// page above, not merely inferred from the blog post.)
	//
	// EXCLUDES the five metrics tables. A metrics series' identity IS its
	// whole Attributes map (every catalog/metadata read and the
	// seriesProjection in internal/schema/ddl already read/hash the full
	// map), so the family's own ~2x whole-map-read penalty (see Risks below)
	// would land squarely on metrics' hottest path for zero benefit — the
	// mechanism only pays off for the SINGLE-key reads logs/traces filter
	// shapes are dominated by. internal/schema/ddl.Config therefore carries
	// LogsSettings / TracesSettings as a DIFFERENT field from the generic
	// Settings escape hatch, which still applies uniformly to every
	// auto-created table (metrics included) — the per-table application
	// machinery a setting scoped to exactly two signals needs, since
	// appendSettings splices ONE Settings continuation into every template
	// alike.
	//
	// SCOPE: new tables only. internal/schemaboot.DDLConfig folds this
	// feature's verdict into the CREATE TABLE SETTINGS tail auto-create
	// renders — it never touches an existing table. An operator upgrading an
	// existing deployment keeps the current 'basic' serialization on every
	// already-created table (byte-identical DDL, zero risk) until they
	// re-provision or run their own
	// `ALTER TABLE ... MODIFY SETTING map_serialization_version='with_buckets'`
	// (existing parts stay flat and readable; only parts written by a
	// SUBSEQUENT merge adopt the bucketed layout — the docs page above
	// confirms with_buckets is not itself an ALTER target requiring a
	// rewrite, and map_serialization_version_for_zero_level_parts can keep
	// fresh inserts flat while merges convert). Scoping to new tables avoids
	// this PR needing to drive or verify that merge-triggered conversion
	// against a live cluster; it is the safe half of the feature to land
	// first, matching this repo's own precedent of shipping a schema knob
	// auto-create renders before any migration tooling exists for it (the
	// AggregationTemporality skip index shipped the same way — see
	// renderAddTemporalityIndex's own MATERIALIZE INDEX backfill note).
	//
	// PRECONDITION (verified against the docs page): pre-26.8 with_buckets
	// does NOT preserve Map key order (order preservation via a
	// bucket_indexes metadata stream ships in 26.8+). Cerberus is safe at
	// any floor at or above this feature's own 26.4 MinVersion solely
	// because every stream-identity / series read already goes through
	// mapSort canonicalization (internal/chplan/canonical_attributes.go,
	// map_key_order_chdb_test.go) rather than trusting raw map iteration
	// order — a future read path that inspects raw map order without
	// mapSort would break under this setting regardless of version.
	//
	// VERSION FLOOR: the upstream feature landed via a backport in
	// v26.3.2.3-lts; 26.3.0/26.3.1 lack it. chopt.Version compares
	// (major, minor) only, so a "26.3" MinVersion would wrongly claim
	// 26.3.0/26.3.1 support it. 26.4 is the first minor whose EVERY patch
	// carries the feature, so it is the floor this registry — which cannot
	// express a patch-level exception — can state without lying to an
	// operator on an early 26.3 patch. An operator who knows their cluster
	// is >= 26.3.2 may still list the feature explicitly.
	//
	// RISKS (from the issue, unmitigated by this feature — a hard gate for
	// promoting past opt-in): the SAME blog source measures roughly a 2x
	// SLOWER full-map read under with_buckets. Cerberus has real full-map
	// read paths on logs/traces too — stream-label rendering, Loki
	// series/labels/detected_labels/index_stats/index_volume, tempo
	// mapConcat — so this feature is NOT auto-selected (AutoSelect=false):
	// enabling it is a deliberate operator tradeoff (single-key filters get
	// faster, whole-map reads get slower) pending a real before/after
	// benchmark on both shapes, not a version-gated pure win the auto-picker
	// can safely assume — the same conservative posture as
	// FeatureQuantilePromHistogram and FeatureColumnarResultDecode.
	FeatureMapBucketedSerialization = "map_bucketed_serialization"

	// FeatureTSGridLastOverTime opts eligible query_range matrix-mode
	// last_over_time(<v>[<range>]) shapes onto the SAME native
	// timeSeriesResampleToGridWithStaleness aggregate FeatureTSGridResample
	// already rides (also spelled timeSeriesLastToGrid) — its contract, "most
	// recent sample within the staleness window per grid point, NULL when
	// none", IS last_over_time's contract, with the matrix [range] supplying
	// the staleness parameter (chplan.RangeWindowStaleResample.Lookback) in
	// place of the bare-selector shape's fixed 5m instantLookback.
	//
	// IMPORTANT — the floor is 26.6, NOT the family's 25.9. Two real
	// correctness fixes to timeSeriesResampleToGridWithStaleness /
	// timeSeriesLastToGrid landed after 25.9: ClickHouse/ClickHouse#106504
	// ("Fix timeSeriesLastToGrid() for timestamps before start") and #106577
	// ("Fix timeSeriesLastToGrid() for out-of-window timestamps"), both
	// merged into 26.6.1. #106577 is the binding one for this shape
	// specifically: its own regression fixture is
	// `last_over_time(test[10s])[120s:15s]` — a staleness window (10s)
	// SMALLER than the grid step (15s). Pre-fix, the sparse resample
	// carry-forward only re-checked staleness for a grid cell that started
	// NULL (AggregateFunctionTimeseriesToGridSparse.h); a cell that already
	// held a direct sample skipped the check entirely, so a sample landing
	// inside grid bucket i's coarse span but stale for bucket i's own
	// [current-window, current] membership was still emitted uncorrected.
	// ts_grid_resample's own default instantLookback (5m) comfortably
	// dominates the request step in the overwhelming majority of
	// deployments, so #106577 rarely bites that shape; last_over_time's
	// staleness parameter is the caller's OWN [range] literal, which is
	// routinely smaller than or comparable to the query step — exactly the
	// regime #106577 fixes. A 25.9 floor here would auto-enable a path that
	// silently emits a wrong value on that common shape.
	//
	// AutoSelect is false: 26.6 is a brand-new floor with no fielded
	// validation yet, the same conservative posture
	// FeatureQuantilePromHistogram's 25.10 bump and
	// FeatureMapBucketedSerialization's 26.4 one took — opt-in only via
	// CERBERUS_CH_OPTIMIZATIONS=ts_grid_last_over_time until the floor earns
	// auto promotion. Shares the family's RequiresExperimentalTSGrid gate
	// (allow_experimental_time_series_aggregate_functions).
	//
	// first_over_time has no NATIVE (ts_grid) sibling of this feature: the
	// timeSeriesResampleToGridWithStaleness aggregate carries the LATEST
	// in-window sample forward, never the earliest, so first_over_time
	// never reaches this feature's shape. It does have a different
	// non-fan-out arm since cerberus issue #2804 — FeatureSortedSlabOverTime's
	// sorted-slab decomposition, a generic array-slice reducer rather than a
	// native staleness-resample aggregate (see that feature's own doc).
	FeatureTSGridLastOverTime = "ts_grid_last_over_time"

	// FeatureDownsampleTier opts eligible LONG-RANGE / low-resolution
	// irate() / idelta() / last_over_time() query_range shapes (step >= the
	// tier's fixed 5-minute bucket, range a positive integer multiple of the
	// bucket, grid aligned to the bucket boundary — see
	// internal/promql/lower_strategy.go's eligibility check) onto the
	// operator-provisioned downsampled long-range tier
	// (schema.DownsampleTierTable): TWO independent materialized views
	// (internal/schema/ddl's renderDownsampleTierView from the Sum table,
	// renderDownsampleTierGaugeView from the Gauge table — cerberus issue
	// #2858) folding raw samples into a SHARED persisted
	// timeSeriesLastTwoSamples aggregate state per bucket, read back via
	// timeSeriesLastTwoSamplesMerge + finalizeAggregation instead of
	// scanning full-resolution raw rows (cerberus issue #2751; a range
	// spanning several buckets merges them and re-filters to the exact
	// window — issue #2857). The Gauge-sourced MV feeds last_over_time()
	// ONLY — a gauge has no counter-reset semantics for irate()/idelta(),
	// see internal/promql/lower.go's attachDownsampleTierArm — and is
	// eligible only over an UNAMBIGUOUS Gauge-table metric-name resolution,
	// the same restriction an unsuffixed COUNTER metric already has for
	// irate()/idelta() (schema.Metrics.TablesForUnknownName's own doc).
	//
	// THIS IS A FUNDAMENTALLY DIFFERENT MECHANISM from the rest of the
	// timeSeries*ToGrid family above: those are stateless read-time
	// function swaps over the SAME raw table; this reads an
	// operator-provisioned, PERSISTED table that must be created
	// (internal/schema/ddl, gated on this same verdict — see
	// schema.DownsampleTierTable's doc) and, for history predating its own
	// MV, separately backfilled (`cerberus schema downsample-tier-backfill`,
	// internal/downsampletier) before it answers anything for that older
	// range.
	//
	// HARD SCOPE BOUNDARY (cerberus issue #2751's own "Scope constraint",
	// non-negotiable — verified empirically against a real ClickHouse
	// instance, see internal/chsql's downsample-tier chDB test): retaining
	// only the two newest raw samples per bucket makes a counter reset
	// between samples the bucket DISCARDS undetectable. rate() / increase()
	// / delta() over that state can silently underestimate an unbounded
	// amount — a cerberus-COMPOSED failure mode, not documented ClickHouse
	// behavior — so this feature's lowering (internal/promql/
	// lower_strategy.go's DownsampleTier{Irate,Idelta,LastOverTime}Lowerer)
	// is wired ONLY for irate() / idelta() / last_over_time(): PromQL
	// defines all three as functions of EXACTLY the last two (or one, for
	// last_over_time) samples in the window, so a state that retains
	// exactly those two samples is exact by construction — verified
	// empirically, including a counter reset landing ON the retained
	// trailing pair (irate correctly reset-corrects; idelta correctly does
	// not, matching Prometheus's funcIrate / funcIdelta). rate() /
	// increase() / delta() have and will have NO DownsampleTier lowering —
	// there is no Fallback wrapper for them the way NativeRateLowerer wraps
	// FanoutRateLowerer for ts_grid_range; they are structurally absent
	// from cmd/cerberus's nativeRangeLowerers wiring for this feature.
	//
	// Floor 25.9, the SAME floor and the SAME
	// allow_experimental_time_series_aggregate_functions gate
	// (RequiresExperimentalTSGrid) the rest of the family shares — the
	// function itself (timeSeriesLastTwoSamples, its -State/-Merge
	// combinators, and finalizeAggregation over its state) is available
	// from 25.6, but this repo pins every timeSeries*ToGrid-family
	// consumer to the family's own 25.9 floor rather than each function's
	// individual introduction version (see FeatureTSGridRange's own doc):
	// this feature shares the family's boot capability probe and its
	// experimental-setting gate, so it can never actually be enabled below
	// 25.9 regardless.
	//
	// AutoSelect is false, unlike most of the family: this is a genuine
	// operator decision (new ongoing storage/compute cost, a PERSISTED
	// EXPERIMENTAL aggregate state in an AggregatingMergeTree that a
	// ClickHouse upgrade changing the state's wire format could strand —
	// see the issue's own "Risks" section) with no safe-by-default
	// posture, never AutoSelect where a raw read already fits budget.
	// Opt-in only via CERBERUS_CH_OPTIMIZATIONS=downsample_tier.
	FeatureDownsampleTier = "downsample_tier"

	// FeatureExplainEstimate gates using ClickHouse's own `EXPLAIN ESTIMATE`
	// (cerberus issue #2787) as an ADVISORY input to the solver's fan-out
	// factor K and to the per-rung admission learner's priors — a NO-EXECUTION
	// scan estimator (parts / marks / rows after index analysis, available
	// since ClickHouse 21.9) run once per distinct plan SHAPE for a
	// ModeAuto-eligible candidate, never on every request (internal/engine's
	// explain_estimate_wiring.go caches the result per shape and skips the
	// round trip entirely once the route memo or the per-rung admission
	// learner already holds a verdict for that shape — the exact "no new live
	// round-trip on every per-rung request" constraint per_rung_admission.go
	// itself was built to avoid).
	//
	// VERSION FLOOR: registered AlwaysAvailable, purely for rollout / kill
	// switch — not a real version gate. EXPLAIN ESTIMATE has been part of
	// ClickHouse's EXPLAIN grammar since 21.9, well below cerberus's minimum
	// supported version (docs/toolchain.md), so every server this codebase supports
	// already answers it.
	//
	// NOT auto-selected (AutoSelect=false), mirroring FeatureColumnStatistics'
	// own posture: the signal is advisory (never a correctness gate — see
	// planner.go's own doc on how it clamps K) and its real-world value on
	// cerberus's own production query mix is a calibration question this
	// feature alone cannot answer, so enabling it is a deliberate operator
	// choice pending that evidence, not a version-gated pure win.
	FeatureExplainEstimate = "explain_estimate"

	// FeatureCardinalityProbe gates a SECOND, independent advisory pre-flight
	// (cerberus issue #2788, extended to more carrier kinds and an uncapped
	// reading by issue #2840) that complements FeatureExplainEstimate: a
	// bounded REAL aggregate — `count()`, `uniqUpTo(100)(...)`, and
	// `uniqCombined64(...)` — over a ModeAuto candidate's already-pruned
	// scan window, answering the distinct-series fan-out question EXPLAIN
	// ESTIMATE's marks-level upper bound cannot. Recognises five
	// [chplan.GridCarrier] kinds (RangeWindow, RangeWindowGridNative,
	// RangeBucketFanout, RangeBucketGridNative, RangeLWR) — see
	// internal/engine/cardinality_probe_wiring.go's own top-level doc for
	// the full carrier-kind list and its scope-narrowing rationale. Gated
	// identically to FeatureExplainEstimate: once
	// per distinct (plan shape, metric) pair for a candidate whose baseline
	// classification reached the cost-grid section, never on every request
	// (internal/engine's cardinality_probe_wiring.go — same round-trip
	// constraint per_rung_admission.go's own doc requires, and the same
	// route-memo / per-rung-admission skip narrowing
	// explain_estimate_wiring.go established first).
	//
	// VERSION FLOOR: registered AlwaysAvailable — uniqUpTo / uniqCombined are
	// old, universally-available ClickHouse aggregate functions (unlike
	// EXPLAIN ESTIMATE, this is not even a metadata-analysis feature; it is
	// an ordinary bounded aggregate query), so there is no real version gate
	// to express.
	//
	// NOT auto-selected (AutoSelect=false), same posture and same reasoning
	// as FeatureExplainEstimate: advisory only, real-world value on
	// cerberus's own production query mix is a calibration question pending
	// operator opt-in evidence — and unlike EXPLAIN ESTIMATE this probe DOES
	// execute against real data, so enabling it by default would add
	// unmeasured query volume without an operator's explicit choice.
	FeatureCardinalityProbe = "cardinality_probe"

	// FeatureColumnStatistics gates the curated `ADD STATISTICS IF NOT
	// EXISTS` ALTER registry (cerberus issue #2766) that installs ClickHouse
	// column statistics on the metrics/logs/traces fact tables' highest-value
	// filter and join columns. Statistics give the query planner real
	// cardinality/selectivity estimates for PREWHERE-pushdown and
	// join-ordering, in place of cerberus's own hand-rolled static heuristic
	// (internal/chsql/prewhere.go) — zero statistics usage exists in
	// production before this feature.
	//
	// STATISTICS TYPE PER COLUMN TYPE — verified against a live ClickHouse
	// 26.5 server, NOT assumed from the issue's proposal text: `minmax` and
	// `tdigest` are numeric-only, and ClickHouse rejects ADD STATISTICS
	// outright (code 708, ILLEGAL_STATISTICS) for either on a String /
	// LowCardinality(String) column. So the String-family identity columns —
	// ServiceName, MetricName, SpanName, TraceId — carry `uniq` only (which is
	// also the semantically right stat for an equality-filtered column;
	// `minmax` exists for RANGE predicates a string equality never issues).
	// The numeric columns — AggregationTemporality (Int32), SeverityNumber
	// (UInt8) — carry `minmax, uniq`. Duration (UInt64) additionally carries
	// `tdigest` (a range predicate — a latency threshold — needs a
	// distribution estimate `minmax`/`uniq` alone cannot give). See
	// internal/schema/ddl's renderMetricsColumnStatistics /
	// renderLogsColumnStatistics / renderTracesColumnStatistics for the exact
	// per-table ALTER split this forces (a string column and a numeric column
	// can never share one ADD STATISTICS statement, since ClickHouse applies
	// one TYPE list to every listed column).
	//
	// VERSION FLOOR: 26.3, and unlike FeatureMapBucketedSerialization this one
	// needs no "round up to the next minor" caution — upstream PR #97487
	// ("Make statistics GA & automatically create minmax + uniq statistics
	// for new columns") merged as 26.3.1.276, the FIRST patch of the 26.3
	// release, so every 26.3 server carries it. The PR also renames
	// `allow_experimental_statistics` (default false) to `allow_statistics`
	// (default TRUE) and promotes `allow_statistics_optimize` — the setting
	// that actually feeds PREWHERE/join-ordering decisions — from beta to GA,
	// still defaulting on. Neither setting needs a client-side stamp the way
	// the timeSeries*ToGrid family needs
	// allow_experimental_time_series_aggregate_functions: both already
	// default to enabled on a >= 26.3 server, so this feature (like
	// map_bucketed_serialization) carries no RequiresExperimentalTSGrid-style
	// gate and no engine co-stamp.
	//
	// INSERT-OVERHEAD MITIGATION (verified, not merely assumed): the SAME PR
	// disables `materialize_statistics_on_insert` by default specifically to
	// avoid slower INSERTs — new parts do NOT compute statistics inline on
	// every insert; the values are populated by background MERGES instead.
	// This directly answers the issue's own "insert/merge overhead" risk
	// note: the overhead lands on the existing merge background pool, not the
	// synchronous insert path.
	//
	// PREWHERE REORDERING IS VERIFIED, not merely claimed: the issue itself
	// flagged as unverified "whether statistics-based condition reordering
	// hooks into cerberus's explicitly written PREWHERE clause (vs only the
	// WHERE->PREWHERE move optimizer)". Upstream RFC ClickHouse#53240 ("use
	// statistic to order prewhere conditions better") confirms
	// allow_statistics_optimize reorders an ALREADY-multi-condition PREWHERE
	// clause's own conjuncts by statistics-derived selectivity — exactly
	// cerberus's own emission shape, not only the WHERE->PREWHERE promotion
	// decision.
	//
	// NOT auto-selected (AutoSelect=false) regardless: statistics are
	// UNSUPPORTED on ClickHouse Cloud (the apply path tolerates that refusal
	// — see internal/schema/ddl.isColumnStatisticsUnsupported), and even with
	// the PREWHERE-reorder mechanism confirmed to fire, its real-world
	// MAGNITUDE on cerberus's own production query shapes is not yet
	// measured — nor is whether a resulting plan-shape change (a different
	// join build side, say) interacts with the solver's calibrated
	// fanout-guard constants the way spill settings did in #2665. Each is a
	// real-world calibration question this feature alone cannot answer, so
	// enabling it is a deliberate operator choice pending that evidence, not
	// a version-gated pure win the auto-picker can assume.
	FeatureColumnStatistics = "column_statistics"

	// FeatureClassicBucketMergeSumMap opts the aggregated classic-histogram-
	// quantile cross-series merge stage (histogram_quantile.go's
	// lowerHistogramQuantileAgg / histogram_quantile_range.go's
	// lowerHistogramQuantileClassicAggRange) onto a linear
	// sumMap(bounds, counts) + arrayCumSum reshape for the SUM fold ONLY —
	// see internal/promql/classic_bucket_merge_summap.go — in place of the
	// groupArray sort-and-split merge (classicBucketMergeRunsExpr,
	// internal/promql/classic_bucket_bound_runs.go). Both constructions are
	// linear in the bucket entries the merge reads, and the same
	// merged-entry guard bounds both. avg/min/max/count/group/stddev/stdvar/quantile
	// folds are untouched — every non-sum operator keeps the existing
	// groupArray-fold shaping unconditionally, chopt feature or not.
	//
	// sumMap is old, always-available ClickHouse functionality — there is no
	// version floor to probe, matching FeatureLagInFrameAdjacency's own
	// posture for a client-side, no-server-setting optimization.
	//
	// AutoSelect is false, UNLIKE FeatureLagInFrameAdjacency's "bit-identical
	// to the fan-out" bar — but no longer because the two constructions
	// disagree. They agreed only for HOMOGENEOUS groups when this feature
	// first shipped: a chDB differential probe found that sumMap over
	// per-BUCKET counts followed by arrayCumSum along the union sums, at each
	// union bound u, every row's own sub-cumulative count over its OWN
	// buckets <= u, while reference Prometheus's sum by(le) — and the
	// groupArray merge that reproduces it — sums only the rows whose OWN
	// layout contains u. Cerberus issue #2817 closed that at the source: each
	// ROW now cumulates over its own buckets BEFORE the key-wise sumMap, so
	// the merged rung is "sum over the rows carrying u of that row's
	// cumulative count at u" — the fold's own definition, for any mix of
	// layouts — and both ladders go through the same monotonic repair. The
	// equivalence is pinned by a row-level chDB differential against the
	// fold's `b <= u` reading, by end-to-end differentials over heterogeneous
	// and partially-overlapping layouts, and by a Prometheus-parity-enrolled
	// spec fixture on a heterogeneous seed.
	//
	// AutoSelect stays false. Its cost against the linear groupArray merge
	// — internal/promql/classic_bucket_merge_summap.go's header has the
	// table — is within 0.1% at 25,000 x 50 disjoint on both builds, 3-7%
	// lower per entry on 26.8 and 11-16% higher on 26.6 on the larger
	// disjoint layouts, and far lower on a shared one; whether that earns
	// AutoSelect is
	// https://github.com/tsouza/cerberus/issues/4079. No ceiling bounds
	// either merge construction: a merge too large for the per-query cap
	// fails at ClickHouse's memory limit, which the Prometheus head answers
	// with its classic-histogram memory-limit 422. The feature is reachable by
	// explicit CERBERUS_CH_OPTIMIZATIONS=classic_bucket_merge_summap listing.
	//
	// The NaN asymmetry #2756 documented as a second, accepted risk is gone
	// with the same change: arrayCumSum now runs over ONE ROW's own buckets,
	// the same reach the groupArray merge's per-row reduction gives a NaN, and the repair layer
	// both paths share answers a poisoned rung identically. See
	// internal/promql/classic_bucket_merge_summap.go's header.
	FeatureClassicBucketMergeSumMap = "classic_bucket_merge_summap"

	// FeatureTraceIDProjection gates the curated `ADD PROJECTION IF NOT
	// EXISTS proj_trace_id (SELECT TraceId, _part_offset ORDER BY TraceId)`
	// ALTER (cerberus issue #2767) on the otel_traces and otel_logs tables.
	// Neither table's own ORDER BY carries TraceId — otel_traces sorts
	// (ServiceName, SpanName, Timestamp) and otel_logs sorts
	// (toStartOfFiveMinutes(Timestamp), ServiceName, Timestamp) — so a
	// trace-by-id lookup or a logs<->traces correlation hop has no primary-key
	// locality on either side; today it is served only by the idx_trace_id
	// bloom_filter skip index (trace_id_index_probe_chdb_test.go's bar),
	// which grants probabilistic GRANULARITY-coarse pruning, not exact row
	// addressing. proj_trace_id stores only the sort key plus the
	// _part_offset pointer back into the base part — a lightweight
	// "secondary index" projection, not a full column copy — so ClickHouse
	// can resolve a TraceId predicate to exact rows once the query optimizer
	// (>= 25.11, see FeatureTraceIDBitmapFilter) or an explicit query targets
	// it.
	//
	// VERSION FLOOR: 25.5 — the first release accepting `_part_offset` inside
	// a normal projection's SELECT list (upstream PR #78429, "Projection
	// Index Step 1: Support _part_offset in normal projections"); ADD
	// PROJECTION with this shape is rejected outright below it. cerberus
	// emits for servers down to 24.8 (versions.yaml
	// probe_fallback_clickhouse), so unlike every projection in
	// metricCatalogProjections (unconditional today) this ALTER needs the
	// version-conditional DDL gate internal/schema/ddl.Config.
	// TraceIDProjectionEnabled threads — the boot resolver here supplies the
	// verdict the SAME way it already does for FeatureColumnStatistics
	// (internal/schemaboot.DDLConfig, cmd/cerberus's chOptResolution),
	// reusing the SAME probed-version detection rather than adding a second
	// one.
	//
	// BOTH otel_traces and otel_logs carry the projection, not traces alone:
	// the issue's own motivation names logs<->traces correlation, not just
	// trace-by-id, and TraceIDIndexProbe (trace_id_index_probe_chdb_test.go)
	// already requires BOTH sides index-served for Consistent()==true —
	// otel_logs' ORDER BY has no more TraceId locality than otel_traces'
	// does, so scoping the projection to traces alone would leave the logs
	// side of every correlation hop on the bloom filter.
	//
	// NOT auto-selected (AutoSelect=false), mirroring FeatureColumnStatistics'
	// posture on a fresh floor-raising DDL feature: the MATERIALIZE
	// PROJECTION backfill cost for existing parts and the steady-state
	// merge-time maintenance cost on new parts are real (if the issue's own
	// Risks section correctly calls them "tiny") but unmeasured at production
	// data volumes beyond this PR's own synthetic benchmark — an operator
	// opt-in via CERBERUS_CH_OPTIMIZATIONS=trace_id_projection until that
	// evidence accumulates, exactly the posture column_statistics and
	// map_bucketed_serialization already took on their own new floors.
	FeatureTraceIDProjection = "trace_id_projection"

	// FeatureLokiCatalogMV gates the curated `CREATE MATERIALIZED VIEW ...
	// REFRESH EVERY 5 MINUTE ... TO loki_label_catalog AS SELECT ...` DDL
	// (cerberus issue #2770) that maintains a small per-label-key
	// cardinality catalog table on top of the logs table, refreshed on a
	// schedule instead of computed per request.
	// `/loki/api/v1/detected_labels` (internal/api/loki/detected_labels.go)
	// serves from the catalog when eligible — a request that carries no
	// LogQL selector, i.e. a datasource-open probe — and falls back to its
	// existing per-request server-side GROUP BY otherwise; the fallback
	// path is untouched and permanent, not a transitional shim. A selector
	// is left on the fallback path deliberately: the catalog is unkeyed by
	// stream, so a selector-scoped request (Grafana Logs Drilldown's
	// per-service view) cannot be answered from it without either
	// service-keying the catalog or narrowing eligibility further — the
	// issue calls for the SIMPLER, more conservative rule, which this is.
	//
	// VERSION FLOOR: 24.10 — upstream PR #70550 ("Refreshable materialized
	// views: minor fixes + GA") removed the
	// `allow_experimental_refreshable_materialized_view` flag requirement
	// in the 24.10 release, making `CREATE MATERIALIZED VIEW ... REFRESH
	// EVERY ...` a plain, unflagged DDL statement. Below 24.10 the CREATE is
	// rejected outright (or requires the experimental flag cerberus never
	// sets), so — like FeatureTraceIDProjection and FeatureColumnStatistics
	// on their own newer floors — this needs the version-conditional DDL
	// gate in internal/schema/ddl.Config (LokiLabelCatalogEnabled) rather
	// than rendering unconditionally.
	//
	// The catalog is DELIBERATELY a full-window aggregate (last 24h,
	// bounding the per-refresh scan cost), computed server-side over every
	// row in that window — NOT a sampled peek. Its cardinality estimates
	// therefore do NOT reproduce the peek-based path's numbers bit-for-bit,
	// which is intentional: unlike every OTHER estimate this endpoint
	// family emits (deliberately matched to upstream Loki's peek-based HLL
	// sketches so the compat harness diffs clean), the catalog path is a
	// different computation over a different, larger data window by
	// design — exempted from that parity requirement, not merely
	// undertested against it.
	//
	// NOT auto-selected (AutoSelect=false), mirroring FeatureTraceIDProjection's
	// posture on its own fresh floor-raising DDL feature: the refresh's
	// steady-state scan cost against a real 24h window of production log
	// volume is unmeasured beyond this feature's own synthetic benchmark, so
	// enabling it is an operator opt-in via
	// CERBERUS_CH_OPTIMIZATIONS=loki_catalog_mv pending that evidence.
	FeatureLokiCatalogMV = "loki_catalog_mv"

	// FeatureTempoTagCatalogMV gates the curated `CREATE MATERIALIZED VIEW
	// ... REFRESH EVERY 5 MINUTE ... TO tempo_tag_catalog AS SELECT ...`
	// DDL (cerberus issue #2771, the Tempo sibling of FeatureLokiCatalogMV
	// above) that maintains a per-(scope, tag-key) top-values catalog over
	// the traces table's resource / span / event / link attribute
	// families, refreshed on a schedule instead of scanned per request.
	// `/api/v2/search/tags` and `/api/search/tag/{name}/values`
	// (internal/api/tempo/search_tags.go, search_tag_values.go) serve from
	// the catalog when eligible — see internal/api/tempo/tag_catalog.go's
	// eligibility rule — and fall back to the existing live attribute-map
	// scan otherwise; the fallback path is untouched and permanent, exactly
	// as FeatureLokiCatalogMV's own doc describes for its sibling.
	//
	// The catalog covers resource, span, event, and link scopes — the
	// event/link (Nested Array(Map)) arms were added by cerberus issue
	// #2850 after measuring their refresh cost against the same traces
	// table (see the DDL render function's own SCOPE COVERAGE doc for the
	// numbers); only instrumentation scope stays on the live path
	// unconditionally, because the upstream schema carries no such column
	// by default. Filtered tag/tag-value lookups (the V2 `q=<TraceQL>`
	// narrowing parameter) also stay on the live path unconditionally: the
	// catalog has no way to answer "values on spans matching this
	// predicate" without evaluating the predicate per row, which is
	// exactly the scan this feature exists to avoid.
	//
	// VERSION FLOOR: 24.10 — same upstream PR #70550 floor
	// FeatureLokiCatalogMV cites; see that constant's doc for the
	// evidence, which applies identically here (same REFRESH EVERY DDL
	// shape, same server-side gate).
	//
	// NOT auto-selected (AutoSelect=false), mirroring FeatureLokiCatalogMV's
	// posture: the refresh's steady-state scan cost against a real traces
	// table is unmeasured beyond this feature's own synthetic benchmark, so
	// enabling it is an operator opt-in via
	// CERBERUS_CH_OPTIMIZATIONS=tempo_tag_catalog_mv pending that evidence.
	FeatureTempoTagCatalogMV = "tempo_tag_catalog_mv"

	// FeatureExpHistogramMergeSumMap opts the across-series exponential
	// (native) histogram merge stage — both of its call sites,
	// histogram_native_sum.go's expHistogramGroupMergedInstant (instant
	// mode) and lowerExpHistogramSumOrAvgRange (range/query_range mode,
	// cerberus issue #3027) — onto a two-pass sumMap-keyed reshape, see
	// internal/promql/exp_histogram_merge_summap.go. Every shape is
	// eligible: instant or range mode, any by()/without() grouping
	// (cerberus issue #2865), SUM or AVG fold (cerberus issue #2866) —
	// see promql.NativeExpHistogramMergeLowerer's own doc.
	//
	// sumMap is old, always-available ClickHouse functionality — no
	// version floor to probe, matching FeatureClassicBucketMergeSumMap's
	// own posture.
	//
	// AutoSelect is false. Real ClickHouse 26.6 measurements taken for
	// issue #2757, against the actual emitted SQL, found this design wins
	// 13-43x on memory at realistic OTel-SDK-default bucket width (~160)
	// once row count reaches the hundreds-to-thousands range — but is
	// roughly PARITY at a single series and costs MORE memory than the
	// existing fold for a SINGLE series carrying an unusually wide
	// individual bucket layout (width 1,280 and up), because the new
	// design's own reconstruction step is width^2 in the worst case,
	// independent of row count (see exp_histogram_merge_summap.go's
	// header for the full measured table). Its own budget guard is now
	// real-ClickHouse-calibrated per shape — single-group, multi-group
	// instant, and multi-group range mode each have their OWN ceiling
	// (exp_histogram_merge_summap_bound.go) — but the proven single-series-
	// wide-layout regression above is a real, permanent property of this
	// design, not a calibration gap, so this feature stays reachable only
	// by explicit CERBERUS_CH_OPTIMIZATIONS=exp_histogram_merge_summap
	// listing, mirroring FeatureClassicBucketMergeSumMap's own posture for
	// a feature with a proven, real regression on a specific input shape.
	FeatureExpHistogramMergeSumMap = "exp_histogram_merge_summap"

	// FeatureJoinSpill stamps max_bytes_before_external_join = cap/2 (the
	// SAME cap-relative arithmetic internal/engine/spill.go's unconditional
	// group_by/sort stamps use, keyed off CERBERUS_CH_QUERY_MAX_MEMORY) on
	// join-bearing query plans (cerberus issue #2779). Join memory today is
	// protected only by throwIf cardinality guards (VectorJoin's own
	// ManyToManyMatchMessage) and structural shape restrictions — neither is
	// a memory backstop — so a big hash build (PromQL many-to-many vector
	// matching, a group_left skew, the delta-prefix LEFT JOIN, a TraceQL
	// structural join) can still hit the destructive MEMORY_LIMIT_EXCEEDED
	// (code 241) abort the group_by/sort stamps were added to prevent for
	// aggregation and sort.
	//
	// EXPLICIT stamp, not the ClickHouse-native ratio default: ClickHouse
	// 26.5+ ships max_bytes_ratio_before_external_join=0.5, but a ratio
	// setting is silently ignored when no server/user memory limit is
	// configured — the exact failure mode ClickHouse#76740 documents for the
	// analogous max_bytes_ratio_before_external_group_by. cerberus does not
	// control whether an operator's ClickHouse profile sets a server-side
	// limit, so the ratio default cannot be relied on at any floor this
	// feature supports; the explicit byte stamp is unconditional the way the
	// group_by/sort stamps already are.
	//
	// VERSION FLOOR: max_bytes_before_external_join itself carries an
	// EXPERIMENTAL marker at its 26.4 introduction (the release
	// presentations.clickhouse.com/2026-release-26.4 covers it; the
	// changelog #264 anchor does not surface the entry) and is treated as
	// production-grade from 26.5, where the ratio-default sibling setting
	// ships alongside it. This registry entry pins the floor to 26.4 —
	// where the setting is FIRST available to stamp, regardless of its own
	// maturity label — and separately marks the registry Stability as
	// Experimental to keep that honestly reflected in operator-facing docs,
	// mirroring how the timeSeries*ToGrid family stays Experimental in
	// maturity while still being version-gated AutoSelect (Stability and
	// AutoSelect are deliberately decoupled — see the Feature.AutoSelect
	// doc below).
	//
	// AutoSelect is true: like the group_by/sort stamps this narrows, the
	// setting is RESULT-EQUIVALENT (spill changes only execution strategy,
	// never the rows) and strictly protective — an operation whose join
	// build stays under spillThreshold(cap) never spills, so a normal query
	// is byte-for-byte unaffected, and only a join approaching the cap
	// spills-and-completes instead of aborting. There is no downside to
	// auto-enabling a pure availability win on every server that supports
	// the setting.
	//
	// Known cost (from the issue, verified): on 26.4-26.7 configuring join
	// spill loses some post-build join optimisations (tryRerangeRightTableData,
	// FixedHashMap conversion, shared runtime filters) — a cost the
	// ratio-default path pays too, so it is not specific to the explicit
	// stamp. The fix ships in 26.8 (upstream PR #111972), NOT 26.7. This is
	// the same trade the group_by/sort spill stamps already accept — an
	// OOM abort is an availability bug, not an optimisation opportunity — so
	// it does not change the AutoSelect posture.
	FeatureJoinSpill = "join_spill"

	// FeatureDistinctSpill stamps max_bytes_before_external_distinct = cap/2
	// (internal/engine/spill.go's spillThreshold, the arithmetic the group_by,
	// sort and join spill stamps share) on every data-plane query (cerberus
	// issue #3981). Before ClickHouse 26.9 a DISTINCT had no spill path at all:
	// it held every distinct key in an in-memory hash set and aborted with
	// MEMORY_LIMIT_EXCEEDED (code 241) at the cap, and neither the group_by nor
	// the sort threshold reaches it. Cerberus emits high-cardinality DISTINCT
	// in the TraceQL structural recursive closures, the PromQL/LogQL set
	// operations' match-key subqueries, and the lag-adjacency sample dedup.
	//
	// VERSION FLOOR 26.9: ClickHouse#116569 (merged 2026-09-17) adds the
	// external DISTINCT and both of its settings; its backport #120572 lands
	// on the 26.9 branch before v26.9.1.1629-stable, the line's first release,
	// and no 26.8 backport exists — 26.8.36.3 rejects the setting name with
	// code 115, which errors the whole query. test/chserver's
	// TestDistinctSpill_StructuralTraceQLAcrossBuilds pins both sides.
	//
	// EXPLICIT stamp, not the native ratio default: 26.9 also ships
	// max_bytes_ratio_before_external_distinct=0.5, but that ratio is taken of
	// the server or user memory limit, never of max_memory_usage, and has no
	// effect when neither is configured (the ClickHouse#76740 failure mode
	// FeatureJoinSpill's doc describes). The per-query cap cerberus sets is
	// the limit a DISTINCT actually aborts at, so the threshold is sized from
	// it.
	//
	// UNCONDITIONAL within the floor, like the group_by/sort stamps and unlike
	// FeatureJoinSpill's chplan.HasJoin gate: DISTINCT is not a plan node —
	// the emitter introduces it inside several lowerings (structural closures,
	// set-operation subqueries, sample dedup) — so no plan predicate names
	// every query that carries one, and a missed shape would silently keep
	// its unbounded hash set. The stamp costs nothing on a query without a
	// DISTINCT (only the DISTINCT transform reads it) or on one whose memory
	// stays under the threshold, which ClickHouse compares with the WHOLE
	// query's tracked memory.
	//
	// Result caveat, from the upstream PR: once a DISTINCT has spilled, float
	// keys that compare equal but differ in their bits (0. and -0., NaN
	// payloads) collapse to one row; a value class handled entirely in memory
	// keeps the distinction. The only cerberus DISTINCT carrying a float is
	// the lag-adjacency sample dedup's (timestamp, value) key, where two such
	// rows at one series and timestamp are the conflicting-duplicate case.
	// The alternative to a spill is the code-241 abort, and 26.9's ratio
	// default spills the same way under a server limit whether or not
	// cerberus stamps anything.
	//
	// Inside a recursive CTE (the TraceQL structural closures) the DISTINCT
	// of the anchor and of each recursive step spills — system.query_log
	// records ExternalDistinctWritePart on such queries — but ClickHouse's
	// RecursiveCTESource keeps each step's OUTPUT in memory, so the stamp
	// removes the hash set's share of the step's memory, not the working
	// table's: a closure whose distinct rows alone outgrow the cap still
	// aborts with code 241.
	//
	// Stability is Experimental: the external DISTINCT is new in 26.9 and
	// upstream is still refining it (ClickHouse#121772 trims unnecessary
	// spilling).
	//
	// AutoSelect is false although the stamp only turns an abort near the cap
	// into a disk-backed completion, the posture FeatureJoinSpill auto-selects
	// on: every AutoSelect floor must be one the quickstart's ClickHouse can
	// demonstrate (versions.yaml quickstart_clickhouse, check (d) of
	// .github/scripts/clickhouse-version-sync.mjs), and the quickstart runs
	// below 26.9. Until it reaches 26.9 the feature is reached by explicit
	// listing (CERBERUS_CH_OPTIMIZATIONS=auto,distinct_spill); cerberus issue
	// #4014 tracks flipping it.
	FeatureDistinctSpill = "distinct_spill"

	// FeatureTraceIDBitmapFilter stamps
	// min_table_rows_to_use_projection_index=0 (internal/engine's
	// settingMinTableRowsToUseProjectionIndex) on a query plan carrying a
	// TraceId-keyed predicate or join (cerberus issue #2767) — a top-level
	// equality (the Tempo trace-by-id GET), a flat or subquery membership
	// test (the /api/search root-lookup and structure-tab top-N gate), or a
	// chplan.StructuralJoin's recursive closure (every TraceQL structural
	// query). See internal/engine.eligibleForTraceIDBitmapFilter for the
	// exact plan shapes matched.
	//
	// VERSION FLOOR: 25.11 — upstream PR #81021 ("Projection Index Step 3:
	// ... allow using projections (that use SELECT of _part_offset and a
	// different ORDER BY) as a secondary index. When enabled, certain query
	// predicates can be used to read from projection parts and generate
	// bitmaps to filter rows efficiently during the PREWHERE stage"), the
	// changelog's own "when enabled" phrasing. The gate the changelog names
	// is NOT a single boolean toggle — verified against the PR's own diff of
	// src/Core/Settings.cpp / SettingsChangesHistory.cpp, not assumed from
	// the changelog prose — but the pair of UInt64 thresholds the same PR
	// introduces alongside it: min_table_rows_to_use_projection_index (only
	// consider the projection index once the scanned table clears this row
	// count; default 1,000,000) and max_projection_rows_to_use_projection_index
	// (only apply it once the estimated projection read is under this row
	// count; default 1,000,000, left untouched — a TraceId point lookup's
	// estimated projection read is a handful of rows regardless of table
	// size, so the default never blocks it). A real production otel_traces/
	// otel_logs table clears the row-count default on its own, but a small
	// or synthetic table — every chdb-tagged test fixture included — does
	// not, which would silently leave the bitmap path unreachable exactly
	// where this issue's own EXPLAIN acceptance test needs to prove it fires;
	// stamping the threshold to 0 makes the path deterministic regardless of
	// table size rather than relying on production scale to clear a default
	// that was never meant to gate correctness.
	//
	// AutoSelect is true: the stamp is RESULT-EQUIVALENT (it only widens
	// which physical path the optimizer is allowed to consider; a table
	// carrying no proj_trace_id projection at all is unaffected either way)
	// and strictly protective in the same sense FeatureJoinSpill and
	// FeatureArgAndMaxFusion are — there is no server on which lowering this
	// threshold produces a different query result, only a different (never
	// worse, per ClickHouse's own cost-based projection selection) physical
	// plan. Independent of FeatureTraceIDProjection: a server can satisfy
	// this floor (25.11) without satisfying that one (25.5) only if it
	// regressed version, which preflight already rejects, and the stamp is a
	// harmless no-op on any table that carries no proj_trace_id projection.
	FeatureTraceIDBitmapFilter = "trace_id_bitmap_filter"

	// FeatureArgAndMaxFusion opts two narrow chsql emission sites off the
	// `argMax(Value, TimeUnix)` + separate `max(TimeUnix)` two-aggregate
	// pairing onto ClickHouse's fused `argAndMax(Value, TimeUnix)` (a
	// single Tuple(Value, TimeUnix)-returning aggregate), destructured back
	// into the two columns via `tupleElement` in the outer SELECT (cerberus
	// issue #2764): chplan.RangeLWR.SampleTimestamp's collapse (the
	// `timestamp(<selector>)` carve-out native ToGrid can't serve —
	// internal/chsql/range_lwr.go, the pairing exists ONLY when
	// SampleTimestamp is requested) and internal/chsql/vector_join.go's
	// non-derived, non-StepAligned "latest sample" per-side join
	// aggregation. StepAligned (range-mode) and derived (range-vector-
	// operand) join arms are untouched — the StepAligned arm never pairs
	// the two aggregates at all (TimestampColumn is a plain GROUP BY key
	// there), and the derived arm has no real TimestampColumn to argMax by.
	//
	// VERSION FLOOR: 25.11, NOT the docs page's "Introduced in: v1.1.0"
	// badge — that badge is a docs-tooling artifact unrelated to any real
	// ClickHouse product release (product releases run 24.x/25.x; nothing
	// in ClickHouse versions as "1.1.0"). Verified against two independent
	// authoritative sources instead: upstream PR
	// https://github.com/ClickHouse/ClickHouse/pull/89884 ("Implement
	// argAndMin, argAndMax functions"), merged 2025-11-17, and the official
	// ClickHouse 25.11 release blog
	// (https://clickhouse.com/blog/clickhouse-release-25-11), whose
	// "argAndMin and argAndMax" section states outright "ClickHouse 25.11
	// introduces the argAndMax and argAndMin functions" — both naming the
	// same author/PR. argAndMax needs no allow_experimental_* setting: it
	// shipped as a plain new aggregate function, not behind an experimental
	// gate, so RequiresExperimentalTSGrid is false.
	//
	// EQUIVALENCE (verified, not merely assumed the way the issue's own
	// risk section flagged it): downstream code never reads WHICH row
	// argMax(Value, TimeUnix) picked among ties on TimeUnix, only the
	// selected Value and the max(TimeUnix) value itself — see
	// chplan.RangeLWRSampleTimestampColumn's consumers
	// (internal/promql/date_fns.go's timestamp() lowering,
	// internal/promql/duplicate_labelset_guard.go). max(TimeUnix) is a
	// PLAIN deterministic aggregate with no tie-break ambiguity of its own
	// — the tie-break only affects which Value argMax happens to pair with
	// a TIED max(TimeUnix), and that ambiguity is identical whether the
	// picking is done by two separate aggregates or by one fused
	// argAndMax, because ClickHouse's argAndMax is documented to compute
	// the identical "value corresponding to max(val)" selection argMax
	// does — it is a packaging of the same underlying mechanism, not a
	// different one. So fusion introduces no NEW divergence in either the
	// timestamp component (never ambiguous, tie or no tie) or the value
	// component (equally ambiguous either way).
	//
	// EXPECTED WIN (the issue's own honest accounting): ClickHouse keeps
	// ONE hash-table entry per GROUP BY key regardless of aggregate count,
	// and per-group memory is dominated by the Attributes-Map group key —
	// so fusion saves one fewer aggregate state (create/update/merge/
	// serialize) and one fewer per-row comparison, roughly a third of the
	// two states' payload, NOT a halving. Small but essentially free, most
	// visible on high-cardinality instant queries and timestamp()
	// carve-outs — the fixed-size-accumulator shape
	// internal/chsql/lwr_fanout_bound.go already optimizes for.
	//
	// AutoSelect is true: a pure, version-gated, tie-invariant win with no
	// operator tradeoff to weigh (unlike FeatureColumnarResultDecode /
	// FeatureMapBucketedSerialization / FeatureColumnStatistics), so auto
	// picks it on any server that meets the 25.11 floor — mirroring the
	// timeSeries*ToGrid family's own AutoSelect posture for a
	// proven-equivalent, version-gated substitution. Stability is
	// Experimental purely on account of the underlying ClickHouse function
	// being very new (25.11, no fielded deployment history yet), the same
	// reasoning the ts_grid family's own Experimental marking uses despite
	// also being AutoSelect true.
	FeatureArgAndMaxFusion = "arg_and_max_fusion"

	// FeatureResultCache stamps use_query_cache=1 + query_cache_ttl on a
	// cerberus-eligible read path — a query whose evaluated window has fully
	// CLOSED (every range-mode window End lies before now minus the
	// deployment's configured ingest-lag horizon, and no now()/now64()
	// expression reaches the emitted SQL; see
	// internal/engine.eligibleForResultCache) — so ClickHouse's query result
	// cache can answer a dashboard's byte-identical re-issue of the same
	// query_range without re-scanning.
	//
	// The setting family (use_query_cache, query_cache_ttl) is long-stable —
	// ClickHouse shipped the query cache in 23.2, well before cerberus's
	// minimum supported version — so unlike condition_cache there is no version floor above
	// the supported baseline to gate on. What a version floor CANNOT catch is
	// a deployment that runs a hardened/constrained profile pinning or
	// forbidding use_query_cache, or a server whose query cache is disabled
	// entirely (query_cache_max_size_in_bytes=0): the resolver instead gates
	// on a boot capability probe (ProbeResultCacheCapability,
	// RequiresResultCacheCapability below), mirroring how
	// RequiresExperimentalTSGrid gates the native timeSeries*ToGrid family on
	// a SEPARATE probed capability rather than trusting the version floor
	// alone.
	//
	// The two guards are INDEPENDENT and both required, which cerberus issue
	// #2895 established the hard way. cerberus's closed-window gate decides
	// which windows are stale-safe to cache; ClickHouse decides which
	// STATEMENTS its cache can vouch for, and it vetoes any query containing a
	// function it classifies as non-deterministic. Those are different
	// questions, so an eligible window is NOT by itself a cacheable statement:
	// arrayJoin — how every non-native range lowering fans samples across the
	// step grid — is one of the functions ClickHouse vetoes. Treating its
	// query_cache_nondeterministic_function_handling as mere defense in depth
	// was the error: its server default is `throw`, so the veto FAILED those
	// queries rather than merely leaving them uncached, until the stamp began
	// co-sending `ignore` (see chclient.WithResultCacheSetting). The veto over
	// statements that read a system table, query_cache_system_table_handling,
	// has the same `throw` default and the same co-stamped `ignore`.
	//
	// AutoSelect is true: with the veto costing a cache miss instead of the
	// query, a query BOTH gates admit is safe to cache on any capable server
	// and one either gate declines simply runs uncached, so there is no
	// operator tradeoff to weigh. A deployment that wants the result cache off
	// entirely omits it from an explicit CERBERUS_CH_OPTIMIZATIONS list (or
	// sets "off"), exactly the opt-out condition_cache and every other
	// AutoSelect feature already give an operator — no separate dedicated flag
	// is needed.
	FeatureResultCache = "result_cache"

	// FeatureLazyMaterialization stamps query_plan_optimize_lazy_materialization=1
	// + query_plan_max_limit_for_lazy_materialization=<the query's own LIMIT> on
	// any plan carrying an `ORDER BY Timestamp DESC LIMIT N` (or ASC) shape — see
	// internal/engine.EligibleForLazyMaterialization, which is head-agnostic (it
	// matches the chplan shape, not the query language). Tempo's handler.go
	// builds it directly for /search/recent, boundNewestTraces, and
	// structural_two_phase.go's phase-A ranking; since cerberus issue #2829,
	// Loki's LogQL lowering (internal/logql/lower.go's logLineLimit)
	// also emits it for the request `limit`, for every log-line query.
	// ClickHouse defers fetching every non-sort-key column (SpanAttributes,
	// ResourceAttributes, Events, Links — the wide OTel span payload) until
	// AFTER the ORDER BY + LIMIT has picked the surviving rows, instead of
	// reading them for the whole scanned window and discarding most of it.
	//
	// This replaces cerberus's own hand-rolled late-materialisation rewrite
	// (formerly internal/chsql/late_mat.go, deleted alongside this feature —
	// cerberus issue #2782): that structural Project(Limit(Filter?(Scan)))
	// matcher never fired on any production query path, because every
	// production Limit construction wraps an OrderBy directly (the matcher's
	// switch only accepted Filter/Scan under Limit), and the Loki line path
	// builds no SQL Limit at all (the request limit is applied Go-side). The
	// server-side setting handles the shape the hand-rolled JOIN-back never
	// could: no second read, no RowKey registry, no degenerate all-zero
	// TraceId JOIN key.
	//
	// The knob is sized to the REQUEST's own LIMIT, never a fixed ceiling:
	// verified on a live chDB 26.5 probe that a max-limit knob BELOW the
	// query's actual LIMIT silently falls back to eager reads (no
	// LazilyReadFromMergeTree step in EXPLAIN PLAN) — a fixed constant would
	// silently stop helping the instant a caller's limit grew past it.
	//
	// VERSION FLOOR: query_plan_optimize_lazy_materialization ships in
	// ClickHouse 25.11 (https://clickhouse.com/docs/whats-new/changelog/2025#2511).
	// Stability is Experimental — the same "very new capability, no fielded
	// deployment history yet" reasoning arg_and_max_fusion's own 25.11-floor
	// entry uses — despite AutoSelect being true.
	//
	// AutoSelect is true: verified on a live chDB 26.5.1.1 probe (EXPLAIN PLAN
	// actions=1 against a seeded otel_traces-shaped table) that stamping both
	// settings is RESULT-EQUIVALENT — identical row count and column set with
	// and without the stamp, byte-identical rows, only the read order/IO
	// pattern changes (a LazilyReadFromMergeTree + JoinLazyColumnsStep pair
	// replaces the eager Expression/Filter/Sort/Limit chain reading every
	// column up front). ClickHouse's own top-N PREWHERE promotion
	// (`__topKFilter` on the sort column) fires independently of this
	// setting — confirmed present in EXPLAIN PLAN even with lazy
	// materialisation forced off (enable_analyzer=0) — so there is no
	// negative PREWHERE interaction to weigh.
	//
	// query_plan_optimize_lazy_materialization is gated behind the analyzer
	// exactly like use_query_condition_cache: forcing enable_analyzer=0 on the
	// same chDB probe made the LazilyReadFromMergeTree step disappear entirely
	// (plain eager ReadFromMergeTree instead), so internal/engine co-stamps
	// enable_analyzer=1 alongside this feature's two settings, mirroring
	// ConditionCache's settingEnableAnalyzer co-stamp — safe because the
	// analyzer is GA on every server this feature's 25.11 floor reaches (well
	// past condition_cache's own 25.3 GA baseline).
	FeatureLazyMaterialization = "lazy_materialization"

	// FeatureFullTextIndex flips internal/schema/ddl.Config.TextIndexEnabled,
	// which swaps the `idx_lower_body` skip index on the logs table's CREATE
	// branch from `tokenbf_v1(32768, 3, 0)` to `TYPE text(tokenizer =
	// 'splitByNonAlpha')` — the SAME index name, over the SAME `lower(Body)`
	// expression, in the SAME upstream-template mutually-exclusive branch
	// HasFullTextSearch already selects (cerberus issue #2773). On an
	// EXISTING table carrying the tokenbf branch from an earlier boot, the DDL
	// apply path installs a SEPARATELY-named `idx_body_text` text index via
	// `ADD INDEX IF NOT EXISTS`. Before executing it, reconciliation reads
	// system.data_skipping_indices and treats any existing text index over
	// lower(Body) as satisfying the feature. Fresh tables therefore keep their
	// CREATE-time idx_lower_body text index, while legacy tokenbf_v1 tables get
	// the additive, crash-safe upgrade without a MATERIALIZE-losing DROP.
	//
	// VERSION FLOOR: 26.2 — the release the `enable_full_text_index` setting
	// (gating table-level acceptance of `TYPE text(...)`) flips from
	// default-OFF (26.1: DB::Exception SUPPORT_IS_DISABLED unless a caller
	// stamps the setting itself) to default-ON, i.e. the text index's actual
	// GA floor, not merely its earliest experimental availability. Verified
	// directly against a probed 26.1.12 vs 26.2.19 pair (`SELECT value,
	// changed FROM system.settings WHERE name = 'enable_full_text_index'`:
	// 26.1 reports "0", 26.2 reports "1"), not assumed from the changelog
	// prose.
	//
	// NOT auto-selected (AutoSelect=false), mirroring FeatureColumnStatistics
	// and FeatureTraceIDProjection's posture on their own new floors: the
	// MATERIALIZE INDEX backfill cost for existing parts and the steady-state
	// index-maintenance cost on new parts (a second body index alongside the
	// untouched legacy tokenbf one — see the doc comment above on why this
	// PR does not retire it) are real but unmeasured at production data
	// volumes beyond this PR's own synthetic benchmark — an operator opt-in
	// via CERBERUS_CH_OPTIMIZATIONS=full_text_index until that evidence
	// accumulates.
	FeatureFullTextIndex = "full_text_index"

	// FeatureTextIndexLineFilter opts internal/chsql's LogQL line-filter
	// emitter (exprLineContent) onto an ANDed per-token `lower(Body) LIKE
	// '%tok%'` prefilter ahead of the UNCHANGED, always-kept
	// `position(Body, ?) > 0` / `match(Body, ?)` row predicate (cerberus
	// issue #2773) — a STRICT-SUPERSET skip-index hint, never a replacement:
	// every token substring of a literal that is itself a substring of Body
	// is trivially also a substring of lower(Body) once both sides are
	// lowered, so the prefilter can only prune granules the row predicate
	// would have rejected anyway, never admit a false positive past the row
	// filter. Scoped to non-negated filters only (`|=`, and `|~` when the
	// pattern round-trips through regexp/syntax as a single OpLiteral, i.e.
	// it is a regex only in name) — a superset prefilter has no sound
	// dual for a NEGATED "must not contain" predicate, so `!=`/`!~` and
	// structurally regex patterns are passed through byte-identical to
	// today. See chplan.LineContent.TextIndexPrefilter's doc for the full
	// eligibility shape.
	//
	// VERSION FLOOR: 26.4 — the release introducing
	// use_text_index_like_evaluation_by_dictionary_scan (default-on),
	// the setting family that lets a text index answer a LIKE '%needle%'
	// predicate by dictionary scan instead of a row-by-row match. Verified
	// directly: `SELECT name FROM system.settings WHERE name ILIKE
	// '%text_index_like%'` returns 0 rows on a probed 26.2.19 server and 3
	// rows (use_text_index_like_evaluation_by_dictionary_scan,
	// text_index_like_min_pattern_length=4,
	// text_index_like_max_postings_to_read=50) on 26.4.5. This feature's
	// floor is thus STRICTLY ABOVE FeatureFullTextIndex's own 26.2 — a
	// server can satisfy one without the other, and this feature is INERT
	// (byte-identical SQL) on any table that carries no text index at all,
	// so listing it without full_text_index is a harmless no-op, not a
	// fatal combination.
	//
	// NOT auto-selected: depends on an independently opt-in DDL feature
	// (full_text_index) actually having been applied and backfilled — auto-
	// enabling the row-filter rewrite ahead of that leaves every emitted
	// LIKE conjunct evaluating the SAME unindexed lower(Body) scan the row
	// predicate already pays for, a pure (if small) per-row LIKE-evaluation
	// tax with no pruning to offset it.
	FeatureTextIndexLineFilter = "text_index_line_filter"

	// FeatureTraceIDExternalTable pushes the /api/search structural
	// two-phase orchestrator's phase-A TraceId result set onto phase B as a
	// native-protocol external (temporary) table instead of splicing it as a
	// literal `TraceId IN (...)` list (restrictStructural, issue #2783).
	// CLIENT-SIDE and version-independent (AlwaysAvailable): clickhouse-go/v2
	// external tables are ordinary native-protocol functionality with no CH
	// version floor, so — like FeatureColumnarResultDecode — this carries no
	// MinVersion gate, only the boot-wired chopt on/off switch the "register
	// as chopt feature, resolve at boot, one lifecycle" rule requires even
	// for a floor-less optimization.
	//
	// The switch is BYTE-SIZE-gated, not width-gated: restrictStructural only
	// takes this path once the literal splice's estimated total bytes (summed
	// across every closure scan site the restriction reaches) crosses a
	// threshold sized against chsql's own emitted-SQL bound
	// (internal/chsql/emit_size_bound.go's 262144-byte maxEmittedSQLBytes,
	// itself ClickHouse's max_query_size default). Below the threshold the
	// literal splice is cheaper (no external-table round trip) and, per this
	// issue's own EXPLAIN indexes=1 verification against a real ClickHouse
	// server, prunes idx_trace_id IDENTICALLY to the external-table form at
	// every closure size tested — the switch exists purely to avoid the
	// literal splice's SQL-text-size failure axis (megabyte-scale statements,
	// chsql's ErrEmittedSQLTooLarge, or a bare max_query_size SYNTAX_ERROR),
	// never to fix a pruning gap.
	//
	// NOT auto-selected (AutoSelect=false): native-protocol-only (the
	// resolver has no way to see Config.Protocol, so cmd/cerberus's own
	// wiring additionally requires Protocol==clickhouse.Native — see
	// buildExternalTraceIDPush), and the production win at today's
	// MaxSearchLimit=1000 is real but unmeasured at scale beyond this issue's
	// own synthetic corpus — an operator opt-in via
	// CERBERUS_CH_OPTIMIZATIONS=trace_id_external_table, mirroring
	// FeatureTraceIDProjection's posture on a fresh, real-CH-server-only
	// mechanism.
	FeatureTraceIDExternalTable = "trace_id_external_table"

	// FeatureTSGridTagGroups opts the instant-mode duplicate-labelset guard's
	// collapsing Aggregate (internal/promql/duplicate_labelset_guard.go —
	// guardNameDropCollision, the name-dropping half; guardLabelRewriteCollision
	// is a documented follow-up, see below) onto grouping by a deduplicated
	// UInt64 id (timeSeriesTagsToGroup(Attributes)) instead of the raw
	// Map(String,String) Attributes column, rehydrating Attributes via
	// timeSeriesGroupToTags only in the wrapping output projection.
	//
	// GROUPING KEYS ARE THE WHOLE FEATURE. The label ops the tag-group family
	// also offers — by / without / label_replace / label_join / group_left
	// through the purpose-built tag functions — are deliberately NOT part of
	// it, and that exclusion is a conclusion rather than a staging note. They
	// are unsound at the sites that would want them, for the same reason the SITE
	// CHOICE below explains at length: timeSeriesTagsToGroup and
	// timeSeriesGroupToTags are STATEFUL, backed by a per-query
	// ContextTimeSeriesTagsCollector, so a group id means nothing outside the
	// single query execution that produced it. Every label op reaches range
	// mode, range mode is what the solver's route B shards, and route B
	// concatenates K per-shard cursors in Go without re-aggregating on any key
	// the shards produced — so a group id would have to cross a shard boundary
	// to survive, which it cannot. Applying them would need a per-shard
	// rehydration story that does not exist, and inventing one to chase an
	// unmeasured win is not a trade this registry makes.
	//
	// The performance case is closed too, and by measurement rather than by
	// argument — see PAYING-SITE SEARCH CLOSED, PERMANENT NEGATIVE below,
	// which re-ran the real-ClickHouse A/B against the strongest multi-stage
	// candidate in the codebase and found the group id paid once per SIDE
	// rather than once per QUERY. A label-op conversion would extend a
	// mechanism already measured negative at every site tried.
	//
	// So there is nothing outstanding to pick up. This paragraph used to say
	// the label ops were "still outstanding, tracked on" an issue — first
	// #2750, then #3195 — while the block below already recorded the search
	// as permanently closed. Two citations rotted into closed issues before
	// the contradiction was noticed, which is the argument for stating the
	// conclusion here instead of pointing at a tracker.
	//
	// SITE CHOICE: guardNameDropCollision is the single most self-contained
	// grouping site in the pipeline that groups on the raw Attributes Map —
	// one file, no entanglement with the out-of-scope label-rewrite/group_left
	// towers, and (checked directly against internal/api/prom/lang.go) reached
	// ONLY from the instant-mode `/api/v1/query` path, which — unlike
	// query_range — never routes through the solver's route-B sharding
	// (internal/solver; classify()/IsSliceInvariant gate route B on Step > 0).
	// That matters concretely: timeSeriesTagsToGroup/timeSeriesGroupToTags are
	// STATEFUL, backed by a per-query ContextTimeSeriesTagsCollector (confirmed
	// by reading the ClickHouse source, src/Functions/TimeSeries/*.cpp) — a
	// group id has NO meaning outside the single query execution that produced
	// it. Route B runs K per-shard ClickHouse queries and concatenates their
	// cursors in Go WITHOUT re-aggregating on any key the shards produced
	// (internal/api/prom/lang.go, internal/api/prom/handler.go's "K per-shard
	// cursors... concatenated, NOT merged" comment), so a route-B-sharded
	// grouping site would need its OWN per-shard rehydration story before any
	// group id could cross a shard boundary — a route-B-sharded grouping site
	// is deliberately out of scope for cerberus issue #2750's own grouping-keys
	// slice; this PR picks a site that structurally cannot reach route B at
	// all, rather than shipping an unverified assumption about cross-shard id
	// reuse. Route-B-sharded grouping sites remain open follow-up work,
	// tracked at https://github.com/tsouza/cerberus/issues/2880.
	//
	// VERSION FLOOR — verified against real ClickHouse 26.1-alpine and
	// 26.2-alpine servers (fresh containers, default config, no
	// allow_experimental_* setting of any kind): timeSeriesTagsToGroup and
	// timeSeriesGroupToTags both work on 26.1 (the issue's own claimed core
	// floor); timeSeriesThrowDuplicateSeriesIf does NOT exist on 26.1
	// (UNKNOWN_FUNCTION) and DOES exist on 26.2 — confirming the issue's "floor
	// 26.1 core; 26.2 specifically for timeSeriesThrowDuplicateSeriesIf" claim
	// exactly. This feature's own MinVersion is pinned to the HIGHER 26.2,
	// not 26.1, even though the PR that introduced this feature did not yet
	// wire timeSeriesThrowDuplicateSeriesIf into the guard's HAVING (it kept
	// the existing throwIf(uniqExact(MetricName) > 1, ...) — the issue's own
	// point that "the Aggregate is also the collapse fix" and the
	// throw-message mechanism is a SEPARATE, independently-verifiable change
	// from the grouping-key swap this feature makes) — one feature id must
	// not silently widen its own effective floor when a follow-up change
	// adopts the throw, without a version bump an operator can see, so the
	// id is pinned to what the FAMILY needs once the throw is adopted, not
	// merely what this change's own diff touches. That follow-up has since
	// shipped as its OWN feature, FeatureTSThrowDuplicateSeriesIf (cerberus
	// issue #3038) — see its own doc for why it is a separate id rather than
	// folded into this one.
	//
	// NO EXPERIMENTAL GATE — RequiresExperimentalTSGrid is deliberately false.
	// The issue flagged the docs show no experimental gate for this family
	// (unlike the timeSeries*ToGrid MATRIX/aggregate family, which stamps
	// allow_experimental_time_series_aggregate_functions) and asked for
	// empirical verification rather than trusting that absence: confirmed —
	// every call above ran on a stock container with no settings applied
	// beyond CLICKHOUSE_USER/PASSWORD, and system.functions lists the whole
	// timeSeriesTagsToGroup/GroupToTags/IdToTags/IdToGroup/StoreTags/
	// ThrowDuplicateSeriesIf family as ordinary (non-experimental) functions on
	// both 26.1 and 26.2.
	//
	// ORDER-INDEPENDENCE — verified directly (the reason this feature can
	// obviate mapSort canonicalisation for THIS grouping site specifically,
	// without weakening it): timeSeriesTagsToGroup(map('a','1','b','2')) and
	// timeSeriesTagsToGroup(map('b','2','a','1')) return the IDENTICAL group id
	// — the function keys on the tag SET, not the Map's iteration order, unlike
	// a raw positional Map comparison (canonical_series_keys.go's whole reason
	// for existing). canonical_series_keys.go / canonical_attributes.go are
	// UNCHANGED by this feature: they still canonicalise every other Map
	// comparison and join in the pipeline this PR does not touch.
	//
	// ALIAS-SCOPING CONSTRAINT — verified directly, and the reason the
	// emission is a wrapping chplan.Project rather than one flat Aggregate:
	// ClickHouse rejects referencing a GROUP BY SELECT-list alias from inside
	// an aggregate function's argument in the SAME SELECT
	// (UNKNOWN_IDENTIFIER), and separately rejects re-deriving the grouping
	// expression a second time inside an aggregate argument
	// (ILLEGAL_AGGREGATION — the analyzer matches the repeated sub-expression
	// against the GROUP BY key and misclassifies the whole aggregate call).
	// The only shape that measured correctly is two query levels: an inner
	// Aggregate that groups on timeSeriesTagsToGroup(Attributes) and carries
	// only the group id plus the existing any(Value)/any(Timestamp)/carry
	// payload (Attributes itself is dropped, never re-read), and an outer
	// Project that reads the group id back as a REAL column from that
	// subquery and calls timeSeriesGroupToTags on it to rehydrate Attributes —
	// exactly "rehydrating Maps only in the final output projection" the issue
	// proposed, not a stylistic choice.
	//
	// AutoSelect is false — and, unlike every other opt-in feature's "no
	// fielded validation yet" posture, this one has a MEASURED reason, not
	// just a cautious default: a real ClickHouse 26.2 A/B (2M rows, the same
	// two SQL shapes this feature emits, FORMAT Null to isolate server-side
	// cost) at both a low (100 distinct label sets) and a high (200,000
	// distinct label sets) group cardinality found the UInt64-group-id path
	// CONSISTENTLY SLOWER in wall clock than the Map GROUP BY it replaces —
	// roughly 2-3x at low cardinality (666-1083ms vs 265-305ms) and ~50%
	// at high cardinality (1358-1506ms vs 881-957ms) — while peak memory was
	// a MIXED result, not a clean win: ~1.8x HIGHER at low cardinality
	// (29.7-34.9MB vs 19.6MB) and only ~10-20% lower at high cardinality
	// (411-413MB vs 462-520MB). The per-query ContextTimeSeriesTagsCollector
	// backing timeSeriesTagsToGroup/timeSeriesGroupToTags (see this feature's
	// own doc above) carries real bookkeeping cost that, at this grouping
	// site's row/cardinality shape, outweighs the O(1)-integer-comparison
	// win the issue's "single biggest CPU/memory lever" framing predicted —
	// this PR's own site was chosen for being the most self-contained
	// worked example the issue names (see this feature's SITE CHOICE note),
	// not for being the highest-cardinality one.
	//
	// PAYING-SITE SEARCH CLOSED, PERMANENT NEGATIVE (cerberus issue #2880):
	// the parent issue's own "single biggest CPU/memory lever for
	// high-cardinality PromQL" framing predicted that a WIDE, HOT,
	// MULTI-STAGE GROUP BY/JOIN site — one where the group id is computed
	// ONCE and consumed by a downstream operator without re-reading the raw
	// Map, unlike guardNameDropCollision's single self-contained Aggregate —
	// was where the win should materialize. #2880 re-ran the identical real
	// ClickHouse 26.2 A/B methodology (2M rows per side, FORMAT Null, same
	// low/high cardinality points) against the strongest such candidate this
	// codebase has: internal/chsql/vector_join.go's CardOneToOne
	// default-matching vector-vector JOIN shape (the emitted SQL
	// test/spec/promql/mapkey_order_binop_default_instant.txtar pins) —
	// BOTH sides already aggregate to one row per matching key
	// (`GROUP BY mapSort(Attributes)`) and the JOIN's own ON clause compares
	// that key again (`ON mapSort(L.Attributes) = mapSort(R.Attributes)`),
	// exactly the "computed once [per side], consumed by a downstream JOIN
	// operator" shape the issue names. The hypothetical ts_tag_groups
	// conversion — both sides `GROUP BY timeSeriesTagsToGroup(Attributes)`,
	// `ON L.gid = R.gid` (a UInt64 equality instead of a Map compare),
	// rehydrating only the surviving side via timeSeriesGroupToTags in the
	// outer Project, mirroring guardNameDropCollisionByTagGroup's own
	// two-level Aggregate+Project shape — was measured LOSING BY A WIDER
	// MARGIN than the already-negative guardNameDropCollision site, not a
	// narrower one: at low cardinality (100 distinct label sets) the
	// UInt64-group-id join ran 470-515ms / 109-116MB peak versus the Map
	// join's 216-227ms / 28.5-37.5MB — ~2.2x slower and ~3-4x MORE memory
	// (worse than guardNameDropCollision's own ~1.8x memory ratio at this
	// cardinality); at high cardinality (200,000 distinct label sets) the
	// UInt64 path ran 748-834ms / 247-256MB versus the Map path's
	// 391-425ms / 193-198MB — ~1.9x slower and ~25-30% MORE memory, losing
	// even the partial memory win (~10-20% LOWER) guardNameDropCollision's
	// own high-cardinality measurement found. Result equivalence between the
	// two shapes was verified directly (identical row count, Value checksum,
	// and rehydrated-label checksum at high cardinality) — the finding is
	// purely a performance regression, not a correctness gap.
	//
	// WHY IT LOSES BY MORE, NOT LESS: the per-query
	// ContextTimeSeriesTagsCollector's bookkeeping cost is paid during the
	// ROW-LEVEL reducing scan — once per input row, on EACH side of the
	// join independently, before either side's GROUP BY has reduced
	// anything — while the mechanism's only possible saving (a cheaper
	// UInt64 equality instead of a Map compare) applies solely to the
	// JOIN's already-reduced, per-side-cardinality comparison. The cost
	// scales with input ROWS (2M on each side); the benefit scales with
	// GROUP cardinality (a small fraction of that). Using the mechanism on
	// two aggregating sides of a join pays that fixed per-row registration
	// cost TWICE rather than amortizing it over more downstream reuse, which
	// is exactly why memory got WORSE relative to guardNameDropCollision's
	// single-Aggregate site rather than better. This also answers the
	// "multiple downstream stages" framing directly: adding a further join
	// arm keyed on the same mechanism would add a further independent
	// per-row registration cost, not remove one, so a three-way (or wider)
	// fan-out cannot flip this result — the row-level registration cost is
	// paid once per SIDE, not once per QUERY, so no amount of downstream
	// reuse of an already-computed id amortizes it.
	//
	// This closes the search #2750 and #2880 opened: no grouping site in
	// this codebase — neither the single self-contained Aggregate #2750
	// converted nor the wider multi-stage JOIN #2880's own framing predicted
	// would win — beats the Map GROUP BY it would replace. AutoSelect stays
	// false PERMANENTLY, not pending further investigation: the mechanism
	// (grouping-key correctness, round-trip fidelity, version floor) is
	// proven; the performance case is proven negative at both the
	// single-stage and multi-stage shapes this family of issues named as
	// candidates. guardLabelRewriteCollision (cerberus issue #2880 item 2)
	// is deliberately NOT converted for exactly this reason — converting it
	// would extend a mechanism now measured negative at every site tried,
	// not merely unvalidated at one. Reachable only via an explicit
	// CERBERUS_CH_OPTIMIZATIONS=ts_tag_groups listing (or
	// "auto,ts_tag_groups") for whatever narrow, already-fielded shape an
	// operator has independently measured to win on their own data.
	FeatureTSGridTagGroups = "ts_tag_groups"

	// FeatureTSThrowDuplicateSeriesIf opts the duplicate-labelset guard's
	// HAVING (internal/promql/duplicate_labelset_guard.go's
	// guardNameDropCollision / guardNameDropCollisionByTagGroup, and
	// lower.go's wrapDropNameCollisionGuard — the instant name-drop, the
	// ts_tag_groups name-drop variant, and the range-vector name-drop guard,
	// which all share [duplicateLabelsetGuardExpr]) onto
	// timeSeriesThrowDuplicateSeriesIf instead of the hand-rolled
	// throwIf(uniqExact(MetricName) > 1, <static message>) (cerberus issue
	// #3038, split from #2880 item 3). The collector-backed function names
	// the ACTUAL colliding tags in its error message; the static message
	// this feature replaces names none.
	//
	// DELIBERATELY SEPARATE from FeatureTSGridTagGroups: this feature does
	// NOT require — and, when disabled, does not use — the UInt64 tag-group-
	// id grouping key that feature swaps in. Every HAVING site above already
	// exposes (or can freshly derive, via its own Attributes column) a
	// timeSeriesTagsToGroup(Attributes) id purely as this call's second
	// argument, independent of what the surrounding Aggregate groups BY. So
	// unlike FeatureTSGridTagGroups this feature carries none of that
	// feature's measured-negative performance story — it changes an error
	// MESSAGE, not a GROUP BY shape — and piggybacking on the
	// ts_tag_groups id would incorrectly gate a strict diagnostics
	// improvement behind an unrelated, proven-slower-at-this-site,
	// opt-in-only mechanism.
	//
	// SHAPE — verified directly against a real ClickHouse server (chDB
	// 26.5.1.1, comfortably above this feature's own 26.2 floor): calling
	// timeSeriesThrowDuplicateSeriesIf(count() > 1, timeSeriesTagsToGroup(
	// Attributes)) from HAVING over a plain `GROUP BY Attributes` (the
	// default, non-ts_tag_groups shape) raises the collector-backed message
	// with NO two-level Aggregate+Project rewrite and NO alias-scoping
	// rejection — re-deriving timeSeriesTagsToGroup(Attributes) inside
	// HAVING is not the same failure FeatureTSGridTagGroups's own doc
	// records (ILLEGAL_AGGREGATION fires only when the SAME expression used
	// for GROUP BY is re-derived a second time inside an AGGREGATE
	// function's own SELECT-list argument; a plain HAVING predicate is
	// neither). Passing the ts_tag_groups shape's own tag-group-id column as
	// the second argument (instead of a fresh timeSeriesTagsToGroup call)
	// verified equally cleanly. Both shapes correctly abort with the
	// real colliding tags named, and correctly pass through distinct label
	// sets unaborted.
	//
	// VERSION FLOOR: 26.2, the same floor
	// FeatureTSGridTagGroups pins for this exact function — re-verified
	// today, not merely inherited: UNKNOWN_FUNCTION on a 26.1 chDB build,
	// present and working on 26.5.1.1. No allow_experimental_* setting is
	// needed on either build.
	//
	// AutoSelect is true — unlike FeatureTSGridTagGroups, this feature has
	// no measured downside to weigh: it is a pure error-message substitution
	// on an already-guaranteed-to-abort query, with the identical HAVING
	// shape (same aggregate condition, same `= 0` idiom) either way, so a
	// server past the version floor gets the better diagnostics without an
	// operator opt-in. Stability stays Experimental rather than Stable
	// because, like FeatureJoinSpill / FeatureTraceIDBitmapFilter /
	// FeatureArgAndMaxFusion, the function itself is fresh (26.2) and has no
	// fielded production history yet — only a version-floor and shape
	// verification, the same bar those siblings shipped AutoSelect: true on.
	FeatureTSThrowDuplicateSeriesIf = "ts_throw_duplicate_series_if"

	// FeatureExpHistogramTwoLevel stamps a near-zero
	// group_by_two_level_threshold_bytes on a plan carrying a WINDOWED
	// exponential-histogram per-series grouping, so ClickHouse's aggregator
	// converts to its two-level hash table immediately instead of holding the
	// whole per-series groupArray state in ONE block and handing that one
	// block to the array stages stacked above it.
	//
	// The peak memory of every exp-histogram window query is set by that
	// conversion and by nothing else. Measured on a real ClickHouse 26.6.4.55,
	// the SAME query with two-level DISABLED versus at its 50 MB default
	// versus stamped: 21 anchors 157.38 / 157.38 / 26.67 MiB; 61 anchors
	// 383.43 / 383.43 / 53.09 MiB; 361 anchors 2451.64 / 249.91 / 249.90 MiB.
	// Below the default the disabled and default columns are IDENTICAL -- the
	// aggregator never converts and the fan-out is unbounded; past it the
	// default converts on its own and stamping changes nothing. Cerberus
	// stamped neither threshold, so which side of that line a query landed on
	// was incidental in series count x samples x stored bucket width, and the
	// curve reads as "more anchors, LESS memory" across the boundary (249.91
	// MiB at 361 anchors against 383.43 MiB at 61) -- which is exactly how a
	// query's headroom becomes unpredictable for an operator sizing
	// CERBERUS_CH_QUERY_MAX_MEMORY.
	//
	// The stamp still holds on ClickHouse 26.8.36.3, whose adaptive aggregator
	// (FeatureHistogramAdaptiveAggregatorOff) changed the single-level path
	// beneath it. Re-measured for #3986 against 26.6.8.7 on the same 10-series
	// exp-histogram rate() window, stamped / 50 MB default / disabled: 21
	// anchors 41.2 / 41.2 / 41.2 MiB on both lines; 61 anchors 26.6 41.1 / 94.0
	// / 94.0 and 26.8 41.2 / 98.3 / 98.2 MiB; 500 series at 61 anchors 26.6
	// 97.1 / 95.6 / 107.9 and 26.8 98.5 / 97.0 / 108.6 MiB.
	//
	// It is RESULT-EQUIVALENT: two-level aggregation is an execution
	// strategy, and the rows it emits are the rows the single-level table
	// would have emitted.
	//
	// MinVersion is AlwaysAvailable. group_by_two_level_threshold_bytes has
	// existed for years before cerberus's minimum supported version and is not gated behind
	// any allow_experimental_* setting, so there is no version to gate on and
	// RequiresExperimentalTSGrid is false.
	//
	// AutoSelect is true, for the reason FeatureJoinSpill gives: an unbounded
	// peak that aborts with MEMORY_LIMIT_EXCEEDED is an availability bug, not
	// an optimization opportunity, and the stamp is result-equivalent.
	// Stability is Stable -- unlike FeatureJoinSpill's 26.4-fresh setting,
	// this one has years of upstream history; what is new here is only
	// cerberus's decision to stamp it.
	//
	// The PLAN-SHAPE GATE is not optional and is not conservatism for its own
	// sake: forcing two-level costs a fixed ~18 MiB (the 256 sub-tables' own
	// allocation) on an aggregation whose per-group state is scalar. Measured
	// on the same server, `sum by (event) (rate(counter[5m]))` over 225 series
	// went 6.69 -> 25.83 MiB and the bare `sum by (event) (counter)` 6.34 ->
	// 23.88 MiB -- a 3.8-3.9x REGRESSION for no gain, which is why this is
	// never stamped globally. See internal/engine's
	// applyExpHistogramTwoLevelBound for the predicate and for the shapes
	// deliberately left outside it.
	FeatureExpHistogramTwoLevel = "exp_histogram_two_level"

	// FeatureHistogramAdaptiveAggregatorOff stamps
	// enable_adaptive_aggregator=0 on a plan whose sample reductions are all
	// per-series windows (range windows, the ts_grid carriers, a scalar
	// selector's lookback and exponential-histogram counter windows) or sit
	// above one, so the window
	// aggregates in per-thread hash tables instead of in the adaptive
	// aggregator 26.8 turns on by default (ClickHouse#111459).
	//
	// The adaptive aggregator freezes each thread's local table once it holds
	// adaptive_aggregator_freeze_threshold keys or
	// adaptive_aggregator_freeze_threshold_bytes of state, and routes every
	// row of a later key into a per-bucket backlog, its serialized key
	// included, that the bucket-parallel merge aggregates. A window reads many
	// samples per series and its key is the series' label map, so the
	// backlogs grow with the samples, not with the series. ClickHouse skips
	// this path for a statement whose group count it remembers, which a
	// statement over a new window never has. Measured on ClickHouse 26.8.36.3
	// over the perf-nightly sample, statements not run before:
	// `histogram_quantile(0.95, sum by (http_route, le) (rate(<classic>[5m])))`
	// peaks at 541 MiB unstamped (755 MiB staged) and 210 MiB stamped, on
	// three quarters of the CPU.
	//
	// A LogQL plan gets adaptive_aggregator_freeze_threshold_bytes=0 instead
	// (#5062). A log line's extracted labels often name a series of its own,
	// which per-thread tables hold several copies of, so the aggregator stays
	// on; without the byte limit, a window of few series and many samples no
	// longer freezes on the size of its samples.
	//
	// A PromQL or TraceQL range query whose windows feed a vector match on
	// some labels or an aggregate over an aggregate gets neither setting
	// (#5196): its groups, one per step, can far outnumber the windows'
	// series, and per-thread tables hold several copies of them. Neither does
	// a range query over latest samples alone, whose windows key on the
	// metric name read as a LowCardinality, a key the adaptive aggregator does
	// not take.
	//
	// It is RESULT-EQUIVALENT: the adaptive aggregator is an execution
	// strategy, and either path emits the same groups with the same states.
	//
	// MinVersion is 26.8, the first release carrying both settings; an older
	// server rejects the names. AutoSelect is true for the reason
	// FeatureExpHistogramTwoLevel gives: a peak that grows on a server upgrade
	// is an availability regression, and the stamp is result-equivalent.
	// Stability is Stable: both settings are documented and 26.8 ships them
	// on by default, and the stamp only turns one of them off.
	//
	// The plan-shape gate covers the whole statement because the setting
	// applies to every subquery, and on some instant histogram reductions the
	// adaptive aggregator is the cheaper path. A statement that pairs a window
	// with such a reduction gets no stamp. See internal/engine's
	// applyHistogramAdaptiveAggregatorOff for the predicate, the shapes left
	// outside it and their measurements.
	FeatureHistogramAdaptiveAggregatorOff = "histogram_adaptive_aggregator_off"

	// FeatureClassicBucketLayoutTwoLevel stamps
	// group_by_two_level_threshold_bytes at 8 MiB (internal/engine's
	// classicBucketLayoutTwoLevelThresholdBytes) on a plan carrying the
	// classic-bucket stale-marker layout: the per-series aggregate that takes
	// a `_bucket` selection's union of bounds and carries the series' rows
	// through itself as one groupArray of tuples, which the stages above
	// expand again and fan out into one sample per bucket.
	//
	// Single-level, the aggregate hands its whole merged result up as one
	// block, and one thread expands and fans out every series. Two-level, it
	// emits its result in buckets spread over the streams. A small aggregate
	// stays under the threshold and single-level, where converting would
	// cost more than it saves (#4532). Statement replays on 26.3.17.56, median
	// of 9, main's statement unstamped -> stamped at 1 byte, which 8 MiB
	// matches on this seed (v1.24.0 in brackets): instant `<bucket>{method="POST"}` 369 -> 307 ms
	// (364) and 68 -> 27 MiB (63); range, same selector, 2486 -> 1460 ms
	// (2260) and 844 -> 273 MiB (780); instant `sum by (le) (<bucket>)` 961 ->
	// 449 ms (525) and 280 -> 54 MiB (286); instant `count(<bucket>)` 938 ->
	// 437 ms (577) and 280 -> 51 MiB (283).
	//
	// It is RESULT-EQUIVALENT: two-level aggregation is an execution
	// strategy, and the rows it emits are the rows the single-level table
	// would have emitted.
	//
	// MinVersion is AlwaysAvailable, for the reason
	// FeatureExpHistogramTwoLevel gives. AutoRange is
	// classicBucketLayoutTwoLevelAutoRange: auto picks the feature on the
	// release lines where it was measured faster, and an explicit listing
	// enables it on any server. Stability is Stable. See internal/engine's
	// applyClassicBucketLayoutTwoLevelBound for the plan-shape gate.
	FeatureClassicBucketLayoutTwoLevel = "classic_bucket_layout_two_level"

	// FeatureQueryLogUnion points the query-actuals reconciler (internal/engine's
	// QueryLogActualsReconciler, active only with
	// CERBERUS_QUERY_ACTUALS_ENABLED=true) at system.all_query_log instead of
	// the local system.query_log. That table exists only when the operator
	// configured the server's <create_union_system_log_tables> section
	// (ClickHouse 26.8+): with <merge_rotated_tables> it also covers the
	// query_log_N tables a schema change rotates the log into, and with
	// <cluster> it also covers every replica of that cluster, reached with the
	// cluster's own interserver credentials. cerberus's user needs SELECT on
	// system.all_query_log and nothing cluster-wide.
	//
	// Gated on a probe (chclient.ProbeQueryLogUnionCapability runs the
	// reconciler's own record-selection query against the table), never on the
	// version: a 26.8 server without the section has no such table, and a
	// server with it may still deny the SELECT. Opt-in only — the operator
	// provisions the server side — and never fatal when blocked, because the
	// local log is a complete fallback for every row it can see.
	FeatureQueryLogUnion = "query_log_union"

	// FeatureXCerbHistogramQuantile lets cerberus call
	// xCerbHistogramQuantile, Prometheus's BucketQuantile compiled to a
	// ClickHouse WebAssembly UDF (rust/, internal/xcerb), for the classic
	// histogram quantiles whose level is a constant
	// (promql.KernelQuantileRankWalkLowerer). A statement the kernel does not
	// answer runs again as the generated SQL.
	//
	// Gated on a probe (chclient.KernelCanary) that finds the function by its
	// versioned name, checks the hash of the module it runs, and compares its
	// answers to known inputs bit for bit. Opt-in only: the operator turns on
	// an experimental server setting and installs the module on every
	// replica. Never fatal when blocked, on the version floor included,
	// because the generated SQL answers everything the kernel does.
	FeatureXCerbHistogramQuantile = "xcerb_histogram_quantile"

	// FeatureMoveToPrewhere leaves the PREWHERE/WHERE split of a filtered
	// table scan to ClickHouse's own optimize_move_to_prewhere: the emitter
	// writes every conjunct into WHERE and no PREWHERE clause
	// (chsql.SchemaStrategies.PrewhereByServer). An explicit PREWHERE turns
	// the server's move off, and on the release lines this feature covers
	// the server's split reads less and peaks lower than the emitter's own
	// partition, which keeps the time bounds and label matchers a query's
	// outer layers push down in WHERE. Below 24.11 neither split wins
	// everywhere, and from 26.2 the server orders a label matcher's map read
	// ahead of the metric-name filter, which multiplies a rate query's peak
	// memory, so auto keeps the emitter's partition on both sides
	// (Feature.AutoRange). Every server runs the WHERE-only statement, so an
	// explicit listing enables it anywhere. Result-equivalent.
	FeatureMoveToPrewhere = "move_to_prewhere"

	// FeatureCanonicalMapTypeCast casts every canonical series key — the
	// mapSort-ordered label Map a GROUP BY, ORDER BY, PARTITION BY or match
	// key binds to — back to the type ClickHouse parses from its operand's
	// type name, and every mapConcat, mapApply or mapFilter result back to the
	// type parsed from its own (chsql.SchemaStrategies.CanonicalMapTypeCast),
	// wherever the value can reach an operator that spills: a Map only
	// Filters, Limits and Projects carry to the result renders bare.
	// Below 25.1 those functions return a Map whose inner Tuple is unnamed, a
	// type unequal to the one an aggregation or sort that spills reads its
	// blocks back as, so without the cast a spilled GROUP BY over such a Map
	// fails with TYPE_MISMATCH; from 25.1 they return the parsed type and the
	// cast is the identity, so auto picks it only below 25.1
	// (Feature.AutoRange). Result-equivalent on every server.
	FeatureCanonicalMapTypeCast = "canonical_map_type_cast"

	// FeatureSearchDrainScalarTraces drains a bounded search's chosen traces
	// (chplan.SearchTraceLimit) from its Filter(Scan) input by binding them
	// once as a scalar, WITH (SELECT groupArray(TraceId) FROM (<top-N>)) AS
	// <alias>, and testing TraceId IN (SELECT arrayJoin(<alias>)) AND
	// indexHint(has(<alias>, TraceId)) in that statement's PREWHERE after the
	// span filter, instead of appending TraceId GLOBAL IN (<top-N>) there
	// (chsql.SchemaStrategies.SearchDrainScalarTraces). The IN tests each row
	// against a set built once from the scalar; has() over the constant ids,
	// inside indexHint, is read only by the index analysis. On 26.2 and 26.3
	// the server does not skip granules by the TraceId skip index for a
	// PREWHERE set, and does for a constant, so there the scalar reads fewer
	// bytes. Elsewhere it reads what the set reads, so auto picks the feature
	// on 26.2 and 26.3 only (searchDrainScalarAutoRange, Feature.AutoRange). A search FeatureSearchDrainTraceBounds drains is
	// drained that way instead. Every server runs both statements, so an
	// explicit listing enables it anywhere. Result-equivalent.
	FeatureSearchDrainScalarTraces = "search_drain_scalar_traces"

	// FeatureSearchDrainTraceBounds drains a bounded search whose ranking
	// reads the drain's own input (a chplan.SearchTraceLimit with no Rank:
	// every search with a by() or coalesce() stage) from its Filter(Scan)
	// input by binding the chosen traces and the earliest and latest
	// Timestamp of their matching rows once as a scalar, WITH (SELECT
	// (groupArray(TraceId), min(start), max(end)) FROM (<top-N, with each
	// trace's min(Timestamp) as start and max(Timestamp) as end>)) AS <alias>,
	// and appending Timestamp >= <alias>.2 AND Timestamp <= <alias>.3 AND
	// TraceId IN (SELECT arrayJoin(<alias>.1)) AND indexHint(has(<alias>.1,
	// TraceId)) to that statement's PREWHERE after the span filter
	// (chsql.SchemaStrategies.SearchDrainTraceBounds). Every row of a
	// chosen trace the ranking read lies between those timestamps, and the
	// ranking picks the traces that start last, so the bounds drop the rows
	// of the traces that started earlier, and of those after the chosen ones
	// end, before the trace id is read. It reads fewer bytes than either the
	// GLOBAL IN set or the scalar ids alone on every line measured, 24.8 to
	// 26.8, but the latest timestamp adds an aggregate to every ranked
	// trace, which raises the ranking's peak memory. Auto picks it on 26.2
	// and 26.3 only, the lines on which the GLOBAL IN set reads more bytes
	// than v1.24.0's drain (searchDrainScalarAutoRange, Feature.AutoRange);
	// elsewhere a bounded search keeps the GLOBAL IN set drain. Every server
	// runs the statement, so an explicit listing enables it anywhere.
	// Result-equivalent.
	FeatureSearchDrainTraceBounds = "search_drain_trace_bounds"

	// FeatureMergePlanFilters stamps query_plan_merge_filters=1 on a plan
	// whose LogQL per-row stage (chplan.Project.OneScopeRows) leaves a filter
	// on a value it computes above the scan's scope, such as the unwrap
	// source, in a SELECT above the one that reads the table. The server
	// pushes such a filter down into the table's PREWHERE only when it may
	// merge it with the filters below it, so that the table's other columns
	// are read only for the rows it keeps. A plan whose filters read only
	// values the scan's scope computes, or the level in a stage that
	// computes nothing else, or that has no filter above the scan's scope,
	// gets no stamp: on 24.8 the setting spares such a plan about a thousandth of its
	// bytes at most and can triple its peak memory
	// (https://github.com/tsouza/cerberus/issues/4469). ClickHouse 24.7 adds
	// the setting off, and 24.11 turns it on by default, so auto picks the
	// feature from 24.7 up to 24.11 (Feature.AutoRange), where it brings the
	// server to the plan every later release runs for the plans it stamps.
	// Result-equivalent. Refusing servers below the minimum supported
	// version (26.3) deletes this feature (https://github.com/tsouza/cerberus/issues/4451).
	FeatureMergePlanFilters = "merge_plan_filters"

	// FeatureVectorJoinAnalyzerRewritesOff stamps optimize_and_compare_chain=0
	// and optimize_extract_common_expressions=0 on a plan carrying a
	// vector-vector join (a PromQL or LogQL binary operator between two
	// vectors), so the analyzer skips its AND-chain comparison rewrite and its
	// extraction of an expression common to every disjunct of an OR.
	//
	// Both rewrites key the operands they inspect by query-tree hash, and the
	// hash of a column a join reads from a subquery covers that subquery's
	// whole tree. The join's ON clause and the WHERE above it compare the two
	// operand subqueries' columns, and the duplicate-series guard's ON clause
	// is a disjunction, so on a small vector match that hashing is up to a
	// fifth of the statement's ClickHouse CPU
	// (https://github.com/tsouza/cerberus/issues/4925). Neither rewrite has
	// anything to add there. The AND-chain rewrite derives a comparison only
	// from a column compared both with another column and with a constant
	// in one AND (a < b AND b < 5 adds a < 5): the join's ON clause compares
	// the two sides' columns only with each other, its WHERE compares the
	// guard's throwIf results and the operands' values, and each operand's
	// own filters compare its columns only with constants. The extraction
	// finds nothing common to the guarded ON clause's two disjuncts but the
	// step's timestamp equality, which the hash join matches either way.
	//
	// It is RESULT-EQUIVALENT: the AND-chain rewrite only adds comparisons an
	// AND already implies, and the extraction only factors a disjunction into
	// an equivalent conjunction.
	//
	// MinVersion is 25.2, the first release carrying optimize_and_compare_chain
	// (optimize_extract_common_expressions arrives in 24.12); an older server
	// rejects the names. AutoSelect is true: the stamp only turns off two
	// analyzer rewrites on the plans they cost CPU on.
	FeatureVectorJoinAnalyzerRewritesOff = "vector_join_analyzer_rewrites_off"
)

// searchDrainScalarAutoRange is the release lines on which a bounded
// search's drain reads fewer bytes testing its chosen traces as a scalar in
// the scan's PREWHERE than as a GLOBAL IN set there, and on which auto drains
// a bounded search through a scalar (FeatureSearchDrainScalarTraces,
// FeatureSearchDrainTraceBounds).
var searchDrainScalarAutoRange = VersionRange{From: Version{Major: 26, Minor: 2}, Until: Version{Major: 26, Minor: 4}}

// classicBucketLayoutTwoLevelAutoRange is the release lines on which auto
// aggregates a classic-bucket selection's stale-marker layout two-level
// (FeatureClassicBucketLayoutTwoLevel). Statement replays on 26.3.17.56
// measured the instant selection, the instant `sum by (le)` and `count` over
// it, and the range selection faster and smaller stamped (#4519). On 26.4 to
// 26.7 the replays measured the instant `sum by (le)` alone, faster and
// smaller stamped on each line (26.4.5.143: 1225 -> 725 ms, 280 -> 50 MiB).
// Served on 26.4 to 26.7 over 3000 series, the 8 MiB stamp cut all three
// instant shapes' peak five- to six-fold on every line, while their
// ClickHouse time moved from 32% faster to 51% slower with no consistent
// direction (5 alternated runs, host load 8-12; #4532). 26.8.36.3 measured
// the instant selection 264 -> 317 ms slower stamped, so the range ends
// there. Below 26.3, #4398 measured the unstamped layout no slower on 24.8.
var classicBucketLayoutTwoLevelAutoRange = VersionRange{From: Version{Major: 26, Minor: 3}, Until: Version{Major: 26, Minor: 8}}

// AlwaysAvailable is the zero version floor for a feature that depends on no
// server-version gate at all (a purely client-side optimization such as
// columnar_result_decode). Version{} is the additive identity of AtLeast:
// every probed server version satisfies AtLeast(AlwaysAvailable), so listing
// such a feature explicitly never trips the "needs ClickHouse >=X" fail-fast,
// in either enforcing or permissive mode. It is named rather than written as a
// bare Version{} literal so the registry entry reads as an intentional "no
// version requirement" rather than a forgotten / zero-valued field.
var AlwaysAvailable = Version{Major: 0, Minor: 0}

// Stability classifies a registry feature's MATURITY (operator-facing docs /
// support expectations) — it is deliberately DECOUPLED from auto-eligibility,
// which lives on the separate Feature.AutoSelect axis. A feature can be
// Experimental in maturity yet auto-selected by version (the native
// timeSeries*ToGrid aggregates: validated result-correct + flat-memory, so auto
// picks them on capable servers while their docs stay honestly "experimental").
type Stability int

const (
	// Stable features are mature and documented as production-ready.
	Stable Stability = iota
	// Experimental features are honestly young in maturity. This says nothing
	// about whether auto picks them — that is Feature.AutoSelect.
	Experimental
)

// Feature is one registry entry: a stable id, the minimum major.minor server
// version that supports it, its stability class, an auto-eligibility flag, and a
// one-line operator-facing description.
//
// AutoSelect is the auto-eligibility axis, kept distinct from Stability
// (maturity): under the default `auto` selection a feature is enabled iff
// AutoSelect is true AND the probed server satisfies MinVersion. This lets an
// Experimental-maturity feature still be auto-enabled by version (the native
// timeSeries*ToGrid aggregates), while a feature that is a deliberate perf
// TRADEOFF rather than a version-gated win (columnar_result_decode) stays
// AutoSelect=false and is reachable only by explicit listing.
//
// Note: the per-feature ClickHouse allow_experimental_* setting NAME is NOT a
// registry field. Stamping that setting lives in the engine plan path: the
// engine inspects the post-optimize plan (planHasTSGridNative) and co-stamps
// allow_experimental_time_series_aggregate_functions=1 via
// chclient.WithTSGridSetting on exactly the queries that use the native node,
// rather than on every query merely because the feature is enabled. Carrying a
// setting name on the registry entry as well would be a dead second source of
// truth, so it is intentionally absent here.
//
// RequiresExperimentalTSGrid DOES record, data-driven rather than by hardcoded
// id, WHICH features need that experimental setting stamped — the eight native
// timeSeries*ToGrid aggregates. The resolver reads this flag to gate those
// features on the boot capability verdict (Config.Capability): a feature with
// RequiresExperimentalTSGrid is enabled only when the server both meets its
// version floor AND permits the experimental setting. Features that touch no
// experimental setting (aggregation_in_order, condition_cache,
// columnar_result_decode) leave it false and are never capability-gated.
//
// RequiresResultCacheCapability is the SAME kind of second axis for the
// result_cache feature, but gated on a DIFFERENT boot probe
// (ProbeResultCacheCapability, verifying use_query_cache/query_cache_ttl
// rather than the ts-grid experimental setting) and a DIFFERENT
// Config.ResultCacheCapability field — the two axes are independent
// verdicts about independent settings, so a server can permit one and
// forbid the other.
type Feature struct {
	ID         string
	MinVersion Version
	Stability  Stability
	AutoSelect bool
	// RequiresExperimentalTSGrid marks a feature whose native node makes the
	// engine stamp allow_experimental_time_series_aggregate_functions=1. Such a
	// feature is additionally gated on the boot capability verdict: a server that
	// forbids the setting (constrained profile / readonly user) drops it to the
	// fan-out path even when the version floor is met.
	RequiresExperimentalTSGrid bool
	// RequiresResultCacheCapability marks a feature (only result_cache today)
	// whose settings the engine stamps must be verified against the boot
	// query-result-cache capability probe rather than assumed available just
	// because the version floor is met — see the type doc above.
	RequiresResultCacheCapability bool
	// RequiresQueryLogUnionCapability marks a feature (only query_log_union)
	// gated on the query-log union probe. A block on this axis is never
	// fatal, even for an explicit request under enforcing: the feature
	// changes where an advisory observability source reads, the local
	// system.query_log is its complete fallback, and a union table the
	// server may drop and re-create at any time makes a definitive
	// "forbidden" verdict meaningless at boot.
	RequiresQueryLogUnionCapability bool
	// RequiresNativeKernel marks a feature that calls a native kernel, a
	// WebAssembly UDF of internal/xcerb. It is gated on the kernel's own
	// verdict (Config.NativeKernels, keyed by the feature's ID), so a server
	// that registers one kernel and not another runs the one it has. A block
	// is never fatal, whatever caused it: the generated SQL is a complete
	// fallback, and a server without the kernel answers through it.
	RequiresNativeKernel bool
	// SettingOnly marks a feature whose whole effect is a per-query ClickHouse
	// setting stamped at dispatch through engine.SettingsRules: it changes no
	// emitted SQL. A lane that executes emitted SQL text without the dispatch
	// settings (the strict-scan differential) cannot exercise such a feature,
	// so its server-floor ratchet leaves the feature's MinVersion out. False
	// is the conservative value: an unmarked feature is treated as one that
	// emits SQL. test/regression holds a marked feature to it by requiring
	// its Feature* constant to be read nowhere but choptwire.SettingsRules.
	SettingOnly bool
	// UnsafeBuilds lists the ClickHouse builds on which the feature is known to
	// return WRONG RESULTS, or to crash the server, even though the version
	// floor is met — an upstream defect whose fix landed on each maintained release line at its own patch
	// release. A server inside any range has the feature withheld from the
	// resolved set (auto skips it with a WARN; an explicit request is refused
	// under enforcing) and reported by KnownUnsafe, so a consumer whose
	// server-side default would engage the same mechanism can switch it off
	// explicitly instead of merely not asking for it.
	UnsafeBuilds []BuildRange
	// AutoRange narrows auto-selection to the servers it contains, for a
	// feature every supported server runs correctly but only some run
	// faster: auto picks the feature only inside the range, and an explicit
	// listing enables it on any server meeting MinVersion. The zero value
	// contains every server.
	AutoRange VersionRange
	Doc       string
}

// VersionRange is a half-open span [From, Until) of release lines. A zero
// From sets no floor and a zero Until no ceiling.
type VersionRange struct {
	From  Version
	Until Version
}

// Contains reports whether v falls inside the range.
func (r VersionRange) Contains(v Version) bool {
	return v.AtLeast(r.From) && (r.Until == (Version{}) || v.Less(r.Until))
}

// String renders the range for the generated docs and boot logs:
// ">=24.11, <26.2", or just the bound it sets.
func (r VersionRange) String() string {
	from, until := "", ""
	if r.From != (Version{}) {
		from = ">=" + r.From.String()
	}
	if r.Until != (Version{}) {
		until = "<" + r.Until.String()
	}
	if from != "" && until != "" {
		return from + ", " + until
	}
	return from + until
}

// BuildRange is a half-open span [From, Until) of ClickHouse builds carrying
// one known defect, with the upstream reference that documents it. Until is
// the first RELEASED build of that line verified to carry the fix — a
// published clickhouse/clickhouse-server tag the reproduction came back clean
// on — or the first build of the next release line when the line never
// received a backport.
type BuildRange struct {
	From   Version
	Until  Version
	Defect string
}

// Contains reports whether v falls inside the range. A Vendor build's patch
// and build numbers are not upstream's, so it is judged by its release line
// alone: it is inside the range whenever its line overlaps the range's lines.
func (r BuildRange) Contains(v Version) bool {
	if v.Vendor {
		line := v.line()
		if !line.AtLeast(r.From.line()) {
			return false
		}
		if r.Until.Patch == 0 && r.Until.Build == 0 {
			return !line.AtLeast(r.Until.line())
		}
		return !r.Until.line().Less(line)
	}
	return v.AtLeast(r.From) && !v.AtLeast(r.Until)
}

// unsafeRanges returns every UnsafeBuilds range containing server.
func (f Feature) unsafeRanges(server Version) []BuildRange {
	return rangesContaining(f.UnsafeBuilds, server)
}

// rangesContaining returns every range of ranges containing server.
func rangesContaining(ranges []BuildRange, server Version) []BuildRange {
	var out []BuildRange
	for _, r := range ranges {
		if r.Contains(server) {
			out = append(out, r)
		}
	}
	return out
}

// KnownUnsafe reports whether server falls inside one of feature id's
// UnsafeBuilds ranges. It is independent of any selection: a defect in the
// server build exists whether or not the operator asked for the feature.
func KnownUnsafe(id string, server Version) bool {
	f, ok := featureByID(id)
	return ok && len(f.unsafeRanges(server)) > 0
}

// AnalyzerMandatorySince is the first ClickHouse release line whose query
// analyzer a query cannot disable: 26.9 refuses enable_analyzer=0 with
// SETTING_CONSTRAINT_VIOLATION (code 452), and later lines accept the setting
// but ignore it.
var AnalyzerMandatorySince = Version{Major: 26, Minor: 9}

// AnalyzerMandatory reports whether server runs every query under the query
// analyzer, so a query must not ask for enable_analyzer=0. Like KnownUnsafe it
// is independent of any selection: it is a property of the build.
func AnalyzerMandatory(server Version) bool {
	return server.AtLeast(AnalyzerMandatorySince)
}

// NativeHistogramAnalyzerFasterSince is the first ClickHouse release line
// from which every build is taken to run native-histogram plans faster under
// the query analyzer than under the legacy one, so the enable_analyzer=0
// stamp the engine puts on those plans no longer pays off there. It sits below
// AnalyzerMandatorySince: 26.8 still accepts enable_analyzer=0, it only runs
// slower under it. Below it, nativeHistogramAnalyzerFasterFrom names the
// builds measured faster too. The measurements are in
// docs/performance.background.md, "Why the native-histogram legacy-analyzer
// stamp follows the server build".
var NativeHistogramAnalyzerFasterSince = Version{Major: 26, Minor: 8}

// nativeHistogramAnalyzerFasterFrom holds, for a release line below
// NativeHistogramAnalyzerFasterSince, the first build measured faster under
// the analyzer, on which no measured native-histogram shape runs faster under
// the legacy one beyond run-to-run noise; the line's later builds are taken
// to keep that. An earlier build of a listed line,
// and every build of a line not listed, keeps the stamp: early builds of
// one line run the same plans many times faster under the legacy analyzer.
var nativeHistogramAnalyzerFasterFrom = []Version{
	{Major: 26, Minor: 3, Patch: 17, Build: 56},
	{Major: 26, Minor: 4, Patch: 5, Build: 143},
	{Major: 26, Minor: 5, Patch: 7, Build: 64},
	{Major: 26, Minor: 6, Patch: 8, Build: 7},
	{Major: 26, Minor: 7, Patch: 38, Build: 18},
}

// NativeHistogramAnalyzerFaster reports whether server runs native-histogram
// plans faster under the query analyzer than under the legacy one. Like
// AnalyzerMandatory it is a property of the build, independent of any
// selection. A Vendor build's patch and build numbers are not upstream's, so
// below NativeHistogramAnalyzerFasterSince it keeps the stamp.
func NativeHistogramAnalyzerFaster(server Version) bool {
	if server.AtLeast(NativeHistogramAnalyzerFasterSince) {
		return true
	}
	if server.Vendor {
		return false
	}
	for _, from := range nativeHistogramAnalyzerFasterFrom {
		if server.line() == from.line() && server.AtLeast(from) {
			return true
		}
	}
	return false
}

// conditionCacheUnsafeBuilds are the ClickHouse builds on which the query
// condition cache silently drops rows from a later read. Both defects write a
// "no granule matches" verdict under a predicate's cache key when something
// OTHER than that predicate emptied the granule, and every later query with the
// same predicate — from any user — skips those granules:
//
//   - ClickHouse#105686 (issue #104781): with use_skip_indexes_on_data_read (the
//     default since 26.1) a skip index that dropped whole marks before PREWHERE
//     had its verdict attributed to the PREWHERE predicate. Cerberus's own
//     shapes trigger it: a TraceQL `{ resource.service.name = "x" && duration >
//     100ms }` (PREWHERE Duration > ? WHERE ResourceAttributes[?] = ?, bloom
//     index on the map values) poisons the cache for the next
//     `{ duration > 100ms }`. Merged at 26.6.1.141 and backported to 26.5.2.12,
//     26.4.4.15 and 26.3.13.13; 26.1 and 26.2 never received the fix.
//   - ClickHouse#107145: a row policy (or on-the-fly mutation) that hid a
//     granule had its verdict attributed to the PREWHERE predicate, so a
//     restricted user's query poisons the cache for every other user — including
//     cerberus's, whether or not cerberus's own user carries a policy. Present
//     since the cache shipped in 25.3; merged at 26.6.1.1043 and backported to
//     26.5.6.46, 26.4.5.134 and 26.3.17.50, never to a 25.x line.
//
// Each Until is the first published clickhouse/clickhouse-server release of
// the line the cerberus-shaped reproduction came back clean on, which is
// after the upstream backport build above; no release sits between the two.
// The 26.6 ranges hold only pre-release builds: 26.6.1.1193, the line's first
// release, already carries both fixes. test/chserver's condition-cache test
// pins the last affected and first fixed release of the 26.3, 26.4 and 26.5
// lines for the defect whose boundary each one bounds, plus the 25.3 floor and
// 26.6.1.1193; the complete per-build survey is recorded in
// docs/clickhouse-optimizations.background.md.
var conditionCacheUnsafeBuilds = []BuildRange{
	{From: Version{Major: 26, Minor: 1}, Until: Version{Major: 26, Minor: 3, Patch: 13, Build: 31}, Defect: conditionCacheSkipIndexDefect},
	{From: Version{Major: 26, Minor: 4}, Until: Version{Major: 26, Minor: 4, Patch: 4, Build: 38}, Defect: conditionCacheSkipIndexDefect},
	{From: Version{Major: 26, Minor: 5}, Until: Version{Major: 26, Minor: 5, Patch: 2, Build: 39}, Defect: conditionCacheSkipIndexDefect},
	{From: Version{Major: 26, Minor: 6}, Until: Version{Major: 26, Minor: 6, Patch: 1, Build: 1193}, Defect: conditionCacheSkipIndexDefect},
	{From: Version{Major: 25, Minor: 3}, Until: Version{Major: 26, Minor: 3, Patch: 17, Build: 56}, Defect: conditionCacheRowPolicyDefect},
	{From: Version{Major: 26, Minor: 4}, Until: Version{Major: 26, Minor: 4, Patch: 5, Build: 143}, Defect: conditionCacheRowPolicyDefect},
	{From: Version{Major: 26, Minor: 5}, Until: Version{Major: 26, Minor: 5, Patch: 6, Build: 64}, Defect: conditionCacheRowPolicyDefect},
	{From: Version{Major: 26, Minor: 6}, Until: Version{Major: 26, Minor: 6, Patch: 1, Build: 1193}, Defect: conditionCacheRowPolicyDefect},
}

// NativeKernelMinVersion is the first release line whose maintained builds
// carry the fix for ClickHouse#112182 (nativeKernelUnsafeBuilds).
var NativeKernelMinVersion = Version{Major: 26, Minor: 6}

// nativeKernelUnsafeBuilds are the builds from NativeKernelMinVersion on that
// abort the whole server when a BUFFERED_V1 WebAssembly UDF answers an empty
// block. The fix was backported to 26.6.4 and 26.7.4 and to no older line.
var nativeKernelUnsafeBuilds = []BuildRange{
	{From: NativeKernelMinVersion, Until: Version{Major: 26, Minor: 6, Patch: 4}, Defect: nativeKernelEmptyBlockDefect},
	{From: Version{Major: 26, Minor: 7}, Until: Version{Major: 26, Minor: 7, Patch: 4}, Defect: nativeKernelEmptyBlockDefect},
}

// nativeKernelEmptyBlockDefect names ClickHouse#112182.
const nativeKernelEmptyBlockDefect = "ClickHouse#112182: an empty WebAssembly UDF result aborts the server"

const (
	// conditionCacheSkipIndexDefect names ClickHouse#105686.
	conditionCacheSkipIndexDefect = "ClickHouse#105686: skip-index-dropped marks attributed to the PREWHERE predicate"
	// conditionCacheRowPolicyDefect names ClickHouse#107145.
	conditionCacheRowPolicyDefect = "ClickHouse#107145: row-policy-hidden marks attributed to the PREWHERE predicate"
)

// registry is the seeded feature table. It is value data (no init-time
// mutation), so Registry can hand out a defensive copy and callers cannot
// mutate the canonical entries.
var registry = []Feature{
	{
		ID:         FeatureAggregationInOrder,
		MinVersion: Version{Major: 24, Minor: 8},
		Stability:  Stable,
		AutoSelect: true,
		Doc:        "stamp optimize_aggregation_in_order=1 when the Aggregate GROUP BY is a sort-key prefix (result-equivalent)",
	},
	{
		ID:           FeatureConditionCache,
		MinVersion:   Version{Major: 25, Minor: 3},
		Stability:    Stable,
		AutoSelect:   true,
		UnsafeBuilds: conditionCacheUnsafeBuilds,
		Doc:          "stamp use_query_condition_cache=1 on predicate-stable read paths (result-equivalent cache, server >= 25.3 outside the known wrong-result builds)",
	},
	{
		ID:                         FeatureTSGridRange,
		MinVersion:                 Version{Major: 25, Minor: 9},
		Stability:                  Experimental,
		AutoSelect:                 true,
		RequiresExperimentalTSGrid: true,
		Doc:                        "opt eligible rate(<counter>[<range>]) shapes onto native timeSeriesRateToGrid (experimental maturity, auto-enabled on server >= 25.9 — the left-open window fix)",
	},
	{
		ID:                         FeatureTSGridResample,
		MinVersion:                 Version{Major: 25, Minor: 9},
		Stability:                  Experimental,
		AutoSelect:                 true,
		RequiresExperimentalTSGrid: true,
		Doc:                        "opt the range-mode instant-vector staleness shape onto native timeSeriesResampleToGridWithStaleness (experimental maturity, auto-enabled on server >= 25.9 — the left-open window fix)",
	},
	{
		ID:         FeatureColumnarResultDecode,
		MinVersion: AlwaysAvailable,
		Stability:  Experimental,
		AutoSelect: false,
		Doc:        "decode the query_range matrix shape via ch-go columnar path (client-side, no version floor, opt-in only — never auto)",
	},
	{
		ID:                         FeatureTSGridChanges,
		MinVersion:                 Version{Major: 25, Minor: 9},
		Stability:                  Experimental,
		AutoSelect:                 false,
		RequiresExperimentalTSGrid: true,
		Doc:                        "opt eligible changes(<v>[<range>]) shapes onto native timeSeriesChangesToGrid (experimental maturity, server >= 25.9, opt-in only via CERBERUS_CH_OPTIMIZATIONS — the builtin diverges from reference Prometheus on NaN-adjacent windows, #1721)",
	},
	{
		ID:                         FeatureTSGridResets,
		MinVersion:                 Version{Major: 25, Minor: 9},
		Stability:                  Experimental,
		AutoSelect:                 true,
		RequiresExperimentalTSGrid: true,
		Doc:                        "opt eligible resets(<counter>[<range>]) shapes onto native timeSeriesResetsToGrid (experimental maturity, auto-enabled on server >= 25.9)",
	},
	{
		ID:                         FeatureTSGridDeriv,
		MinVersion:                 Version{Major: 25, Minor: 9},
		Stability:                  Experimental,
		AutoSelect:                 true,
		RequiresExperimentalTSGrid: true,
		Doc:                        "opt eligible deriv(<gauge>[<range>]) shapes onto native timeSeriesDerivToGrid (experimental maturity, auto-enabled on server >= 25.9)",
	},
	{
		ID:                         FeatureTSGridPredictLinear,
		MinVersion:                 Version{Major: 25, Minor: 9},
		Stability:                  Experimental,
		AutoSelect:                 true,
		RequiresExperimentalTSGrid: true,
		Doc:                        "opt eligible predict_linear(<gauge>[<range>], t) shapes (whole-second literal t) onto native timeSeriesPredictLinearToGrid (experimental maturity, auto-enabled on server >= 25.9)",
	},
	{
		ID:                         FeatureTSGridRecollapse,
		MinVersion:                 Version{Major: 25, Minor: 9},
		Stability:                  Experimental,
		AutoSelect:                 true,
		RequiresExperimentalTSGrid: true,
		Doc:                        "defer the label-shaping tower past an eligible native rate grid via the -State/-Merge combinator pair, so it runs once per raw series instead of once per row (narrows ts_grid_range; experimental maturity, auto-enabled on server >= 25.9)",
	},
	{
		ID:                         FeatureTSGridVectorAgg,
		MinVersion:                 Version{Major: 25, Minor: 9},
		Stability:                  Experimental,
		AutoSelect:                 false,
		RequiresExperimentalTSGrid: true,
		Doc:                        "fold an element-wise-correct sum/min/max/avg/count by/without into an eligible native rate grid via -ForEach, exploding only the aggregated per-output-series grid once (narrows ts_grid_range; experimental, server >= 25.9, opt-in — #2763)",
	},
	{
		ID:                         FeatureTSGridInstant,
		MinVersion:                 Version{Major: 26, Minor: 5},
		Stability:                  Experimental,
		AutoSelect:                 false,
		RequiresExperimentalTSGrid: true,
		Doc:                        "extend rate/changes/resets/deriv/predict_linear's native matrix strategy to the instant shape via a one-point grid (narrows ts_grid_range/changes/resets/deriv/predict_linear; server >= 26.5, #103223/#105319; opt-in)",
	},
	{
		ID:                         FeatureTSGridIncrease,
		MinVersion:                 Version{Major: 25, Minor: 9},
		Stability:                  Experimental,
		AutoSelect:                 true,
		RequiresExperimentalTSGrid: true,
		Doc:                        "opt eligible increase(<counter>[<range>]) shapes onto native timeSeriesRateToGrid multiplied back by the window seconds (experimental maturity, auto-enabled on server >= 25.9 — the left-open window fix)",
	},
	{
		ID:                         FeatureTSGridHistogram,
		MinVersion:                 Version{Major: 25, Minor: 9},
		Stability:                  Experimental,
		AutoSelect:                 true,
		RequiresExperimentalTSGrid: true,
		Doc:                        "opt the classic-histogram rate() window fold behind histogram_quantile onto a native timeSeriesRateToGrid ladder over the unnested le rungs (experimental maturity, auto-enabled on server >= 25.9 — floor inherited from the timeSeries*ToGrid family)",
	},
	{
		ID:         FeatureQuantilePromHistogram,
		MinVersion: Version{Major: 25, Minor: 10},
		Stability:  Experimental,
		AutoSelect: false,
		Doc: "opt the classic histogram_quantile rank walk onto the native quantilePrometheusHistogram(phi)(le, cum) aggregate over a BOUNDED ARRAY JOIN " +
			"window (server >= 25.10, opt-in only via CERBERUS_CH_OPTIMIZATIONS — issue #2790's PR 2 rewrote the emission to ARRAY JOIN at most 3 rungs " +
			"per row instead of the whole bucket ladder, a real-CH-measured ~1.5x-2x memory cut versus the original emission at every cardinality point " +
			"tested; the conservative (1.5x) end of that range governs the safe recommendation — operators should keep a single histogram_quantile() " +
			"call under ~22,500 series when opting in (1.5x PR 1's original ~15,000-series ceiling), with up to ~30,000 achievable in the best-measured " +
			"case at the range's optimistic (2x) end — see #2790)",
	},
	{
		ID:                         FeatureTSGridDelta,
		MinVersion:                 Version{Major: 25, Minor: 9},
		Stability:                  Experimental,
		AutoSelect:                 true,
		RequiresExperimentalTSGrid: true,
		Doc:                        "opt eligible delta(<gauge>[<range>]) shapes onto native timeSeriesDeltaToGrid (experimental maturity, auto-enabled on server >= 25.9 — the left-open window fix; a chDB differential sweep proved no counter-reset correction, matching PromQL)",
	},
	{
		ID:                         FeatureTSGridIrate,
		MinVersion:                 Version{Major: 25, Minor: 9},
		Stability:                  Experimental,
		AutoSelect:                 true,
		RequiresExperimentalTSGrid: true,
		Doc:                        "opt eligible irate(<counter>[<range>]) shapes onto native timeSeriesInstantRateToGrid (experimental maturity, auto-enabled on server >= 25.9 — the left-open window fix; a chDB sweep proved trailing-pair counter-reset correction, matching PromQL)",
	},
	{
		ID:                         FeatureTSGridIdelta,
		MinVersion:                 Version{Major: 25, Minor: 9},
		Stability:                  Experimental,
		AutoSelect:                 true,
		RequiresExperimentalTSGrid: true,
		Doc:                        "opt eligible idelta(<gauge>[<range>]) shapes onto native timeSeriesInstantDeltaToGrid (experimental maturity, auto-enabled on server >= 25.9 — the left-open window fix; a chDB differential sweep proved no counter-reset correction, matching PromQL)",
	},
	{
		ID:         FeatureLagInFrameAdjacency,
		MinVersion: AlwaysAvailable,
		Stability:  Experimental,
		AutoSelect: true,
		Doc:        "opt eligible query_range changes/resets/irate/idelta shapes onto a lagInFrame/leadInFrame annotation pass with fixed-size accumulators, retiring the array-fold fan-out (client-side, no version floor, auto-enabled, bit-identical to the fan-out)",
	},
	{
		ID:         FeatureFixedAccumulatorExtrapolated,
		MinVersion: AlwaysAvailable,
		Stability:  Experimental,
		AutoSelect: false,
		Doc: "opt eligible query_range rate/increase/delta shapes onto per-(series, anchor) fixed-size aggregates (count/min/max/argMin/argMax/sumIf), retiring the array-fold fan-out " +
			"(no version floor, opt-in only via CERBERUS_CH_OPTIMIZATIONS — a real-CH 26.6.4.55 optcorpus A/B measured half the source rows/~20% fewer bytes at roughly neutral " +
			"wall-clock but ~1.8-2x the incumbent array-fold's peak memory, so auto never picks it; see #2894)",
	},
	{
		ID:         FeatureSortedSlabOverTime,
		MinVersion: AlwaysAvailable,
		Stability:  Experimental,
		AutoSelect: false,
		Doc: "opt eligible query_range sum/avg/first/stddev/stdvar/mad_over_time shapes onto a per-series sorted-slab groupArray sliced per anchor, retiring the arrayJoin fan-out + per-(series, anchor) regroup " +
			"(no version floor, opt-in only via CERBERUS_CH_OPTIMIZATIONS — a real-CH 26.6.4.55 optcorpus A/B found its claimed O(samples)-per-series memory bound did not hold as shipped: " +
			"6-9x the incumbent's memory at typical anchor density, OOMing a 6GiB cap at 500 series/480 anchors where the array-fold held at 535MiB (#2894); follow-up #3046 fixed the root " +
			"cause with a mandatory max_block_size=1 companion setting, and every re-measured case now beats the array-fold on memory — but AutoSelect stays false pending a FRESH " +
			"optcorpus A/B against the fixed shape)",
	},
	{
		ID:                         FeatureTSGridGroupArray,
		MinVersion:                 Version{Major: 25, Minor: 9},
		Stability:                  Experimental,
		AutoSelect:                 false,
		RequiresExperimentalTSGrid: true,
		Doc:                        "swap groupArray+arraySort(+dedup) window assembly for native timeSeriesGroupArray at sites that already dedup (server >= 25.9, opt-in — on a NaN duplicate the native collapse elects another sample than the fan-out dedup, so auto never picks it)",
	},
	{
		ID:         FeatureMapBucketedSerialization,
		MinVersion: Version{Major: 26, Minor: 4},
		Stability:  Experimental,
		AutoSelect: false,
		Doc:        "stamp map_serialization_version='with_buckets' on new logs/traces tables only, never metrics (server >= 26.4, opt-in only via CERBERUS_CH_OPTIMIZATIONS — read side is transparent, but full-map reads get ~2x slower, so auto never picks it)",
	},
	{
		ID:                         FeatureTSGridLastOverTime,
		MinVersion:                 Version{Major: 26, Minor: 6},
		Stability:                  Experimental,
		AutoSelect:                 false,
		RequiresExperimentalTSGrid: true,
		Doc:                        "opt eligible last_over_time(<v>[<range>]) shapes onto the native timeSeriesResampleToGridWithStaleness aggregate (ts_grid_resample's), [range] as staleness (experimental, server >= 26.6 — PRs #106504/#106577, opt-in via CERBERUS_CH_OPTIMIZATIONS)",
	},
	{
		ID:                         FeatureDownsampleTier,
		MinVersion:                 Version{Major: 25, Minor: 9},
		Stability:                  Experimental,
		AutoSelect:                 false,
		RequiresExperimentalTSGrid: true,
		Doc:                        "route eligible irate()/idelta()/last_over_time() shapes onto the downsampled long-range tier (server >= 25.9, opt-in via CERBERUS_CH_OPTIMIZATIONS — new persisted state, provision + backfill first)",
	},
	{
		ID:         FeatureColumnStatistics,
		MinVersion: Version{Major: 26, Minor: 3},
		Stability:  Experimental,
		AutoSelect: false,
		Doc:        "curated ADD STATISTICS registry on metrics/logs/traces filter+join columns for PREWHERE/join-ordering (server >= 26.3, opt-in via CERBERUS_CH_OPTIMIZATIONS — unsupported on ClickHouse Cloud, tolerated; auto never picks it pending real-world calibration)",
	},
	{
		ID:         FeatureClassicBucketMergeSumMap,
		MinVersion: AlwaysAvailable,
		Stability:  Experimental,
		AutoSelect: false,
		Doc:        "opt the classic-histogram-quantile cross-series merge SUM fold onto a sumMap over per-row cumulative counts (no version floor, opt-in via CERBERUS_CH_OPTIMIZATIONS — real-CH remeasurement found it within ~1% of the fold's cost, not a win, auto stays off, #2923)",
	},
	{
		ID:         FeatureExpHistogramMergeSumMap,
		MinVersion: AlwaysAvailable,
		Stability:  Experimental,
		AutoSelect: false,
		Doc:        "opt the instant, single-group, SUM-fold exponential-histogram cross-series merge onto a two-pass sumMap-keyed reshape (no version floor, opt-in via CERBERUS_CH_OPTIMIZATIONS — regresses a single wide-layout series, #2757)",
	},
	{
		ID:         FeatureJoinSpill,
		MinVersion: Version{Major: 26, Minor: 4},
		Stability:  Experimental,
		AutoSelect: true,
		Doc:        "stamp max_bytes_before_external_join=cap/2 on join-bearing plans (server >= 26.4, auto-enabled) — mirrors the group_by/sort spill stamps; explicit, not the 26.5+ ratio default, silently ignored with no memory limit configured (cf. ClickHouse#76740)",
	},
	{
		ID:          FeatureDistinctSpill,
		MinVersion:  Version{Major: 26, Minor: 9},
		Stability:   Experimental,
		AutoSelect:  false,
		SettingOnly: true,
		Doc: "stamp max_bytes_before_external_distinct=cap/2 on every data-plane query (server >= 26.9, ClickHouse#116569, " +
			"opt-in via CERBERUS_CH_OPTIMIZATIONS until the quickstart reaches 26.9) — lets a high-cardinality DISTINCT " +
			"spill instead of aborting at the cap; inside a recursive CTE the step's DISTINCT spills but the step's output stays in memory",
	},
	{
		ID:         FeatureTraceIDProjection,
		MinVersion: Version{Major: 25, Minor: 5},
		Stability:  Experimental,
		AutoSelect: false,
		Doc:        "curated ADD PROJECTION proj_trace_id (TraceId, _part_offset) on otel_traces/otel_logs for exact-row trace lookups (server >= 25.5, opt-in via CERBERUS_CH_OPTIMIZATIONS — backfill/merge cost unmeasured at production volume pending real-world calibration)",
	},
	{
		ID:         FeatureLokiCatalogMV,
		MinVersion: Version{Major: 24, Minor: 10},
		Stability:  Experimental,
		AutoSelect: false,
		Doc:        "REFRESH EVERY 5 MINUTE materialized view for /detected_labels' selector-less requests (server >= 24.10, opt-in via CERBERUS_CH_OPTIMIZATIONS — refresh scan cost unmeasured at production volume pending real-world calibration)",
	},
	{
		ID:         FeatureTempoTagCatalogMV,
		MinVersion: Version{Major: 24, Minor: 10},
		Stability:  Experimental,
		AutoSelect: false,
		Doc:        "REFRESH EVERY 5 MINUTE materialized view for /search/tags and /search/tag/{name}/values' unfiltered resource+span lookups (server >= 24.10, opt-in via CERBERUS_CH_OPTIMIZATIONS — refresh scan cost unmeasured at production volume pending real-world calibration)",
	},
	{
		ID:         FeatureTraceIDBitmapFilter,
		MinVersion: Version{Major: 25, Minor: 11},
		Stability:  Experimental,
		AutoSelect: true,
		Doc:        "stamp min_table_rows_to_use_projection_index=0 on TraceId-keyed predicates/joins so the projection-index bitmap PREWHERE path (server >= 25.11) is reachable regardless of table size (result-equivalent, auto-enabled)",
	},
	{
		ID:         FeatureArgAndMaxFusion,
		MinVersion: Version{Major: 25, Minor: 11},
		Stability:  Experimental,
		AutoSelect: true,
		Doc:        "fuse RangeLWR.SampleTimestamp's and vector_join's non-derived instant-mode argMax(Value, TimeUnix) + max(TimeUnix) pair into one argAndMax(Value, TimeUnix) (server >= 25.11, auto-enabled — tie-invariant, proven-equivalent substitution)",
	},
	{
		ID:                            FeatureResultCache,
		MinVersion:                    Version{Major: 24, Minor: 8},
		Stability:                     Stable,
		AutoSelect:                    true,
		RequiresResultCacheCapability: true,
		Doc:                           "stamp use_query_cache=1 + query_cache_ttl on cerberus-eligible fully-closed read paths (result cache, boot-probed knob availability, server >= 24.8)",
	},
	{
		ID:         FeatureLazyMaterialization,
		MinVersion: Version{Major: 25, Minor: 11},
		Stability:  Experimental,
		AutoSelect: true,
		Doc: "stamp query_plan_optimize_lazy_materialization=1 + query_plan_max_limit_for_lazy_materialization=<request LIMIT> on any Limit(OrderBy(...)) plan shape — Tempo's search " +
			"paths and Loki's log-line limit pushdown (server >= 25.11, auto-enabled — result-equivalent, chDB-verified)",
	},
	{
		ID:         FeatureExplainEstimate,
		MinVersion: AlwaysAvailable,
		Stability:  Experimental,
		AutoSelect: false,
		Doc:        "advisory EXPLAIN ESTIMATE pre-flight for solver K clamping and per-rung admission priors (no version floor — available since 21.9 — opt-in via CERBERUS_CH_OPTIMIZATIONS; auto never picks it pending real-world calibration)",
	},
	{
		ID:         FeatureCardinalityProbe,
		MinVersion: AlwaysAvailable,
		Stability:  Experimental,
		AutoSelect: false,
		Doc: "advisory bounded count()/uniqUpTo(100)/uniqCombined64 cardinality pre-probe complementing " +
			"explain_estimate's marks-level estimate with real distinct-series fan-out, across five " +
			"GridCarrier kinds (no version floor; opt-in via CERBERUS_CH_OPTIMIZATIONS; auto never picks it " +
			"pending real-world calibration)",
	},
	{
		ID:         FeatureFullTextIndex,
		MinVersion: Version{Major: 26, Minor: 2},
		Stability:  Experimental,
		AutoSelect: false,
		Doc:        "swap idx_lower_body from tokenbf_v1 to TYPE text on CREATE, plus an additive idx_body_text on existing tables (server >= 26.2 — verified GA floor, opt-in via CERBERUS_CH_OPTIMIZATIONS — backfill/maintenance cost unmeasured at production volume)",
	},
	{
		ID:         FeatureTextIndexLineFilter,
		MinVersion: Version{Major: 26, Minor: 4},
		Stability:  Experimental,
		AutoSelect: false,
		Doc:        "prepend an ANDed per-token LIKE strict-superset prefilter ahead of the unchanged row predicate for non-negated LogQL line filters (server >= 26.4 — verified LIKE-via-text-index floor, opt-in via CERBERUS_CH_OPTIMIZATIONS, inert without full_text_index)",
	},
	{
		ID:         FeatureTraceIDExternalTable,
		MinVersion: AlwaysAvailable,
		Stability:  Experimental,
		AutoSelect: false,
		Doc:        "push the /api/search two-phase phase-A TraceId set as a native-protocol external table instead of a literal IN list above a byte threshold (no version floor, native-protocol, opt-in via CERBERUS_CH_OPTIMIZATIONS -- EXPLAIN-verified idx_trace_id parity, #2783)",
	},
	{
		ID:         FeatureTSGridTagGroups,
		MinVersion: Version{Major: 26, Minor: 2},
		Stability:  Experimental,
		AutoSelect: false,
		Doc:        "group the instant-mode duplicate-labelset guard's name-drop collapse on a UInt64 tag-group id (timeSeriesTagsToGroup), not the raw Attributes Map, rehydrating via timeSeriesGroupToTags in the projection (server >= 26.2, no experimental gate, opt-in -- #2750)",
	},
	{
		ID:         FeatureTSThrowDuplicateSeriesIf,
		MinVersion: Version{Major: 26, Minor: 2},
		Stability:  Experimental,
		AutoSelect: true,
		Doc:        "swap the duplicate-labelset guard's HAVING from throwIf(uniqExact(MetricName) > 1, <static message>) to timeSeriesThrowDuplicateSeriesIf, which names the actual colliding tags (server >= 26.2, no experimental gate, no measured downside -- #3038)",
	},
	{
		ID:         FeatureExpHistogramTwoLevel,
		MinVersion: AlwaysAvailable,
		Stability:  Stable,
		AutoSelect: true,
		Doc: "stamp group_by_two_level_threshold_bytes=1 on a windowed exponential-histogram plan so the aggregator " +
			"converts to its two-level table at once instead of feeding the array stages one whole-state block " +
			"(result-equivalent, no version floor, measured 157 -> 27 MiB at 21 anchors and 383 -> 53 MiB at 61 -- #3247)",
	},
	{
		ID:         FeatureHistogramAdaptiveAggregatorOff,
		MinVersion: Version{Major: 26, Minor: 8},
		Stability:  Stable,
		AutoSelect: true,
		Doc: "stamp enable_adaptive_aggregator=0 on a plan whose sample reductions are all per-series windows or sit " +
			"above one, so the samples aggregate per thread instead of through the adaptive aggregator's backlogs; a LogQL plan keeps " +
			"the aggregator and gets adaptive_aggregator_freeze_threshold_bytes=0 instead, and a plan that reduces its windows' output into many groups gets neither " +
			"(result-equivalent, server >= 26.8, measured 541 -> 210 MiB on the classic by-route quantile over rate() -- #4934)",
	},
	{
		ID:         FeatureClassicBucketLayoutTwoLevel,
		MinVersion: AlwaysAvailable,
		Stability:  Stable,
		AutoSelect: true,
		AutoRange:  classicBucketLayoutTwoLevelAutoRange,
		Doc: "stamp group_by_two_level_threshold_bytes=8388608 on a plan carrying a classic-bucket selection's " +
			"stale-marker layout, so once the per-series aggregate passes 8 MiB the stages fanning its rows out into " +
			"buckets read it in buckets across every stream instead of in one block (result-equivalent; auto picks it on server " +
			classicBucketLayoutTwoLevelAutoRange.String() + ", measured 961 -> 449 ms and 280 -> 54 MiB on the instant sum by (le) on 26.3 -- #4519)",
	},
	{
		ID:                              FeatureQueryLogUnion,
		MinVersion:                      AlwaysAvailable,
		Stability:                       Experimental,
		AutoSelect:                      false,
		RequiresQueryLogUnionCapability: true,
		Doc: "read query actuals from system.all_query_log (rotated query_log tables and cluster replicas) instead of the local system.query_log " +
			"(opt-in, probe-gated on the server's create_union_system_log_tables section and SELECT grant, falls back to the local log when blocked)",
	},
	{
		ID:                   FeatureXCerbHistogramQuantile,
		MinVersion:           NativeKernelMinVersion,
		Stability:            Experimental,
		AutoSelect:           false,
		RequiresNativeKernel: true,
		UnsafeBuilds:         nativeKernelUnsafeBuilds,
		Doc: "answer a classic histogram_quantile with the xCerbHistogramQuantile WebAssembly UDF once its answers check out on every server " +
			"(opt-in, needs the experimental WebAssembly server setting and the module installed on every replica, server >= 26.6.4 or >= 26.7.4; " +
			"result-equivalent, the generated SQL answers whatever the function does not)",
	},
	{
		ID:         FeatureMoveToPrewhere,
		MinVersion: AlwaysAvailable,
		Stability:  Stable,
		AutoSelect: true,
		AutoRange:  VersionRange{From: Version{Major: 24, Minor: 11}, Until: Version{Major: 26, Minor: 2}},
		Doc: "emit no explicit PREWHERE on a filtered scan and leave the split to the server's optimize_move_to_prewhere " +
			"(result-equivalent; auto picks it on server >= 24.11 and < 26.2, where the server's split measured lower peak memory)",
	},
	{
		ID:         FeatureCanonicalMapTypeCast,
		MinVersion: AlwaysAvailable,
		Stability:  Stable,
		AutoSelect: true,
		AutoRange:  VersionRange{Until: Version{Major: 25, Minor: 1}},
		Doc: "cast the mapSort-ordered series key, and every mapConcat, mapApply or mapFilter result an operator that can spill " +
			"reads, back to its parsed type so a GROUP BY or sort over it that spills reads its blocks back " +
			"(result-equivalent; auto picks it on server " +
			"< 25.1, where those functions return a type the spilled read-back rejects)",
	},
	{
		ID:         FeatureSearchDrainScalarTraces,
		MinVersion: AlwaysAvailable,
		Stability:  Stable,
		AutoSelect: true,
		AutoRange:  searchDrainScalarAutoRange,
		Doc: "drain a bounded search's chosen traces by testing them in the scan's PREWHERE as a scalar bound once, " +
			"instead of as a GLOBAL IN set (result-equivalent; auto picks it on server " + searchDrainScalarAutoRange.String() + ")",
	},
	{
		ID:         FeatureSearchDrainTraceBounds,
		MinVersion: AlwaysAvailable,
		Stability:  Stable,
		AutoSelect: true,
		AutoRange:  searchDrainScalarAutoRange,
		Doc: "drain a bounded search that ranks the spans it drains by keeping, in the scan's PREWHERE, only the rows " +
			"between its chosen traces' earliest and latest timestamp whose trace is a chosen one, all bound once as a scalar " +
			"(result-equivalent; auto picks it on server " + searchDrainScalarAutoRange.String() + ")",
	},
	{
		ID:          FeatureMergePlanFilters,
		MinVersion:  Version{Major: 24, Minor: 7},
		Stability:   Stable,
		AutoSelect:  true,
		AutoRange:   VersionRange{Until: Version{Major: 24, Minor: 11}},
		SettingOnly: true,
		Doc: "stamp query_plan_merge_filters=1 on a plan whose LogQL per-row stage leaves a filter on a value it " +
			"computes above the scan's scope, such as an unwrap's, so that filter reaches the table's PREWHERE " +
			"(result-equivalent; auto picks it on server >= 24.7 and < 24.11, the releases that have the setting off by default)",
	},
	{
		ID:          FeatureVectorJoinAnalyzerRewritesOff,
		MinVersion:  Version{Major: 25, Minor: 2},
		Stability:   Stable,
		AutoSelect:  true,
		SettingOnly: true,
		Doc: "stamp optimize_and_compare_chain=0 and optimize_extract_common_expressions=0 on a plan carrying a " +
			"vector-vector join, so the analyzer does not hash both operand subqueries for every comparison and " +
			"disjunct of the join's ON and WHERE clauses (result-equivalent, server >= 25.2 -- #4925)",
	},
}

// Registry returns a copy of the seeded feature registry
// (aggregation_in_order, condition_cache, ts_grid_range, ts_grid_resample,
// columnar_result_decode, ts_grid_changes, ts_grid_resets, ts_grid_deriv,
// ts_grid_predict_linear, ts_grid_instant, ts_grid_recollapse, ts_grid_increase,
// ts_grid_histogram, quantile_prom_histogram, ts_grid_delta, ts_grid_irate,
// ts_grid_idelta, laginframe_adjacency, fixed_accumulator_extrapolated,
// sorted_slab_over_time, map_bucketed_serialization, ts_grid_last_over_time,
// column_statistics, classic_bucket_merge_summap, exp_histogram_merge_summap,
// join_spill, distinct_spill, trace_id_projection, loki_catalog_mv, tempo_tag_catalog_mv,
// trace_id_bitmap_filter, arg_and_max_fusion, result_cache,
// lazy_materialization, explain_estimate, cardinality_probe,
// full_text_index, text_index_line_filter, trace_id_external_table,
// ts_tag_groups, ts_throw_duplicate_series_if, exp_histogram_two_level,
// query_log_union, xcerb_histogram_quantile, move_to_prewhere, canonical_map_type_cast,
// merge_plan_filters).
// The copy
// keeps the canonical entries immutable from the caller's side. Exposed so
// tests can enumerate the gates and the docs generator can render the
// table.
func Registry() []Feature {
	out := make([]Feature, len(registry))
	copy(out, registry)
	return out
}

// featureByID returns the registry entry for id, or ok=false when id is not a
// known feature (the typo-guard case the resolver turns into a fatal error).
func featureByID(id string) (Feature, bool) {
	for _, f := range registry {
		if f.ID == id {
			return f, true
		}
	}
	return Feature{}, false
}
