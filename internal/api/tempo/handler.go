package tempo

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gogo/protobuf/jsonpb"
	"github.com/gogo/protobuf/proto"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"

	"github.com/tsouza/cerberus/internal/thirdparty/tempopb"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"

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
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/telemetry"
	traceql_lower "github.com/tsouza/cerberus/internal/traceql"
)

// tracer emits the `parse` pipeline-stage span before the TraceQL
// parser runs.
var tracer = otel.Tracer("github.com/tsouza/cerberus/internal/api/tempo")

// parseExpr wraps traceql.Parse in a `parse` pipeline-stage span. The
// QL identifier and the (truncated) query string land on the span as
// `cerberus.ql` + `cerberus.query`.
func parseExpr(ctx context.Context, query string) (*traceql.RootExpr, error) {
	return parseExprWith(ctx, query, traceql.Parse)
}

// parseLenientExpr keeps tag-autocomplete parsing on the same traced parse
// stage while allowing the half-typed matcher shape Tempo documents for V2
// discovery routes.
func parseLenientExpr(ctx context.Context, query string) (*traceql.RootExpr, error) {
	return parseExprWith(ctx, query, traceql.ParseLenient)
}

func parseExprWith(
	ctx context.Context,
	query string,
	parse func(string) (*traceql.RootExpr, error),
) (*traceql.RootExpr, error) {
	_, span := tracer.Start(ctx, cerbtrace.SpanParse,
		trace.WithAttributes(cerbtrace.ParseAttrs("traceql", query)...))
	defer span.End()
	expr, err := parse(query)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}
	return expr, nil
}

// Querier is the subset of *chclient.Client the Handler needs. Stub
// shape mirrors api/prom + api/loki for the same test reasons.
//
// QueryStrings backs the /api/search/tags + /api/search/tag/<name>/values
// endpoints, which expect a single-string-column result rather than the
// chclient.Sample shape.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) ([]chclient.Sample, error)
	QueryStrings(ctx context.Context, sql string, args ...any) ([]string, error)
}

// guardedQuerier wraps the Querier the Tempo handlers call directly and runs
// the universal spans-scan partition-pruning guard (chsql.GuardEmittedSQL) over
// every SQL string before it reaches ClickHouse. It is the bypass-proof closure
// for the otel_traces-SQL paths that do NOT flow through chsql.Emit: the
// string-result discovery endpoints (/search/tags + /search/tag/{name}/values),
// the trace root lookup, and the exemplars execution. Any future handler that
// executes spans SQL via h.Client is guarded by construction — there is no
// per-call site to forget.
//
// The metrics matrix path is deliberately NOT routed through this wrapper: the
// engine holds the raw Querier so its optional CursorQuerier / memoryCapQuerier
// surfaces survive (wrapping would strip them and disable streaming), and that
// path is already guarded at emit by chsql.Emit. The guard is a no-op on SQL
// with no otel_traces scan, so double-guarding the exemplars statement (once in
// EmitMetricsExemplars, once here on execute) is harmless.
//
// spansTable is the configured schema spans table; it is threaded onto the
// guard ctx (chsql.WithSpansTable) so a non-default table name is matched even
// though the handler request ctx is not engine-threaded with it.
//
// Every statement it sends also carries the engine's spill thresholds
// (engine.Engine.WithSpillThresholds), so a high-cardinality tag-discovery
// DISTINCT, or the exemplars and structural phase-A statements over a rooted
// closure, spills to disk instead of aborting at the per-query memory cap
// where the engine's own statement over the same data completes. h is read at
// dispatch so the Engine in force when the statement runs sizes them.
type guardedQuerier struct {
	inner      Querier
	spansTable string
	h          *Handler
}

func (g *guardedQuerier) stamp(ctx context.Context) context.Context {
	return g.h.Engine.WithSpillThresholds(ctx)
}

func (g *guardedQuerier) guard(ctx context.Context, sql string) error {
	return chsql.GuardEmittedSQL(chsql.WithSpansTable(ctx, g.spansTable), sql)
}

func (g *guardedQuerier) Query(ctx context.Context, sql string, args ...any) ([]chclient.Sample, error) {
	if err := g.guard(ctx, sql); err != nil {
		return nil, err
	}
	return g.inner.Query(g.stamp(ctx), sql, args...)
}

func (g *guardedQuerier) QueryStrings(ctx context.Context, sql string, args ...any) ([]string, error) {
	if err := g.guard(ctx, sql); err != nil {
		return nil, err
	}
	return g.inner.QueryStrings(g.stamp(ctx), sql, args...)
}

// Handler implements the Tempo HTTP API endpoints cerberus speaks.
// Mount it via Handler.Mount(mux). The current surface covers
// /api/echo, /api/status/version, /api/search, /api/search/recent,
// /api/search/tags, /api/search/tag/{name}/values (plus the V2
// variants under /api/v2/), and /api/traces/{id}.
type Handler struct {
	Client    Querier
	Schema    schema.Traces
	Optimizer *optimizer.Driver
	Logger    *slog.Logger
	Version   string

	// Engine runs the shared parse → wrap-projection → optimize →
	// emit → execute pipeline for /api/search and /api/traces/{id}.
	// The string-result endpoints (/api/search/tags etc.) still call
	// Client.QueryStrings directly because the engine surface is
	// row-oriented today.
	Engine *engine.Engine
	// lang is the TraceQL adapter Engine calls for parse + wrap.
	lang *traceqlLang

	// Limiter caps in-flight Tempo API requests. nil disables the
	// admission middleware. Wired from CERBERUS_ADMIT_TEMPO.
	Limiter *admit.Limiter

	// StructuralTwoPhase enables the search->hydrate two-phase split for eligible
	// structural queries (CERBERUS_TEMPO_STRUCTURAL_TWO_PHASE, default true). When
	// false every search takes the traditional single wide query. New() defaults
	// it true; cmd/ overrides from config.
	StructuralTwoPhase bool

	// ExternalTraceIDPush is the resolved chopt trace_id_external_table
	// verdict, ANDed with Config.ClickHouse.Protocol==clickhouse.Native
	// (cmd/cerberus's buildExternalTraceIDPush) — cerberus issue #2783. When
	// true, runTwoPhase's phase-B restriction may push the phase-A
	// TraceId set as a native-protocol external table instead of splicing it
	// as a literal IN list once the literal's estimated size crosses
	// traceIDLiteralByteBudget; see restrictStructural. false (New()'s
	// default, matching every un-wired Handler in tests) keeps every phase-B
	// restriction on the pre-#2783 literal path, byte-identical.
	ExternalTraceIDPush bool

	// QueryTimeout is the default per-request wall-clock budget every query
	// entrypoint installs — the HTTP handlers via applyQueryTimeout, the
	// gRPC RPCs via Service.queryContext — wired from
	// Config.ClickHouse.QueryTimeout, the same knob prom and loki draw
	// theirs from. It is the Go-side watchdog that unblocks a hung handler
	// and releases its admit slot + pooled connection even if the
	// server-side ClickHouse cap somehow doesn't fire. Zero disables the
	// backstop entirely (the pre-#2302 behaviour). Tempo's wire format has
	// no `?timeout=` convention of its own, so in practice this static
	// default is the only source of the budget — see applyQueryTimeout.
	QueryTimeout time.Duration

	// TagCatalogEnabled reports whether internal/schema/ddl provisioned
	// the tempo_tag_catalog refreshable materialized view (cerberus issue
	// #2771) — the resolved chopt tempo_tag_catalog_mv verdict, wired from
	// Config.SchemaTempoTagCatalogMV in cmd/cerberus. false (the default,
	// matching every un-wired Handler in tests) leaves the tag-discovery
	// endpoints on their existing live attribute-map scan unconditionally,
	// byte-identical to before this feature existed. Mirrors
	// internal/api/loki.Handler.LabelCatalogEnabled.
	TagCatalogEnabled bool

	// Strategies holds the chsql.SchemaStrategies the boot requirements
	// check resolved for every signal's tables, wired in cmd/cerberus and
	// updated by the schema re-probe when the tables appear after boot.
	// Every TraceQL statement of a request renders under the one snapshot of
	// the traces ones the request took (WithRequestStrategies,
	// tracesStrategies): the engine's through the Lang the handler hands it,
	// the statements the handler builds itself directly. A nil cell loads
	// the zero value, which renders every traces attribute column as a Map.
	Strategies *chsql.SchemaStrategiesCell
}

// tracesStrategies returns the traces SchemaStrategies a request renders
// under: the snapshot WithRequestStrategies took when the request entered
// the handler, or what Strategies holds now for a ctx that carries none.
func (h *Handler) tracesStrategies(ctx context.Context) chsql.SchemaStrategies {
	return h.Strategies.RequestStrategies(ctx, chsql.SignalTraces)
}

// WithRequestStrategies returns ctx carrying the traces SchemaStrategies
// Strategies holds now: the one snapshot every statement of the request
// renders under. Every HTTP route Mount registers takes it, and the gRPC
// service takes it for every RPC.
func (h *Handler) WithRequestStrategies(ctx context.Context) context.Context {
	return h.Strategies.WithRequestStrategies(ctx, chsql.SignalTraces)
}

// New constructs a Handler with the seed optimizer wired in.
func New(client Querier, s schema.Traces, version string, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	opt := optimizer.Default()
	// Handlers that execute otel_traces SQL directly (string-result discovery
	// endpoints, root lookup, exemplars) go through the guarded wrapper so the
	// spans-scan partition-pruning invariant holds by construction and each
	// statement carries the Engine's spill thresholds. The Engine
	// keeps the raw client: its matrix path is already guarded at emit by
	// chsql.Emit, and wrapping would hide the client's optional CursorQuerier /
	// memoryCapQuerier surfaces and disable streaming.
	h := &Handler{
		Schema:             s,
		Optimizer:          opt,
		Logger:             logger,
		Version:            version,
		Engine:             &engine.Engine{Optimizer: opt, Client: client},
		StructuralTwoPhase: true,
	}
	h.Client = &guardedQuerier{inner: client, spansTable: s.SpansTable, h: h}
	h.lang = &traceqlLang{schema: s, strategies: h.tracesStrategies}
	return h
}

// Lang exposes the TraceQL engine.Lang adapter wired into the Handler.
// Sibling surfaces (the gRPC StreamingQuerier in internal/api/tempo/grpc)
// reuse this so the parse + lower + wrap-projection pipeline is shared
// byte-for-byte with the HTTP /api/search path — the only divergence is
// the response serialisation.
func (h *Handler) Lang() engine.Lang { return h.lang }

// ToTraceSummaries is the package-level export of the toTraceSummaries
// shaper used by /api/search. The gRPC Search RPC (see
// internal/api/tempo/grpc/search.go) calls it to translate the cursor's
// chclient.Sample stream into the per-trace summary shape that maps
// onto tempopb.TraceSearchMetadata.
//
// Returns (summaries, missingRootTraceIDs); see toTraceSummaries for
// the per-row grouping + root-resolution semantics. Equivalent to
// calling toTraceSummaries directly inside the tempo package; the
// re-export exists purely so external callers don't depend on an
// unexported helper.
//
// spss caps the spans collected into each summary's SpanSet (Tempo's
// `spss` / SpansPerSpanSet request param); <= 0 applies
// DefaultSpansPerSpanSet.
//
// meta is the engine.Result.Meta of the query that produced samples. It
// carries the per-query response-shaping bits the row stream cannot —
// today whether the query named the `name` intrinsic (see observeSpan) —
// so passing a zero Meta silently shapes the response as if it hadn't.
func ToTraceSummaries(samples []chclient.Sample, spss int, meta engine.Meta) ([]TraceSummary, []string) {
	return toTraceSummaries(samples, spss, meta)
}

// ResolveMissingRoots issues the follow-up CH lookup that recovers root-
// span identity + trace-wide duration for traces whose result set
// lacked a true root row (typical for structural-join queries and
// `{ status = error }` style predicates that only match child spans),
// then patches the affected summaries in place. Mirrors the HTTP
// handler's post-search resolution step so the gRPC Search RPC produces
// byte-equivalent trace metadata for the same TraceQL input.
//
// `missing` may be nil/empty (no-op fast path). Returns a non-nil error
// only when the follow-up CH query fails — callers typically log + ignore
// (the earliest-span fallback in summaries stays in place), matching the
// HTTP handler's "best-effort" semantics.
func (h *Handler) ResolveMissingRoots(ctx context.Context, summaries []TraceSummary, missing []string) error {
	if len(missing) == 0 {
		return nil
	}
	roots, err := h.resolveTraceRoots(ctx, missing)
	if err != nil {
		return err
	}
	applyRootMetadata(summaries, roots)
	return nil
}

// ResolveSearchRoots patches the summaries whose trace ids are in missing
// with their root metadata, as ResolveMissingRoots does, for summaries shaped
// from run. When the search already looked up its chosen traces' roots
// (SearchRun), that answer is reused for the missing ones and no lookup is
// issued; otherwise it is ResolveMissingRoots.
func (h *Handler) ResolveSearchRoots(ctx context.Context, run SearchRun, summaries []TraceSummary, missing []string) error {
	if len(missing) == 0 {
		return nil
	}
	if !run.rootsLooked {
		return h.ResolveMissingRoots(ctx, summaries, missing)
	}
	roots := make(map[string]rootMetadata, len(missing))
	for _, id := range missing {
		if root, ok := run.roots[id]; ok {
			roots[id] = root
		}
	}
	applyRootMetadata(summaries, roots)
	return nil
}

// Mount registers the Tempo-compatible endpoints under /api/ on mux.
// /api/echo + /api/status/version satisfy Grafana's datasource health
// check; /api/search runs a TraceQL query; /api/traces/{id} fetches a
// single trace by ID; /api/metrics/query_range evaluates a TraceQL
// metrics pipeline (`| rate()`, `| count_over_time()`, `| *_over_time(...)`)
// against the spans table and returns the matrix in Tempo's
// series-of-samples envelope (the shape Grafana's service-graph and
// metrics dashboards consume); /api/metrics/query is the instant
// variant of the same pipeline — single-bucket evaluation over
// [start, end] returning one (labels, value) per series, matching
// Tempo's translateQueryRangeToInstant wire shape.
func (h *Handler) Mount(mux *http.ServeMux) {
	// Every Tempo endpoint flows through the cerberus.queries.* counter
	// + duration middleware. /api/echo and /api/status/version
	// are health-checks and will dominate ResultOK volume — that's fine,
	// dashboards can split them out via cerberus.route if needed.
	register := func(pattern string, hf http.HandlerFunc) {
		// admit.Middleware (outer) → telemetry.QueryMiddleware (inner)
		// — same layering as the Prom + Loki heads. Rejections land
		// on cerberus.admit.rejected_total, not cerberus.queries.*.
		snapshot := func(w http.ResponseWriter, r *http.Request) {
			hf(w, r.WithContext(h.WithRequestStrategies(r.Context())))
		}
		mux.Handle(pattern, h.Limiter.Middleware(1, telemetry.QueryMiddleware("traceql", panicEnvelope, http.HandlerFunc(snapshot))))
	}
	register("GET /api/echo", h.handleEcho)
	register("GET /api/status/version", h.handleVersion)
	// Grafana's Tempo datasource probes /api/status/buildinfo on every
	// page load to gate streaming-search + metrics-summary feature
	// flags. Tempo OSS responds with the same shape /status/version
	// emits — share the handler so cerberus answers both consistently.
	register("GET /api/status/buildinfo", h.handleVersion)
	register("GET /api/search", h.handleSearch)
	register("GET /api/search/recent", h.handleSearchRecent)
	register("GET /api/search/tags", h.handleSearchTags)
	register("GET /api/search/tag/{name}/values", h.handleSearchTagValues)
	register("GET /api/v2/search/tags", h.handleSearchTagsV2)
	register("GET /api/v2/search/tag/{name}/values", h.handleSearchTagValuesV2)
	register("GET /api/traces/{id}", h.handleTraceByID)
	// /api/v2/traces/{id} is the modern Grafana Tempo datasource path —
	// the default in Grafana 11.x+ whenever the datasource's
	// `tempoApiVersion` setting is >= v2 (which is the out-of-the-box
	// default for new datasources). Unlike the v1 endpoint, reference
	// Tempo's v2 returns the response ENVELOPED in a
	// tempopb.TraceByIDResponse (`{trace, metrics, status, message}`),
	// not a bare tempopb.Trace — see upstream
	// `modules/frontend/combiner/trace_by_id_v2.go` (proto + jsonpb
	// marshal of the envelope) vs `trace_by_id.go` (bare Trace).
	// Grafana 12.x's Tempo plugin proto.Unmarshal-s the v2 body as
	// TraceByIDResponse before converting to OTLP; serving the bare v1
	// bytes on this URL misaligns the decode one message level deep and
	// dies with `proto: KeyValue: wiretype end group for non-group`
	// inside Grafana ("An error occurred within the plugin").
	register("GET /api/v2/traces/{id}", h.handleTraceByIDV2)
	register("GET /api/metrics/query_range", h.handleMetricsQueryRange)
	register("GET /api/metrics/query", h.handleMetricsQueryInstant)
}

func (h *Handler) handleEcho(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("echo"))
}

func (h *Handler) handleVersion(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, VersionResponse{
		Version:   h.Version,
		GoVersion: runtime.Version(),
	})
}

// DefaultSearchLimit / DefaultSpansPerSpanSet mirror reference Tempo's
// /api/search request defaults (pkg/api ParseSearchRequest): at most 20
// trace summaries per response, at most 3 spans per spanset. Exported so
// the gRPC StreamingQuerier Search RPC (internal/api/tempo/grpc) applies
// the same defaults when tempopb.SearchRequest leaves Limit /
// SpansPerSpanSet unset.
const (
	DefaultSearchLimit     = 20
	DefaultSpansPerSpanSet = 3
)

// MaxSearchLimit caps the `limit` request param on /api/search (and the gRPC
// Search RPC). A client-supplied limit above this is clamped rather than
// rejected so a misbehaving caller can't make the response buffer the spans of
// an unbounded number of traces. The inner SQL LIMIT bounds the trace COUNT,
// not the per-trace span count, so the response shaper still materialises every
// span of every matched trace before truncation — this cap bounds that buffer.
// Exported so the gRPC Search callsite applies the same ceiling.
const MaxSearchLimit = 1000

// DefaultSearchLookback bounds a windowless /api/search (no start/end
// params) to the most recent hour, so the trace-limit pushdown's inner
// GROUP BY TraceId scans a window instead of the whole table. Matches
// reference Tempo's "recent data" default for a search with no range.
const DefaultSearchLookback = time.Hour

// positiveIntParam parses an integer query param, returning def when the
// param is absent, malformed, or non-positive — mirroring reference
// Tempo's lenient ParseSearchRequest handling (a bad `limit` falls back
// to the default rather than erroring the search).
func positiveIntParam(r *http.Request, name string, def int) int {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

// TruncateSummaries enforces Tempo's `limit` request param on a
// toTraceSummaries result: keeps the first `limit` summaries (the slice
// arrives sorted startTimeUnixNano-desc, so these are the newest traces
// — Tempo's ordering) and filters the missing-root TraceID list down to
// the kept traces so the follow-up root lookup never queries traces the
// response won't include. limit <= 0 applies DefaultSearchLimit.
// Exported for the gRPC Search RPC, which shares the HTTP path's
// summary pipeline.
func TruncateSummaries(summaries []TraceSummary, missing []string, limit int) ([]TraceSummary, []string) {
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	if len(summaries) <= limit {
		return summaries, missing
	}
	summaries = summaries[:limit]
	if len(missing) == 0 {
		return summaries, missing
	}
	kept := make(map[string]struct{}, len(summaries))
	for _, t := range summaries {
		kept[t.TraceID] = struct{}{}
	}
	filtered := missing[:0]
	for _, id := range missing {
		if _, ok := kept[id]; ok {
			filtered = append(filtered, id)
		}
	}
	return summaries, filtered
}

// withSpanDrainBudget attaches the fail-closed wide-projection byte budget to
// ctx — a cap on the cumulative ResourceAttributes+SpanAttributes bytes a span
// drain may buffer into the Go heap before aborting. It is the byte axis every
// trace-count / time / row bound misses (a selective-but-fat-map drain heaps
// gigabytes under all of them); charged per unique span in the chclient cursor,
// so the drain aborts before the full wide set materialises. EVERY Tempo drain
// that projects the wide maps — /api/search, /api/search/recent, and
// /api/traces/{id} — routes through this one helper so no wide-map drain is left
// uncharged (trace-by-id folds the full per-span SpanAttributes and is the
// fattest of them).
func (h *Handler) withSpanDrainBudget(ctx context.Context) context.Context {
	return chclient.WithDrainByteBudget(ctx, chclient.NewTempoSpanDrainBudget())
}

// applyQueryTimeout derives the request context every Tempo HTTP query
// entrypoint runs under, via the shared [reqctx.ApplyQueryTimeout] — the
// same helper prom and loki call (the gRPC RPCs install the same budget on
// their stream context through reqctx.WithQueryBudget). Tempo's wire
// format has no `?timeout=`
// convention of its own (unlike Prometheus's `?timeout=<duration>`), so in
// practice this installs only the configured QueryTimeout default as a
// context deadline; a `?timeout=` sent anyway is still honoured by the
// shared resolution logic, harmlessly, since no Tempo client sends one
// today. Either way this closes the reliability gap #2302 described: a
// hung handler now unblocks and releases its admit slot + pooled
// connection even if the server-side ClickHouse cap doesn't fire.
//
// The caller MUST defer the returned cancel (a no-op when no deadline was
// installed). A malformed `?timeout=` is a 400 via Tempo's own error
// envelope; ok=false signals the caller already wrote the error and must
// return.
func (h *Handler) applyQueryTimeout(w http.ResponseWriter, r *http.Request) (context.Context, context.CancelFunc, bool) {
	ctx, cancel, err := reqctx.ApplyQueryTimeout(r, h.QueryTimeout)
	if err != nil {
		writeError(w, http.StatusBadRequest, "", "", err)
		return r.Context(), func() {}, false
	}
	return ctx, cancel, true
}

func (h *Handler) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	if q == "" {
		// Grafana sometimes pings /api/search with no query as a
		// health-check; return an empty result rather than an error.
		writeJSON(w, http.StatusOK, SearchResponse{Traces: []TraceSummary{}})
		return
	}
	// Tempo's /api/search honours `limit` (max trace summaries, default
	// 20) and `spss` (max spans per spanset, default 3). Grafana's
	// Traces Drilldown sends both (limit=200&spss=10 for the trace
	// list); ignoring them returns every matching trace
	// (e.g. 4937 summaries / ~755KB body for limit=200).
	limit := min(positiveIntParam(r, "limit", DefaultSearchLimit), MaxSearchLimit)
	spss := positiveIntParam(r, "spss", DefaultSpansPerSpanSet)
	// The request time window bounds the plain-search scan so /api/search
	// drains only the matching traces in [start, end] rather than the whole
	// table (the summaries-drain OOM). An invalid bound is a 400, matching
	// Tempo's own rejection of malformed start/end.
	start, end, err := parseTempoStartEnd(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "", "", err)
		return
	}
	// Bound a windowless search (hand-rolled q={} with no time range) so the
	// trace-limit pushdown's inner GROUP BY TraceId never aggregates over the
	// whole table server-side. Grafana's Traces Drilldown always sends both
	// bounds, so this only tightens the degenerate path. Mirrors reference
	// Tempo, which restricts a windowless search to recent data. A one-sided
	// window is a deliberate open-ended bound and is left as-is.
	if start.IsZero() && end.IsZero() {
		end = time.Now().UTC()
		start = end.Add(-DefaultSearchLookback)
	}

	ctx, cancel, ok := h.applyQueryTimeout(w, r)
	if !ok {
		return
	}
	defer cancel()
	// Thread the response trace limit into lowering so the nested-set
	// numbering walk only numbers the traces this response will keep —
	// without it the structure-tab `select(nestedSet*)` query numbers
	// every matched trace and peaks past the per-query memory cap (#103).
	// No-op for queries that don't carry a nested-set select.
	ctx = traceql_lower.WithSearchTraceLimit(ctx, limit)
	// Thread the request window so stampSearchTraceLimit folds it into the
	// bounded plain-search scan. No-op when both bounds are absent.
	ctx = traceql_lower.WithSearchWindow(ctx, start, end)
	ctx = h.withSpanDrainBudget(ctx)
	// Parse + lower first so the handler can inspect the lowered plan and
	// route the execution. h.lang.Parse runs the TraceQL parser + traceql.Lower
	// (with the request window / trace-limit folds already applied via the ctx
	// above), so the returned plan is the same one Engine.Query would run — the
	// One shared entry point (SearchResult) parses, routes the two-phase
	// split, and executes — the SAME method the gRPC Search head calls, so the
	// two transports cannot diverge on eligibility.
	run, err := h.SearchResult(ctx, q, limit)
	if err != nil {
		writeError(w, httpErrStatus(r.Context(), err), "", "", err)
		return
	}
	res := run.Result
	h.Logger.Debug("cerberus tempo search", "traceql", telemetry.SanitizeForLog(q), "sql", res.SQL, "args", telemetry.SanitizeArgsForLog(res.Args))

	summaries, missingRoots := toTraceSummaries(res.Samples, spss, res.Meta)
	// Accounted BEFORE TruncateSummaries — see SearchMetricsFor for why the
	// pre-truncation grouping is the canonical InspectedTraces.
	metrics, inspectedSpans := SearchMetricsFor(summaries, res.Samples)
	summaries, missingRoots = TruncateSummaries(summaries, missingRoots, limit)
	if len(missingRoots) > 0 {
		// The result set lacked a root row for some traces — typical
		// for structural-join queries (the join projects only matched
		// children) and filter predicates that never match the root
		// (`{ status = error }`, `{ kind = consumer }`). Issue a
		// follow-up lookup against otel_traces filtered to root spans
		// of the affected TraceIDs and patch RootServiceName /
		// RootTraceName before responding.
		//
		// A lookup failure WARN-degrades instead of failing the search:
		// the affected summaries keep the earliest matched span's name
		// and service, since the failure leaves unknown whether the
		// trace has a root. Reference Tempo likewise treats root
		// metadata as best-effort and answers 200 for a trace whose
		// root it lacks.
		if lookupErr := h.ResolveSearchRoots(ctx, run, summaries, missingRoots); lookupErr != nil {
			h.Logger.Warn("cerberus tempo root-span lookup failed",
				"err", lookupErr, "missing", len(missingRoots))
		}
	}
	FinishTraceSummaries(summaries, res.Meta)
	httperr.WriteEngineHeaders(w, res.Headers)
	writeInspectedSpans(w, inspectedSpans)
	writeJSON(w, http.StatusOK, SearchResponse{
		Traces:  summaries,
		Metrics: metrics,
	})
}

// search/recent page-size bounds: the Tempo Search UI's first-page
// trace list. defaultSearchRecentLimit is one screen's worth when the
// client sends no `?limit`; maxSearchRecentLimit caps a client-supplied
// limit so a single request can't drain an unbounded scan.
const (
	defaultSearchRecentLimit = 20
	maxSearchRecentLimit     = 200
)

// Canonical Sample-contract column aliases: every tempo lowering path that
// reshapes a plan into the (MetricName, Attributes, TimeUnix, Value) Sample
// contract projects under these exact names. Named once here — mirroring
// internal/logql's own sampleMetricNameCol/sampleAttributesCol/
// sampleTimeUnixCol — so every projection site references the same
// constant instead of re-typing the literal. A separate set from logql's:
// Go doesn't let one package reuse another's unexported constants, and the
// two packages' Sample-contract shapes are otherwise unrelated.
const (
	sampleMetricNameCol = "MetricName"
	sampleAttributesCol = "Attributes"
	sampleTimeUnixCol   = "TimeUnix"
)

// traceStartNsCol / traceEndNsCol name the per-trace extent columns a
// spanset-aggregate search and the root lookup compute: the earliest span
// start and the latest span end, in nanoseconds.
const (
	traceStartNsCol = "TraceStartNs"
	traceEndNsCol   = "TraceEndNs"
)

// tsScanBound renders `<tsCol> <op> fromUnixTimestamp64Nano(<t.UnixNano()>)` —
// a nanosecond Timestamp predicate that sits directly on the spans Scan so
// ClickHouse partition-prunes toDate(Timestamp). Mirrors traceql.tsBound; kept
// handler-local for the parser-less plan builders (search/recent, trace-by-id),
// which compose chplan nodes by hand rather than going through lowering.
func tsScanBound(tsCol string, op chplan.BinaryOp, t time.Time) chplan.Expr {
	return &chplan.Binary{
		Op:   op,
		Left: &chplan.ColumnRef{Name: tsCol},
		Right: &chplan.FuncCall{
			Fn:   chplan.FnFromUnixNanos,
			Args: []chplan.Expr{&chplan.LitInt{V: t.UnixNano()}},
		},
	}
}

// scanTimestampWindow builds a `Timestamp >= start [AND Timestamp <= end]`
// predicate for a hand-built scan. A zero start/end omits that side (a one-sided
// window stays open-ended on the other); both zero returns nil so the caller
// emits the bare Scan.
func scanTimestampWindow(tsCol string, start, end time.Time) chplan.Expr {
	var pred chplan.Expr
	if !start.IsZero() {
		pred = tsScanBound(tsCol, chplan.OpGe, start)
	}
	if !end.IsZero() {
		upper := tsScanBound(tsCol, chplan.OpLe, end)
		if pred == nil {
			pred = upper
		} else {
			pred = &chplan.Binary{Op: chplan.OpAnd, Left: pred, Right: upper}
		}
	}
	return pred
}

// handleSearchRecent implements `GET /api/search/recent`. Returns the
// most-recent N traces (per the seeded Timestamp) without applying a
// TraceQL filter. Grafana's Tempo Search UI calls this on first page
// load to populate the trace list.
//
// Honors `?limit=N` (default 20, max 200). The request `start` / `end` bound
// the scan to a Timestamp window; a windowless request defaults to the most
// recent DefaultSearchLookback so the scan partition-prunes instead of reading
// full retention.
func (h *Handler) handleSearchRecent(w http.ResponseWriter, r *http.Request) {
	limit := int64(defaultSearchRecentLimit)
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			if n > maxSearchRecentLimit {
				n = maxSearchRecentLimit
			}
			limit = n
		}
	}

	// Bound the recent-trace scan to the request window so the Timestamp
	// predicate sits DIRECTLY on the Scan and ClickHouse partition-prunes
	// toDate(Timestamp) — without it `ORDER BY Timestamp DESC LIMIT N` reads
	// every partition before truncating. A windowless request defaults to the
	// most recent DefaultSearchLookback (BoundDiscoveryWindow), matching the
	// search / tag-discovery paths; a malformed bound is a 400.
	start, end, err := parseTempoStartEnd(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "", "", err)
		return
	}
	start, end = BoundDiscoveryWindow(start, end)

	s := h.Schema
	// Plan: Limit(OrderBy(Filter(Scan(otel_traces), Timestamp window)
	// ORDER BY Timestamp DESC) LIMIT N) — the engine applies wrap-projection +
	// optimizer + emit + execute.
	plan := chplan.Node(&chplan.Scan{Table: s.SpansTable})
	if window := scanTimestampWindow(s.TimestampColumn, start, end); window != nil {
		plan = &chplan.Filter{Input: plan, Predicate: window}
	}
	plan = &chplan.OrderBy{
		Input: plan,
		Keys: []chplan.OrderKey{
			{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Desc: true},
		},
	}
	plan = &chplan.Limit{Input: plan, Count: limit}

	ctx, cancel, ok := h.applyQueryTimeout(w, r)
	if !ok {
		return
	}
	defer cancel()
	ctx = h.withSpanDrainBudget(ctx)
	// /search/recent doesn't go through a parser, so use QueryPlan
	// directly. IsTraceByID stays false: the OrderBy+Limit shape
	// benefits from the seed optimizer's projection-pushdown pass.
	res, err := h.Engine.QueryPlan(ctx, h.lang, plan, engine.Meta{ResponseShape: "tempo-trace"})
	if err != nil {
		writeError(w, httpErrStatus(r.Context(), err), "", "", err)
		return
	}
	h.Logger.Debug("cerberus tempo search/recent", "limit", limit, "sql", res.SQL, "args", telemetry.SanitizeArgsForLog(res.Args))

	// /search/recent has no TraceQL query, so res.Meta carries no
	// name-intrinsic bit and spans come back with name unset — the same
	// shape reference Tempo returns for a query that names no intrinsic.
	summaries, missingRoots := toTraceSummaries(res.Samples, DefaultSpansPerSpanSet, res.Meta)
	if len(missingRoots) > 0 {
		roots, lookupErr := h.resolveTraceRoots(ctx, missingRoots)
		if lookupErr != nil {
			h.Logger.Warn("cerberus tempo root-span lookup failed",
				"err", lookupErr, "missing", len(missingRoots))
		} else {
			applyRootMetadata(summaries, roots)
		}
	}
	FinishTraceSummaries(summaries, res.Meta)
	// /search/recent applies its limit SQL-side (chplan.Limit), so the
	// summary set is never truncated in Go and the pre-truncation trace
	// count is simply the grouped set.
	metrics, inspectedSpans := SearchMetricsFor(summaries, res.Samples)
	httperr.WriteEngineHeaders(w, res.Headers)
	writeInspectedSpans(w, inspectedSpans)
	writeJSON(w, http.StatusOK, SearchResponse{
		Traces:  summaries,
		Metrics: metrics,
	})
}

// handleTraceByID serves `GET /api/traces/{id}` — the v1 wire shape:
// a bare *tempopb.Trace under Accept: protobuf, the flattened batches
// JSON otherwise. Mirrors upstream Tempo's
// `modules/frontend/combiner/trace_by_id.go` (proto.Marshal(trace) /
// tempopb.MarshalToJSONV1).
func (h *Handler) handleTraceByID(w http.ResponseWriter, r *http.Request) {
	h.serveTraceByID(w, r, false)
}

// handleTraceByIDV2 serves `GET /api/v2/traces/{id}` — the v2 wire
// shape: a tempopb.TraceByIDResponse ENVELOPE in both encodings.
// Mirrors upstream Tempo's
// `modules/frontend/combiner/trace_by_id_v2.go` finalize +
// `combiner/common.go` internalMarshalAs (proto.Marshal(envelope) /
// jsonpb.Marshaler{}.MarshalToString(envelope)).
func (h *Handler) handleTraceByIDV2(w http.ResponseWriter, r *http.Request) {
	h.serveTraceByID(w, r, true)
}

// serveTraceByID is the shared trace-by-id core. The lookup, trace-id
// validation, engine plan, and batch assembly are identical between
// the v1 and v2 endpoints; only the response envelope differs (v2
// wraps the trace in tempopb.TraceByIDResponse — see
// handleTraceByIDV2). The inner trace bytes stay deterministic and
// identical across both endpoints (groupTraceBatches owns the
// ordering contract), so the v1 body and the v2 envelope's `trace`
// field can never drift on content.
func (h *Handler) serveTraceByID(w http.ResponseWriter, r *http.Request, v2 bool) {
	traceID := r.PathValue("id")
	if traceID == "" {
		writeError(w, http.StatusBadRequest, "", "", fmt.Errorf("missing trace id"))
		return
	}

	// Reference Tempo's `/api/traces/{id}` rejects malformed IDs with
	// 400 (`invalid trace id`) before any storage lookup: only 16-char
	// (span-id-sized, retained for compatibility with older clients) or
	// 32-char hex strings are valid trace IDs. Without this gate, a
	// `curl /api/traces/ZZZZ` would surface as 404 ("trace not found")
	// and Grafana's Tempo plugin would render the wrong UX. Lower-case
	// up front so mixed-case input matches `^[0-9a-f]{16,32}$`.
	traceID = strings.ToLower(traceID)
	if !isValidTraceID(traceID) {
		writeError(w, http.StatusBadRequest, "", "", fmt.Errorf("invalid trace id"))
		return
	}

	// Build the lowered query: { traceID = "<id>" }.
	plan, err := h.lowerTraceByID(traceID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "", "", err)
		return
	}

	// /traces/{id} is the canonical engine.QueryPlan + IsTraceByID
	// caller: the plan is hand-built (no parser), and the row-by-id
	// fetch has no rewrites worth running — IsTraceByID = true tells
	// the engine to skip the optimizer pass entirely (engine.go's
	// `if !meta.IsTraceByID` branch). The wrap-projection still runs
	// via Lang.ProjectSamples so the chclient.Sample shape is
	// canonical before emit.
	// Trace-by-id folds the FULL per-span SpanAttributes map into the projection
	// (the fattest wide drain), so it must carry the byte budget too.
	ctx, cancel, ok := h.applyQueryTimeout(w, r)
	if !ok {
		return
	}
	defer cancel()
	ctx = h.withSpanDrainBudget(ctx)
	res, err := h.Engine.QueryPlan(ctx, h.lang, plan, engine.Meta{
		IsTraceByID:   true,
		ResponseShape: "tempo-trace",
	})
	if err != nil {
		h.Logger.Error("cerberus tempo traceByID CH query failed", "err", err, "trace_id", traceID)
		writeError(w, httpErrStatus(r.Context(), err), traceID, "", err)
		return
	}
	h.Logger.Debug("cerberus tempo traceByID", "trace_id", traceID, "sql", res.SQL, "args", telemetry.SanitizeArgsForLog(res.Args))

	httperr.WriteEngineHeaders(w, res.Headers)

	// Grafana 11.x's Tempo datasource plugin sends
	// `Accept: application/protobuf` and proto.Unmarshal-s the response
	// body into a *tempopb.Trace; a JSON body surfaces on the Grafana
	// side as "proto: illegal wireType …" and the "click trace" UX
	// fails. Negotiate up-front so both the empty (404) and the
	// happy-path (200) branches emit the right wire format. See
	// handler_trace_proto.go for the Accept-header allow-list and the
	// proto sibling of groupBatches.
	proto := negotiateTraceByIDProto(r.Header.Get("Accept"))

	if len(res.Samples) == 0 {
		// Tempo's "trace not found" shape. Reference Tempo returns 404
		// on both endpoints (v1: the TraceByIDCombiner starts at 404
		// and stays there when every shard 404s; v2: the
		// genericCombiner relays the downstream 404 via
		// erroredResponse — see upstream
		// modules/frontend/combiner/{trace_by_id.go,common.go}).
		// Under Accept: protobuf we emit an empty message (an empty
		// *tempopb.Trace and an empty *tempopb.TraceByIDResponse both
		// marshal to zero bytes, so the two endpoints coincide here);
		// under Accept: json we keep Tempo's error envelope so Grafana
		// renders the "trace not found" UI.
		if proto {
			writeTraceProto(w, http.StatusNotFound, &tempopb.Trace{})
			return
		}
		writeJSON(w, http.StatusNotFound, ErrorResponse{
			TraceID: traceID, SpanID: "", Error: true,
			Message: fmt.Sprintf("trace not found: %s", traceID),
		})
		return
	}

	if v2 {
		// v2 envelope — tempopb.TraceByIDResponse{trace, metrics}.
		// Metrics is always non-nil with honest zero counters: the
		// reference frontend initialises the metrics combiner with
		// &TraceByIDMetrics{} and unconditionally assigns it in
		// finalize (modules/frontend/combiner/trace_by_id_v2.go +
		// response_metrics.go), so the field is present on the wire
		// even when no bytes-inspected accounting exists. Status stays
		// COMPLETE (zero) and Message empty: cerberus never truncates
		// a trace, so the PARTIAL path (upstream's maxBytes overflow)
		// is unreachable.
		writeTraceByIDV2(w, http.StatusOK, &tempopb.TraceByIDResponse{
			Trace:   groupBatchesProto(res.Samples),
			Metrics: &tempopb.TraceByIDMetrics{},
		}, proto)
		return
	}

	if proto {
		writeTraceProto(w, http.StatusOK, groupBatchesProto(res.Samples))
		return
	}
	writeJSON(w, http.StatusOK, TraceByIDResponse{
		Batches: groupBatches(res.Samples),
	})
}

// lowerTraceByID builds a chplan tree equivalent to the TraceQL
// `{ traceID = "<id>" }` query without going through the parser.
// Cheaper than re-parsing for every trace lookup.
//
// The OTel-CH exporter writes TraceId as a 32-char lowercase hex string
// (see compatibility/tempo/driver/seeder.go: `hex.EncodeToString(s.TraceId)`),
// but Tempo's wire format strips leading zeros from trace IDs, and most
// Grafana installations forward the stripped form back on /api/traces/{id}.
// normaliseTraceID pads the inbound traceID back to the 32-char shape so
// the WHERE comparison matches the column value regardless of whether the
// caller sent the stripped or padded form.
func (h *Handler) lowerTraceByID(traceID string) (chplan.Node, error) {
	id := normaliseTraceID(traceID)
	pred := chplan.Expr(&chplan.Binary{
		Op:    chplan.OpEq,
		Left:  &chplan.ColumnRef{Name: h.Schema.TraceIDColumn},
		Right: &chplan.LitString{V: id},
	})
	// When the trace_id_ts MV is enabled, AND its precise per-trace Timestamp
	// window onto the scan so it partition-prunes. Without the MV there is no
	// safe window — a trace can be any age, and a now-relative lookback would
	// silently hide older traces — so the lookup runs as a bare `TraceId = id`
	// point scan. That reads full retention (TraceId never prunes
	// toDate(Timestamp)) but returns only one trace's spans, so it is slow, not
	// OOM-prone; the universal spans-scan guard does not flag it (it is neither a
	// recursive nor a GROUP-BY scope). Enabling the MV makes any-age lookups fast.
	if h.Schema.TraceIDTsEnabled {
		pred = &chplan.Binary{Op: chplan.OpAnd, Left: pred, Right: h.traceIDTsWindow(id)}
	}
	return &chplan.Filter{
		Input:     &chplan.Scan{Table: h.Schema.SpansTable},
		Predicate: pred,
	}, nil
}

// traceIDTsWindow builds the correctness-preserving Timestamp-window
// SUPERSET predicate read from the `<spans>_trace_id_ts` lookup MV for the
// already-normalised trace id. It AND-folds two bounds onto the spans scan
// so ClickHouse can Partition/PrimaryKey/MinMax-prune the spans table to
// the trace's day-partition + sort-key range instead of scanning every
// part to apply the bloom filter:
//
//	Timestamp >= (SELECT min(Start) FROM <ts> WHERE TraceId = id)
//	Timestamp <= addSeconds((SELECT max(End) FROM <ts> WHERE TraceId = id), chplan.TraceIDTsEndPadSeconds)
//
// The lower bound is inherently safe: `Start = floor(min(Timestamp))`
// already floors DOWNWARD. The upper bound is padded (see
// chplan.TraceIDTsEndPadSeconds — bound construction is shared with
// internal/chsql's rootLookupTraceIDTsBounds via chplan.TraceIDTsBounds,
// see #1438). Each bound is a scalar subquery over a no-GROUP Aggregate,
// which projects exactly one column and one row — satisfying
// chplan.ScalarSubquery's contract. The exact `TraceId = id` Eq stays
// ANDed in lowerTraceByID, so even a stale/empty MV row only ever
// over-includes by the window, never under-includes by TraceId.
func (h *Handler) traceIDTsWindow(id string) chplan.Expr {
	cohortPred := func() chplan.Expr {
		return &chplan.Binary{
			Op:    chplan.OpEq,
			Left:  &chplan.ColumnRef{Name: h.Schema.TraceIDColumn},
			Right: &chplan.LitString{V: id},
		}
	}
	lower, upper := chplan.TraceIDTsBounds(
		h.Schema.TraceIDTsTable,
		h.Schema.TraceIDTsStartColumn,
		h.Schema.TraceIDTsEndColumn,
		h.Schema.TimestampColumn,
		cohortPred,
	)
	return &chplan.Binary{Op: chplan.OpAnd, Left: lower, Right: upper}
}

// Canonical OTel ID widths on the Tempo wire: a TraceId is a fixed-width
// 16-byte value (32 lowercase-hex chars), a SpanId 8 bytes (16 hex chars).
const (
	traceIDHexLen  = 32
	spanIDHexLen   = 16
	traceIDByteLen = traceIDHexLen / 2
	spanIDByteLen  = spanIDHexLen / 2
)

// normaliseTraceID returns the canonical 32-char lowercase-hex form of
// the trace-id Tempo's wire format uses on storage (see OTel-CH
// exporter's `hex.EncodeToString`). Tempo's response shaper strips
// leading zeros (so `0000…ab` becomes `ab`), and Grafana echoes that
// stripped form back on /api/traces/{id}/. We restore the padding here
// so the WHERE comparison in lowerTraceByID hits the column value.
//
// Input shape is permissive: any length up to 32 hex chars, padded with
// leading zeros on the left; anything longer is returned unchanged so a
// caller's already-canonical 32-char form round-trips byte-for-byte and
// a malformed/longer id surfaces via the downstream CH not-found path
// rather than getting silently rewritten here. Lowercases the input so
// callers that uppercased their hex still resolve.
func normaliseTraceID(s string) string {
	if len(s) >= traceIDHexLen {
		return strings.ToLower(s)
	}
	return strings.Repeat("0", traceIDHexLen-len(s)) + strings.ToLower(s)
}

// stripLeadingHexZeros historically emitted `replaceRegexpOne(col,
// '^0+([0-9a-f])', '\\1')` to mirror reference Tempo's habit of
// stripping leading zeros from trace IDs and span IDs on the wire.
// That behaviour violates the OTel / Tempo spec: a TraceId is a
// fixed-width 16-byte value and its hex representation MUST be 32
// lowercase-hex chars; a SpanId is 8 bytes / 16 hex chars. Reference
// Tempo's own zero-stripping was a long-standing wire-format defect
// that clients had to work around — cerberus shouldn't propagate it
// (issue #209).
//
// The function is retained as a passthrough so every existing call
// site keeps compiling without churn. The OTel-CH exporter writes
// TraceId / SpanId / ParentSpanId as canonical fixed-width lowercase-
// hex strings (`hex.EncodeToString`), so returning the bare column
// ref yields the spec-compliant 32-/16-char form verbatim on the wire.
//
// Input parsing on the `/api/traces/{id}` path still accepts both the
// padded and the leading-zero-stripped form (see normaliseTraceID) so
// clients that round-trip via legacy reference-Tempo wire payloads
// continue to resolve.
func stripLeadingHexZeros(col string) chplan.Expr {
	return &chplan.ColumnRef{Name: col}
}

// Reserved keys used by wrapWithSampleProjection to smuggle trace-detail
// fields (TraceId, SpanId, ParentSpanId, SpanKind, StatusCode, +
// SpanAttributes JSON) through the canonical chclient.Sample.Labels
// map for the /api/traces/{id} path. groupBatches splits them back
// out into the SpanEntry fields Grafana's trace-view consumes.
//
// The keys are namespaced under `__cerberus_*` so they cannot collide
// with real OTel attribute keys (which by spec are reserved namespaces
// like `service.*`, `http.*`, etc., never `__*`).
//
// searchKeyTraceID reuses the same `__cerberus_traceID` slot on the
// /api/search path so toTraceSummaries can group spans by real TraceID
// rather than synthesising a key from (SpanName + Timestamp).
//
// searchKeyParentSpanID reuses the same `__cerberus_parentSpanID` slot
// on the /api/search path so toTraceSummaries can identify the per-trace
// root span — the row where ParentSpanId is empty (legacy / stub
// queriers) or `"0"` (the post-strip form of `0000000000000000`, the
// on-disk shape for a true root span; stripLeadingHexZeros always
// retains ≥ 1 hex digit). Without this, the shaper anchors
// RootServiceName / RootTraceName on whichever span CH happens to
// return first, which for multi-span traces is typically a child span
// (Tempo's wire spec says rootTraceName is the name of the span at the
// top of the trace tree). See toTraceSummaries for the resolution
// logic and the fallback rules for broken or truncated traces.
const (
	traceByIDKeyTraceID       = "__cerberus_traceID"
	traceByIDKeySpanID        = "__cerberus_spanID"
	traceByIDKeyParentSpanID  = "__cerberus_parentSpanID"
	traceByIDKeySpanKind      = "__cerberus_spanKind"
	traceByIDKeyStatusCode    = "__cerberus_statusCode"
	traceByIDKeySpanAttrsJSON = "__cerberus_spanAttrsJSON"
	// traceByIDKeyScopeName / traceByIDKeyScopeVersion carry the
	// instrumentation-scope identity columns (ScopeName /
	// ScopeVersion in the OTel-CH schema). groupBatchesProto buckets
	// spans into one ScopeSpans per distinct (name, version) pair and
	// emits a non-nil *commonv1.InstrumentationScope — Grafana 12's
	// server-side trace transform dereferences ils.Scope.Name with no
	// nil check (pkg/tsdb/tempo/trace_transform.go), so a nil
	// Scope panics the whole /api/ds/query trace-detail request.
	// Reference Tempo always rehydrates a non-nil scope
	// (tempodb/encoding/vparquet4/schema.go
	// parquetToProtoInstrumentationScope), so cerberus matching that
	// is also the OTLP-correct shape.
	traceByIDKeyScopeName    = "__cerberus_scopeName"
	traceByIDKeyScopeVersion = "__cerberus_scopeVersion"
	// traceByIDKeyStatusMessage carries the StatusMessage column, the
	// human-readable half of the OTel status block (e.g. "not found"
	// on an errored span). groupBatches / groupBatchesProto surface it
	// as status.message, which Grafana's trace view renders next to
	// the status code.
	traceByIDKeyStatusMessage = "__cerberus_statusMessage"
	// traceByIDKeyEventsJSON / traceByIDKeyLinksJSON carry the Nested
	// Events / Links columns, each JSON-encoded as an array of
	// positional tuples (see traceByIDEventsJSON / traceByIDLinksJSON)
	// for the same reason SpanAttributes is JSON-encoded: the flat
	// Labels map only holds String values. Span events are where an
	// OTel SDK records exceptions (`exception.message`,
	// `exception.stacktrace`), so without them Grafana's trace view
	// shows an errored span with no error detail at all.
	traceByIDKeyEventsJSON = "__cerberus_eventsJSON"
	traceByIDKeyLinksJSON  = "__cerberus_linksJSON"

	// searchKeyTraceID is the reserved Labels key that carries the
	// hex-encoded TraceId on /api/search responses. Same constant value
	// as traceByIDKeyTraceID — the two paths never overlap (search keeps
	// the slot for the trace-id, trace-by-id keeps it for the same).
	searchKeyTraceID = traceByIDKeyTraceID
	// searchKeyParentSpanID is the reserved Labels key carrying the
	// hex-encoded ParentSpanId on /api/search responses. Reuses the
	// traceByIDKeyParentSpanID slot — same constant value, same
	// namespace; the two paths never overlap.
	searchKeyParentSpanID = traceByIDKeyParentSpanID
	// searchKeySpanID is the reserved Labels key carrying the
	// hex-encoded SpanId on /api/search responses. Reuses the
	// traceByIDKeySpanID slot. toTraceSummaries groups the matched
	// rows into per-trace SpanSets from it — Tempo's wire spec
	// (tempopb.TraceSearchMetadata.spanSets) lists each matched span's
	// spanID, and Grafana's tableType='spans' transform renders zero
	// rows for a summary without them.
	searchKeySpanID = traceByIDKeySpanID
	// searchKeyTraceDurationNs is the reserved Labels key carrying
	// the **whole-trace** wall-clock duration in nanoseconds. The
	// spanset-aggregate wrap-projection populates it as
	// `TraceEndNs - TraceStartNs` (see
	// spansetAggregateSampleProjections); toTraceSummaries reads it
	// and surfaces durationMs = ns / 1e6 so the response matches
	// Tempo's wire spec, which reports the trace-wide span — not the
	// matched row's own Duration column. Non-aggregate paths leave
	// the slot empty and fall back to chclient.Sample.Value (the
	// per-row Duration), preserving the historical shape.
	searchKeyTraceDurationNs = "__cerberus_traceDurationNs"
	// searchKeyRootMatched is the reserved Labels key carrying, on the
	// per-trace row of a search ending in by() or coalesce()
	// (regroupSampleProjections), whether the trace's matched spans
	// include a root span: "1" or "0". The row names that root only when
	// it carries the root's service.name; otherwise the root lookup
	// names it (observeRoot).
	searchKeyRootMatched = "__cerberus_rootMatched"

	// searchKeySelIntPrefix / searchKeySelStrPrefix carry user-selected
	// `| select(...)` attribute values through the canonical Labels map
	// on the /api/search path. The wrap projection
	// (selectedAttrKVPairs) emits one `<prefix><alias>` entry per
	// selected attribute, the alias traceql's SelectedAttributeAlias
	// (`<position>|<name>`); toTraceSummaries / observeSpan strip the
	// prefix, recover the name with SelectedAttributeName, and surface the value inside SpanSetSpan.Attributes as the
	// OTLP AnyValue type the prefix names — intValue for the nested-set
	// intrinsics (proto3 JSON renders int64 as a decimal string),
	// stringValue for everything else (the OTel-CH Map(String,String)
	// carriers erase the original attribute type; reference Tempo's
	// typed parquet columns don't — a pre-existing schema-level
	// divergence for non-string span attributes).
	searchKeySelIntPrefix = "__cerberus_sel_int_"
	searchKeySelStrPrefix = "__cerberus_sel_str_"
	// searchKeySelName carries the span name when `| select(name)`
	// requested it. Reference Tempo populates tempopb.Span.Name (NOT an
	// attribute) for selected names — pkg/traceql/engine.go
	// asTraceSearchMetadata reads the IntrinsicName attr into span.name
	// and skips it from the attribute list — so the shaper mirrors that
	// placement.
	searchKeySelName = "__cerberus_sel_name"
	// searchKeyGroupPrefix carries a by() group key of a `| select(...)`
	// search whose spans by() still splits into spansets. The rest of the
	// key is traceql's GroupKeyLabel (the by() stage's position, its
	// GroupValueKind and the spanset attribute's name); the value is the
	// key's text after groupValuePresent, or "" when the key is NULL.
	// observeSpan files each span under its combination of these values, and
	// each combination becomes one spanset carrying them as its attributes,
	// in by() stage order.
	searchKeyGroupPrefix = "__cerberus_grp_"
	// groupValuePresent leads the text of every non-NULL group key, so a
	// NULL key ("") never shares its text with a value.
	groupValuePresent = "="
	// groupValueNil is reference Tempo's text for its nil static
	// (Static.EncodeToString), the stringValue a nil group key renders as.
	groupValueNil = "nil"
)

// wrapWithSampleProjection adds a Project on top of plan that emits
// the canonical chclient.Sample shape — (MetricName, Attributes,
// TimeUnix, Value) — adapted to whatever the inner plan's output
// schema actually exposes. Four distinct shapes are recognised:
//
//  1. Scan / Filter(Scan) — the otel_traces columns are available
//     directly; project SpanName / ResourceAttributes / Timestamp /
//     toFloat64(Duration). When meta.IsTraceByID is set, the
//     Attributes map is enriched with span-detail fields the
//     trace-view UI consumes (see traceByIDProjections).
//  2. StructuralJoin — the emitter renders `SELECT R.* FROM (L) AS L
//     INNER JOIN (R) AS R ON …`. CH's outer-scope column resolution
//     depends on the L subquery's column set, so the wrap branches
//     on the structural Op (see the case body for the per-op
//     rationale).
//  3. Aggregate or Filter(Aggregate) — the inner SELECT is just
//     `<group-keys>, <agg-funcs>`; SpanName / Timestamp / Duration
//     don't exist in that scope. Synthesise MetricName="" and
//     TimeUnix=now64(); read Value from the Aggregate's alias.
//  4. Project — decorateSelected for `| select(...)` produces a
//     user-shaped projection over the span rows the query returns
//     (TraceId, SpanId, Timestamp, <selected-attrs>, and the
//     `__cerberus_group:` key of each by() stage still splitting them into
//     spansets) that doesn't expose SpanName / Duration /
//     ResourceAttributes. Replace
//     the user Project with one rooted in the same input that emits the
//     canonical Sample fields AND the selected values, each smuggled
//     through a reserved `__cerberus_sel_*` Labels key that
//     toTraceSummaries pivots into SpanSetSpan.Attributes — reference
//     Tempo surfaces selected attributes there, and Grafana's Traces
//     Drilldown structure tab hard-fails without nestedSetLeft /
//     nestedSetRight. The spec fixtures that pin the decorateSelected
//     shape go through chDB without wrap-projection so they're unaffected.
func wrapWithSampleProjection(plan chplan.Node, s schema.Traces, meta engine.Meta) chplan.Node {
	switch {
	case isStructuralJoin(plan):
		// CH's column-resolution at the outer SELECT layer depends on
		// the L side of the inner structural join (`SELECT R.* FROM (R)
		// AS R LEFT SEMI JOIN (L) AS L ON ...` for `>` / `<`):
		//
		//   - For direct ops (>, <, ~), L emits `SELECT * FROM
		//     otel_traces WHERE ...` (all columns, or for ~ its
		//     per-parent aggregate of them); CH leaves R's
		//     columns reachable as `R.<col>` in the outer scope but
		//     refuses bare `<col>` because L and R share names.
		//   - For recursive ops (>>, <<), L is a `WITH RECURSIVE`
		//     closure CTE that only selects (TraceId, SpanId); CH
		//     narrows R-side resolution to those two columns and
		//     refuses `R.<other-col>`, but accepts bare `<col>`
		//     references (which then reach R's full output).
		//
		// Both regressions were caught by tempo_ux.spec.ts (the L10
		// UX flows nightly run). Until the emitter wraps the join in
		// a uniform re-projection layer, branch the wrap projection
		// on Op to use whichever form CH accepts for this shape.
		sj := plan.(*chplan.StructuralJoin)
		// Negated variants (`!>`, `!<`, `!~`, `!>>`, `!<<`) and union
		// variants (`&>`, `&<`, `&~`, `&>>`, `&<<`) share their
		// positive cousin's outer column-resolution shape: the
		// emitter rewrites the SELECT for negated forms (R becomes
		// the FROM source, closure is anti-joined) and emits two
		// INNER-JOIN arms glued by an identity-deduped UNION ALL for
		// union forms.
		// In both cases the outer scope's bare-column ambiguity (or
		// lack thereof) mirrors the positive base relation, so we
		// branch on `Positive()` rather than the raw Op.
		switch sj.Op.Positive() {
		case chplan.StructuralDescendant, chplan.StructuralAncestor:
			return &chplan.Project{Input: plan, Projections: canonicalSampleProjections(s)}
		default:
			return &chplan.Project{Input: plan, Projections: rQualifiedSampleProjections(s)}
		}
	case isSpansetAggregateShape(plan):
		// `| count()` / `| avg()` / `| sum()` / `| min()` / `| max()`
		// — second-stage spanset aggregates lowered by
		// internal/traceql/aggregate.go. The Aggregate groups by
		// TraceId so the per-trace search envelope is preserved (one
		// row per matching trace). lowerAggregate piggybacks the
		// envelope columns onto the AggFuncs list (`any(SpanName) AS
		// MetricName`, `any(ResourceAttributes) AS ResourceAttrs`,
		// `any(ParentSpanId) AS ParentSpanId`, `min(Timestamp) AS
		// TimeUnix`) so the wrap projection just reads them out +
		// merges TraceId and ParentSpanId into Attributes via mapConcat
		// (same `__cerberus_traceID` / `__cerberus_parentSpanID`
		// reserved-key pattern as canonicalSampleProjections — the
		// latter is what lets the /api/search root-resolution machinery
		// correct an arbitrarily-picked non-root row, see issue #1481).
		// `by(...)` / `coalesce()` carry the same envelope but group
		// below the trace; spansetRowsPerTrace folds their rows to one
		// per trace first. boundNewestTraces caps the result to
		// the newest `limit` qualifying traces server-side, below the
		// projection so the TraceStartNs sort key is still in scope.
		if perTrace, named, ok := regroupRowsPerTrace(plan, s); ok {
			return &chplan.Project{
				Input:       boundNewestTraces(perTrace, searchLimitFromMeta(meta)),
				Projections: regroupSampleProjections(named),
			}
		}
		return &chplan.Project{
			Input:       boundNewestTraces(spansetRowsPerTrace(plan), searchLimitFromMeta(meta)),
			Projections: spansetAggregateSampleProjections(),
		}
	case isAggregateShape(plan):
		// MetricsAggregate / MetricsSecondStage output is just
		// (group-keys, agg-func-aliases). SpanName / Timestamp /
		// Duration aren't in scope; synthesise the missing pieces.
		// The aggregate's alias is "Value" by convention. The metrics
		// paths bypass wrapWithSampleProjection (see
		// metrics_query_range.go / metrics_query_instant.go), so this
		// branch only fires when a metrics-pipeline query somehow
		// lands on /api/search; the empty-MetricName synthesis keeps
		// the response shape sane.
		return &chplan.Project{Input: plan, Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: sampleMetricNameCol},
			{Expr: emptyAttrsMap(), Alias: sampleAttributesCol},
			{Expr: chplan.NowNano(), Alias: sampleTimeUnixCol},
			{Expr: &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{&chplan.ColumnRef{Name: "Value"}}}, Alias: "Value"},
		}}
	case isProjectShape(plan):
		// `| select(...)` lowering produces Project(Filter?(Scan)) —
		// or Project(NestedSetAnnotate(...)) when nested-set intrinsics
		// were selected — with a user-defined column list. The HTTP
		// search envelope needs the canonical Sample columns PLUS the
		// user-selected attribute values (reference Tempo surfaces them
		// inside spanSets[].spans[].attributes; Grafana's Traces
		// Drilldown structure tab hard-fails without nestedSetLeft /
		// nestedSetRight there). Replace the user Project with the
		// canonical one rooted in the same input, smuggling each
		// selected value through a reserved `__cerberus_sel_*` Labels
		// key that toTraceSummaries pivots into SpanSetSpan.Attributes.
		p := plan.(*chplan.Project)
		return &chplan.Project{
			Input:       p.Input,
			Projections: sampleProjectionsWithSelected(s, selectedAttrKVPairs(p, s)),
		}
	}

	// Default shape — Scan / Filter(Scan) — canonical columns available.
	if meta.IsTraceByID {
		return &chplan.Project{Input: plan, Projections: traceByIDProjections(s)}
	}
	return &chplan.Project{Input: plan, Projections: canonicalSampleProjections(s)}
}

// canonicalSampleProjections returns the standard (MetricName,
// Attributes, TimeUnix, Value) projection over otel_traces canonical
// columns. Used for /api/search and the recursive structural-join
// (`>>` / `<<`) wrap path, where the inner SELECT exposes R's columns
// unqualified to the outer scope.
//
// The Attributes map merges ResourceAttributes with two reserved-key
// entries:
//   - `__cerberus_traceID` → leading-zero-stripped hex TraceId — so
//     toTraceSummaries can group spans into per-trace summaries by real
//     TraceID rather than synthesising a key from (SpanName + Timestamp).
//   - `__cerberus_parentSpanID` → leading-zero-stripped hex ParentSpanId
//     — so toTraceSummaries can resolve the root span per trace (Tempo's
//     wire spec anchors rootServiceName / rootTraceName on the span where
//     ParentSpanId is empty, not the first span returned by the
//     underlying engine).
//
// Same mapConcat pattern as traceByIDProjections; the resource keys
// (`service.*`, `k8s.*`, …) never collide with the `__cerberus_*`
// namespace so no precedence surprises.
func canonicalSampleProjections(s schema.Traces) []chplan.Projection {
	return sampleProjectionsWithSelected(s, nil)
}

// sampleProjectionsWithSelected is canonicalSampleProjections with
// extra (LitString key, String-typed value expr) pairs appended to the
// reserved map — the `__cerberus_sel_*` entries that carry user-
// selected `| select(...)` attribute values to the response shaper.
func sampleProjectionsWithSelected(s schema.Traces, selectedKVs []chplan.Expr) []chplan.Projection {
	mapArgs := []chplan.Expr{
		&chplan.LitString{V: searchKeyTraceID},
		stripLeadingHexZeros(s.TraceIDColumn),
		&chplan.LitString{V: searchKeyParentSpanID},
		stripLeadingHexZeros(s.ParentSpanIDColumn),
		&chplan.LitString{V: searchKeySpanID},
		stripLeadingHexZeros(s.SpanIDColumn),
	}
	mapArgs = append(mapArgs, selectedKVs...)
	reservedMap := &chplan.FuncCall{Fn: chplan.FnMap, Args: mapArgs}
	mergedAttrs := &chplan.FuncCall{Fn: chplan.FnMapMerge, Args: []chplan.Expr{
		&chplan.ColumnRef{Name: s.ResourceAttributesColumn},
		reservedMap,
	}}
	return []chplan.Projection{
		{Expr: &chplan.ColumnRef{Name: s.SpanNameColumn}, Alias: sampleMetricNameCol},
		{Expr: mergedAttrs, Alias: sampleAttributesCol},
		{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: sampleTimeUnixCol},
		// Duration is Int64 (nanoseconds) in OTel-CH; chclient.Sample.Value
		// is float64 and clickhouse-go's Scan refuses Int64→float64 without
		// a cast. toFloat64 keeps the wire shape lossless within the
		// 53-bit mantissa range (a 100-day duration in ns still fits).
		{Expr: &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.DurationColumn}}}, Alias: "Value"},
	}
}

// selectedAttrKVPairs converts a user `| select(...)` Project's
// aliased projections into reserved-key (LitString, value-expr) pairs
// for the canonical Attributes map. The identity projections decorateSelected
// prepends (TraceId / SpanId / Timestamp) carry no alias and are
// skipped; each aliased projection is classified by its lowered
// expression shape:
//
//   - nested-set synthetic columns → `__cerberus_sel_int_<name>` with
//     the Int64 value stringified (the shaper re-types it as an OTLP
//     intValue, matching reference Tempo's TypeInt statics).
//   - SpanName → `__cerberus_sel_name` (populates SpanSetSpan.Name,
//     reference Tempo's placement for selected names).
//   - StatusCode / SpanKind → `__cerberus_sel_str_<name>` lowercased:
//     OTel-CH stores the TitleCase enum words ("Error", "Server")
//     while reference Tempo's wire encoding is lowercase ("error",
//     "server" — traceql.Static.EncodeToString).
//   - StatusMessage / ScopeName / ScopeVersion → plain string entries.
//   - Map lookups (span./resource./instrumentation-scoped attributes)
//     → plain string entries under the attribute key (reference uses
//     the scope-less Attribute.Name as the wire key too).
//   - TraceId / SpanId / Duration / Timestamp / ParentSpanId
//     projections are dropped: reference Tempo skips those intrinsics
//     in the per-span attribute list (engine.go asTraceSearchMetadata)
//     because they already ride dedicated SpanSetSpan fields.
func selectedAttrKVPairs(p *chplan.Project, s schema.Traces) []chplan.Expr {
	var kvs []chplan.Expr
	for _, pr := range p.Projections {
		if pr.Alias == "" {
			continue
		}
		if label, ok := strings.CutPrefix(pr.Alias, traceql_lower.SelectedGroupKeyAliasPrefix); ok {
			kvs = append(kvs, &chplan.LitString{V: searchKeyGroupPrefix + label}, groupKeyText(pr.Expr, label))
			continue
		}
		key, val, ok := classifySelectedProjection(pr, s)
		if !ok {
			continue
		}
		kvs = append(kvs, &chplan.LitString{V: key}, val)
	}
	return kvs
}

// groupKeyText renders a by() group key as the String text the reserved
// Labels map carries: groupValuePresent and the key's text — the enum
// intrinsics lowercase, as reference Tempo encodes them — or "" for a NULL
// key (concat of a NULL is NULL).
func groupKeyText(key chplan.Expr, label string) chplan.Expr {
	if _, kind, _, ok := traceql_lower.ParseGroupKeyLabel(label); ok && kind == traceql_lower.GroupValueEnum {
		key = &chplan.FuncCall{Fn: chplan.FnLower, Args: []chplan.Expr{key}}
	}
	return &chplan.FuncCall{Fn: chplan.FnIfNull, Args: []chplan.Expr{
		&chplan.FuncCall{Fn: chplan.FnConcat, Args: []chplan.Expr{
			&chplan.LitString{V: groupValuePresent},
			&chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{key}},
		}},
		&chplan.LitString{V: ""},
	}}
}

// classifySelectedProjection maps one aliased select() projection onto
// its reserved Labels key + String-typed value expression. ok=false
// means the projection has no per-span attribute representation (see
// selectedAttrKVPairs for the rationale per shape).
func classifySelectedProjection(pr chplan.Projection, s schema.Traces) (string, chplan.Expr, bool) {
	toStr := func(e chplan.Expr) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{e}}
	}
	switch e := pr.Expr.(type) {
	case *chplan.ColumnRef:
		switch e.Name {
		case chplan.NestedSetLeftColumn, chplan.NestedSetRightColumn, chplan.NestedSetParentColumn:
			return searchKeySelIntPrefix + pr.Alias, toStr(e), true
		case s.SpanNameColumn:
			return searchKeySelName, toStr(e), true
		case s.StatusCodeColumn, s.SpanKindColumn:
			return searchKeySelStrPrefix + pr.Alias,
				toStr(&chplan.FuncCall{Fn: chplan.FnLower, Args: []chplan.Expr{e}}), true
		case s.StatusMessageColumn, s.ScopeNameColumn, s.ScopeVersionColumn:
			return searchKeySelStrPrefix + pr.Alias, toStr(e), true
		}
		return "", nil, false
	case *chplan.FieldAccess:
		return searchKeySelStrPrefix + pr.Alias, e, true
	}
	return "", nil, false
}

// rQualifiedSampleProjections is preserved for direct structural ops
// (`>` / `<` / `~`) where the lowering wraps the join in an inner
// `SELECT R.TraceId AS TraceId, R.SpanId AS SpanId, R.ParentSpanId AS
// ParentSpanId, R.* EXCEPT (TraceId, SpanId, ParentSpanId) FROM
// (otel_traces) R LEFT SEMI JOIN (otel_traces) L ON …` (see chsql
// structural-join wrap landed in PR #489). After that wrap, R's
// columns are exposed at the inner subquery's output without any
// qualifier, so the outer projections must use bare names — adding
// `R.` would produce `Unknown expression identifier 'R.SpanName' in
// scope` because the outer FROM is the un-aliased wrap subquery.
//
// This function is the bare-column equivalent of canonicalSample
// Projections; the call-site branch on `Op.Positive()` is preserved
// for parity with the historical descendant/ancestor split, but both
// arms now emit identical projections.
func rQualifiedSampleProjections(s schema.Traces) []chplan.Projection {
	reservedMap := &chplan.FuncCall{Fn: chplan.FnMap, Args: []chplan.Expr{
		&chplan.LitString{V: searchKeyTraceID},
		stripLeadingHexZeros(s.TraceIDColumn),
		&chplan.LitString{V: searchKeyParentSpanID},
		stripLeadingHexZeros(s.ParentSpanIDColumn),
		&chplan.LitString{V: searchKeySpanID},
		stripLeadingHexZeros(s.SpanIDColumn),
	}}
	mergedAttrs := &chplan.FuncCall{Fn: chplan.FnMapMerge, Args: []chplan.Expr{
		&chplan.ColumnRef{Name: s.ResourceAttributesColumn},
		reservedMap,
	}}
	return []chplan.Projection{
		{Expr: &chplan.ColumnRef{Name: s.SpanNameColumn}, Alias: sampleMetricNameCol},
		{Expr: mergedAttrs, Alias: sampleAttributesCol},
		{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: sampleTimeUnixCol},
		{Expr: &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.DurationColumn}}}, Alias: "Value"},
	}
}

// traceByIDProjections returns the wrap-projection used for
// /api/traces/{id}. It mirrors the canonical shape but enriches the
// Attributes map with the span-detail fields Grafana's trace-view
// renders: TraceId / SpanId / ParentSpanId / SpanKind / StatusCode +
// the full SpanAttributes map (JSON-encoded under a single reserved
// key, since the flat chclient.Sample.Labels shape only carries one
// homogeneously-typed Map(String,String) — encoding SpanAttributes
// as JSON lets us round-trip arbitrary OTel attribute keys without
// adding a chplan.Lambda for arrayMap key-rewriting). groupBatches
// pivots the reserved-key entries into the SpanEntry fields and
// json-parses the SpanAttributes blob back into a map.
func traceByIDProjections(s schema.Traces) []chplan.Projection {
	// Build the per-row metadata map(k1, v1, k2, v2, ...) of trace /
	// span identity fields + the JSON-encoded SpanAttributes. All
	// values are String so the mapConcat with ResourceAttributes
	// satisfies CH's homogeneous-value-type requirement.
	metaKVPairs := []chplan.Expr{
		&chplan.LitString{V: traceByIDKeyTraceID},
		stripLeadingHexZeros(s.TraceIDColumn),
		&chplan.LitString{V: traceByIDKeySpanID},
		stripLeadingHexZeros(s.SpanIDColumn),
		&chplan.LitString{V: traceByIDKeyParentSpanID},
		stripLeadingHexZeros(s.ParentSpanIDColumn),
		&chplan.LitString{V: traceByIDKeySpanKind},
		// SpanKind / StatusCode are LowCardinality(String); cast to
		// String so the mapConcat homogeneous-value-type requirement
		// is met across the merged Map(String,String).
		&chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.SpanKindColumn}}},
		&chplan.LitString{V: traceByIDKeyStatusCode},
		&chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.StatusCodeColumn}}},
		&chplan.LitString{V: traceByIDKeyScopeName},
		// ScopeName / ScopeVersion are String in the upstream OTel-CH
		// traces DDL, but custom schemas may declare them
		// LowCardinality(String); toString keeps the map() literal's
		// value type homogeneous either way (same rationale as
		// SpanKind / StatusCode above).
		&chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.ScopeNameColumn}}},
		&chplan.LitString{V: traceByIDKeyScopeVersion},
		&chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.ScopeVersionColumn}}},
		&chplan.LitString{V: traceByIDKeySpanAttrsJSON},
		// CH `toJSONString(<Map>)` renders a JSON object like
		// {"http.method":"GET","http.status_code":"200"}. The Go
		// handler json-decodes it back into a Go map[string]string.
		&chplan.FuncCall{Fn: chplan.FnToJSONString, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.AttributesColumn}}},
	}
	// The status message, events and links are optional columns: a custom
	// schema that does not declare one simply leaves the matching span
	// field empty, the same as a span that carried none.
	if s.StatusMessageColumn != "" {
		metaKVPairs = append(
			metaKVPairs,
			&chplan.LitString{V: traceByIDKeyStatusMessage},
			&chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.StatusMessageColumn}}},
		)
	}
	if s.EventsColumn != "" {
		metaKVPairs = append(metaKVPairs, &chplan.LitString{V: traceByIDKeyEventsJSON}, traceByIDEventsJSON(s.EventsColumn))
	}
	if s.LinksColumn != "" {
		metaKVPairs = append(metaKVPairs, &chplan.LitString{V: traceByIDKeyLinksJSON}, traceByIDLinksJSON(s.LinksColumn))
	}
	metaMap := &chplan.FuncCall{Fn: chplan.FnMap, Args: metaKVPairs}

	// Final Attributes = mapConcat(ResourceAttributes, metaMap).
	// Resource attribute keys (service.*, k8s.*, host.*, ...) never
	// collide with the __cerberus_* reserved keys so no precedence
	// surprises.
	mergedAttrs := &chplan.FuncCall{Fn: chplan.FnMapMerge, Args: []chplan.Expr{
		&chplan.ColumnRef{Name: s.ResourceAttributesColumn},
		metaMap,
	}}

	return []chplan.Projection{
		{Expr: &chplan.ColumnRef{Name: s.SpanNameColumn}, Alias: sampleMetricNameCol},
		{Expr: mergedAttrs, Alias: sampleAttributesCol},
		{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: sampleTimeUnixCol},
		{Expr: &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.DurationColumn}}}, Alias: "Value"},
	}
}

// emptyAttrsMap returns a CH expression for an empty Map(String,String),
// used when an Aggregate's GROUP BY is empty (e.g. bare `count()`) and
// ResourceAttributes isn't in the inner scope. Mirrors the helper in
// internal/promql/lower.go and internal/logql/vector_aggregation.go so
// the rendered SQL has the same shape across the three QL surfaces.
func emptyAttrsMap() chplan.Expr {
	return &chplan.FuncCall{
		Fn: chplan.FnCast,
		Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnMap, Args: nil},
			&chplan.LitString{V: "Map(String,String)"},
		},
	}
}

// isStructuralJoin reports whether the plan root is a StructuralJoin
// (or a thin wrapper over one). Today only the bare form needs the
// R-qualifier handling; nested wrappers would need recursive shape
// inspection — defer until a real call-site needs it.
func isStructuralJoin(plan chplan.Node) bool {
	_, ok := plan.(*chplan.StructuralJoin)
	return ok
}

// isProjectShape reports whether the plan root is a chplan.Project.
// Today the only producer at HTTP layer is internal/traceql.decorateSelected
// (the `| select(...)` pipeline element), which projects user-chosen
// columns that don't match the canonical chclient.Sample shape; the
// wrap drops the user Project and re-projects the underlying Scan to
// keep the search-result envelope intact. See the
// wrapWithSampleProjection switch comment for the rationale.
func isProjectShape(plan chplan.Node) bool {
	_, ok := plan.(*chplan.Project)
	return ok
}

// metaKeySearchTraceLimit keys the /api/search trace limit the TraceQL Lang
// stashes in engine.Meta.Extra (set in lang.go from traceql.SearchTraceLimit)
// so the wrap projection can bound a spanset-aggregation result.
const metaKeySearchTraceLimit = "searchTraceLimit"

// searchLimitFromMeta reads the /api/search trace limit threaded through
// engine.Meta.Extra, or 0 (unbounded) when absent.
func searchLimitFromMeta(meta engine.Meta) int64 {
	if v, ok := meta.Extra[metaKeySearchTraceLimit].(int64); ok {
		return v
	}
	return 0
}

// metaKeyRefsNameIntrinsic keys the "this query named the `name` intrinsic"
// bit the TraceQL Lang stashes in engine.Meta.Extra (set in lang.go from
// ast.RootExpr.ReferencesIntrinsic) so the response shaper can decide
// whether spanSets[].spans[].name is populated. See observeSpan.
const metaKeyRefsNameIntrinsic = "refsNameIntrinsic"

// refsNameIntrinsicFromMeta reads that bit, defaulting to false for the
// plan-only paths that never run the parser (/api/search/recent builds its
// chplan directly, and stub-querier fixtures construct Meta by hand).
func refsNameIntrinsicFromMeta(meta engine.Meta) bool {
	v, _ := meta.Extra[metaKeyRefsNameIntrinsic].(bool)
	return v
}

// spansetRowsPerTrace returns a spanset-aggregate plan with one row per
// trace. A per-trace aggregate (`| count() > 0`, `| avg(...) > X`) already
// groups by TraceId alone and passes through. `by(...)` and `coalesce()`
// group by TraceId plus a group key (or the span identity), so they emit
// several rows per trace; this folds those into one envelope row per trace,
// carrying every column of the inner aggregate's envelope, so
// boundNewestTraces' LIMIT counts traces rather than groups and each trace's
// envelope spans every group: the earliest start, the latest end, the summed
// Value, and a representative of every other column.
func spansetRowsPerTrace(plan chplan.Node) chplan.Node {
	inner := spansetAggregateRoot(plan)
	if inner == nil || len(inner.GroupBy) == 1 {
		return plan
	}
	merged := make([]chplan.AggFunc, 0, len(inner.AggFuncs))
	for _, af := range inner.AggFuncs {
		merged = append(merged, chplan.AggFunc{
			Fn:    envelopeMergeFn(af.Alias),
			Args:  []chplan.Expr{&chplan.ColumnRef{Name: af.Alias}},
			Alias: af.Alias,
		})
	}
	return &chplan.Aggregate{
		Input:          plan,
		GroupBy:        []chplan.Expr{&chplan.ColumnRef{Name: "TraceId"}},
		GroupByAliases: []string{"TraceId"},
		AggFuncs:       merged,
	}
}

// envelopeMergeFn is the aggregate that folds one spanset-envelope column
// across a trace's group rows.
func envelopeMergeFn(alias string) chplan.Fn {
	switch alias {
	case sampleTimeUnixCol, traceStartNsCol:
		return chplan.FnMin
	case traceEndNsCol:
		return chplan.FnMax
	case "Value":
		return chplan.FnSum
	}
	return chplan.FnAny
}

// regroupRootMatchedAlias / regroupRootNameAlias / regroupRootServiceAlias
// name the per-trace columns of a search ending in by() or coalesce() that
// record whether a root span matched, and that root's name and service.
const (
	regroupRootMatchedAlias = "RootMatched"
	regroupRootNameAlias    = "RootName"
	regroupRootServiceAlias = "RootService"
)

// regroupEnvelopeAliases are the envelope columns of a by() or coalesce()
// aggregate the per-trace aggregate of regroupRowsPerTrace carries over:
// those regroupSampleProjections and boundNewestTraces read.
var regroupEnvelopeAliases = []string{"Value", sampleTimeUnixCol, traceStartNsCol, traceEndNsCol}

// regroupRowsPerTrace returns the per-trace aggregate of a search that ends
// in by() or coalesce(): plan is that stage's aggregate itself, with no
// scalar filter above it to read a group's own value. The aggregate groups
// the stage's input by TraceId directly, which yields the span count, the
// earliest start and the latest end folding the stage's groups
// (spansetRowsPerTrace) yields, since each fold composes with the stage's
// own aggregate (sum of counts, min of mins, max of maxes).
//
// From the matched spans the row reads whether a root span matched and, when
// named is true, that root's name and service; a trace whose root did not
// match is named by the root lookup. named is false over a structural
// relation: the relation holds every column read above it for each of its
// rows, so the names are left to the root lookup, which reads them for the
// few traces the search returns, and a trace whose root matched keeps its
// matched spans' extent there (observeRoot).
//
// ok is false for any other plan, and for a stage whose envelope column is
// not the aggregate its fold composes with.
func regroupRowsPerTrace(plan chplan.Node, s schema.Traces) (agg *chplan.Aggregate, named, ok bool) {
	stage, isAgg := plan.(*chplan.Aggregate)
	if !isAgg || len(stage.GroupBy) != 2 {
		return nil, false, false
	}
	if ref, isRef := stage.GroupBy[0].(*chplan.ColumnRef); !isRef || ref.Qualifier != "" || ref.Name != s.TraceIDColumn {
		return nil, false, false
	}
	byAlias := make(map[string]chplan.AggFunc, len(stage.AggFuncs))
	for _, af := range stage.AggFuncs {
		byAlias[af.Alias] = af
	}
	funcs := make([]chplan.AggFunc, 0, len(regroupEnvelopeAliases)+3)
	for _, alias := range regroupEnvelopeAliases {
		af, found := byAlias[alias]
		if !found || !foldComposes(af.Fn, envelopeMergeFn(alias)) {
			return nil, false, false
		}
		funcs = append(funcs, af)
	}
	root := isRootSpan(s)
	funcs = append(funcs, chplan.AggFunc{Fn: chplan.FnMax, Args: []chplan.Expr{root}, Alias: regroupRootMatchedAlias})
	named = !readsStructuralRelation(stage.Input)
	if named {
		funcs = append(
			funcs,
			chplan.AggFunc{Fn: chplan.FnArgMax, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.SpanNameColumn}, root}, Alias: regroupRootNameAlias},
			chplan.AggFunc{Fn: chplan.FnArgMax, Args: []chplan.Expr{serviceNameOf(stage.Input.RowType(), s), root}, Alias: regroupRootServiceAlias},
		)
	}
	return &chplan.Aggregate{
		Input:          stage.Input,
		GroupBy:        []chplan.Expr{&chplan.ColumnRef{Name: s.TraceIDColumn}},
		GroupByAliases: []string{"TraceId"},
		AggFuncs:       funcs,
	}, named, true
}

// readsStructuralRelation reports whether n reads a structural relation.
func readsStructuralRelation(n chplan.Node) bool {
	found := false
	chplan.Walk(n, func(c chplan.Node) bool {
		if _, ok := c.(*chplan.StructuralJoin); ok {
			found = true
		}
		return !found
	})
	return found
}

// serviceNameOf is the service name of a row of rows: the schema's dedicated
// service.name column where rows are known to carry it, and the resource
// attribute otherwise, which every span row carries.
func serviceNameOf(rows chplan.Schema, s schema.Traces) chplan.Expr {
	if s.ServiceNameColumn != "" {
		if _, ok := rows.ByName(s.ServiceNameColumn); ok {
			return &chplan.ColumnRef{Name: s.ServiceNameColumn}
		}
	}
	return &chplan.MapAccess{Map: &chplan.ColumnRef{Name: s.ResourceAttributesColumn}, Key: &chplan.LitString{V: "service.name"}}
}

// foldComposes reports whether folding per-group results of fn with merge
// equals computing fn over the groups' rows together.
func foldComposes(fn, merge chplan.Fn) bool {
	if merge == chplan.FnSum {
		return fn == chplan.FnCount
	}
	return fn == merge
}

// isRootSpan is whether a span row is a root span: its ParentSpanId is one of
// the forms observeRoot reads as no parent.
func isRootSpan(s schema.Traces) chplan.Expr {
	list := make([]chplan.Expr, len(rootParentSpanIDs))
	for i, id := range rootParentSpanIDs {
		list[i] = &chplan.LitString{V: id}
	}
	return &chplan.InList{Left: &chplan.ColumnRef{Name: s.ParentSpanIDColumn}, List: list}
}

// rootParentSpanIDs are the ParentSpanId values of a root span: empty, or an
// all-zero identifier.
var rootParentSpanIDs = []string{"", "0", "0000000000000000"}

// regroupSampleProjections shapes the per-trace rows of regroupRowsPerTrace
// into the search envelope spansetAggregateSampleProjections builds, with the
// root-matched flag in place of a representative span's ParentSpanId, and
// the matched root's name and service when the rows carry them (named).
func regroupSampleProjections(named bool) []chplan.Projection {
	toString := func(e chplan.Expr) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{e}}
	}
	pairs := []chplan.Expr{
		&chplan.LitString{V: searchKeyTraceID},
		stripLeadingHexZeros("TraceId"),
		&chplan.LitString{V: searchKeyRootMatched},
		toString(&chplan.ColumnRef{Name: regroupRootMatchedAlias}),
		&chplan.LitString{V: searchKeyTraceDurationNs},
		toString(&chplan.Binary{Op: chplan.OpSub, Left: &chplan.ColumnRef{Name: traceEndNsCol}, Right: &chplan.ColumnRef{Name: traceStartNsCol}}),
	}
	var name chplan.Expr = &chplan.LitString{V: ""}
	if named {
		pairs = append(pairs, &chplan.LitString{V: "service.name"}, toString(&chplan.ColumnRef{Name: regroupRootServiceAlias}))
		name = &chplan.ColumnRef{Name: regroupRootNameAlias}
	}
	return []chplan.Projection{
		{Expr: name, Alias: sampleMetricNameCol},
		{Expr: &chplan.FuncCall{Fn: chplan.FnMap, Args: pairs}, Alias: sampleAttributesCol},
		{Expr: &chplan.ColumnRef{Name: sampleTimeUnixCol}, Alias: sampleTimeUnixCol},
		{Expr: &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{&chplan.ColumnRef{Name: "Value"}}}, Alias: "Value"},
	}
}

// spansetAggregateRoot returns the Aggregate at the root of a spanset-
// aggregate plan, under any scalar-filter Filter, or nil.
func spansetAggregateRoot(plan chplan.Node) *chplan.Aggregate {
	switch v := plan.(type) {
	case *chplan.Aggregate:
		return v
	case *chplan.Filter:
		return spansetAggregateRoot(v.Input)
	}
	return nil
}

// boundNewestTraces caps a spanset-aggregation search (`| count() > N`,
// `| by(name)`, `| avg(...) > X`) to the newest `limit` qualifying traces
// server-side as ORDER BY TraceStartNs DESC LIMIT N — the parity counterpart to
// the SQL LIMIT plain search gets via its SearchTraceLimit node, mirroring the
// Go-side sortSummariesStartDesc + TruncateSummaries this path also runs. The
// aggregate is untouched: ORDER+LIMIT only select WHICH finished per-trace
// groups are emitted, so count()/avg()/by() still compute over every trace in
// the window. Without it a busy window drains every qualifying group and can
// trip the per-query sample budget — a spurious 422 where Tempo returns the
// newest N. The ORDER BY is load-bearing: a bare LIMIT on a GROUP BY is
// non-deterministic. No-op unless limit > 0.
func boundNewestTraces(plan chplan.Node, limit int64) chplan.Node {
	if limit <= 0 {
		return plan
	}
	return &chplan.Limit{
		Count: limit,
		Input: &chplan.OrderBy{
			Input: plan,
			// TraceStartNs DESC, TraceId ASC — byte-parity with the Go-side
			// sortSummariesStartDesc tie-break (start DESC, then TraceId ASC),
			// so which trace lands inside vs outside the LIMIT at an exact
			// start-ns collision is deterministic and matches the old drain-all
			// path. Both are Aggregate output columns.
			Keys: []chplan.OrderKey{
				{Expr: &chplan.ColumnRef{Name: traceStartNsCol}, Desc: true},
				{Expr: &chplan.ColumnRef{Name: "TraceId"}, Desc: false},
			},
		},
	}
}

// isAggregateShape reports whether the plan's output schema is just
// the Aggregate's projected columns (group-keys + agg-func aliases),
// i.e. the otel_traces canonical columns aren't available. Covers
// bare Aggregate, Filter(Aggregate) (TraceQL scalar-filter HAVING
// shape), and Project(Aggregate) (potential future shape).
func isAggregateShape(plan chplan.Node) bool {
	switch v := plan.(type) {
	case *chplan.Aggregate:
		return true
	case *chplan.MetricsAggregate:
		// TraceQL metrics-pipeline output: same SELECT-list shape as
		// chplan.Aggregate (group-keys + Value alias).
		return true
	case *chplan.MetricsSecondStage:
		// TraceQL second-stage transforms (topk / bottomk / threshold)
		// preserve the inner aggregate's SELECT-list shape — recurse.
		return isAggregateShape(v.Input)
	case *chplan.Filter:
		return isAggregateShape(v.Input)
	case *chplan.Project:
		// Explicit Project — assume the user took responsibility for
		// the output columns.
		return false
	}
	return false
}

// isSpansetAggregateShape reports whether the plan's root is the
// per-trace spanset aggregate shape produced by
// internal/traceql/aggregate.go: a *chplan.Aggregate whose AggFuncs
// list carries the envelope-column aliases (MetricName /
// ResourceAttrs / TimeUnix) alongside Value. The scalar-filter HAVING
// wrap (`| count() > 0`) puts a Filter on top — recurse through
// Filter so both `| count()` and `| count() > 0` hit this branch.
// MetricsAggregate / MetricsSecondStage (metrics-pipeline output)
// deliberately fall through; the metrics search-envelope shape is
// distinct (no TraceId group key, no `__cerberus_traceID` thread).
func isSpansetAggregateShape(plan chplan.Node) bool {
	a := spansetAggregateRoot(plan)
	return a != nil && aggregateCarriesSpansetEnvelope(a)
}

// aggregateCarriesSpansetEnvelope reports whether a *chplan.Aggregate
// has the envelope-column aliases (MetricName, ResourceAttrs,
// TimeUnix) in its AggFuncs list — the marker that
// internal/traceql/aggregate.go's lowerAggregate produced it (vs e.g.
// a hand-rolled aggregate from a future call-site). The check keys
// off alias presence rather than a structural type so the wrap
// projection stays decoupled from the lowering layer.
func aggregateCarriesSpansetEnvelope(a *chplan.Aggregate) bool {
	wanted := map[string]bool{
		sampleMetricNameCol: false,
		"ResourceAttrs":     false,
		sampleTimeUnixCol:   false,
		// boundNewestTraces sorts the result by TraceStartNs; require it here
		// too so the shape-matcher and the ORDER BY key stay in lockstep — a
		// future envelope without TraceStartNs must not match (the ORDER BY
		// would reference a non-existent alias).
		traceStartNsCol: false,
	}
	for _, af := range a.AggFuncs {
		if _, ok := wanted[af.Alias]; ok {
			wanted[af.Alias] = true
		}
	}
	for _, found := range wanted {
		if !found {
			return false
		}
	}
	return true
}

// spansetAggregateSampleProjections returns the wrap-projection used
// when the plan root is the per-trace spanset Aggregate shape
// produced by internal/traceql/aggregate.go. The inner Aggregate
// already emits the per-trace envelope columns (MetricName,
// ResourceAttrs, ParentSpanId, TimeUnix) alongside (TraceId, Value,
// TraceStartNs, TraceEndNs); this outer Project merges TraceId (and
// ParentSpanId) into Attributes via the `__cerberus_traceID` /
// `__cerberus_parentSpanID` reserved-key pattern, threads the derived
// whole-trace duration `(TraceEndNs - TraceStartNs)` via
// `__cerberus_traceDurationNs`, and casts Value to float64 — same
// wire shape as canonicalSampleProjections but reading from the
// Aggregate's projected columns rather than the raw spans-table
// columns.
//
// The `TraceId` column the inner Aggregate exposes is the raw
// fixed-width OTel-CH value (32 lowercase-hex chars); Tempo's wire
// format strips leading zeros, so we route it through
// stripLeadingHexZeros — same treatment canonicalSampleProjections
// applies to the scan-level TraceId column. Without the strip, the
// compat differ pairs cerberus rows by `00af…66b` against Tempo's
// `af…66b`, generating spurious missing_in_a / missing_in_b reasons
// across the spanset-aggregate compat cases (e.g.
// `avg_duration_per_trace_status_ok`).
//
// Tempo's /api/search wire spec reports `durationMs` as the
// **whole-trace** wall-clock span (max-end minus min-start across
// every span in the trace), not the matched span's per-row Duration.
// Surfacing the derived `TraceEndNs - TraceStartNs` via the reserved
// `__cerberus_traceDurationNs` slot lets toTraceSummaries report the
// trace-wide duration while keeping the non-aggregate path's
// per-row-Duration semantics intact (the slot is absent there, so
// the shaper falls back to Sample.Value).
//
// __cerberus_parentSpanID (searchKeyParentSpanID) carries the
// Aggregate's `any(ParentSpanId) AS ParentSpanId` column (see
// aggregate.go's aggParentSpanIDAlias) verbatim — same treatment
// canonicalSampleProjections gives the scan-level ParentSpanId column.
// Populating this slot is what lets toTraceSummaries' observeRoot
// classify each spanset-aggregate row as root / non-root instead of
// silently defaulting to "no root seen" (the reserved-slot-absent
// path), and — when the row isn't the true root — fall through to the
// same resolveTraceRoots follow-up lookup every other /api/search
// shape uses to recover the real rootServiceName / rootTraceName
// (issue #1481: the `any()` pick used for MetricName / ResourceAttrs
// is order-dependent and was previously surfaced to the wire
// unverified).
func spansetAggregateSampleProjections() []chplan.Projection {
	traceDurationNs := &chplan.Binary{
		Op:    chplan.OpSub,
		Left:  &chplan.ColumnRef{Name: traceEndNsCol},
		Right: &chplan.ColumnRef{Name: traceStartNsCol},
	}
	traceIDMap := &chplan.FuncCall{Fn: chplan.FnMap, Args: []chplan.Expr{
		&chplan.LitString{V: searchKeyTraceID},
		stripLeadingHexZeros("TraceId"),
		&chplan.LitString{V: searchKeyParentSpanID},
		stripLeadingHexZeros("ParentSpanId"),
		&chplan.LitString{V: searchKeyTraceDurationNs},
		// toString keeps the merged Map(String,String) homogeneous;
		// the shaper parses the int back out on the Go side.
		&chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{traceDurationNs}},
	}}
	mergedAttrs := &chplan.FuncCall{Fn: chplan.FnMapMerge, Args: []chplan.Expr{
		&chplan.ColumnRef{Name: "ResourceAttrs"},
		traceIDMap,
	}}
	return []chplan.Projection{
		{Expr: &chplan.ColumnRef{Name: sampleMetricNameCol}, Alias: sampleMetricNameCol},
		{Expr: mergedAttrs, Alias: sampleAttributesCol},
		{Expr: &chplan.ColumnRef{Name: sampleTimeUnixCol}, Alias: sampleTimeUnixCol},
		{Expr: &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{&chplan.ColumnRef{Name: "Value"}}}, Alias: "Value"},
	}
}

// toTraceSummaries pivots samples into the per-trace summary shape
// Tempo's /api/search returns. Each unique TraceID becomes one
// summary; StartTimeUnixNano is the earliest span timestamp seen and
// DurationMs reports the **whole-trace** wall-clock span (max-end
// minus min-start across every span in the trace) for the
// spanset-aggregate path, falling back to the max per-row Sample.Value
// when the reserved `__cerberus_traceDurationNs` slot is absent (non-
// aggregate /api/search rows, older fixtures, stub queriers).
//
// chclient.Sample's MetricName carries SpanName here (per the wrap
// projection above) and Attributes carries ResourceAttributes plus
// three reserved entries:
//   - `__cerberus_traceID` (searchKeyTraceID) — the grouping key so
//     multi-span traces collapse into one summary row.
//   - `__cerberus_parentSpanID` (searchKeyParentSpanID) — used to
//     identify the per-trace root span (Tempo's wire spec anchors
//     rootServiceName / rootTraceName on the span at the top of the
//     trace tree, where ParentSpanId is empty/unset, not whichever
//     span the underlying engine happens to return first).
//   - `__cerberus_traceDurationNs` (searchKeyTraceDurationNs) — the
//     derived whole-trace duration (`max(span.end) - min(span.start)`)
//     in nanoseconds, populated by spansetAggregateSampleProjections.
//     Matches Tempo's /api/search wire spec for durationMs: a
//     trace-wide span, not the matched row's own Duration.
//
// Root-span resolution:
//   - Prefer the row where ParentSpanId == "" (the actual root). Among
//     multiple roots (broken trace), the earliest by start time wins —
//     same fallback Tempo uses internally.
//   - When no row in the matched set is a root (truncated trace; the
//     matcher only hit children, the common case for structural-join
//     queries and `{ status = error }` against fixtures where only
//     child spans satisfy the predicate), the second return value
//     surfaces the missing-root TraceIDs so the caller can issue a
//     follow-up root-lookup query (see resolveTraceRoots) and patch
//     RootServiceName / RootTraceName before responding. Until that
//     follow-up resolves, the summary anchors on the earliest-span
//     fallback so a response is always emitted.
//
// Defensive: samples missing the reserved trace-ID key (older fixtures,
// stub queriers in tests) fall back to (SpanName | Timestamp) so
// partial data still surfaces a row rather than silently dropping.
// Samples missing the parent-span-id key default to a non-root
// classification (since we can't tell — older fixtures pre-date the
// reserved slot); the trace's RootService/RootTraceName then anchor
// on the earliest-span fallback path.
//
// SpanSets: rows that carry the reserved `__cerberus_spanID` slot
// (populated by canonicalSampleProjections / rQualifiedSampleProjections)
// are additionally collected into spansets — one per trace, or one per
// combination of by() group keys when by() stages still split the spans
// (spansetGroup) — Tempo's wire
// spec lists each matched span (spanID, name, startTimeUnixNano,
// durationNanos) and Grafana's tableType='spans' transform (the Traces
// Drilldown trace list) renders rows exclusively from
// trace.spanSets[].spans. The set is capped at `spss` spans (Tempo's
// spans-per-spanset request param, default 3) with Matched carrying the
// uncapped total; the kept spans are the earliest by start time
// (spanID tie-break) so the cap is deterministic. Rows without the
// spanID slot (legacy stub queriers, spanset-aggregate projections that
// collapse spans into one row per trace) contribute no SpanSet and the
// summary omits the fields — same wire shape as before.
//
// Output ordering matches Tempo's /api/search: traces sort by
// startTimeUnixNano descending (newest first), TraceID ascending as
// the deterministic tie-break. Callers enforce the request's `limit`
// by truncating the returned slice.
//
// Returns (summaries, missingRootTraceIDs). `missingRootTraceIDs`
// contains the stripped-zero-form TraceID of every trace whose result
// set lacked a true root span — the structural-join SQL only returns
// the join's right-side rows (no root row by construction), and many
// filter queries (`{ status = error }`, `{ kind = consumer }`) only
// match child spans. resolveTraceRoots fetches the real root from
// otel_traces and patches the affected summaries.
func toTraceSummaries(samples []chclient.Sample, spss int, meta engine.Meta) ([]TraceSummary, []string) {
	if spss <= 0 {
		spss = DefaultSpansPerSpanSet
	}
	withName := refsNameIntrinsicFromMeta(meta)
	byTrace := map[string]*summaryAcc{}
	for _, s := range samples {
		traceID, hasID := s.Labels[searchKeyTraceID]
		// Group key prefers the real TraceID so multi-span traces
		// collapse into one row; fall back to the legacy synthetic
		// shape only when the projection didn't supply it.
		key := traceID
		if !hasID || key == "" {
			key = s.MetricName + "|" + s.Timestamp.Format("20060102150405.000000000")
		}
		a, ok := byTrace[key]
		if !ok {
			a = &summaryAcc{traceID: traceID}
			byTrace[key] = a
		}
		ns := s.Timestamp.UnixNano()
		if a.startNS == 0 || ns < a.startNS {
			a.startNS = ns
		}
		a.observeDuration(s)
		a.observeSpan(s, ns, withName)
		a.observeRoot(s, ns)
	}
	out := make([]TraceSummary, 0, len(byTrace))
	var missing []string
	for k, a := range byTrace {
		// Emit the real TraceID when the projection supplied one;
		// otherwise surface the synthetic key (back-compat for stub
		// queriers + older fixtures that never threaded it through).
		tid := a.traceID
		if tid == "" {
			tid = k
		}
		summary := TraceSummary{
			TraceID:           tid,
			RootServiceName:   a.serviceName,
			RootTraceName:     a.traceName,
			StartTimeUnixNano: strconv.FormatInt(a.startNS, 10),
			DurationMs:        int(a.durationNS / 1_000_000),
			keepMatchedExtent: a.keepMatchedExtent,
		}
		if sets := a.buildSpanSets(spss); len(sets) > 0 {
			// spanSets is what Grafana's tableType='spans' transform
			// consumes; spanSet is the legacy single-set field Tempo still
			// emits for older readers, its first spanset.
			summary.SpanSets = sets
			summary.SpanSet = &sets[0]
		}
		out = append(out, summary)
		// Only flag traces where we actually have a real TraceID, the
		// projection populated the __cerberus_parentSpanID slot for at
		// least one row (so we can trust "no root present"), and no
		// row in the result set was a root span. The synthetic-key
		// fallback path (no real TraceID) can't be looked up; the
		// no-parent-slot path is the legacy fixture / stub-querier
		// shape and stays on the earliest-span anchor.
		if a.traceID != "" && a.sawParentSlot && !a.hasRoot {
			missing = append(missing, a.traceID)
		}
	}
	sortSummariesStartDesc(out)
	sort.Strings(missing)
	return out, missing
}

// summaryAcc accumulates one trace's worth of /api/search rows while
// toTraceSummaries groups the flat sample stream by TraceID.
type summaryAcc struct {
	traceID     string
	serviceName string
	traceName   string
	startNS     int64
	durationNS  int64
	// rootStartNS pins the timestamp of the best root-span candidate
	// seen so far (smallest start time wins ties). 0 means "no
	// root span seen yet"; we anchor on the earliest-span fallback
	// in that case.
	rootStartNS int64
	// earliestStartNS pins the earliest-by-timestamp span seen,
	// regardless of root status. Used as the fallback anchor for
	// truncated traces where no root is in the matched set.
	earliestStartNS int64
	// hasRoot is true once we've seen a span with ParentSpanId == "".
	hasRoot bool
	// sawParentSlot is true once any of the trace's rows supplied
	// the reserved `__cerberus_parentSpanID` slot or the
	// `__cerberus_rootMatched` flag. When false the
	// shaper can't distinguish root from child (e.g. legacy fixtures
	// + stub queriers that never populate the slot), so the
	// missing-root follow-up lookup is suppressed and the
	// earliest-span fallback handles the trace alone.
	sawParentSlot bool
	// keepMatchedExtent is set when a per-trace row reports that a
	// root span matched (`__cerberus_rootMatched`): the root lookup
	// names the root but leaves durationMs at the matched spans'
	// extent.
	keepMatchedExtent bool
	// hasTraceDurationNs is set the first time a row supplies the
	// `__cerberus_traceDurationNs` reserved-key entry. Once true,
	// `durationNS` carries the trace-wide span and per-row Sample.
	// Value contributions are ignored — they would otherwise pull
	// the value back to the max single-span duration.
	hasTraceDurationNs bool
	// spansets collects the matched-span rows (those carrying the
	// reserved __cerberus_spanID slot), keyed by the spanset they belong
	// to: the text of their by() group keys (spansetGroup), or "" when no
	// by() splits the trace.
	spansets map[string]*spansetAcc
}

// spansetAcc accumulates one spanset of a trace.
type spansetAcc struct {
	// attributes are the spanset's by() group keys, as reference Tempo's
	// GroupOperation names and types them.
	attributes []KeyValue
	// spans is uncapped during accumulation; buildSpanSets sorts by
	// (startTimeUnixNano, spanID) and truncates to spss.
	spans []SpanSetSpan
	// matched counts every span of the spanset, including the ones the
	// spss cap drops — surfaces as SpanSet.Matched.
	matched int
}

// observeDuration folds one row into the trace-wide duration. The
// whole-trace duration takes precedence when the wrap-projection
// surfaced one (`__cerberus_traceDurationNs`). The spanset-aggregate
// path emits a single row per trace so we just overwrite; the guard
// against per-row-Duration fallback ensures a mixed-shape stream
// (older fixture rows + aggregate rows on the same trace) doesn't pull
// the value down to a single span's max.
func (a *summaryAcc) observeDuration(s chclient.Sample) {
	if v, ok := s.Labels[searchKeyTraceDurationNs]; ok && v != "" {
		if ns, err := strconv.ParseInt(v, 10, 64); err == nil && ns >= 0 {
			a.durationNS = ns
			a.hasTraceDurationNs = true
		}
		return
	}
	if !a.hasTraceDurationNs && int64(s.Value) > a.durationNS {
		a.durationNS = int64(s.Value)
	}
}

// observeSpan collects the matched span for the trace's SpanSet. Only
// rows that carry the reserved __cerberus_spanID slot qualify —
// spanset-aggregate rows (one collapsed row per trace) and legacy
// stub-querier rows don't, and their summaries omit spanSets entirely
// rather than fabricating a span list.
//
// Name is populated exactly when the query named the `name` intrinsic,
// which is the rule reference Tempo follows: asTraceSearchMetadata
// (pkg/traceql/engine.go) sets tempopb.Span.Name only when
// NewIntrinsic(IntrinsicName) is present in the span's AllAttributes,
// and an intrinsic lands there only if the query put a condition on it.
// Both halves of that rule are load-bearing, and getting one without the
// other is a per-span field_mismatch in the compatibility differ:
//
//   - `{ resource.service.name = "checkout" }` never names `name`, so
//     reference emits `name: ""` and so do we. refsNameIntrinsic is false.
//   - `{ name = "GET /x" }` / `{ name != nil }` / `{ .a = 1 } >> { name = "b" }`
//     do name it, so reference emits the span name and so do we — sourced
//     from Sample.MetricName, which canonicalSampleProjections already
//     aliases from the SpanName column on every search projection.
//
// The reference rule is query-wide rather than per-filter because
// upstream's RootExpr.extractConditions folds every stage into one
// FetchSpansRequest; ast.RootExpr.ReferencesIntrinsic mirrors that scope.
//
// `| select(name)` is the same rule reached by a second route: it puts
// the span name in the reserved searchKeySelName slot, which wins here
// because it is the value the projection actually selected.
//
// Attributes carries the user-selected `| select(...)` values smuggled
// through the `__cerberus_sel_*` reserved Labels keys — Tempo's wire
// spec puts them in spanSets[].spans[].attributes and Grafana's Traces
// Drilldown structure tab hard-fails (`nestedSetLeft not found!`)
// when its selected nested-set bounds are missing.
func (a *summaryAcc) observeSpan(s chclient.Sample, ns int64, refsNameIntrinsic bool) {
	spanID, ok := s.Labels[searchKeySpanID]
	if !ok || spanID == "" {
		return
	}
	key, attributes := spansetGroup(s.Labels)
	set, ok := a.spansets[key]
	if !ok {
		if a.spansets == nil {
			a.spansets = map[string]*spansetAcc{}
		}
		set = &spansetAcc{attributes: attributes}
		a.spansets[key] = set
	}
	set.matched++
	name := s.Labels[searchKeySelName]
	if name == "" && refsNameIntrinsic {
		name = s.MetricName
	}
	// DurationNanos: proto3 JSON encodes the uint64 as a decimal
	// string and omits zero values; Sample.Value carries the per-row
	// Duration column in nanoseconds on this path.
	var durationNanos string
	if d := int64(s.Value); d > 0 {
		durationNanos = strconv.FormatInt(d, 10)
	}
	set.spans = append(set.spans, SpanSetSpan{
		SpanID:            spanID,
		Name:              name,
		StartTimeUnixNano: strconv.FormatInt(ns, 10),
		DurationNanos:     durationNanos,
		Attributes:        selectedSpanAttributes(s.Labels),
	})
}

// selectedSpanAttributes pivots the reserved `__cerberus_sel_int_*` /
// `__cerberus_sel_str_*` Labels entries into the OTLP KeyValue list
// for one SpanSetSpan. Int entries always surface (the nested-set
// synthetic columns default to 0 for unnumbered spans, and reference
// Tempo returns those zeros verbatim when the intrinsics are
// explicitly selected); string entries with an empty value are dropped
// — the OTel-CH Map(String,String) subscript returns ” for absent
// keys, and reference Tempo simply omits attributes the span doesn't
// carry. Keys sort alphabetically for deterministic output (reference
// Tempo's order is Go-map iteration order, i.e. unspecified).
func selectedSpanAttributes(labels map[string]string) []KeyValue {
	// Each entry keeps its Labels key, which orders two attributes of one
	// name in different scopes, so their order is deterministic too.
	type entry struct {
		label string
		kv    KeyValue
	}
	var entries []entry
	for k, v := range labels {
		switch {
		case strings.HasPrefix(k, searchKeySelIntPrefix):
			val := v
			entries = append(entries, entry{label: k, kv: KeyValue{
				Key:   traceql_lower.SelectedAttributeName(strings.TrimPrefix(k, searchKeySelIntPrefix)),
				Value: AnyValue{IntValue: &val},
			}})
		case strings.HasPrefix(k, searchKeySelStrPrefix):
			if v == "" {
				continue
			}
			val := v
			entries = append(entries, entry{label: k, kv: KeyValue{
				Key:   traceql_lower.SelectedAttributeName(strings.TrimPrefix(k, searchKeySelStrPrefix)),
				Value: AnyValue{StringValue: &val},
			}})
		}
	}
	if len(entries) == 0 {
		return nil
	}
	slices.SortFunc(entries, func(a, b entry) int {
		return cmp.Or(cmp.Compare(a.kv.Key, b.kv.Key), cmp.Compare(a.label, b.label))
	})
	out := make([]KeyValue, len(entries))
	for i, e := range entries {
		out[i] = e.kv
	}
	return out
}

// observeRoot resolves root-span metadata for one row. The reserved
// __cerberus_parentSpanID slot carries the parent ID; an empty value
// (`""`), a single `"0"`, or the full 16-zero hex string
// (`"0000000000000000"`) all mean this row is the root span. The
// OTel-CH exporter writes ParentSpanId as a 16-char lowercase-hex
// string; the canonical/r-qualified projections now surface that
// column verbatim (post-#209 fix: no more leading-zero stripping on
// the OUTPUT side), so a true root span arrives as the full 16-char
// zero hex. The `""` / `"0"` forms are accepted for back-compat with
// legacy fixtures, stub queriers, and the pre-fix stripped projection
// variant respectively.
//
// When the slot is missing (older fixtures / stub queriers), treat
// every row as a non-root candidate so the fallback path runs —
// `parentID, hasParentSlot := ...` captures the "did we get the
// projection" signal independently of the emptiness check.
func (a *summaryAcc) observeRoot(s chclient.Sample, ns int64) {
	if flag, ok := s.Labels[searchKeyRootMatched]; ok {
		// A per-trace row. It names a matched root when it carries the
		// root's service; otherwise the root lookup names the root, and
		// a matched root keeps the matched spans' extent, as a matched
		// root row does.
		a.sawParentSlot = true
		svc, named := s.Labels["service.name"]
		switch {
		case flag == "1" && named:
			a.hasRoot, a.rootStartNS, a.serviceName, a.traceName = true, ns, svc, s.MetricName
		case flag == "1":
			a.keepMatchedExtent = true
		}
		return
	}
	parentID, hasParentSlot := s.Labels[searchKeyParentSpanID]
	if hasParentSlot {
		a.sawParentSlot = true
	}
	isRoot := hasParentSlot && slices.Contains(rootParentSpanIDs, parentID)
	svc := s.Labels["service.name"]
	switch {
	case isRoot && (!a.hasRoot || ns < a.rootStartNS):
		// First root, or an earlier root (broken trace with
		// multiple ParentSpanId="" spans — Tempo picks the
		// earliest by start time, we mirror that).
		a.hasRoot = true
		a.rootStartNS = ns
		a.serviceName = svc
		a.traceName = s.MetricName
	case !a.hasRoot && (a.earliestStartNS == 0 || ns < a.earliestStartNS):
		// No root seen yet (truncated trace) — anchor on the
		// earliest-by-timestamp child as a graceful fallback.
		a.earliestStartNS = ns
		a.serviceName = svc
		a.traceName = s.MetricName
	}
}

// spansetGroup returns the spanset a span row belongs to: a key that is the
// text of its reserved by() group-key labels ("" when there are none), and
// those keys as the spanset's attributes, in by() stage order — reference
// Tempo's GroupOperation appends each stage's attribute after the ones it
// copies forward, so a by() named twice adds two.
func spansetGroup(labels map[string]string) (string, []KeyValue) {
	type groupKey struct {
		ordinal int
		kind    traceql_lower.GroupValueKind
		name    string
		text    string
	}
	var keys []groupKey
	for k, v := range labels {
		label, ok := strings.CutPrefix(k, searchKeyGroupPrefix)
		if !ok {
			continue
		}
		if ordinal, kind, name, ok := traceql_lower.ParseGroupKeyLabel(label); ok {
			keys = append(keys, groupKey{ordinal: ordinal, kind: kind, name: name, text: v})
		}
	}
	if len(keys) == 0 {
		return "", nil
	}
	slices.SortFunc(keys, func(a, b groupKey) int { return cmp.Compare(a.ordinal, b.ordinal) })
	var key strings.Builder
	attributes := make([]KeyValue, 0, len(keys))
	for _, k := range keys {
		key.WriteString(strconv.Quote(k.text))
		attributes = append(attributes, KeyValue{Key: k.name, Value: groupValue(k.kind, k.text)})
	}
	return key.String(), attributes
}

// groupValue types a by() group key's text (groupKeyText) as reference
// Tempo's spanset attribute value (Static.AsAnyValue), by the key's
// GroupValueKind. A NULL key of a number kind is arithmetic over an absent
// attribute, which Tempo evaluates to false; a NULL key of any other kind is
// Tempo's nil, the stringValue groupValueNil. A value whose text does not
// parse as its kind keeps its text, as a stringValue.
func groupValue(kind traceql_lower.GroupValueKind, text string) AnyValue {
	value, present := strings.CutPrefix(text, groupValuePresent)
	if !present {
		switch kind {
		case traceql_lower.GroupValueBool, traceql_lower.GroupValueInt,
			traceql_lower.GroupValueFloat, traceql_lower.GroupValueDuration:
			f := false
			return AnyValue{BoolValue: &f}
		}
		nilText := groupValueNil
		return AnyValue{StringValue: &nilText}
	}
	switch kind {
	case traceql_lower.GroupValueBool:
		if b, err := strconv.ParseBool(value); err == nil {
			return AnyValue{BoolValue: &b}
		}
	case traceql_lower.GroupValueInt:
		if n, err := strconv.ParseInt(value, 10, 64); err == nil {
			v := strconv.FormatInt(n, 10)
			return AnyValue{IntValue: &v}
		}
		if f, err := strconv.ParseFloat(value, 64); err == nil {
			d := Double(f)
			return AnyValue{DoubleValue: &d}
		}
	case traceql_lower.GroupValueFloat:
		if f, err := strconv.ParseFloat(value, 64); err == nil {
			d := Double(f)
			return AnyValue{DoubleValue: &d}
		}
	case traceql_lower.GroupValueDuration:
		if f, err := strconv.ParseFloat(value, 64); err == nil {
			d := time.Duration(int64(f)).String()
			return AnyValue{StringValue: &d}
		}
	}
	return AnyValue{StringValue: &value}
}

// buildSpanSets materialises the trace's spansets, ordered by their group
// key text so two runs over the same data emit them in the same order
// (reference Tempo's order is its group map's, unspecified). In each, a
// deterministic spss cap keeps the earliest spans by start time, spanID as
// the total-order tie-break, so two CH row orders emit the same set.
// Returns nil when no row carried the reserved spanID slot (legacy /
// aggregate shapes) so the summary omits the spanSet fields entirely.
func (a *summaryAcc) buildSpanSets(spss int) []SpanSet {
	keys := slices.Sorted(maps.Keys(a.spansets))
	out := make([]SpanSet, 0, len(keys))
	for _, k := range keys {
		set := a.spansets[k]
		sort.Slice(set.spans, func(i, j int) bool {
			// StartTimeUnixNano is FormatInt of UnixNano — compare
			// numerically, not lexically (string compare breaks across
			// digit-count boundaries).
			ti, _ := strconv.ParseInt(set.spans[i].StartTimeUnixNano, 10, 64)
			tj, _ := strconv.ParseInt(set.spans[j].StartTimeUnixNano, 10, 64)
			if ti != tj {
				return ti < tj
			}
			return set.spans[i].SpanID < set.spans[j].SpanID
		})
		spans := set.spans
		if len(spans) > spss {
			spans = spans[:spss]
		}
		out = append(out, SpanSet{Spans: spans, Matched: set.matched, Attributes: set.attributes})
	}
	return out
}

// sortSummariesStartDesc applies Tempo's /api/search ordering:
// startTimeUnixNano descending (newest trace first); upstream leaves
// ties unspecified, so TraceID ascending is the deterministic
// tie-break.
func sortSummariesStartDesc(out []TraceSummary) {
	sort.Slice(out, func(i, j int) bool {
		si, _ := strconv.ParseInt(out[i].StartTimeUnixNano, 10, 64)
		sj, _ := strconv.ParseInt(out[j].StartTimeUnixNano, 10, 64)
		if si != sj {
			return si > sj
		}
		return out[i].TraceID < out[j].TraceID
	})
}

// traceBatch is the wire-format-agnostic intermediate the trace-by-ID
// assemblers consume: one entry per distinct ResourceAttributes set, in
// deterministic order, with the per-span rows already sorted. Both
// groupBatches (JSON) and groupBatchesProto (proto) map this shape onto
// their wire types, so batch / span ordering can never diverge between
// the two Accept-negotiated paths — or between two sequential calls
// (the unit + e2e determinism pins fetch the same trace via v1 and v2
// and require the v2 envelope's inner trace to be byte-identical to
// the bare v1 trace).
type traceBatch struct {
	resourceAttrs map[string]string
	spans         []traceSpanRow
}

// traceSpanRow carries one sample plus its splitTraceByIDLabels
// partition (span attributes + reserved-key metadata).
type traceSpanRow struct {
	sample    chclient.Sample
	spanAttrs map[string]string
	meta      map[string]string
}

// groupTraceBatches buckets a flat span list by resource-attribute set
// and returns the batches in a fully deterministic order, independent
// of both Go map iteration and the row order ClickHouse happened to
// return:
//
//   - Batches sort by resource service.name first (the field Grafana's
//     "Processes" tab leads with), then by the canonical resource-attr
//     string (format.CanonicalKey) as the total-order tie-break.
//   - Spans within a batch sort by StartTimeUnixNano, then by SpanID.
//
// Without this, the bucket map's iteration order (JSON path) and the
// CH result-row order (span order, both paths) made two sequential
// fetches of the same trace intermittently differ — see the retry-
// masked flake in k3d e2e run 27284868985.
func groupTraceBatches(samples []chclient.Sample) []traceBatch {
	bucket := map[string]*traceBatch{}
	keys := make([]string, 0)
	for _, s := range samples {
		resourceAttrs, spanAttrs, meta := splitTraceByIDLabels(s.Labels)
		// Group by resource-attribute set so Grafana's "Processes" tab
		// gets one batch per service.
		key := format.CanonicalKey(resourceAttrs)
		b, ok := bucket[key]
		if !ok {
			b = &traceBatch{resourceAttrs: resourceAttrs}
			bucket[key] = b
			keys = append(keys, key)
		}
		b.spans = append(b.spans, traceSpanRow{sample: s, spanAttrs: spanAttrs, meta: meta})
	}
	sort.Slice(keys, func(i, j int) bool {
		si := bucket[keys[i]].resourceAttrs["service.name"]
		sj := bucket[keys[j]].resourceAttrs["service.name"]
		if si != sj {
			return si < sj
		}
		return keys[i] < keys[j]
	})
	out := make([]traceBatch, 0, len(keys))
	for _, k := range keys {
		b := bucket[k]
		sort.Slice(b.spans, func(i, j int) bool {
			ti := b.spans[i].sample.Timestamp.UnixNano()
			tj := b.spans[j].sample.Timestamp.UnixNano()
			if ti != tj {
				return ti < tj
			}
			return b.spans[i].meta[traceByIDKeySpanID] < b.spans[j].meta[traceByIDKeySpanID]
		})
		out = append(out, *b)
	}
	return out
}

// groupBatches converts a flat span list into Tempo's `batches` shape
// (one batch per distinct ResourceAttributes set). The wrap-projection
// for /api/traces/{id} (see traceByIDProjections) smuggles span-detail
// fields (TraceId / SpanId / ParentSpanId / SpanKind / StatusCode plus
// the SpanAttributes map) inside chclient.Sample.Labels under reserved
// keys; groupTraceBatches splits them back out (via
// splitTraceByIDLabels) and owns the deterministic batch / span order;
// this helper only maps the intermediate onto the SpanEntry fields
// Grafana's trace-view consumes, keeping ResourceAttributes
// (un-prefixed entries) on the Resource.Attributes map.
func groupBatches(samples []chclient.Sample) []ResourceSpans {
	groups := groupTraceBatches(samples)
	out := make([]ResourceSpans, 0, len(groups))
	for _, g := range groups {
		rs := ResourceSpans{Resource: Resource{Attributes: g.resourceAttrs}}
		for _, row := range g.spans {
			rs.Spans = append(rs.Spans, SpanEntry{
				TraceID:           row.meta[traceByIDKeyTraceID],
				SpanID:            row.meta[traceByIDKeySpanID],
				ParentSpanID:      row.meta[traceByIDKeyParentSpanID],
				Name:              row.sample.MetricName,
				Kind:              row.meta[traceByIDKeySpanKind],
				StartTimeUnixNano: strconv.FormatInt(row.sample.Timestamp.UnixNano(), 10),
				DurationNanos:     int64(row.sample.Value),
				Status:            SpanStatus{Code: row.meta[traceByIDKeyStatusCode], Message: row.meta[traceByIDKeyStatusMessage]},
				Attributes:        row.spanAttrs,
				Events:            spanEventsJSON(decodeSpanEvents(row.meta[traceByIDKeyEventsJSON])),
				Links:             spanLinksJSON(decodeSpanLinks(row.meta[traceByIDKeyLinksJSON])),
			})
		}
		out = append(out, rs)
	}
	return out
}

// splitTraceByIDLabels partitions the chclient.Sample.Labels map into
// (resourceAttrs, spanAttrs, meta) using the reserved-key constants
// established by traceByIDProjections:
//
//   - traceByIDKeySpanAttrsJSON's value is a JSON-encoded map; we
//     json-decode it into spanAttrs.
//   - Keys that exactly match one of the traceByIDKey* metadata
//     constants go into meta.
//   - Everything else stays in resourceAttrs (so Grafana's "Processes"
//     tab still sees ResourceAttributes verbatim).
//
// On the /api/search path (non-trace-by-id), no reserved keys are
// present and the function returns labels as resourceAttrs unchanged.
func splitTraceByIDLabels(labels map[string]string) (resourceAttrs, spanAttrs, meta map[string]string) {
	resourceAttrs = make(map[string]string, len(labels))
	for k, v := range labels {
		switch k {
		case traceByIDKeySpanAttrsJSON:
			if v == "" || v == "{}" {
				continue
			}
			var parsed map[string]string
			if err := json.Unmarshal([]byte(v), &parsed); err != nil {
				// Defensive: malformed JSON should never happen
				// (CH toJSONString is canonical), but if it does we
				// drop the span-attrs rather than failing the whole
				// trace view.
				continue
			}
			spanAttrs = parsed
		case traceByIDKeyTraceID, traceByIDKeySpanID, traceByIDKeyParentSpanID,
			traceByIDKeySpanKind, traceByIDKeyStatusCode, traceByIDKeyStatusMessage,
			traceByIDKeyScopeName, traceByIDKeyScopeVersion,
			traceByIDKeyEventsJSON, traceByIDKeyLinksJSON:
			if meta == nil {
				meta = map[string]string{}
			}
			meta[k] = v
		default:
			resourceAttrs[k] = v
		}
	}
	return resourceAttrs, spanAttrs, meta
}

// writeJSON wraps [httperr.WriteJSON] so package-local callsites stay
// unqualified. The shared helper handles Content-Type + status + body
// encoding identically across all three handlers.
func writeJSON(w http.ResponseWriter, status int, body any) {
	httperr.WriteJSON(w, status, body)
}

// writeTraceProto marshals a *tempopb.Trace and writes it with
// Content-Type: application/protobuf so Grafana's Tempo plugin can
// proto.Unmarshal the body directly. Mirrors reference Tempo's
// `/api/traces/{id}` Accept-protobuf branch (see
// grafana/tempo:cmd/tempo/app/...querier.go) — same Content-Type,
// same payload shape (root *tempopb.Trace), same status semantics.
//
// On marshal failure we fall back to a JSON error envelope rather
// than half-writing a malformed proto body: a partial proto blob
// surfaces in Grafana as a generic "illegal wireType" message that
// hides the underlying cause, while the JSON envelope at least lets
// the operator see what the marshal error was.
func writeTraceProto(w http.ResponseWriter, status int, t *tempopb.Trace) {
	b, err := proto.Marshal(t)
	if err != nil {
		httperr.WriteJSON(w, http.StatusInternalServerError, ErrorResponse{
			Error: true, Message: fmt.Sprintf("proto marshal: %v", err),
		})
		return
	}
	w.Header().Set("Content-Type", "application/protobuf")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// writeTraceByIDV2 emits the `/api/v2/traces/{id}` envelope in the
// negotiated encoding, mirroring upstream Tempo's
// `modules/frontend/combiner/common.go` internalMarshalAs:
//
//   - Accept: protobuf → proto.Marshal(*tempopb.TraceByIDResponse),
//     Content-Type: application/protobuf. This is what Grafana 12.x's
//     Tempo plugin unmarshals before its OTLP conversion.
//   - otherwise → gogo jsonpb (the proto3 JSON mapping: camelCase
//     field names, base64 bytes, zero-valued fields omitted), i.e.
//     `{"trace":{"resourceSpans":[…]},"metrics":{}}` — NOT the bare
//     v1 `{"batches":[…]}` shape, and NOT MarshalToJSONV1's
//     `batches` rename (that helper is v1-only upstream).
//
// On marshal failure both branches fall back to the JSON error
// envelope, same rationale as writeTraceProto.
func writeTraceByIDV2(w http.ResponseWriter, status int, resp *tempopb.TraceByIDResponse, asProto bool) {
	var (
		b   []byte
		err error
	)
	contentType := "application/json"
	if asProto {
		contentType = "application/protobuf"
		b, err = proto.Marshal(resp)
	} else {
		var s string
		s, err = new(jsonpb.Marshaler).MarshalToString(resp)
		b = []byte(s)
	}
	if err != nil {
		httperr.WriteJSON(w, http.StatusInternalServerError, ErrorResponse{
			Error: true, Message: fmt.Sprintf("trace-by-id v2 marshal: %v", err),
		})
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// isValidTraceID mirrors reference Tempo's trace-id grammar on the
// `/api/traces/{id}` (v1 + v2) wire: a lowercase hex string of length
// 16 or 32. Callers must `strings.ToLower` the input first so
// upper-case IDs are accepted (Grafana sometimes emits upper-case);
// the length check here is on the lowered string so it stays
// allocation-free in the hot path. Anything else — non-hex bytes,
// off-by-one length, empty — is a 400 ("invalid trace id") before
// the engine lookup, matching upstream behaviour.
func isValidTraceID(id string) bool {
	switch len(id) {
	case spanIDHexLen, traceIDHexLen:
	default:
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// writeError emits Tempo's distinct error envelope
// `{traceID, spanID, error, message}` (vs Prom's
// `{status, errorType, error}`) so Grafana renders the right UI. The
// envelope shape is wire-format invariant — it stays per-handler rather
// than living in httperr.
//
// When the underlying error chain contains chclient.ErrCircuitOpen
// (the GA-default downstream-CH circuit breaker is OPEN) the writer
// stamps `Retry-After` on the response — sized from the tripped breaker's
// own recovery interval, which the error carries — so well-behaved clients
// back off for exactly the breaker's recovery window. The 503 status is
// supplied by ClassifyErr / ErrClass.HTTPStatus; the header
// is set here so all Tempo error paths get it without each call site
// repeating the boilerplate.
func writeError(w http.ResponseWriter, status int, traceID, spanID string, err error) {
	if errors.Is(err, chclient.ErrCircuitOpen) {
		w.Header().Set("Retry-After", strconv.Itoa(chclient.RetryAfterSeconds(err)))
	}
	httperr.WriteJSON(w, status, ErrorResponse{
		TraceID: traceID, SpanID: spanID, Error: true,
		Message: chclient.SafeMessage(err),
	})
}

// panicEnvelope is the [telemetry.PanicRenderer] for the Tempo head:
// when QueryMiddleware recovers a handler panic before any response was
// committed, it renders Tempo's distinct error shape
// (`{traceID, spanID, error, message}`) with a 500 status so Grafana's
// Tempo datasource sees a clean error instead of a dropped connection.
// The recovered value + stack are logged by the middleware via the OTLP
// slog bridge; this only shapes the wire response.
func panicEnvelope(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusInternalServerError, "", "",
		errors.New("internal server error"))
}
