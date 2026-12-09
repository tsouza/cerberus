package tempo

import (
	"context"
	"errors"
	"fmt"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/telemetry"
	traceql_lower "github.com/tsouza/cerberus/internal/traceql"
	traceql "github.com/tsouza/cerberus/internal/traceql/ast"
)

// errParseStage / errLowerStage are sentinel markers the Lang adapter
// uses so the handler-side error classifier can distinguish parser
// failures (HTTP 400) from lowering failures (HTTP 422). The engine
// wraps Lang.Parse errors with `engine: parse:` which collapses both
// into a single bucket; carrying the stage in the wrapped error chain
// preserves the per-stage HTTP-status mapping.
//
// ErrParseStage / ErrLowerStage are the exported aliases callers outside
// this package chain via errors.Is. Both the HTTP handlers and the sibling
// gRPC handler (internal/api/tempo/grpc) reach them through the shared
// ClassifyErr ladder in errclass.go rather than matching directly.
var (
	errParseStage = errors.New("traceql parse stage")
	errLowerStage = errors.New("traceql lower stage")

	// ErrParseStage / ErrLowerStage re-export the parse / lower stage
	// markers so external callers (e.g. the gRPC StreamingQuerier
	// surface) can errors.Is against them without depending on the
	// unexported sentinels.
	ErrParseStage = errParseStage
	ErrLowerStage = errLowerStage
)

// traceqlLang adapts the TraceQL head to engine.Lang. Parse runs the
// Tempo parser + lowering (each wrapped in its pipeline-stage span +
// stopwatch so the trace shape matches what the inlined handler emits
// today); ProjectSamples delegates to wrapWithSampleProjection so the
// canonical chclient.Sample row shape is materialised before the
// optimizer pass.
//
// Tempo's /traces/{id} short-circuit bypasses Parse entirely — the
// handler constructs the lookup plan via lowerTraceByID and calls
// engine.QueryPlan with Meta.IsTraceByID = true; that path still goes
// through ProjectSamples (which keeps the same wrap-projection rule).
//
// All trace responses are span-summary shaped (no metric matrix), so
// Meta.IsMetric stays false. ResponseShape is "tempo-trace" — purely
// informational since the handler picks its envelope by route, not by
// the meta flag.
type traceqlLang struct {
	schema schema.Traces

	// strategies reads the traces chsql.SchemaStrategies a request's plans
	// render under off that request's ctx (Handler.tracesStrategies),
	// because this Lang is one long-lived instance while the schema
	// re-probe can store new strategies after boot. nil renders under the
	// zero value.
	strategies func(ctx context.Context) chsql.SchemaStrategies
}

func (l *traceqlLang) Name() string { return telemetry.QLTraceQL }

// SpansTable exposes the spans table so the engine threads it onto the emit
// context (chsql.WithSpansTable), letting RequireSpansScansBounded verify every
// otel_traces scan in the search / structural / nested-set / trace-by-id plans
// is resource-bounded.
func (l *traceqlLang) SpansTable() string { return l.schema.SpansTable }

// EmitSchemaStrategies returns the SchemaStrategies the request ctx carries
// this Lang's plans render under; internal/engine threads them onto the
// request's emit context.
func (l *traceqlLang) EmitSchemaStrategies(ctx context.Context) chsql.SchemaStrategies {
	if l.strategies == nil {
		return chsql.SchemaStrategies{}
	}
	return l.strategies(ctx)
}

// spansetPipeline is expr without its metrics stages. A search answers the
// spansets of a query's spanset pipeline: reference Tempo's
// Engine.ExecuteSearch evaluates rootExpr.Pipeline alone, so a metrics query
// on search answers the spansets of its first stage.
func spansetPipeline(expr *traceql.RootExpr) *traceql.RootExpr {
	return &traceql.RootExpr{Pipeline: expr.Pipeline, Hints: expr.Hints}
}

// drainedSpanSets returns the span rows a windowed search reads the spansets
// of its chosen traces from, given spanSets, the ones LowerSearch lowered
// over the request window. A search ending in by() or coalesce() keeps every
// span it matches and only regroups it, so its spanset rows are monotone in
// the window (drainsChosenTraces): they are lowered again under
// traceql_lower.WithSearchDrain, so each chosen trace returns the spansets of
// every matching span over the window widened by the maximum trace duration,
// as reference Tempo returns them for a trace that overlaps the window. The
// traces stay the ones the search's own rows choose over the request window.
// spanSets is returned unchanged when the search does not drain, or when its
// spanset rows are those of a spanset aggregate, whose value a wider read
// would change.
func (l *traceqlLang) drainedSpanSets(ctx context.Context, expr *traceql.RootExpr, spanSets chplan.Node) (chplan.Node, error) {
	if spanSets == nil || !traceql_lower.SearchDrains(ctx, l.schema) || !drainsChosenTraces(spanSets) {
		return spanSets, nil
	}
	_, drained, err := traceql_lower.LowerSearch(traceql_lower.WithSearchDrain(ctx), spansetPipeline(expr), l.schema)
	return drained, err
}

func (l *traceqlLang) Parse(ctx context.Context, query string) (chplan.Node, engine.Meta, error) {
	// Parse pipeline-stage stopwatch — mirrors the inlined handler so
	// cerberus.queries.parse_duration_ms keeps its per-head label.
	parseT := telemetry.ObserveStage(telemetry.StageParse, l.Name())
	expr, err := parseExpr(ctx, query, l.schema.MaxQueryExpressionSizeBytes)
	parseT.Done(ctx)
	if err != nil {
		return nil, engine.Meta{}, parseStageError(err)
	}

	// Lower pipeline-stage stopwatch. traceql.LowerSearch opens its own
	// cerbtrace.SpanLower span internally.
	lowerT := telemetry.ObserveStage(telemetry.StageLower, l.Name())
	plan, spanSets, err := traceql_lower.LowerSearch(ctx, spansetPipeline(expr), l.schema)
	if err == nil {
		spanSets, err = l.drainedSpanSets(ctx, expr, spanSets)
	}
	lowerT.Done(ctx)
	if err != nil {
		return nil, engine.Meta{}, fmt.Errorf("%w: %w", errLowerStage, err)
	}

	return plan, engine.Meta{
		IsMetric:      false,
		IsTraceByID:   false,
		ResponseShape: "tempo-trace",
		// Carry the /api/search trace limit so ProjectSamples can cap a
		// spanset-aggregation search to the newest N traces server-side
		// (the parity counterpart to plain search's SearchTraceLimit node).
		Extra: map[string]any{
			metaKeySearchTraceLimit: traceql_lower.SearchTraceLimit(ctx),
			// Carry the span rows of the spansets a search whose last stage
			// collapses its spans returns; see resolveSearchSpanSets.
			metaKeySpanSetsPlan: spanSets,
			// Carry the trace-level summary fields reference Tempo leaves
			// empty for a regrouped search; see FinishTraceSummaries.
			metaKeyUnsetTraceFields: unsetTraceFieldsFor(expr),
		},
	}, nil
}

func (l *traceqlLang) ProjectSamples(plan chplan.Node, meta engine.Meta) (chplan.Node, error) {
	// Tempo's wrap-projection inspects the inner plan shape
	// (Scan / StructuralJoin / Aggregate / Project) and materialises
	// the canonical (MetricName, Attributes, TimeUnix, Value) tuple.
	// IsTraceByID is threaded through so the Filter(Scan) branch can
	// enrich the Attributes map with the span-detail fields Grafana's
	// trace-view UI consumes (TraceId / SpanId / ParentSpanId /
	// SpanKind / StatusCode + SpanAttributes); the search-path
	// branches use the leaner canonical projection unchanged.
	return wrapWithSampleProjection(plan, l.schema, meta), nil
}
