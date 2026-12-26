package loki

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"

	"github.com/tsouza/cerberus/internal/api/admit"
	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/api/httperr"
	"github.com/tsouza/cerberus/internal/api/reqctx"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/logql"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/qlcommon"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/telemetry"
)

// Querier is the subset of *chclient.Client that the Handler needs for
// the non-engine endpoints (labels / series / index-stats / volume /
// detected-fields / tail). The /query and /query_range data-plane
// endpoints now run through engine.Engine, which carries its own
// narrower Querier — Handler still owns this broader interface so
// the metadata endpoints can stub it in tests.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) ([]chclient.Sample, error)
	QueryStrings(ctx context.Context, sql string, args ...any) ([]string, error)
	QueryDetectedFieldRows(ctx context.Context, sql string, args ...any) ([]chclient.DetectedFieldRow, error)
	QueryTimestampedLines(ctx context.Context, sql string, args ...any) ([]chclient.TimestampedLine, error)
	QueryIndexStats(ctx context.Context, sql string, args ...any) (chclient.IndexStatsRow, error)
	QueryIndexVolume(ctx context.Context, sql string, args ...any) ([]chclient.IndexVolumeRow, error)
	QueryLabelSets(ctx context.Context, sql string, args ...any) ([]map[string]string, error)
	// QueryLabelCardinalities serves the /detected_labels catalog-eligible
	// read path (cerberus issue #2770) — see detected_labels.go.
	QueryLabelCardinalities(ctx context.Context, sql string, args ...any) ([]chclient.LabelCardinalityRow, error)
}

// Handler implements the Loki HTTP API endpoints cerberus speaks. Mount
// it via Handler.Mount(mux). The current vertical slice covers
// /loki/api/v1/query, /loki/api/v1/query_range, /loki/api/v1/index/stats
// + /index/volume, plus the metadata endpoints /labels,
// /label/<name>/values, /series, /detected_fields, /patterns.
type Handler struct {
	// Client runs the statements the handler dispatches itself, outside the
	// Engine. New wraps it so each one carries the Engine's spill thresholds
	// (spillingQuerier).
	Client    Querier
	Schema    schema.Logs
	Optimizer *optimizer.Driver
	Logger    *slog.Logger

	// Engine drives the /query and /query_range data-plane endpoints
	// (parse → lower → wrap-projection → optimize → emit → execute).
	// Constructed lazily in New so callers don't need to wire it
	// explicitly; the engine.Engine instance shares this handler's
	// Optimizer + Client.
	Engine *engine.Engine

	// Lang is a long-lived template adapter — its Schema is the
	// canonical handle the metadata endpoints share. The /query and
	// /query_range handlers DO NOT reuse this instance: they construct
	// a fresh *logql.Lang per request via langForRequest so the
	// request's [start, end] window threads into the lowering as a
	// `Timestamp BETWEEN ?` predicate. Held as a pointer so the
	// metadata path can pivot on the same schema without re-allocating.
	Lang *logql.Lang

	// Limiter caps in-flight Loki API requests. nil disables the
	// admission middleware. Wired from CERBERUS_ADMIT_LOKI. It fronts
	// every route EXCEPT /tail — see TailLimiter.
	Limiter *admit.Limiter

	// TailLimiter caps concurrent /tail WebSocket sessions. nil leaves
	// tailing unadmitted. Wired from CERBERUS_ADMIT_TAIL, and it is a
	// DIFFERENT *admit.Limiter instance than Limiter — that separation is
	// the whole point of the field.
	//
	// A semaphore counts requests, but the quantity worth bounding is
	// occupancy-time, and the two only agree while every occupant is
	// short-lived. /tail's occupants are not: the handler holds its slot
	// from the WebSocket upgrade until the client disconnects (which is
	// why CERBERUS_HTTP_WRITE_TIMEOUT defaults to unlimited — nothing
	// else reclaims it). Fronted by the same semaphore as /query and the
	// metadata routes, N idle Grafana Live-tail panels permanently
	// occupy N of the Loki head's slots, occupancy ratchets one way, and
	// every subsequent Loki request on the replica 503s until a tail
	// client disconnects — issue #1482. Two budgets means a full tail
	// budget costs ordinary queries nothing.
	//
	// Unlike every other route, /tail does NOT front this limiter with
	// admit.Middleware — see handleTail's doc comment (issue #2048) for
	// why the acquire has to happen after the WebSocket upgrade instead.
	TailLimiter *admit.Limiter

	// Version is the cerberus build identifier surfaced via
	// `/loki/api/v1/status/buildinfo`. Wired from cmd/cerberus's
	// build-time `Version` var so Grafana's Loki datasource per-page
	// probe sees a real value; left empty in tests (the buildinfo
	// handler still returns 200 with empty-string fields, matching
	// upstream Loki's behaviour when build metadata is unset).
	Version string

	// QueryTimeout is the configured default per-query wall-clock cap
	// (CERBERUS_QUERY_TIMEOUT). Loki's query API accepts a `timeout`
	// param; when present it min's against this default (the smaller
	// wins) and the result is threaded onto the request ctx as both a
	// context deadline and chclient.WithQueryTimeout (the ClickHouse
	// max_execution_time override). Wired from
	// Config.ClickHouse.QueryTimeout in cmd/cerberus; 0 applies no
	// per-request override (the Client default still caps every query).
	QueryTimeout time.Duration

	// TailWriteTimeout bounds a single /tail WebSocket write before a slow /
	// dead client is torn down. Wired from CERBERUS_LOKI_TAIL_WRITE_TIMEOUT
	// (Config.LokiTailWriteTimeout) in cmd/cerberus. Zero falls back to the
	// package default (defaultTailWriteTimeout) so tests that build a bare
	// Handler keep the historical 10s bound.
	TailWriteTimeout time.Duration

	// PatternsMinVolume is the minimum total sample count a
	// /loki/api/v1/patterns cluster must reach before it is returned,
	// mirroring upstream Loki's minClusterSize (cerberus issue #2081).
	// Wired from CERBERUS_LOKI_PATTERNS_MIN_VOLUME (Config.LokiPatternsMinVolume)
	// in cmd/cerberus. Unlike TailWriteTimeout above, zero is a MEANINGFUL
	// configured value here (it disables the floor, returning every
	// detected template — cerberus's pre-#2205 behaviour), not an
	// unset marker, so New sets this to defaultPatternsMinVolume directly
	// rather than falling back to it at the point of use.
	PatternsMinVolume int

	// TextIndexLineFilter is chopt text_index_line_filter's resolved
	// verdict (cerberus issue #2773), wired from cmd/cerberus's boot
	// EnabledSet at construction (mirroring Limiter/QueryTimeout/Version
	// above). langForRequest / langForRangeRequest copy it onto every
	// per-request *logql.Lang; New's own long-lived h.Lang picks it up the
	// same way a caller sets any other post-construction field. false (the
	// default — every bare Handler{} test fixture) keeps the LogQL emitter
	// byte-identical to today.
	TextIndexLineFilter bool

	// Strategies holds the chsql.SchemaStrategies the boot requirements
	// check resolved for every signal's tables, wired in cmd/cerberus and
	// updated by the schema re-probe when the tables appear after boot.
	// Each request takes one snapshot of the logs ones when it enters the
	// handler (Mount, logsStrategies): langForRequest / langForRangeRequest
	// copy it onto the per-request *logql.Lang, and the metadata and tail
	// builders thread it onto every QueryBuilder they build
	// (attr_strategy.go). A nil cell loads the zero value, which renders
	// every logs attribute column as a Map.
	Strategies *chsql.SchemaStrategiesCell

	// LabelCatalogEnabled reports whether internal/schema/ddl provisioned
	// the loki_label_catalog refreshable materialized view (cerberus issue
	// #2770) — the resolved chopt loki_catalog_mv verdict, wired from
	// Config.SchemaLokiCatalogMV in cmd/cerberus. false (the default,
	// matching every un-wired Handler in tests) leaves
	// handleDetectedLabels on its existing per-request GROUP BY path
	// unconditionally, byte-identical to before this feature existed.
	LabelCatalogEnabled bool

	// BodyTTL is the resolved logs table Body column TTL (cerberus issue
	// #2769), wired from Config.SchemaProvisioning.LogsBodyTTL in
	// cmd/cerberus. Zero (the default, matching every un-wired Handler in
	// tests) is "column TTL off" — /query and /query_range never stamp
	// HeaderBodyTTLWindow, byte-identical to before this feature existed.
	// When set, it is ALSO the boundary /query and /query_range compare
	// the request's own window start against — see
	// bodyTTLBoundaryCrossed and HeaderBodyTTLWindow's doc comments for
	// why a real ClickHouse-side Body TTL needs an HTTP-visible signal at
	// all.
	BodyTTL time.Duration

	// onQueryRangeDrain, when non-nil, is invoked once per
	// /loki/api/v1/query_range request with the number of rows
	// h.Engine.Query pulled from ClickHouse (res.Inspected) — the
	// eager-path drain count, mirroring api/prom's onRangeDrain /
	// onInstantDrain and api/tempo's SearchMetrics.InspectedTraces. Loki's
	// /query_range has no streaming cursor: Engine.Query drains the whole
	// result before buildRangeData pivots it into the matrix/streams wire
	// shape, so res.Inspected IS the drain the boundsdrain harness bounds.
	// Production leaves it nil so the hot path is byte-unchanged; only
	// tests install it.
	onQueryRangeDrain func(int64)
}

// New constructs a Handler with the seed optimizer wired in.
func New(client Querier, s schema.Logs, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	opt := optimizer.Default()
	h := &Handler{
		Schema:            s,
		Optimizer:         opt,
		Logger:            logger,
		Engine:            &engine.Engine{Optimizer: opt, Client: client},
		Lang:              &logql.Lang{Schema: s},
		PatternsMinVolume: defaultPatternsMinVolume,
	}
	h.Client = &spillingQuerier{inner: client, h: h}
	return h
}

// logsStrategies returns the logs SchemaStrategies a request renders under:
// the snapshot withRequestStrategies took when the request entered the
// handler, or what Strategies holds now for a ctx that carries none.
func (h *Handler) logsStrategies(ctx context.Context) chsql.SchemaStrategies {
	return h.Strategies.RequestStrategies(ctx, chsql.SignalLogs)
}

// withRequestStrategies wraps hf so the request it serves carries one
// snapshot of the logs SchemaStrategies, which every statement it emits
// renders under.
func (h *Handler) withRequestStrategies(hf http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hf(w, r.WithContext(h.Strategies.WithRequestStrategies(r.Context(), chsql.SignalLogs)))
	}
}

// Mount registers the Loki-compatible endpoints under /loki/api/v1/ on
// mux. Query + range + index/stats + index/volume cover the data-plane;
// the metadata endpoints (/labels, /label/{name}/values, /series,
// /detected_fields, /detected_field/{name}/values, /detected_labels,
// /patterns) cover what Grafana's logs UI queries to
// populate label autocomplete, the streams chooser, and the patterns
// panel. /patterns trains a drain template miner over the peek window.
func (h *Handler) Mount(mux *http.ServeMux) {
	// Route every endpoint through the cerberus.queries.* counter +
	// duration middleware. WebSocket /tail is included — a
	// long-lived tail counts as one query for the purposes of total
	// volume bookkeeping; its duration will skew toward the long tail
	// of the histogram, which is what dashboards want to see anyway.
	// registerWith mounts one pattern behind a CHOSEN admission budget.
	// admit.Middleware (outer) → telemetry.QueryMiddleware (inner) —
	// rejections are accounted on cerberus.admit.rejected_total, not on
	// cerberus.queries.*. See prom.Handler.Mount for the full layering
	// note.
	registerWith := func(limiter *admit.Limiter, pattern string, hf http.HandlerFunc) {
		mux.Handle(pattern, limiter.Middleware(1, telemetry.QueryMiddleware("logql", panicEnvelope, h.withRequestStrategies(hf))))
	}
	// register mounts an ordinary, short-lived Loki route on the shared
	// request budget (CERBERUS_ADMIT_LOKI). /tail is the one route that
	// does NOT go through here — see the mount comment on it below.
	register := func(pattern string, hf http.HandlerFunc) {
		registerWith(h.Limiter, pattern, hf)
	}
	register("GET /loki/api/v1/query", h.handleQuery)
	register("POST /loki/api/v1/query", h.handleQuery)
	register("GET /loki/api/v1/query_range", h.handleQueryRange)
	register("POST /loki/api/v1/query_range", h.handleQueryRange)
	register("GET /loki/api/v1/index/stats", h.handleIndexStats)
	register("POST /loki/api/v1/index/stats", h.handleIndexStats)
	register("GET /loki/api/v1/index/volume", h.handleIndexVolume)
	register("POST /loki/api/v1/index/volume", h.handleIndexVolume)
	register("GET /loki/api/v1/labels", h.handleLabels)
	register("POST /loki/api/v1/labels", h.handleLabels)
	register("GET /loki/api/v1/label/{name}/values", h.handleLabelValues)
	register("POST /loki/api/v1/label/{name}/values", h.handleLabelValues)
	register("GET /loki/api/v1/series", h.handleSeries)
	register("POST /loki/api/v1/series", h.handleSeries)
	register("GET /loki/api/v1/detected_fields", h.handleDetectedFields)
	register("POST /loki/api/v1/detected_fields", h.handleDetectedFields)
	register("GET /loki/api/v1/detected_field/{name}/values", h.handleDetectedFieldValues)
	register("POST /loki/api/v1/detected_field/{name}/values", h.handleDetectedFieldValues)
	register("GET /loki/api/v1/detected_labels", h.handleDetectedLabels)
	register("POST /loki/api/v1/detected_labels", h.handleDetectedLabels)
	register("GET /loki/api/v1/patterns", h.handlePatterns)
	register("POST /loki/api/v1/patterns", h.handlePatterns)
	// /tail is WebSocket-upgrade only; no POST counterpart in upstream Loki.
	// Its slot is held for the session's whole lifetime, so it must not be
	// drawn from the budget the millisecond-scale routes above share (see
	// the TailLimiter field doc and issue #1482) — that much matches every
	// other route's registerWith call.
	//
	// What does NOT match is going through registerWith's admit.Middleware:
	// that middleware acquires (or refuses) the slot BEFORE next runs, i.e.
	// before the WebSocket handshake, so a refusal reaches the client as a
	// 503 that never became a WebSocket at all. Reference Loki upgrades
	// FIRST and enforces its tail limit inside the handler, so a rejection
	// reaches an already-101'd client as a close frame — a shape a
	// WebSocket client can actually act on, where an HTTP 503 on the
	// handshake is invisible to WebSocket-level close handling (issue
	// #2048). handleTail therefore acquires TailLimiter itself, after
	// Upgrade succeeds; mounting it bypasses registerWith so the standard
	// admission wrapper cannot double-gate the same budget beforehand.
	mux.Handle("GET /loki/api/v1/tail", telemetry.QueryMiddleware("logql", panicEnvelope, h.withRequestStrategies(h.handleTail)))
	// Format-query + build-info probes. Grafana's Loki datasource hits
	// /status/buildinfo on every page load to gate feature flags
	// (LogQL editor capabilities, label-browser presence) and uses
	// /format_query when the query-editor's "Format query" button is
	// pressed. Neither endpoint touches ClickHouse.
	register("GET /loki/api/v1/format_query", h.handleFormatQuery)
	register("POST /loki/api/v1/format_query", h.handleFormatQuery)
	register("GET /loki/api/v1/status/buildinfo", h.handleBuildInfo)
	// Drilldown-limits config probe — Grafana's first-party Logs
	// Drilldown app (preinstalled in 12.x) fetches this on boot to
	// gate the Patterns tab / volume panels / level filtering.
	// Upstream registers GET only (pkg/loki/loki.go).
	register("GET /loki/api/v1/drilldown-limits", h.handleDrilldownLimits)

	// JSON-shaped 404 fallback for unmatched /loki/api/v1/* routes. Without
	// this, http.ServeMux serves Go's plain-text "404 page not found"
	// body, which trips Grafana 11.2+ — the Loki datasource probes feature
	// endpoints (e.g. /detected_labels on older cerberus) and expects a
	// JSON envelope even on misses. Registering the catch-all on the
	// prefix keeps unrelated routes (/, /healthz, /metrics, the Prom and
	// Tempo paths) untouched.
	mux.HandleFunc("/loki/api/", h.handleLokiNotFound)
}

// handleLokiNotFound serves a JSON-shaped 404 for unmatched /loki/* paths.
// Mirrors the wire envelope writeError emits on real 400/500s so Grafana
// parses the body uniformly regardless of which route missed.
func (h *Handler) handleLokiNotFound(w http.ResponseWriter, r *http.Request) {
	writeError(w, http.StatusNotFound, ErrBadData, errLokiPathNotFound{path: r.URL.Path})
}

// errLokiPathNotFound is a tiny typed error so the 404 body carries the
// request path back to the operator (Grafana surfaces the `error` field
// in datasource health checks). Implementing error keeps writeError's
// signature untouched.
type errLokiPathNotFound struct{ path string }

func (e errLokiPathNotFound) Error() string {
	return "unknown loki endpoint: " + e.path
}

// handleFormatQuery implements `/loki/api/v1/format_query`. Takes a
// `query` parameter, parses it with the upstream LogQL syntax parser,
// and returns the pretty-printed string. Grafana's logs query editor
// uses this to format on save / on the explicit "Format query" button.
// Wrapped in the standard {status, data} envelope so the Loki
// datasource decodes it identically to /labels and /series.
func (h *Handler) handleFormatQuery(w http.ResponseWriter, r *http.Request) {
	q := r.FormValue("query")
	if q == "" {
		writeError(w, http.StatusBadRequest, ErrBadData, errors.New("missing query parameter"))
		return
	}
	expr, err := syntax.ParseExpr(q)
	if err != nil {
		writeError(w, http.StatusBadRequest, ErrBadData, err)
		return
	}
	writeJSON(w, http.StatusOK, Response{
		Status: "success",
		Data:   expr.String(),
	})
}

// handleBuildInfo implements `/loki/api/v1/status/buildinfo`. Returns
// the upstream Loki BuildInfo shape (version / revision / branch /
// buildUser / buildDate / goVersion) as a flat top-level JSON object —
// the Loki API documents this endpoint's body as the BuildInfo struct
// directly, NOT wrapped in the {status, data} envelope the rest of
// the v1 surface uses. Grafana parses this body to decide which LogQL
// features to enable in the query editor.
func (h *Handler) handleBuildInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, BuildInfo{
		Version:   h.Version,
		GoVersion: runtime.Version(),
	})
}

// HeaderBodyTTLWindow warns a LogQL /query or /query_range response that
// its window overlaps the portion of the logs table whose Body column has
// already aged out under the operator-opt-in column TTL (cerberus issue
// #2769, Handler.BodyTTL): the row itself (severity, labels, trace
// correlation) survives at the signal's full row-level retention, but
// Body is cleared to empty past this earlier boundary. This is a REAL
// parity gap with upstream Loki at equal retention, not a cerberus bug —
// a `|=` line filter or `line_format` template silently matches/renders
// as though the line were empty, and both a raw returned line and
// bytes_over_time read as empty too, exactly where real Loki would still
// return the full text. Stamped ONLY when Handler.BodyTTL is configured
// (0, the default, never stamps it — byte-identical to before this
// feature existed) AND the request's own window start is at or before
// the boundary — see bodyTTLBoundaryCrossed.
const HeaderBodyTTLWindow = "X-Cerberus-Body-TTL-Window"

// bodyTTLWindowWarning is HeaderBodyTTLWindow's fixed value — a short,
// human-readable pointer to the tradeoff rather than a machine-parsed
// code, since the header's only consumer today is an operator or a
// Grafana panel surfacing response headers, not automation.
const bodyTTLWindowWarning = "query window includes rows whose Body column has expired under the configured column TTL (cerberus issue #2769) — line filters, line_format, and bytes_over_time see an empty line there"

// bodyTTLBoundaryCrossed reports whether a query window starting at start
// includes any row old enough for its Body column to have already
// expired under bodyTTL, evaluated against now. bodyTTL<=0 (the "column
// TTL off" default) always returns false. now is threaded explicitly
// rather than read via time.Now() here so the boundary comparison is a
// pure, table-driven-testable function; the two handler call sites below
// pass time.Now().
func bodyTTLBoundaryCrossed(bodyTTL time.Duration, start, now time.Time) bool {
	if bodyTTL <= 0 {
		return false
	}
	return !start.After(now.Add(-bodyTTL))
}

func (h *Handler) handleQuery(w http.ResponseWriter, r *http.Request) {
	// r.FormValue merges URL query params with a POST form-encoded body
	// (auto-calling ParseForm). Grafana's Loki datasource POSTs queries as
	// an application/x-www-form-urlencoded body, so reading r.URL.Query()
	// alone returns an empty `query` → 400. FormValue keeps GET behaviour
	// byte-identical while making the POST routes (registered in Mount)
	// actually work.
	q := r.FormValue("query")
	if q == "" {
		writeError(w, http.StatusBadRequest, ErrBadData, errors.New("missing query parameter"))
		return
	}
	ts, err := format.ParseTimeUnixScaled(r.FormValue("time"), time.Now())
	if err != nil {
		writeError(w, http.StatusBadRequest, ErrBadData, err)
		return
	}
	limit, err := parseLogLimit(r.FormValue("limit"))
	if err != nil {
		writeError(w, http.StatusBadRequest, ErrBadData, err)
		return
	}
	dir := parseLogDirection(r.FormValue("direction"))

	ctx, cancel, ok := h.applyQueryTimeout(w, r)
	if !ok {
		return
	}
	defer cancel()

	// Instant /query: collapse the window onto a single point using
	// [qlcommon.InstantLookback], the same instant-lookback PromQL uses.
	// Threading [ts - InstantLookback, ts] keeps the Scan filtered to
	// that envelope so the SQL doesn't return every matching log in the
	// table.
	//
	// This is cerberus's own envelope, not an upstream Loki contract —
	// see [qlcommon.InstantLookback]'s doc. Upstream's instant handler
	// 400s a log selector outright, and its own 30s
	// `max_look_back_period` is unreachable from HTTP.
	categorize := wantsCategorizedLabels(r)
	lang := h.langForRequest(ctx, ts.Add(-qlcommon.InstantLookback), ts, limit, dir)
	lang.CategorizeLabels = categorize
	res, err := h.Engine.Query(ctx, lang, q)
	if err != nil {
		h.respondError(r.Context(), w, classifyEngineErr(err))
		return
	}
	expr, _ := res.Meta.Extra["expr"].(syntax.Expr)
	h.Logger.Debug("cerberus loki query", "logql", telemetry.SanitizeForLog(q), "sql", res.SQL, "args", telemetry.SanitizeArgsForLog(res.Args))

	data, err := buildInstantData(expr, res.Samples, ts, h.Schema, limit, dir, categorize)
	if err != nil {
		h.respondError(r.Context(), w, err)
		return
	}

	httperr.WriteEngineHeaders(w, res.Headers)
	if bodyTTLBoundaryCrossed(h.BodyTTL, ts.Add(-qlcommon.InstantLookback), time.Now()) {
		w.Header().Set(HeaderBodyTTLWindow, bodyTTLWindowWarning)
	}
	writeJSON(w, http.StatusOK, Response{
		Status: "success",
		Data:   data,
	})
}

func (h *Handler) handleQueryRange(w http.ResponseWriter, r *http.Request) {
	// r.FormValue merges URL query params with a POST form-encoded body
	// (auto-calling ParseForm). Grafana's Loki datasource POSTs queries as
	// an application/x-www-form-urlencoded body; reading r.URL.Query() alone
	// returns an empty `query` → 400. FormValue keeps GET byte-identical.
	q := r.FormValue("query")
	if q == "" {
		writeError(w, http.StatusBadRequest, ErrBadData, errors.New("missing query parameter"))
		return
	}
	start, err := format.ParseTimeUnixScaled(r.FormValue("start"), time.Time{})
	if err != nil || start.IsZero() {
		writeError(w, http.StatusBadRequest, ErrBadData, errors.New("missing or invalid 'start' parameter"))
		return
	}
	end, err := format.ParseTimeUnixScaled(r.FormValue("end"), time.Time{})
	if err != nil || end.IsZero() {
		writeError(w, http.StatusBadRequest, ErrBadData, errors.New("missing or invalid 'end' parameter"))
		return
	}
	step, err := parseQueryRangeStep(r.FormValue("step"), start, end)
	if err != nil {
		writeError(w, http.StatusBadRequest, ErrBadData, err)
		return
	}
	// Only a STRICTLY inverted window is rejected. Upstream Loki's
	// check is `if result.End.Before(result.Start)` (pkg/loghttp/query.go)
	// — `start == end` is accepted and answers with the single anchor a
	// zero-width window produces. (Upstream's error STRING over-claims,
	// saying "before or equal to"; the code is the reference, and the
	// message here matches the predicate rather than copying that.) The
	// Loki metadata endpoints in this package already use the
	// non-strict form; only /query_range diverged.
	if end.Before(start) {
		writeError(w, http.StatusBadRequest, ErrBadData, errors.New("'end' must not be before 'start'"))
		return
	}
	// Cap the returned points per timeseries (end-start)/step, mirroring the
	// Prom head's resolution ceiling. Without it an unauthenticated client can
	// force an arbitrarily wide matrix fan-out (compute-DoS). Uses the shared
	// format.MaxResolutionPoints so all three heads reject the same shape.
	if end.Sub(start)/step > format.MaxResolutionPoints {
		// Pre-parse cap rejection: no CH query runs, so query_log can never
		// reflect it. Record a decision-only "rejected" corpus row.
		h.Engine.ObserveCapRejection("logql")
		writeError(w, http.StatusBadRequest, ErrBadData, errors.New(format.ResolutionCapMessage))
		return
	}
	limit, err := parseLogLimit(r.FormValue("limit"))
	if err != nil {
		writeError(w, http.StatusBadRequest, ErrBadData, err)
		return
	}
	dir := parseLogDirection(r.FormValue("direction"))

	ctx, cancel, ok := h.applyQueryTimeout(w, r)
	if !ok {
		return
	}
	defer cancel()

	categorize := wantsCategorizedLabels(r)
	lang := h.langForRangeRequest(ctx, start, end, step, limit, dir)
	lang.CategorizeLabels = categorize
	res, err := h.Engine.Query(ctx, lang, q)
	if err != nil {
		h.respondError(r.Context(), w, classifyEngineErr(err))
		return
	}
	if h.onQueryRangeDrain != nil {
		h.onQueryRangeDrain(res.Inspected)
	}
	expr, _ := res.Meta.Extra["expr"].(syntax.Expr)
	h.Logger.Debug("cerberus loki query_range", "logql", telemetry.SanitizeForLog(q), "sql", res.SQL, "args", telemetry.SanitizeArgsForLog(res.Args))

	data, err := buildRangeData(expr, res.Samples, start, end, step, h.Schema, limit, dir, categorize)
	if err != nil {
		h.respondError(r.Context(), w, err)
		return
	}

	httperr.WriteEngineHeaders(w, res.Headers)
	if bodyTTLBoundaryCrossed(h.BodyTTL, start, time.Now()) {
		w.Header().Set(HeaderBodyTTLWindow, bodyTTLWindowWarning)
	}
	writeJSON(w, http.StatusOK, Response{
		Status: "success",
		Data:   data,
	})
}

// langForRequest builds a per-request *logql.Lang carrying the request's
// [start, end] window plus the parsed `limit` / `direction` (see
// [logql.Lang.LogLineLimit]). The engine threads Start / End down through
// logql.LowerAt so every Scan(LogsTable) gains a
// `Timestamp BETWEEN start AND end` predicate at the SQL layer. Without
// it, /query and /query_range would return every matching log row
// regardless of the requested window, violating the wire-format
// contract. limit/dir are threaded unconditionally — including for a
// metric query, which the handler doesn't know it's building until the
// lowering classifies the parsed expression — since
// logLineLimit only ever engages for a genuine log-line plan.
func (h *Handler) langForRequest(ctx context.Context, start, end time.Time, limit int, dir logDirection) *logql.Lang {
	return &logql.Lang{
		Schema:              h.Schema,
		Start:               start,
		End:                 end,
		TextIndexLineFilter: h.TextIndexLineFilter,
		LogLineLimit:        int64(limit),
		LogLineBackward:     dir == directionBackward,
		Strategies:          h.logsStrategies(ctx),
	}
}

// defaultQueryRangeStepDivisor is the number of grid points reference Loki
// sizes an absent `?step=` to: `pkg/loghttp/params.go`'s
// defaultQueryRangeStep is `max(floor((end-start).Seconds()/250), 1)`
// seconds, so a one-hour window answers on a 14 s grid and a window under
// 250 s on a 1 s one. Mirrored by value because the function is
// unexported upstream.
const defaultQueryRangeStepDivisor = 250

// defaultQueryRangeStep is the step /loki/api/v1/query_range uses when the
// request carries none — reference Loki's own derivation (see
// defaultQueryRangeStepDivisor). A 1 m constant here answered a 1 h metric
// query_range on a 60 s grid where Loki answers on a 14 s one: a different
// sample count, and different per-anchor values for every window function.
func defaultQueryRangeStep(start, end time.Time) time.Duration {
	secs := math.Floor(end.Sub(start).Seconds() / defaultQueryRangeStepDivisor)
	return time.Duration(math.Max(secs, 1)) * time.Second
}

// parseQueryRangeStep resolves the `?step=` of a /loki/api/v1/query_range
// request. ABSENT and MALFORMED are different requests: upstream Loki
// derives an absent step from the window (defaultQueryRangeStep — its
// `parseSecondsOrDuration` is only reached when the param is present) and
// returns 400 `cannot parse %q to a valid duration` for one it cannot
// parse. Collapsing both into a default answered `?step=banana` with a 200
// over a grid the client never asked for. An explicitly non-positive step
// is rejected too — it would divide by zero in the resolution cap, and
// upstream rejects the same shape (loghttp.ParseRangeQuery's
// errZeroOrNegativeStep), as does the Prom head's `step <= 0` guard.
// `parsePatternsStep` in patterns.go splits the same cases the same way.
func parseQueryRangeStep(raw string, start, end time.Time) (time.Duration, error) {
	if raw == "" {
		return defaultQueryRangeStep(start, end), nil
	}
	step, err := format.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("cannot parse %q to a valid duration", raw)
	}
	if step <= 0 {
		return 0, errors.New("missing or invalid 'step' parameter")
	}
	return step, nil
}

// langForRangeRequest builds a per-request *logql.Lang carrying the
// request's [start, end, step] for metric queries, plus the parsed
// `limit` / `direction` for the log-line case — see [langForRequest].
// The engine threads Step alongside Start / End so range-aggregation
// lowerings switch to the matrix RangeWindow shape (one row per anchor
// across [start, end] spaced by step). Without this, metric queries
// whose seeded data lies outside the last 5 minutes of wall-clock
// return an empty matrix because the windowed-array filter anchors at
// `now64(9)`. Log queries also use this entry point — Step is harmless
// on the non-metric path since lowerCtx.rangeMode() only fires inside
// the range-aggregation lowering.
func (h *Handler) langForRangeRequest(ctx context.Context, start, end time.Time, step time.Duration, limit int, dir logDirection) *logql.Lang {
	return &logql.Lang{
		Schema:              h.Schema,
		Start:               start,
		End:                 end,
		Step:                step,
		TextIndexLineFilter: h.TextIndexLineFilter,
		LogLineLimit:        int64(limit),
		LogLineBackward:     dir == directionBackward,
		Strategies:          h.logsStrategies(ctx),
	}
}

// classifyEngineErr maps the error chains engine.Engine returns onto
// the Loki HTTP error vocabulary. Parse-stage errors arrive already
// wrapped in *apiError by [logql.Lang.Parse] (400 bad_data for parser
// failures, 422 execution for lower failures), so errors.As pulls them
// out unchanged. Engine-wrapped emit / execute errors are bare wrapped
// strings — we sniff the stage prefix to map emit → 500 and execute →
// 502 with the right Loki errorType.
// applyQueryTimeout derives the request context the /query and
// /query_range handlers run under, honouring Loki's `timeout` query
// param via the shared [reqctx.ApplyQueryTimeout]. The caller MUST defer
// the returned cancel (a no-op when no deadline was installed). A
// malformed ?timeout= is a 400 bad_data; ok=false signals the caller
// already wrote the error and must return.
// metadataContext derives the context a metadata endpoint's ClickHouse
// round trip runs under: the request context with the configured
// QueryTimeout installed (reqctx.WithQueryBudget) — the same Go-side
// watchdog /query and /query_range install through applyQueryTimeout, so a
// hung backend answers 503 errorType=timeout at the deadline and the
// handler returns, releasing its admit slot and pooled connection, instead
// of blocking until the driver's own read timeout fires. Only the default
// is installed: reference Loki reads no `?timeout=` on its metadata routes.
// The caller MUST defer cancel.
func (h *Handler) metadataContext(r *http.Request) (context.Context, context.CancelFunc) {
	return reqctx.WithQueryBudget(r.Context(), h.QueryTimeout)
}

func (h *Handler) applyQueryTimeout(w http.ResponseWriter, r *http.Request) (context.Context, context.CancelFunc, bool) {
	ctx, cancel, err := reqctx.ApplyQueryTimeout(r, h.QueryTimeout)
	if err != nil {
		writeError(w, http.StatusBadRequest, ErrBadData, err)
		return r.Context(), func() {}, false
	}
	return ctx, cancel, true
}

func classifyEngineErr(err error) error {
	if err == nil {
		return nil
	}
	if ae := classifySentinelErr(err); ae != nil {
		return ae
	}
	msg := err.Error()
	switch {
	case strings.HasPrefix(msg, "engine: execute:"):
		return &apiError{Kind: ErrInternal, Err: err, Status: http.StatusBadGateway}
	case strings.HasPrefix(msg, "engine: emit:"):
		return &apiError{Kind: ErrInternal, Err: err, Status: http.StatusInternalServerError}
	default:
		return &apiError{Kind: ErrInternal, Err: err, Status: http.StatusInternalServerError}
	}
}

// classifySentinelErr maps every classified sentinel — the errors a
// ClickHouse round trip can surface that are NOT a backend fault — onto the
// Loki error vocabulary, and returns nil for anything else. It is the ONE
// list both classifyEngineErr (the query path) and classifyMetadataErr (the
// metadata drains) read, so a sentinel answers the same status, errorType
// and telemetry reason on every endpoint of the head; only the
// unclassified remainder differs between the two (an engine-stage 500/502
// split versus the metadata drains' plain transport-fault 502). An error
// that already IS an *apiError passes through unchanged.
func classifySentinelErr(err error) *apiError {
	// Circuit-breaker fast-fail short-circuit: when the chclient
	// breaker is OPEN, surface 503 + Retry-After directly, sized from the
	// tripped breaker's own recovery interval. See internal/api/prom for
	// the rationale.
	if errors.Is(err, chclient.ErrCircuitOpen) {
		return &apiError{
			Kind:              ErrUnavailable,
			Err:               err,
			Status:            http.StatusServiceUnavailable,
			RetryAfterSeconds: chclient.RetryAfterSeconds(err),
		}
	}
	// Sample-budget exceedance: the per-query CERBERUS_QUERY_MAX_SAMPLES
	// cap aborted the result-set drain inside chclient. Surface it the
	// way upstream Loki reports query-limit violations — HTTP 400 with a
	// "maximum ... reached for a single query" message — NOT a 5xx: the
	// query is over-broad, ClickHouse is healthy (the breaker never sees
	// drain errors, see chclient.QueryCursor).
	var tooMany *chclient.TooManySamplesError
	if errors.As(err, &tooMany) {
		return &apiError{
			Kind: ErrBadData,
			Err: fmt.Errorf(
				"maximum number of samples (%d) reached for a single query; consider reducing the query range or resolution",
				tooMany.Limit,
			),
			Status: http.StatusBadRequest,
			// The 400 is upstream Loki's limit-violation shape, which it
			// shares with a malformed query. Say which this was; see
			// httperr.TelemetryReason.
			Reason: telemetry.ReasonResourceExhausted,
		}
	}
	// Line-peek byte budget: a /detected_fields or /patterns drain buffered
	// more raw log bytes than maxLogPeekBytes (a handful of pathologically
	// large lines that slipped under the row-count budget). Same Loki-style
	// limit rejection as the sample budget — HTTP 400, the query asked for
	// more than cerberus will buffer; ClickHouse is healthy.
	var bytesLimit *chclient.LogPeekBytesError
	if errors.As(err, &bytesLimit) {
		return &apiError{
			Kind: ErrBadData,
			Err: fmt.Errorf(
				"maximum number of bytes (%d) reached for a single query; consider reducing the query range or line_limit",
				bytesLimit.Limit,
			),
			Status: http.StatusBadRequest,
			// The 400 is upstream Loki's limit-violation shape, which it
			// shares with a malformed query. Say which this was; see
			// httperr.TelemetryReason.
			Reason: telemetry.ReasonResourceExhausted,
		}
	}
	// ClickHouse memory-limit abort (code 241, MEMORY_LIMIT_EXCEEDED):
	// the server-side sibling of the sample budget above — the
	// per-query `max_memory_usage` cap (CERBERUS_CH_QUERY_MAX_MEMORY)
	// or a CH server-side limit rejected the query. Same Loki-style
	// limit rejection: HTTP 400 bad_data with a "maximum ... reached
	// for a single query" message — NOT a 5xx, ClickHouse is healthy
	// when it enforces a cap (the chclient breaker treats code 241 as
	// a success for the same reason).
	var memLimit *chclient.MemoryLimitError
	if errors.As(err, &memLimit) {
		msg := "maximum memory usage reached for a single query; consider reducing the query range or resolution"
		if memLimit.Limit > 0 {
			msg = fmt.Sprintf(
				"maximum memory usage (%d bytes) reached for a single query; consider reducing the query range or resolution",
				memLimit.Limit,
			)
		}
		return &apiError{
			Kind:   ErrBadData,
			Err:    errors.New(msg),
			Status: http.StatusBadRequest,
			// The 400 is upstream Loki's limit-violation shape, which it
			// shares with a malformed query. Say which this was; see
			// httperr.TelemetryReason.
			Reason: telemetry.ReasonResourceExhausted,
		}
	}
	// A refusal the shared classifier recognises (httperr.ClassifyRefusal,
	// the list every head reads):
	//
	//   - a ClickHouse read limit (codes 158 and 307, an operator-set
	//     max_rows_to_read / max_bytes_to_read) answers 422
	//     errorType=execution with the text every head uses — the
	//     query asked for more than the deployment allows, and
	//     ClickHouse is healthy;
	//   - the vector join's uniqueness guards answer HTTP 500, the
	//     status reference Loki's evaluator gives a vector-vector
	//     operation whose matching labels are not unique on one side,
	//     whose one-to-one left operand matches one right series
	//     twice, or whose group_left / group_right "many" operand
	//     produces one result label set twice, each with the
	//     reference's own text;
	//   - a quota of the ClickHouse user (code 201) answers 429
	//     errorType=unavailable with Retry-After at the quota interval's
	//     end — reference Loki answers its own per-tenant limits that
	//     reset over time with 429 — naming the resource that fired and
	//     never the ClickHouse user.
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
		case httperr.RefusalManyToManyMatch:
			return &apiError{
				Kind:   ErrInternal,
				Err:    errors.New(manyToManyMatchMessage(r.Side)),
				Status: http.StatusInternalServerError,
			}
		case httperr.RefusalMultipleMatches:
			return &apiError{
				Kind:   ErrInternal,
				Err:    errors.New(chplan.MultipleMatchesMessage),
				Status: http.StatusInternalServerError,
			}
		case httperr.RefusalGroupingLabels:
			return &apiError{
				Kind:   ErrInternal,
				Err:    errors.New(chplan.GroupingLabelsMessage),
				Status: http.StatusInternalServerError,
			}
		}
	}
	// Wall-clock timeout: the data-plane query hit its max_execution_time
	// cap (TIMEOUT_EXCEEDED → *QueryTimeoutError) or the handler's
	// context deadline fired. Upstream Loki surfaces a query-timeout as
	// HTTP 503 errorType=timeout (queryrange's "context deadline
	// exceeded" path), NOT a 5xx fault — the query ran exactly as long as
	// it was allowed to; ClickHouse is healthy (the chclient breaker
	// treats code 159 as a success for the same reason). A plain
	// context.Canceled (client gone) is deliberately not caught here —
	// it falls to the cancellation branch immediately below.
	if errors.Is(err, chclient.ErrQueryTimeout) || errors.Is(err, context.DeadlineExceeded) {
		msg := "query timed out"
		var qt *chclient.QueryTimeoutError
		if errors.As(err, &qt) && qt.Timeout > 0 {
			msg = fmt.Sprintf("query timed out after %s", qt.Timeout)
		}
		return &apiError{
			Kind:   ErrTimeout,
			Err:    errors.New(msg),
			Status: http.StatusServiceUnavailable,
			// The 503 is upstream Loki's, and it collides with a real
			// backend outage. Say which this was; see
			// httperr.TelemetryReason.
			Reason: telemetry.ReasonTimeout,
		}
	}
	// ClickHouse Distributed-query partial-shard-failure / stale-replica
	// rejection (cerberus issue #3078) — the class and its client-facing
	// text are shared across every head by httperr.IsDistributedShardErr.
	// HTTP 503 errorType=unavailable, the same class as a tripped circuit
	// breaker: ClickHouse itself is healthy, one data shard behind the
	// Distributed table is not.
	if httperr.IsDistributedShardErr(err) {
		return &apiError{
			Kind:   ErrUnavailable,
			Err:    errors.New(httperr.DistributedShardUnavailableMessage(err)),
			Status: http.StatusServiceUnavailable,
		}
	}
	// A ClickHouse node too old for a setting or function cerberus sent
	// (chclient.GateSettingUnsupportedError, chclient.UnknownNameError): a
	// server-side failure like any other ClickHouse rejection, 502
	// errorType=internal, but with the name and what to do about it stated
	// instead of the redacted exception.
	if errors.Is(err, chclient.ErrNodeTooOld) {
		return &apiError{Kind: ErrInternal, Err: err, Status: http.StatusBadGateway}
	}
	// Caller-initiated cancellation: the client closed the connection (a
	// browser tab shutting on a slow panel, an aborted fetch, a dashboard
	// refresh superseding its own in-flight request), so net/http cancels
	// the request context and the in-flight query unwinds with
	// context.Canceled. HTTP 503 errorType=canceled, mirroring the Prom
	// head and upstream Loki's own envelope. The status really is in the 5xx
	// band and stays there for wire parity; what stops these inflating the
	// server-fault signal is the telemetry REASON, recorded as "canceled"
	// rather than backend_unavailable (cerberus issue #3197). Nothing failed
	// — the caller simply stopped waiting.
	//
	// Reason is carried on the error for the same reason the Prom head carries
	// it: the errors.New below restates the failure in upstream Loki's wording
	// and destroys the context.Canceled sentinel, so httperr.TelemetryReason
	// could not recover it from the error alone.
	if errors.Is(err, context.Canceled) {
		return &apiError{
			Kind:   ErrCanceled,
			Err:    errors.New("query was canceled"),
			Status: http.StatusServiceUnavailable,
			Reason: telemetry.ReasonCanceled,
		}
	}
	var apiErr *apiError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	return nil
}

// manyToManyMatchMessage is reference Loki's error for a vector-vector
// operation whose "one" operand, side, holds two series of one matching key
// (vectorBinop in its pkg/logql/evaluator.go).
func manyToManyMatchMessage(side httperr.MatchSide) string {
	name := "right"
	if side == httperr.MatchSideLeft {
		name = "left"
	}
	return "found duplicate series on the " + name + " hand-side;" + chplan.ManyToManyMatchMessage
}

// classifyMetadataErr maps an error from a metadata drain (labels / series /
// label-values / detected-labels / index-volume / patterns) onto the Loki
// error vocabulary. Every classified sentinel — a resource-limit rejection
// (the per-query sample budget, enforced on the metadata drains too, see
// chclient.drainBudgetExceeded; the line-peek byte budget,
// chclient.maxLogPeekBytes; the CH memory cap), a wall-clock timeout, a
// caller cancellation, an open breaker, a Distributed shard outage —
// answers exactly what the query path answers for it (classifySentinelErr):
// a Grafana label-browser cancel is a 503 errorType=canceled here as it is
// on /query_range, never a 502 that reads as a backend fault. The metadata
// endpoints don't run through the engine stage-prefixed path, so an
// UNCLASSIFIED ClickHouse failure is the upstream transport fault the
// `engine: execute:` marker would have named: 502, not the 500 an
// engine-routed handler defaults to.
func classifyMetadataErr(err error) error {
	if ae := classifySentinelErr(err); ae != nil {
		return ae
	}
	return &apiError{Kind: ErrInternal, Err: err, Status: http.StatusBadGateway}
}

// buildInstantData turns the sample stream into a Loki instant-query
// data body. Metric queries produce a vector; log queries produce
// streams. The limit + direction control how many log entries to
// surface and in what order (Loki applies `limit` to the TOTAL entry
// count across all streams, not per-stream).
func buildInstantData(expr syntax.Expr, samples []chclient.Sample, ts time.Time, _ schema.Logs, limit int, dir logDirection, categorize bool) (*QueryData, error) {
	if logql.IsMetricQuery(expr) {
		if err := pipelineErrorFor(samples); err != nil {
			return nil, err
		}
		return &QueryData{
			ResultType: "vector",
			Result:     toVector(samples, ts),
		}, nil
	}
	tx, err := postProcessExtract(expr)
	if err != nil {
		return nil, &apiError{Kind: ErrBadData, Err: err, Status: http.StatusBadRequest}
	}
	// Transform (including any post-`| unpack` label-filter drop — see
	// newLabelFilterStep) BEFORE clamping to limit: Loki's contract is
	// "filter, then limit", and clamping first would apply `limit` to
	// the wrong (pre-filter) candidate set — see [applyLineTransform].
	// The structured-metadata fold runs BEFORE the transform so the
	// pipeline's label stages see the same label set upstream's
	// LabelsBuilder does — see [foldStructuredMetadata].
	rows := applyLineTransform(chclient.DecodeLogRows(samples), tx, categorize)
	rows = clampLogRows(rows, limit, dir)
	streams := toStreams(rows, categorize)
	return &QueryData{
		ResultType:    "streams",
		EncodingFlags: encodingFlagsFor(categorize, streams),
		Result:        streams,
	}, nil
}

// buildRangeData turns the sample stream into a Loki range-query data
// body. Metric queries produce a matrix (per-step latest value per
// series). Log queries produce streams; limit + direction follow the
// same `total entries across all streams` rule as [buildInstantData].
func buildRangeData(expr syntax.Expr, samples []chclient.Sample, start, end time.Time, step time.Duration, _ schema.Logs, limit int, dir logDirection, categorize bool) (*QueryData, error) {
	if logql.IsMetricQuery(expr) {
		if err := pipelineErrorFor(samples); err != nil {
			return nil, err
		}
		return &QueryData{
			ResultType: "matrix",
			Result:     toMatrixStepGrid(samples, start, end, step),
		}, nil
	}
	tx, err := postProcessExtract(expr)
	if err != nil {
		return nil, &apiError{Kind: ErrBadData, Err: err, Status: http.StatusBadRequest}
	}
	// See buildInstantData: fold metadata, then transform (and drop),
	// then clamp.
	rows := applyLineTransform(chclient.DecodeLogRows(samples), tx, categorize)
	rows = clampLogRows(rows, limit, dir)
	streams := toStreams(rows, categorize)
	return &QueryData{
		ResultType:    "streams",
		EncodingFlags: encodingFlagsFor(categorize, streams),
		Result:        streams,
	}, nil
}

// wantsCategorizedLabels reports whether the request asked for the
// categorized-labels response encoding via the
// `X-Loki-Response-Encoding-Flags` header. Grafana's Loki datasource
// always sends `categorize-labels`; plain clients (the loki-compat
// harness, curl) omit it and get the default two-element value shape.
// The header is comma-separated; cerberus honours the single flag it
// supports.
func wantsCategorizedLabels(r *http.Request) bool {
	for _, raw := range r.Header.Values("X-Loki-Response-Encoding-Flags") {
		for flag := range strings.SplitSeq(raw, ",") {
			if strings.TrimSpace(flag) == encodingFlagCategorizeLabels {
				return true
			}
		}
	}
	return false
}

// encodingFlagsFor returns the `encodingFlags` array to advertise on a
// streams response. The decision is REQUEST-driven, not data-driven: it is
// `["categorize-labels"]` exactly when the client requested categorization
// (`categorize` true), independent of whether any value carries structured
// metadata. This MUST stay in lock-step with [StreamValue.MarshalJSON],
// which emits the three-element categorized tuple for every value when
// `Categorize` is set: the advertised flag and the per-value arity are two
// halves of one contract. Grafana's parser switches on the flag alone
// (`readResult`: `slices.Contains(encodingFlags, "categorize-labels")`),
// then `readCategorizedStream` reads a mandatory third element from EVERY
// value — so advertising the flag while emitting a two-element value (the
// old "metadata-free → no flag" gate) is precisely the mismatch that 400'd
// `[explore:loki] POST /api/ds/query`. Returning nil leaves the field
// absent (omitempty), keeping a non-categorize client on the plain
// `readStream` branch with byte-identical two-element values.
func encodingFlagsFor(categorize bool, _ []Stream) []string {
	if !categorize {
		return nil
	}
	return []string{encodingFlagCategorizeLabels}
}

// logDirection is the wire-format direction parameter — "backward"
// (most-recent-first, the default) or "forward". Used to order log
// entries when applying the `limit` clamp so the surfaced subset
// matches reference Loki's truncation rule (latest N for backward,
// earliest N for forward). Metric queries ignore this field; their
// matrix / vector emitters carry their own per-anchor ordering.
type logDirection int

const (
	// directionBackward returns the most-recent N entries — Loki's
	// default and the only direction the upstream bench harness exercises
	// for log queries (forward log queries are unsupported by Loki's
	// v2 engine, as the upstream LogQL corpus's fast/basic-selectors.yaml
	// records).
	directionBackward logDirection = iota
	directionForward
)

// Loki's documented limit defaults. The default + ceiling mirror the
// upstream `pkg/loghttp/params.go::defaultQueryLimit` /
// `maxQueryLimit` constants — a request with no `limit` parameter
// returns up to 100 entries; values above 5000 are clamped to 5000
// rather than rejected so a misbehaving client doesn't trigger
// runaway memory growth.
const (
	defaultLogQueryLimit = 100
	maxLogQueryLimit     = 5000
)

// msToSeconds converts a millisecond epoch to the fractional-second
// timestamp Loki's vector/matrix wire format reports.
const msToSeconds = 1e3

// parseLogLimit reads the URL's `limit` query parameter, clamping at
// [maxLogQueryLimit] and defaulting to [defaultLogQueryLimit] when
// absent. Non-positive or non-numeric values fail with a 400-mapped
// error so a Grafana / loki-bench client that passes garbage sees
// the same diagnostic shape upstream Loki emits.
func parseLogLimit(raw string) (int, error) {
	if raw == "" {
		return defaultLogQueryLimit, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, errors.New("'limit' must be a positive integer")
	}
	if n > maxLogQueryLimit {
		n = maxLogQueryLimit
	}
	return n, nil
}

// parseLogDirection maps the URL's `direction` query parameter onto
// the [logDirection] enum. Unknown / empty values fall back to
// backward (the Loki documented default — the loki-bench harness
// also sends explicit "backward" for every log case).
func parseLogDirection(raw string) logDirection {
	if strings.EqualFold(raw, "forward") {
		return directionForward
	}
	return directionBackward
}

// clampLogRows sorts log rows by timestamp (direction-aware) and
// truncates to limit. Loki's wire contract applies `limit` to the
// TOTAL entry count across all streams — not per-stream — so we sort
// the flat row slice first and let [toStreamsWithTransform] group
// the surviving subset into Streams by labelset. Without this clamp,
// a query whose underlying SQL returns more rows than limit would
// over-surface the response: reference Loki would return e.g. 1000
// streams (one per unique post-parser labelset for the latest 1000
// entries) where cerberus returned every matching row as its own
// stream (the loki-compat `regression/drilldown-patterns.yaml#Basic
// drilldown with json and logfmt parsing` case surfaced as `streams
// length: expected=1000 actual=1440`).
//
// Rows come back from the engine in CH's natural ORDER BY-free
// order; sorting here is authoritative for the wire-format response
// since the chsql emitter for log Scans doesn't currently project an
// ORDER BY clause. Sorting before truncation keeps the chosen subset
// stable across CH execution-plan changes.
//
// limit <= 0 is treated as "no clamp" so test callers that don't
// care about the cap can pass 0; the production handler always
// passes a positive value out of [parseLogLimit].
func clampLogRows(rows []chclient.LogRow, limit int, dir logDirection) []chclient.LogRow {
	if len(rows) == 0 {
		return rows
	}
	if dir == directionBackward {
		sort.SliceStable(rows, func(i, j int) bool {
			return rows[i].Timestamp.After(rows[j].Timestamp)
		})
	} else {
		sort.SliceStable(rows, func(i, j int) bool {
			return rows[i].Timestamp.Before(rows[j].Timestamp)
		})
	}
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows
}

// toVector groups samples by label set, picks the latest per series.
func toVector(samples []chclient.Sample, ts time.Time) []VectorSample {
	type latest struct {
		labels map[string]string
		ts     time.Time
		value  float64
	}
	bySeries := map[string]latest{}
	for _, s := range samples {
		key := format.CanonicalKey(s.Labels)
		cur, ok := bySeries[key]
		if !ok || s.Timestamp.After(cur.ts) {
			bySeries[key] = latest{labels: s.Labels, ts: s.Timestamp, value: s.Value}
		}
	}
	out := make([]VectorSample, 0, len(bySeries))
	stamp := float64(ts.UnixMilli()) / msToSeconds
	for _, l := range bySeries {
		out = append(out, VectorSample{
			Metric: format.NormalizeLabelMap(dropEmptyLabelValues(l.labels)),
			Value:  [2]any{stamp, strconv.FormatFloat(l.value, 'f', -1, 64)},
		})
	}
	return out
}

// dropEmptyLabelValues returns a copy of `in` with every empty-valued
// entry removed — the metric/vector-result twin of [normalizeMetadata]'s
// same rule for per-line structured metadata. A `by (<generic structured
// metadata key>)` grouping resolves an ABSENT key to the empty string
// (see structuredOrStreamLookup in internal/logql), which is the correct
// internal group-key value (it collapses every "key not present" row
// into one group), but reference Loki's LabelsBuilder never MATERIALISES
// an empty-value label into a series' output label set — a group with no
// value for that key comes back with the key entirely absent, not
// present with value "". Without this the `metric` field for that group
// diverges from reference Loki byte-for-byte even though the grouping
// itself (series count / membership) already agrees — see issue #1498,
// which found generic structured metadata had zero differential
// coverage and surfaced this on arrival.
//
// Scoped to the metric-result callers (toVector / toMatrixStepGrid):
// stream (log-query) labels come from ResourceAttributes, which the
// OTel-CH schema never populates with a genuinely empty value, so
// toStreams' `format.NormalizeLabelMap(a.labels)` is left alone rather
// than widening this rule to a path it was never observed to affect.
func dropEmptyLabelValues(in map[string]string) map[string]string {
	if len(in) == 0 {
		return in
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		if v == "" {
			continue
		}
		out[k] = v
	}
	return out
}

// toMatrixStepGrid pivots the per-anchor sample stream into Loki's
// "matrix" wire shape: one MatrixSample per distinct series, each
// carrying one (timestamp, value) point per row the SQL returned for
// that series. The matrix-shape RangeWindow emitter (see
// internal/chsql/range_window.go::emitWindowedArrayMatrix) already
// fans the per-step grid out as one row per (series, anchor) and
// drops empty-window anchors via `WHERE length(window_vals) >= N`;
// the pivot is a trivial row → sample copy keyed by canonical series
// key, with NO step-grid iteration or carry-forward.
//
// Mirrors api/prom's matrixFromCursor (post Pool-AK rework): the
// previous last-value-forward implementation with a 5-minute lookback
// over-counted anchors at the request boundary. With sparse
// `by (level)` series — where the inner SQL legitimately drops empty
// 5m windows — the LVF would back-fill the dropped anchors with the
// previous sample's value, inflating the per-series point count
// (~1345 emitted vs ~1071 expected against reference Loki on the
// loki-compat 24h/1m/5m matrix queries).
//
// Rows whose Timestamp falls outside `[start, end]` are clipped so a
// drifted server-side anchor (e.g. instant fallback to now64(9))
// never lands a stray point past the request window.
//
// The `step` argument is preserved for signature symmetry with the
// pre-PR call shape but is unused: the per-row anchor timestamp is
// authoritative.
func toMatrixStepGrid(samples []chclient.Sample, start, end time.Time, _ time.Duration) []MatrixSample {
	type seriesState struct {
		labels map[string]string
		rows   []chclient.Sample
	}
	bySeries := map[string]*seriesState{}
	for _, s := range samples {
		key := format.CanonicalKey(s.Labels)
		st, ok := bySeries[key]
		if !ok {
			st = &seriesState{labels: s.Labels}
			bySeries[key] = st
		}
		st.rows = append(st.rows, s)
	}
	for _, st := range bySeries {
		sort.Slice(st.rows, func(i, j int) bool { return st.rows[i].Timestamp.Before(st.rows[j].Timestamp) })
	}

	out := make([]MatrixSample, 0, len(bySeries))
	for _, st := range bySeries {
		ms := MatrixSample{Metric: format.NormalizeLabelMap(dropEmptyLabelValues(st.labels))}
		for _, r := range st.rows {
			if r.Timestamp.Before(start) || r.Timestamp.After(end) {
				continue
			}
			stamp := float64(r.Timestamp.UnixMilli()) / msToSeconds
			ms.Values = append(ms.Values, [2]any{stamp, strconv.FormatFloat(r.Value, 'f', -1, 64)})
		}
		if len(ms.Values) > 0 {
			out = append(out, ms)
		}
	}
	return out
}

// applyLineTransform folds structured metadata into the labels of a
// response without `categorize-labels` ([foldStructuredMetadata]), then
// runs tx over every row, keeping only the ones tx keeps (a
// *syntax.LabelFilterExpr step — see newLabelFilterStep — can drop a row
// once its label filter no longer matches the labels newPatternStep just
// computed). Returns a NEW slice with each surviving row's
// Line/Labels/Metadata replaced by tx's output ([transformLogRow]); nil tx
// returns the folded rows unchanged.
//
// MUST run before [clampLogRows]: Loki's contract for `limit` is
// "filter, then limit, then take the first N" — clamping first would
// apply the request's limit to the wrong (pre-filter) candidate set,
// silently truncating below the caller's requested count once a
// downstream filter drops any candidate rows (see buildInstantData /
// buildRangeData).
func applyLineTransform(rows []chclient.LogRow, tx lineTransform, categorize bool) []chclient.LogRow {
	rows = foldStructuredMetadata(rows, categorize)
	if tx == nil {
		return rows
	}
	out := make([]chclient.LogRow, 0, len(rows))
	for _, row := range rows {
		if transformLogRow(&row, tx, categorize) {
			out = append(out, row)
		}
	}
	return out
}

// transformLogRow runs tx over one row and reports whether tx keeps it.
//
// In a `categorize-labels` response the synthesized detected_level is the
// entry's structured metadata, as reference Loki's distributor stores it.
// Loki's pipeline seeds its LabelsBuilder with an entry's structured
// metadata, so the stages read detected_level like any label: here it is
// added to the labels tx sees, and afterwards returns to the metadata,
// unless a stage dropped it (it leaves the metadata) or wrote another
// value (the written value is a stage-created label and stays with the
// labels, where every stage-created label lands). When the row's labels
// already carry a detected_level of their own, an indexed or a
// parser-extracted one, the two values stay where they are.
//
// LogRow.Labels is interned per series and Metadata may be shared, so
// neither is written in place.
func transformLogRow(row *chclient.LogRow, tx lineTransform, categorize bool) bool {
	level := row.Metadata[logql.DetectedLevelLabel]
	_, labelled := row.Labels[logql.DetectedLevelLabel]
	split := categorize && level != "" && !labelled
	if split {
		row.Labels = copyLabelMap(row.Labels)
		row.Labels[logql.DetectedLevelLabel] = level
	}
	var keep bool
	row.Line, row.Labels, keep = tx(row.Line, row.Timestamp.UnixNano(), row.Labels)
	if !keep || !split {
		return keep
	}
	if updated, ok := row.Labels[logql.DetectedLevelLabel]; ok && updated == level {
		delete(row.Labels, logql.DetectedLevelLabel)
		return true
	}
	row.Metadata = maps.Clone(row.Metadata)
	delete(row.Metadata, logql.DetectedLevelLabel)
	return true
}

// toStreams pivots ALREADY-transformed log rows into Loki's "streams"
// result shape. Each distinct label set becomes one Stream; values
// are sorted by ts ascending. Callers that need a per-row transform
// (line_format / decolorize / label_format / unpack / pattern / a
// post-unpack label filter) run [applyLineTransform] first — see
// buildInstantData / buildRangeData for the limit-safe ordering, and
// [toStreamsWithTransform] for the tail-websocket path that doesn't
// need that ordering (its row cap is a SQL LIMIT, applied before any
// row reaches here).
func toStreams(rows []chclient.LogRow, categorize bool) []Stream {
	type acc struct {
		labels map[string]string
		values []StreamValue
	}
	bySeries := map[string]*acc{}
	for _, s := range rows {
		key := format.CanonicalKey(s.Labels)
		a, ok := bySeries[key]
		if !ok {
			a = &acc{labels: s.Labels}
			bySeries[key] = a
		}
		a.values = append(a.values, StreamValue{
			Timestamp: strconv.FormatInt(s.Timestamp.UnixNano(), 10),
			Line:      s.Line,
			// Per-line structured metadata (the OTel-CH LogAttributes map).
			// When the client requested `categorize-labels` it rides as the
			// categorized `{"structuredMetadata": {...}}` third tuple element
			// (see [StreamValue.MarshalJSON]); an empty map still rides as
			// `{}` so the categorized tuple stays three-element. Without the
			// flag the value marshals to the two-element shape reference Loki
			// returns. Keys are normalised to the Loki/Prom grammar so the
			// Drilldown app renders them as well-formed columns; empty-valued
			// keys are dropped so a blank column never surfaces.
			Metadata:   normalizeMetadata(s.Metadata),
			Categorize: categorize,
		})
	}
	out := make([]Stream, 0, len(bySeries))
	for _, a := range bySeries {
		sort.Slice(a.values, func(i, j int) bool { return a.values[i].Timestamp < a.values[j].Timestamp })
		// NormalizeLabelMap rewrites every OTel-dotted key to Loki's
		// (and Prom's) `[a-zA-Z_][a-zA-Z0-9_]*` grammar; the
		// already-underscored sibling wins on collisions. The
		// WHERE-clause matching path stays bound to raw ResourceAttributes
		// at the SQL layer so dotted-form selectors (`{service.name="x"}`)
		// keep matching.
		out = append(out, Stream{Stream: format.NormalizeLabelMap(a.labels), Values: a.values})
	}
	return out
}

// toStreamsWithTransform applies tx (if any) then groups — used by the
// /tail websocket (see tail.go's runTailLoop), whose row cap is a SQL
// LIMIT applied to the query itself (buildTailSQL) rather than a
// post-fetch clamp, so there's no separate clamp step to reorder
// against the way buildInstantData / buildRangeData need.
func toStreamsWithTransform(rows []chclient.LogRow, tx lineTransform, categorize bool) []Stream {
	return toStreams(applyLineTransform(rows, tx, categorize), categorize)
}

// foldStructuredMetadata merges each row's per-line structured metadata
// into its stream-identity labels, for clients that did NOT request the
// `categorize-labels` response encoding.
//
// Structured metadata is an ordinary member of a record's label set in
// reference Loki: the ingester stores it alongside the stream labels and
// the querier's `LabelsBuilder` seeds the pipeline with both, so a
// `| drop` / `| keep` / `| label_format` stage projects a metadata key
// exactly like an indexed one, and the entry's rendered label string —
// the value the querier groups `logproto.Stream`s by — carries it. Two
// lines of the same stream that differ only in a metadata value are two
// streams. Cerberus reached the same shape for exactly ONE key,
// `detected_level`, by splicing it into the identity map in SQL
// (`withDetectedLevel`); every other metadata key stayed in the
// per-line `Metadata` side channel and never widened stream identity,
// so a query over a high-cardinality key returned one stream per
// severity where reference returns one per distinct value (issue
// #1684).
//
// `categorize-labels` is precisely the flag that turns that off:
// upstream's `CategorizeLabelsIterator` splits structured metadata back
// OUT of the entry's labels into the third tuple element and keys the
// stream on the indexed labels alone. Grafana always sends the flag;
// the loki-compat harness does not — so the fold is gated on it and the
// categorized response keeps the narrow, un-widened identity.
//
// The merge runs before [applyLineTransform] so the pipeline's label
// stages see the folded set, and an INDEXED label always wins a key
// collision — the SQL layer has already resolved `detected_level` to
// its normalised form there, and re-folding the raw `LogAttributes`
// entry over it would undo the normalisation. `LogRow.Labels` is
// interned per series by the cursor and read-only, so a row that gains
// a key gets a fresh map.
func foldStructuredMetadata(rows []chclient.LogRow, categorize bool) []chclient.LogRow {
	if categorize {
		return rows
	}
	for i := range rows {
		r := &rows[i]
		md := normalizeMetadata(r.Metadata)
		if !addsLabel(r.Labels, md) {
			continue
		}
		merged := make(map[string]string, len(r.Labels)+len(md))
		maps.Copy(merged, md)
		maps.Copy(merged, r.Labels)
		r.Labels = merged
	}
	return rows
}

// addsLabel reports whether `md` carries a key `labels` does not, i.e.
// whether folding the two would actually change the label set.
func addsLabel(labels, md map[string]string) bool {
	for k := range md {
		if _, ok := labels[k]; !ok {
			return true
		}
	}
	return false
}

// normalizeMetadata rewrites a per-line structured-metadata map through
// the Loki/Prom label grammar (via [format.NormalizeLabelMap]) and drops
// any entry whose value is empty. The empty-drop mirrors reference Loki,
// which only attaches structured-metadata keys that carry a value, and
// is a defence-in-depth backstop to the SQL-side mapFilter — so a blank
// `_method`-style column can never surface regardless of which path
// populated the map. A nil / all-empty input returns nil so
// [StreamValue.MarshalJSON] falls back to the two-element tuple.
func normalizeMetadata(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	nonEmpty := make(map[string]string, len(in))
	for k, v := range in {
		if v != "" {
			nonEmpty[k] = v
		}
	}
	return format.NormalizeLabelMap(nonEmpty)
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
	// *apiError — many Loki sub-handlers do (`&apiError{Status: 502,
	// Err: chclient.QueryX...Err}`), and the inner ErrCircuitOpen
	// would otherwise be masked by the outer wrap. We sniff via
	// errors.Is so both shapes (bare and wrapped) get the 503 +
	// Retry-After treatment.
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
	writeError(w, http.StatusInternalServerError, ErrInternal, err)
}

// writeJSON wraps [httperr.WriteJSON] so package-local callsites stay
// unqualified. The shared helper handles Content-Type + status + body
// encoding identically across all three handlers.
func writeJSON(w http.ResponseWriter, status int, body any) {
	httperr.WriteJSON(w, status, body)
}

// panicEnvelope is the [telemetry.PanicRenderer] for the Loki head: when
// QueryMiddleware recovers a handler panic before any response was
// committed, it renders the canonical Loki 500 envelope so Grafana sees
// `{status:"error", errorType:"internal"}` instead of a dropped
// connection. The recovered value + stack are logged by the middleware
// via the OTLP slog bridge; this only shapes the wire response.
func panicEnvelope(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusInternalServerError, ErrInternal,
		errors.New("internal server error"))
}

// writeError emits the Loki JSON envelope `{status, errorType, error}`.
// Loki and Prom share the same wire format here; the envelope is still
// shaped per-handler so each package owns its own `Response` type.
func writeError(w http.ResponseWriter, status int, kind string, err error) {
	httperr.WriteJSON(w, status, Response{
		Status:    "error",
		ErrorType: kind,
		Error:     chclient.SafeMessage(err),
	})
}
