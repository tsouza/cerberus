// Package telemetry owns cerberus's self-observability instruments — the
// OpenTelemetry counters and histograms that report how many queries are
// flowing through the gateway, how long each pipeline stage takes, and
// how much ClickHouse work each query did.
//
// Spans (per-request, owned by cerbtrace) and metrics (this package)
// are complementary: spans tell a per-request story (one trace per query),
// metrics aggregate the same events into cheap dashboard-friendly
// counters / histograms. The two sets share their attribute namespace
// (`cerberus.*`) so dashboards can pivot on the same fields.
//
// All instruments are created lazily on first call to Instruments(), so
// the package is safe to import from anywhere without paying a startup
// cost. Tests can install their own MeterProvider via
// otel.SetMeterProvider before the first call; subsequent calls reuse
// the cached instruments built off whichever provider was active at the
// first call. For test isolation use Reset() to drop the cache.
package telemetry

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
)

// meterName is the instrumentation-scope identifier stamped on every
// metric this package records. Matches the package import path so the
// scope is greppable across cerberus's instruments.
const meterName = "github.com/tsouza/cerberus/internal/telemetry"

// Attribute keys shared with cerbtrace so dashboards pivot on the same
// names whether the source is a span attribute or a metric label.
const (
	// AttrQL is the query language: "promql", "logql", or "traceql".
	AttrQL = attribute.Key("cerberus.ql")
	// AttrRoute is the matched http.ServeMux pattern — e.g.
	// "GET /api/v1/query". Cardinality is bounded by the route set.
	AttrRoute = attribute.Key("cerberus.route")
	// AttrResult is "ok" or "error" — handler outcome bucket.
	AttrResult = attribute.Key("result")
	// AttrStage is the pipeline stage: parse / lower / optimize /
	// emit / execute. Cardinality is fixed at five.
	AttrStage = attribute.Key("stage")
	// AttrOptimizerBatch names an optimizer batch (optimizer.Batch.Name).
	// Cardinality is bounded by the Default() driver's batch list.
	AttrOptimizerBatch = attribute.Key("cerberus.optimizer_batch")
	// AttrReason labels a decline/skip event with the specific gate that
	// declined it (see RouteMemoDecline* below). Bare, not cerberus.* —
	// internal-only, not mirrored on any cerbtrace span attribute.
	AttrReason = attribute.Key("reason")
	// AttrRouteChoice is "a" or "b" — which route a memo-tracked dispatch
	// resolved to success on. Distinct from AttrRoute (the matched
	// http.ServeMux pattern): same English word, unrelated concept.
	AttrRouteChoice = attribute.Key("cerberus.route_choice")
	// AttrErrorReason is the closed failure classification of a query —
	// one of the Reason* constants. "none" on a successful query, so the
	// label set is identical across ok and error series. Cardinality is
	// fixed by the enum; a raw error string never lands here.
	AttrErrorReason = attribute.Key("cerberus.error_reason")
	// AttrStatusClass is the HTTP status family of the response —
	// "2xx" / "4xx" / "5xx" (see StatusClass* constants). Bounded by
	// construction: derived from the status code's family, never from
	// the code itself.
	AttrStatusClass = attribute.Key("cerberus.status_class")
	// AttrActualsSource is which capture path (issue #2789) produced an
	// actuals observation — "packet" (native-protocol progress/
	// ProfileEvents, the fast path) or "query_log" (the batch/fallback
	// path). Bounded by construction: mirrors actuals.Source.String()'s own
	// closed two-value vocabulary, never a raw string.
	AttrActualsSource = attribute.Key("cerberus.actuals_source")
)

// RouteMemoDecline label values for AttrReason on RouteMemoHitSkippedTotal —
// one per real decline branch the failure-driven route memo wiring
// distinguishes in internal/engine/route_memo_wiring.go. Do not add a value
// here that isn't backed by an actual branch condition in that file.
const (
	// RouteMemoDeclineNotEligible is deriveRouteMemoDispatch's
	// Solver.Eligible verdict coming back false at dispatch time.
	RouteMemoDeclineNotEligible = "not-eligible"
	// RouteMemoDeclineNotFresh is freshEnoughForRouteMemo rejecting a
	// request whose End has not aged past the live-edge margin.
	RouteMemoDeclineNotFresh = "not-fresh"
	// RouteMemoDeclineNoPreferB is Memo.Lookup returning a state other
	// than PreferB — there is no live verdict to memo-hit on.
	RouteMemoDeclineNoPreferB = "no-preferb"
	// RouteMemoDeclineStale is Memo.Lookup returning a PreferB verdict
	// past its re-validation midpoint — must fall through to route A.
	RouteMemoDeclineStale = "stale"
	// RouteMemoDeclineBreakerOpen is Solver.BreakerClosed reporting the
	// ClickHouse circuit breaker is not closed.
	RouteMemoDeclineBreakerOpen = "breaker-open"
	// RouteMemoDeclineNoDispatchToken is Memo.AdmitDispatch's
	// process-wide admission semaphore refusing a memo-hit dispatch.
	RouteMemoDeclineNoDispatchToken = "no-dispatch-token"
	// RouteMemoDeclineUnderPressure is Memo.UnderPressure reporting more
	// than the pressure-failure threshold of distinct keys failed within
	// the pressure window, sampled immediately before the atomic
	// record-and-admit call so the pressure-caused decline is
	// distinguishable from an ordinary admission miss.
	RouteMemoDeclineUnderPressure = "under-pressure"
	// RouteMemoDeclineProbeNotAdmitted is
	// Memo.ObserveRouteAFailureAndMaybeBeginProbe refusing admission for
	// a reason other than cluster-wide pressure (corroboration not yet
	// met, or the shared dispatch-token semaphore full) — the wiring
	// layer sees only the bool, so both collapse into one reason here.
	RouteMemoDeclineProbeNotAdmitted = "probe-not-admitted"
	// RouteMemoDeclineTrivialMagnitude is retryOnRouteAResourceFailure
	// declining an admitted stale-PreferB re-validation rescue because
	// Memo.MagnitudeFor reports a well-corroborated, trivially small
	// tracked magnitude for the Key — the scarce rescue-dispatch token is
	// released back unspent rather than spent re-confirming a route whose
	// own history says it barely moves any data. Never fires for a Key's
	// first-ever probe (MagnitudeFor has no reading yet for an Unknown
	// key), only for a re-validation of an already-established verdict.
	RouteMemoDeclineTrivialMagnitude = "trivial-magnitude"
)

// RouteChoice label values for AttrRouteChoice on RouteABSuccessTotal.
const (
	RouteChoiceA = "a"
	RouteChoiceB = "b"
)

// Query-language identifiers used as the AttrQL value. The three heads'
// Lang adapters return these from Name(), and every instrument that
// carries a language label uses one of them — the vocabulary is closed.
const (
	QLPromQL  = "promql"
	QLLogQL   = "logql"
	QLTraceQL = "traceql"
)

// Stage names. Mirrored from cerbtrace's span names so a dashboard can
// group histogram buckets by the same stage attribute the trace view
// uses.
const (
	StageParse    = "parse"
	StageLower    = "lower"
	StageOptimize = "optimize"
	StageEmit     = "emit"
	StageExecute  = "execute"
)

// Instruments groups the cerberus self-metric set. One instance is
// cached per process; callers should fetch it via Get() rather than
// constructing their own.
type Instruments struct {
	// QueriesTotal counts every Prom/Loki/Tempo query the gateway
	// handles, regardless of result. Attributes: cerberus.ql,
	// cerberus.route, result, cerberus.error_reason,
	// cerberus.status_class. The last two are what let an operator
	// alerting on the error ratio tell a caller-side rejection from a
	// gateway-side failure; both are closed enums (see Outcome).
	QueriesTotal metric.Int64Counter

	// QueryDuration is the wall-clock distribution per query, end to
	// end (handler entry to handler return). Seconds. Attributes:
	// cerberus.ql, cerberus.route, result — the failure classification
	// is deliberately NOT carried here: it multiplies the per-bucket
	// series count without answering a latency question.
	QueryDuration metric.Float64Histogram

	// StageDuration is the per-pipeline-stage timing distribution.
	// Attributes: stage, cerberus.ql. Seconds. Without the language
	// dimension a process serving more than one head cannot say WHICH
	// head's parse / lower / execute is slow.
	StageDuration metric.Float64Histogram

	// RulesApplied is the distribution of how many optimizer rule
	// invocations reported a change for a given query. A rough proxy
	// for how much rewriting the optimizer actually did. No
	// attributes — the optimizer is QL-agnostic.
	RulesApplied metric.Int64Histogram

	// OptimizerFixpointCapHitsTotal counts optimizer fixpoint batches that
	// exhausted their iteration cap while a rule was still reporting
	// change — a batch whose rules do not converge, which every such
	// batch's own cap is set generously above. The batch's rules are
	// idempotent by contract, so a hit is a rule bug (two rules undoing
	// each other, or one that always reports a change) surfacing as a
	// slower optimize stage rather than a wrong answer; before this
	// counter the loop returned silently at the cap. Attribute:
	// cerberus.optimizer_batch.
	OptimizerFixpointCapHitsTotal metric.Int64Counter

	// ClickHouseRowsRead is the distribution of rows ClickHouse
	// reported reading per query (sum across Progress events).
	// Attribute: cerberus.ql.
	ClickHouseRowsRead metric.Int64Histogram

	// ClickHouseBytesRead is the distribution of bytes ClickHouse
	// reported reading per query (sum across Progress events).
	// Attribute: cerberus.ql.
	ClickHouseBytesRead metric.Int64Histogram

	// QueryInflight is the count of currently-executing engine
	// queries — incremented at engine entry, decremented (via defer)
	// at engine return so panics + early-returns + cancellations
	// still balance. Attribute: cerberus.ql. The cerberus
	// dashboard panel queries `sum by (cerberus_ql)
	// (cerberus_query_inflight)`.
	QueryInflight metric.Int64UpDownCounter

	// RouteMemoHitSkippedTotal counts every failure-driven route-memo
	// decision to NOT dispatch route B — one per real decline branch in
	// internal/engine/route_memo_wiring.go (the eligibility/freshness
	// gate, Memo.Lookup's verdict/staleness gate, the ClickHouse breaker
	// gate, and the two Memo admission-token gates). Attribute: reason
	// (one of the RouteMemoDecline* constants).
	RouteMemoHitSkippedTotal metric.Int64Counter

	// RouteMemoPressureActive is the failure-driven route memo's
	// Memo.UnderPressure() level, encoded as a transition DELTA (+1 on a
	// false->true edge, -1 on true->false) rather than a raw per-call
	// snapshot — the same begin/end idiom QueryInflight uses — so summing
	// the counter always reads the CURRENT active/inactive state without
	// double-counting repeated same-state decisions.
	RouteMemoPressureActive metric.Int64UpDownCounter

	// RoutedDispatchInflight counts memo-triggered route-B dispatches
	// currently in flight: +1 when a memo-hit's AdmitDispatch admission
	// or a retry's ObserveRouteAFailureAndMaybeBeginProbe admission
	// succeeds, -1 at the same call site the memo's own admission token
	// is released at. Distinct from QueryInflight (every engine query,
	// any route) — this counts only the subset the failure-driven route
	// memo itself dispatched.
	RoutedDispatchInflight metric.Int64UpDownCounter

	// RouteABSuccessTotal counts every classifyRouteOutcome resolution to
	// OutcomeSuccess for a memo-tracked dispatch, by which route produced
	// it. Attribute: cerberus.route_choice ("a" / "b").
	RouteABSuccessTotal metric.Int64Counter

	// ExemplarFailuresTotal counts Tempo metrics-path exemplar
	// enrichment failures, by which half of attachMetricsExemplars
	// failed: the chsql.EmitMetricsExemplars render (stage=StageEmit)
	// or the ClickHouse round trip for the rendered query
	// (stage=StageExecute). attachMetricsExemplars degrades
	// gracefully — the matrix response still returns, with an empty
	// exemplars array — so this counter is the only wire-visible
	// signal of a systematic exemplar outage; without it the failure
	// is indistinguishable from "no exemplars in this window" (#1460).
	ExemplarFailuresTotal metric.Int64Counter

	// EstimateDriftRatio is the distribution of actuals.DriftReport.Ratio
	// (actual-EMA-rows / predicted-rows) recorded on every RecordActual call
	// that had enough corroborating evidence to compute a ratio at all
	// (issue #2789's drift-detection core). Attribute:
	// cerberus.actuals_source. This is the primary dogfooding surface for
	// "the EXPLAIN-ESTIMATE bias never silently rots" — an operator graphs
	// this alongside EstimateDriftAlertsTotal rather than needing to poll
	// Tracker.Stats() out of process.
	EstimateDriftRatio metric.Float64Histogram

	// EstimateDriftAlertsTotal counts every RecordActual call whose
	// resulting DriftReport.Alerting was true — the predicted-vs-actual
	// ratio fell outside the configured band after enough observations to
	// trust it. Attribute: cerberus.actuals_source. This is the alert
	// surface issue #2789 exists to add: `rate(...)` over this counter on a
	// dashboard/alert rule is how an operator learns a shape's EXPLAIN
	// ESTIMATE prior has drifted, instead of it silently rotting.
	EstimateDriftAlertsTotal metric.Int64Counter

	// ClickHouseUnsupportedNodes is the number of ClickHouse nodes the
	// latest answering fleet probe holds whose version lies below
	// chopt.MinSupportedVersion. No attributes; recorded on every probe pass
	// that reads at least one node.
	ClickHouseUnsupportedNodes metric.Int64Gauge

	// SchemaMetricNameRetypesPending is the number of metrics tables whose
	// schema ALTERs the schema apply deferred until a MetricName retype's
	// mutation finishes, and which still wait on it. No attributes; recorded
	// whenever the set changes.
	SchemaMetricNameRetypesPending metric.Int64Gauge
}

// Histogram bucket boundaries, one ladder per instrument, matched to the
// unit + magnitude each instrument actually records.
//
// These exist because the OTel Go SDK's default explicit-bucket layout —
// [0, 5, 10, 25, 50, 75, 100, 250, 500, 750, 1000, 2500, 5000, 7500,
// 10000] — is millisecond-shaped, while cerberus's duration instruments
// record seconds (see QueryTimer.Done / StageTimer.Done). Without
// explicit boundaries every real observation (2ms–1s) collapsed into the
// (0,5] bucket, so histogram_quantile(0.95) linearly interpolated a flat
// 0.95×5 = 4.75s for every query language. The row/byte instruments had
// the same defect: a millisecond ladder is meaningless for row and byte
// counts.
//
// Exported so tests assert against the single source of truth.
var (
	// QueryDurationBoundaries covers end-to-end query wall-clock in
	// seconds: Prometheus DefBuckets plus a multi-minute tail.
	//
	// A gateway fronting an analytical database can legitimately serve
	// a request that outlives any single-digit-second bound — an
	// expensive scan, a queued request behind admission control, a
	// retried connection. Every observation past the top FINITE bound
	// lands in +Inf, where it has no upper bound left to interpolate
	// against: once the +Inf bucket holds more than 5% of the
	// observations, histogram_quantile pins BOTH p95 and p99 to the top
	// finite bound and the tail becomes unreadable at exactly the
	// moment it matters. The extra bounds keep the slow tail resolvable
	// up to the minute scale.
	//
	// Existing boundaries are preserved verbatim so series recorded
	// before this ladder remain comparable across the change.
	QueryDurationBoundaries = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300}

	// StageDurationBoundaries covers per-pipeline-stage wall-clock in
	// seconds. The front stages (parse / lower / optimize / emit) are
	// pure in-process work and much faster than whole queries, so the
	// ladder starts at 1ms; `execute` carries the ClickHouse round trip
	// and inherits the whole query's magnitude, so the ladder has to
	// reach as far up as the query ladder does or the slowest stage —
	// the one an investigation is looking for — saturates its top
	// finite bucket. Existing boundaries are preserved verbatim.
	StageDurationBoundaries = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

	// RulesAppliedBoundaries covers the optimizer's per-query change
	// count — small integers, so a near-unit ladder.
	RulesAppliedBoundaries = []float64{0, 1, 2, 3, 5, 8, 13, 21}

	// RowsReadBoundaries covers ClickHouse rows read per query —
	// decade-exponential from 100 rows to 100M rows.
	RowsReadBoundaries = []float64{100, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8}

	// BytesReadBoundaries covers ClickHouse bytes read per query —
	// decade-exponential from 10KB to 10GB.
	BytesReadBoundaries = []float64{1e4, 1e5, 1e6, 1e7, 1e8, 1e9, 1e10}

	// EstimateDriftRatioBoundaries covers actuals.DriftReport.Ratio
	// (actual/predicted) — log-shaped around 1.0 since EXPLAIN ESTIMATE's
	// own upper-bound bias (internal/actuals's own doc) means the
	// EXPECTED mass sits well below 1.0, with the dangerous tail extending
	// above it. Matches the default drift band
	// (actuals.defaultDriftLowerRatio=0.1, defaultDriftUpperRatio=3.0) with
	// enough resolution on both sides to see how close to the band edge a
	// shape sits before it actually crosses into alerting.
	EstimateDriftRatioBoundaries = []float64{0.01, 0.05, 0.1, 0.2, 0.5, 1, 2, 3, 5, 10, 50, 100}
)

var (
	cacheMu sync.Mutex
	cache   *Instruments
)

// Get returns the process-wide Instruments set, building it on first
// call from the currently-installed MeterProvider. Safe to call
// concurrently; subsequent callers see the same pointer. Failures from
// the SDK's instrument constructors are treated as fatal — they should
// only fire on a misconfigured provider, and a noop fallback would
// silently swallow telemetry.
func Get() *Instruments {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if cache != nil {
		return cache
	}
	meter := otel.GetMeterProvider().Meter(meterName)
	cache = mustBuild(meter)
	return cache
}

// Reset drops the cached Instruments. Tests call this after swapping
// the global MeterProvider so the next Get() picks up the new one.
func Reset() {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	cache = nil
}

// mustBuild constructs every instrument off meter. The OTel SDK only
// returns an error if the instrument name/options fail validation —
// our names are constants known good, so the error path is
// theoretically unreachable but we still wire it via panic so a future
// rename that violates the syntax surfaces loudly at first use.
func mustBuild(meter metric.Meter) *Instruments {
	queriesTotal, err := meter.Int64Counter(
		"cerberus_queries_total",
		metric.WithDescription("Total queries handled, by language / route / result."),
		metric.WithUnit("{query}"),
	)
	if err != nil {
		panic("telemetry: build queries_total: " + err.Error())
	}
	queryDuration, err := meter.Float64Histogram(
		"cerberus_queries_duration_exp_hist",
		metric.WithDescription("End-to-end query wall-clock, seconds."),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(QueryDurationBoundaries...),
	)
	if err != nil {
		panic("telemetry: build queries_duration: " + err.Error())
	}
	stageDuration, err := meter.Float64Histogram(
		"cerberus_pipeline_stage_duration_seconds",
		metric.WithDescription("Per-stage pipeline wall-clock, seconds."),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(StageDurationBoundaries...),
	)
	if err != nil {
		panic("telemetry: build stage_duration: " + err.Error())
	}
	rulesApplied, fixpointCapHits := mustBuildOptimizerInstruments(meter)
	chRows, err := meter.Int64Histogram(
		"cerberus_clickhouse_rows_read",
		metric.WithDescription("ClickHouse rows read per query (sum of Progress events)."),
		metric.WithUnit("{row}"),
		metric.WithExplicitBucketBoundaries(RowsReadBoundaries...),
	)
	if err != nil {
		panic("telemetry: build rows_read: " + err.Error())
	}
	chBytes, err := meter.Int64Histogram(
		"cerberus_clickhouse_bytes_read",
		metric.WithDescription("ClickHouse bytes read per query (sum of Progress events)."),
		metric.WithUnit("By"),
		metric.WithExplicitBucketBoundaries(BytesReadBoundaries...),
	)
	if err != nil {
		panic("telemetry: build bytes_read: " + err.Error())
	}
	queryInflight, err := meter.Int64UpDownCounter(
		"cerberus_query_inflight",
		metric.WithDescription("Currently-executing engine queries, by language."),
		metric.WithUnit("{query}"),
	)
	if err != nil {
		panic("telemetry: build query_inflight: " + err.Error())
	}
	routeMemoHitSkipped, err := meter.Int64Counter(
		"cerberus_route_memo_hit_skipped_total",
		metric.WithDescription("Failure-driven route memo declines to dispatch route B, by reason."),
		metric.WithUnit("{decision}"),
	)
	if err != nil {
		panic("telemetry: build route_memo_hit_skipped_total: " + err.Error())
	}
	routeMemoPressureActive, err := meter.Int64UpDownCounter(
		"cerberus_route_memo_pressure_active",
		metric.WithDescription("Failure-driven route memo cluster-wide pressure level (0/1, transition-encoded)."),
		metric.WithUnit("{state}"),
	)
	if err != nil {
		panic("telemetry: build route_memo_pressure_active: " + err.Error())
	}
	routedDispatchInflight, err := meter.Int64UpDownCounter(
		"cerberus_routed_dispatch_inflight",
		metric.WithDescription("Currently in-flight route-B dispatches the failure-driven route memo itself triggered."),
		metric.WithUnit("{dispatch}"),
	)
	if err != nil {
		panic("telemetry: build routed_dispatch_inflight: " + err.Error())
	}
	routeABSuccess, err := meter.Int64Counter(
		"cerberus_route_ab_success_total",
		metric.WithDescription("Successful dispatches classified by classifyRouteOutcome, by route."),
		metric.WithUnit("{query}"),
	)
	if err != nil {
		panic("telemetry: build route_ab_success_total: " + err.Error())
	}
	exemplarFailures, err := meter.Int64Counter(
		"cerberus_tempo_exemplar_failures_total",
		metric.WithDescription("Tempo metrics-path exemplar enrichment failures, by stage (emit/execute)."),
		metric.WithUnit("{failure}"),
	)
	if err != nil {
		panic("telemetry: build tempo_exemplar_failures_total: " + err.Error())
	}
	estimateDriftRatio, err := meter.Float64Histogram(
		"cerberus_solver_estimate_drift_ratio",
		metric.WithDescription("actual/predicted rows ratio per recorded actuals observation, by capture source (issue #2789)."),
		metric.WithUnit("1"),
		metric.WithExplicitBucketBoundaries(EstimateDriftRatioBoundaries...),
	)
	if err != nil {
		panic("telemetry: build solver_estimate_drift_ratio: " + err.Error())
	}
	estimateDriftAlerts, err := meter.Int64Counter(
		"cerberus_solver_estimate_drift_alerts_total",
		metric.WithDescription("Actuals observations whose predicted-vs-actual ratio fell outside the configured band, by capture source (issue #2789)."),
		metric.WithUnit("{alert}"),
	)
	if err != nil {
		panic("telemetry: build solver_estimate_drift_alerts_total: " + err.Error())
	}
	return &Instruments{
		QueriesTotal:                   queriesTotal,
		QueryDuration:                  queryDuration,
		StageDuration:                  stageDuration,
		RulesApplied:                   rulesApplied,
		OptimizerFixpointCapHitsTotal:  fixpointCapHits,
		ClickHouseRowsRead:             chRows,
		ClickHouseBytesRead:            chBytes,
		QueryInflight:                  queryInflight,
		RouteMemoHitSkippedTotal:       routeMemoHitSkipped,
		RouteMemoPressureActive:        routeMemoPressureActive,
		RoutedDispatchInflight:         routedDispatchInflight,
		RouteABSuccessTotal:            routeABSuccess,
		ExemplarFailuresTotal:          exemplarFailures,
		EstimateDriftRatio:             estimateDriftRatio,
		EstimateDriftAlertsTotal:       estimateDriftAlerts,
		ClickHouseUnsupportedNodes:     mustBuildClickHouseUnsupportedNodes(meter),
		SchemaMetricNameRetypesPending: mustBuildSchemaMetricNameRetypesPending(meter),
	}
}

// mustBuildSchemaMetricNameRetypesPending builds the gauge of metrics tables
// whose schema ALTERs wait on a MetricName retype's mutation.
func mustBuildSchemaMetricNameRetypesPending(meter metric.Meter) metric.Int64Gauge {
	g, err := meter.Int64Gauge(
		"cerberus_schema_metric_name_retypes_pending",
		metric.WithDescription("Metrics tables whose schema ALTERs wait on a running MetricName retype mutation."),
		metric.WithUnit("{table}"),
	)
	if err != nil {
		panic("telemetry: build schema_metric_name_retypes_pending: " + err.Error())
	}
	return g
}

// mustBuildClickHouseUnsupportedNodes builds the unsupported-node gauge; split
// from mustBuild only to keep that constructor within the lint length budget.
func mustBuildClickHouseUnsupportedNodes(meter metric.Meter) metric.Int64Gauge {
	g, err := meter.Int64Gauge(
		"cerberus_clickhouse_unsupported_nodes",
		metric.WithDescription("ClickHouse nodes the latest fleet probe holds whose version is below the minimum supported version."),
		metric.WithUnit("{node}"),
	)
	if err != nil {
		panic("telemetry: build clickhouse_unsupported_nodes: " + err.Error())
	}
	return g
}

// mustBuildOptimizerInstruments builds the two optimizer instruments; split
// from mustBuild only to keep that constructor within the lint length budget.
func mustBuildOptimizerInstruments(meter metric.Meter) (metric.Int64Histogram, metric.Int64Counter) {
	rulesApplied, err := meter.Int64Histogram(
		"cerberus_optimizer_rules_applied",
		metric.WithDescription("Optimizer rule invocations that changed the plan."),
		metric.WithUnit("{rule}"),
		metric.WithExplicitBucketBoundaries(RulesAppliedBoundaries...),
	)
	if err != nil {
		panic("telemetry: build rules_applied: " + err.Error())
	}
	fixpointCapHits, err := meter.Int64Counter(
		"cerberus_optimizer_fixpoint_cap_hits_total",
		metric.WithDescription("Optimizer fixpoint batches that hit their iteration cap without converging, by batch."),
		metric.WithUnit("{batch}"),
	)
	if err != nil {
		panic("telemetry: build optimizer_fixpoint_cap_hits_total: " + err.Error())
	}
	return rulesApplied, fixpointCapHits
}

// Install replaces the process-global MeterProvider with mp. Passing
// nil installs a no-op provider — the safe default when no OTLP
// exporter is configured. Mirrors the spirit of cmd/cerberus's
// installOTel for tracer providers, and resets the instrument cache so
// the next Get() rebuilds against the new provider.
func Install(mp metric.MeterProvider) {
	if mp == nil {
		mp = metricnoop.NewMeterProvider()
	}
	otel.SetMeterProvider(mp)
	Reset()
}

// StageTimer is a one-shot stopwatch returned by ObserveStage. Call
// Done() exactly once when the stage completes — typically via defer
// at the entry of the stage's call site.
type StageTimer struct {
	stage string
	ql    string
	start time.Time
}

// ObserveStage starts a stopwatch for the given pipeline stage of a
// query in language ql (one of QLPromQL / QLLogQL / QLTraceQL). The
// returned timer records its duration on the StageDuration histogram
// when Done(ctx) is called. Idiomatic use:
//
//	t := telemetry.ObserveStage(telemetry.StageOptimize, lang.Name())
//	defer t.Done(ctx)
//
// ql is required rather than optional: a single process serves all
// three heads, so a stage timing without it is unattributable — the
// metric could only be split by language in a deployment that happened
// to run one head per process, which is a property of that deployment,
// not of the metric.
func ObserveStage(stage, ql string) *StageTimer {
	return &StageTimer{stage: stage, ql: ql, start: time.Now()}
}

// Done records the stage's elapsed time. ctx propagates baggage /
// exemplars to the histogram if the SDK is configured for that. A nil
// receiver is a no-op so callers don't have to guard the defer.
func (t *StageTimer) Done(ctx context.Context) {
	if t == nil {
		return
	}
	Get().StageDuration.Record(
		ctx, time.Since(t.start).Seconds(),
		metric.WithAttributes(
			AttrStage.String(t.stage),
			AttrQL.String(t.ql),
		),
	)
}

// QueryTimer is the per-request stopwatch returned by ObserveQuery. It
// owns the (counter, duration) pair for the API-handler middleware so
// callers don't have to remember to bump both.
type QueryTimer struct {
	ql    string
	route string
	start time.Time
}

// ObserveQuery starts a stopwatch for a Prom/Loki/Tempo request. ql is
// the language identifier ("promql" / "logql" / "traceql"); route is
// the matched http.ServeMux pattern (handler middleware pulls this
// from r.Pattern after the mux has resolved the request).
func ObserveQuery(ql, route string) *QueryTimer {
	return &QueryTimer{ql: ql, route: route, start: time.Now()}
}

// Done records the query's outcome on QueriesTotal and its wall-clock
// on QueryDuration. out is the bounded classification of how the query
// finished — build it with ClassifyStatus, or use OutcomeOK for a path
// that has no HTTP status to classify. ctx is passed through to the
// OTel SDK so exemplars (linked spans) attach correctly when the
// request span is on the context.
//
// The counter carries the full classification (result + reason +
// status class); the duration histogram carries only the ok/error
// bucket, so the failure taxonomy never multiplies its per-bucket
// series.
func (t *QueryTimer) Done(ctx context.Context, out Outcome) {
	if t == nil {
		return
	}
	inst := Get()
	inst.QueriesTotal.Add(ctx, 1, metric.WithAttributes(
		AttrQL.String(t.ql),
		AttrRoute.String(t.route),
		AttrResult.String(out.Result),
		AttrErrorReason.String(out.Reason),
		AttrStatusClass.String(out.StatusClass),
	))
	elapsed := time.Since(t.start).Seconds()
	durationAttrs := metric.WithAttributes(
		AttrQL.String(t.ql),
		AttrRoute.String(t.route),
		AttrResult.String(out.Result),
	)
	inst.QueryDuration.Record(ctx, elapsed, durationAttrs)
}

// RecordRulesApplied records n (the optimizer's per-query change
// count) on the RulesApplied histogram. Pulled out as a free function
// because the optimizer.Driver.Run callsite is the only producer and
// it doesn't need a stopwatch wrapper.
func RecordRulesApplied(ctx context.Context, n int) {
	Get().RulesApplied.Record(ctx, int64(n))
}

// RecordOptimizerFixpointCapHit increments OptimizerFixpointCapHitsTotal for
// batch. Caller is optimizer.runBatch, at the one point a FixedPoint batch
// leaves its loop with a rule still reporting change.
func RecordOptimizerFixpointCapHit(ctx context.Context, batch string) {
	Get().OptimizerFixpointCapHitsTotal.Add(ctx, 1, metric.WithAttributes(AttrOptimizerBatch.String(batch)))
}

// ObserveQueryInflight increments the QueryInflight gauge for ql and
// returns a closure that decrements it. The idiomatic call pattern is:
//
//	defer telemetry.ObserveQueryInflight(ctx, "promql")()
//
// The deferred decrement covers panics, early returns, and context
// cancellations so the gauge stays balanced across every engine code
// path. ql is one of "promql" / "logql" / "traceql"; the value lands on
// the cerberus.ql attribute so the dashboard's `sum by (cerberus_ql)`
// pivot resolves.
func ObserveQueryInflight(ctx context.Context, ql string) func() {
	attrs := metric.WithAttributes(AttrQL.String(ql))
	inst := Get()
	inst.QueryInflight.Add(ctx, 1, attrs)
	return func() {
		inst.QueryInflight.Add(ctx, -1, attrs)
	}
}

// RecordClickHouseProgress records the (rows, bytes) summary the
// ClickHouse driver reports for a single query. ql labels the
// histogram so dashboards can pivot per-language. Caller is the
// chclient query wrapper; it aggregates Progress callbacks into a
// single (rows, bytes) total before invoking this.
func RecordClickHouseProgress(ctx context.Context, ql string, rows, bytes uint64) {
	attrs := metric.WithAttributes(AttrQL.String(ql))
	inst := Get()
	// OTel Int64Histogram requires int64; CH reports uint64 totals.
	// Real CH row/byte counts never approach int64 overflow (≈9.2e18).
	inst.ClickHouseRowsRead.Record(ctx, int64(rows), attrs)   //nolint:gosec // G115
	inst.ClickHouseBytesRead.Record(ctx, int64(bytes), attrs) //nolint:gosec // G115
}

// RecordRouteMemoHitSkipped increments RouteMemoHitSkippedTotal for the
// given decline reason (one of the RouteMemoDecline* constants). Caller is
// internal/engine/route_memo_wiring.go, at each of its real decline
// branches.
func RecordRouteMemoHitSkipped(ctx context.Context, reason string) {
	Get().RouteMemoHitSkippedTotal.Add(ctx, 1, metric.WithAttributes(AttrReason.String(reason)))
}

// RecordRouteMemoPressureTransition reports a false->true (delta=1) or
// true->false (delta=-1) edge of the failure-driven route memo's
// UnderPressure() level on RouteMemoPressureActive. Callers determine the
// transition themselves (Get()/Swap() against their own last-seen state) so
// this stays a pure recorder, symmetric with ObserveQueryInflight's
// begin/end pair.
func RecordRouteMemoPressureTransition(ctx context.Context, delta int64) {
	Get().RouteMemoPressureActive.Add(ctx, delta)
}

// RecordSchemaMetricNameRetypesPending records n, the number of metrics
// tables whose schema ALTERs wait on a MetricName retype's mutation, on
// SchemaMetricNameRetypesPending.
func RecordSchemaMetricNameRetypesPending(ctx context.Context, n int) {
	Get().SchemaMetricNameRetypesPending.Record(ctx, int64(n))
}

// RecordClickHouseUnsupportedNodes records n, the number of ClickHouse nodes a
// fleet probe pass holds below the minimum supported version, on
// ClickHouseUnsupportedNodes.
func RecordClickHouseUnsupportedNodes(ctx context.Context, n int) {
	Get().ClickHouseUnsupportedNodes.Record(ctx, int64(n))
}

// ObserveRoutedDispatchInflight increments RoutedDispatchInflight and
// returns a closure that decrements it — the same begin/end idiom as
// ObserveQueryInflight, scoped to memo-triggered route-B dispatches only.
func ObserveRoutedDispatchInflight(ctx context.Context) func() {
	inst := Get()
	inst.RoutedDispatchInflight.Add(ctx, 1)
	return func() {
		inst.RoutedDispatchInflight.Add(ctx, -1)
	}
}

// RecordRouteABSuccess increments RouteABSuccessTotal for the given route
// choice (RouteChoiceA / RouteChoiceB) — called wherever classifyRouteOutcome
// resolves to OutcomeSuccess for a memo-tracked dispatch.
func RecordRouteABSuccess(ctx context.Context, route string) {
	Get().RouteABSuccessTotal.Add(ctx, 1, metric.WithAttributes(AttrRouteChoice.String(route)))
}

// RecordTempoExemplarFailure increments ExemplarFailuresTotal for the
// given attachMetricsExemplars failure stage — StageEmit for a
// chsql.EmitMetricsExemplars render failure, StageExecute for a
// ClickHouse query failure on the rendered exemplars SQL. Reuses the
// AttrStage vocabulary rather than minting a parallel one: both
// values already name exactly the pipeline phase that failed. Caller
// is internal/api/tempo/metrics_exec.go's attachMetricsExemplars,
// shared by both the HTTP and gRPC Tempo metrics entrypoints.
func RecordTempoExemplarFailure(ctx context.Context, stage string) {
	Get().ExemplarFailuresTotal.Add(ctx, 1, metric.WithAttributes(AttrStage.String(stage)))
}

// RecordEstimateDrift records one predicted-vs-actual drift ratio (issue
// #2789's drift-detection core, internal/actuals.Tracker.RecordActual's own
// DriftReport) onto EstimateDriftRatio, and additionally increments
// EstimateDriftAlertsTotal when alerting — the ALERT surface an operator
// graphs `rate(cerberus_solver_estimate_drift_alerts_total[..])` against so
// the EXPLAIN-ESTIMATE bias never silently rots.
//
// Takes the ratio/alerting verdict as plain values rather than
// internal/actuals's own DriftReport type: telemetry is a commonComponent
// every layer may import (.go-arch-lint.yml), and pulling a specific
// feature package's type in here would invert that — actuals stays the one
// importing telemetry, never the reverse. Caller is internal/chclient's
// packet-path flush() and internal/engine's query_log fallback reconciler
// (source distinguishing the two), both of which already have a
// DriftReport in hand and pass its Ratio/Alerting fields through.
func RecordEstimateDrift(ctx context.Context, ratio float64, alerting bool, source string) {
	attrs := metric.WithAttributes(AttrActualsSource.String(source))
	inst := Get()
	inst.EstimateDriftRatio.Record(ctx, ratio, attrs)
	if alerting {
		inst.EstimateDriftAlertsTotal.Add(ctx, 1, attrs)
	}
}
