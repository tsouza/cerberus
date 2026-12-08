package tempo

import (
	"context"
	"fmt"
	"time"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/schema"
	traceql_lower "github.com/tsouza/cerberus/internal/traceql"
)

// NewExplainLang builds an engine.Lang for cerberus's offline TraceQL explain —
// the migration preview's read-only "what SQL would cerberus run for this
// TraceQL query" path. It wraps the same unexported traceqlLang the /api/search
// handler drives, so a plain SEARCH query lowers through the identical parse +
// lower + wrap-projection pipeline; a METRICS-pipeline query (`{...} | rate()`,
// `{...} | count_over_time()`, …) additionally gets the range-window matrix wrap
// the /api/metrics/query_range handler applies, so it previews in the same
// evaluation mode the server would run it in.
//
// Both modes lower to a BOUNDED otel_traces scan: the search window + trace
// limit ride in on the context (thread them with ExplainContext before calling
// engine.DryRunSQL), and the metrics wrap reads that same window to build its
// RangeWindow. Without the bound, lowering would emit an unbounded spans scan
// that chsql.Emit's RequireSpansScansBounded chokepoint rejects — surfacing as a
// bogus UNSUPPORTED rather than a real preview. `step` sizes the metrics matrix
// buckets; it must be > 0.
//
// Trace-by-id (/traces/{id}) is the third TraceQL mode; it has no TraceQL
// expression to explain (the handler hand-rolls a lookup plan from a raw id), so
// the offline explainer covers SEARCH + metrics-range only.
func NewExplainLang(s schema.Traces, step time.Duration) engine.Lang {
	return &explainLang{traceqlLang: traceqlLang{schema: s}, step: step}
}

// ExplainContext pre-threads the offline explain window + trace limit onto ctx
// so a TraceQL query lowers to a BOUNDED spans scan under engine.DryRunSQL. A
// windowless request (both bounds zero) is clamped to the most recent
// DefaultSearchLookback ending at `end` — the same recent-data default
// /api/search applies — so the preview never emits an unbounded otel_traces
// scan; a one-sided window has its missing start clamped the same way. A
// non-positive limit falls back to DefaultSearchLimit.
func ExplainContext(ctx context.Context, start, end time.Time, limit int) context.Context {
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	// Clamp a windowless / one-sided request to a bounded lookback so the search
	// stamps and the metrics RangeWindow both have a real [start, end] to prune
	// on. When end is also absent there is nothing deterministic to anchor to, so
	// leave the (zero) window untouched and let the caller's explicit bound win.
	if start.IsZero() && !end.IsZero() {
		start = end.Add(-DefaultSearchLookback)
	}
	ctx = traceql_lower.WithSearchTraceLimit(ctx, limit)
	ctx = traceql_lower.WithSearchWindow(ctx, start, end)
	return ctx
}

// explainLang adapts the TraceQL head to engine.Lang for offline explain. It
// embeds traceqlLang so Name / ProjectSamples (search path) / SpansTable are
// inherited unchanged, and overrides Parse to route a metrics-pipeline query
// through the range-window matrix wrap.
type explainLang struct {
	traceqlLang
	step time.Duration
}

// Parse routes on the parsed query shape: a metrics-pipeline query builds the
// range matrix plan, everything else falls through to the shared search
// lowering (which reads the window + trace limit already threaded onto ctx).
func (l *explainLang) Parse(ctx context.Context, query string) (chplan.Node, engine.Meta, error) {
	expr, err := parseExpr(ctx, query, l.schema.MaxQueryExpressionSizeBytes)
	if err != nil {
		return nil, engine.Meta{}, parseStageError(err)
	}
	if expr.MetricsPipeline != nil || expr.MetricsSecondStage != nil {
		return l.parseMetrics(ctx, expr)
	}
	return l.traceqlLang.Parse(ctx, query)
}

// parseMetrics mirrors handleMetricsQueryRange's plan construction (minus the
// HTTP / exemplar / execution machinery): lower the metrics pipeline, wrap the
// aggregate with a step-sized chplan.RangeWindow bounded to the explain window,
// then project into the Sample matrix shape. The RangeWindow is what bounds the
// metrics inner spans scan (the top-level RequireSpansScansBounded chokepoint
// leaves a metrics node's input spine to the emitter's own per-site bound),
// so a windowless preview would otherwise emit an unbounded scan.
func (l *explainLang) parseMetrics(ctx context.Context, expr *traceql.RootExpr) (chplan.Node, engine.Meta, error) {
	if l.step <= 0 {
		return nil, engine.Meta{}, fmt.Errorf("%w: metrics explain needs a positive step", errLowerStage)
	}
	start, end := traceql_lower.SearchWindow(ctx)
	start, end = alignMetricsWindow(start, end, l.step)
	// Thread the aligned window so the universal recursive-arm stamp bounds a
	// metrics-over-structural source (`{ } >> { } | rate()`) the RangeWindow wrap
	// cannot reach below.
	ctx = traceql_lower.WithSearchWindow(ctx, start, end)
	plan, err := traceql_lower.Lower(ctx, expr, l.schema)
	if err != nil {
		return nil, engine.Meta{}, fmt.Errorf("%w: %w", errLowerStage, err)
	}
	pipeline, cerr := classifyMetricsPipeline(plan, surfaceMetricsExplain, expr.String())
	if cerr != nil {
		return nil, engine.Meta{}, cerr
	}
	router := &explainRouter{
		pipeline: pipeline,
		window: &chplan.RangeWindow{
			Input:           pipeline.Inner,
			Range:           l.step,
			Step:            l.step,
			Start:           start,
			End:             end,
			TimestampColumn: l.schema.TimestampColumn,
		},
	}
	if rerr := pipeline.Route(ctx, router); rerr != nil {
		return nil, engine.Meta{}, rerr
	}
	return router.Plan, engine.Meta{IsMetric: true, ResponseShape: metricsMatrixShape}, nil
}

// explainRouter is the offline preview's metricsPipelineRouter. It is the
// only implementation that produces a plan instead of executing one: the
// explain path stops at "what SQL would cerberus run", so each branch does
// exactly the Sample-shaped wrap its serving counterpart in metrics_exec.go
// does before handing the plan to the engine.
//
// Because it implements the same interface as the four transports, a new
// metrics plan kind cannot be added for the servers alone — the preview
// stops compiling until it grows the branch too, which is precisely how it
// silently lost `| histogram_over_time(...)` and `| compare(...)` (#1484).
type explainRouter struct {
	pipeline metricsPipeline
	// window is the step-sized matrix wrap bounding the metrics inner spans
	// scan, built once from the explain window and shared by every branch.
	window *chplan.RangeWindow

	// Plan is the Sample-shaped plan the chosen branch produced.
	Plan chplan.Node
}

func (r *explainRouter) Scalar(_ context.Context, m *chplan.MetricsAggregate) error {
	r.Plan = wrapMetricsForSample(
		applyMetricsSecondStages(r.window, r.pipeline.Stages, []string{chsql.RangeWindowAnchorAlias}),
		m,
	)
	return nil
}

func (r *explainRouter) Histogram(_ context.Context, m *chplan.MetricsHistogramOverTime) error {
	r.Plan = wrapHistogramForSample(r.window, m)
	return nil
}

func (r *explainRouter) Compare(_ context.Context, m *chplan.MetricsCompare) error {
	r.Plan = wrapCompareForSample(r.window, m)
	return nil
}

// ProjectSamples keeps the matrix wrap parseMetrics already applied (a metrics
// plan is Sample-shaped on emit) and defers to the embedded search projection
// for plain search plans.
func (l *explainLang) ProjectSamples(plan chplan.Node, meta engine.Meta) (chplan.Node, error) {
	if meta.IsMetric {
		return plan, nil
	}
	return l.traceqlLang.ProjectSamples(plan, meta)
}
