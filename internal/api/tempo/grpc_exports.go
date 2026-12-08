package tempo

import (
	"context"
	"fmt"
	"time"

	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/telemetry"
	traceql_lower "github.com/tsouza/cerberus/internal/traceql"
	traceql "github.com/tsouza/cerberus/internal/traceql/ast"
)

// This file exports a narrow, deliberately-small surface of the Tempo
// HTTP-handler internals the sibling `internal/api/tempo/grpc` package
// needs to answer the StreamingQuerier RPCs without duplicating the
// parse + lower + emit + execute + post-process pipelines the HTTP
// handler already encodes. Two surfaces live here:
//
//  - **Tag RPC helpers** — SearchTags / SearchTagsV2 / SearchTagValues /
//    SearchTagValuesV2 wrappers around the unexported scope-resolve +
//    DISTINCT-attribute-key lookup the HTTP handler performs.
//  - **Metrics RPC helpers** — ExecMetricsRange / ExecMetricsInstant
//    drive the full MetricsQueryRange / MetricsQueryInstant pipeline
//    end-to-end and return the post-quantile-collapse,
//    post-exemplar-attach series the HTTP handler returns. (Zero-fill
//    of empty matrix anchors lives in the SQL emitter — see
//    internal/chsql/range_window.go.)
//
// Keeping every export in a single file means each gRPC RPC file
// (search, tags, metrics) reaches the handler through this one seam
// rather than fanning into handler.go. The helpers each return the
// complete, post-processed result the HTTP handler would have written,
// which is what lets every RPC answer in a single frame.

// TagScope is the canonical scope keyword the V2 endpoint partitions
// results on; aliased here so the grpc handler doesn't need to import
// the package-private constants.
const (
	TagScopeNone      = tagScopeNone
	TagScopeResource  = tagScopeResource
	TagScopeSpan      = tagScopeSpan
	TagScopeIntrinsic = tagScopeIntrinsic
)

// IntrinsicTags returns a defensive copy of the static intrinsic-tag
// inventory the V2 endpoint emits in the `intrinsic` scope bucket.
// Mirrors upstream Tempo's `pkg/search.GetVirtualIntrinsicValues()`
// — see the in-package documentation on `intrinsicTags`.
func IntrinsicTags() []string {
	return append([]string(nil), intrinsicTags...)
}

// ParseTagScope normalises the SearchTagsRequest.Scope proto field
// against the upstream Tempo vocabulary. Empty and "none" collapse to
// TagScopeNone (every scope). Returns an error suitable for
// codes.InvalidArgument on any unrecognised value.
func ParseTagScope(raw string) (string, error) {
	return parseTagScope(raw)
}

// CollectAttributeTagScopes runs the key lookup for every
// attribute-backed scope bucket the requested scope selects, and
// returns the non-empty ones. Exported so the gRPC tag services build
// their scope partition from the exact same buckets the HTTP V1 / V2
// envelopes do — the two surfaces cannot drift on which scopes exist.
//
// query is the caller's optional TraceQL narrowing filter — the `q`
// URL parameter on the HTTP routes, SearchTagsRequest.Query over gRPC.
// It narrows by the same condition groups the HTTP routes read
// (tagQueryFilter), so the two surfaces cannot drift on which spans a `q`
// selects either. Empty means no narrowing, and the lookups render exactly
// the SQL they did before `q` existed. A `q` that does not parse, or whose
// groups cannot be lowered to a span-row predicate, falls back to the
// unfiltered set, matching Tempo's autocomplete contract; one whose OR
// branches expand past traceql.MaxConditionGroups is a client error.
//
// route says which tag-name route is asking, and decides whether query
// is honoured at all: only V2 takes a narrowing query, so a V1 caller's
// query is discarded before it reaches the parser (TagsRoute in
// search_tags_filter.go carries the reasoning).
func (h *Handler) CollectAttributeTagScopes(
	ctx context.Context, scope string, route TagsRoute, query string, start, end time.Time,
) ([]TagScope, error) {
	filter, err := h.tagQueryFilter(ctx, route, query, start, end)
	if err != nil {
		return nil, err
	}
	return h.collectAttributeTagScopes(ctx, scope, filter, start, end, h.tracesStrategies(ctx))
}

// SortedUnique returns the de-duplicated, lexicographically sorted
// view of in (empty input → empty non-nil slice). Exported so the
// gRPC tag-list handlers can share the same final-shaping step the
// HTTP handler does.
func SortedUnique(in []string) []string {
	return sortedUnique(in)
}

// ResolvedTagName mirrors the unexported resolvedTagName layout. The
// grpc handler branches on IsIntrinsic + (IntrinsicCol /
// IntrinsicName) vs (Key, MapScope) to pick the right SQL.
type ResolvedTagName struct {
	IsIntrinsic   bool
	IntrinsicCol  string
	IntrinsicName string
	Key           string
	// MapScope encodes which attribute map(s) a dynamic-attribute
	// lookup should consult: any, resource, span, event, or link
	// (cerberus issue #2850 added the latter two). The constants live
	// as package-private values inside the tempo package; the grpc
	// handler treats them as opaque and just passes the struct back
	// into BuildTagValuesSQL.
	mapScope attrMapScope
	// tag is the attribute the name parses as, which a `q` condition
	// comparing it with a literal answers directly (tagNarrowingOf).
	tag *traceql.Attribute
}

// ResolveTagName parses the URL-path / RPC-field tag name as a
// TraceQL identifier and maps it onto the cerberus lookup pipeline.
// The returned error is non-nil only on a parser-rejected bare
// dotted form; callers that want V2-strict parsing reject when err
// != nil.
func (h *Handler) ResolveTagName(name string) (ResolvedTagName, error) {
	r, err := resolveTagName(name, h.Schema)
	return ResolvedTagName{
		IsIntrinsic:   r.IsIntrinsic,
		IntrinsicCol:  r.IntrinsicCol,
		IntrinsicName: r.IntrinsicName,
		Key:           r.Key,
		mapScope:      r.MapScope,
		tag:           requestedTag(name),
	}, err
}

// FetchTagValues runs the right CH lookup for a resolved tag — the
// intrinsic-column DISTINCT projection when r.IsIntrinsic, otherwise
// the dynamic-attribute arrayJoin form against the appropriate
// SpanAttributes / ResourceAttributes map(s). Returns the sorted,
// de-duplicated value list plus the Tempo V2 type label (see
// intrinsicType — "string" for dynamic attributes).
//
// query is the caller's optional TraceQL narrowing filter — the `q` URL
// parameter on the HTTP routes, SearchTagValuesRequest.Query over gRPC —
// and route says which tag-value route is asking, which is what decides
// whether the query is honoured at all. The narrowing is the same condition
// groups the tag-NAME routes read (tagNarrowingOf), on both transports,
// except that a group comparing the requested tag with a literal answers
// that literal instead of narrowing the lookup. An empty (or
// route-discarded) query yields a nil filter, and a nil filter appends no
// clause: the lookup renders exactly the SQL it did before `q` existed. A
// `q` that does not parse, or whose groups cannot be lowered to a span-row
// predicate, falls back to the unfiltered set, matching Tempo's
// autocomplete contract; one whose OR branches expand past
// traceql.MaxConditionGroups is a client error, and one whose groups count
// past it twice over for an unscoped tag is the internal error reference
// Tempo's querier answers (tagNarrowingOf).
func (h *Handler) FetchTagValues(
	ctx context.Context, r ResolvedTagName, route TagsRoute, query string, start, end time.Time,
) (values []string, valueType string, err error) {
	narrowing, err := h.tagNarrowingOf(ctx, route, query, r.tag, start, end)
	if err != nil {
		return nil, "", err
	}
	if narrowing.skipLookup {
		valueType = "string"
		if r.IsIntrinsic {
			valueType = intrinsicType(r.IntrinsicName)
		}
		return sortedUnique(narrowing.literals), valueType, nil
	}
	filter := narrowing.filter
	var (
		sqlStr        string
		args          []any
		physicalScans int
	)
	if r.IsIntrinsic {
		sqlStr, args, physicalScans = buildIntrinsicValuesSQL(h.Schema, r.IntrinsicCol, filter, start, end, h.tracesStrategies(ctx))
		valueType = intrinsicType(r.IntrinsicName)
	} else {
		sqlStr, args, physicalScans = buildAttributeValuesSQL(h.Schema, r.Key, r.mapScope, filter, start, end, h.tracesStrategies(ctx))
		valueType = "string"
	}
	// Engine bypass: stamp the data-shard fan-out weight from the emitted
	// statement's own scan count, exactly as the HTTP tag-values path does
	// (the auto-scope shape unions two arms over the same spans table).
	shape := tagValuesStatementShape(h.Schema, resolvedTagName{
		IsIntrinsic: r.IsIntrinsic, IntrinsicCol: r.IntrinsicCol, IntrinsicName: r.IntrinsicName, Key: r.Key, MapScope: r.mapScope,
	})
	raw, err := h.Client.QueryStrings(engine.WithStatementShape(chclient.WithDataShardFanoutMultiplier(ctx, physicalScans), shape), sqlStr, args...)
	if err != nil {
		return nil, "", err
	}
	values, err = h.withLiterals(ctx, narrowing, raw, true, start, end)
	if err != nil {
		return nil, "", err
	}
	return values, valueType, nil
}

// ExecMetricsRangeResult is the post-execution intermediate shape the
// gRPC MetricsQueryRange RPC translates into tempopb.TimeSeries. Each
// MetricsSeries already carries the post-quantile-collapse,
// post-exemplar-attach view of the data; the gRPC handler only
// re-shapes labels + samples into the proto envelope. (Matrix-shape
// zero-fill lives in the SQL emitter — see
// internal/chsql/range_window.go.)
type ExecMetricsRangeResult struct {
	// Series is the post-processed (quantile-collapse,
	// exemplars-attached) series list — same value the HTTP handler
	// passes to writeJSON.
	Series []MetricsSeries
}

// ExecMetricsRange runs the full metrics-pipeline evaluation that
// /api/metrics/query_range performs and returns the post-processed
// series list. Pipeline (mirrors handleMetricsQueryRange):
//
//  1. Align the window to the step grid (alignMetricsWindow) and reject
//     windows past the shared format.MaxResolutionPoints ceiling.
//  2. Parse the TraceQL metrics-pipeline expression — errors wrap
//     ErrParseStage so the gRPC layer maps to codes.InvalidArgument.
//  3. Lower to chplan — errors wrap ErrLowerStage (also
//     codes.InvalidArgument).
//  4. Unwrap the MetricsAggregate; reject non-metrics queries so the
//     gRPC layer surfaces InvalidArgument rather than a malformed plan.
//  5. Wrap with chplan.RangeWindow + sample projection so the inner
//     SQL emits the matrix-shape (group, anchor, value) tuples.
//  6. Run engine.QueryPlan — emit + execute against ClickHouse.
//  7. Post-process quantile buckets (no-op for non-quantile ops).
//  8. Pivot row stream → MetricsSeries (matrix-grid zero-fill happens
//     SQL-side via the chsql countIf / conditional-bucket emit).
//  9. Best-effort exemplar enrichment — failure here keeps the
//     series envelope but emits a Logger.Warn (same policy as HTTP).
//
// Returns the engine error verbatim so the gRPC caller can errors.Is
// against ErrParseStage / ErrLowerStage / chclient.ErrCircuitOpen.
func (h *Handler) ExecMetricsRange(ctx context.Context, query string, start, end time.Time, step time.Duration) (ExecMetricsRangeResult, error) {
	if query == "" {
		return ExecMetricsRangeResult{}, fmt.Errorf("%w: missing query", errParseStage)
	}
	if start.IsZero() || end.IsZero() {
		return ExecMetricsRangeResult{}, fmt.Errorf("%w: 'start' and 'end' are required", errParseStage)
	}
	if step <= 0 {
		return ExecMetricsRangeResult{}, fmt.Errorf("%w: 'step' must be > 0", errParseStage)
	}
	// Same grid alignment + resolution ceiling handleMetricsQueryRange
	// applies. Without them this surface returns samples off Tempo's step
	// grid and accepts an unbounded matrix fan-out (compute-DoS).
	start, end = alignMetricsWindow(start, end, step)
	if end.Sub(start)/step > format.MaxResolutionPoints {
		// Pre-parse cap rejection: no CH query runs, so query_log can never
		// reflect it. Record a decision-only "rejected" corpus row.
		h.Engine.ObserveCapRejection("traceql")
		return ExecMetricsRangeResult{}, fmt.Errorf("%w: %s", errParseStage, format.ResolutionCapMessage)
	}

	parseT := telemetry.ObserveStage(telemetry.StageParse, telemetry.QLTraceQL)
	expr, perr := parseExpr(ctx, query, h.Schema.MaxQueryExpressionSizeBytes)
	parseT.Done(ctx)
	if perr != nil {
		return ExecMetricsRangeResult{}, parseStageError(perr)
	}
	// Thread the request window onto ctx so lowering arms the window of the
	// EMITTER-SYNTHETIC recursive spans scans of a metrics-over-structural /
	// nested-set source (traceql.stampRecursiveScanWindow): no predicate reaches
	// a scan inside a WITH RECURSIVE. The metrics emitter then sets that window
	// to the span the RangeWindow below reads
	// (chplan.BoundMetricsPerTraceSubqueries).
	ctx = traceql_lower.WithSearchWindow(ctx, start, end)
	lowerT := telemetry.ObserveStage(telemetry.StageLower, telemetry.QLTraceQL)
	plan, lerr := traceql_lower.Lower(ctx, expr, h.Schema)
	lowerT.Done(ctx)
	if lerr != nil {
		return ExecMetricsRangeResult{}, fmt.Errorf("%w: %w", errLowerStage, lerr)
	}

	// Second-stage peel + kind classification — the SAME call
	// handleMetricsQueryRange makes: the RangeWindow wraps the metrics node,
	// the topk/bottomk/threshold wraps re-apply around the windowed result
	// partitioned by the matrix anchor column.
	pipeline, cerr := classifyMetricsPipeline(plan, surfaceMetricsRangeGRPC, query)
	if cerr != nil {
		return ExecMetricsRangeResult{}, cerr
	}
	router := h.newMetricsRangeRouter(query, pipeline, start, end, step)
	if rerr := pipeline.Route(ctx, router); rerr != nil {
		return ExecMetricsRangeResult{}, rerr
	}
	return ExecMetricsRangeResult{Series: router.Series}, nil
}

// ExecMetricsInstantResult is the post-execution intermediate the
// gRPC MetricsQueryInstant RPC translates into tempopb.InstantSeries.
// Mirrors ExecMetricsRangeResult but carries the single-bucket
// projection — one (labels, scalar value) tuple per series.
type ExecMetricsInstantResult struct {
	Series []MetricsInstantSeries
}

// ExecMetricsInstant runs the full instant evaluation that
// /api/metrics/query performs. Same pipeline shape as ExecMetricsRange
// but with step = end - start so the chplan.RangeWindow emits exactly
// one anchor per series — Tempo's translateQueryRangeToInstant
// semantics (one (labels, scalar) tuple per series at end-of-window).
//
// The instant path produces one anchor only (no matrix grid) and does NOT
// attach exemplars (Tempo's instant envelope carries no Exemplars
// field — see tempopb.InstantSeries). Quantile post-processing still
// runs so the per-phi label shape is honoured.
func (h *Handler) ExecMetricsInstant(ctx context.Context, query string, start, end time.Time) (ExecMetricsInstantResult, error) {
	if query == "" {
		return ExecMetricsInstantResult{}, fmt.Errorf("%w: missing query", errParseStage)
	}
	if start.IsZero() || end.IsZero() {
		return ExecMetricsInstantResult{}, fmt.Errorf("%w: 'start' and 'end' are required", errParseStage)
	}
	step := end.Sub(start)
	if step <= 0 {
		return ExecMetricsInstantResult{}, fmt.Errorf("%w: 'end' must be after 'start'", errParseStage)
	}

	parseT := telemetry.ObserveStage(telemetry.StageParse, telemetry.QLTraceQL)
	expr, perr := parseExpr(ctx, query, h.Schema.MaxQueryExpressionSizeBytes)
	parseT.Done(ctx)
	if perr != nil {
		return ExecMetricsInstantResult{}, parseStageError(perr)
	}
	// Thread the request window onto ctx so lowering arms the window of the
	// EMITTER-SYNTHETIC recursive spans scans of a metrics-over-structural /
	// nested-set source (traceql.stampRecursiveScanWindow): no predicate reaches
	// a scan inside a WITH RECURSIVE. The metrics emitter then sets that window
	// to the span the RangeWindow below reads
	// (chplan.BoundMetricsPerTraceSubqueries).
	ctx = traceql_lower.WithSearchWindow(ctx, start, end)
	lowerT := telemetry.ObserveStage(telemetry.StageLower, telemetry.QLTraceQL)
	plan, lerr := traceql_lower.Lower(ctx, expr, h.Schema)
	lowerT.Done(ctx)
	if lerr != nil {
		return ExecMetricsInstantResult{}, fmt.Errorf("%w: %w", errLowerStage, lerr)
	}

	// Second-stage peel + kind classification — the SAME call
	// handleMetricsQueryInstant makes. Instant path: no PartitionBy, a
	// single anchor at `end` means one global selection.
	pipeline, cerr := classifyMetricsPipeline(plan, surfaceMetricsInstantGRPC, query)
	if cerr != nil {
		return ExecMetricsInstantResult{}, cerr
	}
	router := h.newMetricsInstantRouter(query, pipeline, end, step)
	if rerr := pipeline.Route(ctx, router); rerr != nil {
		return ExecMetricsInstantResult{}, rerr
	}
	return ExecMetricsInstantResult{Series: router.Series}, nil
}
