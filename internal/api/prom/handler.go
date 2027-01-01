package prom

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	promparser "github.com/prometheus/prometheus/promql/parser"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"

	"github.com/tsouza/cerberus/internal/api/admit"
	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/api/httperr"
	"github.com/tsouza/cerberus/internal/api/reqctx"
	"github.com/tsouza/cerberus/internal/cerbtrace"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/promql/promparse"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/telemetry"
)

// tracer emits the `parse` pipeline-stage span before the PromQL parser
// runs. The subsequent lower / optimize / emit / execute stages carry
// their own tracers from their owning packages.
var tracer = otel.Tracer("github.com/tsouza/cerberus/internal/api/prom")

// Querier is the subset of *chclient.Client that Handler needs. Stubbing
// it makes unit tests possible without a live ClickHouse.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) ([]chclient.Sample, error)
	QueryCursor(ctx context.Context, sql string, args ...any) (chclient.Cursor, error)
	QueryStrings(ctx context.Context, sql string, args ...any) ([]string, error)
	QueryLabelSets(ctx context.Context, sql string, args ...any) ([]map[string]string, error)
	QueryMetricMeta(ctx context.Context, sql, metricType string, args ...any) ([]chclient.MetricMetaRow, error)
	QueryExemplars(ctx context.Context, sql string, args ...any) ([]chclient.ExemplarRow, error)
}

// Handler implements the Prometheus HTTP API endpoints cerberus speaks.
// Mount it via Handler.Mount(mux).
type Handler struct {
	// Client runs the statements the handler dispatches itself, outside the
	// Engine. New wraps it so each one carries the Engine's spill thresholds
	// (spillingQuerier).
	Client Querier
	Schema schema.Metrics
	// Engine runs the shared parse → lower → optimize → emit → execute
	// pipeline. Wired by New from the same Client + Optimizer the
	// handler holds; the indirection keeps the per-request pipeline
	// orchestration in one place across the three API heads.
	Engine    *engine.Engine
	Optimizer *optimizer.Driver
	Logger    *slog.Logger

	// Limiter caps in-flight Prom API requests. nil disables the
	// admission middleware (every request flows through). main wires
	// this from CERBERUS_ADMIT_PROM; tests leave it nil for
	// unconstrained behaviour.
	Limiter *admit.Limiter

	// Version is the cerberus build identifier surfaced via
	// `/api/v1/status/buildinfo`. Wired from cmd/cerberus's build-time
	// `Version` var so Grafana's Prom datasource per-page probe sees a
	// real value; left empty in tests (the buildinfo handler still
	// returns 200 with empty-string fields, matching upstream Prom's
	// behaviour when build metadata is unset).
	Version string

	// Lowerers is the WIRED polymorphic dispatch table for the
	// ClickHouse-native timeSeries*ToGrid family (native rate +
	// native staleness). It is threaded into the query_range lowering so
	// eligible shapes lower to the native nodes (chplan.RangeWindowGridNative /
	// chplan.RangeWindowStaleResample) instead of the generic SQL fan-out. Built
	// at boot in cmd/cerberus from the resolved chopt.EnabledSet
	// (per-function; native rate and native staleness are independent). The
	// zero value (nil strategy fields) is the all-fan-out default. Only the
	// range-streaming path consults it — instant and metadata queries never
	// produce a rate / range-staleness query_range grid, so they are
	// unaffected.
	//
	// It is the table in force until SetLowerers installs a replacement, and it
	// is never read directly on the query path — see lowerers.
	Lowerers promql.RangeLowerers

	// liveLowerers holds the replacement table installed by SetLowerers, or nil
	// while the handler is still on the wired Lowerers value. Which native
	// lowerers may be selected is a question about the SERVER's capabilities,
	// and a ClickHouse cluster upgraded under a running cerberus changes that
	// answer, so the table the lowering reads has to be swappable without a
	// restart. It is a pointer swap rather than a field mutation because the
	// read happens concurrently on every query_range request.
	liveLowerers atomic.Pointer[promql.RangeLowerers]

	// knownAbsentTables is what the last metric-table existence lookup
	// found ([Handler.lookUpAbsentTables]); nil until a request first
	// meets a rejection naming an absent metric table.
	knownAbsentTables atomic.Pointer[absentTablesSnapshot]

	// ResourceBounds carries the operator-tunable histogram resource
	// ceilings (cerberus issue #2667:
	// CERBERUS_PROMQL_HISTOGRAM_MERGE_MAX_COST_UNITS and its siblings in
	// internal/promql/resource_bounds_env.go). Wired at boot
	// in cmd/cerberus from promql.ResourceBoundsFromEnv; the zero value
	// resolves at the lowering-entry seam
	// (promql.LowerOpts.ResourceBounds -> ResourceBounds.withDefaults) to
	// promql.DefaultResourceBounds() plus the ceilings derived for no
	// ClickHouse memory cap, so a Handler that never wires this (every test
	// that builds one directly) keeps the shipped, calibrated defaults. Unlike Lowerers,
	// both the instant and the range-streaming query paths consult it —
	// the histogram-merge budget guards apply to both.
	ResourceBounds promql.ResourceBounds

	// TagGroups carries chopt.FeatureTSGridTagGroups's resolved verdict
	// (cerberus issue #2750), wired at boot in cmd/cerberus from the
	// resolved chopt.EnabledSet. Unlike Lowerers, both the instant and the
	// range-streaming query paths consult it: its only consumer, the
	// instant-mode duplicate-labelset guard, is reached from the instant
	// path. The zero value (false) keeps the pre-#2750 Map-grouped guard
	// shape, so a Handler that never wires this (every test that builds one
	// directly) is unaffected.
	TagGroups bool

	// ThrowDuplicateSeriesIf carries chopt.FeatureTSThrowDuplicateSeriesIf's
	// resolved verdict (cerberus issue #3038), wired at boot in
	// cmd/cerberus from the resolved chopt.EnabledSet. Unlike TagGroups,
	// its consumer (the shared duplicate-labelset guard HAVING builder) is
	// reached from BOTH the instant AND the range-streaming query paths —
	// the range-vector name-drop guard fires from query_range too. The
	// zero value (false) keeps the pre-#3038
	// throwIf(uniqExact(MetricName) > 1, ...) shape, so a Handler that
	// never wires this (every test that builds one directly) is
	// unaffected.
	ThrowDuplicateSeriesIf bool

	// Strategies holds the chsql.SchemaStrategies the boot requirements
	// check resolved for every signal's tables (for metrics, the precision
	// of the timestamp columns), wired in cmd/cerberus and updated by the
	// schema re-probe when the tables appear after boot. Every statement
	// this head emits renders under the one snapshot of the metrics ones a
	// request takes when it enters the handler (Mount, metricsStrategies):
	// the engine's PromQL requests through the lang's
	// EmitSchemaStrategies, the metadata and exemplar statements the
	// handler builds itself directly. A nil cell loads the zero value,
	// which renders for DateTime64(9) timestamp columns.
	Strategies *chsql.SchemaStrategiesCell

	// QueryTimeout is the configured default per-query wall-clock cap
	// (CERBERUS_QUERY_TIMEOUT). It is the ceiling the standard Prometheus
	// `?timeout=<duration>` query param min's against per request
	// (Prometheus uses the smaller of `query.timeout` and `?timeout=`):
	// the resolved value is threaded onto the request ctx as BOTH a
	// context deadline AND chclient.WithQueryTimeout (the ClickHouse
	// max_execution_time override), so route A gets a server-side
	// deadline matching the client-visible one. Wired from
	// Config.ClickHouse.QueryTimeout in cmd/cerberus; 0 leaves the cap
	// at whatever the Client default is and applies no per-request
	// override (?timeout= still narrows the Client default via
	// chclient.WithQueryTimeout). Tests leave it zero.
	QueryTimeout time.Duration

	// MetadataLookback is how far back a WINDOWLESS metadata-discovery
	// request (/api/v1/labels, /api/v1/label/<l>/values, /api/v1/series
	// with no start/end — the Grafana variable-refresh shape) scans.
	// cmd/cerberus wires CERBERUS_PROM_METADATA_LOOKBACK here verbatim;
	// 0 falls back to defaultMetadataLookback, whose doc explains why a
	// fallback is a scan bound rather than a completeness guarantee.
	// Requests that supply either bound are honored verbatim and never
	// consult this. Tests leave it zero.
	//
	// The two directions cost different things, and neither is free.
	// RAISING it widens the scan — the now-anchored arms read further
	// back through the proj_series projection, and the ResourceAttributes
	// arm (unionResourceLabelNamesSQL) has no now-anchored form at all,
	// so it takes the widened window as a literal WHERE against the fact
	// table. LOWERING it below the deployment's real retention silently
	// omits metrics that went quiet inside retention. Set it to the real
	// retention, not to a number picked for scan cost.
	MetadataLookback time.Duration

	// parser is the single PromQL parser instance the handler uses for
	// every parse path. The handler-side classification parse
	// (parseExpr — scalar fold / string literal / expression type
	// gate) AND the engine path (executeInstant /
	// executeRangeStreaming, which construct lang values with
	// `Parser: h.parser`) share this same interface value, so the two
	// paths cannot drift on promparser.Options. New(...) is the only
	// construction site; lang values borrow the field by interface
	// identity. The invariant is pinned by
	// TestHandlerLang_ParserOptionsAligned.
	parser promparser.Parser

	// onRangeDrain, when non-nil, is invoked once per /api/v1/query_range
	// request with the number of rows the handler pulled off the streaming
	// cursor (cursor.Inspected() after matrixFromCursor drains it) — the
	// streaming-path drain count, the buffer that OOMed the gateway. It is
	// the test-observable hook the boundsdrain harness reads to assert the
	// range matrix pivot stays O(output) = O(series × step) rather than
	// O(rows scanned) as the dataset / window / cardinality axis grows.
	// Production leaves it nil (the range handler skips the call), so the
	// hot path is byte-unchanged; only tests install it.
	onRangeDrain func(int64)

	// onInstantDrain, when non-nil, is invoked once per /api/v1/query
	// request that reaches executeInstant, with the number of rows
	// Engine.Query pulled from ClickHouse (res.Inspected — the eager-path
	// analogue of onRangeDrain's streaming cursor count). Instant queries
	// never buffer via a cursor: executeInstant drains the whole result
	// inside engine.Query, so res.Inspected IS the drain the boundsdrain
	// harness needs to bound. Production leaves it nil so the hot path is
	// byte-unchanged; only tests install it.
	onInstantDrain func(int64)
}

// New constructs a Handler with the seed optimizer wired in plus a
// matching engine.Engine. The engine + handler share the same Client
// and Optimizer; the engine owns the pipeline loop, the handler owns
// HTTP routing + the per-API wire-format pivot.
func New(client Querier, s schema.Metrics, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	opt := optimizer.Default()
	h := &Handler{
		Schema:    s,
		Engine:    &engine.Engine{Optimizer: opt, Client: client},
		Optimizer: opt,
		Logger:    logger,
		parser:    promparse.New(),
	}
	h.Client = &spillingQuerier{inner: client, h: h}
	return h
}

// SetLowerers installs table as the native-lowering dispatch table the handler
// uses from the NEXT query_range on, superseding the wired [Handler.Lowerers]
// value. It is how a re-resolved ClickHouse capability set reaches the lowering:
// which timeSeries*ToGrid members may be selected is a fact about the SERVER,
// and a cluster upgraded under a running cerberus changes that fact without the
// process restarting.
//
// The swap is a single pointer store, so a request already lowering keeps the
// table it started with and every later one sees the new table whole — no
// request can ever mix a native rate lowerer with a stale sibling.
func (h *Handler) SetLowerers(table promql.RangeLowerers) {
	h.liveLowerers.Store(&table)
}

// metricsStrategies returns the metrics SchemaStrategies a request renders
// under: the snapshot Mount took when the request entered the handler, or
// what Strategies holds now for a ctx that carries none.
func (h *Handler) metricsStrategies(ctx context.Context) chsql.SchemaStrategies {
	return h.Strategies.RequestStrategies(ctx, chsql.SignalMetrics)
}

// lowerers returns the dispatch table in force right now: the replacement
// installed by [Handler.SetLowerers] when there is one, else the wired
// [Handler.Lowerers]. The single query-path read goes through here so a live
// swap needs no lock and no second read site can go on consulting a stale table.
func (h *Handler) lowerers() promql.RangeLowerers {
	if live := h.liveLowerers.Load(); live != nil {
		return *live
	}
	return h.Lowerers
}

// Mount registers the Prom-compatible endpoints under /api/v1/ on mux.
// Each route is wrapped with promHeadersMiddleware so responses carry
// `X-Prometheus-API-Version` and `X-Cerberus-CH-Millis`.
func (h *Handler) Mount(mux *http.ServeMux) {
	register := func(pattern string, hf http.HandlerFunc) {
		// Layering, outermost → innermost:
		//   admit.Middleware       — reject early when at the cap so
		//                            the slot is freed before any
		//                            request-shaped work runs.
		//   promHeadersMiddleware  — sets Prom response headers + the
		//                            CH-millis counter on r.Context().
		//   telemetry.QueryMiddleware — counts every admitted request
		//                            on cerberus.queries.* with the
		//                            matched route label.
		//   hf                     — the actual handler.
		// Rejections are not counted by QueryMiddleware (the inner
		// handler never runs); they show up on
		// cerberus.admit.rejected_total instead.
		// The request's one metrics SchemaStrategies snapshot: every
		// statement it emits renders under it (metricsStrategies).
		snapshot := func(w http.ResponseWriter, r *http.Request) {
			hf(w, r.WithContext(h.Strategies.WithRequestStrategies(r.Context(), chsql.SignalMetrics)))
		}
		handler := promHeadersMiddleware(telemetry.QueryMiddleware("promql", panicEnvelope, http.HandlerFunc(snapshot)))
		mux.Handle(pattern, h.Limiter.Middleware(1, handler))
	}
	register("GET /api/v1/query", h.handleQuery)
	register("GET /api/v1/query_range", h.handleQueryRange)
	register("POST /api/v1/query", h.handleQuery)
	register("POST /api/v1/query_range", h.handleQueryRange)
	register("GET /api/v1/labels", h.handleLabels)
	register("POST /api/v1/labels", h.handleLabels)
	register("GET /api/v1/label/{name}/values", h.handleLabelValues)
	register("GET /api/v1/series", h.handleSeries)
	register("POST /api/v1/series", h.handleSeries)
	register("GET /api/v1/metadata", h.handleMetadata)
	register("GET /api/v1/format_query", h.handleFormatQuery)
	register("POST /api/v1/format_query", h.handleFormatQuery)
	register("GET /api/v1/parse_query", h.handleParseQuery)
	register("POST /api/v1/parse_query", h.handleParseQuery)
	register("GET /api/v1/query_exemplars", h.handleQueryExemplars)
	register("POST /api/v1/query_exemplars", h.handleQueryExemplars)
	// Alerting / recording-rules probe endpoints. cerberus has no rule
	// engine — return the canonical empty envelope an unconfigured
	// upstream Prometheus would, so Grafana's per-page probe is quiet.
	register("GET /api/v1/rules", h.handleRules)
	register("GET /api/v1/alerts", h.handleAlerts)
	// Build-info probe. Grafana's Prom datasource hits this on every
	// page load to gate feature flags (PromQL editor capabilities,
	// remote-write receiver presence). The body is the upstream
	// PrometheusVersion shape wrapped in the {status, data} envelope.
	register("GET /api/v1/status/buildinfo", h.handleBuildInfo)
}

// handleBuildInfo implements `/api/v1/status/buildinfo`. Returns the
// upstream PrometheusVersion shape (version / revision / branch /
// buildUser / buildDate / goVersion) wrapped in the standard
// {status, data} envelope. Grafana parses this body to decide which
// PromQL features to enable in the query editor.
func (h *Handler) handleBuildInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, Response{
		Status: "success",
		Data: BuildInfo{
			Version:   h.Version,
			GoVersion: runtime.Version(),
		},
	})
}

// handleFormatQuery implements `/api/v1/format_query`. Takes a `query`
// param, parses it, and returns the pretty-printed string upstream's
// formatQuery returns, `expr.Pretty(0)` (rendered by prettyExpr): one line
// while the expression fits the pretty-printer's line width, split and
// indented past it. Grafana's query editor uses this to format on save.
func (h *Handler) handleFormatQuery(w http.ResponseWriter, r *http.Request) {
	// r.FormValue merges URL query params with POST form-encoded body
	// (auto-calling ParseForm). Matches the consistent surface used by
	// handleQuery / handleQueryRange.
	expr, err := h.parseExpr(r.Context(), r.FormValue("query"))
	if err != nil {
		h.respondError(r.Context(), w, invalidParamError(err, "query"))
		return
	}
	writeJSON(w, http.StatusOK, Response{
		Status: "success",
		Data:   prettyExpr(expr),
	})
}

// handleParseQuery implements `/api/v1/parse_query`. Takes a `query`
// param, parses it, and returns the recursive AST — the exact node
// shape upstream Prometheus's `/api/v1/parse_query` returns (see
// [translatePromQLAST]), which Grafana's query-builder tree view
// depends on.
func (h *Handler) handleParseQuery(w http.ResponseWriter, r *http.Request) {
	// r.FormValue merges URL query params with POST form-encoded body
	// (auto-calling ParseForm). Matches the consistent surface used by
	// handleQuery / handleQueryRange.
	expr, err := h.parseExpr(r.Context(), r.FormValue("query"))
	if err != nil {
		h.respondError(r.Context(), w, invalidParamError(err, "query"))
		return
	}
	writeJSON(w, http.StatusOK, Response{
		Status: "success",
		Data:   translatePromQLAST(expr),
	})
}

// handleQuery implements `/api/v1/query`. Its parameters are read in
// upstream web/api/v1 query's order — limit, time, timeout, lookback_delta,
// then the query text — so a request with several bad parameters is refused
// for the one the reference names.
func (h *Handler) handleQuery(w http.ResponseWriter, r *http.Request) {
	// r.FormValue merges URL query params with POST form-encoded body
	// (auto-calling ParseForm). Upstream Prometheus accepts `query=...`
	// in either; Grafana + the prometheus/client_golang library POST
	// with application/x-www-form-urlencoded for instant queries.
	limit, err := parseLimitParam(r.FormValue("limit"))
	if err != nil {
		h.respondError(r.Context(), w, invalidParamError(err, "limit"))
		return
	}
	ts, err := parseTimeParam(r, "time", time.Now())
	if err != nil {
		h.respondError(r.Context(), w, invalidParamError(err, "time"))
		return
	}

	ctx, cancel, ok := h.applyQueryTimeout(w, r)
	if !ok {
		return
	}
	defer cancel()
	lookback, err := parseLookbackDelta(r)
	if err != nil {
		h.respondError(r.Context(), w, badDataError(err))
		return
	}
	ctx = h.applyChaosSleep(ctx, r)
	q := r.FormValue("query")

	// Classify the expression once up front: scalar folds and string
	// literals are answered in Go (no ClickHouse round-trip), and a
	// matrix-typed expression (`up[5m]`, `up[5m:1m]`) selects the
	// instant-matrix pivot below — reference Prometheus answers all
	// four result types on /api/v1/query.
	expr, err := h.parseEvalExpr(ctx, q)
	if err != nil {
		h.respondError(r.Context(), w, invalidParamError(err, "query"))
		return
	}

	// Scalar-only PromQL (`1+1`, `42`) — Grafana's datasource health
	// probe path. Evaluate in Go and return the canonical scalar
	// envelope.
	if value, ok := promql.TryFoldScalar(expr); ok {
		writeJSON(w, http.StatusOK, Response{
			Status: "success",
			Data:   &QueryData{ResultType: "scalar", Result: scalarPoint(ts, value)},
		})
		return
	}

	// String literal (`"a string literal"`, parens included) — the
	// reference wire shape is resultType "string" with the same
	// [<ts>, <value>] pair layout the scalar envelope uses.
	if lit, ok := tryStringLiteralExpr(expr); ok {
		writeJSON(w, http.StatusOK, Response{
			Status: "success",
			Data:   &QueryData{ResultType: "string", Result: Sample{float64(ts.UnixMilli()) / 1e3, lit}},
		})
		return
	}

	res, ordered, err := h.executeInstant(ctx, q, ts, ts, lookback)
	if err != nil {
		h.respondError(r.Context(), w, err)
		return
	}
	samples := res.Samples
	notes := newWireAnnotations(q, res.Meta.Annotations)

	httperr.WriteEngineHeaders(w, res.Headers)
	switch expr.Type() {
	case promparser.ValueTypeMatrix:
		// Top-level range-vector / subquery expression: resultType
		// "matrix" with every returned sample at its own timestamp,
		// grouped per series — the SQL window bound owns sample
		// membership.
		writeJSON(w, http.StatusOK, notes.success(&QueryData{ResultType: "matrix", Result: truncateSeries(matrixFromSamples(samples), limit)}))
		return
	case promparser.ValueTypeScalar:
		// Top-level `scalar(<vector>)` / `time()` / scalar arithmetic
		// thereof that TryFoldScalar above couldn't fold at parse time
		// because it depends on queried data (cerberus issue #3119).
		// TryFoldScalar only folds compile-time-constant scalar
		// expressions (literals, pi(), and arithmetic over those); a
		// data-dependent scalar like `scalar(sum(m))` reaches here
		// instead, and reference Prometheus still answers resultType
		// "scalar" for it — the wire shape depends on the PARSED type,
		// not on whether the value happened to be foldable in Go.
		//
		// lowerScalarTopLevel (internal/promql/scalar_args.go) always
		// materialises exactly one row for an instant query: either
		// scalarValuePlan's `count()==1 ? value : NaN` reduction (a
		// no-GROUP-BY Aggregate with DropEmptyOnNoGroup=false always
		// emits exactly one row, even over zero input rows) or
		// syntheticScalarVector's single-row shape (`time()`, `pi()`).
		// A defensive NaN fallback covers an engine short-circuit that
		// legitimately returns zero rows (e.g. an empty result cached
		// upstream of the plan) without asserting on row count here.
		value := math.NaN()
		if len(samples) > 0 {
			value = samples[0].Value
		}
		writeJSON(w, http.StatusOK, notes.success(&QueryData{ResultType: "scalar", Result: scalarPoint(ts, value)}))
		return
	default:
		vector := truncateVector(toVector(samples, ts), limit, ordered)
		writeJSON(w, http.StatusOK, notes.success(&QueryData{ResultType: "vector", Result: vector}))
	}
}

// truncateVector is truncateSeries for an instant vector. ordered says the
// query orders the vector (sort(), topk()), so the cut keeps its first series.
// Any other vector arrives in the order ClickHouse produced it, so a vector
// that is cut is first put in label order. For a selector and for functions
// over one that is the order Prometheus answers in. Prometheus answers an
// aggregation's groups and a vector match's pairs in the order its evaluation
// first met them, which label order need not equal; the cut is then
// deterministic, but may keep other series than Prometheus does.
func truncateVector(vector []VectorSample, limit int, ordered bool) []VectorSample {
	if !ordered && limit > 0 && len(vector) > limit {
		sortSeriesByLabels(vector, vectorMetric)
	}
	return truncateSeries(vector, limit)
}

// truncateSeries is upstream web/api/v1's truncateResults for a vector or a
// matrix: at most limit series, the first limit in the order the result
// already has; a limit of 0 keeps every series.
func truncateSeries[S any](series []S, limit int) []S {
	if limit > 0 && len(series) > limit {
		return series[:limit]
	}
	return series
}

// tryStringLiteralExpr unwraps a (possibly parenthesised) top-level
// PromQL string literal. Only /api/v1/query accepts string-typed
// expressions; /api/v1/query_range rejects them via the expression
// type gate (mirroring upstream).
func tryStringLiteralExpr(expr promparser.Expr) (string, bool) {
	for {
		p, ok := expr.(*promparser.ParenExpr)
		if !ok {
			break
		}
		expr = p.Expr
	}
	if lit, ok := expr.(*promparser.StringLiteral); ok {
		return lit.Val, true
	}
	return "", false
}

// matrixFromSamples is the instant-query sibling of matrixFromCursor:
// group rows per canonical series key and emit each sample at its own
// timestamp, ascending, the series in Prometheus's matrix order
// ([sortSeriesByLabels]). Used for matrix-typed expressions on
// /api/v1/query (`up[5m]`), where the lowered SQL's window predicate
// already owns sample membership — no clipping or step grid applies.
func matrixFromSamples(samples []chclient.Sample) []MatrixSample {
	type seriesState struct {
		labels map[string]string
		rows   []chclient.Sample
	}
	bySeries := map[string]*seriesState{}
	order := make([]*seriesState, 0)
	memo := newLabelMemo(len(samples))
	for _, s := range samples {
		labels := memo.normalize(s)
		key := format.CanonicalKey(labels)
		st, ok := bySeries[key]
		if !ok {
			st = &seriesState{labels: labels}
			bySeries[key] = st
			order = append(order, st)
		}
		st.rows = append(st.rows, s)
	}

	out := make([]MatrixSample, 0, len(order))
	for _, st := range order {
		sort.Slice(st.rows, func(i, j int) bool { return st.rows[i].Timestamp.Before(st.rows[j].Timestamp) })
		ms := MatrixSample{Metric: st.labels}
		for _, r := range st.rows {
			appendMatrixPoint(&ms, r)
		}
		out = append(out, ms)
	}
	sortSeriesByLabels(out, matrixMetric)
	return out
}

// appendMatrixPoint appends r's point to ms's Values or Histograms list,
// matching upstream Prometheus's per-point mutual exclusivity: a row
// carrying a decoded chclient.Sample.Histogram (issue #1926 — no
// lowering produces one yet) becomes a `histograms` wire entry instead
// of a `values` one. Shared by matrixFromSamples and matrixFromCursor so
// the two matrix pivots cannot drift on which list a histogram-valued
// row lands in.
func appendMatrixPoint(ms *MatrixSample, r chclient.Sample) {
	if r.Histogram != nil {
		ms.Histograms = append(ms.Histograms, histogramSample(r.Timestamp, r.Histogram))
		return
	}
	stamp := float64(r.Timestamp.UnixMilli()) / 1e3
	ms.Values = append(ms.Values, Sample{stamp, formatWireFloat(r.Value)})
}

// maxResolutionPoints caps the returned points per timeseries on a range
// query: (end-start)/step must not exceed it. Aliases the shared
// format.MaxResolutionPoints so the Prom, Loki, and Tempo heads enforce one
// ceiling. Mirrors upstream Prometheus's web/api/v1.queryRange (sufficient for
// 60s resolution over a week, or 1h over a year), so Prom clients see
// identical behaviour.
const maxResolutionPoints = format.MaxResolutionPoints

// handleQueryRange implements `/api/v1/query_range`. Its parameters are
// read in upstream web/api/v1 queryRange's order — limit, start, end, the
// end-before-start check, step, the resolution cap, timeout,
// lookback_delta, then the query text and its type — so a request with
// several bad parameters is refused for the one the reference names.
func (h *Handler) handleQueryRange(w http.ResponseWriter, r *http.Request) {
	// r.FormValue merges URL query params with POST form-encoded body
	// (auto-calling ParseForm). Upstream Prometheus accepts these in
	// either form, and the prometheus/client_golang library defaults
	// to POST application/x-www-form-urlencoded for range queries
	// (see DoGetFallback in client_golang/api/prometheus/v1/api.go).
	limit, err := parseLimitParam(r.FormValue("limit"))
	if err != nil {
		h.respondError(r.Context(), w, invalidParamError(err, "limit"))
		return
	}
	start, err := parseRequiredTime(r.FormValue("start"))
	if err != nil {
		h.respondError(r.Context(), w, invalidParamError(err, "start"))
		return
	}
	end, err := parseRequiredTime(r.FormValue("end"))
	if err != nil {
		h.respondError(r.Context(), w, invalidParamError(err, "end"))
		return
	}
	if end.Before(start) {
		h.respondError(r.Context(), w, invalidParamError(errors.New("end timestamp must not be before start time"), "end"))
		return
	}
	step, err := format.ParseDuration(r.FormValue("step"))
	if err != nil {
		h.respondError(r.Context(), w, invalidParamError(err, "step"))
		return
	}
	if step <= 0 {
		h.respondError(r.Context(), w, invalidParamError(
			errors.New("zero or negative query resolution step widths are not accepted. Try a positive integer"), "step",
		))
		return
	}
	// For safety, limit the number of returned points per timeseries.
	// This is sufficient for 60s resolution for a week or 1h resolution
	// for a year. Mirrors upstream Prometheus web/api/v1.queryRange —
	// same condition, same errorType, same message — so clients that
	// already handle Prom's resolution cap see identical behaviour.
	// Placed before the scalar fold so `1+1`-style queries are capped
	// too (upstream rejects them as well; the check runs before the
	// engine is consulted).
	if end.Sub(start)/step > maxResolutionPoints {
		// Pre-parse cap rejection: no CH query runs, so query_log can never
		// reflect it. Record a decision-only "rejected" corpus row.
		h.Engine.ObserveCapRejection("promql")
		writeError(w, http.StatusBadRequest, ErrBadData, errors.New(format.ResolutionCapMessage))
		return
	}

	ctx, cancel, ok := h.applyQueryTimeout(w, r)
	if !ok {
		return
	}
	defer cancel()
	lookback, err := parseLookbackDelta(r)
	if err != nil {
		h.respondError(r.Context(), w, badDataError(err))
		return
	}
	ctx = h.applyChaosSleep(ctx, r)
	q := r.FormValue("query")

	// Parse up front: the expression type gate below and the scalar
	// fold both need the AST. Mirrors upstream Prometheus's
	// web/api/v1.queryRange ordering (parse → type check → engine).
	expr, err := h.parseEvalExpr(ctx, q)
	if err != nil {
		h.respondError(r.Context(), w, invalidParamError(err, "query"))
		return
	}

	// Range queries accept only Scalar / instant Vector expressions —
	// matrix- and string-typed expressions are rejected as the reference
	// engine's NewRangeQuery rejects them, a query-construction error the
	// API wraps in the `query` parameter envelope. Without this gate a
	// top-level `up[5m]` would lower fine (the instant matrix path) and
	// silently return rows upstream refuses.
	if t := expr.Type(); t != promparser.ValueTypeVector && t != promparser.ValueTypeScalar {
		h.respondError(r.Context(), w, invalidParamError(
			fmt.Errorf("invalid expression type %q for range query, must be Scalar or instant Vector", promparser.DocumentedType(t)), "query",
		))
		return
	}

	// Scalar-only PromQL → matrix of one series at every step holding
	// the folded constant. Matches Prom's `1+1` over query_range
	// (single series, no labels, every step bucket populated).
	if value, ok := promql.TryFoldScalar(expr); ok {
		writeJSON(w, http.StatusOK, Response{
			Status: "success",
			Data:   &QueryData{ResultType: "matrix", Result: truncateSeries(scalarMatrix(value, start, end, step), limit)},
		})
		return
	}

	// The streaming cursor's ClickHouse query runs on its OWN cancellable child
	// of the request context, so cursor teardown owns that cancel:
	// chclient.CloseCursor drains the cursor while the query context is still
	// live — the only state in which clickhouse-go hands the pooled connection
	// back instead of destroying the socket — and cancels afterwards. Scoping
	// the cancel to the cursor is also what keeps the route-B retry below
	// running on a live context after the original cursor is released.
	queryCtx, queryCancel := context.WithCancel(ctx)
	defer queryCancel()

	result, err := h.executeRangeStreaming(queryCtx, q, start, end, step, lookback)
	if err != nil {
		h.respondError(r.Context(), w, err)
		return
	}
	// Cursor ownership: sync.OnceFunc guards the close so whichever of (this
	// deferred close, the early close below before requesting a route-B
	// retry) runs first is the only one that actually closes the cursor —
	// release-before-acquire, never a double Close.
	closeOriginal := sync.OnceFunc(func() {
		if cerr := chclient.CloseCursor(queryCtx, result.Cursor, queryCancel); cerr != nil {
			h.Logger.Warn("cerberus prom: cursor close failed", "err", cerr)
		}
	})
	defer closeOriginal()

	// The annotations are the query's, so a route-B retry answers with
	// the same ones.
	notes := newWireAnnotations(q, result.Meta.Annotations)
	drainStart := time.Now()
	matrixResult, drainErr := matrixFromCursor(result.Cursor, start, end, step)
	if drainErr == nil {
		// The failure-driven route memo's unconditional bookkeeping hook —
		// distinct from h.Engine.ObserveDrainOutcome below (queryID-keyed
		// corpus stamping). Non-nil only when this cursor came from a
		// first-time route-B probe; a clean drain here is what creates the
		// memo's first positive verdict for the Key.
		if result.ObserveDrainOutcome != nil {
			result.ObserveDrainOutcome(nil)
		}
		h.respondRangeMatrix(w, result.Headers, result.Cursor, truncateSeries(matrixResult, limit), notes)
		return
	}

	// A cerberus-side outcome surfaced during the drain. Report it to the
	// route memo (if this cursor's dispatch carries the hook) before doing
	// anything else, then release the cursor — the caller must own no
	// route-A resource before asking the memo for a route-B retry.
	if result.ObserveDrainOutcome != nil {
		result.ObserveDrainOutcome(drainErr)
	}
	closeOriginal()

	if result.Retry != nil {
		// The retry cursor gets its own query context for the same reason the
		// original does: its teardown must cancel AFTER the drain, and nothing
		// else in the request may be cancelled by it.
		retryCtx, retryCancel := context.WithCancel(ctx)
		defer retryCancel()
		if retryResult, retried := result.Retry(retryCtx, drainErr); retried {
			h.respondRangeRetry(ctx, w, retryCtx, retryResult, retryCancel, start, end, step, limit, notes)
			return
		}
	}

	// No retry available (RouteMemo unwired, or the retry itself declined)
	// — surface the ORIGINAL drain error exactly as before this mechanism
	// existed. See the comment on h.respondRangeRetry's own drain-failure
	// path for why this is stamped onto the corpus the same way.
	h.Engine.ObserveDrainOutcome(result.QueryID, "promql", time.Since(drainStart), drainErr)
	h.respondError(r.Context(), w, classifyDrainError(drainErr))
}

// respondRangeMatrix writes the 200 success envelope for a drained
// query_range cursor — shared by the ordinary path and the failure-driven
// route memo's retry path so the two cannot drift on header / body shape.
// It also feeds the streaming-path drain count (rows pulled off cursor) to
// the test-observable onRangeDrain hook when one is installed, mirroring
// the eager path's Result.Inspected / Tempo's SearchMetrics.InspectedTraces;
// nil in production.
func (h *Handler) respondRangeMatrix(w http.ResponseWriter, hdr map[string]string, cursor chclient.Cursor, result []MatrixSample, notes wireAnnotations) {
	if h.onRangeDrain != nil {
		h.onRangeDrain(cursor.Inspected())
	}
	httperr.WriteEngineHeaders(w, hdr)
	writeJSON(w, http.StatusOK, notes.success(&QueryData{ResultType: "matrix", Result: result}))
}

// respondRangeRetry drains a retry cursor (the CursorResult result.Retry
// handed back) and writes the response — success or the retry's own failure.
// Factored out of handleQueryRange to keep both callers' nesting shallow.
//
// When the retry's drain fails too and it carries a Retry of its own, that one
// is tried the same way: a query a native kernel did not answer keeps the
// route memo's retry its generated SQL has. The engine ends the chain
// (engine.CursorResult.Retry).
//
// ctx is the request's own context, each retry's is derived from it.
// queryCtx is the context the retry cursor's ClickHouse query runs on and
// cancel is its CancelFunc; chclient.CloseCursor drains before firing the
// cancel so the connection is released to the pool rather than destroyed, and
// reads the context to classify the teardown it could not have released.
func (h *Handler) respondRangeRetry(
	ctx context.Context,
	w http.ResponseWriter,
	queryCtx context.Context,
	retryResult engine.CursorResult,
	cancel context.CancelFunc,
	start, end time.Time,
	step time.Duration,
	limit int,
	notes wireAnnotations,
) {
	closeRetry := sync.OnceFunc(func() {
		if cerr := chclient.CloseCursor(queryCtx, retryResult.Cursor, cancel); cerr != nil {
			h.Logger.Warn("cerberus prom: retry cursor close failed", "err", cerr)
		}
	})
	defer closeRetry()

	drainStart := time.Now()
	retryMatrix, retryErr := matrixFromCursor(retryResult.Cursor, start, end, step)
	if retryErr == nil {
		if retryResult.ObserveDrainOutcome != nil {
			retryResult.ObserveDrainOutcome(nil)
		}
		h.respondRangeMatrix(w, retryResult.Headers, retryResult.Cursor, truncateSeries(retryMatrix, limit), notes)
		return
	}
	if retryResult.ObserveDrainOutcome != nil {
		retryResult.ObserveDrainOutcome(retryErr)
	}
	if retryResult.Retry != nil {
		// As in handleQueryRange, the failed cursor is released first.
		closeRetry()
		nextCtx, nextCancel := context.WithCancel(ctx)
		defer nextCancel()
		if next, retried := retryResult.Retry(nextCtx, retryErr); retried {
			h.respondRangeRetry(ctx, w, nextCtx, next, nextCancel, start, end, step, limit, notes)
			return
		}
	}
	// A cerberus-side outcome surfaced during the retry's drain. A sample-
	// budget 422 fires after a clean CH finish (query_log shows ok with
	// real cost), so it is stamped onto the dispatch record (cost
	// retained, exit overridden); a memory-cap abort is recorded
	// terminally so the corpus does not depend on the query_log join
	// landing a row.
	h.Engine.ObserveDrainOutcome(retryResult.QueryID, "promql", time.Since(drainStart), retryErr)
	h.respondError(queryCtx, w, classifyDrainError(retryErr))
}

// metadataContext derives the context a metadata endpoint's (or
// /query_exemplars') ClickHouse round trip runs under: the request context
// with the configured QueryTimeout installed (reqctx.WithQueryBudget) — the
// same Go-side watchdog /query and /query_range install through
// applyQueryTimeout, so a hung backend answers 503 errorType=timeout at
// the deadline and the handler returns, releasing its admit slot and
// pooled connection, instead of blocking until the driver's own read
// timeout fires. Only the default is installed: reference Prometheus reads
// no `?timeout=` on /labels, /series or /metadata. The caller MUST defer
// cancel.
func (h *Handler) metadataContext(r *http.Request) (context.Context, context.CancelFunc) {
	return reqctx.WithQueryBudget(r.Context(), h.QueryTimeout)
}

// applyQueryTimeout derives the request context every query handler runs
// under, honouring the standard Prometheus `?timeout=<duration>` query
// param via the shared [reqctx.ApplyQueryTimeout]. The value is read as
// upstream web/api/v1's queryTimeout reads it: a malformed one, and one
// that is not positive, is a 400 bad_data in the `timeout` parameter's
// envelope. ok=false signals the caller already wrote the error and must
// return.
func (h *Handler) applyQueryTimeout(w http.ResponseWriter, r *http.Request) (context.Context, context.CancelFunc, bool) {
	if raw := r.FormValue("timeout"); raw != "" {
		timeout, err := format.ParseDuration(raw)
		if err == nil && timeout <= 0 {
			err = fmt.Errorf("timeout must be positive, got %s", timeout)
		}
		if err != nil {
			h.respondError(r.Context(), w, invalidParamError(err, "timeout"))
			return r.Context(), func() {}, false
		}
	}
	ctx, cancel, err := reqctx.ApplyQueryTimeout(r, h.QueryTimeout)
	if err != nil {
		h.respondError(r.Context(), w, badDataError(err))
		return r.Context(), func() {}, false
	}
	return ctx, cancel, true
}

// withSampleDrainBudget attaches the per-request Go-heap byte budget every
// PromQL sample drain runs under — /api/v1/query and /api/v1/query_range, the
// two endpoints that buffer a whole vector or matrix before answering.
//
// It is the byte axis the sample budget structurally misses. MaxQuerySamples
// caps how many ROWS a drain may buffer, which is a fair proxy for bytes only
// while every row is a float sample sharing an interned label map. A
// histogram-VALUED result is not: each row additionally owns a heap
// HistogramValue and two []float64 bucket ladders sized by the histogram's
// bucket count, so the same row cap admits one to two orders of magnitude more
// bytes (issue #2038). chclient charges both the per-series label maps and the
// per-row histogram payload against this budget as it decodes, so a drain
// aborts fail-closed at the ceiling instead of buffering the full matrix first.
//
// The ceiling is derived from the SAME configured row cap
// (chclient.Config.MaxQuerySamples, mirrored onto the engine as
// MaxQuerySamples), so the two axes admit comparable heap and an operator has
// one knob rather than two — including the -1 sentinel, which disables both.
func (h *Handler) withSampleDrainBudget(ctx context.Context) context.Context {
	return chclient.WithDrainByteBudget(ctx, chclient.NewMatrixDrainBudget(h.Engine.MaxQuerySamples))
}

// parseExpr wraps the prom parser in a `parse` pipeline-stage span. The
// QL identifier and the (truncated) query string land on the span as
// `cerberus.ql` + `cerberus.query`.
//
// The parser reads the query text exactly as the client sent it, so an
// OTel-style dotted metric name (`http.server.request.duration`) parses as
// a metric name ([promparse.Options]) and every error position is a
// position in the client's text.
func (h *Handler) parseExpr(ctx context.Context, query string) (promparser.Expr, error) {
	_, span := tracer.Start(ctx, cerbtrace.SpanParse,
		trace.WithAttributes(cerbtrace.ParseAttrs("promql", query)...))
	defer span.End()
	expr, err := h.parser.ParseExpr(query)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}
	return expr, nil
}

// parseEvalExpr is parseExpr for the endpoints that evaluate the query —
// /query, /query_range and /query_exemplars — with every run of nested
// parentheses collapsed to one pair ([promql.CollapseParenChains]), so the
// passes those endpoints run over the expression recurse as deep as its
// operators nest, not as deep as its parentheses do. /format_query and
// /parse_query answer the expression as written and keep parseExpr.
func (h *Handler) parseEvalExpr(ctx context.Context, query string) (promparser.Expr, error) {
	expr, err := h.parseExpr(ctx, query)
	if err != nil {
		return nil, err
	}
	return promql.CollapseParenChains(expr), nil
}

// parseMatchSelector parses one `match[]` value the way upstream Prometheus
// parses it on the metadata / series endpoints: with ParseMetricSelector,
// the grammar entrypoint that accepts a bare vector selector only and
// rejects everything else — aggregations, calls, binary expressions, and
// the offset / `@` modifiers — at the parse boundary. This is deliberately
// narrower than parseExpr (the general-expression grammar `/query` and
// `/query_range` use): a match[] selector that upstream rejects must fail
// here too, rather than being walked down to a vector selector that
// silently discards whatever wrapped it.
//
// ParseMetricSelector's grammar alone accepts `{}` (or a selector whose
// matchers all match the empty string) — the "no non-empty matcher"
// rejection is not a parser rule, it's a check upstream's own HTTP layer
// applies afterwards (web/api/v1's matchersParam), so requireNonEmptyMatcher
// mirrors it here rather than relying on the grammar to catch it.
//
// The result is wrapped back into a *parser.VectorSelector so callers can
// keep feeding it through the existing Expr-shaped lowering path
// (promql.LowerMetadataRange / lowerVectorSelector), which derives the
// metric name from LabelMatchers and never reads the modifier fields
// ParseMetricSelector's grammar can't produce anyway.
func (h *Handler) parseMatchSelector(ctx context.Context, matcher string) (promparser.Expr, error) {
	_, span := tracer.Start(ctx, cerbtrace.SpanParse,
		trace.WithAttributes(cerbtrace.ParseAttrs("promql", matcher)...))
	defer span.End()
	matchers, err := h.parser.ParseMetricSelector(matcher)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}
	if err := requireNonEmptyMatcher(matchers); err != nil {
		span.RecordError(err)
		return nil, err
	}
	return &promparser.VectorSelector{LabelMatchers: matchers}, nil
}

// requireNonEmptyMatcher rejects a match[] selector whose matchers all
// match the empty string (including the trivial `{}` selector), matching
// upstream Prometheus's web/api/v1 matchersParam check: without it, a
// selector like `{}` implicitly selects every metric — almost always a
// caller typo rather than intent.
func requireNonEmptyMatcher(matchers []*labels.Matcher) error {
	for _, m := range matchers {
		if m != nil && !m.Matches("") {
			return nil
		}
	}
	return errors.New("match[] must contain at least one non-empty matcher")
}

// scalarPoint renders the [<unix_seconds_float>, "<value_string>"]
// pair Prometheus uses for both scalar and matrix sample wire shapes,
// matching the format toVector + the matrix pivot already use.
func scalarPoint(ts time.Time, v float64) Sample {
	return Sample{float64(ts.UnixMilli()) / 1e3, formatWireFloat(v)}
}

// scalarMatrix builds the matrix shape for a scalar evaluated over a
// range: one series with no labels, the folded value repeated at every
// step bucket between start and end (inclusive).
func scalarMatrix(v float64, start, end time.Time, step time.Duration) []MatrixSample {
	if step <= 0 {
		return nil
	}
	values := make([]Sample, 0)
	for ts := start; !ts.After(end); ts = ts.Add(step) {
		values = append(values, scalarPoint(ts, v))
	}
	return []MatrixSample{{Metric: map[string]string{}, Values: values}}
}

// executeRangeStreaming is the streaming counterpart to executeInstant
// used by /api/v1/query_range. The pipeline body (parse → lower →
// project → optimize → emit → execute) runs through engine.QueryCursor;
// the handler retains responsibility for the chclient.Cursor →
// response-shape pivot. For a wide-range / fine-step query this is the
// difference between O(rows) and O(rows-per-series) resident memory.
//
// step is threaded through to the PromQL lang adapter so the
// "no-driving-vector" lowerings (`time()`, `vector(N)`, zero-arg date
// fns, `absent(...)`) emit one sample per step across [start, end]
// instead of a single row at the eval anchor. Without this threading
// the matrix pivot below would drop those rows outside the 5-minute
// lookback window, producing the empty-matrix shape Pool-O/Pool-S2
// surfaced as 54 compat-lane diffs.
func (h *Handler) executeRangeStreaming(
	ctx context.Context,
	query string,
	start, end time.Time,
	step time.Duration,
	lookback time.Duration,
) (engine.CursorResult, error) {
	l := &lang{
		Parser:                 h.parser,
		Schema:                 h.Schema,
		Start:                  start,
		End:                    end,
		Step:                   step,
		LookbackDelta:          lookback,
		Lowerers:               h.lowerers(),
		ResourceBounds:         h.ResourceBounds,
		TagGroups:              h.TagGroups,
		ThrowDuplicateSeriesIf: h.ThrowDuplicateSeriesIf,
		Strategies:             h.metricsStrategies(ctx),
	}
	// Time the entire QueryCursor entry so the cursor-open round-trip
	// is billed to X-Cerberus-CH-Millis the same way timeCH did pre-
	// port. The execute span the engine opens internally covers the
	// same wall-clock; this counter is the handler-side header
	// surface, separate from the OTel span.
	chStart := time.Now()
	res, err := runKnowingAbsentTables(ctx, h, func(ctx context.Context) (engine.CursorResult, error) {
		return h.Engine.QueryCursor(h.withSampleDrainBudget(ctx), l, query)
	})
	if c := ctxCounter(ctx); c != nil {
		c.add(time.Since(chStart))
	}
	if err != nil {
		return engine.CursorResult{}, classifyEngineError(err)
	}
	h.Logger.Debug("cerberus query_range (stream)", "promql", telemetry.SanitizeForLog(query), "sql", res.SQL, "args", telemetry.SanitizeArgsForLog(res.Args))
	return res, nil
}

// executeInstant runs a PromQL query through engine.Engine and returns
// its result, and whether the query orders the result's rows
// ([chplan.RowsOrdered]). start / end are the query's evaluation-range bookends,
// threaded into the Lang adapter so `@ start()` / `@ end()` modifiers
// resolve against them. For instant queries the caller passes
// start == end == ts.
//
// Lowerers is threaded exactly like [Handler.executeRangeStreaming] does —
// h.lowerers() rather than a bare zero value. Every native ts_grid_* MATRIX
// family member is Step > 0-gated, so this thread made no observable
// difference to any of them (a zero Lowerers already resolves to all-fan-out
// via RangeLowerers.withDefaults, and the matrix arm would decline an
// instant window regardless). cerberus issue #2748's ts_grid_instant is the
// first feature whose native arm actually fires on THIS path — without this
// thread it is unreachable from the real HTTP API, dead code behind its own
// chopt feature. TagGroups (cerberus issue #2750) is threaded for the same
// reason and is, in fact, the FIRST feature whose only consumer lives on the
// instant path exclusively (the duplicate-labelset guard's name-drop half) —
// omitting it here would make ts_tag_groups entirely unreachable, not merely
// untested. ThrowDuplicateSeriesIf (cerberus issue #3038) is threaded here
// too, but its consumer (the same guard's shared HAVING builder) is NOT
// instant-exclusive — the range-vector name-drop guard reaches it from
// query_range as well, so both this literal and executeRangeStreaming's own
// carry it.
func (h *Handler) executeInstant(ctx context.Context, query string, start, end time.Time, lookback time.Duration) (res engine.Result, ordered bool, err error) {
	l := &lang{
		Parser:                 h.parser,
		Schema:                 h.Schema,
		Start:                  start,
		End:                    end,
		LookbackDelta:          lookback,
		Lowerers:               h.lowerers(),
		ResourceBounds:         h.ResourceBounds,
		TagGroups:              h.TagGroups,
		ThrowDuplicateSeriesIf: h.ThrowDuplicateSeriesIf,
		Strategies:             h.metricsStrategies(ctx),
	}
	res, err = runKnowingAbsentTables(ctx, h, func(ctx context.Context) (engine.Result, error) {
		return h.Engine.Query(h.withSampleDrainBudget(ctx), l, query)
	})
	if err != nil {
		return engine.Result{}, false, classifyEngineError(err)
	}
	h.Logger.Debug("cerberus query", "promql", telemetry.SanitizeForLog(query), "sql", res.SQL, "args", telemetry.SanitizeArgsForLog(res.Args))
	// Engine times the execute stage uniformly; surface that to the
	// per-request chMillisCounter so the X-Cerberus-CH-Millis header
	// keeps reporting CH wall-clock. The middleware-driven counter is
	// retained alongside the engine's per-Result.Headers stamp so the
	// error-path response (no engine.Result) still gets a sensible
	// (zero) X-Cerberus-CH-Millis stamped by the middleware.
	if c := ctxCounter(ctx); c != nil {
		c.add(time.Duration(res.CHMillis) * time.Millisecond)
	}
	if h.onInstantDrain != nil {
		h.onInstantDrain(res.Inspected)
	}
	return res, l.rowsOrdered, nil
}

// promMaxSamplesMessage is upstream Prometheus's exact wire message for
// a query that crosses --query.max-samples: the promql engine raises
// ErrTooManySamples(env) with env = "query execution" (see
// promql/engine.go in the pinned tsouza/prometheus fork), and the v1
// API maps it to HTTP 422 errorType=execution. Cerberus mirrors the
// message verbatim so clients that already parse Prom's budget
// rejection see identical behaviour.
const promMaxSamplesMessage = "query processing would load too many samples into memory in query execution"

// tooManySamplesAPIError is the Prometheus-parity rejection for a
// sample-budget exceedance: HTTP 422, errorType "execution",
// upstream's exact wire message. Shared by classifyEngineError (eager
// drain inside engine.Query) and classifyDrainError (handler-side
// cursor drain).
func tooManySamplesAPIError() *apiError {
	return &apiError{
		Kind:   ErrExecution,
		Err:    errors.New(promMaxSamplesMessage),
		Status: http.StatusUnprocessableEntity,
		// The 422 is shared with every lowering / guard rejection, which
		// is a different thing to act on. Say which this was; see
		// httperr.TelemetryReason.
		Reason: telemetry.ReasonResourceExhausted,
	}
}

// promMemoryLimitMessage is the CH-side sibling of
// promMaxSamplesMessage: the wire message for a query ClickHouse
// aborted with MEMORY_LIMIT_EXCEEDED (code 241). There is no upstream
// Prometheus message to mirror verbatim here (Prometheus has no
// server-side SQL engine), so the message keeps Prometheus's
// resource-exhausted phrasing style and honestly names the ClickHouse
// per-query memory cap that fired. When no per-query cap is configured
// (CERBERUS_CH_QUERY_MAX_MEMORY=0) the rejection came from a ClickHouse
// server-side limit and the message says so without inventing a cap.
func promMemoryLimitMessage(limit int64) string {
	if limit > 0 {
		return fmt.Sprintf(
			"query processing would use too much memory in query execution (ClickHouse memory limit exceeded; per-query cap %d bytes)",
			limit,
		)
	}
	return "query processing would use too much memory in query execution (ClickHouse memory limit exceeded)"
}

// memoryLimitAPIError is the resource-exhausted rejection for a
// ClickHouse memory-limit abort: HTTP 422, errorType "execution" —
// the exact wire shape of the sample-budget rejection (#746), because
// the two are the same class of error (per-query resource cap, CH
// healthy, breaker-neutral). Shared by classifyEngineError (open-time
// 241 surfacing through engine.Query) and classifyDrainError
// (mid-stream 241 surfacing via cursor.Err() — k3d run 27277793810).
func memoryLimitAPIError(e *chclient.MemoryLimitError) *apiError {
	return &apiError{
		Kind:   ErrExecution,
		Err:    errors.New(promMemoryLimitMessage(e.Limit)),
		Status: http.StatusUnprocessableEntity,
		// The 422 is shared with every lowering / guard rejection, which
		// is a different thing to act on. Say which this was; see
		// httperr.TelemetryReason.
		Reason: telemetry.ReasonResourceExhausted,
	}
}

// classicHistogramMemoryLimitMessage is the wire message for a ClickHouse
// memory-limit abort (code 241) of a statement carrying a classic-histogram
// quantile: chplan.ClassicHistogramMemoryLimitMessage,
// naming the per-query cap the way promMemoryLimitMessage does when one is
// configured.
func classicHistogramMemoryLimitMessage(limit int64) string {
	if limit > 0 {
		return fmt.Sprintf("%s (per-query cap %d bytes)", chplan.ClassicHistogramMemoryLimitMessage, limit)
	}
	return chplan.ClassicHistogramMemoryLimitMessage
}

// classicHistogramMemoryLimitAPIError is the rejection for a ClickHouse
// memory-limit abort of a classic-histogram quantile: the 422
// errorType=execution shape of the quantile's own throwIf guards, carrying
// classicHistogramMemoryLimitMessage, with the resource-exhausted telemetry
// reason the generic memory-limit rejection carries. Reached from
// classifySentinelError, so the instant path (classifyEngineError) and the
// query_range drain (classifyDrainError) answer it alike.
func classicHistogramMemoryLimitAPIError(e *engine.ClassicHistogramMemoryLimitError) *apiError {
	return &apiError{
		Kind:   ErrExecution,
		Err:    errors.New(classicHistogramMemoryLimitMessage(e.Limit)),
		Status: http.StatusUnprocessableEntity,
		Reason: telemetry.ReasonResourceExhausted,
	}
}

// promDrainBytesMessage is the Go-heap sibling of promMaxSamplesMessage:
// the wire message for a query whose decoded result crossed the
// per-request drain byte budget (chclient.NewMatrixDrainBudget). Upstream
// Prometheus has no byte axis to mirror verbatim — its engine counts
// samples — so the message keeps upstream's phrasing and names the
// ceiling that actually fired in a parenthetical, exactly as
// promMemoryLimitMessage does for the ClickHouse-side cap.
func promDrainBytesMessage(limit int64) string {
	return fmt.Sprintf(
		"%s (result drain exceeded the %d-byte budget)",
		promMaxSamplesMessage, limit,
	)
}

// drainBytesAPIError is the resource-exhausted rejection for a drain that
// crossed its byte budget: HTTP 422, errorType "execution" — the same wire
// shape as the sample-budget and ClickHouse memory-cap rejections, because
// it is the same class (per-query resource cap, CH healthy,
// breaker-neutral).
func drainBytesAPIError(e *chclient.DrainByteBudgetError) *apiError {
	return &apiError{
		Kind:   ErrExecution,
		Err:    errors.New(promDrainBytesMessage(e.Limit)),
		Status: http.StatusUnprocessableEntity,
		// The 422 is shared with every lowering / guard rejection, which
		// is a different thing to act on. Say which this was; see
		// httperr.TelemetryReason.
		Reason: telemetry.ReasonResourceExhausted,
	}
}

// queryTimeoutAPIError is the head-idiomatic rejection for a query that
// exceeded its wall-clock budget — HTTP 503, errorType "timeout",
// mirroring upstream Prometheus's web/api/v1 handling of a query that
// hits `query.timeout` (ErrQueryTimeout → 503 errorType=timeout). It
// covers both the ClickHouse server-side abort (TIMEOUT_EXCEEDED, code
// 159 → *QueryTimeoutError) and a context-deadline expiry on the
// handler-installed budget (context.DeadlineExceeded). It is NOT a 5xx
// server fault: the query ran exactly as long as it was allowed to, then
// the cap fired — CH is healthy, so this is breaker-neutral too.
func queryTimeoutAPIError(err error) *apiError {
	msg := "query timed out"
	var qt *chclient.QueryTimeoutError
	if errors.As(err, &qt) && qt.Timeout > 0 {
		msg = fmt.Sprintf("query timed out after %s", qt.Timeout)
	}
	return &apiError{
		Kind:   ErrTimeout,
		Err:    errors.New(msg),
		Status: http.StatusServiceUnavailable,
		// The 503 is upstream Prometheus's, and it collides with a real
		// backend outage. Say which this was; see httperr.TelemetryReason.
		Reason: telemetry.ReasonTimeout,
	}
}

// isQueryTimeout reports whether err is a per-query wall-clock timeout —
// either the ClickHouse server-side TIMEOUT_EXCEEDED rejection
// (chclient.ErrQueryTimeout) or the handler's own context-deadline
// expiry (context.DeadlineExceeded), the latter being how a query that
// hangs past the budget without the server-side cap firing surfaces. A
// plain context.Canceled (client walked away) is deliberately NOT
// treated as a timeout — isQueryCanceled maps it to the canceled wire
// shape instead.
func isQueryTimeout(err error) bool {
	return errors.Is(err, chclient.ErrQueryTimeout) || errors.Is(err, context.DeadlineExceeded)
}

// distributedShardAPIError is the head-idiomatic rejection for a
// partial ClickHouse Distributed-cluster outage (cerberus issue #3078; the
// class and its text are shared across every head by
// httperr.IsDistributedShardErr / DistributedShardUnavailableMessage) —
// HTTP 503, errorType "unavailable", the same wire shape as a tripped
// circuit breaker or a timed-out backend: ClickHouse itself is healthy,
// one data shard behind the Distributed table is not, and the client
// should back off and retry rather than treat this as a query-shape
// problem or a cerberus fault.
func distributedShardAPIError(err error) *apiError {
	return &apiError{
		Kind:   ErrUnavailable,
		Err:    errors.New(httperr.DistributedShardUnavailableMessage(err)),
		Status: http.StatusServiceUnavailable,
	}
}

// isQueryCanceled reports whether err is a caller-initiated cancellation:
// the client closed the connection (a browser tab shutting on a slow
// panel, an aborted fetch, a dashboard refresh superseding its own
// in-flight request), so net/http cancels the request context and the
// in-flight query unwinds with context.Canceled. Distinct from
// isQueryTimeout: nothing exceeded a budget, the caller simply stopped
// waiting.
func isQueryCanceled(err error) bool {
	return errors.Is(err, context.Canceled)
}

// queryCanceledAPIError is the head-idiomatic reply for a cancelled
// query — HTTP 503, errorType "canceled", mirroring upstream
// Prometheus's web/api/v1 handling of promql.ErrQueryCanceled
// (errorCanceled → 503) down to the message text.
//
// The 503 is upstream wire parity, not a claim about fault: cerberus and
// ClickHouse are both healthy and nothing failed, so this is breaker-neutral.
// The status genuinely IS in the 5xx band and cannot leave it without breaking
// the compatibility harnesses' byte-parity assertion — an earlier version of
// this comment asserted the opposite ("emphatically NOT a 5xx") while
// returning 503, which is what let the wrong telemetry reason go unnoticed.
// What keeps the signal usable for alerting is the REASON, not the status:
// cerberus_error_reason is "canceled", so an alert on the 5xx rate can exclude
// these explicitly (cerberus issue #3197, docs/observability.md). Tempo answers
// 499 for the same event; only the reason is unified.
//
// Reason is carried on the error rather than left to httperr.TelemetryReason's
// sentinel arm, because this constructor is exactly the step that destroys the
// sentinel: it restates the failure in upstream Prometheus's own wording via
// errors.New, so the context.Canceled the caller unwound with is gone by the
// time respondError classifies. That is the case httperr.Error.Reason exists
// for.
func queryCanceledAPIError() *apiError {
	return &apiError{
		Kind:   ErrCanceled,
		Err:    errors.New("query was canceled"),
		Status: http.StatusServiceUnavailable,
		Reason: telemetry.ReasonCanceled,
	}
}

// classifyDrainError maps errors surfaced while draining a query_range
// cursor (matrixFromCursor → cursor.Err()). The sample-budget sentinel
// becomes the Prometheus-parity 422; the wall-clock timeout becomes a
// 503 errorType=timeout; everything else keeps the transport-failure 502
// shape. These errors occur AFTER the cursor open succeeded, so they are
// never recorded against the chclient circuit breaker — this mapping is
// purely a wire-shape concern.
func classifyDrainError(err error) error {
	if ae := classifySentinelError(err); ae != nil {
		return ae
	}
	// query_range's cursor drain is where every throwIf-planted guard
	// (info() conflicting labels, duplicate labelset, many-to-many match,
	// histogram merge budget, rate-window fanout budget) actually surfaces
	// for a RANGE query — ClickHouse raises them while streaming rows back
	// through the open cursor, not while opening it. Discovered missing
	// investigating #2429: every one of these guards was already wired into
	// classifyEngineError (the instant-query path) but never here, so a
	// range query hitting any of them fell through to the generic 502
	// below instead of the intended 422.
	if ae := classifyThrowIfGuardError(err); ae != nil {
		return ae
	}
	return &apiError{Kind: ErrInternal, Err: err, Status: http.StatusBadGateway}
}

// isRefusal reports whether err is the refusal of kind the shared refusal
// classifier (httperr.ClassifyRefusal) recognises, the list the Loki and
// Tempo heads read too.
func isRefusal(err error, kind httperr.RefusalKind) bool {
	r, ok := httperr.ClassifyRefusal(err)
	return ok && r.Kind == kind
}

// throwIfMessageMatches reports whether err carries msg as a throwIf guard's
// message. chclient.GuardExceptionMessage verifies the exception code and extracts
// its message on both typed production dials and the untyped chDB path.
// Only a message prefix matches: failing SQL can contain every guard literal
// without any of those guards having fired.
func throwIfMessageMatches(err error, msg string) bool {
	guard, ok := chclient.GuardExceptionMessage(err)
	return ok && strings.HasPrefix(guard, msg)
}

// duplicateSeriesTagsMessage extracts the clean, client-facing sentence
// from a timeSeriesThrowDuplicateSeriesIf rejection (chopt.
// FeatureTSThrowDuplicateSeriesIf, cerberus issue #3038) — the duplicate-
// labelset guard's collector-backed variant, which names the ACTUAL
// colliding tags rather than raising the static
// chplan.DuplicateLabelsetMessage every guard call site still raises when
// the feature is off. It is the one classifyThrowIfGuardError case that
// cannot MATCH-and-restate a compile-time literal the way every other case
// (throwIfMessageMatches) does — ClickHouse itself renders the real
// per-query <tags> text via its own tag-group collector — so this returns
// the extracted sentence instead of a bool, and the caller forwards it
// verbatim.
//
// Detection uses the same verified exception message as throwIfMessageMatches;
// the dynamic prefix must start that message, never occur inside SQL text.
func duplicateSeriesTagsMessage(err error) (string, bool) {
	msg, ok := chclient.GuardExceptionMessage(err)
	if !ok {
		return "", false
	}
	return extractDuplicateSeriesTagsMessage(msg)
}

// duplicateSeriesTagsTrailerMarker is where ClickHouse's own "while
// executing 'FUNCTION ...'" trailer begins on any function-raised
// exception — the same trailer shape throwIfMessageMatches's callers
// tolerate via strings.HasPrefix, but here it has to be stripped rather
// than merely ignored: the text ahead of it is exactly what gets forwarded
// to the client, and the trailer leaks the emitted SQL's internal
// table/column aliases (e.g. "__table1.attrs").
const duplicateSeriesTagsTrailerMarker = ": while executing '"

// extractDuplicateSeriesTagsMessage accepts an already-decoded message
// beginning with chplan.DuplicateSeriesTagsMessagePrefix and strips
// ClickHouse's execution trailer from the client-facing sentence.
func extractDuplicateSeriesTagsMessage(raw string) (string, bool) {
	if !strings.HasPrefix(raw, chplan.DuplicateSeriesTagsMessagePrefix) {
		return "", false
	}
	msg := raw
	if trailer := strings.Index(msg, duplicateSeriesTagsTrailerMarker); trailer >= 0 {
		msg = msg[:trailer]
	}
	return msg, true
}

// classifyThrowIfGuardError checks err against every deliberate,
// emitter-planted `throwIf` resource/shape guard cerberus's own SQL can
// raise, returning the shared 422 errorType=execution apiError shape for
// whichever one matches, or nil if none does. Shared by classifyEngineError
// (the instant-query / cursor-open path) and classifyDrainError (the
// range-query / cursor-drain path) so the two cannot silently drift on
// which guards each one recognises — see classifyDrainError's own comment
// for the drift #2429 found before this was factored out. See
// throwIfMessageMatches for how each case is actually detected.
func classifyThrowIfGuardError(err error) *apiError {
	// The duplicate-labelset guard's collector-backed variant (chopt.
	// FeatureTSThrowDuplicateSeriesIf, cerberus issue #3038) is checked
	// OUTSIDE the switch below because it is the one guard whose message
	// cannot be matched-and-restated: ClickHouse renders the real
	// colliding <tags> itself, so the case has to carry that extracted
	// text rather than a plain bool. Every other guard in this function
	// raises a cerberus-supplied compile-time literal (see the
	// DuplicateLabelsetMessage case just below, which still fires
	// whenever this feature is off) and restates its own known constant.
	if msg, ok := duplicateSeriesTagsMessage(err); ok {
		return &apiError{
			Kind:   ErrExecution,
			Err:    errors.New(msg),
			Status: http.StatusUnprocessableEntity,
		}
	}
	switch {
	// info()'s conflicting-label abort is the reference engine's own
	// execution error, so it lands where upstream puts it — 422
	// errorType=execution — rather than in the 502 bucket every other
	// ClickHouse execute failure falls into. The message is restated
	// rather than forwarded so the client reads the PromQL-level reason
	// instead of a ClickHouse stack frame.
	case throwIfMessageMatches(err, chplan.InfoConflictingLabelMessage):
		return &apiError{
			Kind:   ErrExecution,
			Err:    errors.New(chplan.InfoConflictingLabelMessage),
			Status: http.StatusUnprocessableEntity,
		}
	// Same class, different guard: a name-dropping range function collapsed
	// two series onto one label set. Upstream raises this from
	// Matrix.ContainsSameLabelset() as a plain evaluation error, so it is a
	// 422 errorType=execution here too — and the restated message is
	// upstream's verbatim, which is what makes the rejection-parity
	// comparison against reference Prometheus meaningful.
	case throwIfMessageMatches(err, chplan.DuplicateLabelsetMessage):
		return &apiError{
			Kind:   ErrExecution,
			Err:    errors.New(chplan.DuplicateLabelsetMessage),
			Status: http.StatusUnprocessableEntity,
		}
	// Same class again: a vector-vector binary operator found more than one
	// series per matching key on the side that must carry exactly one.
	// Upstream raises it while building its match groups, refusing to pick a
	// winner, so it is a 422 errorType=execution here too with upstream's
	// verbatim wording.
	case isRefusal(err, httperr.RefusalManyToManyMatch):
		return &apiError{
			Kind:   ErrExecution,
			Err:    errors.New(chplan.ManyToManyMatchMessage),
			Status: http.StatusUnprocessableEntity,
		}
	// The same family on the other operand: a one-to-one match whose left
	// operand matched one right series twice, or a group_x whose "many"
	// operand produced one result label set twice. Upstream raises both
	// while it matches, so they are 422 errorType=execution with
	// upstream's verbatim wording too.
	case isRefusal(err, httperr.RefusalMultipleMatches):
		return &apiError{
			Kind:   ErrExecution,
			Err:    errors.New(chplan.MultipleMatchesMessage),
			Status: http.StatusUnprocessableEntity,
		}
	case isRefusal(err, httperr.RefusalGroupingLabels):
		return &apiError{
			Kind:   ErrExecution,
			Err:    errors.New(chplan.GroupingLabelsMessage),
			Status: http.StatusUnprocessableEntity,
		}
	// A different family, same shape of guard: the native-histogram
	// across-series merge (#2385) planted its OWN throwIf rather than
	// relying on ClickHouse's per-query memory cap to abort after it has
	// already allocated for a pathological shape. It is cerberus's own
	// resource bound rather than an upstream-parity rejection, so it takes
	// the same 422 errorType=execution "resource exhausted" shape as
	// memoryLimitAPIError / tooManySamplesAPIError instead of restating
	// upstream wording that does not exist for a server-side SQL engine.
	case throwIfMessageMatches(err, chplan.HistogramMergeBudgetMessage):
		return &apiError{
			Kind:   ErrExecution,
			Err:    errors.New(chplan.HistogramMergeBudgetMessage),
			Status: http.StatusUnprocessableEntity,
		}
	// Same family again: a range-window matrix query's sample fanout (#2429)
	// planted its own throwIf, upstream of the blocking per-(series, anchor)
	// regroup GROUP BY that would otherwise OOM before ClickHouse's memory
	// cap gets a chance to abort cleanly. Same 422 errorType=execution
	// "resource exhausted" shape as the histogram merge guard above.
	case throwIfMessageMatches(err, chsql.RateWindowFanoutBudgetMessage):
		return &apiError{
			Kind:   ErrExecution,
			Err:    errors.New(chsql.RateWindowFanoutBudgetMessage),
			Status: http.StatusUnprocessableEntity,
		}
	// Same family again: a histogram_quantile range-vector query's sample
	// fanout (#2447) planted its own throwIf, upstream of RangeBucketFanout's
	// blocking per-(series, anchor) collapse GROUP BY — the identical
	// mechanism #2429's guard above bounds. Same 422 errorType=execution
	// "resource exhausted" shape.
	case throwIfMessageMatches(err, chsql.RangeBucketFanoutBudgetMessage):
		return &apiError{
			Kind:   ErrExecution,
			Err:    errors.New(chsql.RangeBucketFanoutBudgetMessage),
			Status: http.StatusUnprocessableEntity,
		}
	// Same family again, RangeLWR's OWN bound (#2470) rather than
	// RangeBucketFanout's: a bare-selector range query's sample fanout,
	// guarded at a separately-calibrated threshold because RangeLWR's
	// argMax collapse is a fixed-size accumulator and does not carry
	// RangeBucketFanout's groupArray-trio risk at the same row count — see
	// lwr_fanout_bound.go's doc comment. Same 422 shape.
	case throwIfMessageMatches(err, chsql.RangeLWRFanoutBudgetMessage):
		return &apiError{
			Kind:   ErrExecution,
			Err:    errors.New(chsql.RangeLWRFanoutBudgetMessage),
			Status: http.StatusUnprocessableEntity,
		}
	// Same family again: the instant classic-histogram quantile's
	// per-series window stage carries its own per-series throwIf
	// (internal/promql's classic_bucket_window_bound.go), raised before the
	// stage folds a series. Same 422 shape.
	case throwIfMessageMatches(err, chplan.ClassicBucketWindowSeriesBudgetMessage):
		return &apiError{
			Kind:   ErrExecution,
			Err:    errors.New(chplan.ClassicBucketWindowSeriesBudgetMessage),
			Status: http.StatusUnprocessableEntity,
		}
	// Same family again: RangeBucketGridNative's own per-(series, `le` rung)
	// native rate-ladder bound (#2486/#2504) planted its own throwIf, but
	// was never wired into this switch — found investigating #2522, where
	// that gap meant every real firing of this guard fell through to the
	// generic 502 errorType=internal branch below instead of the intended
	// 422, the wire-shape half of #2522's own root cause (the OTHER half
	// was the threshold itself being miscalibrated for a low-cardinality,
	// wide-anchor query shape — see range_bucket_grid_native_bound.go's own
	// recalibration). Same 422 errorType=execution "resource exhausted"
	// shape as every other guard in this switch.
	case throwIfMessageMatches(err, chsql.RangeBucketGridNativeBudgetMessage):
		return &apiError{
			Kind:   ErrExecution,
			Err:    errors.New(chsql.RangeBucketGridNativeBudgetMessage),
			Status: http.StatusUnprocessableEntity,
		}
	// RangeBucketGridNative's SECOND, density-aware bound (issue #2523):
	// `groups x anchors` alone is not a complete cost model — a
	// high-raw-row-density query can OOM real ClickHouse at a `groups x
	// anchors` value the guard above treats as trivially safe (see
	// range_bucket_grid_native_bound.go's own "Density guard" doc). Wired
	// into this switch from the start, unlike RangeBucketGridNativeBudgetMessage
	// above, so this guard never repeats #2522's own "guard exists but
	// falls through to a generic 502" gap.
	case throwIfMessageMatches(err, chsql.RangeBucketGridNativeDensityBudgetMessage):
		return &apiError{
			Kind:   ErrExecution,
			Err:    errors.New(chsql.RangeBucketGridNativeDensityBudgetMessage),
			Status: http.StatusUnprocessableEntity,
		}
	// Cerberus issue #3252's samples-per-series-per-window pre-rejection
	// (internal/promql's exp_histogram_window_sample_bound.go). Same wire
	// contract as every arm above: a 422 naming cerberus's own axis, not a
	// 502 blaming ClickHouse for a limit cerberus chose.
	case throwIfMessageMatches(err, chplan.ExpHistogramWindowSampleBudgetMessage):
		return &apiError{
			Kind:   ErrExecution,
			Err:    errors.New(chplan.ExpHistogramWindowSampleBudgetMessage),
			Status: http.StatusUnprocessableEntity,
		}
	// Cerberus issue #3468: RangeBucketFanout's own post-collapse group-count
	// bound (lwr_fanout_bound.go's maxRangeBucketFanoutGroupRows) — a SECOND,
	// independent axis from RangeBucketFanoutBudgetMessage's pre-collapse
	// sample fanout above. Wired in from the start, per #2522's own lesson
	// (see RangeBucketGridNativeDensityBudgetMessage's case above): a guard
	// with no case here falls through to the generic 502 errorType=internal
	// branch below instead of the intended 422.
	case throwIfMessageMatches(err, chsql.RangeBucketFanoutGroupBudgetMessage):
		return &apiError{
			Kind:   ErrExecution,
			Err:    errors.New(chsql.RangeBucketFanoutGroupBudgetMessage),
			Status: http.StatusUnprocessableEntity,
		}
	}
	return nil
}

// classifyEngineError maps engine.Query / engine.QueryCursor errors to
// the per-stage apiError shape the Prom handler exposes via
// respondError. The engine wraps each stage's error in an
// engine.StageError (parse / emit / execute …); the Lang adapter further
// tags parse-vs-lower failures via parseStageError, so a parse failure
// answers 400 bad_data, a lowering refusal 422 execution, an unclassified
// execute failure 502 and anything else 500.
func classifyEngineError(err error) error {
	if err == nil {
		return nil
	}
	if ae := classifySentinelError(err); ae != nil {
		return ae
	}
	// A duration expression the engine refuses (`x[2m-2m]`, `x[5m:step()]`
	// in an instant query) is refused by reference Prometheus while it
	// builds the query, before evaluation: a query-construction error its
	// API answers 400 errorType=bad_data in the `query` parameter's
	// envelope, though cerberus only meets it once the lowering has the
	// request's step and range.
	var de *promparse.DurationError
	if errors.As(err, &de) {
		return invalidParamError(de, "query")
	}
	// A lowering rejection that reproduces one of reference's own
	// evaluation errors answers with reference's message alone.
	var ee *promql.EvaluationError
	if errors.As(err, &ee) {
		return &apiError{Kind: ErrExecution, Err: errors.New(ee.Error()), Status: http.StatusUnprocessableEntity}
	}
	var ps *parseStageError
	if errors.As(err, &ps) {
		switch ps.stage {
		case "parse":
			return &apiError{Kind: ErrBadData, Err: err, Status: http.StatusBadRequest}
		case "lower":
			return &apiError{Kind: ErrExecution, Err: err, Status: http.StatusUnprocessableEntity}
		}
	}
	// A failed value-domain guard is reference Prometheus's own
	// evaluation error — an out-of-domain topk K, an out-of-domain
	// smoothing factor — reached by running the parameter's query first.
	// It carries reference's wording verbatim and lands where reference
	// puts it: 422 errorType=execution, never the 502 bucket the guard's
	// own ClickHouse round trip would otherwise fall into.
	var ge *engine.GuardError
	if errors.As(err, &ge) {
		return &apiError{Kind: ErrExecution, Err: errors.New(ge.Error()), Status: http.StatusUnprocessableEntity}
	}
	if ae := classifyThrowIfGuardError(err); ae != nil {
		return ae
	}
	// A query whose plan composes to more SQL than ClickHouse will parse
	// (issue #2733). Nothing is broken — the shape is valid and lowers
	// cleanly, the emitter simply cannot express it in one statement the
	// server would accept — so it belongs in the same 422 errorType=execution
	// "cannot be served" class as the resource-bound guards above rather than
	// in the emit-stage 500 bucket below, which would report a user's exotic
	// query as a cerberus fault. It is also the status this exact query had
	// before issue #2728 opened the composition arm it now rides: back then it
	// was refused at LOWERING, which this function already maps to 422.
	if errors.Is(err, chsql.ErrEmittedSQLTooLarge) {
		return &apiError{Kind: ErrExecution, Err: err, Status: http.StatusUnprocessableEntity}
	}
	var se *engine.StageError
	if errors.As(err, &se) && se.Stage == engine.StageExecute {
		return &apiError{Kind: ErrInternal, Err: err, Status: http.StatusBadGateway}
	}
	return &apiError{Kind: ErrInternal, Err: err, Status: http.StatusInternalServerError}
}

// classifyMetadataError maps an error from a metadata query (/labels,
// /label/<name>/values, /series, /metadata — h.Client round trips that
// bypass the engine) onto the Prometheus error vocabulary. Every classified
// sentinel answers exactly what the query path answers for it
// (classifySentinelError): a Grafana label-browser cancel on /api/v1/labels
// is a 503 errorType=canceled here as it is on /query, the way reference
// Prometheus routes both through one returnAPIError — never a 502 that reads
// as a backend fault. A metadata query never carries the engine's execute
// stage (engine.StageExecute), so an UNCLASSIFIED failure is the upstream
// transport fault that stage would have named: 502.
func classifyMetadataError(err error) error {
	if ae := classifySentinelError(err); ae != nil {
		return ae
	}
	return &apiError{Kind: ErrInternal, Err: err, Status: http.StatusBadGateway}
}

// classifySentinelError maps every classified sentinel — the errors a
// ClickHouse round trip can surface that are NOT a backend fault — onto the
// Prometheus error vocabulary, and returns nil for anything else. It is the
// ONE list the three classifiers read (classifyEngineError for the instant
// path, classifyDrainError for the query_range cursor drain,
// classifyMetadataError for the metadata endpoints), so a sentinel answers
// the same status, errorType and telemetry reason on every endpoint of the
// head; only the unclassified remainder differs between them.
func classifySentinelError(err error) *apiError {
	// Circuit-breaker fast-fail short-circuit: when the chclient
	// breaker is OPEN, surface 503 + Retry-After directly without
	// dressing it as a 5xx "execute" failure. This is the wire
	// signal Grafana / Prom clients honour to back off rather than
	// hammer the gateway during an upstream CH outage. The header is
	// sized from the tripped breaker's own recovery interval, which
	// the error carries, so a client that honours it comes back no
	// earlier than the circuit can answer.
	if errors.Is(err, chclient.ErrCircuitOpen) {
		return &apiError{
			Kind:              ErrUnavailable,
			Err:               err,
			Status:            http.StatusServiceUnavailable,
			RetryAfterSeconds: chclient.RetryAfterSeconds(err),
		}
	}
	// Sample-budget exceedance (instant path: engine.Query drains the
	// cursor inside chclient.Client.Query, so the sentinel arrives
	// wrapped in the engine's execute stage). Prometheus parity: 422
	// errorType=execution with the upstream wire message.
	if errors.Is(err, chclient.ErrTooManySamples) {
		return tooManySamplesAPIError()
	}
	// Drain-byte-budget exceedance: the byte-axis sibling of the sample
	// budget, crossed while the eager drain buffered a wide or
	// histogram-valued result. Same 422 errorType=execution class.
	var byteBudget *chclient.DrainByteBudgetError
	if errors.As(err, &byteBudget) {
		return drainBytesAPIError(byteBudget)
	}
	// ClickHouse memory-limit abort (code 241) of a statement carrying a
	// classic-histogram quantile: the engine marks it
	// (engine.ClassicHistogramMemoryLimitError), and it answers as the
	// quantile's own guard rejection. Checked before the generic case below,
	// which the marked error also unwraps to.
	var classicMemLimit *engine.ClassicHistogramMemoryLimitError
	if errors.As(err, &classicMemLimit) {
		return classicHistogramMemoryLimitAPIError(classicMemLimit)
	}
	// ClickHouse memory-limit abort (code 241): the same
	// resource-exhausted class as the sample budget, surfaced from the
	// server side instead of the client-side drain. 422
	// errorType=execution; never a 5xx — CH is healthy when it
	// enforces a cap.
	var memLimit *chclient.MemoryLimitError
	if errors.As(err, &memLimit) {
		return memoryLimitAPIError(memLimit)
	}
	// ClickHouse read-limit refusal (codes 158 and 307, an operator-set
	// max_rows_to_read / max_bytes_to_read): the same class as the memory
	// limit above, classified by the refusal list every head shares and
	// worded the same on every head.
	//
	// A quota of the ClickHouse user (code 201) is the same exhaustion over
	// a time window: the query succeeds again once the quota's interval
	// ends. Prometheus's API has no quota of its own, so it answers as the
	// Loki and Tempo heads do, 429 with Retry-After at the interval's end,
	// errorType=unavailable, naming the resource that fired and never the
	// ClickHouse user.
	if r, ok := httperr.ClassifyRefusal(err); ok {
		switch r.Kind {
		case httperr.RefusalReadLimit:
			return &apiError{
				Kind:   ErrExecution,
				Err:    errors.New(httperr.ReadLimitMessage(r)),
				Status: http.StatusUnprocessableEntity,
				Reason: telemetry.ReasonResourceExhausted,
			}
		case httperr.RefusalQuota:
			return &apiError{
				Kind:              ErrUnavailable,
				Err:               errors.New(httperr.QuotaMessage(r)),
				Status:            http.StatusTooManyRequests,
				RetryAfterSeconds: httperr.QuotaRetryAfterSeconds(r, time.Now()),
				Reason:            telemetry.ReasonResourceExhausted,
			}
		}
	}
	// Wall-clock timeout (open path): the data-plane query hit its
	// max_execution_time cap (TIMEOUT_EXCEEDED → *QueryTimeoutError) or
	// the handler's context deadline fired before the cursor opened. 503
	// errorType=timeout, mirroring upstream Prometheus; never a 5xx — the
	// query ran exactly as long as it was allowed to.
	if isQueryTimeout(err) {
		return queryTimeoutAPIError(err)
	}
	// ClickHouse Distributed-query partial-shard-failure / stale-replica
	// rejection (cerberus issue #3078): a data shard cerberus's own
	// skip_unavailable_shards=0 / fallback_to_stale_replicas_for_
	// distributed_queries=0 pins refuse to silently paper over. 503
	// errorType=unavailable, the same class as a tripped circuit breaker —
	// ClickHouse is healthy, one shard is not.
	if httperr.IsDistributedShardErr(err) {
		return distributedShardAPIError(err)
	}
	// A ClickHouse node too old for a setting or function cerberus sent
	// (chclient.GateSettingUnsupportedError, chclient.UnknownNameError): a
	// server-side failure like any other ClickHouse rejection, 502
	// errorType=internal, but with the name and what to do about it stated
	// instead of the redacted exception.
	if errors.Is(err, chclient.ErrNodeTooOld) {
		return &apiError{Kind: ErrInternal, Err: err, Status: http.StatusBadGateway}
	}
	// Caller-initiated cancellation (open path): the client hung up before
	// the cursor opened. 503 errorType=canceled for upstream parity; the
	// telemetry reason is "canceled" rather than backend_unavailable, since
	// nothing failed — the caller stopped waiting.
	if isQueryCanceled(err) {
		return queryCanceledAPIError()
	}
	return nil
}

// wrapWithSampleProjection adds a Project on top of plan that emits
// the canonical chclient.Sample shape — (MetricName, Attributes,
// TimeUnix, Value) — adapted to whatever the inner plan's output
// schema actually exposes. Two distinct shapes are recognised:
//
//  1. Scan / Filter(Scan) — the otel_metrics_* columns are available
//     directly; project MetricName / Attributes / TimeUnix / Value.
//  2. Whatever chplan.IsDerivedShape classifies as derived — the
//     reducing and metrics-pipeline shapes whose inner SELECT exposes
//     only (group-keys…, s.ValueColumn). That classifier is the single
//     definition of the set, deliberately not restated here: this
//     docstring used to name three of the kinds while the emitter's copy
//     of the switch handled five.
//     The canonical MetricName doesn't exist in that scope; synthesise
//     it as empty string. The matrix RangeWindow exposes the per-row
//     anchor as the literal column `anchor_ts` (no inner alias to
//     s.TimestampColumn — emitWindowedArrayMatrix emits it raw); this
//     Project renames `anchor_ts` → s.TimestampColumn on the way out via
//     the projection's own Alias. The instant case has to synthesise
//     via now64().
//
// Project transparency: PromQL lowerings like `projectValueOverInner`
// (clamp / abs / unary minus / `quantile_over_time(out-of-range, ...)`
// Inf-Value fold) wrap a RangeWindow / Aggregate with a Project whose
// projections are the same (group-keys, Value) shape the inner already
// exposes — i.e., the Project replaces only the Value expression and
// does NOT widen the column set. Such Projects pass the derived-shape
// gate through; otherwise the canonical-shape branch would generate
// `SELECT MetricName, TimeUnix, ... FROM (<two-column derived>)` and
// real CH 24.x rejects the missing-column reference as 502. The
// chplan.ProjectExposesCanonical check distinguishes these "value-rewrite"
// Projects from the canonical-shape Projects upstream lowerings (LWR,
// instant fns over `temperature`, etc.) emit.
func wrapWithSampleProjection(plan chplan.Node, s schema.Metrics) (chplan.Node, error) {
	if plan == nil {
		return nil, fmt.Errorf("prom: sample projection: nil plan")
	}
	row := plan.RowType()
	kind := row.SampleKind()
	if kind == chplan.SampleKindOpaque || kind == chplan.SampleKindInvalid {
		return nil, fmt.Errorf("prom: sample projection: cannot publish %s schema", kind)
	}

	// A histogram-VALUED plan already publishes the full wire contract:
	// the canonical quartet FIRST, then the nine chplan.Histogram*Column
	// outputs that internal/chclient's cursor binds when it probes the
	// result set's final column. Re-projecting the quartet on top would
	// drop those nine, un-latch the probe, and hand every native-histogram
	// answer back as the placeholder float — so the correct wrapper here
	// is no wrapper at all. The node's physical schema is the classifier
	// for what the node actually publishes.
	//
	// A Mixed plan (chplan.MixedRowShape, cerberus issue #2330 — `or`
	// between a float-valued and a histogram-valued operand) needs the
	// identical no-op: its own SELECT already publishes the same
	// thirteen columns PLUS the trailing discriminator
	// internal/chclient's cursor probes for (shapeSampleMixed). Wrapping
	// it here would re-project just the quartet, dropping both the nine
	// histogram columns AND the discriminator — the cursor would then
	// fall back to the plain four-column shape and silently answer every
	// row as its (possibly placeholder) Value.
	if kind == chplan.SampleKindHistogram || kind == chplan.SampleKindMixed {
		projected, want, err := projectSamplePayload(plan, row, s, kind)
		if err != nil {
			return nil, err
		}
		if row.Equal(want) {
			return plan, nil
		}
		return projected, nil
	}

	attributes, err := requiredSampleRole(row, chplan.RoleAttributes, "attributes")
	if err != nil {
		return nil, err
	}
	value, err := requiredSampleRole(row, chplan.RoleValue, "value")
	if err != nil {
		return nil, err
	}
	metricName, hasMetricName := row.Find(chplan.RoleMetricName)
	timestamp, hasTimestamp := row.Find(chplan.RoleTimestamp)
	anchor, hasAnchor := row.Find(chplan.RoleAnchor)

	var metricNameProjection chplan.Projection
	if hasMetricName {
		metricNameProjection = sampleColumnProjection(metricName, s.MetricNameColumn)
	} else {
		metricNameProjection = chplan.Projection{
			Expr:  &chplan.LitString{V: ""},
			Alias: s.MetricNameColumn,
		}
	}

	var timestampProjection chplan.Projection
	cols := sampleColumns(s)
	// TimeUnix source: a matrix-shape RangeWindow exposes a real per-row
	// timestamp under the literal column `anchor_ts`, which the emitter
	// keeps offset-SHIFTED (the window/rate math keys off the shifted
	// window edge). PromQL's `offset` shifts only WHICH samples a reducing
	// window reads, not the timestamp the result is reported at, so for a
	// reducing rate/increase/*_over_time window with a non-zero offset the
	// reported timestamp is anchor_ts + Offset (the unshifted request
	// grid); reading raw `anchor_ts` here re-shifted every offset matrix
	// query's output past this handler's projection, invisible to the spec
	// goldens (which never wrap in this projection). A raw range vector /
	// subquery (Identity) reports each sample at its ACTUAL, offset-shifted
	// time, so it is left un-relabeled. Matrix schemas also publish a
	// RoleTimestamp column, but RoleAnchor must win: it is the result grid,
	// while RoleTimestamp is the source sample time.
	if isMatrixRangeWindow(plan, cols) {
		if !hasAnchor || anchor.Name == "" {
			return nil, fmt.Errorf("prom: sample projection: matrix schema is missing anchor role")
		}
		timestampProjection = sampleColumnProjection(anchor, s.TimestampColumn)
		if off, relabel := matrixWindowOffset(plan, cols); relabel {
			timestampProjection = chplan.Projection{
				Expr:  chplan.OffsetReanchoredColumnExpr(anchor.Name, off),
				Alias: s.TimestampColumn,
			}
		}
	} else if hasTimestamp {
		timestampProjection = sampleColumnProjection(timestamp, s.TimestampColumn)
	} else if hasAnchor {
		timestampProjection = sampleColumnProjection(anchor, s.TimestampColumn)
	} else {
		timestampProjection = chplan.Projection{
			Expr:  synthesizedAnchor(),
			Alias: s.TimestampColumn,
		}
	}
	projections := []chplan.Projection{
		metricNameProjection,
		sampleColumnProjection(attributes, s.AttributesColumn),
		timestampProjection,
		sampleColumnProjection(value, s.ValueColumn),
	}
	roles := []chplan.Column{
		{Name: s.MetricNameColumn, Role: chplan.RoleMetricName},
		{Name: s.AttributesColumn, Role: chplan.RoleAttributes},
		{Name: s.TimestampColumn, Role: chplan.RoleTimestamp},
		{Name: s.ValueColumn, Role: chplan.RoleValue},
	}
	// A Project that already publishes exactly the Sample quartet, in
	// order, needs no re-projection: every projection would be an identity
	// column reference, and a Project of a Project is one projection.
	// Wrapping it anyway costs a derived-query level, and ClickHouse's query
	// analysis re-walks the whole subtree beneath every such level — on a
	// deep plan (the native histogram quantile) one identity wrapper
	// measured as a tenth of the request's planning time.
	if _, projected := plan.(*chplan.Project); projected &&
		row.Equal(chplan.Schema{Columns: roles}) && identityProjections(projections) {
		return plan, nil
	}
	return &chplan.Project{Input: plan, Projections: projections, Roles: roles}, nil
}

// identityProjections reports whether every projection re-publishes a
// column under its own name, i.e. the Project would not change the row.
func identityProjections(projections []chplan.Projection) bool {
	for _, projection := range projections {
		ref, ok := projection.Expr.(*chplan.ColumnRef)
		if !ok || (projection.Alias != "" && projection.Alias != ref.Name) {
			return false
		}
	}
	return true
}

func sampleColumnProjection(column chplan.Column, outputName string) chplan.Projection {
	projection := chplan.Projection{Expr: &chplan.ColumnRef{Name: column.Name}}
	if column.Name != outputName {
		projection.Alias = outputName
	}
	return projection
}

func requiredSampleRole(row chplan.Schema, role chplan.ColumnRole, label string) (chplan.Column, error) {
	column, ok := row.Find(role)
	if !ok || column.Name == "" {
		return chplan.Column{}, fmt.Errorf("prom: sample projection: %s schema is missing %s role", row.SampleKind(), label)
	}
	return column, nil
}

func projectSamplePayload(
	plan chplan.Node,
	row chplan.Schema,
	s schema.Metrics,
	kind chplan.SampleKind,
) (chplan.Node, chplan.Schema, error) {
	roles := []struct {
		role  chplan.ColumnRole
		label string
		name  string
	}{
		{chplan.RoleMetricName, "metric-name", s.MetricNameColumn},
		{chplan.RoleAttributes, "attributes", s.AttributesColumn},
		{chplan.RoleTimestamp, "timestamp", s.TimestampColumn},
		{chplan.RoleValue, "value", s.ValueColumn},
	}
	want := chplan.Schema{Columns: make([]chplan.Column, 0, len(roles)+len(chplan.HistogramPayloadColumns())+1)}
	projections := make([]chplan.Projection, 0, cap(want.Columns))
	for _, required := range roles {
		column, err := requiredSampleRole(row, required.role, required.label)
		if err != nil {
			return nil, chplan.Schema{}, err
		}
		projections = append(projections, chplan.Projection{
			Expr:  &chplan.ColumnRef{Name: column.Name},
			Alias: required.name,
		})
		want.Columns = append(want.Columns, chplan.Column{Name: required.name, Role: required.role})
	}
	for _, field := range chplan.HistogramPayloadColumns() {
		column, ok := row.ByName(field.Name)
		if !ok || column.Role != chplan.RoleHistogramField {
			return nil, chplan.Schema{}, fmt.Errorf("prom: sample projection: %s schema is missing histogram field %q", kind, field.Name)
		}
		projections = append(projections, chplan.Projection{Expr: &chplan.ColumnRef{Name: column.Name}, Alias: field.Name})
		want.Columns = append(want.Columns, field)
	}
	if kind == chplan.SampleKindMixed {
		discriminator, err := requiredSampleRole(row, chplan.RoleDiscriminator, "discriminator")
		if err != nil {
			return nil, chplan.Schema{}, err
		}
		projections = append(projections, chplan.Projection{
			Expr:  &chplan.ColumnRef{Name: discriminator.Name},
			Alias: chplan.MixedDiscriminatorColumn,
		})
		want.Columns = append(want.Columns, chplan.Column{Name: chplan.MixedDiscriminatorColumn, Role: chplan.RoleDiscriminator})
	}
	return &chplan.Project{Input: plan, Projections: projections, Roles: want.Columns}, want, nil
}

// isMatrixRangeWindow reports whether the plan root is a matrix-shape
// RangeWindow — i.e., one that emits N rows per series (one per anchor
// across [End-OuterRange, End] spaced by Step) and exposes `anchor_ts`
// as a per-row column. Set by PromQL subquery lowering.
//
// "Plan root" here is "after walking past any value-rewrite Projects"
// — `projectValueOverInner` (RangeWindow case) drops a Project on top
// that keeps the same `[Attributes, ..., Value]` shape, including the
// `anchor_ts` passthrough when the inner is matrix-shape. The outer
// Project's projections still reference `anchor_ts` by name, so the
// `wrapWithSampleProjection` matrix branch can keep doing the same.
// matrixWindowOffset walks to the matrix window at plan's root and reports its
// PromQL offset and whether that offset shifts the REPORTED timestamp. Only a
// reducing (non-identity) RangeWindow / RangeWindowGridNative reports on the
// unshifted request grid, so its shifted anchor_ts must be un-shifted by adding
// Offset back. A raw range vector / subquery (RangeWindow.Identity) reports each
// sample at its actual, offset-shifted time and is left alone; a zero offset
// needs no relabel. Mirrors the emitter's gridAnchorFrag so the bare-selector
// (wrapWithSampleProjection) and wrapping-aggregate (grid-keyed) paths agree.
func matrixWindowOffset(plan chplan.Node, cols chplan.SampleColumns) (offset time.Duration, relabel bool) {
	switch v := plan.(type) {
	case *chplan.RangeWindow:
		return v.Offset, v.Offset != 0 && !v.Identity
	case *chplan.RangeWindowGridNative:
		// Native (timeSeriesRateToGrid) already reports on the UNSHIFTED request
		// grid: its anchor axis is built with nativeGridTimeBoundFrag(_, 0) and
		// Offset is folded ONLY into the aggregate's membership window
		// (range_window_grid_native.go — "Offset must NOT move the reported
		// timestamps"). So its bare anchor_ts is the grid value already, unlike
		// the fan-out RangeWindow whose bare anchor_ts is offset-SHIFTED.
		// Re-shifting it here would double-shift a native `rate(m[r] offset o)`
		// by +o. Never relabel native.
		return 0, false
	case *chplan.Project:
		return matrixWindowOffset(v.Input, cols)
	case *chplan.Filter:
		return matrixWindowOffset(v.Input, cols)
	case *chplan.Aggregate:
		if chplan.AggregatePreservesMatrixGrid(v, cols) {
			return matrixWindowOffset(v.Input, cols)
		}
	}
	return 0, false
}

// isMatrixRangeWindow and matrixWindowOffset walk the same spine and must
// cross the same nodes: the first decides that `anchor_ts` is the timestamp
// source, the second decides how that column is relabeled, and a node one
// crosses while the other stops at yields an offset-relabel applied to a
// column nobody selected.
func isMatrixRangeWindow(plan chplan.Node, cols chplan.SampleColumns) bool {
	switch v := plan.(type) {
	case *chplan.RangeWindow:
		// v.DownsampleTier is ORed in separately from v.OuterRange > 0
		// (cerberus issue #2804 investigation): emitRangeWindowDownsampleTier
		// (internal/chsql/range_window_downsample_tier.go) ALWAYS projects a
		// real per-row anchor_ts column whenever DownsampleTier is set —
		// downsampleTierEligible requires Step > 0 and Start/End pinned but
		// deliberately never reads OuterRange, so a query_range request with
		// Start == End (a legitimate single-point grid: OuterRange =
		// End.Sub(Start) = 0) still resolves to exactly one real anchor and
		// still emits anchor_ts. `OuterRange > 0` alone matches the plain
		// fan-out family's own invariant (chsql's emitWindowedArray gates its
		// identical matrix-vs-instant choice on that same field) but
		// under-fires for this decoupled tier shape, mis-synthesising `now()`
		// over an otherwise-correct row. See wrapRangeWindowPreserveName's
		// own doc (internal/promql/lower.go) for the sibling fix and the
		// executed regression this shape tripped.
		return v.OuterRange > 0 || v.DownsampleTier
	case *chplan.RangeWindowGridNative:
		// The native timeSeriesRateToGrid path is always matrix-shape: it
		// explodes the grid into one row per anchor and surfaces the
		// per-row `anchor_ts` column, exactly like the fan-out matrix
		// RangeWindow. The TimeUnix source is therefore that column, not
		// the now64() instant synthesis.
		return true
	case *chplan.Project:
		return isMatrixRangeWindow(v.Input, cols)
	case *chplan.Filter:
		return isMatrixRangeWindow(v.Input, cols)
	case *chplan.Aggregate:
		// An Aggregate keyed on (Attributes, anchor_ts) re-publishes the
		// grid it was handed — the duplicate-labelset guard's shape — so
		// the window underneath it is still the timestamp source. One that
		// folds the grid (a PromQL `sum by (…)`) is not crossed: it reports
		// on the step axis through its own alias, and reading `anchor_ts`
		// off its output scope selects an identifier it never exposed.
		return chplan.AggregatePreservesMatrixGrid(v, cols) &&
			isMatrixRangeWindow(v.Input, cols)
	}
	return false
}

// synthesizedAnchor returns the CH expression cerberus stamps on
// rate / count_over_time / … sample rows for query_range bucketing.
// Equivalent to `now64(9) - toIntervalNanosecond(5e9)` — 5 seconds
// before CH-now. See the docstring on wrapWithSampleProjection's
// derived-shape branch for the rationale.
func synthesizedAnchor() chplan.Expr {
	return chplan.NowNanoMinusStaleness()
}

// sampleColumns names the canonical chclient.Sample shape in the form
// the shared chplan classifiers take. The HTTP layer holds those four
// names on schema.Metrics; this is the one place it converts between the
// two spellings of the same four names.
func sampleColumns(s schema.Metrics) chplan.SampleColumns {
	return chplan.SampleColumns{
		MetricName: s.MetricNameColumn,
		Attributes: s.AttributesColumn,
		Timestamp:  s.TimestampColumn,
		Value:      s.ValueColumn,
	}
}

// toVector groups samples by label set, picks the latest value per series,
// and emits a Prom-shaped vector result. ts is the eval timestamp the
// caller asked for; we stamp every sample with it (Prometheus convention).
//
// Series are emitted in the order their first sample arrived. Prometheus
// returns an instant vector in the order its evaluation produced it, which
// sort(), sort_desc() and sort_by_label() define, and their lowerings order
// the statement's rows the same way.
func toVector(samples []chclient.Sample, ts time.Time) []VectorSample {
	type latest struct {
		labels    map[string]string
		ts        time.Time
		value     float64
		histogram *chclient.HistogramValue
		// position is the series' place in the vector: the order of its
		// first sample.
		position int
	}

	bySeries := map[string]latest{}
	memo := newLabelMemo(len(samples))
	for _, s := range samples {
		labels := memo.normalize(s)
		key := format.CanonicalKey(labels)
		cur, ok := bySeries[key]
		position := len(bySeries)
		if ok {
			position = cur.position
		}
		if !ok || s.Timestamp.After(cur.ts) {
			bySeries[key] = latest{labels: labels, ts: s.Timestamp, value: s.Value, histogram: s.Histogram, position: position}
		}
	}

	out := make([]VectorSample, len(bySeries))
	stamp := float64(ts.UnixMilli()) / 1e3
	for _, l := range bySeries {
		vs := VectorSample{Metric: l.labels}
		if l.histogram != nil {
			hs := histogramSample(ts, l.histogram)
			vs.Histogram = &hs
		} else {
			vs.Value = &Sample{stamp, formatWireFloat(l.value)}
		}
		out[l.position] = vs
	}
	return out
}

// matrixFromCursor drains the cursor row-by-row and emits one Matrix
// sample per row at the row's TimeUnix.
//
// The Pool-AK range-mode rework makes every PromQL `query_range`
// plan emit one row per (series, step anchor) on the SQL side —
// each row already carries the per-step LWR-resolved value at the
// correct anchor timestamp. The matrix-shape RangeWindow path (rate
// / *_over_time / subquery) follows the same per-anchor contract.
// So the matrix pivot is now a trivial row → sample copy keyed by
// canonical series key, with no step-grid iteration or carry-forward
// dance.
//
// Empty-window anchors are dropped by the SQL itself (the per-step
// LWR yields no row when no sample falls in `(anchor-5m, anchor]`;
// the matrix RangeWindow's `length(window_vals) >= N` predicate
// drops empty rate / *_over_time windows). The pivot mirrors that
// behaviour by simply not emitting a sample at an anchor for which
// no row was returned — preserving Prom's "no sample for an empty
// staleness window" rule end-to-end.
//
// Rows whose Timestamp falls outside `[start, end]` are clipped so a
// drifted server-side `now64(9)` (legacy bare-selector instant
// shapes) never lands a stray point past the request window.
//
// Memory complexity: each row is appended DIRECTLY into its series'
// final MatrixSample (see the index map below) as it comes off the
// cursor — there is no separate whole-result raw-row buffer held
// alongside the matrix being built. Peak resident memory is therefore
// whatever `out` itself costs: the matrix this call returns, which the
// caller always needs in full (respondRangeMatrix marshals one JSON
// document covering every series — see httperr.WriteJSON's doc comment
// for why that marshal is deliberately not streamed). What this
// replaces is the OLD shape, which held that same final matrix's data
// TWICE at peak — once as raw chclient.Sample rows in a per-series
// map keyed by every row seen, and again as the converted MatrixSample
// slice — because nothing guaranteed a series' rows arrived together,
// so every row of the whole result had to be buffered before any
// series could be known complete.
//
// What removed that guarantee's absence: prom/lang.go's
// RangeSeriesOrder wraps route A's emitted SQL — never the shared plan the
// solver classifies; see that function's doc comment for why the split
// matters — in a `SELECT * FROM (...) ORDER BY mapSort(Attributes),
// TimeUnix`, so a route-A cursor hands this function one series' rows
// together and ascending by timestamp. Appending straight into
// `out[index[key]]` on each row relies on that ordering only for the
// MEMORY property (a route-A drain then touches each series in one burst,
// so resident state never exceeds the widest single series); it does not
// rely on it for CORRECTNESS, on two independent levels:
//
//   - A route-B (solver-routed) drain concatenates K per-shard cursors
//     that are each independently ordered (their own SQL never gets
//     RangeSeriesOrder's rewrite — see that function's doc comment) but
//     NOT merged against one another (solver.shardCursor drains shard 0
//     to exhaustion, then shard 1, ...), so one series' rows can arrive
//     in several separate later-arriving bursts instead of one —
//     appending on lookup handles that identically: the series' entry is
//     found again by its canonical key and the new points land after the
//     ones already there. Because the K anchor slices are disjoint and
//     oldest-first (docs/solver.md), a later burst's timestamps are all
//     STRICTLY after the previous burst's, so appending in arrival order
//     still yields an ascending Values/Histograms list for route B too.
//   - Should any of that reasoning ever be wrong for some plan shape —
//     or a row simply arrives out of order within what was supposed to be
//     one ascending burst — maxSeen below catches the regression and
//     re-sorts that ONE series' accumulated points, so the OUTPUT is
//     always correctly ordered regardless of what order the cursor
//     actually delivered rows in. The ordering is a peak-memory + CPU
//     optimisation for the common route-A case, never a correctness
//     precondition.
func matrixFromCursor(
	cursor chclient.Cursor,
	start, end time.Time,
	_ time.Duration,
) ([]MatrixSample, error) {
	// index maps a series' canonical label key to its position in
	// out/maxSeen, so a row for an already-known series appends directly
	// rather than re-buffering. maxSeen[i] is the greatest Timestamp
	// appended to out[i] so far, the running check that lets a regression
	// trigger the defensive re-sort described above.
	index := make(map[string]int)
	out := make([]MatrixSample, 0)
	maxSeen := make([]time.Time, 0)

	// Memoise the per-row label normalisation by interned-map identity so
	// a series with K samples normalises once, not K times — see labelMemo.
	memo := newLabelMemo(0)
	for cursor.Next() {
		s := cursor.Sample()
		labels := memo.normalize(s)
		key := format.CanonicalKey(labels)

		i, ok := index[key]
		if !ok {
			i = len(out)
			index[key] = i
			out = append(out, MatrixSample{Metric: labels})
			maxSeen = append(maxSeen, time.Time{})
		}

		if s.Timestamp.Before(start) || s.Timestamp.After(end) {
			continue
		}
		outOfOrder := !maxSeen[i].IsZero() && s.Timestamp.Before(maxSeen[i])
		appendMatrixPoint(&out[i], s)
		if outOfOrder {
			sortMatrixSamplePoints(&out[i])
		} else {
			maxSeen[i] = s.Timestamp
		}
	}
	if err := cursor.Err(); err != nil {
		return nil, err
	}

	// Reference Prometheus returns range-query series sorted by labels, and
	// the prometheus/compliance differential tester compares the two
	// `model.Matrix` slices ORDER-SENSITIVELY (cmp.Diff, no pre-sort) — so an
	// unsorted matrix (first-seen order here) diffs against reference even
	// when every series + sample is identical. The instant sibling
	// matrixFromSamples sorts the same way. The sort is over one entry per
	// SERIES, never per row.
	sortSeriesByLabels(out, matrixMetric)

	// Filter out any series left with zero in-window points, in place —
	// same behaviour as before, just without allocating a second slice to
	// filter into.
	filtered := out[:0]
	for _, ms := range out {
		if len(ms.Values) > 0 || len(ms.Histograms) > 0 {
			filtered = append(filtered, ms)
		}
	}
	return filtered, nil
}

// sortSeriesByLabels orders series by the label set metric reads from
// each, in labels.Compare order: the order the Prometheus engine sorts a
// matrix result in (promql.Matrix's Less), and the order web/api/v1
// answers /series and /query_exemplars in. Each label set is built once
// per series, not once per comparison. The order is the label sets', so
// it is the same whatever order the series arrived in.
func sortSeriesByLabels[S any](series []S, metric func(S) map[string]string) {
	keyed := make([]labelSortEntry[S], len(series))
	for i, s := range series {
		keyed[i] = labelSortEntry[S]{set: labels.FromMap(metric(s)), item: s}
	}
	slices.SortFunc(keyed, func(a, b labelSortEntry[S]) int { return labels.Compare(a.set, b.set) })
	for i := range keyed {
		series[i] = keyed[i].item
	}
}

// labelSortEntry is one series and the label set it sorts by.
type labelSortEntry[S any] struct {
	set  labels.Labels
	item S
}

// matrixMetric is a matrix series' label set, for [sortSeriesByLabels].
func matrixMetric(ms MatrixSample) map[string]string { return ms.Metric }

// vectorMetric is a vector series' label set, for [sortSeriesByLabels].
func vectorMetric(vs VectorSample) map[string]string { return vs.Metric }

// sortMatrixSamplePoints restores ascending-timestamp order in ms.Values and
// ms.Histograms independently. matrixFromCursor's happy path never needs
// this — RangeSeriesOrder's SQL-side ordering (route A) or the disjoint,
// oldest-first shard composition (route B) already deliver each series'
// points ascending — so this only runs on the rare regression that
// invalidates one of those two guarantees for a given row. Each Sample's
// first element is the wire timestamp (seconds, float64 — see
// appendMatrixPoint / histogramSample), the same convention for both a
// float-valued and a histogram-valued point.
func sortMatrixSamplePoints(ms *MatrixSample) {
	sort.Slice(ms.Values, func(a, b int) bool {
		return ms.Values[a][0].(float64) < ms.Values[b][0].(float64)
	})
	sort.Slice(ms.Histograms, func(a, b int) bool {
		return ms.Histograms[a][0].(float64) < ms.Histograms[b][0].(float64)
	})
}

// apiError is a package-local alias for the shared [httperr.Error]
// carrier so the existing in-package callsites can stay literal.
type apiError = httperr.Error

// respondError is the single error-envelope writer for this head. Every
// error path funnels through it, which is why it is also where the
// `cerberus_error_reason` label is decided: one classification, recorded
// before any envelope is written, so no error path can report a status
// without a reason. See httperr.TelemetryReason for why the status alone
// cannot name a timeout or a per-query budget refusal.
func (h *Handler) respondError(ctx context.Context, w http.ResponseWriter, err error) {
	telemetry.SetReason(ctx, httperr.TelemetryReason(err))
	// Circuit-breaker fast-fail short-circuit applies regardless of
	// whether the callsite pre-wrapped the chclient error in its own
	// *apiError. The inner ErrCircuitOpen would otherwise be masked
	// by the outer wrap (`&apiError{Status: 502, Err: chclient...}`);
	// errors.Is rescues both shapes (bare and wrapped) for the
	// 503 + Retry-After treatment.
	if errors.Is(err, chclient.ErrCircuitOpen) {
		w.Header().Set("Retry-After", strconv.Itoa(chclient.RetryAfterSeconds(err)))
		writeError(w, http.StatusServiceUnavailable, ErrUnavailable, err)
		return
	}
	var apiErr *apiError
	if errors.As(err, &apiErr) {
		if apiErr.RetryAfterSeconds > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(apiErr.RetryAfterSeconds))
		}
		writeError(w, apiErr.Status, apiErr.Kind, apiErr.Err)
		return
	}
	// A bare classified sentinel — a per-query resource-limit rejection (the
	// sample budget, now enforced on metadata drains too,
	// chclient.drainBudgetExceeded; the CH memory cap), a wall-clock
	// timeout, a caller cancellation, a Distributed shard outage — answers
	// exactly what every other classifier of this head answers for it
	// (classifySentinelError), rather than the generic 500 below. A callsite
	// that pre-wrapped its own *apiError already returned above, so this
	// only reclassifies the raw sentinels.
	if ae := classifySentinelError(err); ae != nil {
		if ae.RetryAfterSeconds > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(ae.RetryAfterSeconds))
		}
		writeError(w, ae.Status, ae.Kind, ae.Err)
		return
	}
	writeError(w, http.StatusInternalServerError, ErrInternal, err)
}

// writeJSON wraps [httperr.WriteJSON] so package-local callsites stay
// unqualified. The shared helper handles Content-Type + status + body
// encoding identically across all three handlers.
func writeJSON(w http.ResponseWriter, status int, body any) {
	httperr.WriteJSON(w, status, body)
}

// panicEnvelope is the [telemetry.PanicRenderer] for the Prom head: when
// QueryMiddleware recovers a handler panic before any response was
// committed, it renders the canonical Prom 500 envelope so Grafana sees
// `{status:"error", errorType:"internal"}` instead of a dropped
// connection. The recovered value + stack are logged by the middleware
// via the OTLP slog bridge; this only shapes the wire response.
func panicEnvelope(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusInternalServerError, ErrInternal,
		errors.New("internal server error"))
}

// writeError emits the Prom JSON envelope `{status, errorType, error}`.
// The envelope shape is wire-format invariant — Grafana parses it
// directly — so it stays per-handler rather than living in httperr.
//
// The `error` text never carries the engine's `engine: <stage>: ` envelope
// (engine.StageError): reference Prometheus answers an error in its own
// words, and the stage is an internal classification the status and
// errorType already state.
func writeError(w http.ResponseWriter, status int, kind string, err error) {
	httperr.WriteJSON(w, status, Response{
		Status:    "error",
		ErrorType: kind,
		Error:     withoutEngineStages(chclient.SafeMessage(err), err),
	})
}

// withoutEngineStages removes from msg, err's rendered text, the
// `engine: <stage>: ` envelope of every engine.StageError in err's chain,
// outermost first.
func withoutEngineStages(msg string, err error) string {
	var se *engine.StageError
	for errors.As(err, &se) {
		envelope := strings.TrimSuffix(se.Error(), se.Err.Error())
		msg = strings.Replace(msg, envelope, "", 1)
		err = se.Err
	}
	return msg
}
