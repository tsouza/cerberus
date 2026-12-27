package smoke

import (
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/test/spec"
)

// Metric names the seed builders write and the sentinel queries read. Kept
// here (not in seed.go) so this file is the single place that names what a
// sentinel targets.
const (
	// NativeHistogramMetric is Sentinel 1's exponential-histogram metric.
	NativeHistogramMetric = "cerberus_smoke_latency_exp_hist"
	// WideCounterMetric is Sentinel 2's high-cardinality counter metric.
	WideCounterMetric = "cerberus_smoke_wide_requests_total"
	// SortedSlabOverTimeGaugeMetric is the sorted-slab memory-bound
	// sentinel's gauge metric (cerberus issue #3050, closing #3046's
	// PERF-SENTINEL-WAIVER).
	SortedSlabOverTimeGaugeMetric = "cerberus_smoke_sorted_slab_gauge"
	// ClassicBucketLayoutMetric is the classic-bucket stale-marker layout
	// sentinel's classic-histogram metric; the sentinel selects its
	// `_bucket` series.
	ClassicBucketLayoutMetric = "cerberus_smoke_request_duration"
	// ClassicBucketLayoutSmallMetric is the small classic-bucket layout
	// sentinel's classic-histogram metric, seeded beside
	// ClassicBucketLayoutMetric in the same tier.
	ClassicBucketLayoutSmallMetric = "cerberus_smoke_small_request_duration"
)

// ClassicBucketLayoutSeriesCount / ClassicBucketLayoutBoundCount size the
// classic-bucket layout sentinel's seed: series of that many finite bounds
// each. On ClickHouse 26.3.17.56 the sentinel's instant merge over this seed
// peaked at 73 MiB stamped and 309 MiB with the stamp withheld, so the
// committed ceiling (1.5x the stamped peak) fails the unstamped merge.
const (
	ClassicBucketLayoutSeriesCount = 3000
	ClassicBucketLayoutBoundCount  = 15
)

// ClassicBucketLayoutSmallSeriesCount / ClassicBucketLayoutSmallBoundCount
// size the small classic-bucket layout sentinel's seed: a metric whose
// layout aggregate stays far below the two-level threshold the layout is
// stamped with, so it aggregates single-level. On ClickHouse 26.3.17.56 an
// instant merge over 9 series of 4 bounds peaked at 5.4 MiB under the 8 MiB
// threshold and 40.8 MiB under a 1-byte one, which converts it at once.
const (
	ClassicBucketLayoutSmallSeriesCount = 9
	ClassicBucketLayoutSmallBoundCount  = 4
)

// sentinelWindow / sentinelStep size every sentinel's query_range grid: 1h at
// 15s step (241 anchors), matching the exact scale of the measurement behind
// applyNativeHistogramAnalyzerFix (docs/performance.background.md, "The chDB
// measurement at 500 series": 500 series under a one-label GROUP BY at this
// grid measured 12.2-14.5s with the analyzer vs 2.3-2.6s without it).
const (
	sentinelWindow = time.Hour
	sentinelStep   = 15 * time.Second
)

// NativeHistogramSeriesCount is Sentinel 1's series cardinality. Fixed
// (not calibrated) at the exact count of the measurement behind
// applyNativeHistogramAnalyzerFix (docs/performance.background.md, "The chDB
// measurement at 500 series"): "500 distinct series under a one-label GROUP
// BY".
const NativeHistogramSeriesCount = 500

// SortedSlabOverTimeSeriesCount / sortedSlabOverTimeAnchorCount reproduce
// cerberus#3046's own OOM scale exactly: "500 series / 2h span / 15s step
// (480 anchors) / 5m window" is the row #3046's own measurement table
// singles out as "the closest to this repo's own #2429 resource-bound
// calibration corpus... squarely inside what a production dashboard panel
// runs" — the array-fold fan-out finished comfortably at 535 MiB there while
// the UNFIXED sorted-slab shape OOMed a 6 GiB container outright.
//
// The sentinel below reaches the same 500-series/480-anchor shape WITHOUT
// widening the shared outer query window every other FloorBase sentinel
// runs against (sentinelWindow, 1h): anchor count is what
// applySortedSlabOverTimeMemoryBound's per-anchor block-width fix actually
// bounds (internal/chsql/range_window_sorted_slab.go's own doc — the
// per-anchor arrayFilter intermediate is what a wide vectorized block
// retains), not the wall-clock span a fixed anchor count is spread across,
// so sentinelWindow/sortedSlabOverTimeAnchorCount reaches the identical
// 480-anchor grid at a smaller step instead.
const (
	SortedSlabOverTimeSeriesCount   = 500
	sortedSlabOverTimeAnchorCount   = 480
	sortedSlabOverTimeSentinelStep  = sentinelWindow / sortedSlabOverTimeAnchorCount
	sortedSlabOverTimeRangeSelector = "5m"
)

// ServerFloor names the ClickHouse capability tier a sentinel needs. The
// corpus is not single-tier: chopt gates several SettingsRules mechanisms
// behind a server-version floor ABOVE the repo-wide pinned integration image,
// and a sentinel for such a mechanism cannot prove anything on a server where
// the feature does not resolve in at all. Rather than moving every existing
// sentinel's calibrated baseline onto a newer server (which changes the
// numbers this corpus exists to hold still), the harness boots one container
// PER floor and runs each sentinel on the lowest server that can actually
// exercise it — older-server behaviour stays measured on the older server.
type ServerFloor int

const (
	// FloorBase is the repo-wide pinned integration image
	// (realch_perfsmoke_integration_test.go's perfSmokeCHImage). Every
	// sentinel whose mechanism carries no chopt version floor lives here,
	// and its committed baseline is a measurement of THAT server.
	FloorBase ServerFloor = iota

	// FloorJoinSpill is chopt.FeatureJoinSpill's own 26.4 floor — the first
	// ClickHouse that has max_bytes_before_external_join at all. See
	// realch_perfsmoke_integration_test.go's perfSmokeJoinSpillCHImage for
	// the image that clears it and why it is a SECOND tier rather than a
	// bump of the first.
	FloorJoinSpill

	// FloorDistinctSpill is chopt.FeatureDistinctSpill's own 26.9 floor —
	// the first ClickHouse that has max_bytes_before_external_distinct at
	// all. See realch_perfsmoke_integration_test.go's
	// perfSmokeDistinctSpillCHImage.
	FloorDistinctSpill

	// FloorMergePlanFilters is chopt.FeatureMergePlanFilters' own range, 24.7
	// up to 24.11: the releases that ship query_plan_merge_filters off, the
	// only ones on which the engine stamps it. Every other tier is past
	// 24.11, where auto never resolves the feature. See
	// realch_perfsmoke_integration_test.go's perfSmokeMergePlanFiltersCHImage.
	FloorMergePlanFilters

	// FloorClassicBucketLayout is chopt.FeatureClassicBucketLayoutTwoLevel's
	// auto range, 26.3 up to 26.8: the releases on which auto stamps the
	// classic-bucket stale-marker layout's two-level aggregation. Every other
	// tier's image is outside it. See realch_perfsmoke_integration_test.go's
	// perfSmokeClassicBucketLayoutCHImage.
	FloorClassicBucketLayout
)

// Floors is every tier the harness boots, in boot order. A sentinel whose
// Floor is not listed here never runs.
var Floors = []ServerFloor{FloorBase, FloorJoinSpill, FloorDistinctSpill, FloorMergePlanFilters, FloorClassicBucketLayout}

// String renders the floor for test output and failure messages.
func (f ServerFloor) String() string {
	switch f {
	case FloorJoinSpill:
		return "join_spill (>= 26.4)"
	case FloorDistinctSpill:
		return "distinct_spill (>= 26.9)"
	case FloorMergePlanFilters:
		return "merge_plan_filters (>= 24.7, < 24.11)"
	case FloorClassicBucketLayout:
		return "classic_bucket_layout_two_level (>= 26.3, < 26.8)"
	}
	return "base"
}

// settingMaxBytesBeforeExternalJoin is the ClickHouse setting
// internal/engine's applyJoinSpillSettings stamps on a join-bearing plan once
// chopt.FeatureJoinSpill has resolved in. Named here because the sentinel
// corpus is what asserts the stamp actually reaches the server.
const settingMaxBytesBeforeExternalJoin = "max_bytes_before_external_join"

// settingMaxBytesBeforeExternalDistinct is the ClickHouse setting
// internal/engine's applyDistinctSpillSettings stamps on every data-plane
// query once chopt.FeatureDistinctSpill has resolved in. Named here for the
// reason settingMaxBytesBeforeExternalJoin above gives.
const settingMaxBytesBeforeExternalDistinct = "max_bytes_before_external_distinct"

// settingMaxBytesBeforeExternalGroupBy / settingMaxBytesBeforeExternalSort
// are the ClickHouse settings internal/engine's applySpillSettings stamps on
// every statement. Named here for the reason settingMaxBytesBeforeExternalJoin
// above gives.
const (
	settingMaxBytesBeforeExternalGroupBy = "max_bytes_before_external_group_by"
	settingMaxBytesBeforeExternalSort    = "max_bytes_before_external_sort"
)

// OptInDistinctSpill is the explicit CERBERUS_CH_OPTIMIZATIONS listing the
// distinct-spill sentinel resolves against: chopt.FeatureDistinctSpill is
// AutoSelect: false until the quickstart's ClickHouse reaches its 26.9 floor
// (cerberus issue #4014), so "auto" alone never stamps it on any server.
const OptInDistinctSpill = "auto," + chopt.FeatureDistinctSpill

// distinctSpillTraceQL is the distinct-spill sentinel's query: a structural
// child-of over SeedWideAttributeTraces' root/child span pairs. Its rooted
// closure is a recursive CTE of SELECT DISTINCT TraceId, SpanId[,
// ParentSpanId] over every span of the matching traces, read back through
// SELECT DISTINCT TraceId, SpanId — the DISTINCT shape the stamp bounds.
const distinctSpillTraceQL = `{ kind = server } > { kind = client } | count_over_time()`

// settingGroupByTwoLevelThresholdBytes is the ClickHouse setting naming the
// aggregation-state size at which the aggregator converts to its two-level
// hash table, which internal/engine's applyExpHistogramTwoLevelBound stamps
// on a windowed exponential-histogram plan (cerberus issue #3247). Declared
// here rather than imported for the reason the sibling above gives: the
// engine's own const is unexported, and this package asserting the literal
// ClickHouse records is the point.
const settingGroupByTwoLevelThresholdBytes = "group_by_two_level_threshold_bytes"

// wantTwoLevelThresholdBytes is the exact value ClickHouse records for that
// setting under the exponential-histogram window's two-level stamp (#3247):
// "1", the smallest value that ARMS the byte threshold. It is written as a literal
// rather than derived from internal/engine's expHistogramTwoLevelThresholdBytes
// so the assertion pins the value those issues measured, not whatever that const currently holds --
// "0" in particular would DISABLE the threshold and make the mechanism inert
// while a derived expectation stayed green.
const wantTwoLevelThresholdBytes = "1"

// wantClassicLayoutTwoLevelThresholdBytes is the exact value ClickHouse
// records for group_by_two_level_threshold_bytes under the classic-bucket
// stale-marker layout's stamp: 8 MiB, so a layout aggregate small enough not
// to need two-level aggregation never pays its fixed cost (#4532). A literal,
// for the reason wantTwoLevelThresholdBytes gives; "1" would bring that cost
// back to every small metric.
const wantClassicLayoutTwoLevelThresholdBytes = "8388608"

// settingEnableAnalyzer is the ClickHouse setting internal/engine's
// applyNativeHistogramAnalyzerFix stamps to 0 on a native-histogram plan —
// the PRIMARY sentinel's own mechanism, the one #2364 broke. Declared here
// for the same reason the siblings above are: the engine's const is
// unexported, and this corpus asserting the literal ClickHouse records is
// what makes the mechanism's absence fail.
const settingEnableAnalyzer = "enable_analyzer"

// wantNativeHistogramEnableAnalyzer is the exact value ClickHouse records for
// enable_analyzer under the native-histogram fix: "0". A literal, not derived
// from the engine: two other rules (the condition cache and lazy
// materialisation) co-stamp the SAME key to 1, and chclient's settings map is
// last-write-wins — so "1" on this sentinel's query_log row means one of them
// overwrote the fix, which is exactly the failure this assertion exists to
// surface.
const wantNativeHistogramEnableAnalyzer = "0"

// spillCapDenominator mirrors internal/engine/spill.go's
// spillCapDenominator: applyJoinSpillSettings and applyDistinctSpillSettings
// stamp spillThreshold(cap), which is the live per-query memory cap divided
// by this. Both engine
// constants are unexported, so the expected value is re-derived here rather
// than imported — deliberately, and as a cross-check rather than an accident:
// if the engine's own arithmetic moves, the spill sentinels' stamp
// assertions go red and whoever moved it has to look at this corpus instead
// of silently changing what production stamps.
const spillCapDenominator int64 = 2

// OptInSortedSlabOverTime is the explicit CERBERUS_CH_OPTIMIZATIONS listing
// the sorted-slab memory-bound sentinel must resolve chopt.EnabledSet
// against. chopt.FeatureSortedSlabOverTime is AutoSelect: false and carries
// NO chopt version floor (see its own registry doc) — the explicit opt-in
// string is the ONLY thing standing between the harness's ordinary "auto"
// resolution and this feature activating, never a newer server. This is a
// SEPARATE axis from ServerFloor, which tiers by SERVER CAPABILITY: the
// sorted-slab sentinel runs on FloorBase's own repo-wide pinned image, just
// resolved against a different chopt.Config.Optimizations string
// (startSentinelLane builds one additional lane per distinct
// Sentinel.Optimizations value a floor's own sentinels declare).
const OptInSortedSlabOverTime = "auto," + chopt.FeatureSortedSlabOverTime

// settingMaxBlockSize mirrors internal/engine's own settingMaxBlockSize
// (query_settings_rules.go), and wantSortedSlabOverTimeMaxBlockSize mirrors
// its sortedSlabOverTimeMaxBlockSize — both re-derived here (never
// imported: both are unexported) as a cross-check the same way
// spillCapDenominator re-derives the engine's own above: if the
// engine's own setting name or value moves, this sentinel's stamp assertion
// goes red rather than silently asserting nothing.
const (
	settingMaxBlockSize                = "max_block_size"
	wantSortedSlabOverTimeMaxBlockSize = "1"
)

// mergePlanFiltersStep is the merge_plan_filters sentinels' query_range
// step: a dashboard panel's one-minute grid over the hour.
const mergePlanFiltersStep = time.Minute

// mergePlanFiltersRangeSelector is the merge_plan_filters sentinels' range
// selector, the seed's detectedLevelLogsLookback.
var mergePlanFiltersRangeSelector = "[" + strconv.Itoa(int(detectedLevelLogsLookback/time.Minute)) + "m]"

// mergePlanFiltersWithheldQuery is a detected_level range aggregation whose
// only filter above the scan's scope reads the level source the scope
// computes. query_plan_merge_filters=1 spares it no bytes and, on 24.8,
// moves the whole statement into PREWHERE, which on the issue's 3M-line
// 30-minute parts tripled the peak memory, so the engine withholds the stamp.
var mergePlanFiltersWithheldQuery = `sum by (detected_level) (count_over_time({service_name="` +
	DetectedLevelLogsService + `"} | detected_level=~"warn|error" ` + mergePlanFiltersRangeSelector + `))`

// mergePlanFiltersStampedQuery filters on the labels its unwrap computes
// above the scan's scope, the filter the server pushes into PREWHERE only
// with query_plan_merge_filters=1, so the engine stamps it. The filter keeps
// the one line in detectedLevelLogsFailedEvery logged with status=500.
var mergePlanFiltersStampedQuery = `count(sum_over_time({service_name="` +
	DetectedLevelLogsService + `"} | logfmt | unwrap spans | status >= 500 ` + mergePlanFiltersRangeSelector + `))`

// settingAdaptiveAggregatorFreezeThresholdBytes / settingEnableAdaptiveAggregator
// are the ClickHouse 26.8+ settings internal/engine's
// applyHistogramAdaptiveAggregatorOff stamps, the first on a LogQL sample
// window and the second on every other one. Named here for the reason
// settingMaxBytesBeforeExternalJoin above gives.
const (
	settingAdaptiveAggregatorFreezeThresholdBytes = "adaptive_aggregator_freeze_threshold_bytes"
	settingEnableAdaptiveAggregator               = "enable_adaptive_aggregator"
)

// wantNoFreezeByteLimit is the exact value ClickHouse records for
// adaptive_aggregator_freeze_threshold_bytes under the LogQL stamp: "0", the
// value that switches the byte limit off.
const wantNoFreezeByteLimit = "0"

// requestLogsRangeSelector is the request-log sentinel's range selector, the
// seed's requestLogsSpan.
var requestLogsRangeSelector = "[" + strconv.Itoa(int(requestLogsSpan/time.Minute)) + "m]"

// logQLWindowQuery sums a value unwrapped from lines that each carry a
// request id, so its window has one series per line.
var logQLWindowQuery = `sum(sum_over_time({service_name="` + RequestLogsService + `"} | logfmt | unwrap n ` + requestLogsRangeSelector + `))`

// Sentinel describes one real-ClickHouse memory-bounding differential
// target: an HTTP request against the mounted production handlers, built to
// reach a specific plan shape and memory-bounding mechanism the #2364
// incident (and #2358/#2355/#2366) turned on, at a scale realistic enough
// that the mechanism is what keeps the query under the memory cap rather
// than the query being incidentally too small to need it.
type Sentinel struct {
	// Name identifies the sentinel in the baseline JSON and test output.
	Name string
	// Mechanism names the applyXxx settings rule
	// (internal/engine/query_settings_rules.go / spill.go) this sentinel
	// targets, for logging/doc purposes only.
	Mechanism string
	// Path is the HTTP path to issue the request against, on the combined
	// prom+tempo mux, or the Loki handler a logs floor mounts.
	Path string
	// Params returns the query-string params (sans start/end/step, which the
	// caller fills from Window/Step) for the request over [start, end).
	Params func(start, end time.Time) url.Values
	// Window / Step size the query_range grid this sentinel issues.
	Window time.Duration
	Step   time.Duration
	// Floor is the ClickHouse capability tier this sentinel must run on.
	// The zero value (FloorBase) is the repo-wide pinned image every
	// pre-existing sentinel is calibrated against.
	Floor ServerFloor
	// Optimizations, when non-empty, is an explicit
	// CERBERUS_CH_OPTIMIZATIONS listing this sentinel resolves its
	// chopt.EnabledSet against, INSTEAD of the harness's own default
	// "auto" resolution. It is a SEPARATE axis from Floor: Floor tiers by
	// SERVER CAPABILITY (a version/allow_experimental_* floor a real
	// deployment cannot opt around), while Optimizations exists for a
	// feature like chopt.FeatureSortedSlabOverTime that carries no version
	// floor at all and is AutoSelect: false purely as an unresolved perf
	// tradeoff — "auto" alone never activates it, regardless of server
	// version, only the explicit opt-in string does. The harness
	// (startSentinelLane) builds one extra lane — its own SettingsRules
	// AND promql.RangeLowerers, both resolved from THIS string — per
	// distinct non-empty value among a floor's own sentinels, so every
	// OTHER sentinel's calibrated baseline stays measured against the
	// unmodified "auto" lane.
	Optimizations string
	// RequiredFeature, when non-empty, is the chopt feature id that must
	// have resolved enabled in the EnabledSet Optimizations produced --
	// checked once per opt-in lane at lane-build time, the same
	// "activation, not just a 200" guard
	// TestNativeRangeLowerers_RealCH_Integration already applies via its
	// own enabled.Has(family.Feature) check. Without it a server that
	// silently failed to resolve Optimizations (a typo, a version
	// regression) would make this sentinel pass vacuously against the SAME
	// fan-out path the mechanism exists to replace.
	RequiredFeature string
	// RequiredQuerySettings, when non-nil, returns the per-query ClickHouse
	// settings the harness must find in system.query_log's Settings map for
	// EVERY repeat of this sentinel, keyed by setting name and valued by the
	// exact string ClickHouse records. memoryCapBytes is the live
	// max_memory_usage the harness runs under, because a memory-bounding
	// stamp is sized from it.
	//
	// It exists because a settings-rule sentinel is otherwise unfalsifiable:
	// peak memory and HTTP status are both identical whether the rule fired
	// or was never wired at all (the stamps are RESULT-EQUIVALENT and
	// THRESHOLD-GATED by construction), so a sentinel that measured only
	// those two would pass just as green with the mechanism deleted. This
	// field is what makes the mechanism's ABSENCE fail.
	RequiredQuerySettings func(memoryCapBytes int64) map[string]string
	// AbsentQuerySettings names the per-query ClickHouse settings the harness
	// must find ABSENT from system.query_log's Settings map for every repeat
	// of this sentinel: a setting the mechanism withholds from the statement,
	// whose presence is as much a regression as a required stamp's absence.
	AbsentQuerySettings []string
}

// Sentinels is the single source of truth for the perf-smoke real-ClickHouse
// differential: every sentinel query the integration harness issues, and the
// specific #2364-class memory-bounding mechanism each one targets.
var Sentinels = []Sentinel{
	{
		// PRIMARY sentinel — this is what actually broke in #2364. Hits
		// chplan.HistogramQuantileNative / HistogramProjection ->
		// applyNativeHistogramAnalyzerFix directly.
		//
		// It carries a SECOND memory-bounding mechanism as of cerberus issue
		// #3247: applyExpHistogramTwoLevelBound stamps
		// group_by_two_level_threshold_bytes on exactly this plan shape (an
		// exponential-histogram node over a chplan.RangeBucketFanout), because
		// the per-series groupArray state is otherwise handed to the array
		// stages above it as ONE block. Both mechanisms fire on this one
		// query, so it is asserted here rather than duplicated into a sentinel
		// whose request would be identical.
		//
		// RequiredQuerySettings is what makes BOTH falsifiable: the stamps are
		// result-equivalent, so peak memory and HTTP status alone would look
		// the same with either mechanism deleted (only lower/higher, and the
		// committed bound is a ceiling, not a band). See the field's own doc.
		Name:      "native_histogram_quantile",
		Mechanism: "applyNativeHistogramAnalyzerFix + applyExpHistogramTwoLevelBound (internal/engine/query_settings_rules.go)",
		Path:      "/api/v1/query_range",
		Params: func(start, end time.Time) url.Values {
			return url.Values{
				"query": {"histogram_quantile(0.9, sum by (pod) (rate(" + NativeHistogramMetric + "[5m])))"},
			}
		},
		Window: sentinelWindow,
		Step:   sentinelStep,
		RequiredQuerySettings: func(int64) map[string]string {
			// Not sized from the memory cap: the threshold is absolute, not
			// cap-relative (see expHistogramTwoLevelThresholdBytes), and the
			// analyzer stamp is a fixed 0.
			return map[string]string{
				settingEnableAnalyzer:                wantNativeHistogramEnableAnalyzer,
				settingGroupByTwoLevelThresholdBytes: wantTwoLevelThresholdBytes,
			}
		},
	},
	{
		// Spill, unconditional: applySpillSettings fires on EVERY data-plane
		// query, but only a high-cardinality GROUP BY actually crosses
		// spillThreshold(cap) and exercises the spill-to-disk path rather
		// than fitting comfortably in RAM regardless.
		Name:      "spill_high_cardinality_groupby",
		Mechanism: "applySpillSettings (internal/engine/spill.go)",
		Path:      "/api/v1/query_range",
		Params: func(start, end time.Time) url.Values {
			return url.Values{
				"query": {"sum by (session_id) (rate(" + WideCounterMetric + "[5m]))"},
			}
		},
		Window: sentinelWindow,
		Step:   sentinelStep,
	},
	{
		// compare(), gated on chplan.MetricsCompare via
		// applyCompareMemoryBound. Shape mirrors
		// test/spec/traceql/metrics_compare.txtar. Tempo's
		// /api/metrics/query_range defaults `step` (traceql.DefaultQueryRangeStep,
		// ~240 points) when omitted, matching Grafana Traces Drilldown's own
		// issue-detector query — Step is left zero here and the caller omits
		// the param.
		Name:      "compare_memory_bound",
		Mechanism: "applyCompareMemoryBound (internal/engine/query_settings_rules.go)",
		Path:      "/api/metrics/query_range",
		Params: func(start, end time.Time) url.Values {
			return url.Values{"q": {`{ } | compare({ status = error })`}}
		},
		Window: sentinelWindow,
		Step:   0,
	},
	{
		// Join spill, chopt-gated: applyJoinSpillSettings (spill.go) stamps
		// max_bytes_before_external_join = cap/spillCapDenominator on a
		// plan chplan.HasJoin matches, but ONLY once SettingsRules.JoinSpill is
		// true — the boot-resolved chopt.FeatureJoinSpill verdict, false on
		// every server below 26.4. Hence Floor: FloorJoinSpill.
		//
		// The query is a vector-vector binary op, which lowers to
		// chplan.VectorJoin (test/spec/promql/binop_rate_div_rate_on.txtar
		// pins that shape) — the first arm of chplan.HasJoin's switch, and the
		// one carrying VectorJoin's own ManyToManyMatchMessage throwIf guard,
		// which exists precisely because this shape can build an unbounded
		// hash table. The two sides use DIFFERENT aggregation operators over
		// the same seeded metric so neither the optimizer nor ClickHouse can
		// fold them into one scan and quietly retire the join; `on
		// (session_id)` keeps the match one-to-one over
		// SeedHighCardinalityCounter's existing session_id fixture, so this
		// sentinel needs no new seed builder.
		//
		// RequiredQuerySettings is the load-bearing assertion here, not the
		// memory prongs: the stamp is threshold-gated and result-equivalent,
		// so a join whose build side fits in RAM measures identically whether
		// it was stamped or not. See the field's own doc.
		Name:      "join_spill_vector_join",
		Mechanism: "applyJoinSpillSettings (internal/engine/spill.go) via SettingsRules.JoinSpill / chopt.FeatureJoinSpill",
		Floor:     FloorJoinSpill,
		Path:      "/api/v1/query_range",
		Params: func(start, end time.Time) url.Values {
			return url.Values{
				"query": {
					`sum by (session_id) (rate(` + WideCounterMetric + `[5m]))` +
						` / on (session_id) ` +
						`max by (session_id) (rate(` + WideCounterMetric + `[5m]))`,
				},
			}
		},
		Window: sentinelWindow,
		Step:   sentinelStep,
		RequiredQuerySettings: func(memoryCapBytes int64) map[string]string {
			return map[string]string{
				settingMaxBytesBeforeExternalJoin: strconv.FormatInt(memoryCapBytes/spillCapDenominator, 10),
			}
		},
	},
	{
		// Distinct spill, chopt-gated and opt-in: applyDistinctSpillSettings
		// (spill.go) stamps max_bytes_before_external_distinct =
		// cap/spillCapDenominator on every plan once
		// SettingsRules.DistinctSpill is true — the resolved
		// chopt.FeatureDistinctSpill verdict, false below 26.9 and, while the
		// feature is AutoSelect: false, false under "auto" on every server.
		// Hence Floor: FloorDistinctSpill and the OptInDistinctSpill lane.
		//
		// The instant endpoint, not query_range: a range metrics query also
		// runs its exemplars statement under the same query_id, so the
		// request leaves two QueryFinish rows and the measured one would be
		// the exemplars statement's rather than the closure's.
		//
		// RequiredQuerySettings is the load-bearing assertion, as it is for
		// join_spill_vector_join: at this scale the closure's DISTINCT stays
		// under spillThreshold(cap), so peak memory alone measures the same
		// with the stamp deleted. Spilling itself is pinned against real
		// builds by test/chserver's TestDistinctSpill_StructuralTraceQLAcrossBuilds.
		Name:            "distinct_spill_structural_traceql",
		Mechanism:       "applyDistinctSpillSettings (internal/engine/spill.go) via SettingsRules.DistinctSpill / chopt.FeatureDistinctSpill",
		Floor:           FloorDistinctSpill,
		Path:            "/api/metrics/query",
		Optimizations:   OptInDistinctSpill,
		RequiredFeature: chopt.FeatureDistinctSpill,
		Params: func(start, end time.Time) url.Values {
			return url.Values{"q": {distinctSpillTraceQL}}
		},
		Window: sentinelWindow,
		Step:   0,
		RequiredQuerySettings: func(memoryCapBytes int64) map[string]string {
			return map[string]string{
				settingMaxBytesBeforeExternalDistinct: strconv.FormatInt(memoryCapBytes/spillCapDenominator, 10),
			}
		},
	},
	{
		// Engine-bypassing statements: Engine.WithSpillThresholds (spill.go)
		// stamps the engine's spill thresholds on the statements a head's
		// handler dispatches through its own client, and each head's handler
		// client calls it on every statement. Tag discovery is one such
		// statement, a `SELECT DISTINCT arrayJoin(SpanAttributes.keys)` over
		// the window's spans; `scope=span` keeps the request to that one
		// statement. It runs on the distinct-spill lane so every threshold,
		// the two version-gated ones included, is in force.
		//
		// The span tag names are a shape whose DISTINCT a spill harms, which
		// the handler marks (engine.StatementShape), so the DISTINCT threshold
		// is withheld and the other three are stamped: RequiredQuerySettings
		// and AbsentQuerySettings together are the load-bearing assertion, as
		// RequiredQuerySettings is for distinct_spill_structural_traceql. At
		// this scale no operator crosses spillThreshold(cap), so peak memory
		// alone measures the same with either half broken. Against a real
		// build, test/chserver's TestDistinctSpill_WithheldShapesAnswer pins
		// the tag names (and every other withheld shape) answering where a
		// spilled DISTINCT aborts, and TestMetadataSpill_TagValuesUnderCappedMemory
		// pins plain-map tag values spilling and completing.
		Name:            "metadata_spill_search_tags",
		Mechanism:       "Engine.WithSpillThresholds (internal/engine/spill.go) via the Tempo handler's client",
		Floor:           FloorDistinctSpill,
		Path:            "/api/search/tags",
		Optimizations:   OptInDistinctSpill,
		RequiredFeature: chopt.FeatureDistinctSpill,
		Params: func(start, end time.Time) url.Values {
			return url.Values{"scope": {"span"}}
		},
		Window: sentinelWindow,
		Step:   0,
		RequiredQuerySettings: func(memoryCapBytes int64) map[string]string {
			threshold := strconv.FormatInt(memoryCapBytes/spillCapDenominator, 10)
			return map[string]string{
				settingMaxBytesBeforeExternalGroupBy: threshold,
				settingMaxBytesBeforeExternalSort:    threshold,
				settingMaxBytesBeforeExternalJoin:    threshold,
			}
		},
		AbsentQuerySettings: []string{settingMaxBytesBeforeExternalDistinct},
	},
	{
		// Sorted-slab memory bound, opt-in-only: applySortedSlabOverTimeMemoryBound
		// (query_settings_rules.go) stamps max_block_size=1 on any plan
		// carrying a chplan.RangeWindow.SortedSlabOverTime node, but that
		// node only exists once chopt.FeatureSortedSlabOverTime resolves
		// enabled — "auto" alone never does (AutoSelect: false, see the
		// feature's own registry doc), so this sentinel runs on its own
		// OptInSortedSlabOverTime lane rather than the floor's default one.
		//
		// Reproduces cerberus#3046's own OOM scale exactly: 500 series,
		// sum_over_time() over a 5m window at a 480-anchor grid — the row
		// #3046's own measurement table names as "squarely inside what a
		// production dashboard panel runs", where the UNFIXED sorted-slab
		// shape OOMed a 6 GiB container while the array-fold it replaces
		// finished at 535 MiB. See sortedSlabOverTimeAnchorCount's own doc
		// for why the anchor count (not sentinelWindow's own 1h span) is
		// what this sentinel reproduces exactly.
		//
		// RequiredQuerySettings is the load-bearing assertion, exactly
		// like join_spill_vector_join above: max_block_size=1 is a
		// RESULT-EQUIVALENT stamp (rows-per-block execution batching
		// only), so a query that fits comfortably under the memory cap
		// either way cannot distinguish "the bound fired" from "the rule
		// was deleted" without reading system.query_log's Settings map
		// back.
		Name:            "sorted_slab_over_time_memory_bound",
		Mechanism:       "applySortedSlabOverTimeMemoryBound (internal/engine/query_settings_rules.go) via chopt.FeatureSortedSlabOverTime",
		Path:            "/api/v1/query_range",
		Optimizations:   OptInSortedSlabOverTime,
		RequiredFeature: chopt.FeatureSortedSlabOverTime,
		Params: func(start, end time.Time) url.Values {
			return url.Values{
				"query": {
					"sum by (job, instance) (sum_over_time(" +
						SortedSlabOverTimeGaugeMetric + "[" + sortedSlabOverTimeRangeSelector + "]))",
				},
			}
		},
		Window: sentinelWindow,
		Step:   sortedSlabOverTimeSentinelStep,
		RequiredQuerySettings: func(memoryCapBytes int64) map[string]string {
			return map[string]string{settingMaxBlockSize: wantSortedSlabOverTimeMaxBlockSize}
		},
	},
	{
		// The adaptive aggregator on a LogQL sample window:
		// applyHistogramAdaptiveAggregatorOff keeps it on and drops its byte
		// limit, where every other sample window switches it off. The query
		// has one sample per series, the shape per-thread tables hold several
		// copies of (https://github.com/tsouza/cerberus/issues/5062). Both
		// settings floor at 26.8, which the distinct-spill tier's server is
		// past.
		//
		// The settings are the load-bearing assertion: the server remembers
		// the group count of a statement it has run, so the measured repeats
		// do not take the path a dashboard's moving window does.
		Name:      "logql_window_adaptive_aggregator",
		Mechanism: "applyHistogramAdaptiveAggregatorOff (internal/engine/query_settings_rules.go) on a LogQL plan",
		Floor:     FloorDistinctSpill,
		Path:      "/loki/api/v1/query",
		Params:    func(start, end time.Time) url.Values { return url.Values{"query": {logQLWindowQuery}} },
		Window:    sentinelWindow,
		Step:      0,
		RequiredQuerySettings: func(int64) map[string]string {
			return map[string]string{settingAdaptiveAggregatorFreezeThresholdBytes: wantNoFreezeByteLimit}
		},
		AbsentQuerySettings: []string{settingEnableAdaptiveAggregator},
	},
	{
		// query_plan_merge_filters withheld: on the releases that ship it
		// off, the engine stamps it only on a plan whose per-row stage
		// leaves a filter on a value computed above the scan's scope
		// (internal/engine/plan_shape.go's filterReadsAboveRowScope). This
		// plan's level filter reads the level source the scope computes, so
		// the statement must carry no setting: with it, 24.8 reads every
		// column through the PREWHERE readers, which on the issue's parts
		// tripled the peak memory
		// (https://github.com/tsouza/cerberus/issues/4469).
		//
		// AbsentQuerySettings is the load-bearing assertion. On this seed
		// the stamp leaves the peak within a few percent of where it is
		// without it, inside the committed bound's headroom, so the memory
		// ceiling does not tell the two apart.
		Name:                "merge_plan_filters_withheld_level_filter",
		Mechanism:           "SettingsRules.MergePlanFilters (internal/engine/query_settings_rules.go) withheld by planShapeFacts.filterAboveRowScope",
		Floor:               FloorMergePlanFilters,
		Path:                "/loki/api/v1/query_range",
		Params:              func(start, end time.Time) url.Values { return url.Values{"query": {mergePlanFiltersWithheldQuery}} },
		Window:              sentinelWindow,
		Step:                mergePlanFiltersStep,
		AbsentQuerySettings: []string{chopt.SettingQueryPlanMergeFilters},
	},
	{
		// query_plan_merge_filters stamped: the twin of the sentinel above,
		// on a plan whose status filter reads the labels its unwrap computes
		// above the scan's scope, which the server runs in PREWHERE only
		// with the setting. RequiredQuerySettings is the load-bearing
		// assertion, so a narrowing that withholds the stamp from every plan
		// fails here.
		Name:      "merge_plan_filters_stamped_unwrap_filter",
		Mechanism: "SettingsRules.MergePlanFilters (internal/engine/query_settings_rules.go) stamped by planShapeFacts.filterAboveRowScope",
		Floor:     FloorMergePlanFilters,
		Path:      "/loki/api/v1/query_range",
		Params:    func(start, end time.Time) url.Values { return url.Values{"query": {mergePlanFiltersStampedQuery}} },
		Window:    sentinelWindow,
		Step:      mergePlanFiltersStep,
		RequiredQuerySettings: func(int64) map[string]string {
			return map[string]string{chopt.SettingQueryPlanMergeFilters: "1"}
		},
	},
	{
		// Classic-bucket stale-marker layout, chopt-gated:
		// applyClassicBucketLayoutTwoLevelBound stamps
		// group_by_two_level_threshold_bytes=8 MiB on a plan carrying the
		// layout's per-series aggregate, but ONLY once
		// SettingsRules.ClassicBucketLayoutTwoLevel is true, which auto
		// resolves on servers from 26.3 up to 26.8. Hence Floor:
		// FloorClassicBucketLayout.
		//
		// The sentinel is the instant merge: an instant query evaluates at the
		// window's end, so it reads one lookback of samples per series, and
		// the layout's single block is what dominates its peak.
		//
		// A `_bucket` merge carries the layout when the metrics schema's Flags
		// column was probed, which the tier's lane does as cmd/cerberus does
		// on a table carrying the column. Single-level, the layout's aggregate
		// hands every series' rows up as one block; two-level, in buckets. The
		// committed bound holds the stamped peak, and RequiredQuerySettings
		// makes the stamp's absence fail.
		Name:      "classic_bucket_layout_two_level",
		Mechanism: "applyClassicBucketLayoutTwoLevelBound (internal/engine/query_settings_rules.go) via SettingsRules.ClassicBucketLayoutTwoLevel / chopt.FeatureClassicBucketLayoutTwoLevel",
		Floor:     FloorClassicBucketLayout,
		Path:      "/api/v1/query",
		Params: func(start, end time.Time) url.Values {
			return url.Values{"query": {"sum by (le) (" + ClassicBucketLayoutMetric + "_bucket)"}}
		},
		Window: sentinelWindow,
		Step:   0,
		RequiredQuerySettings: func(int64) map[string]string {
			return map[string]string{settingGroupByTwoLevelThresholdBytes: wantClassicLayoutTwoLevelThresholdBytes}
		},
	},
	{
		// The same stamp over a small classic metric
		// (ClassicBucketLayoutSmallMetric): its layout aggregate stays below
		// the threshold, so it aggregates single-level and its peak is the
		// layout's own. Converting such an aggregate to two-level at once
		// costs a fixed amount of memory whatever its size; a threshold
		// that does so (1 byte) peaks several times higher and fails the
		// committed bound. RequiredQuerySettings pins the threshold value.
		Name:      "classic_bucket_layout_two_level_small_metric",
		Mechanism: "applyClassicBucketLayoutTwoLevelBound (internal/engine/query_settings_rules.go) threshold classicBucketLayoutTwoLevelThresholdBytes",
		Floor:     FloorClassicBucketLayout,
		Path:      "/api/v1/query",
		Params: func(start, end time.Time) url.Values {
			return url.Values{"query": {"sum by (le) (" + ClassicBucketLayoutSmallMetric + "_bucket)"}}
		},
		Window: sentinelWindow,
		Step:   0,
		RequiredQuerySettings: func(int64) map[string]string {
			return map[string]string{settingGroupByTwoLevelThresholdBytes: wantClassicLayoutTwoLevelThresholdBytes}
		},
	},
}

// RequiredSettings evaluates RequiredQuerySettings under memoryCapBytes,
// returning nil for a sentinel that declares none. Callers range over the
// result, so a sentinel without the field simply asserts nothing.
func (s Sentinel) RequiredSettings(memoryCapBytes int64) map[string]string {
	if s.RequiredQuerySettings == nil {
		return nil
	}
	return s.RequiredQuerySettings(memoryCapBytes)
}

// SentinelsForFloor returns the sentinels that run on floor, in Sentinels
// order. The harness boots one ClickHouse per floor and drives only that
// floor's slice against it.
func SentinelsForFloor(floor ServerFloor) []Sentinel {
	out := make([]Sentinel, 0, len(Sentinels))
	for _, s := range Sentinels {
		if s.Floor == floor {
			out = append(out, s)
		}
	}
	return out
}

// formatPromStep renders a step for the Prom head's `?step=` the way a
// Prometheus client does: a bare number of seconds, the same spelling
// formatPromTime already uses for `start` / `end`.
//
// Go's [time.Duration.String] is NOT the Prometheus wire format and must not
// be used here. The two disagree on exactly the durations this file produces:
// sortedSlabOverTimeSentinelStep is `sentinelWindow / 480` = 7.5s, whose
// String() is "7.5s" — which `model.ParseDuration` rejects outright with
// `unknown unit "." in duration "7.5s"`, because it takes an integer count per
// unit and has no fractional form. Upstream Prometheus's parseDuration answers
// 400 for that spelling too, so this is the harness matching the wire contract
// rather than the head relaxing to meet the harness: its own `parseDuration`
// tries `strconv.ParseFloat` FIRST and only then `model.ParseDuration`, so the
// unit-less "7.5" is the spelling both accept. Cerberus's
// [format.ParseDuration] mirrors that order.
//
// The Tempo branch below deliberately keeps Duration.String(): upstream Tempo
// really does parse with `time.ParseDuration`, which accepts "7.5s".
func formatPromStep(d time.Duration) string {
	return strconv.FormatFloat(d.Seconds(), 'f', -1, 64)
}

// SentinelWindowEnd anchors every sentinel's query_range window. Fixed (not
// time.Now()) so a re-run against a freshly-seeded server is
// byte-reproducible.
var SentinelWindowEnd = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

// Request is the path and the query-string parameters the sentinel's request
// over [start, end) carries, in the wire format of the head its path serves.
func (s Sentinel) Request(start, end time.Time) (path string, params url.Values) {
	params = s.Params(start, end)
	switch {
	case s.Path == "/api/v1/query":
		// A Prometheus instant query evaluates at the window's end.
		params.Set("time", spec.FormatPromTime(end))
	case s.Path == "/api/v1/query_range":
		params.Set("start", spec.FormatPromTime(start))
		params.Set("end", spec.FormatPromTime(end))
		params.Set("step", formatPromStep(s.Step))
	case s.Path == "/loki/api/v1/query":
		// A Loki instant query evaluates at the window's end too.
		params.Set("time", strconv.FormatInt(end.UnixNano(), 10))
	case strings.HasPrefix(s.Path, "/loki/"):
		// Loki's wire format: nanosecond epochs, and a step the Prom
		// spelling of which the Loki head parses the same way.
		params.Set("start", strconv.FormatInt(start.UnixNano(), 10))
		params.Set("end", strconv.FormatInt(end.UnixNano(), 10))
		params.Set("step", formatPromStep(s.Step))
	default:
		params.Set("start", strconv.FormatInt(start.UnixNano(), 10))
		params.Set("end", strconv.FormatInt(end.UnixNano(), 10))
		if s.Step > 0 {
			params.Set("step", s.Step.String())
		}
	}
	return s.Path, params
}
