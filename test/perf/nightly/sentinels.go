package nightly

import (
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/chsql"
)

// Metric names as they appear in testdata/samples/*.parquet's MetricName
// column (real, scrubbed production names — see testdata/samples/README.md).
const (
	histogramMetric = "svc_http_request_duration_seconds"
	sumMetric       = "svc_http_requests_total"
	gaugeMetric     = "kube_pod_status_reason"
)

// scrubbedRareStatusClass is one real, scrubbed status_class token from the
// sample — see error_ratio_by_namespace's own comment below for why a
// literal "5xx"-style filter cannot match this data.
const scrubbedRareStatusClass = "scrubbed-138722867745"

// sampleWindowStart / sampleWindowEnd bound every sentinel's query_range
// window, inside the trimmed sample's single calendar day (2026-08-18, the
// closest-to-median-cardinality day across all three metrics in the full
// 14-day set — see testdata/samples/README.md for the selection). The
// window sits inside that day's real captured span (09:00:01 - 13:29:59
// UTC).
var (
	sampleWindowStart = time.Date(2026, 8, 18, 9, 5, 0, 0, time.UTC)
	sampleWindowEnd   = time.Date(2026, 8, 18, 13, 25, 0, 0, time.UTC)
)

const sentinelStep = time.Minute

// Per-sentinel committed-ceiling headroom multipliers, replacing a single
// package-wide constant (formerly nightlyBaselineHeadroom, 1.5x for every
// sentinel). A real noise investigation (issue #2370's headroom-tightening
// follow-up) measured each sentinel's run-to-run peak-memory variance across
// repeated, INDEPENDENT `go test -tags=integration -run TestPerfNightlyRealCH`
// invocations (not just the in-test max-of-N sampling in
// realch_perfnightly_integration_test.go, which only captures intra-process
// variance) at the unmodified calibration point, and found the four
// sentinels' noise floors differ by nearly an order of magnitude — far too
// much for one multiplier to serve every sentinel honestly: tight enough to
// catch a real ~25% regression on the quiet sentinels would flake constantly
// on the noisy ones, and loose enough to never flake the noisy ones leaves
// the quiet ones no tighter than before.
//
//   - histogramBaselineHeadroom (classic_histogram_quantile_by_route, n=5
//     independent runs): 456.3M-471.0M bytes, max/min = 1.032x (CV 1.26%) —
//     by far the quietest of the four. This is also the exact sentinel
//     issue #2408's own investigation regression-tested (a real +24.6%
//     window-widening regression that a 1.5x headroom passed cleanly), so
//     it gets the tightest headroom: 1.20x leaves ~16% cushion over the
//     observed swing while a worst-case calibration/regression draw still
//     trips at ~+24% — squarely the target range.
//   - gaugeBaselineHeadroom (pod_status_reason_gauge, n=5): 725.5M-817.7M
//     bytes, max/min = 1.127x (CV 4.48%). Real memory usage here already
//     sits at 78-88% of the 1 GiB cap — nightlyMemoryCapFraction (0.85, see
//     its own comment in realch_perfnightly_integration_test.go) caps the
//     committed ceiling at 912,680,550 bytes regardless of this multiplier
//     for ANY headroom above ~1.12x, which the observed noise itself
//     (1.127x) does not leave enough cushion below to use safely. This
//     sentinel's real regression protection is PRONG (a)'s absolute cap,
//     not this constant, so it is left unchanged at 1.5x rather than
//     pretend a tightened value here buys any real sensitivity — see
//     issue #2435 for the cap-fraction margin itself.
//   - requestRateBaselineHeadroom (request_rate_by_method, n=8): 235.1M-
//     313.4M bytes, max/min = 1.333x (CV 10.45%) — an ExpectedStatus=422
//     sentinel: "peak memory" is memory used BEFORE the rate-window fanout
//     bound rejects the query, not a completed query's memory, and that
//     early-abort point is inherently noisier (scan-ordering/scheduling
//     dependent) than the two 200-status sentinels above. Left unchanged at
//     1.5x: the observed worst-case swing alone consumes most of that
//     headroom (1.5x / 1.333x = 1.125x real cushion), and tightening
//     further risks flaking on exactly the noise this measurement found.
//   - errorRatioBaselineHeadroom (error_ratio_by_namespace, n=8): 269.9M-
//     340.5M bytes, max/min = 1.262x (CV 8.93%) — same rejection-noise
//     character as request_rate_by_method, modestly less noisy. Tightened
//     to 1.45x, keeping ~15% real cushion over the observed swing
//     (1.45x / 1.262x = 1.149x).
const (
	histogramBaselineHeadroom   = 1.20
	gaugeBaselineHeadroom       = 1.50
	requestRateBaselineHeadroom = 1.50
	errorRatioBaselineHeadroom  = 1.45
	// nativeHistogramBaselineHeadroom has no per-sentinel noise measurement
	// yet (classic_native_histogram_derived was added after the other four
	// sentinels' independent-process noise sweep) — the unmeasured default
	// mirrors gaugeBaselineHeadroom/requestRateBaselineHeadroom's own
	// conservative choice: keep the pre-tightening 1.5x until a real
	// multi-run sweep for this specific sentinel justifies going tighter.
	nativeHistogramBaselineHeadroom = 1.50
	// labelValuesBaselineHeadroom (label_values_matcher_stock_key and its
	// renamed twin, n=7 independent runs): 25.85M-25.89M bytes, max/min =
	// 1.0014x (CV 0.06%), and 25.92M-25.98M, 1.0022x (CV 0.07%). The
	// regression they exist for, the emitter's PREWHERE split on a server
	// where move_to_prewhere resolved in, measured 35.8M-40.1M and
	// 36.8M-45.3M on the same data and server — at least 1.38x. On the
	// perf-nightly runners, over 81 gating runs (4dd9a1701 to be7f7bb58, 28
	// to 81 per line, commits that left these statements' peak in place),
	// the renamed sentinel's max-of-5 spans 24.55M-32.97M on 26.8 (1.343x),
	// 24.53M-32.64M on 26.9 (1.331x), 20.97M-27.53M on 25.9 (1.313x) and
	// 34.35M-37.45M on 24.8 (1.090x); the twin's spans 1.172x on 26.8,
	// 1.167x on 26.9, 1.128x on 24.8 and 1.003x on 25.9, which 1.20x would
	// cover, and it shares this headroom. 1.40x clears the widest with about
	// 4% to spare (1.40x / 1.343x = 1.043x), so a ceiling calibrated from the
	// lowest of those runs still clears the highest
	// (TestLabelValuesBaselineHeadroom_CoversTheRunnerSpread). That headroom
	// reaches past the low end of the split's 1.38x step, so this ceiling is a
	// backstop for other memory growth: the statement prong
	// (ServerPrewhereOn) is what separates the split on the lines where the
	// server places it.
	labelValuesBaselineHeadroom = 1.40
	// rateByRouteBaselineHeadroom (rate_by_route_matcher_stock_key): the
	// same rate query measured over 6 repeats per server when the PREWHERE
	// split was chosen (docs/clickhouse-optimizations.background.md): 54.0M-
	// 58.1M on 24.8 and 41.0M-45.2M on 26.6 under the emitter's split (1.08x
	// and 1.10x max/min), 38.7M-47.9M on 25.9 under the server's (1.24x).
	// The regressions it exists for move it by several times: the server's
	// split on 26.6 measured 296M against 40M, and an explicit PREWHERE
	// holding the matcher 696M against 58M on 24.8 and 416M against 40M on
	// 26.6 (max-of-5 each). So it keeps the conservative 1.5x (1.5x / 1.24x
	// = 1.21x cushion on the noisiest line).
	rateByRouteBaselineHeadroom = 1.50
	// instantSelectorBaselineHeadroom (instant_selector_in_order, n=7):
	// 49.5M-58.1M bytes, max/min = 1.175x (CV 5.44%), measured while the
	// engine still stamped optimize_aggregation_in_order on the selector.
	// It keeps the conservative 1.5x (1.5x / 1.175x = 1.28x cushion).
	instantSelectorBaselineHeadroom = 1.50
	// nativeQuantilesBaselineHeadroom (native_histogram_quantiles_rate, n=7
	// replays of its dispatched statement on a 2-CPU server): 143.3M-193.8M
	// bytes, max/min = 1.352x. Its memory prong is a backstop — the planning
	// prong is what separates the plan it guards — so it keeps the
	// conservative 1.5x (1.5x / 1.352x = 1.11x cushion). On the CI runners
	// its max-of-5 across separate runs of unchanged code measured
	// 212.8M-324.1M on 26.6, 192.4M-265.5M on 24.8 and 197.5M-264.6M on
	// 25.9. Its committed bounds were each set as the highest max-of-5 of
	// three separate calibration runs, the run-to-run spread a calibration
	// now samples on nightlyCalibrationRunners runners.
	nativeQuantilesBaselineHeadroom = 1.50
	// classicRangeBaselineHeadroom (classic_histogram_quantile_bare_range and
	// classic_histogram_quantile_topk_by_le) is set against v1.25.0's
	// bounds (perf-nightly calibration 50353691057, production wiring) and
	// the max-of-5 peak memory of two gating runs under the same wiring:
	// e69598e3c, the build it was set on (50388717692), and 00cd08110
	// (50388923889, measure_ref), the build #4885 measured at 3.6x-3.9x
	// v1.25.0's CPU. e69598e3c's highest over v1.25.0's is 1.10x (the topk
	// shape on 26.9: 171.7M against 155.4M; 26.8 1.09x, 25.9 0.94x), and its
	// bare shape stays at 0.6x-0.9x v1.25.0's on every line. 00cd08110's topk shape peaks at
	// 3.4x v1.25.0's on 26.8 (527.1M against 155.7M) and 3.3x on 26.9, so
	// 1.30x clears the noise and fails that build on both. It does not on
	// 25.9: v1.25.0 itself peaks at 484.4M there, and 00cd08110 at 500.3M
	// (1.03x), so 00cd08110 passes on 25.9. The topk sentinel does not run
	// on 24.8 (NotOn).
	classicRangeBaselineHeadroom = 1.30
	// countOverCountBaselineHeadroom (count_over_count_every_series):
	// max-of-5 peaks under this harness, with the server held to 3 CPUs on
	// one host. Six rounds on two 26.8 servers measured 195.0M-200.1M bytes
	// and five on one 26.9 server 181.4M-188.9M, max/min = 1.03x and 1.04x;
	// v1.25.0 measured 194.3M-201.3M over five on 26.8. With
	// enable_adaptive_aggregator=0 on the statement it peaks at 329.1M and
	// 330.2M on 26.8 and 306.2M on 26.9, at least 1.62x the highest round
	// without the setting; with the metric name a String constant at 410.6M
	// and 412.3M, and 407.1M, at least 2.05x. So 1.30x clears the noise and
	// both defects exceed the ceiling.
	countOverCountBaselineHeadroom = 1.30
)

// queryRangePath is the Prometheus range-query endpoint most sentinels ask.
const queryRangePath = "/api/v1/query_range"

// The classic range sentinels' slice of the sample: one real, scrubbed
// http_route of histogramMetric, which carries 498 of the sample's 3,677
// histogram series, over the quarter hour from 09:05 at a one-minute step.
// The window is sized by what v1.25.0 does with the topk shape over this
// route. Over the full hour its range-window fanout (about 3.9M rows, the
// route's bucket samples times the five steps each [5m] window spans) passes
// the 2.8M-row bound it refuses at (chsql's maxRateWindowFanoutRows). Over
// the half hour it answers, at a peak of 713M-889M bytes across four runners'
// five rounds each per line (25.9, 26.8, 26.9): so close to the 1 GiB cap
// that the committed ceiling clamps to the cap-relative one and no headroom
// is left above the noise. The quarter hour keeps both prongs live.
const scrubbedHistogramRoute = "scrubbed-d6ebec5ffeda"

var (
	classicRangeWindowStart = time.Date(2026, 8, 18, 9, 5, 0, 0, time.UTC)
	classicRangeWindowEnd   = time.Date(2026, 8, 18, 9, 20, 0, 0, time.UTC)
)

// classicTopKKeepsEverySeries is the K of the topk-by-le sentinel: at or
// above the 498 series the route selects, so every series of every (le,
// step) partition is kept and ranked, the K = 1000 #4885 measured.
const classicTopKKeepsEverySeries = 1000

// Sentinel describes one real-data query the nightly harness issues and the
// construct family it exercises. Unlike test/perf/smoke's fixed 3-sentinel
// set (each calibrated to trip one specific memory-bounding mechanism on
// synthetic data), these run the REAL captured 2026-08-18 sample and cover
// construct families the smoke tier doesn't reach at all: a CLASSIC
// histogram_quantile (the sample data is classic-bucket, not exponential —
// exercising the bucket-rate arrayJoin fan-out issue #2408 investigated,
// which the smoke tier's native-histogram sentinel never touches), a plain
// counter rate, a Gauge aggregation (no smoke-tier coverage of this signal
// type at all), and a cross-series error-ratio shape.
type Sentinel struct {
	Name   string
	Family string
	Path   string
	Params func(start, end time.Time) url.Values
	// ExpectedStatus is the HTTP status this sentinel's query is expected
	// to return at real production cardinality. http.StatusOK for every
	// sentinel except the two #2429 found: at this sample's real series
	// count and the shared anchor grid below, a plain
	// `sum by()(rate(...))`-shaped query genuinely exceeds
	// internal/chsql's rate-window fanout resource bound by design — the
	// fix's own point was turning that from a silent OOM into a clean,
	// deliberate rejection, not making the underlying cost disappear. The
	// gate (PR B) asserts on THIS field so a status-class change either
	// direction — the bound silently breaking (OOM risk returns) or
	// silently over-broadening (a legitimate query starts being rejected)
	// — is itself the regression signal, not just a missed memory ceiling.
	ExpectedStatus int
	// ExpectedErrorSubstring, populated only when ExpectedStatus != 200,
	// is the response body substring proving THIS SPECIFIC guard fired —
	// not some unrelated failure that happens to share the status code.
	ExpectedErrorSubstring string
	// WindowStart / WindowEnd / Step, when WindowStart is non-zero,
	// override the shared sampleWindowStart / sampleWindowEnd / sentinelStep
	// for THIS sentinel only — see classic_histogram_quantile_by_route's own
	// comment for why one sentinel needs a narrower window than the other
	// three's shared production-representative one.
	WindowStart time.Time
	WindowEnd   time.Time
	Step        time.Duration
	// BaselineHeadroom is this sentinel's own committed-ceiling multiplier
	// against the max-of-N calibration measurement — the NOMINAL multiple,
	// before committedCeilingBytes clamps it to nightlyCapCeilingBytes; a
	// sentinel close to the absolute ceiling ends up with less. See the
	// *BaselineHeadroom constants above for the real, independent-process
	// noise data each value is calibrated against, and why a single
	// package-wide multiplier does not fit all four sentinels.
	BaselineHeadroom float64
	// Deployment is the tables, and the strategies resolved from them, the
	// request reads. The zero value is the metrics tables cerberus
	// provisions under their default names.
	Deployment Deployment
	// QuerySettings are ClickHouse settings stamped on every request of this
	// sentinel (chclient.WithQuerySetting), on top of the ones the
	// production wiring stamps.
	QuerySettings map[string]any
	// PlanningPeer, when set, is the request parameters of the sentinel's
	// planning peer: a query over the same data whose statement plans in a
	// comparable time. The planning prong requires the time ClickHouse takes
	// to plan the sentinel's dispatched statement (EXPLAIN PIPELINE of its
	// text and settings, read back from system.query_log) to stay within a fixed
	// multiple of the time it takes to plan the peer's. It is the check for a
	// mechanism whose cost is planning time, which peak memory does not
	// measure; the ratio cancels the speed of the host running it.
	PlanningPeer func(start, end time.Time) url.Values
	// NotOn names the ClickHouse release lines ("major.minor") of
	// perf-nightly.yml's matrix this sentinel is not part of the set of, each
	// with the reason: a construct whose feature floors above that server, or
	// a server defect tracked by the issue the reason cites. The sentinel set
	// of a line is SentinelsFor(line); nightly-baseline.json carries a bound
	// for exactly that set.
	NotOn map[string]string
	// ServerPrewhereOn names the ClickHouse release lines ("major.minor")
	// nightly-baseline.json calibrates on which the statement cerberus
	// dispatched for this sentinel, read back from system.query_log, must
	// carry no explicit PREWHERE clause (carriesExplicitPrewhere): the lines
	// where move_to_prewhere resolves in under "auto", so the server's own
	// optimize_move_to_prewhere places the split. It is the check for a
	// split whose cost the memory prong cannot tell from run-to-run noise.
	// The lines are written out rather than taken from the strategies the
	// handler resolved at run time, so a probe or resolution that stops
	// leaving the split to the server on those lines turns the check red
	// instead of switching it off; TestSentinels_ServerPrewhereOnLines pins
	// them against the registry's AutoRange.
	ServerPrewhereOn []string
	// WantSettings names ClickHouse settings the statement cerberus
	// dispatched for this sentinel must carry, read back from
	// system.query_log, on every server at or past each entry's Since line.
	// It is the check for a stamp the sentinel's peak depends on: a stamp
	// that stops reaching the statement raises the peak only as far as the
	// server's own default allows, which a committed ceiling calibrated with
	// headroom can miss.
	WantSettings []WantSetting
	// AbsentQuerySettings names ClickHouse settings the statement cerberus
	// dispatched for this sentinel must not carry, read back like
	// WantSettings on every server: the check for a stamp the engine
	// withholds because this shape costs more with it.
	AbsentQuerySettings []string
}

// WantSetting is one setting a sentinel's dispatched statement must carry:
// Name with Value, as system.query_log's Settings map renders it, on a server
// whose release line is Since or later.
type WantSetting struct {
	Name  string
	Value string
	Since chopt.Version
}

// WantedOn is the subset of s.WantSettings a server on release line applies.
func (s Sentinel) WantedOn(line chopt.Version) []WantSetting {
	var out []WantSetting
	for _, w := range s.WantSettings {
		if line.AtLeast(w.Since) {
			out = append(out, w)
		}
	}
	return out
}

// serverPrewhereLines are the release lines nightly-baseline.json calibrates
// on which move_to_prewhere resolves in under "auto" (chopt's
// FeatureMoveToPrewhere AutoRange).
var serverPrewhereLines = []string{"25.9"}

// quotedSQL matches a statement's single-quoted literals and its backtick-
// and double-quoted identifiers, whose text is no clause of the statement.
var quotedSQL = regexp.MustCompile("'(?:[^'\\\\]|\\\\.)*'|`[^`]*`|\"[^\"]*\"")

// prewhereKeyword matches the PREWHERE keyword as a whole word.
var prewhereKeyword = regexp.MustCompile(`(?i)\bPREWHERE\b`)

// carriesExplicitPrewhere reports whether statement writes a PREWHERE
// clause, outside its quoted literals and identifiers.
func carriesExplicitPrewhere(statement string) bool {
	return prewhereKeyword.MatchString(quotedSQL.ReplaceAllString(statement, ""))
}

// histogramAdaptiveAggregatorOff is the stamp
// chopt.FeatureHistogramAdaptiveAggregatorOff puts on a statement whose sample
// reductions are all per-series windows, one of them at least staging rows in
// the adaptive aggregator. A range query's latest-sample window stages none, so
// pod_status_reason_gauge does not want it. Its line is written out rather than
// read from the registry, so a floor that drifts upward fails here instead of
// moving the check with it. Without it the sentinels' peaks depend on whether
// the server remembers the statement's group count: measured on 26.8.36.3,
// the classic by-route quantile peaks at 541 MiB on a first run and 200 MiB
// on a repeat, and at 210 MiB on a first run with the stamp.
var histogramAdaptiveAggregatorOff = WantSetting{
	Name:  settingEnableAdaptiveAggregator,
	Value: "0",
	Since: chopt.Version{Major: 26, Minor: 8},
}

// settingEnableAdaptiveAggregator is the setting histogramAdaptiveAggregatorOff
// stamps, and the one a plan with many groups above its window goes without.
const settingEnableAdaptiveAggregator = "enable_adaptive_aggregator"

// SentinelsFor is the sentinel set of ClickHouse release line version: every
// sentinel whose NotOn does not name it.
func SentinelsFor(version string) []Sentinel {
	set := make([]Sentinel, 0, len(Sentinels))
	for _, s := range Sentinels {
		if _, out := s.NotOn[version]; !out {
			set = append(set, s)
		}
	}
	return set
}

// Deployment names the metrics tables a sentinel's request reads. Each one
// is served by its own prom handler, wired as cmd/cerberus wires one: the
// SchemaStrategies the boot requirements check resolves from those tables,
// with the server facts the resolved optimizations decide
// (choptwire.SetServerStrategies).
type Deployment int

const (
	// DeploymentProvisioned is the four metrics tables cerberus provisions,
	// in the default database under their default names.
	DeploymentProvisioned Deployment = iota
	// DeploymentStockKey is the same tables as the OpenTelemetry exporter
	// v0.157 creates them — its ServiceName-first sorting key and DateTime
	// timestamps — in database stockKeyDB under their default names.
	DeploymentStockKey
	// DeploymentStockKeyRenamed is DeploymentStockKey's tables under the
	// non-default names stockKeyRenamedTables gives them, in database
	// stockKeyRenamedDB.
	DeploymentStockKeyRenamed
	// DeploymentNativeRateOff is DeploymentProvisioned's tables read by a
	// cerberus whose native rate path is pinned off
	// (CERBERUS_EXPERIMENTAL_TS_GRID_RANGE=false under auto): the boot wiring
	// lowers every range function through its fan-out impl on every server,
	// as it does on its own below 25.9.
	DeploymentNativeRateOff
)

// The databases the stock-keyed deployments live in.
const (
	stockKeyDB        = "stock_key"
	stockKeyRenamedDB = "stock_key_renamed"
)

// stockKeyRenamedTables maps each metrics table of DeploymentStockKey to its
// name in DeploymentStockKeyRenamed.
var stockKeyRenamedTables = map[string]string{
	"otel_metrics_gauge":                 "metrics_gauge_v2",
	"otel_metrics_sum":                   "metrics_sum_v2",
	"otel_metrics_histogram":             "metrics_histogram_v2",
	"otel_metrics_exponential_histogram": "metrics_exp_histogram_v2",
}

// settingUseQueryConditionCache switches ClickHouse's query condition cache
// off on a sentinel whose peak memory would otherwise depend on what earlier
// repeats left in it.
const settingUseQueryConditionCache = "use_query_condition_cache"

// The settings count_over_count_every_series fixes so that its peak is the
// statement's own. The server remembers the group count of a statement it has
// run and sizes the next run's tables by it, which a dashboard's moving window
// does not get; each thread aggregates into a table of its own, so the peak
// follows the host's core count; and a thread accounts its memory only past
// max_untracked_memory.
const (
	settingCollectAggregationStats = "collect_hash_table_stats_during_aggregation"
	settingMaxThreads              = "max_threads"
	settingMaxUntrackedMemory      = "max_untracked_memory"
)

// countOverCountThreads is the max_threads count_over_count_every_series runs
// with: the core count of the perf-nightly runners.
const countOverCountThreads = 4

// The sample slice the label-matcher sentinels read: one real, scrubbed
// method value of sumMetric over the last five minutes before 12:30, a span
// the captured day covers without a gap.
const scrubbedMethod = "scrubbed-0cf008d48ef1"

var (
	matcherWindowStart = time.Date(2026, 8, 18, 12, 25, 0, 0, time.UTC)
	matcherWindowEnd   = time.Date(2026, 8, 18, 12, 30, 0, 0, time.UTC)
)

// Sentinels is PR A's "prove the mechanism, print the numbers" corpus — no
// baseline/gate yet (see realch_perfnightly_integration_test.go's doc
// comment). PR B calibrates a committed baseline from real numbers these
// produce, the same task-4 methodology test/perf/smoke's own PR followed.
var Sentinels = []Sentinel{
	{
		// Params MUST include `le` in the by(...) clause and query the
		// `_bucket` series — histogramAggShapeLowerable (internal/promql/
		// histogram_quantile.go) only recognizes the classic-bucket
		// aggregation shape `<agg> by (le, ...) (<fn>(<bucket_selector>
		// [range]))`; a by-clause omitting `le`, or a selector missing the
		// `_bucket` suffix, resolves to an entirely different (and here,
		// unintended) ordinary-float-bucket/Gauge-Sum companion-column
		// fallback instead — silently never reaching RangeBucketFanout /
		// RangeBucketGridNative at all, which defeated this sentinel's whole
		// purpose until this fix (see the PR that added this comment).
		//
		// WindowStart/WindowEnd/Step deliberately narrow this ONE sentinel's
		// window instead of sharing the other three's ~4h20m/1m production
		// window: at that full window this query genuinely reaches
		// chplan.RangeBucketGridNative (confirmed via this harness's own
		// "ts_grid_histogram enabled=true" boot log against a real
		// ClickHouse 25.9+) but runs all the way to a genuine ClickHouse
		// MEMORY_LIMIT_EXCEEDED abort at ~99.9% of the memory cap — unlike
		// RangeBucketFanout, the native path has no resource-bound guard of
		// its own yet (internal/chsql/lwr_fanout_bound.go's guard is wired
		// only into RangeBucketFanout's collapse; tracked as issue #2486).
		// A near-cap abort is real signal but a DIFFERENT one than this
		// sentinel exists to produce: #2408's own cost story is 71% of
		// ClickHouse CPU on a query that SUCCEEDS, and #2429/error_ratio's
		// own precedent for an "expected 422" sentinel is a CHEAP guard
		// rejection (~2s at 16-22% of cap), not a near-cap abort — baking a
		// near-cap OOM in as "the expected, passing behavior" here would
		// mask #2486 rather than measure #2408.
		//
		// The window below (5 anchors) is the calibration sweep's safest
		// pick, not merely the largest that happens to succeed: memory grows
		// steeply non-linearly with anchor count for this shape (real,
		// same-series-cardinality measurements against this sample: 5
		// anchors -> 43.1% of cap, 10 -> 53.9%, 20 -> 72.4%, 60 -> genuine
		// MEMORY_LIMIT_EXCEEDED) — itself further evidence for #2486, since
		// even a modest ~20-minute panel already sits uncomfortably close to
		// the cap. 5 anchors leaves ~20 points of margin under
		// nightlyMemoryCapFraction even after the committed baseline's own
		// 1.5x headroom, which the 10- and 20-anchor points do not.
		Name:             "classic_histogram_quantile_by_route",
		Family:           "histogram_quantile over a classic (bucket/bounds) histogram — issue #2408's arrayJoin bucket-rate fan-out",
		Path:             queryRangePath,
		ExpectedStatus:   http.StatusOK,
		WindowStart:      time.Date(2026, 8, 18, 9, 5, 0, 0, time.UTC),
		WindowEnd:        time.Date(2026, 8, 18, 9, 10, 0, 0, time.UTC),
		Step:             time.Minute,
		BaselineHeadroom: histogramBaselineHeadroom,
		WantSettings:     []WantSetting{histogramAdaptiveAggregatorOff},
		NotOn: map[string]string{
			"24.8": "the native classic-histogram grid this sentinel measures (chopt ts_grid_histogram) floors at 25.9; " +
				"on 24.8 the fan-out lowering's collapsed-payload resource bound rejects this window by design (" +
				"chsql.RangeBucketFanoutGroupBudgetMessage)",
		},
		Params: func(start, end time.Time) url.Values {
			return url.Values{
				"query": {`histogram_quantile(0.95, sum by (http_route, le) (rate(` + histogramMetric + `_bucket[5m])))`},
			}
		},
	},
	{
		// Real numbers from this exact sentinel against the committed sample
		// data: 99.8% of the 1 GiB cap at 3,741 series / 260 steps under the
		// original (unfixed) engine — despite applySpillSettings' always-on
		// spill, which should have converted this into a slower disk spill
		// rather than an OOM abort. Filed and fixed as issue #2429: at this
		// scale the query is genuinely too expensive to serve safely, so
		// internal/chsql's rate-window fanout resource bound now rejects it
		// cleanly (422) rather than letting ClickHouse OOM. That rejection
		// IS this sentinel's expected, correct outcome at real production
		// cardinality — a regression here is either the bound silently
		// breaking (status flips back toward an OOM) or the query starting
		// to succeed at a genuinely unsafe scale, not "still 422".
		Name:                   "request_rate_by_method",
		Family:                 "plain counter rate() + sum by() — baseline construct, no histogram/gauge machinery",
		Path:                   queryRangePath,
		ExpectedStatus:         http.StatusUnprocessableEntity,
		ExpectedErrorSubstring: chsql.RateWindowFanoutBudgetMessage,
		BaselineHeadroom:       requestRateBaselineHeadroom,
		// The #2429 bound sits on the fan-out rate lowering, which production
		// takes only where the native rate path is off.
		Deployment: DeploymentNativeRateOff,
		Params: func(start, end time.Time) url.Values {
			return url.Values{
				"query": {`sum by (method) (rate(` + sumMetric + `[5m]))`},
			}
		},
	},
	{
		Name:             "pod_status_reason_gauge",
		Family:           "Gauge aggregation — signal type the smoke tier has zero coverage of",
		Path:             queryRangePath,
		ExpectedStatus:   http.StatusOK,
		BaselineHeadroom: gaugeBaselineHeadroom,
		Params: func(start, end time.Time) url.Values {
			return url.Values{
				"query": {`sum by (reason) (` + gaugeMetric + `)`},
			}
		},
	},
	{
		// scrubbedRareStatusClass is one real status_class value from the
		// sample (the rarest of its 4 distinct values, 360 of 1,338,836
		// rows) — the scrub pipeline (#2411) pseudonymizes every Attribute
		// VALUE, not just identifier-bearing keys, so "5xx"-style literal
		// filtering is not meaningful against this data; any real distinct
		// value exercises the identical filtered-numerator-over-denominator
		// construct this sentinel targets. Also hits (and, post-#2429-fix,
		// is correctly rejected by) the same rate-window fanout bound as
		// request_rate_by_method above — see its comment.
		Name:                   "error_ratio_by_namespace",
		Family:                 "cross-series ratio (error-rate shape) — two independent rate() aggregations divided, a common real-world PromQL construct absent from the smoke tier entirely",
		Path:                   queryRangePath,
		ExpectedStatus:         http.StatusUnprocessableEntity,
		ExpectedErrorSubstring: chsql.RateWindowFanoutBudgetMessage,
		BaselineHeadroom:       errorRatioBaselineHeadroom,
		// The #2429 bound sits on the fan-out rate lowering, which production
		// takes only where the native rate path is off.
		Deployment: DeploymentNativeRateOff,
		Params: func(start, end time.Time) url.Values {
			return url.Values{
				"query": {
					`sum by (k8s_namespace_name) (rate(` + sumMetric + `{status_class="` + scrubbedRareStatusClass + `"}[5m]))` +
						` / sum by (k8s_namespace_name) (rate(` + sumMetric + `[5m]))`,
				},
			}
		},
	},
	{
		// nativeHistogramMetric (loader.go) is DERIVED, not captured: the
		// real production sample this whole package's data was scrubbed
		// from only ever emits classic-bucket histograms (see loader.go's
		// loadNativeHistogramFromClassicSample doc comment), so there is no
		// real exponential-histogram sample to load. This sentinel carries
		// the same real 3,741-series cardinality and real per-series sample
		// cadence as classic_histogram_quantile_by_route, just re-bucketed
		// into an OTel exponential layout — the point is exercising
		// internal/chsql/histogram_quantile_native.go's merge/cumsum
		// machinery at real production scale, which no other lane (smoke's
		// own native-histogram sentinel is CI-fixture scale, see
		// test/perf/smoke/seed.go) reaches today.
		//
		// Params deliberately does NOT wrap nativeHistogramMetric in a
		// `sum by(...)(...)` aggregation the way the other by-route/by-method
		// sentinels do. Measured directly against this exact derived data: a
		// plain `sum by (http_route) (nativeHistogramMetric)` — even with NO
		// rate()/window wrapper at all, at a SINGLE query anchor — genuinely
		// exceeds the 1 GiB ClickHouse memory cap
		// (MEMORY_LIMIT_EXCEEDED, not a clean chsql-level rejection): the
		// native-histogram merge path has no resource-bound guard of its own
		// yet (unlike RangeBucketFanout's #2429 fix), tracked as issue #2490.
		// The bare per-series shape here — one `histogram_quantile` per
		// original series, no cross-series merge — is a real,
		// currently-lowerable PromQL construct (see
		// test/spec/promql/histogram_quantile_native_range.txtar) that still
		// exercises the SAME native quantile machinery (cum/revcum bucket
		// walk over each series' own, now-fixed-layout — see loader.go —
		// PositiveBucketCounts) at real per-series scale, without tripping
		// the separately-tracked aggregation gap.
		//
		// WindowStart/WindowEnd/Step mirror
		// classic_histogram_quantile_by_route's own narrowed window rather
		// than the other three sentinels' shared ~4h20m/1m production
		// window, calibrated the same way — a real sweep against this exact
		// derived data at increasing anchor counts (max-of-5 measurements,
		// same nightlySentinelRepeats this harness always uses):
		// 5 anchors -> 23.8% of cap, 10 -> 45.9%, 15 -> 75.4% — steeply
		// non-linear, the same shape classic_histogram_quantile_by_route's
		// own sweep found. 15 anchors already breaches safe headroom margin
		// (75.4% * nightlyBaselineHeadroom's 1.5x = 113%, over the cap
		// outright — PRONG (b) would have to clamp to the absolute ceiling
		// and so never actually gate, the same failure mode
		// pod_status_reason_gauge's own comment in
		// realch_perfnightly_integration_test.go warns against). 10 anchors
		// is the sweep's safest pick that still meaningfully stresses
		// ClickHouse: real margin (45.9% * 1.5 = 68.85%, ~16 points under
		// nightlyMemoryCapFraction) while processing double
		// classic_histogram_quantile_by_route's own 5-anchor window. The
		// committed ceiling in nightly-baseline.json comes from its own
		// separate calibration capture (~46-47% of cap) — normal max-of-5
		// run-to-run variance from this sweep's own 45.9%, not a different
		// window or query shape.
		Name:             "classic_native_histogram_derived",
		Family:           "histogram_quantile over a DERIVED exponential histogram — same real cardinality/cadence as the classic sentinel above, re-bucketed (see loader.go)",
		Path:             queryRangePath,
		ExpectedStatus:   http.StatusOK,
		BaselineHeadroom: nativeHistogramBaselineHeadroom,
		WindowStart:      time.Date(2026, 8, 18, 9, 5, 0, 0, time.UTC),
		WindowEnd:        time.Date(2026, 8, 18, 9, 14, 0, 0, time.UTC),
		Step:             time.Minute,
		Params: func(start, end time.Time) url.Values {
			return url.Values{
				"query": {`histogram_quantile(0.95, ` + nativeHistogramMetric + `)`},
			}
		},
	},
	{
		// The plural native quantile over a rate()-folded native histogram,
		// the shape a Grafana panel asking for several quantiles issues. Its
		// statement must plan in about the time the single-phi quantile over
		// the same input plans in (PlanningPeer): it reaches the same
		// merge/window-fold machinery, so the engine must dispatch it with the
		// same settings. Dispatched without the native-histogram analyzer fix,
		// it planned for about 110 s on this data against about 2.5 s for the
		// single-phi peer, while its peak memory stayed within the noise of the
		// fixed plan's — so peak memory alone cannot see the regression.
		//
		// An instant query: the range form over this window is rejected by the
		// histogram window fold's collapsed-payload resource bound before it
		// plans the quantile at all.
		Name:             "native_histogram_quantiles_rate",
		Family:           "histogram_quantiles over rate() of a DERIVED exponential histogram — planning cost of the plural native quantile",
		Path:             "/api/v1/query",
		ExpectedStatus:   http.StatusOK,
		BaselineHeadroom: nativeQuantilesBaselineHeadroom,
		WantSettings:     []WantSetting{histogramAdaptiveAggregatorOff},
		WindowStart:      time.Date(2026, 8, 18, 9, 14, 0, 0, time.UTC),
		WindowEnd:        time.Date(2026, 8, 18, 9, 14, 0, 0, time.UTC),
		Params: func(start, end time.Time) url.Values {
			return url.Values{
				"query": {`histogram_quantiles(sum by (http_route) (rate(` + nativeHistogramMetric + `[5m])), "quantile", 0.5, 0.9, 0.95)`},
			}
		},
		PlanningPeer: func(start, end time.Time) url.Values {
			return url.Values{
				"query": {`histogram_quantile(0.95, sum by (http_route) (rate(` + nativeHistogramMetric + `[5m])))`},
			}
		},
	},
	{
		// The label-values read of one metric under a label matcher, against
		// the exporter's own sorting key. The emitter's PREWHERE split keeps
		// only the metric-name filter in PREWHERE and switches off the
		// server's move of the matcher and the time bounds, so every row of
		// the metric's granules is read with its attribute maps; where
		// move_to_prewhere is resolved in, the server's split filters first.
		Name:             "label_values_matcher_stock_key",
		Family:           "label values under a matcher on the exporter's sorting key — the PREWHERE/WHERE split of a filtered scan",
		Path:             "/api/v1/label/http_route/values",
		ExpectedStatus:   http.StatusOK,
		WindowStart:      matcherWindowStart,
		WindowEnd:        matcherWindowEnd,
		Step:             time.Minute,
		BaselineHeadroom: labelValuesBaselineHeadroom,
		Deployment:       DeploymentStockKey,
		QuerySettings:    map[string]any{settingUseQueryConditionCache: 0},
		ServerPrewhereOn: serverPrewhereLines,
		Params: func(start, end time.Time) url.Values {
			return url.Values{"match[]": {sumMetric + `{method="` + scrubbedMethod + `"}`}}
		},
	},
	{
		// label_values_matcher_stock_key over the same tables under
		// non-default names, whose shape the emitter reads from the deployed
		// tables rather than from the default names it knows.
		Name:             "label_values_matcher_stock_key_renamed",
		Family:           "label values under a matcher on renamed exporter-keyed tables — the PREWHERE/WHERE split of a filtered scan",
		Path:             "/api/v1/label/http_route/values",
		ExpectedStatus:   http.StatusOK,
		WindowStart:      matcherWindowStart,
		WindowEnd:        matcherWindowEnd,
		Step:             time.Minute,
		BaselineHeadroom: labelValuesBaselineHeadroom,
		Deployment:       DeploymentStockKeyRenamed,
		QuerySettings:    map[string]any{settingUseQueryConditionCache: 0},
		ServerPrewhereOn: serverPrewhereLines,
		Params: func(start, end time.Time) url.Values {
			return url.Values{"match[]": {sumMetric + `{method="` + scrubbedMethod + `"}`}}
		},
	},
	{
		// The rate of one metric under a label matcher, grouped by a label,
		// against the exporter's own sorting key. On a server where
		// move_to_prewhere is not resolved in, the emitter's PREWHERE split
		// keeps the metric-name filter in PREWHERE and the matcher and the
		// time bounds the range window pushes down in WHERE; the server's own
		// split there orders the matcher's map read first (from 26.2), and a
		// PREWHERE holding the matcher and the time bounds evaluates them on
		// every row of the metric's granules — each several times the peak
		// memory of the emitter's split.
		Name:             "rate_by_route_matcher_stock_key",
		Family:           "rate() by a label under a matcher on the exporter's sorting key — the explicit PREWHERE/WHERE split of a range-window scan",
		Path:             queryRangePath,
		ExpectedStatus:   http.StatusOK,
		WindowStart:      matcherWindowStart,
		WindowEnd:        matcherWindowEnd,
		Step:             time.Minute,
		BaselineHeadroom: rateByRouteBaselineHeadroom,
		Deployment:       DeploymentStockKey,
		QuerySettings:    map[string]any{settingUseQueryConditionCache: 0},
		Params: func(start, end time.Time) url.Values {
			return url.Values{"query": {`sum by (http_route) (rate(` + sumMetric + `{method="` + scrubbedMethod + `"}[5m]))`}}
		},
	},
	{
		// An instant selector's lookback groups by MetricName, read from the
		// stored column, and by the Attributes the label-normalisation
		// Project rebuilds: resource attributes merged in, keys sanitised,
		// service_name added. The rebuilt Attributes is not the stored
		// column the sorting key orders by, so the GROUP BY is not a
		// sorting-key prefix and the engine does not stamp
		// optimize_aggregation_in_order. The sentinel gates the selection's
		// peak memory on cerberus's sorting key.
		Name:             "instant_selector_in_order",
		Family:           "instant selector on cerberus's sorting key — GROUP BY MetricName and the rebuilt Attributes",
		Path:             "/api/v1/query",
		ExpectedStatus:   http.StatusOK,
		WindowStart:      matcherWindowEnd,
		WindowEnd:        matcherWindowEnd,
		BaselineHeadroom: instantSelectorBaselineHeadroom,
		QuerySettings:    map[string]any{settingUseQueryConditionCache: 0},
		Params: func(start, end time.Time) url.Values {
			return url.Values{"query": {sumMetric}}
		},
	},
	{
		// A range histogram_quantile straight over the classic bucket
		// series, with no rate() and no aggregation: each step reads every
		// selected series' latest bucket sample and folds its ladder. The
		// cost #4887 records for this shape grew between v1.25.0 and main
		// without any sentinel measuring it.
		Name:             "classic_histogram_quantile_bare_range",
		Family:           "range histogram_quantile over a bare classic bucket selector — the per-step ladder over each series' latest bucket sample",
		Path:             queryRangePath,
		ExpectedStatus:   http.StatusOK,
		WindowStart:      classicRangeWindowStart,
		WindowEnd:        classicRangeWindowEnd,
		Step:             time.Minute,
		BaselineHeadroom: classicRangeBaselineHeadroom,
		Params: func(start, end time.Time) url.Values {
			return url.Values{"query": {`histogram_quantile(0.5, ` + histogramMetric + `_bucket{http_route="` + scrubbedHistogramRoute + `"})`}}
		},
	},
	{
		// A range histogram_quantile over topk by (le) whose K keeps every
		// series of each partition (#4885): the range topk ranks the whole
		// partition at every step and breaks its ties in a deterministic
		// series order, which is where the regressed form kept every
		// series' labels in each step's sorted array.
		Name:             "classic_histogram_quantile_topk_by_le",
		Family:           "range histogram_quantile over topk by (le) with K at or above the series count — the range topk's per-step ranking and tie order",
		Path:             queryRangePath,
		ExpectedStatus:   http.StatusOK,
		WindowStart:      classicRangeWindowStart,
		WindowEnd:        classicRangeWindowEnd,
		Step:             time.Minute,
		BaselineHeadroom: classicRangeBaselineHeadroom,
		NotOn: map[string]string{
			"24.8": "the native classic-histogram grid floors at 25.9; on 24.8 the fan-out lowering's collapsed-payload " +
				"resource bound rejects this window by design (chsql.RangeBucketFanoutGroupBudgetMessage)",
		},
		Params: func(start, end time.Time) url.Values {
			return url.Values{"query": {`histogram_quantile(0.9, topk by (le) (` + strconv.Itoa(classicTopKKeepsEverySeries) +
				`, rate(` + histogramMetric + `_bucket{http_route="` + scrubbedHistogramRoute + `"}[5m])))`}}
		},
	},
	{
		// An aggregate over an aggregate that keeps a group per series and
		// step, over a latest-sample window (#5196). On 26.8 the engine leaves
		// such a plan's groups to the adaptive aggregator
		// (planShapeFacts.wideWindowReduction): with
		// enable_adaptive_aggregator=0 on the statement each thread holds its
		// own table of them. The window beneath must then stay out of the
		// aggregator by its LowCardinality metric name (internal/promql's
		// seriesNameExpr): over a String constant it stages the window's rows.
		// gaugeMetric has an underscore, so its selector covers several stored
		// spellings and reads the name as a constant.
		//
		// The query groups by every label that tells the sample's 7,024 series
		// apart, over the shared window: at 80 of its 260 steps the stamp costs
		// 1.2x, not 1.6x. The ceiling catches both defects;
		// AbsentQuerySettings names the first one.
		Name:             "count_over_count_every_series",
		Family:           "count over a count by every series label — the groups kept above a latest-sample window, and the window's own",
		Path:             queryRangePath,
		ExpectedStatus:   http.StatusOK,
		BaselineHeadroom: countOverCountBaselineHeadroom,
		QuerySettings: map[string]any{
			settingCollectAggregationStats: 0,
			settingMaxThreads:              countOverCountThreads,
			settingMaxUntrackedMemory:      0,
		},
		AbsentQuerySettings: []string{settingEnableAdaptiveAggregator},
		NotOn: map[string]string{
			"24.8": "the adaptive aggregator arrived in 26.8",
			"25.9": "the adaptive aggregator arrived in 26.8",
		},
		Params: func(start, end time.Time) url.Values {
			return url.Values{"query": {`count(count by (namespace, pod, uid, reason) (` + gaugeMetric + `))`}}
		},
	},
}
