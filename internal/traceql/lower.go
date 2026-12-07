// Package traceql lowers Tempo TraceQL queries into the shared cerberus
// chplan IR. Covers the SpansetFilter form (attribute matchers like
// `{ .service.name = "x" }`, `{ duration > 100ms }`,
// `{ span.http.status_code >= 500 }`), structural operators
// (`>>`/`>`), aggregators, time filters, and `| select(...)`.
package traceql

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/cerbtrace"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// tracer emits the `lower` pipeline-stage span for TraceQL lowering.
var tracer = otel.Tracer("github.com/tsouza/cerberus/internal/traceql")

// Lower turns a parsed TraceQL expression into a chplan tree.
//
// When `expr.MetricsPipeline` is non-nil the query is a metrics
// aggregation (`{ ... } | rate()`, `{ ... } | sum_over_time(attr)`,
// etc.). The spanset prefix in `expr.Pipeline.Elements` (typically a
// single `{ ... }` selector) lowers to a Scan/Filter tree, then
// lowerMetricsPipeline wraps it with a chplan.Aggregate carrying the
// CH aggregate function + group-by labels. The query time range itself
// is supplied by the HTTP /api/metrics/query_range handler (which
// wraps the returned tree with a chplan.RangeWindow) — TraceQL's
// grammar doesn't carry the range argument in the AST. See
// docs/upstream-forks.md.
func Lower(ctx context.Context, expr *traceql.RootExpr, s schema.Traces) (chplan.Node, error) {
	plan, _, err := LowerSearch(ctx, expr, s)
	return plan, err
}

// LowerSearch is Lower, also returning, for a search whose last stage
// collapses its spans — a spanset aggregate, by() or coalesce(), whose plan
// returns one row per trace or per group — the span rows of the spansets
// that stage returns, decorated for the /api/search envelope
// (decorateSpans). spanSets is nil for every other query. It reads the
// window plan reads: its spans and the aggregate keeping them read the span
// rows plan's own aggregation reads, and the per-trace subqueries inside it
// the widened window. The search handlers read it for the traces plan
// answers.
func LowerSearch(ctx context.Context, expr *traceql.RootExpr, s schema.Traces) (plan, spanSets chplan.Node, err error) {
	_, span := tracer.Start(ctx, cerbtrace.SpanLower, trace.WithAttributes(cerbtrace.AttrQL.String("traceql")))
	defer span.End()
	plan, spanSets, err = lowerRoot(expr, s)
	if err != nil {
		span.RecordError(err)
		return nil, nil, err
	}
	// The request window resolves from ctx for BOTH the span-search path
	// (handler.go WithSearchWindow) and the metrics handlers (which thread it too
	// — see internal/api/tempo/metrics_query_range.go et al.). searchWindowFromCtx
	// returns zero times for callers that pass no window (spec/property harnesses,
	// /traces/{id}).
	start, end := searchWindowFromCtx(ctx)
	// A drain lowering (WithSearchDrain) reads the window widened by the
	// maximum trace duration, and its per-trace subqueries read no further.
	start, end, s = drainLowering(ctx, start, end, s)
	// LEAF stamping is SEARCH-ONLY. The /api/search trace-limit + window folds
	// apply to the chplan-leaf scans of a SPAN search plan. A metrics query
	// (MetricsPipeline / MetricsSecondStage) gets its leaf time bound from the
	// /api/metrics/query_range handler's RangeWindow wrap, never from these
	// stamps — and its leaves must NOT take the request window even if the query
	// is (mis)routed through /api/search with a limit. Gating here keeps the
	// "only span plans reach these stamps' chplan.PushLeafPredicate" invariant
	// enforced rather than conventional, so the generic leaf recurse can never
	// fold the request window onto a metrics-pipeline leaf.
	if expr.MetricsPipeline == nil && expr.MetricsSecondStage == nil {
		// Bound the nested-set numbering walk to the N traces /api/search will
		// return, ranked within the request window (no-op unless the request set
		// a limit AND the plan is a select() over the Drilldown structure shape
		// — see search_limit.go).
		plan = stampNestedSetTraceLimit(plan, searchTraceLimit(ctx), start, end, s)
		// Push the response trace limit + request window into the plain-search
		// row source (a bare Scan or Filter(Scan)) so /api/search drains only the
		// N newest traces in the window instead of buffering every matching span
		// (the summaries-drain OOM). No-op unless the request set a limit AND the
		// plan is a plain search — structural / set-op plans are left unchanged.
		plan = stampSearchTraceLimit(plan, searchTraceLimit(ctx), start, end, s)
		// Bound a plain search ending in coalesce() or a bare by() the same
		// way, below the stage's aggregate, so it groups only the spans of the
		// traces the response keeps (see search_limit.go).
		plan = stampEnvelopeAggregateTraceLimit(plan, searchTraceLimit(ctx), start, end, s)
		// Fold the request window into the leaf scans of the COMPOUND search
		// shapes (&&/||, structural, select(nestedSet*), AGGREGATE) that
		// stampSearchTraceLimit leaves untouched, so they scan only [start, end]
		// instead of full retention. Runs last so it skips the already-windowed
		// plain-search SearchTraceLimit node (no double-fold).
		plan = stampSearchWindow(plan, searchTraceLimit(ctx), start, end, s)
		// The spanset rows read the window plan reads; the handlers restrict
		// them to the traces plan answers.
		spanSets = stampSearchWindow(spanSets, searchTraceLimit(ctx), start, end, s)
	}
	// RECURSIVE-ARM stamping is UNIVERSAL — search AND metrics. The
	// EMITTER-SYNTHETIC recursive spans scans (the nested-set numbering CTE on
	// NestedSetAnnotate, the structural closure's anchor and step arms on
	// StructuralJoin) scan the physical spans table directly inside a WITH
	// RECURSIVE, where no leaf predicate reaches. The stamp arms their window
	// with the request window; on the metrics path the emitter then sets it to
	// the span the RangeWindow reads (chplan.BoundMetricsPerTraceSubqueries), so
	// a metrics pipeline over a structural / nested-set source
	// (`{ } >> { } | rate()`) neither reads full retention behind the inert
	// `TraceId IN (<seed>)` nor misses a parent that precedes start. The stamp
	// needs only a non-zero [start,end] + tsCol, independent of the response
	// trace limit, so it runs for every plan; a zero window no-ops, keeping
	// non-windowed callers byte-identical.
	plan = stampRecursiveScanWindow(plan, start, end, s)
	spanSets = stampRecursiveScanWindow(spanSets, start, end, s)
	span.SetAttributes(cerbtrace.AttrPlanNodeCount.Int(cerbtrace.CountNodes(plan)))
	return plan, spanSets, nil
}

// lowerRoot is the body of Lower minus the span bookkeeping; split so
// the public entry point keeps tracing concerns separate.
func lowerRoot(expr *traceql.RootExpr, s schema.Traces) (plan, spanSets chplan.Node, err error) {
	if expr == nil {
		return nil, nil, fmt.Errorf("traceql: nil RootExpr")
	}
	if len(expr.Pipeline.Elements) == 0 {
		return nil, nil, fmt.Errorf("traceql: empty pipeline")
	}

	// A metrics function never sees a `by(X)` stage right before it, so those
	// stages are dropped (dropGroupByBeforeMetrics): `{ } | by(name) | rate()`
	// answers what `{ } | rate()` answers.
	//
	// The implicit `{ }` before a leading stage goes in first, so dropping the
	// stage of `by(X) | rate()` leaves that `{ }` behind instead of an empty
	// pipeline.
	//
	// The span-free operands of the first filter's top-level OR are dropped
	// before either rewrite, while the pipeline still holds every stage that
	// hands Tempo's fetch layer a condition (withoutFetchlessOrOperands).
	pipeline := withImplicitSpansetFilter(withoutFetchlessOrOperands(expr.Pipeline))
	mp := expr.MetricsPipeline
	if mp != nil {
		pipeline = dropGroupByBeforeMetrics(pipeline)
	}

	stage, err := lowerPipeline(pipeline, tableSource(s), readsFetchLayer(expr.Pipeline), s)
	if err != nil {
		return nil, nil, err
	}

	plan = stage.node
	if mp == nil {
		// A search returns the spans of the spansets its last stage returns,
		// each with the attributes reference Tempo returns on it and on its
		// spanset. A last stage that returns span rows is that answer; one
		// that collapses them keeps its per-trace rows for the trace summary,
		// and its spans are read apart, for the traces it answers.
		attrs := spanAttributesOf(expr)
		switch {
		case !stage.returnsSpanRows():
			spans, spansetAttrs := stage.spans, stage.spansetAttrs
			if stage.aggregates {
				spans, spansetAttrs = aggregateEndingSpans(stage, s)
			}
			decorated, err := decorateSpans(spans, spansetAttrs, attrs, s)
			if err != nil {
				return nil, nil, err
			}
			// The spans share their input with stage.node: the spanset rows
			// are a tree of their own, stamped and restricted apart.
			spanSets = chplan.CloneNode(decorated)
		case len(attrs) > 0 || len(stage.spansetAttrs) > 0:
			plan, err = decorateSpans(stage.spans, stage.spansetAttrs, attrs, s)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	if mp != nil {
		// A metrics function observes spans, so the last stage feeds it the
		// spans of each spanset that stage returns (pipelineStage.spans),
		// never a per-trace or per-group row.
		plan, err = lowerMetricsPipeline(stage.spans, mp, s)
		if err != nil {
			return nil, nil, err
		}
	}
	if expr.MetricsSecondStage != nil {
		plan, err = lowerMetricsSecondStage(plan, expr.MetricsSecondStage)
		if err != nil {
			return nil, nil, err
		}
	}
	return plan, spanSets, nil
}

// lowerPipeline folds a TraceQL Pipeline into a chplan tree: the first
// element lowers to a Scan/Filter (or nested spanset operation) and each
// subsequent element (aggregators, scalar filter, group / coalesce /
// select) layers onto the previous result. Shared by lowerRoot and by
// lowerSpansetExpr, which lowers a parenthesised sub-pipeline operand of
// a spanset set operation (`({…} | count() > 1) && ({…} | count() > 1)`).
//
// A stage reads the spans of the spansets the stage before it returned, so a
// spanset aggregate, by() or coalesce() with another stage after it (`{ } |
// count() > 1 | count() > 2`) hands that stage its spans rather than its
// per-trace or per-group row (lowerFollowingStage). Only the last stage's
// node may stay per trace or per group, where the /api/search envelope reads
// it.
//
// A pipeline that opens with a scalar filter, `by(...)` or `select(...)`
// lowers as if `{ }` came first (withImplicitSpansetFilter).
//
// The first element is evaluated over src. fetchDependent is whether a
// spanset filter of the query reads what reference Tempo's fetch layer
// decides (readsFetchLayer), which rejects a spanset filter or spanset
// operation after another stage (lowerSpansetStage).
func lowerPipeline(p traceql.Pipeline, src spansetSource, fetchDependent bool, s schema.Traces) (pipelineStage, error) {
	if len(p.Elements) == 0 {
		return pipelineStage{}, fmt.Errorf("traceql: empty pipeline")
	}
	p = withImplicitSpansetFilter(p)
	first, err := lowerPipelineElement(p.Elements[0], src, s)
	if err != nil {
		return pipelineStage{}, err
	}
	stage := pipelineStage{node: first.spans, spans: spanGranularOperand(first.spans, s)}
	for _, el := range p.Elements[1:] {
		stage, err = lowerFollowingStage(stage, el, fetchDependent, s)
		if err != nil {
			return pipelineStage{}, err
		}
	}
	return stage, nil
}

// withImplicitSpansetFilter returns p with a `{ }` spanset filter in front
// when p opens with a scalar filter, `by(...)` or `select(...)` — the three
// stages Tempo's grammar admits as the first element of a spanset pipeline
// (`count() > 1`, `by(name)`, `select(name)`). Tempo evaluates such a stage
// over every span of every trace: no spanset filter contributes a fetch
// condition, and its fetch layer returns every span when no condition selects
// one. That is the input `{ }` hands the stage, so `count() > 1` answers what
// `{ } | count() > 1` answers. Any other pipeline is returned unchanged.
func withImplicitSpansetFilter(p traceql.Pipeline) traceql.Pipeline {
	if len(p.Elements) == 0 || !isLeadingStage(p.Elements[0]) {
		return p
	}
	matchAll := &traceql.SpansetFilter{Expression: traceql.NewStaticBool(true)}
	return traceql.Pipeline{Elements: append([]traceql.PipelineElement{matchAll}, p.Elements...)}
}

// withoutFetchlessOrOperands returns p with the span-free operands of its
// first spanset filter's top-level OR chain removed, when that filter alone
// decides which spans reference Tempo evaluates it over. Otherwise it returns
// p unchanged.
//
// Reference Tempo builds one fetch request for the whole query
// (pkg/traceql ast_conditions.go, ast.go extractConditions). An OR clears
// FetchSpansRequest.AllConditions, so the fetch layer returns every span that
// matches any one condition, and the filter is evaluated over those spans
// only. Its parser has already folded each span-free operand to a Static, and
// a Static hands the fetch layer no condition: beside a span-referencing
// operand it adds no span. `{ kind = server || true }` answers the server
// spans, which is what the filter answers with the operand dropped.
//
// The drop is exact under two conditions. First, the filter's conditions are
// the whole first-pass request: no stage after it adds one before a
// select(), after which Tempo moves every condition to the second pass
// (Pipeline.extractConditions), and a metrics function adds second-pass
// conditions only (stagesAddNoFetchCondition). Second, every span-referencing
// operand is one span-level condition (singleFetchCondition). Anywhere else
// the spans Tempo fetches depend on conditions outside the OR's own operands,
// and the filter keeps the lowering v1.24.0 gave it (lowerTopLevelOr). That
// lowering is Tempo's answer in some of those shapes and not in others
// (#4402).
func withoutFetchlessOrOperands(p traceql.Pipeline) traceql.Pipeline {
	if len(p.Elements) == 0 {
		return p
	}
	f, ok := p.Elements[0].(*traceql.SpansetFilter)
	if !ok || !stagesAddNoFetchCondition(p.Elements[1:]) {
		return p
	}
	b, ok := f.Expression.(*traceql.BinaryOperation)
	if !ok || b.Op != traceql.OpOr || !traceql.ReferencesSpan(b) {
		return p
	}
	operands := orChainOperands(b)
	kept := make([]traceql.FieldExpression, 0, len(operands))
	for _, e := range operands {
		if !traceql.ReferencesSpan(e) {
			continue
		}
		if !singleFetchCondition(e) {
			return p
		}
		kept = append(kept, e)
	}
	if len(kept) == len(operands) {
		return p
	}
	elements := slices.Clone(p.Elements)
	elements[0] = &traceql.SpansetFilter{Expression: orOf(kept)}
	return traceql.Pipeline{Elements: elements}
}

// stagesAddNoFetchCondition reports whether the pipeline stages after the
// first spanset filter hand reference Tempo's first fetch pass no condition:
// each is a coalesce() or a scalar filter over count() and a literal, up to
// the first select(), after which every stage feeds the second pass only.
func stagesAddNoFetchCondition(stages []traceql.PipelineElement) bool {
	for _, el := range stages {
		switch v := el.(type) {
		case traceql.SelectOperation, *traceql.SelectOperation:
			return true
		case traceql.CoalesceOperation, *traceql.CoalesceOperation:
		case traceql.ScalarFilter:
			if !scalarAddsNoFetchCondition(v.LHS) || !scalarAddsNoFetchCondition(v.RHS) {
				return false
			}
		case *traceql.ScalarFilter:
			if !scalarAddsNoFetchCondition(v.LHS) || !scalarAddsNoFetchCondition(v.RHS) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// scalarAddsNoFetchCondition reports whether a scalar-filter side hands the
// fetch layer no condition: a literal, or an aggregate over no field
// (count()). An aggregate over a field fetches every span carrying it.
func scalarAddsNoFetchCondition(e traceql.ScalarExpression) bool {
	switch v := e.(type) {
	case traceql.Static, *traceql.Static:
		return true
	case traceql.Aggregate:
		return v.InnerExpr() == nil
	case *traceql.Aggregate:
		return v.InnerExpr() == nil
	}
	return false
}

// isLeadingStage reports whether elem is one of the non-spanset stages Tempo's
// grammar lets open a pipeline: a scalar filter, `by(...)` or `select(...)`.
func isLeadingStage(elem traceql.PipelineElement) bool {
	switch elem.(type) {
	case traceql.ScalarFilter, *traceql.ScalarFilter,
		traceql.GroupOperation, *traceql.GroupOperation,
		traceql.SelectOperation, *traceql.SelectOperation:
		return true
	}
	return false
}

// lowerMetricsSecondStage wraps the metrics-aggregate subtree with a
// chplan.MetricsSecondStage carrying the `| topk(N)` / `| bottomk(N)`
// / `| > N` / `| < N` / `| >= N` / `| <= N` / `| == N` / `| != N`
// transform. Chained second-stage (`| topk(5) | > 10`) is supported
// via traceql.ChainedSecondStage: each element wraps the previous
// result in document order, so the rightmost element ends up as the
// outermost chplan node (which matches the chsql emitter's
// inside-out subquery wrap).
//
// The IR + chsql emit foundation landed in PR #437. The in-house ast
// (internal/traceql/ast) exposes Op() / Limit() / Value() / Elements() /
// Separators() accessors on its SecondStageElement variants, which this
// lowering reads to build the load-bearing shapes.
func lowerMetricsSecondStage(inner chplan.Node, ss traceql.SecondStageElement) (chplan.Node, error) {
	switch v := ss.(type) {
	case *traceql.TopKBottomK:
		return lowerTopKBottomK(inner, v)
	case *traceql.MetricsFilter:
		return lowerMetricsFilter(inner, v)
	case traceql.ChainedSecondStage:
		return lowerChainedSecondStage(inner, v)
	case *traceql.ChainedSecondStage:
		return lowerChainedSecondStage(inner, *v)
	}
	return nil, fmt.Errorf("traceql: metrics second-stage element %T is unsupported", ss)
}

// lowerTopKBottomK turns `| topk(N)` / `| bottomk(N)` into a
// chplan.MetricsSecondStage wrap with discriminator SecondStageTopK
// or SecondStageBottomK. K is the upstream limit; the emitter
// renders `ORDER BY Value <DESC|ASC> LIMIT K` and treats PartitionBy
// (empty here — TraceQL instant-metrics path; matrix path supplied
// by the /api/metrics/query_range handler via a wrapping
// RangeWindow) as the per-anchor key.
func lowerTopKBottomK(inner chplan.Node, t *traceql.TopKBottomK) (chplan.Node, error) {
	op, err := mapSecondStageOp(t.Op())
	if err != nil {
		return nil, err
	}
	// ast.Parse rejects a limit that is not positive (validateSecondStage
	// in internal/traceql/ast/validate.go), as reference Tempo does.
	return &chplan.MetricsSecondStage{
		Input: inner,
		Op:    op,
		K:     int64(t.Limit()),
	}, nil
}

// lowerMetricsFilter turns `| > N` / `| < N` / `| >= N` / `| <= N`
// / `| == N` / `| != N` into a chplan.MetricsSecondStage with
// discriminator SecondStageThreshold. The chsql emitter renders the
// wrap as `WHERE Value <Op> <Value>` on the inner aggregate's row
// shape.
func lowerMetricsFilter(inner chplan.Node, f *traceql.MetricsFilter) (chplan.Node, error) {
	op, err := mapBinaryOp(f.Op())
	if err != nil {
		return nil, fmt.Errorf("traceql: metrics filter operator %s: %w", f.Op(), err)
	}
	if !isThresholdBinaryOp(op) {
		return nil, fmt.Errorf("traceql: metrics filter operator %s is not a supported threshold comparison", f.Op())
	}
	return &chplan.MetricsSecondStage{
		Input:          inner,
		Op:             chplan.SecondStageThreshold,
		ThresholdOp:    op,
		ThresholdValue: f.Value(),
	}, nil
}

// lowerChainedSecondStage walks ChainedSecondStage.Elements() in
// source order, wrapping the previous result in each successive
// second-stage node. The first element wraps the upstream metrics
// aggregate (`inner`); each subsequent element wraps the previous
// chplan.MetricsSecondStage. The rightmost element in the TraceQL
// source ends up as the outermost chplan node, matching the
// inside-out subquery wrap the chsql emitter renders (see
// test/spec/chsql/metrics_second_stage_chained_topk_threshold.txtar).
//
// Separators() carries the pipeline punctuation upstream uses for
// String() round-trip fidelity. The lowering does not care about
// the punctuation per se (it's a chained pipe stream — the wrapping
// order is what matters), but the accessor existence keeps the
// upstream contract explicit for future regression cases.
func lowerChainedSecondStage(inner chplan.Node, c traceql.ChainedSecondStage) (chplan.Node, error) {
	elements := c.Elements()
	if len(elements) == 0 {
		return nil, fmt.Errorf("traceql: chained second-stage has no elements")
	}
	// Validate Separators() length matches Elements() so a future
	// upstream change (e.g. dropping a separator slot) trips this
	// check rather than silently dropping a wrap.
	if seps := c.Separators(); len(seps) != len(elements) {
		return nil, fmt.Errorf("traceql: chained second-stage element/separator length mismatch (%d vs %d)", len(elements), len(seps))
	}
	current := inner
	for _, el := range elements {
		next, err := lowerMetricsSecondStage(current, el)
		if err != nil {
			return nil, err
		}
		current = next
	}
	return current, nil
}

// mapSecondStageOp translates Tempo's SecondStageOp (OpTopK /
// OpBottomK) to the chplan discriminator. Reserved-for-future
// SecondStageOp values surface as a clean unsupported error rather
// than collapse to SecondStageInvalid (which the emitter would
// reject anyway).
func mapSecondStageOp(op traceql.SecondStageOp) (chplan.SecondStageOp, error) {
	switch op {
	case traceql.OpTopK:
		return chplan.SecondStageTopK, nil
	case traceql.OpBottomK:
		return chplan.SecondStageBottomK, nil
	}
	return chplan.SecondStageInvalid, fmt.Errorf("traceql: second-stage op %s is not supported", op)
}

// isThresholdBinaryOp reports whether op is one of the six
// comparison operators Tempo's `MetricsFilter.validate()` accepts
// (>, >=, <, <=, =, !=). Mirrors chsql.isThresholdOp; duplicated
// here because the chsql helper is unexported and importing
// chsql from a lowering package would create the wrong dep
// direction (chsql consumes chplan; chsql consuming lowering would
// invert the layering).
func isThresholdBinaryOp(op chplan.BinaryOp) bool {
	switch op {
	case chplan.OpGt, chplan.OpGe, chplan.OpLt, chplan.OpLe, chplan.OpEq, chplan.OpNe:
		return true
	}
	return false
}

// lowerFollowingElement layers an Aggregate or ScalarFilter onto the spans of
// the previous stage. lowerFollowingStage lowers GroupOperation,
// CoalesceOperation and SelectOperation itself, since each changes how the
// spans split into spansets or which attributes decorate them, and hands a
// spanset filter or spanset operation to lowerSpansetStage.
func lowerFollowingElement(prev chplan.Node, elem traceql.PipelineElement, s schema.Traces) (chplan.Node, error) {
	switch v := elem.(type) {
	case traceql.Aggregate:
		return lowerAggregate(prev, v, s)
	case *traceql.Aggregate:
		return lowerAggregate(prev, *v, s)
	case traceql.ScalarFilter:
		return lowerScalarFilter(prev, v, s)
	case *traceql.ScalarFilter:
		return lowerScalarFilter(prev, *v, s)
	}
	return nil, fmt.Errorf("traceql: pipeline tail element %T is unsupported", elem)
}

// lowerScalarFilter handles `| count() > 0`, `| sum(.duration) >= 1s`,
// etc: a single aggregate on the left compared against a literal on
// the right, lowered by lowerSimpleScalarFilter into a Filter wrapping
// the lone Aggregate node. That one shape is the whole surface: ast.Parse
// rejects every other operand shape at validation (validateScalarFilterStage
// in internal/traceql/ast/validate.go), as reference Tempo's Validate does,
// so no other shape reaches lowering.
func lowerScalarFilter(prev chplan.Node, sf traceql.ScalarFilter, s schema.Traces) (chplan.Node, error) {
	op, err := mapBinaryOp(sf.Op)
	if err != nil {
		return nil, err
	}
	return lowerSimpleScalarFilter(prev, sf, op, s)
}

// lowerSimpleScalarFilter lowers the single-aggregate-vs-literal
// shape — the only scalar-filter shape either backend accepts, see
// lowerScalarFilter: LHS lowers to the lone chplan.Aggregate node and
// RHS lowers to a chplan.Expr literal; the Filter compares the
// Aggregate's aggValueAlias ("Value") column against that literal
// directly, no intermediate Project. Kept as its own function so this
// shape's plan — pinned by test/spec TXTAR goldens and
// TestLowerSpansetAggregate_PerTraceShape's `Filter.Input =
// *chplan.Aggregate` type assertion — never moves.
func lowerSimpleScalarFilter(prev chplan.Node, sf traceql.ScalarFilter, op chplan.BinaryOp, s schema.Traces) (chplan.Node, error) {
	aggNode, err := lowerScalarExpr(prev, sf.LHS, s)
	if err != nil {
		return nil, err
	}
	rhs, err := lowerScalarExpr(prev, sf.RHS, s)
	if err != nil {
		return nil, err
	}

	// rhs is expected to be a chplan.Expr from a Static literal; the
	// LHS recursed back as a chplan.Node (Aggregate). For the typical
	// `count() > 0` shape, wrap aggNode with a Filter. Validation in
	// ast.Parse admits only that shape, but a defensive type-assert stays
	// here so a future AST shape it did not anticipate surfaces a
	// structured error instead of a panic (#324: `{} | 0 > 0` once reached
	// an unchecked assertion here).
	aggPlan, ok := aggNode.(chplan.Node)
	if !ok {
		return nil, fmt.Errorf("traceql: scalar-filter LHS must aggregate to a series (count() / sum(...) / avg(...) / min(...) / max(...)), got %T", aggNode)
	}
	rhsExpr, ok := rhs.(chplan.Expr)
	if !ok {
		return nil, fmt.Errorf("traceql: scalar-filter RHS must be a literal, got %T", rhs)
	}

	return &chplan.Filter{
		Input:     aggPlan,
		Predicate: &chplan.Binary{Op: op, Left: &chplan.ColumnRef{Name: aggValueAlias}, Right: rhsExpr},
	}, nil
}

// lowerScalarExpr converts a TraceQL ScalarExpression into either a
// chplan.Node (when the expression aggregates / produces a series) or
// a chplan.Expr (when it's a literal). Returns `any`; callers
// type-assert based on context. Used only by lowerSimpleScalarFilter's
// fast path (validation in ast.Parse already excludes
// ast.ScalarOperation, so it need not handle that case) and by
// lowerFollowingElement's defensive `*traceql.Aggregate` pipeline-tail
// dispatch.
func lowerScalarExpr(prev chplan.Node, e traceql.ScalarExpression, s schema.Traces) (any, error) {
	switch v := e.(type) {
	case traceql.Aggregate:
		return lowerAggregate(prev, v, s)
	case *traceql.Aggregate:
		return lowerAggregate(prev, *v, s)
	case traceql.Static:
		return lowerStatic(v)
	case *traceql.Static:
		return lowerStatic(*v)
	}
	return nil, fmt.Errorf("traceql: scalar expression %T is unsupported", e)
}

// lowerPipelineElement dispatches a spanset expression stage, SpansetFilter
// or SpansetOperation, to its lowering routine, evaluated over src. It lowers
// a pipeline's first element, and a spanset filter or spanset operation after
// another stage (lowerSpansetStage). Select, group, coalesce and scalar
// filters are dispatched by lowerFollowingStage: a pipeline that opens with
// one of them has had a `{ }` placed before it by withImplicitSpansetFilter.
func lowerPipelineElement(elem traceql.PipelineElement, src spansetSource, s schema.Traces) (spansetOperand, error) {
	switch v := elem.(type) {
	case *traceql.SpansetFilter:
		node, err := lowerSpansetFilter(v, src, s)
		return spansetOperand{spans: node}, err
	case traceql.SpansetOperation:
		return lowerSpansetOperation(&v, src, s)
	case *traceql.SpansetOperation:
		return lowerSpansetOperation(v, src, s)
	}
	return spansetOperand{}, fmt.Errorf("traceql: pipeline element %T is unsupported", elem)
}

// spansetOperand is a lowered spanset expression: an operand of a spanset
// operation, or the first element of a pipeline.
type spansetOperand struct {
	// spans is the span rows of every spanset the expression returns.
	spans chplan.Node
	// groupKeys are the keys of the by() stages that still split each
	// trace's spans into several spansets when the expression returns
	// (pipelineStage.groupKeys); empty means one spanset per trace.
	groupKeys []chplan.Expr
}

// lowerSpansetOperation handles structural relations (`A > B`, `A < B`,
// `A ~ B`, the recursive forms `A >> B` / `A << B`, plus their negated
// (`A !> B`, `A !< B`, `A !~ B`, `A !>> B`, `A !<< B`) and union-prefixed
// (`A &> B`, `A &< B`, `A &~ B`, `A &>> B`, `A &<< B`) variants) and set
// operations (`A && B`, `A || B`). Multi-hop chains (`A > B > C`) fall
// out of the binary StructuralJoin shape — the Tempo grammar binds `>`
// left-associatively, so chained operators parse as nested
// SpansetOperation nodes that this function recurses into via
// lowerSpansetExpr. Both operands are evaluated over src.
func lowerSpansetOperation(op *traceql.SpansetOperation, src spansetSource, s schema.Traces) (spansetOperand, error) {
	lhs, err := lowerSpansetExpr(op.LHS, src, s)
	if err != nil {
		return spansetOperand{}, err
	}
	rhs, err := lowerSpansetExpr(op.RHS, src, s)
	if err != nil {
		return spansetOperand{}, err
	}
	// The operation returns one spanset per input spanset (addSpanset), a
	// clone of the input's with no attribute, so neither a group key nor a
	// spanset attribute survives it.
	left, right := lhs.spans, rhs.spans

	// Set operations (`&&` / `||`) lower to a chplan.SetOperation; the
	// emitter renders an identity-deduped UNION ALL of the two arms,
	// keyed on (TraceID, SpanID) — for `&&` gated on the trace appearing
	// in both arms, for `||` ungated (see chsql.emitSetOperation for why
	// `&&` is a span union and not a span intersection).
	if setOp, ok := mapSetOp(op.Op); ok {
		// A CH UNION matches arm columns positionally and errors (CH
		// code 258) when the counts differ. Structural arms expose the
		// narrow span envelope (3 keys + the
		// structuralExtraProjectionColumns list) while plain filter
		// arms expose `SELECT *`; mixing them — the exact shape of
		// Grafana Traces Drilldown's structure-tab query
		// `({...} &>> {...}) || ({...})` — needs the wide arm projected
		// down to the same ordered column list. Both ops emit a UNION,
		// so both need the alignment.
		left, right = alignUnionArms(left, right, s)
		// A bare selector is intentionally an open SELECT * scan everywhere
		// else, but SetOperation needs a closed positional UNION contract so
		// each arm's identity roles can be proved independently. Project only
		// an arm that is still open after structural/plain alignment;
		// structural envelopes already carry their truthful closed shape.
		if left.RowType().Open {
			left = narrowSpanProjection(left, s)
		}
		if right.RowType().Open {
			right = narrowSpanProjection(right, s)
		}
		return spansetOperand{spans: &chplan.SetOperation{
			Left:          left,
			Right:         right,
			Op:            setOp,
			TraceIDColumn: s.TraceIDColumn,
			SpanIDColumn:  s.SpanIDColumn,
		}}, nil
	}

	relation, err := mapStructuralOp(op.Op)
	if err != nil {
		return spansetOperand{}, err
	}
	left, right = guardOneSpansetPerTrace(lhs, rhs, s)
	return spansetOperand{spans: &chplan.StructuralJoin{
		Left:                   left,
		Right:                  right,
		Op:                     relation,
		TraceIDColumn:          s.TraceIDColumn,
		SpanIDColumn:           s.SpanIDColumn,
		ParentSpanIDColumn:     s.ParentSpanIDColumn,
		ExtraProjectionColumns: structuralExtraProjectionColumns(s),
		CandidatePrefilter:     candidatePrefilterEligible(relation, left, right),
	}}, nil
}

// candidatePrefilterEligible reports whether a recursive descendant/ancestor
// join should carry the candidate prefilter — restricting its anchor seed to
// traces present on BOTH sides (the L-intersect-R set) so a sparse selective
// query walks the closure over only the traces that can possibly match.
//
// It fires only for the plain recursive relations (`>>` / `<<`) — the shapes
// whose WITH RECURSIVE closure over the whole trace set is the expensive part
// — and only when BOTH sides are cheap selective Filter(Scan) leaves. Two
// exclusions are load-bearing:
//
//   - a bare `{}` side lowers to a plain Scan (no Filter): dense, the closure
//     already has to walk it, so intersecting buys nothing and the extra
//     candidate subquery would only add work. Skip => plain closure, no
//     regression on the dense case.
//   - a derived / structural side (a *chplan.StructuralJoin) arises at the
//     OUTER level of a left-associative chain `A>>B>>C`, whose left side is
//     itself a StructuralJoin. Prefiltering there would re-execute the inner
//     closure inside the candidate subquery — doubling the work. Only the
//     innermost level, where both sides are Filter(Scan), gets the prefilter.
func candidatePrefilterEligible(relation chplan.StructuralOp, left, right chplan.Node) bool {
	switch relation {
	case chplan.StructuralDescendant, chplan.StructuralAncestor:
	default:
		return false
	}
	return isCheapSelectiveLeaf(left) && isCheapSelectiveLeaf(right)
}

// isCheapSelectiveLeaf reports whether n is a cheap, selective spans leaf: a
// Filter directly over a Scan whose predicate is a real matcher (not nil, not
// a bare constant boolean). A bare Scan (`{}`), a nested-set-annotated scan, a
// set operation, or a structural join all return false — they are either dense
// or derived, and the candidate prefilter must not fire on them (see
// candidatePrefilterEligible for why).
func isCheapSelectiveLeaf(n chplan.Node) bool {
	f, ok := n.(*chplan.Filter)
	if !ok {
		return false
	}
	if _, ok := f.Input.(*chplan.Scan); !ok {
		return false
	}
	switch f.Predicate.(type) {
	case nil, *chplan.LitBool:
		// A missing or constant-boolean predicate is not selective.
		return false
	}
	return true
}

// structuralExtraProjectionColumns returns the non-key column list the
// structural-join wrap subquery must expose as bare-name aliases so the
// Tempo API-layer wrap projection (rQualifiedSampleProjections in
// internal/api/tempo/handler.go) can reference them without the
// `Unknown identifier 'SpanName' in scope` CH 25.8 analyzer rejection
// exposed by tempo compat run 26098988786.
//
// The list mirrors the schema columns the canonical/sample wrap
// projections AND a downstream `| select(...)` projection can read:
// the original envelope four (SpanName, Duration, Timestamp,
// ResourceAttributes) plus the columns select() lowers intrinsics and
// span attributes to (SpanAttributes, StatusCode, StatusMessage,
// SpanKind, ScopeName, ScopeVersion) — `{A} >> {B} | select(status)`
// otherwise dies at execution with `Unknown identifier 'StatusCode'`.
// Adding a column the wrap projection reads goes through this helper
// so the Tempo handler stays the source of truth for "what the search
// envelope needs". alignUnionArms reuses the same list so mixed
// structural/plain `||` arms line up positionally.
// structuralExtraProjectionColumnCount is the number of candidate
// columns the loop below iterates — the exact pre-size for cols.
const structuralExtraProjectionColumnCount = 10

func structuralExtraProjectionColumns(s schema.Traces) []string {
	cols := make([]string, 0, structuralExtraProjectionColumnCount)
	for _, col := range []string{
		s.SpanNameColumn,
		s.DurationColumn,
		s.TimestampColumn,
		s.ResourceAttributesColumn,
		s.AttributesColumn,
		s.StatusCodeColumn,
		s.StatusMessageColumn,
		s.SpanKindColumn,
		s.ScopeNameColumn,
		s.ScopeVersionColumn,
	} {
		if col != "" {
			cols = append(cols, col)
		}
	}
	return cols
}

// alignUnionArms gives both `||` arms the same positional column
// shape. A StructuralJoin arm exposes the narrow span envelope —
// (TraceID, SpanID, ParentSpanID) + structuralExtraProjectionColumns,
// in that order (see chsql.structuralProjectionFrags) — while plain
// Filter/Scan arms expose every table column via `SELECT *`. When the
// two shapes mix, the wide arm is wrapped in a Project emitting
// exactly the narrow list so ClickHouse's positional UNION matches
// column-for-column. Same-shape pairs pass through untouched (two wide
// arms are deduped on span identity like any other pair).
func alignUnionArms(left, right chplan.Node, s schema.Traces) (chplan.Node, chplan.Node) {
	ln, rn := isNarrowSpanArm(left, s), isNarrowSpanArm(right, s)
	switch {
	case ln && !rn:
		return left, narrowSpanProjection(right, s)
	case !ln && rn:
		return narrowSpanProjection(left, s), right
	default:
		return left, right
	}
}

// isNarrowSpanArm reports whether n's output is the narrow span
// envelope rather than the full `SELECT *` table shape. SetOperation
// output mirrors its arms (alignUnionArms keeps them consistent, and
// the intersect emitter projects L.*), so recurse left. A parenthesised
// pipeline operand can end in a Project of its own (a stage's span rows),
// so only the projection's exact output shape counts, not every Project.
func isNarrowSpanArm(n chplan.Node, s schema.Traces) bool {
	switch v := n.(type) {
	case *chplan.StructuralJoin:
		return true
	case *chplan.Project:
		return isNarrowSpanProjection(v, s)
	case *chplan.SetOperation:
		return isNarrowSpanArm(v.Left, s)
	}
	return false
}

// isNarrowSpanProjection identifies only the projection generated by
// narrowSpanProjection, never any other Project an operand's rows end in.
func isNarrowSpanProjection(p *chplan.Project, s schema.Traces) bool {
	if len(p.Replacements) != 0 {
		return false
	}
	want := append(
		[]string{s.TraceIDColumn, s.SpanIDColumn, s.ParentSpanIDColumn},
		structuralExtraProjectionColumns(s)...,
	)
	if len(p.Projections) != len(want) {
		return false
	}
	for i, projection := range p.Projections {
		column, ok := projection.Expr.(*chplan.ColumnRef)
		if !ok || projection.Alias != "" || column.Name != want[i] {
			return false
		}
	}
	return true
}

// narrowSpanProjection wraps n in a Project that emits the narrow
// span envelope in the structural-join order: the three join keys
// followed by structuralExtraProjectionColumns.
func narrowSpanProjection(n chplan.Node, s schema.Traces) chplan.Node {
	cols := append(
		[]string{s.TraceIDColumn, s.SpanIDColumn, s.ParentSpanIDColumn},
		structuralExtraProjectionColumns(s)...,
	)
	projections := make([]chplan.Projection, 0, len(cols))
	for _, col := range cols {
		projections = append(projections, chplan.Projection{Expr: &chplan.ColumnRef{Name: col}})
	}
	return &chplan.Project{Input: n, Projections: projections}
}

// mapSetOp identifies the TraceQL operators that lower to a
// chplan.SetOperation. Returns ok=false for non-set operators so the
// caller falls back to structural-relation handling.
func mapSetOp(op traceql.Operator) (chplan.SetOp, bool) {
	switch op {
	case traceql.OpSpansetAnd:
		return chplan.SetIntersect, true
	case traceql.OpSpansetUnion:
		return chplan.SetUnion, true
	}
	return "", false
}

// lowerSpansetExpr lowers a TraceQL SpansetExpression (the LHS/RHS of
// a SpansetOperation). Handles SpansetFilter and nested SpansetOperation
// — the nested case is what makes multi-hop chains (`A > B > C`) and
// mixed direct/recursive chains (`A > B >> C`) work without any
// dedicated lowering pass. Every operand is evaluated over src.
func lowerSpansetExpr(e traceql.SpansetExpression, src spansetSource, s schema.Traces) (spansetOperand, error) {
	switch v := e.(type) {
	case *traceql.SpansetFilter:
		node, err := lowerSpansetFilter(v, src, s)
		return spansetOperand{spans: node}, err
	case *traceql.SpansetOperation:
		return lowerSpansetOperation(v, src, s)
	case traceql.SpansetOperation:
		return lowerSpansetOperation(&v, src, s)
	case *traceql.Pipeline:
		return lowerSpansetOperand(*v, s)
	case traceql.Pipeline:
		return lowerSpansetOperand(v, s)
	}
	return spansetOperand{}, fmt.Errorf("traceql: spanset expression %T is unsupported", e)
}

// lowerSpansetOperand lowers a parenthesised sub-pipeline operand of a
// spanset operation (`({…} | count() > 1) || ({…})`) to the spans of the
// spansets its last stage returns — every operator downstream of here
// combines spans, not per-trace or per-group rows. See spanGranularOperand
// for the Tempo semantics that fixes.
//
// The grammar admits a parenthesised pipeline operand only in a pipeline's
// first stage, and no spanset filter or spanset operation after another stage
// inside it, so the operand reads the spans table and fetchDependent is moot.
func lowerSpansetOperand(p traceql.Pipeline, s schema.Traces) (spansetOperand, error) {
	stage, err := lowerPipeline(p, tableSource(s), false, s)
	if err != nil {
		return spansetOperand{}, err
	}
	return spansetOperand{spans: stage.spans, groupKeys: stage.groupKeys}, nil
}

// mapStructuralOp translates Tempo's structural Operator enum to the
// chplan.StructuralOp this emitter understands. Covers the positive
// relations (`>` / `<` / `>>` / `<<` / `~`), their negated variants
// (`!>` / `!<` / `!>>` / `!<<` / `!~`), and the union-prefixed
// variants (`&>` / `&<` / `&>>` / `&<<` / `&~`). The negated forms
// lower to the same StructuralJoin shape with a `Not…` Op constant;
// the emitter renders the negated relation (a LEFT ANTI JOIN, or for
// `!~` the per-parent sibling aggregate). The
// union forms lower to a `Union…` Op constant; the emitter emits the
// positive relation twice (once projecting each side) glued with a
// UNION ALL deduped on span identity.
func mapStructuralOp(op traceql.Operator) (chplan.StructuralOp, error) {
	switch op {
	case traceql.OpSpansetChild:
		return chplan.StructuralChild, nil
	case traceql.OpSpansetParent:
		return chplan.StructuralParent, nil
	case traceql.OpSpansetDescendant:
		return chplan.StructuralDescendant, nil
	case traceql.OpSpansetAncestor:
		return chplan.StructuralAncestor, nil
	case traceql.OpSpansetSibling:
		return chplan.StructuralSibling, nil
	case traceql.OpSpansetNotChild:
		return chplan.StructuralNotChild, nil
	case traceql.OpSpansetNotParent:
		return chplan.StructuralNotParent, nil
	case traceql.OpSpansetNotDescendant:
		return chplan.StructuralNotDescendant, nil
	case traceql.OpSpansetNotAncestor:
		return chplan.StructuralNotAncestor, nil
	case traceql.OpSpansetNotSibling:
		return chplan.StructuralNotSibling, nil
	case traceql.OpSpansetUnionChild:
		return chplan.StructuralUnionChild, nil
	case traceql.OpSpansetUnionParent:
		return chplan.StructuralUnionParent, nil
	case traceql.OpSpansetUnionDescendant:
		return chplan.StructuralUnionDescendant, nil
	case traceql.OpSpansetUnionAncestor:
		return chplan.StructuralUnionAncestor, nil
	case traceql.OpSpansetUnionSibling:
		return chplan.StructuralUnionSibling, nil
	}
	return "", fmt.Errorf("traceql: spanset op %s is not a structural relation", op)
}

// spansetSource is what a spanset expression is evaluated over: the span
// rows its filters read, and the position its filters' predicates take
// (lowerBooleanFieldExpr).
type spansetSource struct {
	rows chplan.Node
	// notCtx is notContextTop for a pipeline's first element, whose NOT and
	// OR rules model the spans reference Tempo's fetch layer returns, and
	// notContextValue after another stage, where each span the stage before
	// returned is evaluated as FieldExpression.execute does. The two agree on
	// every filter lowerSpansetStage accepts (readsFetchLayer).
	notCtx notContext
}

// tableSource is the source of a pipeline's first element: the spans table.
func tableSource(s schema.Traces) spansetSource {
	return spansetSource{rows: SpanScan(s), notCtx: notContextTop}
}

// lowerSpansetFilter turns `{ <field-expr> }` into a Filter over a copy of
// src's span rows: the spans table for a pipeline's own first element, and
// the spans of the spansets the stage before returned for a filter after
// another stage (lowerSpansetStage). The field expression is lowered by
// spansetFilterPredicate.
func lowerSpansetFilter(f *traceql.SpansetFilter, src spansetSource, s schema.Traces) (chplan.Node, error) {
	pred, err := spansetFilterPredicate(f, src, s)
	if err != nil {
		return nil, err
	}
	input := chplan.CloneNode(src.rows)
	// A position-dependent nested-set comparison
	// (`nestedSetParent = 5`, `nestedSetLeft > 0`, …) lowers to a
	// reference against a synthetic NestedSet*Column; back it with the
	// recursive-numbering annotation pass so the column resolves to the
	// real per-span position rather than an unknown identifier.
	if predicateUsesNestedSetColumns(pred) {
		input = annotateNestedSet(input, s)
	}
	if pred == nil {
		return input, nil
	}
	return traceScopedFilter(input, pred, s), nil
}

// spansetFilterPredicate lowers f's field expression into a chplan.Expr
// predicate over src's rows, in src's position, reading only the
// materialized columns those rows carry (materializedCarriedBy).
func spansetFilterPredicate(f *traceql.SpansetFilter, src spansetSource, s schema.Traces) (chplan.Expr, error) {
	return lowerBooleanFieldExpr(f.Expression, materializedCarriedBy(src.rows.RowType(), s), src.notCtx)
}

// uncarriedSpanColumns returns the spans-table columns pred reads that rows of
// type row do not carry: on a closed row type, the narrow span envelope
// (structuralExtraProjectionColumns), the columns it does not name, such as
// the Nested sub-column an event or link condition reads (a
// chplan.NestedArrayExists names it by its parts). The synthetic columns a
// filter provides for itself, the nested-set numbering (annotateNestedSet)
// and the trace-scoped lookups (traceScopedFilter), are left out, as is a
// lambda's parameter.
func uncarriedSpanColumns(pred chplan.Expr, row chplan.Schema) []string {
	if row.Open {
		return nil
	}
	var cols []string
	params := map[string]bool{}
	carry := func(name string) {
		if _, has := row.ByName(name); !has && !slices.Contains(cols, name) {
			cols = append(cols, name)
		}
	}
	chplan.InspectExpr(pred, func(e chplan.Expr) bool {
		switch v := e.(type) {
		case *chplan.Lambda:
			for _, p := range v.Params {
				params[p] = true
			}
		case *chplan.NestedArrayExists:
			carry(v.Column + "." + v.SubField)
		case *chplan.ColumnRef:
			if !params[v.Name] && !predicateUsesNestedSetColumns(v) && len(traceScopedLookupsRead(v)) == 0 {
				carry(v.Name)
			}
		}
		return true
	})
	return cols
}

// predicateUsesNestedSetColumns reports whether expr references any of
// the synthetic nested-set columns the annotation pass materialises —
// the signal lowerSpansetFilter uses to decide whether to wrap the scan
// in a NestedSetAnnotate.
func predicateUsesNestedSetColumns(expr chplan.Expr) bool {
	switch v := expr.(type) {
	case nil:
		return false
	case *chplan.ColumnRef:
		switch v.Name {
		case chplan.NestedSetLeftColumn, chplan.NestedSetRightColumn, chplan.NestedSetParentColumn:
			return true
		}
		return false
	case *chplan.Binary:
		return predicateUsesNestedSetColumns(v.Left) || predicateUsesNestedSetColumns(v.Right)
	case *chplan.FuncCall:
		return slices.ContainsFunc(v.Args, predicateUsesNestedSetColumns)
	case *chplan.FieldAccess:
		return predicateUsesNestedSetColumns(v.Source)
	}
	return false
}

// lowerFieldExpr recursively translates a TraceQL FieldExpression into
// a chplan.Expr. Handles BinaryOperation (= / != / </ <= / > / >= /
// =~ / !~ / + / - / etc.), Attribute (dotted paths), Static (typed
// literal).
//
// A trace-scoped intrinsic in a row position — a bare value, arithmetic, a
// comparison against a span operand — lowers to the per-trace lookup column
// of its trace (lowerAttributeValue, traceScopedRowExpr). Every caller joins
// the lookups the lowered expression reads onto the span rows: a spanset
// filter's predicate through traceScopedFilter, and a `by()` key, an
// aggregate argument and a compare() selection through
// withTraceScopedValues.
func lowerFieldExpr(e traceql.FieldExpression, s schema.Traces) (chplan.Expr, error) {
	return lowerFieldExprAt(e, s, false)
}

// lowerValueFieldExpr lowers e in a value position outside any spanset filter
// — a by() key — where reference Tempo evaluates every operator span by span
// (FieldExpression.execute): each NOT in e, however deep, is the negation of
// its operand (notContextValue), never the spanset filter's folding.
func lowerValueFieldExpr(e traceql.FieldExpression, s schema.Traces) (chplan.Expr, error) {
	return lowerFieldExprAt(e, s, true)
}

// lowerValueBoolean lowers a comparison or logical operation in a value
// position to its boolean, false wherever SQL would answer NULL. Reference
// Tempo's BinaryOperation.execute answers StaticFalse, never nil, when an
// operand is nil or of a type the operator rejects (an absent attribute
// compared with `>`, arithmetic over one), so a by() key over such a span
// groups it with the false spans and labels it false.
func lowerValueBoolean(b *traceql.BinaryOperation, s schema.Traces) (chplan.Expr, error) {
	cmp, err := lowerBinaryOperation(b, s, true)
	if err != nil {
		return nil, err
	}
	return &chplan.FuncCall{Fn: chplan.FnIfNull, Args: []chplan.Expr{cmp, &chplan.LitBool{V: false}}}, nil
}

// nullOperandModulo makes a value-position modulo NULL when an operand is
// NULL, as every other arithmetic operator is in SQL. The emitter computes `%`
// as Go's math.Mod and reads a NULL operand as NaN, but over an absent
// attribute reference Tempo's BinaryOperation.execute answers false rather
// than NaN, which the search envelope renders for a NULL number. Multiplying
// by nullIf(<both operands present>, false) keeps the result exact when both
// are present and turns it NULL otherwise. Any other expression is returned
// unchanged.
func nullOperandModulo(e chplan.Expr) chplan.Expr {
	mod, ok := e.(*chplan.Binary)
	if !ok || mod.Op != chplan.OpMod {
		return e
	}
	present := &chplan.Binary{
		Op:    chplan.OpAnd,
		Left:  &chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{chplan.CloneExpr(mod.Left)}},
		Right: &chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{chplan.CloneExpr(mod.Right)}},
	}
	return &chplan.Binary{
		Op:    chplan.OpMul,
		Left:  mod,
		Right: &chplan.FuncCall{Fn: chplan.FnNullIf, Args: []chplan.Expr{present, &chplan.LitBool{V: false}}},
	}
}

// isArithmeticTraceQLOp reports whether op computes a number rather than a boolean.
func isArithmeticTraceQLOp(op traceql.Operator) bool {
	switch op {
	case traceql.OpAdd, traceql.OpSub, traceql.OpMult, traceql.OpDiv, traceql.OpMod, traceql.OpPower:
		return true
	}
	return false
}

// lowerFieldExprAt is lowerFieldExpr, or lowerValueFieldExpr when value.
func lowerFieldExprAt(e traceql.FieldExpression, s schema.Traces, value bool) (chplan.Expr, error) {
	// This generic dispatch only ever sees a NOT node inside a spanset filter
	// for value (non-boolean) positions, where TraceQL's grammar does not
	// actually allow `!(...)` — lowerBooleanFieldExpr intercepts every legal
	// NOT position (top-level, AND/OR operand) before falling through here.
	// notContextOrOperand is the conservative choice for that path: it folds
	// a stray NOT to constant-false rather than constant-true.
	notCtx := notContextOrOperand
	if value {
		notCtx = notContextValue
	}
	switch v := e.(type) {
	case *traceql.BinaryOperation:
		if value && !isArithmeticTraceQLOp(v.Op) {
			return lowerValueBoolean(v, s)
		}
		expr, err := lowerBinaryOperation(v, s, value)
		if err != nil || !value {
			return expr, err
		}
		return nullOperandModulo(expr), nil
	case *traceql.UnaryOperation:
		return lowerUnaryOperation(*v, s, notCtx)
	case traceql.UnaryOperation:
		return lowerUnaryOperation(v, s, notCtx)
	case *traceql.Attribute:
		return lowerAttributeValue(*v, s)
	case traceql.Attribute:
		return lowerAttributeValue(v, s)
	case *traceql.Static:
		return lowerStatic(*v)
	case traceql.Static:
		return lowerStatic(v)
	}
	return nil, fmt.Errorf("traceql: field expression %T is unsupported", e)
}

// lowerBooleanFieldExpr is lowerFieldExpr for the three positions a
// FieldExpression is required to yield a BOOLEAN chplan.Expr: a spanset
// filter's whole predicate (lowerSpansetFilter), an AND/OR operand
// (lowerBinaryOperation), and a logical-NOT operand (lowerUnaryNot).
//
// A bare attribute there reads as its boolean value (lowerAttributeIs):
// `{ span.flag }` is `{ span.flag = true }`.
//
// Those are also the only positions where a bare `parent` (IntrinsicParent)
// means TraceQL's "this span has a parent" boolean — ast.Attribute's own
// impliedType() marks IntrinsicParent TypeNil (unlike every other backed
// intrinsic, which has a real scalar type) precisely because it has no
// value-position identity of its own; `parent = "<hex span id>"` is a
// perfectly ordinary comparison against the raw ParentSpanId string
// (span:parentID / IntrinsicParentID is the separate, TypeString intrinsic
// for that value, but reference Tempo also accepts bare `parent` compared to
// a literal) and must keep lowering to the bare column through the generic
// lowerFieldExpr path — only the boolean position needs the rewrite.
// ParentSpanId is a real ClickHouse String column, and a bare String
// reference is not a valid boolean filter predicate — ClickHouse rejects it
// with ILLEGAL_TYPE_OF_COLUMN_FOR_FILTER ("Invalid type for filter") — so
// synthesise the presence check instead of a bare ColumnRef: the negation of
// ParentlessCond, as rootnessReduction's for the related nestedSetParent
// root-ness reduction.
//
// ctx identifies e's position in the spanset filter's boolean-expression
// tree — see notContext — which determines how a NOT node found at (or
// under) e resolves reference Tempo's evaluation quirks; see
// lowerUnaryNot's doc comment.
func lowerBooleanFieldExpr(e traceql.FieldExpression, s schema.Traces, ctx notContext) (chplan.Expr, error) {
	if attr, ok := fieldExprAttribute(e); ok && attr.Intrinsic == traceql.IntrinsicParent {
		return parentlessIn(s.ParentSpanIDColumn, true), nil
	}
	if attr, ok := booleanReadAttribute(e); ok {
		return lowerAttributeIs(attr, true, s)
	}
	if u, ok := asUnaryOperation(e); ok && u.Op == traceql.OpNot {
		return lowerUnaryNot(u, s, ctx)
	}
	if b, ok := e.(*traceql.BinaryOperation); ok && b.Op == traceql.OpOr && ctx == notContextTop {
		return lowerTopLevelOr(b, s)
	}
	return lowerFieldExprAt(e, s, ctx == notContextValue)
}

// notContext identifies where a `!(...)` unary-NOT node sits in the
// spanset filter's boolean-expression tree. Reference Tempo's `/api/search`
// evaluates a NOT node differently depending on this position — see
// lowerUnaryNot's doc comment for the reference-probed rationale behind
// each case.
type notContext int

const (
	// notContextTop is the entire spanset filter predicate. A NOT there
	// over a span-referencing expression is constant-false unless doubly
	// negated (issue #1712); a NOT over a span-free expression is
	// evaluated.
	notContextTop notContext = iota
	// notContextAndOperand is a direct operand of a logical AND.
	notContextAndOperand
	// notContextOrOperand is a direct operand of a logical OR.
	notContextOrOperand
	// notContextValue is a value position outside any spanset filter: a
	// by() key or another expression Tempo evaluates span by span
	// (UnaryOperation.execute), where a NOT is always the negation of its
	// operand.
	notContextValue
)

// lowerUnaryOperation handles the unary FieldExpression forms.
//
// `<attr> != nil` and `nil != <attr>` parse to UnaryOperation{OpExists}
// and `<attr> = nil` / `nil = <attr>` to UnaryOperation{OpNotExists}
// (the grammar rewrites the nil comparison — see upstream expr.y).
// Grafana's first-party Traces Drilldown app (preinstalled since
// Grafana 12.x) appends `&& <groupBy> != nil` to EVERY breakdown
// query — including intrinsic group-bys like
// `{nestedSetParent<0 && true && kind != nil} | rate() by(kind)` —
// so both the attribute and the intrinsic existence forms are
// load-bearing shapes.
//
// Reference semantics (grafana/tempo pkg/traceql, the AGPL upstream
// cerberus reimplements clean-room — test-only oracle, never linked):
//
//   - `x != nil` (OpExists) evaluates to `static.Type != TypeNil`
//     after executing x against the span (ast_execute.go). Intrinsic
//     columns are required parquet fields (vparquet4 schema.go: Kind,
//     StatusCode, Name, DurationNano, …) and the vparquet4 span
//     collector adds the intrinsic static unconditionally — even
//     kind=SPAN_KIND_UNSPECIFIED becomes a non-nil TypeKind static
//     (block_traceql.go spanCollector). So `<intrinsic> != nil`
//     matches EVERY span — it is a constant TRUE, not an
//     enum-zero/empty-string check. OTel-CH mirrors this exactly:
//     every intrinsic column is always present.
//   - `<intrinsic> = nil` (OpNotExists) is rejected by reference
//     validation: "X = nil is not valid because intrinsics cannot be
//     nil" (ast_validate.go UnaryOperation.validate), double-enforced
//     by vparquet4 checkConditions. Same for `resource.service.name
//     = nil`.
//   - `<span|resource attr> != nil` ≡ the attribute key exists on the
//     span — `mapContains(<carrier>, '<key>')`; `= nil` is the
//     negation (missing attributes surface as the nil sentinel the
//     OpNotExists branch matches — ast_execute.go + vparquet4
//     collectors).
//   - `<event.|link. attr> != nil` ≡ at least one event/link carries
//     the key (event attrs resolve per fetched Nested element);
//     `= nil` ≡ at least one event/link element LACKS the key (the
//     collectors surface fetched-but-null per-element attribute cells
//     as the matchable nil sentinel; spans with no elements at all
//     execute to StaticNil, which OpNotExists does NOT match —
//     Static.Equals is false when either side is TypeNil).
//   - Nested intrinsics (event:name / event:timeSinceStart /
//     link:traceID / link:spanID) `!= nil` ≡ the span has at least
//     one event/link: the sub-fields are required within each
//     element, so any element answers the probe.
//   - `childCount` has no OTel-CH carrier, so it is absent from every
//     span: `!= nil` folds to constant-false, the same answer the
//     comparison path already gives `{ childCount > 2 }` via
//     [attributeHasNoBacking]. `= nil` is rejected by the OpNotExists
//     guard that covers every intrinsic (upstream ast_validate.go:
//     "intrinsics cannot be = nil"), not by anything childCount-specific.
func lowerUnaryOperation(u traceql.UnaryOperation, s schema.Traces, ctx notContext) (chplan.Expr, error) {
	switch u.Op {
	case traceql.OpExists, traceql.OpNotExists:
		attr, ok := fieldExprAttribute(u.Expression)
		if !ok {
			// A nil comparison whose operand is a compound expression
			// (arithmetic like `(span.a + 1) != nil`, a bare literal,
			// etc.) rather than a bare attribute. Reference Tempo accepts
			// it: the inner expression always executes to a non-nil Static
			// (a number when the attributes resolve, or StaticFalse via
			// the comparableWith guard when one is absent — both
			// non-nil), so `!= nil` (OpExists) is constant-true and
			// `= nil` (OpNotExists) constant-false for every span. Fold to
			// a constant rather than rejecting.
			return &chplan.LitBool{V: u.Op == traceql.OpExists}, nil
		}
		return lowerNilComparison(u.Op, attr, s)
	case traceql.OpNot:
		return lowerUnaryNot(u, s, ctx)
	case traceql.OpSub:
		return lowerUnaryMinus(u, s)
	}
	return nil, fmt.Errorf("traceql: unary operator %s is unsupported", u.Op)
}

// lowerUnaryMinus lowers the arithmetic negation `-<numeric-expr>`
// (UnaryOperation{OpSub}) — e.g. `{ -span.foo > 0 }`,
// `{ -(span.a + span.b) = -5 }`, `{ -span.duration < 0ns }`.
//
// Reference semantics (grafana/tempo pkg/traceql ast_execute.go
// UnaryOperation.execute, OpSub branch — the AGPL upstream cerberus
// reimplements clean-room, test-only oracle, never linked): the operand executes to a
// Static; if its type is not numeric (int / float / duration) the
// reference returns an error, otherwise it returns `-1 * n` preserving
// the operand's numeric type (NewStaticInt / NewStaticFloat /
// NewStaticDuration). The parser AST-rewrites a unary minus over a
// constant operand into a folded negative Static (newUnaryOperation's
// `!referencesSpan()` simplification), so a UnaryOperation{OpSub} that
// survives to lowering always references a span — its operand is an
// attribute (or arithmetic over attributes), never a bare literal.
//
// We mirror reference `-1 * n` as `0 - <operand>`: a Binary{OpSub} with
// a zero-int left arm. This reuses the existing numeric-coercion path —
// the operand's FieldAccess children are wrapped in toFloat64OrNull by
// coerceFieldAccess so the Map(String,String) subscript computes as a
// number server-side, with absent/non-numeric values folding to NULL
// exactly as the binary-arithmetic path does. The enclosing comparison
// (or outer arithmetic) then coerces the whole `0 - operand` Binary via
// coerceNumericFieldAccess, so duration/int/float operands all land as
// Float64 — numerically identical to reference's typed negation for the
// comparisons TraceQL allows (`<neg-expr> <op> <numeric-literal>`).
func lowerUnaryMinus(u traceql.UnaryOperation, s schema.Traces) (chplan.Expr, error) {
	operand, err := lowerFieldExpr(u.Expression, s)
	if err != nil {
		return nil, err
	}
	return &chplan.Binary{
		Op:    chplan.OpSub,
		Left:  &chplan.LitInt{V: 0},
		Right: coerceFieldAccess(operand),
	}, nil
}

// lowerUnaryNot lowers the boolean negation `!( <bool-expr> )`.
//
// Reference Tempo's `/api/search` evaluates this shape in a spanset filter
// four DIFFERENT ways, depending on the operand and on ctx; in a value
// position (rule 5) it always negates. Rules 1, 3 and 4 were pinned
// by differential probing against the instance and fixture the
// compatibility/tempo harness uses (issues #1711/#1712); rule 2 is pinned by
// that harness's corpus cases static_bool_and_not_static,
// static_bool_and_not_static_false, static_bool_top_not_static and
// static_bool_nested_or_not_static:
//
//  1. Double negation always cancels, regardless of ctx: `!(!(x))`
//     evaluates exactly like `x` on its own. This is checked first and
//     unconditionally, before any of the position-specific rules below —
//     `!(!(!(!(kind = server))))` still cancels down to `kind = server`.
//
//  2. <expr> references no span field (a comparison between two statics,
//     such as `("test" = "test")`): reference evaluates the NOT. Its parser
//     folds a span-free expression to a Static before execution
//     (pkg/traceql/ast.go newBinaryOperation / newUnaryOperation), so the
//     NOT never reaches the fetch layer whose behaviour the two rules below
//     reproduce. Cerberus lowers it to SQL `not(<inner>)`, which ClickHouse
//     evaluates to the same constant — `{ ("test" = "test") &&
//     !("test" = "test") }` matches no span, and `{ !("a" = "b") }`
//     matches every span. An operand of the filter's top-level OR beside a
//     span-referencing operand is the exception: there the Static's answer
//     depends on the spans Tempo's fetch layer returns, and
//     withoutFetchlessOrOperands or lowerTopLevelOr drops it before this
//     function sees it.
//
//  3. notContextTop — the NOT node IS the entire spanset filter
//     predicate (`{ !(<expr>) }`, nothing else in the `{ }`): reference
//     matches ZERO traces, regardless of what <expr> is (a single
//     comparison, a satisfiable AND, or a satisfiable OR).
//
//  4. notContextAndOperand / notContextOrOperand — the NOT node is a
//     direct operand of a logical AND/OR, and <expr> (after the double-
//     negation check above) is a single comparison (NOT itself a
//     compound AND/OR): reference silently drops the NOT operand,
//     behaving as if it were that combinator's identity element —
//     `x && !(<comparison>)` ≡ `x`, `x || !(<comparison>)` ≡ `x`. See
//     test/spec/traceql/unary_not_or_composition.txtar (an OR-operand
//     case) for a fixture pin of this behaviour.
//
//  5. notContextValue — the NOT sits in a value position outside any
//     spanset filter, such as a by() key: Tempo's GroupOperation runs
//     UnaryOperation.execute span by span, which negates its operand, so
//     rules 2-4 never apply and negateValue lowers the negation.
//
// Everything else — an AND/OR-operand NOT wrapping a compound (AND/OR)
// sub-expression — is genuinely unresolved: differential probing showed
// reference's behaviour there is data-dependent and does not reduce to a
// single clean rule (e.g. `x && !(a && b)` does not behave as a simple
// identity element the way `x && !(a)` does). No corpus case or fixture
// exercises that shape, so rather than guess and risk shipping a
// confidently-wrong answer, this function falls back to the
// logically-correct translation there: SQL `not(<inner>)` (Tempo's own
// UnaryOperation.execute OpNot semantics), wrapping the recursively
// lowered operand in `chplan.FuncCall{Fn: chplan.FnNot}`.
func lowerUnaryNot(u traceql.UnaryOperation, s schema.Traces, ctx notContext) (chplan.Expr, error) {
	if inner, ok := asUnaryNot(u.Expression); ok {
		// Double negation cancels unconditionally: lower the
		// doubly-wrapped operand as if neither `!` were there, at the
		// SAME ctx (a further NOT inside <inner> re-applies this same
		// rule, still in this position). The NOT operand is a boolean
		// position — same rationale as the AND/OR operand rewrite in
		// lowerBinaryOperation (see lowerBooleanFieldExpr's doc comment):
		// `!(!(parent))` must lower via `ParentSpanId != ""`, not a bare
		// ColumnRef.
		return lowerBooleanFieldExpr(inner, s, ctx)
	}
	if ctx == notContextValue {
		return negateValue(u.Expression, s)
	}
	if !traceql.ReferencesSpan(u.Expression) {
		return negate(u.Expression, s, ctx)
	}
	if ctx == notContextTop {
		return &chplan.LitBool{V: false}, nil
	}
	if !isCompoundBoolean(u.Expression) {
		// notContextAndOperand → true (AND's identity element, so
		// foldTrivialBoolConjunct collapses `x && true` to `x`);
		// notContextOrOperand → false (OR's identity element, collapsing
		// `x || false` to `x`).
		return &chplan.LitBool{V: ctx == notContextAndOperand}, nil
	}
	return negate(u.Expression, s, ctx)
}

// negate lowers e at ctx and wraps it in SQL `not(...)`: the logically
// correct translation of `!(e)`, Tempo's own UnaryOperation.execute OpNot.
func negate(e traceql.FieldExpression, s schema.Traces, ctx notContext) (chplan.Expr, error) {
	inner, err := lowerBooleanFieldExpr(e, s, ctx)
	if err != nil {
		return nil, err
	}
	return &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{inner}}, nil
}

// negateValue lowers `!(e)` in a value position (notContextValue): the
// negation of e, as Tempo's UnaryOperation.execute computes it span by span.
// A bare attribute operand is read as a boolean, and a span on which it is
// not one fails the query (negateAttributeValue).
func negateValue(e traceql.FieldExpression, s schema.Traces) (chplan.Expr, error) {
	if attr, ok := booleanReadAttribute(e); ok {
		return negateAttributeValue(attr, s)
	}
	return negate(e, s, notContextValue)
}

// lowerTopLevelOr lowers an OR that is the whole spanset filter predicate and
// references a span, with each span-free NOT operand that rule 4 of
// lowerUnaryNot drops (orIdentityNot) dropped as OR's identity element.
//
// It applies where withoutFetchlessOrOperands keeps the span-free operands,
// and it gives the filter the lowering v1.24.0 gave it. Reference Tempo's
// parser folds every span-free NOT to a Static `true`, whose answer there
// depends on the spans the rest of the query fetches: beside a trace-scoped
// condition Tempo fetches every span, so evaluating the operand is its
// answer, and beside a compound operand neither lowering is (#4402). A
// span-free operand that is not such a NOT keeps its evaluated lowering, so
// `{ (A && B) || !false }` and `{ (A && B) || !("a" = "b") }` answer
// differently, where Tempo answers both alike (#4402). An OR that references
// no span is a Static in reference and is evaluated whole. The remaining
// operands lower exactly as they would inside the OR, as OR operands.
func lowerTopLevelOr(b *traceql.BinaryOperation, s schema.Traces) (chplan.Expr, error) {
	if !traceql.ReferencesSpan(b) {
		return lowerFieldExpr(b, s)
	}
	operands := orChainOperands(b)
	kept := slices.DeleteFunc(slices.Clone(operands), func(e traceql.FieldExpression) bool {
		return !traceql.ReferencesSpan(e) && orIdentityNot(e)
	})
	if len(kept) == len(operands) {
		return lowerFieldExpr(b, s)
	}
	return lowerBooleanFieldExpr(orOf(kept), s, notContextOrOperand)
}

// orIdentityNot reports whether rule 4 of lowerUnaryNot, as v1.24.0 applied
// it to every OR operand, lowers e as OR's identity element: e is a NOT that
// remains after pairs of NOTs cancel (rule 1), over an operand that is not
// itself a logical AND or OR. A double negation lowers as its operand, and a
// NOT over a compound operand is evaluated.
func orIdentityNot(e traceql.FieldExpression) bool {
	operand, ok := asUnaryNot(e)
	if !ok {
		return false
	}
	if inner, ok := asUnaryNot(operand); ok {
		return orIdentityNot(inner)
	}
	return !isCompoundBoolean(operand)
}

// orOf joins operands, of which there is at least one, into a left-deep
// logical OR chain.
func orOf(operands []traceql.FieldExpression) traceql.FieldExpression {
	pred := operands[0]
	for _, e := range operands[1:] {
		pred = &traceql.BinaryOperation{Op: traceql.OpOr, LHS: pred, RHS: e}
	}
	return pred
}

// orChainOperands flattens the logical OR tree rooted at b into its
// non-OR operands, left to right.
func orChainOperands(b *traceql.BinaryOperation) []traceql.FieldExpression {
	var out []traceql.FieldExpression
	for _, e := range []traceql.FieldExpression{b.LHS, b.RHS} {
		if inner, ok := e.(*traceql.BinaryOperation); ok && inner.Op == traceql.OpOr {
			out = append(out, orChainOperands(inner)...)
			continue
		}
		out = append(out, e)
	}
	return out
}

// singleFetchCondition reports whether e hands reference Tempo's fetch layer
// exactly one span-level condition that selects the spans e matches: an
// existence test on an attribute, or a boolean comparison between an
// attribute and a non-nil static, including the parser's OR folds `IN` and
// regex-match-any (pkg/traceql ast_conditions.go). extractConditions reads
// every other shape with OpNone, or as several conditions.
//
// A static on the left counts only for `=` and `!=`: extractConditions keeps
// the operator as written, so `5 < span.foo` fetches `span.foo < 5`. The
// attribute must be filtered per span (spanFetchAttribute).
func singleFetchCondition(e traceql.FieldExpression) bool {
	if u, ok := asUnaryOperation(e); ok {
		if u.Op != traceql.OpExists && u.Op != traceql.OpNotExists {
			return false
		}
		attr, ok := fieldExprAttribute(u.Expression)
		return ok && spanFetchAttribute(attr)
	}
	b, ok := e.(*traceql.BinaryOperation)
	if !ok {
		return false
	}
	switch b.Op {
	case traceql.OpEqual, traceql.OpNotEqual, traceql.OpRegex, traceql.OpNotRegex,
		traceql.OpGreater, traceql.OpGreaterEqual, traceql.OpLess, traceql.OpLessEqual,
		traceql.OpIn, traceql.OpRegexMatchAny:
	default:
		return false
	}
	attrAndStatic := func(attrSide, staticSide traceql.FieldExpression) bool {
		attr, ok := fieldExprAttribute(attrSide)
		lit, static := fieldExprStatic(staticSide)
		return ok && spanFetchAttribute(attr) && static && !lit.IsNil()
	}
	symmetric := b.Op == traceql.OpEqual || b.Op == traceql.OpNotEqual
	return attrAndStatic(b.LHS, b.RHS) || (symmetric && attrAndStatic(b.RHS, b.LHS))
}

// spanFetchAttribute reports whether reference Tempo's vparquet4 fetch layer
// filters each span by a condition on a: a span, resource or unscoped
// attribute, or a span-level intrinsic (tempodb/encoding/vparquet4
// block_traceql.go categorizeConditions). A trace-scoped condition switches
// span filtering off when AllConditions is false, so the fetch layer returns
// every span (createAllIterator); event, link and instrumentation conditions
// are matched on their own iterators.
func spanFetchAttribute(a traceql.Attribute) bool {
	if a.Intrinsic == traceql.IntrinsicNone {
		switch a.Scope {
		case traceql.AttributeScopeNone, traceql.AttributeScopeSpan, traceql.AttributeScopeResource:
			return true
		}
		return false
	}
	switch a.Intrinsic {
	case traceql.IntrinsicName, traceql.IntrinsicStatus, traceql.IntrinsicStatusMessage,
		traceql.IntrinsicDuration, traceql.IntrinsicKind, traceql.IntrinsicSpanID,
		traceql.IntrinsicParentID, traceql.IntrinsicNestedSetLeft,
		traceql.IntrinsicNestedSetRight, traceql.IntrinsicNestedSetParent:
		return true
	}
	return false
}

// isCompoundBoolean reports whether e is itself a logical AND/OR
// BinaryOperation (either the pointer or value FieldExpression form the
// parser produces) — the distinction lowerUnaryNot needs between "a
// single comparison wrapped by NOT" (reference drops it as the parent
// combinator's identity element) and "a compound AND/OR wrapped by NOT"
// (reference's behaviour there isn't a clean identity rule, so cerberus
// computes the correct answer instead — see lowerUnaryNot's doc comment).
func isCompoundBoolean(e traceql.FieldExpression) bool {
	b, ok := e.(*traceql.BinaryOperation)
	if !ok {
		return false
	}
	return b.Op == traceql.OpAnd || b.Op == traceql.OpOr
}

// asUnaryOperation unwraps e into a UnaryOperation value, handling both
// the pointer and value FieldExpression forms the parser produces (see
// lowerFieldExpr's dual type switch), regardless of operator.
func asUnaryOperation(e traceql.FieldExpression) (traceql.UnaryOperation, bool) {
	switch v := e.(type) {
	case traceql.UnaryOperation:
		return v, true
	case *traceql.UnaryOperation:
		return *v, true
	}
	return traceql.UnaryOperation{}, false
}

// asUnaryNot reports whether e is itself a `!(...)` unary-NOT node and,
// if so, returns its operand.
func asUnaryNot(e traceql.FieldExpression) (traceql.FieldExpression, bool) {
	if u, ok := asUnaryOperation(e); ok && u.Op == traceql.OpNot {
		return u.Expression, true
	}
	return nil, false
}

// lowerNilComparison lowers `<attr> != nil` (OpExists) / `<attr> = nil`
// (OpNotExists) per the reference semantics documented on
// lowerUnaryOperation.
func lowerNilComparison(op traceql.Operator, attr traceql.Attribute, s schema.Traces) (chplan.Expr, error) {
	if attr.Intrinsic != traceql.IntrinsicNone {
		return lowerIntrinsicNilComparison(op, attr, s)
	}
	if op == traceql.OpNotExists &&
		attr.Scope == traceql.AttributeScopeResource && attr.Name == "service.name" {
		// Reference rejection (pkg/traceql/ast_validate.go):
		// resource.service.name is mandatory on every OTLP resource.
		return nil, fmt.Errorf("traceql: %s = nil is not valid because resource.service.name cannot be nil", attr)
	}
	if attr.Scope == traceql.AttributeScopeLink || attr.Scope == traceql.AttributeScopeEvent {
		col, key, ok := nestedAttrTarget(attr, s)
		if !ok {
			return nil, fmt.Errorf("traceql: nil comparison on %s.%s is unsupported — the configured schema has no %s column", attr.Scope, attr.Name, attr.Scope)
		}
		presence := chplan.PresenceHasKey
		if op == traceql.OpNotExists {
			presence = chplan.PresenceLacksKey
		}
		return &chplan.NestedArrayExists{
			Column:   col,
			SubField: nestedAttributes,
			Key:      key,
			Presence: presence,
		}, nil
	}
	carrier := s.AttributesColumn
	switch attr.Scope {
	case traceql.AttributeScopeResource:
		carrier = s.ResourceAttributesColumn
	case traceql.AttributeScopeInstrumentation:
		// The OTel-CH traces schema materialises no scope-attributes map,
		// so a custom instrumentation.<key> is absent from every span.
		// Reference Tempo accepts the existence probe and resolves the
		// absent key to StaticNil: `!= nil` (OpExists) is false for every
		// span, `= nil` (OpNotExists) is true. Mirror that as a constant
		// predicate rather than rejecting (or silently reading
		// SpanAttributes).
		if s.ScopeAttributesColumn == "" {
			return &chplan.LitBool{V: op == traceql.OpNotExists}, nil
		}
		carrier = s.ScopeAttributesColumn
	}
	contains := &chplan.FuncCall{Fn: chplan.FnMapContainsKey, Args: []chplan.Expr{
		&chplan.ColumnRef{Name: carrier},
		&chplan.LitString{V: attr.Name},
	}}
	if op == traceql.OpNotExists {
		return &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{contains}}, nil
	}
	return contains, nil
}

// lowerIntrinsicNilComparison lowers nil comparisons whose subject is
// an intrinsic. See lowerUnaryOperation for the reference-semantics
// derivation of each branch.
func lowerIntrinsicNilComparison(op traceql.Operator, attr traceql.Attribute, s schema.Traces) (chplan.Expr, error) {
	if op == traceql.OpNotExists {
		// Reference rejection (pkg/traceql/ast_validate.go
		// UnaryOperation.validate; vparquet4 checkConditions repeats
		// it at fetch time).
		return nil, fmt.Errorf("traceql: %s = nil is not valid because intrinsics cannot be nil", attr.Intrinsic)
	}
	switch attr.Intrinsic {
	case traceql.IntrinsicChildCount:
		// The OTel-CH span row carries no child count, so the intrinsic
		// is absent from every span — exactly the state
		// [attributeHasNoBacking] already classifies it into for the
		// COMPARISON path, where `{ childCount > 2 }` folds to
		// constant-false. `!= nil` (OpExists) is
		// `static.Type != TypeNil`, which is false for an absent
		// operand, so it folds to the same constant.
		//
		// This arm used to reject instead, on the grounds that reference
		// vparquet4's `checkConditions` errors on any childCount
		// condition. That reasoning is real but it does not single out
		// `!= nil`: it applies to `> 2` identically, so the two arms
		// disagreed about the SAME query family — one 4xx, one
		// 2xx-empty. What settles which way that resolves is where the
		// fetch-time error actually lands: `Engine.ExecuteSearch`
		// (pkg/traceql/engine.go) turns a `util.ErrUnsupported` from the
		// fetcher into an EMPTY SearchResponse and a nil error, so every
		// /api/search caller — querier and live store alike — answers
		// 2xx-empty rather than 4xx. So the 2xx-empty class is the one to
		// be consistent about, and `= nil` stays rejected via the
		// OpNotExists guard above — that rejection is upstream's own
		// validate rule for EVERY intrinsic, not a childCount special
		// case.
		//
		// The surface-parity oracle is NOT evidence here and used to be
		// cited as if it were. That oracle is upstream Parse + Validate
		// (test/surface-parity/traceql.go), which decides ACCEPTANCE and
		// nothing else; it accepts `{ span:childCount > 0 }` and would
		// accept a derived lowering identically, so it can distinguish
		// neither answer from the other. Why the answer is EMPTY rather
		// than derived is [attributeHasNoBacking]'s subject.
		return &chplan.LitBool{V: false}, nil
	case traceql.IntrinsicEventName, traceql.IntrinsicEventTimeSinceStart:
		if s.EventsColumn == "" {
			return nil, fmt.Errorf("traceql: nil comparison on intrinsic %s is unsupported — the configured schema has no events column", attr.Intrinsic)
		}
		// ≥1 event: Events.Name is a required sub-field of every
		// Nested element, so element presence answers the probe.
		return &chplan.NestedArrayExists{
			Column:   s.EventsColumn,
			SubField: eventName,
			Presence: chplan.PresenceHasKey,
		}, nil
	case traceql.IntrinsicLinkTraceID, traceql.IntrinsicLinkSpanID:
		if s.LinksColumn == "" {
			return nil, fmt.Errorf("traceql: nil comparison on intrinsic %s is unsupported — the configured schema has no links column", attr.Intrinsic)
		}
		// ≥1 link, same shape as the event probe.
		return &chplan.NestedArrayExists{
			Column:   s.LinksColumn,
			SubField: linkTraceID,
			Presence: chplan.PresenceHasKey,
		}, nil
	}
	// Every other intrinsic — kind, status, name, duration,
	// statusMessage, trace/span IDs, parent, nested-set positions,
	// trace-scoped values (rootName / rootServiceName /
	// traceDuration), instrumentation:name/version — is an
	// always-present value in reference Tempo (required parquet
	// columns + unconditional collector statics), so the existence
	// probe is TRUE for every span.
	return &chplan.LitBool{V: true}, nil
}

// fieldExprAttribute unwraps a FieldExpression into its Attribute when
// it is a bare attribute reference (pointer or value form).
func fieldExprAttribute(e traceql.FieldExpression) (traceql.Attribute, bool) {
	switch v := e.(type) {
	case *traceql.Attribute:
		if v == nil {
			return traceql.Attribute{}, false
		}
		return *v, true
	case traceql.Attribute:
		return v, true
	}
	return traceql.Attribute{}, false
}

// lowerAttributeValue is lowerAttributeExpr for an attribute in value
// position. A trace-scoped intrinsic (rootName, rootServiceName,
// traceDuration) reads its trace's value from the joined lookup column (see
// lowerFieldExpr), with the value reference Tempo gives a trace without a
// root span; the spans table has no column for it, so the generic lowering
// would read it as the unbacked-intrinsic "".
func lowerAttributeValue(a traceql.Attribute, s schema.Traces) (chplan.Expr, error) {
	if isTraceScopedIntrinsic(a.Intrinsic) {
		column, err := traceScopedLookupColumn(a.Intrinsic)
		if err != nil {
			return nil, err
		}
		return withRootlessDefault(&chplan.ColumnRef{Name: column}), nil
	}
	return lowerAttributeExpr(a, s)
}

// lowerAttributeExpr wraps lowerAttribute with a guard: link- /
// event-scoped attributes can only appear inside a comparison
// (lowerBinaryOperation intercepts them and returns a
// NestedArrayExists). Reaching this path means the attribute is being
// used as a scalar value (e.g. `| select(link.span_id)`) which would
// silently dereference the wrong CH column — error out so the operator
// can surface the gap rather than ship wrong SQL.
func lowerAttributeExpr(a traceql.Attribute, s schema.Traces) (chplan.Expr, error) {
	if a.Scope == traceql.AttributeScopeLink || a.Scope == traceql.AttributeScopeEvent {
		// A bare event-/link-scoped attribute as the whole filter
		// expression (`{ event.name }`) is a truthiness test. Reference
		// Tempo accepts it: the SpansetFilter requires the expression to
		// type to a boolean or attribute (ast_validate.go
		// SpansetFilter.validate), and a bare attribute is matched when it
		// resolves to a non-nil truthy value — for the per-element Nested
		// columns that is "at least one element carries the key". Lower to
		// the same hasKey existence probe `<attr> != nil` produces rather
		// than rejecting.
		col, key, ok := nestedAttrTarget(a, s)
		if !ok {
			return nil, fmt.Errorf("traceql: nil comparison on %s.%s is unsupported — the configured schema has no %s column", a.Scope, a.Name, a.Scope)
		}
		return &chplan.NestedArrayExists{
			Column:   col,
			SubField: nestedAttributes,
			Key:      key,
			Presence: chplan.PresenceHasKey,
		}, nil
	}
	// Comparisons with a top-level nested-set operand are intercepted by
	// lowerNestedSetBinary, but a nested-set intrinsic can also appear below
	// arithmetic (for example `-nestedSetParent = -nestedSetLeft`). Resolve
	// those value positions to the synthetic column as well; the enclosing
	// spanset filter detects the reference and adds NestedSetAnnotate.
	if col, ok := nestedSetColumn(a.Intrinsic); ok {
		return &chplan.ColumnRef{Name: col}, nil
	}
	return lowerAttribute(a, s)
}

// lowerBinaryOperation lowers a binary FieldExpression. value marks a value
// position outside any spanset filter (lowerValueFieldExpr), which every
// operand inherits.
func lowerBinaryOperation(b *traceql.BinaryOperation, s schema.Traces, value bool) (chplan.Expr, error) {
	// `attr = a || attr = b` is folded by the Tempo parser into a single
	// `attr IN [a, b]` BinaryOperation (OpIn / OpNotIn) — Grafana's Traces
	// Drilldown emits this shape for multi-value filters. Intercept it
	// before mapBinaryOp (which has no IN op) and lower to a flat
	// membership test.
	if b.Op == traceql.OpIn || b.Op == traceql.OpNotIn {
		return lowerInOperation(b, s)
	}
	// `attr =~ a || attr =~ b` and `attr !~ a && attr !~ b` are folded by
	// this repo's own parser into a single OpRegexMatchAny / OpRegexMatchNone
	// BinaryOperation (ast/rewrite.go's arrayFoldRules). mapBinaryOp has no
	// entry for either, so before this intercept the fold produced an
	// operator its own lowering rejected — see lowerRegexMatchArray.
	if b.Op == traceql.OpRegexMatchAny || b.Op == traceql.OpRegexMatchNone {
		return lowerRegexMatchArray(b, s)
	}
	op, err := mapBinaryOp(b.Op)
	if err != nil {
		return nil, err
	}
	// Comparisons against a carrier the OTel-CH schema does not
	// materialise (instrumentation-scoped attributes; the per-event
	// intrinsics childCount / event:timeSinceStart) resolve to
	// StaticNil in reference execution, so the comparison is
	// constant-false (the comparableWith guard never matches a nil
	// operand). Reference `/api/search` accepts these — fold them to a
	// constant predicate instead of rejecting. Equality/inequality both
	// collapse to false: `nil = x` and `nil != x` are both StaticFalse
	// upstream.
	if expr, handled := lowerAbsentFieldBinary(b, s); handled {
		return expr, nil
	}
	// Trace-scoped root-identity intrinsics (rootName / rootServiceName
	// / traceDuration, bare or trace:-scoped spelling) have no per-span
	// column — the value depends on every span in the trace — but
	// reference Tempo DOES resolve them (from the root span / the
	// trace's overall time bounds), so the comparison is real rather
	// than constant-false. Intercept before generic lowering would
	// mis-resolve the name to a SpanAttributes map lookup.
	if expr, handled, err := lowerTraceScopedBinary(b, op, s, value); handled {
		return expr, err
	}
	// Integer `/`, `%` and `^` follow Tempo's int∘int arithmetic, ahead of
	// the nested-set interception, whose positions are integers too.
	if expr, handled, err := lowerIntegerArithmetic(b, op, s, value); handled {
		return expr, err
	}
	// Nested-set intrinsics (nestedSetParent / nestedSetLeft /
	// nestedSetRight) have no OTel-CH backing column; intercept them
	// before generic lowering. Root-span idioms reduce to ParentSpanId
	// predicates, while position-dependent comparisons use the synthetic
	// columns materialised by NestedSetAnnotate.
	if expr, handled, err := lowerNestedSetBinary(b, op, s); handled {
		return expr, err
	}
	// Nested intrinsics (event:name / link:traceID / link:spanID) live on
	// the OTel-CH `Events` / `Links` Nested columns as direct subfields
	// (Events.Name, Links.TraceId, Links.SpanId) rather than inside the
	// per-row Attributes map; intercept them before generic lowering
	// would mis-resolve the spelling to a SpanAttributes lookup.
	if expr, handled, err := lowerNestedIntrinsicBinary(b, op, s); handled {
		return expr, err
	}
	// TraceQL link / event spanset filters live on the OTel-CH `Links` /
	// `Events` Nested columns. Their predicate shape is
	//   arrayExists(x -> x[<key>] <op> <value>, <Col>.Attributes)
	// rather than a flat column comparison; capture that as a
	// NestedArrayExists before generic Binary lowering kicks in.
	if nested, ok := lowerNestedAttrBinary(b, op, s); ok {
		return nested, nil
	}
	// AND/OR operands are boolean positions — route through
	// lowerBooleanFieldExpr so a bare `parent` operand (e.g.
	// `{ parent && resource.service.name = "api" }`) lowers to the
	// `ParentSpanId != ""` presence check rather than a bare (invalid
	// filter-predicate-typed) ColumnRef. Every other op's operands are
	// value positions (`parent = "<hex>"` must keep reading the raw
	// column), so they keep going through the generic lowerFieldExpr.
	lowerOperand := func(e traceql.FieldExpression, s schema.Traces) (chplan.Expr, error) {
		return lowerFieldExprAt(e, s, value)
	}
	if op == chplan.OpAnd || op == chplan.OpOr {
		// AND/OR operands are never the top of the spanset filter's
		// boolean tree, so a NOT operand here never takes
		// reference's top-level-only constant-false bug path — see
		// lowerUnaryNot's doc comment for what notContextAndOperand /
		// notContextOrOperand each resolve to instead.
		operandCtx := notContextOrOperand
		switch {
		case value:
			operandCtx = notContextValue
		case op == chplan.OpAnd:
			operandCtx = notContextAndOperand
		}
		lowerOperand = func(e traceql.FieldExpression, s schema.Traces) (chplan.Expr, error) {
			return lowerBooleanFieldExpr(e, s, operandCtx)
		}
	}
	lhs, err := lowerOperand(b.LHS, s)
	if err != nil {
		return nil, err
	}
	rhs, err := lowerOperand(b.RHS, s)
	if err != nil {
		return nil, err
	}
	var operandGuards []chplan.Expr
	if op == chplan.OpOr {
		if operandGuards, err = orOperandGuards(b, s); err != nil {
			return nil, err
		}
	}
	// Map(String, String) coercion: SpanAttributes / ResourceAttributes
	// are typed Map(String, String) in OTel-CH, so a bare
	// `SpanAttributes['http.status_code'] >= 500` comparison fails in
	// ClickHouse with NO_COMMON_TYPE ("there is no supertype for types
	// String, UInt8"). When the lowered Binary has numeric semantics
	// (arithmetic op, or comparison whose peer is a numeric expression)
	// we wrap any FieldAccess child in `toFloat64(...)` so the cast
	// happens server-side. Float64 widens both int and float literals
	// without precision loss for the magnitudes typical of attribute
	// values (HTTP status codes, percentages, sizes).
	lhs, rhs = stringifyNumericMaterializedForStringOp(op, lhs, rhs)
	lhs, rhs = coerceNumericFieldAccess(op, lhs, rhs, binaryHasNumericOperand(b))
	// Boolean coercion: the OTel-CH exporter stringifies bool-typed
	// attribute values into the Map(String, String) carriers as
	// "true" / "false", so `{ .cache.hit = true }` must compare against
	// the STRING form — `SpanAttributes['cache.hit'] = 'true'`. Without
	// the rewrite ClickHouse rejects the String-vs-Bool comparison with
	// NO_COMMON_TYPE (the showcase's static:bool panel 502'd).
	lhs, rhs = coerceBoolFieldAccess(op, lhs, rhs)
	if folded, ok := foldTrivialBoolConjunct(op, lhs, rhs); ok {
		return conjoinAll(append(operandGuards, folded)), nil
	}
	cmp := chplan.Expr(&chplan.Binary{Op: op, Left: lhs, Right: rhs})
	if len(operandGuards) > 0 {
		return conjoinAll(append(operandGuards, cmp)), nil
	}
	if !needsAbsenceGuard(op, lhs, rhs) {
		return cmp, nil
	}
	return guardAbsentAttribute(cmp, lhs, rhs), nil
}

// needsAbsenceGuard reports whether a comparison over a Map-carried
// attribute must be conjoined with the existence probe, i.e. whether the ”
// a missing key subscripts to could SATISFY this comparison.
//
// Two questions, in order. comparisonRejectsAbsentOperand answers the first:
// does reference Tempo answer false for this operator when an operand is
// absent? (It does, for every comparison.) This function answers the second:
// can cerberus's own rendering produce true anyway?
//
// For six of the eight operators the answer is unconditionally yes, so they
// are always guarded. `<` and `<=` are true for ” against any non-empty
// literal; `>=` is true against ""; `=~` is true for any pattern that
// matches the empty string, `.*` among them; `!~` is true for every pattern
// that does not. `>` alone is false for ” against every literal — and it is
// STILL guarded, because that is an accident of ” sorting below every other
// string rather than anything the language says, and exempting one member
// of an ordering family on a property of the collation would be a rule no
// reader could predict from the operator.
//
// `=` and `!=` are the exception, and not by accident: they are the two
// operators upstream lets a nil operand reach at all
// (binaryTypesValid's `case TypeNil, TypeStatus, TypeKind` arm in
// pkg/traceql/enum_operators.go), so they are the two whose answer
// depends on the VALUE rather than short-circuiting on the type. Against a
// string literal that dependence is decidable right here — ” equals the
// literal only when the literal is itself empty — so `{ span.x = "" }` is
// guarded and `{ span.x = "frontend" }` is not, with `!=` mirrored.
//
// That exemption is worth having rather than folding into one uniform rule,
// because the guard is a probe of the attribute MAP. Equality against a
// literal is the most common predicate in the language, and a materialized
// attribute column (#2776) exists precisely so that predicate never touches
// the map; guarding it unconditionally would send every `=` filter back to
// the map it was materialized to avoid, to decide a case
// (`= ""`) that the literal already settles. Anything the literal does not
// settle — a comparison between two attributes, a non-literal peer — is
// guarded.
func needsAbsenceGuard(op chplan.BinaryOp, lhs, rhs chplan.Expr) bool {
	if !comparisonRejectsAbsentOperand(op) {
		return false
	}
	if op != chplan.OpEq && op != chplan.OpNe {
		return true
	}
	lit, ok := soleStringLiteral(lhs, rhs)
	if !ok {
		return true
	}
	// ” = lit is true only for the empty literal; ” != lit is true for
	// every other one.
	return (lit == "") == (op == chplan.OpEq)
}

// soleStringLiteral returns the string literal value when exactly one of the
// two operands is a string literal. Two literals (a constant-folded
// comparison) or none (attribute against attribute) report false, so the
// caller guards rather than reasoning about a value it cannot see.
func soleStringLiteral(lhs, rhs chplan.Expr) (string, bool) {
	l, lok := lhs.(*chplan.LitString)
	r, rok := rhs.(*chplan.LitString)
	switch {
	case lok && !rok:
		return l.V, true
	case rok && !lok:
		return r.V, true
	}
	return "", false
}

// comparisonRejectsAbsentOperand reports whether reference Tempo answers
// FALSE for op whenever one of its operands is an attribute the span never
// carried. That is every value comparison the language has, by two
// upstream routes that meet at the same answer:
//
//   - `=` and `!=` type-check against a nil operand (binaryTypesValid's
//     `case TypeNil, TypeStatus, TypeKind` arm in
//     pkg/traceql/enum_operators.go lets TypeNil through for exactly
//     these two) and are then decided by Static.Equals /
//     Static.NotEquals, both of which return false the moment either side
//     is TypeNil (pkg/traceql/ast.go).
//   - `=~`, `!~`, `<`, `<=`, `>` and `>=` do NOT type-check against a nil
//     operand — that same arm restricts TypeNil to `=` / `!=` — and
//     BinaryOperation.execute turns a failed binaryTypesValid into
//     StaticFalse (pkg/traceql/ast_execute.go), so they never reach an
//     evaluation at all.
//
// cerberus reads attributes out of a Map(String, String) whose subscript
// hands back ” for a missing key, and ” is an ordinary string to
// ClickHouse. Every operator here therefore needs the existence probe in
// attributeExistsPredicate; without it the absent span is compared as if
// it carried the empty string.
//
// This function answers only "would reference say no match here"; whether
// cerberus's own rendering can nonetheless say yes — and so needs the probe
// — is needsAbsenceGuard's question.
func comparisonRejectsAbsentOperand(op chplan.BinaryOp) bool {
	switch op {
	case chplan.OpEq, chplan.OpNe, chplan.OpLt, chplan.OpLe, chplan.OpGt, chplan.OpGe,
		chplan.OpMatch, chplan.OpNotMatch:
		return true
	}
	return false
}

// guardAbsentAttribute conjoins cmp with the existence predicate for every
// operand that reads a Map-carried attribute, so a span that never carried
// the key cannot satisfy a negated comparison. Returns cmp unchanged when
// no operand needs a guard.
func guardAbsentAttribute(cmp chplan.Expr, operands ...chplan.Expr) chplan.Expr {
	for _, operand := range operands {
		guard, ok := attributeExistsPredicate(operand)
		if !ok {
			continue
		}
		cmp = &chplan.Binary{Op: chplan.OpAnd, Left: guard, Right: cmp}
	}
	return cmp
}

// attributeExistsPredicate returns the `mapContains(<carrier>, <key>)`
// probe that distinguishes a span that carried the key from one whose
// subscript merely defaulted to the empty string, for the two lowered
// shapes that read an attribute map: a scoped FieldAccess, and the
// unscoped span-then-resource coalesce (unscopedAttributeExpr). ok is
// false for every other expression.
//
// Two shapes are deliberately NOT guarded, because they already carry the
// reference's nil semantics natively and a guard would be dead weight:
//
//   - anything the numeric coercion already wrapped in toFloat64OrNull
//     (coerceFieldAccess) — the wrap yields NULL for a missing key, and a
//     comparison against NULL is NULL, which WHERE drops;
//   - a FieldAccess routed to a MaterializedColumnNumeric column, whose
//     Nullable(Int32) DEFAULT toInt32OrNull(<map>[<key>]) is that same NULL
//     computed once at ingest.
//
// A MaterializedColumnKindString column IS guarded: it is declared
// LowCardinality(String) DEFAULT <map>[<key>]
// (schema.MaterializedColumnKindString), so it reproduces the map's ”
// default rather than a NULL, and its FieldAccess still records the
// carrier and key the probe needs.
func attributeExistsPredicate(e chplan.Expr) (chplan.Expr, bool) {
	arms, _, ok := attributeReadArms(e)
	if !ok || readsNumericColumn(arms) {
		return nil, false
	}
	// The unscoped coalesce resolves to ” when NEITHER map carries the key,
	// so the span exists for this attribute iff SOME arm's carrier does.
	var probe chplan.Expr
	for _, arm := range arms {
		carrier, isColumn := arm.Source.(*chplan.ColumnRef)
		if !isColumn {
			return nil, false
		}
		armProbe := chplan.Expr(&chplan.FuncCall{Fn: chplan.FnMapContainsKey, Args: []chplan.Expr{
			&chplan.ColumnRef{Name: carrier.Name},
			&chplan.LitString{V: arm.Path},
		}})
		if probe == nil {
			probe = armProbe
			continue
		}
		probe = &chplan.Binary{Op: chplan.OpOr, Left: probe, Right: armProbe}
	}
	return probe, probe != nil
}

// foldTrivialBoolConjunct collapses a logical AND / OR with a constant-true or
// constant-false operand to the other operand (the algebraic identity). It
// targets the shape Grafana's Traces Drilldown app appends to every breakdown
// query — `{nestedSetParent<0 && true}` — where the `&& true` conjunct is the
// literal `traceql.Static{Bool:true}` and lowers to a chplan.LitBool. Folding
// it keeps the emitted predicate to the meaningful conjunct (`ParentSpanId = ”`)
// instead of `ParentSpanId = ” AND true`, which is byte-noise CH would
// evaluate per row.
//
//   - AND true  → other      AND false → false
//   - OR  false → other      OR  true  → true
//
// Only logical AND/OR fold here; arithmetic/comparison ops never carry a bare
// LitBool operand. ok is false (caller keeps the Binary) for any non-logical op
// or when neither operand is a constant boolean.
func foldTrivialBoolConjunct(op chplan.BinaryOp, lhs, rhs chplan.Expr) (chplan.Expr, bool) {
	if op != chplan.OpAnd && op != chplan.OpOr {
		return nil, false
	}
	lb, lok := lhs.(*chplan.LitBool)
	rb, rok := rhs.(*chplan.LitBool)
	switch op {
	case chplan.OpAnd:
		// `x AND true` → x; `true AND x` → x; either side false → false.
		if lok {
			if !lb.V {
				return &chplan.LitBool{V: false}, true
			}
			return rhs, true
		}
		if rok {
			if !rb.V {
				return &chplan.LitBool{V: false}, true
			}
			return lhs, true
		}
	case chplan.OpOr:
		// `x OR false` → x; `false OR x` → x; either side true → true.
		if lok {
			if lb.V {
				return &chplan.LitBool{V: true}, true
			}
			return rhs, true
		}
		if rok {
			if rb.V {
				return &chplan.LitBool{V: true}, true
			}
			return lhs, true
		}
	}
	return nil, false
}

// lowerInOperation lowers a folded membership comparison
// `attr IN [v0, v1, …]` (OpIn) / `attr NOT IN [...]` (OpNotIn). The
// Tempo parser collapses `attr = a || attr = b` into this single
// BinaryOperation shape, which Grafana's Traces Drilldown emits for
// multi-value filters; reference Tempo accepts it (enum_operators.go
// binaryTypesValid lists OpIn/OpNotIn for every operand type), so
// cerberus must too.
//
// The membership set lowers to a flat chplan.InList (constant parser
// depth — see chplan.InList's doc on the max_parser_depth trap that an
// OR-chain would hit). When the attribute resolves to a column with no
// OTel-CH backing (instrumentation-scoped / nested-set / trace-scoped
// intrinsics) the comparison is constant per reference's StaticNil
// execution semantics: a missing attribute never matches any RHS, so
// `IN` is constant-false and `NOT IN` constant-true.
func lowerInOperation(b *traceql.BinaryOperation, s schema.Traces) (chplan.Expr, error) {
	attr, elems, err := arrayFoldOperands(b)
	if err != nil {
		return nil, err
	}
	if len(elems) == 0 {
		// Empty membership set: `x IN []` matches nothing, `x NOT IN []`
		// matches everything (reference array semantics: matchCount > 0 is
		// false over no elements, matchCount == elemCount is true).
		return &chplan.LitBool{V: b.Op == traceql.OpNotIn}, nil
	}

	if pred, absent := absentAttributePredicate(attr, s); absent {
		return pred, nil
	}
	if fold, ok := lowerNestedArrayFold(b.Op, attr, elems, s); ok {
		return fold, nil
	}

	if isTraceScopedIntrinsic(attr.Intrinsic) {
		in := chplan.Expr(&chplan.InList{Left: &chplan.ColumnRef{Name: traceScopedValueAlias}, List: elems})
		if b.Op == traceql.OpNotIn {
			in = &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{in}}
		}
		if membership, ok := traceScopedMembership(attr.Intrinsic, in, s); ok {
			return membership, nil
		}
	}

	left, lerr := lowerAttribute(attr, s)
	if lerr != nil {
		return nil, lerr
	}
	// String-map carriers store every value as text, so coerce numeric /
	// bool list literals to their stringified OTel-CH encoding when the
	// LHS is a Map subscript (mirrors coerceBoolFieldAccess / the numeric
	// coercion path for scalar comparisons).
	if _, isField := left.(*chplan.FieldAccess); isField {
		elems = stringifyListForMap(elems)
	}
	// IN and NOT IN are the folded forms of an `||` chain of `=` and an
	// `&&` chain of `!=` (ast/rewrite.go's arrayFoldRules), so they inherit
	// the same missing-key hazard and take the same existence guard the
	// unfolded spellings get — see comparisonRejectsAbsentOperand. Without
	// it the fold is a free bypass: `{ span.x != "a" && span.x != "b" }`
	// would match a span that never carried x, and `{ span.x = "" ||
	// span.x = "b" }` would too.
	membership := chplan.Expr(&chplan.InList{Left: left, List: elems})
	if b.Op == traceql.OpNotIn {
		membership = &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{membership}}
	}
	return guardAbsentAttribute(membership, left), nil
}

// arrayFoldOperands unpacks the `<attribute> <array-op> <literal array>`
// shape every one of ast/rewrite.go's arrayFoldRules produces, shared by
// the two lowerings that consume those folds so neither can drift on which
// operand shapes it accepts.
func arrayFoldOperands(b *traceql.BinaryOperation) (traceql.Attribute, []chplan.Expr, error) {
	attr, ok := fieldExprAttribute(b.LHS)
	if !ok {
		return traceql.Attribute{}, nil, fmt.Errorf("traceql: %s comparison LHS must be an attribute reference, got %T", b.Op, b.LHS)
	}
	st, ok := fieldExprStatic(b.RHS)
	if !ok {
		return traceql.Attribute{}, nil, fmt.Errorf("traceql: %s comparison RHS must be a literal array, got %T", b.Op, b.RHS)
	}
	elems, err := lowerStaticArray(st)
	if err != nil {
		return traceql.Attribute{}, nil, err
	}
	return attr, elems, nil
}

// lowerRegexMatchArray lowers OpRegexMatchAny / OpRegexMatchNone — the two
// array operators ast/rewrite.go folds an `||` chain of `=~` and an `&&`
// chain of `!~` into.
//
// Reference semantics come straight from BinaryOperation.execute's
// `case lhsT.isMatchingArrayElement(rhsT)` array branch in
// pkg/traceql/ast_execute.go: the array operator is rewritten to a
// per-element operator by Operator.toElementOp
// (pkg/traceql/enum_operators.go — OpRegexMatchAny→OpRegex,
// OpRegexMatchNone→OpNotRegex), and `matchAll` is set for the negated
// element operators, so the result is `matchCount == elemCount` for
// match-none and `matchCount > 0` for match-any. That is an AND of `!~`
// per element and an OR of `=~` per element — which is exactly the shape
// the query was written in before this repo's own parser folded it.
//
// So the lowering rebuilds precisely that tree out of the same
// chplan.Binary{OpMatch} / {OpNotMatch} nodes the scalar path emits,
// rather than reaching for ClickHouse's multiMatchAny: the fold becomes a
// pure AST normalisation with no emitted-SQL footprint, and there is only
// one place that decides how a TraceQL regex renders (the chsql emitter's
// `^(?:…)$` anchoring in builder.go stays the single source of truth).
// TestRegexArrayFoldLowersLikeItsScalarSpelling derives the expected
// per-element fragment from the scalar lowering at test time rather than
// hardcoding it, so the two cannot drift apart.
//
// The fold, not the lowering, was the thing under suspicion here: it
// produced an operator mapBinaryOp had no case for, so the folded spelling
// answered `traceql: operator operator(40) is unsupported` where the
// unfolded one answered normally. The fold is faithful to reference — it
// is the same rewrite reference's own array operators encode — so the
// missing lowering is the defect, and it is fixed rather than the fold
// removed.
func lowerRegexMatchArray(b *traceql.BinaryOperation, s schema.Traces) (chplan.Expr, error) {
	attr, elems, err := arrayFoldOperands(b)
	if err != nil {
		return nil, err
	}
	matchAll := b.Op == traceql.OpRegexMatchNone
	if len(elems) == 0 {
		// Reference over an empty array: `matchCount > 0` is false for
		// match-any, `matchCount == elemCount` is true for match-none.
		// Unreachable from the fold (which needs two conjuncts to fire) but
		// kept so the constant does not depend on the producer.
		return &chplan.LitBool{V: matchAll}, nil
	}
	if pred, absent := absentAttributePredicate(attr, s); absent {
		return pred, nil
	}
	if fold, ok := lowerNestedArrayFold(b.Op, attr, elems, s); ok {
		return fold, nil
	}
	// A trace-scoped intrinsic (rootName / rootServiceName) has no per-span
	// column, so the folded tree compares its per-trace value — exactly as
	// the unfolded `=~` / `!~` spelling does through lowerTraceScopedBinary.
	// Lowering it as a span attribute would read the unbacked-intrinsic
	// empty string on every span instead.
	traceScoped := isTraceScopedIntrinsic(attr.Intrinsic)
	var left chplan.Expr = &chplan.ColumnRef{Name: traceScopedValueAlias}
	if !traceScoped {
		if left, err = lowerAttribute(attr, s); err != nil {
			return nil, err
		}
	}

	elemOp, combineOp := foldElementOps(b.Op)
	// Each element goes through the same numeric-materialized stringify the
	// scalar regex path applies: match() cannot take the Nullable(Int32)
	// column a routed numeric attribute reads from, so without this a
	// folded `{ span.http.status_code =~ "5.." || … }` would abort the
	// query where its unfolded spelling answers.
	var tree chplan.Expr
	for _, elem := range elems {
		l, r := stringifyNumericMaterializedForStringOp(elemOp, left, elem)
		cmp := chplan.Expr(&chplan.Binary{Op: elemOp, Left: l, Right: r})
		if tree == nil {
			tree = cmp
			continue
		}
		tree = &chplan.Binary{Op: combineOp, Left: tree, Right: cmp}
	}
	if traceScoped {
		if membership, ok := traceScopedMembership(attr.Intrinsic, tree, s); ok {
			return membership, nil
		}
	}
	// Both polarities need the existence probe: match-none is true for a
	// span whose ” default matches none of the patterns, and match-any is
	// true whenever one of them matches ” (`.*` does). See
	// comparisonRejectsAbsentOperand.
	return guardAbsentAttribute(tree, left), nil
}

// lowerAbsentFieldBinary intercepts a comparison where either operand
// is an attribute the OTel-CH schema does not materialise (see
// attributeHasNoBacking). Reference Tempo resolves the absent operand
// to StaticNil; the type-mismatch guard then makes every comparison
// (=, !=, <, <=, >, >=, =~, !~) evaluate StaticFalse, so the predicate
// is constant-false. Returns handled=false when neither operand is an
// unbacked attribute (the caller continues with generic lowering).
func lowerAbsentFieldBinary(b *traceql.BinaryOperation, s schema.Traces) (chplan.Expr, bool) {
	if a, ok := fieldExprAttribute(b.LHS); ok && attributeHasNoBacking(a, s) {
		return &chplan.LitBool{V: false}, true
	}
	if a, ok := fieldExprAttribute(b.RHS); ok && attributeHasNoBacking(a, s) {
		return &chplan.LitBool{V: false}, true
	}
	return nil, false
}

// absentAttributePredicate reports whether attr resolves to a column
// the OTel-CH traces schema does not materialise, and if so returns the
// constant predicate that mirrors reference Tempo's StaticNil execution
// semantics: constant-FALSE, for the membership operators in both
// polarities.
//
// Not "false for IN, true for NOT IN". Reference never evaluates the
// membership at all when an operand is nil: binaryTypesValid admits a
// TypeNil operand for `=` and `!=` only (its
// `case TypeNil, TypeStatus, TypeKind` arm in
// pkg/traceql/enum_operators.go), so OpIn and OpNotIn both fail
// BinaryOperation.execute's type check, which returns StaticFalse
// outright (pkg/traceql/ast_execute.go) rather than computing a
// membership and negating it. The negated arm was the one place in this
// package that reasoned "the positive is false, therefore the negation is
// true" — and because ast/rewrite.go folds `!= && !=` into OpNotIn, it
// made `{ instrumentation.foo != "a" }` answer false while
// `{ instrumentation.foo != "a" && instrumentation.foo != "b" }` answered
// TRUE for every span in the table. lowerAbsentFieldBinary, which handles
// the unfolded spelling, always answered false; the two now agree.
//
// Only the genuinely-unbacked carriers report absent here:
// instrumentation-scoped attributes (no scope-attributes map) and the
// per-event / per-span intrinsics with no per-span column. Span /
// resource attributes and intrinsics that DO map to a column
// (Duration, SpanName, StatusCode, …) return absent=false so the
// caller lowers them against their real carrier. Nested-set intrinsics
// are handled by their own dedicated path (lowerNestedSetBinary) and
// are not classified here. The trace-scoped root-identity intrinsics
// (rootName / rootServiceName / traceDuration) used to be classified
// absent too; they now have a real per-trace lowering via
// lowerTraceScopedBinary, so attributeHasNoBacking no longer reports
// them (see issue #1711).
func absentAttributePredicate(attr traceql.Attribute, s schema.Traces) (chplan.Expr, bool) {
	if !attributeHasNoBacking(attr, s) {
		return nil, false
	}
	return &chplan.LitBool{V: false}, true
}

// attributeHasNoBacking reports whether attr names a carrier the OTel-CH
// traces schema does not materialise. Instrumentation-scoped attributes
// have no scope-attributes map; traceStartTime / childCount /
// event:timeSinceStart have no per-span column and no aggregate
// lowering either. Every other attribute (span / resource maps,
// intrinsics with a column, and the trace-scoped root-identity
// intrinsics lowerTraceScopedBinary now resolves per trace) has a real
// backing.
//
// # Why span:childCount stays here (cerberus issue #3229)
//
// childCount is the one entry whose absence is a CHOICE rather than a
// consequence, so the choice is recorded here. It is derivable: it is
// `count(spans in this trace whose ParentSpanId = this span's SpanId)`,
// strictly less machinery than the nested-set intrinsics cerberus
// already recomputes from the same edge set (chplan.NestedSetAnnotate
// needs a recursive DFS walk and a depth cap; a child count needs one
// GROUP BY). Reference computes both from the same adjacency in the same
// pass — vparquet5's `assignNestedSetModelBoundsAndServiceStats` assigns
// `ChildCount` and the nested-set bounds in one function — so nothing
// about the VALUE separates them.
//
// What separates them is which block encoding carries the column, and
// cerberus tracks reference's own default. vparquet4 declares
// `columnPathSpanNestedSetLeft` and friends and cerberus answers those;
// it has no childCount column, and its `checkConditions` returns
// `util.ErrUnsupported` for the intrinsic, which `Engine.ExecuteSearch`
// (pkg/traceql/engine.go) converts into an empty response and a nil
// error. vparquet5 does carry `columnPathSpanChildCount` and answers for
// real — but in the vendored fork BOTH `DefaultEncoding()` and
// `LatestEncoding()` (tempodb/encoding/versioned.go) return vparquet4,
// so vparquet5 is an opt-in format upstream has not promoted, not the
// reference's answer.
//
// That same rule explains cerberus's other intrinsic decisions rather
// than sitting beside them as an exception: vparquet3's `checkConditions`
// rejects `event:name`, `link:traceID`, `link:spanID`,
// `instrumentation:name` and `instrumentation:version` as well as
// childCount, and cerberus answers all five — because vparquet4, the
// default, carries all five. Deriving childCount would be the only place
// cerberus answered something the reference's default encoding cannot,
// and invariant 7 makes the reference the source of truth in exactly
// that direction. What makes this entry wrong is therefore a concrete
// event rather than a judgement call: a vendored Tempo bump that makes
// `DefaultEncoding()` return vparquet5 owes the derivation.
//
// test/spec/traceql/span_childcount_constant_false.txtar pins the
// resulting answer against a seed that a derived lowering would answer
// differently.
func attributeHasNoBacking(attr traceql.Attribute, s schema.Traces) bool {
	if attr.Intrinsic == traceql.IntrinsicNone {
		return attr.Scope == traceql.AttributeScopeInstrumentation && s.ScopeAttributesColumn == ""
	}
	switch attr.Intrinsic {
	case traceql.IntrinsicTraceStartTime, traceql.IntrinsicChildCount,
		traceql.IntrinsicEventTimeSinceStart:
		return true
	}
	return false
}

// isTraceScopedIntrinsic reports whether i names one of the "trace root
// identity" intrinsics — rootName / rootServiceName / traceDuration —
// bare or trace:-scoped spelling. The OTel-CH schema has no per-span
// column for these: the value depends on every span in the trace (which
// one is root, when the trace started/ended), so lowerTraceScopedBinary
// resolves them from a per-trace aggregate instead of a direct column
// reference. traceql.ScopedIntrinsicTrace* are currently
// unreachable from the parser — scopedIntrinsic in ast/parser.go maps
// the trace:-prefixed spellings onto the SAME unscoped Intrinsic
// constants bareIntrinsic produces — so traceScopedLookups defensively
// lists them too, at zero runtime cost today, in case a future parser
// change starts emitting them directly.
func isTraceScopedIntrinsic(i traceql.Intrinsic) bool {
	_, ok := traceScopedLookupOf(i)
	return ok
}

// IsRootParentSpanID reports whether a ParentSpanId value names no parent
// (schema.ParentlessSpanIDs).
func IsRootParentSpanID(id string) bool {
	return slices.Contains(schema.ParentlessSpanIDs(), id)
}

// ParentlessCond is the span-level test for a span without a parent: its
// ParentSpanId is one of schema.ParentlessSpanIDs. It decides the root of
// the nested-set intrinsics, the `parent` presence test and the trace-level
// root (RootSpanCond).
func ParentlessCond(s schema.Traces) chplan.Expr { return parentlessIn(s.ParentSpanIDColumn, false) }

// parentlessIn is `<col> IN (<schema.ParentlessSpanIDs>)`, or its NOT IN
// when negated.
func parentlessIn(col string, negated bool) *chplan.InList {
	ids := schema.ParentlessSpanIDs()
	list := make([]chplan.Expr, len(ids))
	for i, id := range ids {
		list[i] = &chplan.LitString{V: id}
	}
	return &chplan.InList{Left: &chplan.ColumnRef{Name: col}, List: list, Negated: negated}
}

// childOfRefTypeKey / childOfRefType are the span-link attribute and value
// that mark a link as the OpenTracing child_of reference.
const (
	childOfRefTypeKey = "opentracing.ref_type"
	childOfRefType    = "child_of"
)

// childOfLinkTraceIDParam / childOfLinkAttrsParam name the arrayExists
// lambda parameters binding one link's trace id and attributes.
const (
	childOfLinkTraceIDParam = "lt"
	childOfLinkAttrsParam   = "la"
)

// linksTraceIDSubfield / linksAttributesSubfield are the sub-fields of the
// OTel-CH Links Nested column the child_of test reads.
const (
	linksTraceIDSubfield    = "TraceId"
	linksAttributesSubfield = "Attributes"
)

// RootSpanCond is the test for the span reference Tempo names as its
// trace's root (tempodb/encoding/vparquet5/schema.go
// traceToParquetWithMapping): the span that answers the trace-scoped
// root-identity intrinsics — `{ rootName = … }` / `{ rootServiceName = … }`
// (traceScopedValueNode) and the `| compare()` root lookup
// (metrics_compare.go's compareRootLookup) — and an /api/search summary's
// rootTraceName / rootServiceName (internal/api/tempo's summary lookup).
// Among a trace's spans that pass it, RootSpanOrder picks the root.
//
// A span passes when it has no parent (ParentlessCond) and carries no link
// to a span of its own trace whose opentracing.ref_type attribute is
// child_of. A schema with no links column has no such link, and the test is
// the parent test alone.
func RootSpanCond(s schema.Traces) chplan.Expr {
	parentless := ParentlessCond(s)
	if s.LinksColumn == "" {
		return parentless
	}
	// Each sub-field is read by its flattened column name (`Links.TraceId`),
	// a column of the table and of every projection over it, which both of
	// ClickHouse's analyzers resolve.
	linkColumn := func(sub string) chplan.Expr {
		return &chplan.ColumnRef{Name: s.LinksColumn + "." + sub}
	}
	childOfLink := &chplan.FuncCall{Fn: chplan.FnArrayExists, Args: []chplan.Expr{
		&chplan.Lambda{
			Params: []string{childOfLinkTraceIDParam, childOfLinkAttrsParam},
			Body: &chplan.Binary{
				Op: chplan.OpAnd,
				Left: &chplan.Binary{
					Op:    chplan.OpEq,
					Left:  &chplan.BareIdent{Name: childOfLinkTraceIDParam},
					Right: &chplan.ColumnRef{Name: s.TraceIDColumn},
				},
				Right: &chplan.Binary{
					Op:    chplan.OpEq,
					Left:  &chplan.MapAccess{Map: &chplan.BareIdent{Name: childOfLinkAttrsParam}, Key: &chplan.LitString{V: childOfRefTypeKey}},
					Right: &chplan.LitString{V: childOfRefType},
				},
			},
		},
		linkColumn(linksTraceIDSubfield),
		linkColumn(linksAttributesSubfield),
	}}
	return &chplan.Binary{
		Op:    chplan.OpAnd,
		Left:  parentless,
		Right: &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{childOfLink}},
	}
}

// RootSpanOrder is the order the root is picked by among a trace's spans
// that pass RootSpanCond: the greatest (start time, span id), read with
// argMax. Reference Tempo picks the last such span in the order it stored
// the trace's spans — the order the spans arrived in — which ClickHouse
// does not record; the latest start, span id breaking a tie, is that span
// whenever a trace's spans arrive in start order, the order Tempo's own
// SortTrace gives a trace it combines from parts.
func RootSpanOrder(s schema.Traces) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{
		&chplan.ColumnRef{Name: s.TimestampColumn},
		&chplan.ColumnRef{Name: s.SpanIDColumn},
	}}
}

// rootSpanScan is the span scan narrowed to root spans
// (RootSpanCond): the one input both root-identity resolvers —
// traceScopedValueNode and metrics_compare.go's compareRootLookup —
// aggregate per trace. Only a root span can name a trace's root, so the
// GROUP BY TraceId above it runs over root rows alone instead of every
// span in the window.
func rootSpanScan(s schema.Traces) chplan.Node {
	return &chplan.Filter{Input: SpanScan(s), Predicate: RootSpanCond(s)}
}

// traceScopedValueAlias is the synthetic SELECT-list alias
// traceScopedValueNode plants for the per-trace root-identity value a
// caller's Filter predicate then compares against.
const traceScopedValueAlias = "_cerb_trace_scoped_val"

// traceScopedValueNode returns the un-filtered per-trace aggregate for a
// trace-scoped intrinsic: one row per trace, its trace id under keyAlias and
// the resolved root-service / root-name / trace-duration value under
// valueAlias. ok is false for any intrinsic other than the three trace-scoped
// ones.
//
// rootService / rootName aggregate rootSpanScan — root spans only — with
// a single argMax keyed on RootSpanOrder, so the result has one row per
// trace that HAS a root span and none for a trace without one. That
// missing row is not the answer for a rootless trace: reference Tempo
// gives such a trace an empty root name, and traceScopedMembership is
// what answers it as one.
//
// Duration needs two aggregates (max(end) - min(start)) over EVERY span,
// so it keeps the full span scan and routes through an extra Project
// layer that computes the subtraction the single-AggFunc SELECT-list
// shape can't express directly. Every trace with a span in the scan has
// a duration row.
func traceScopedValueNode(i traceql.Intrinsic, s schema.Traces, keyAlias, valueAlias string) (node chplan.Node, ok bool) {
	groupBy := []chplan.Expr{&chplan.ColumnRef{Name: s.TraceIDColumn}}
	groupByAliases := []string{keyAlias}
	rootValue := func(column string) chplan.Node {
		return &chplan.Aggregate{
			Input: rootSpanScan(s), GroupBy: groupBy, GroupByAliases: groupByAliases,
			AggFuncs: []chplan.AggFunc{{
				Fn:    chplan.FnArgMax,
				Args:  []chplan.Expr{&chplan.ColumnRef{Name: column}, RootSpanOrder(s)},
				Alias: valueAlias,
			}},
		}
	}

	lookup, ok := traceScopedLookupOf(i)
	if !ok {
		return nil, false
	}
	switch lookup.intrinsic {
	case traceql.IntrinsicTraceRootService:
		return rootValue(s.ServiceNameColumn), true
	case traceql.IntrinsicTraceRootSpan:
		return rootValue(s.SpanNameColumn), true
	case traceql.IntrinsicTraceDuration:
		tsNs := func() chplan.Expr {
			return &chplan.FuncCall{Fn: chplan.FnToUnixNanos, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.TimestampColumn}}}
		}
		const startAlias, endAlias = "_cerb_trace_start_ns", "_cerb_trace_end_ns"
		agg := &chplan.Aggregate{
			Input: SpanScan(s), GroupBy: groupBy, GroupByAliases: groupByAliases,
			AggFuncs: []chplan.AggFunc{
				{Fn: chplan.FnMin, Args: []chplan.Expr{tsNs()}, Alias: startAlias},
				{Fn: chplan.FnMax, Args: []chplan.Expr{
					&chplan.Binary{
						Op:   chplan.OpAdd,
						Left: tsNs(),
						Right: &chplan.FuncCall{
							Fn:   chplan.FnToInt64,
							Args: []chplan.Expr{&chplan.ColumnRef{Name: s.DurationColumn}},
						},
					},
				}, Alias: endAlias},
			},
		}
		return &chplan.Project{
			Input: agg,
			Projections: []chplan.Projection{
				{Expr: &chplan.ColumnRef{Name: keyAlias}, Alias: keyAlias},
				{
					Expr: &chplan.Binary{
						Op:    chplan.OpSub,
						Left:  &chplan.ColumnRef{Name: endAlias},
						Right: &chplan.ColumnRef{Name: startAlias},
					},
					Alias: valueAlias,
				},
			},
		}, true
	}
	return nil, false
}

// traceScopedMembership lowers pred — a predicate over
// traceScopedValueAlias — against trace-scoped intrinsic i into the span
// predicate that keeps exactly the spans of the traces whose value
// satisfies it. ok is false when i is not trace-scoped.
//
// traceDuration's aggregate has a row for every trace in the scan, so it
// is the plain `TraceId IN (<traces satisfying pred>)`.
//
// rootName / rootServiceName aggregate root spans only (traceScopedValueNode),
// so a trace without a root span has no row — yet reference Tempo answers
// it with an empty root name, which pred may well accept (`!= "x"`,
// `= ""`, `!~ "x"`). Which of two equivalent memberships is emitted turns
// on that one question, rootlessTraceMatches(pred):
//
//   - false: `TraceId IN (<rooted traces satisfying pred>)` — a rootless
//     trace is outside the set, and it must not match.
//   - true: `NOT (TraceId IN (<rooted traces satisfying NOT pred>))` — a
//     rootless trace is outside the set, so it matches; a rooted trace
//     matches exactly when its value does not fail pred.
//
// Both forms keep the GROUP BY over root rows, and the negated form's set
// is the traces that do NOT match — the small side of a `!=`.
func traceScopedMembership(i traceql.Intrinsic, pred chplan.Expr, s schema.Traces) (chplan.Expr, bool) {
	valueNode, ok := traceScopedValueNode(i, s, s.TraceIDColumn, traceScopedValueAlias)
	if !ok {
		return nil, false
	}
	if !isTraceRootIdentityIntrinsic(i) || !rootlessTraceMatches(pred) {
		return traceScopedInSubquery(valueNode, pred, s), true
	}
	notPred := &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{pred}}
	return &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{traceScopedInSubquery(valueNode, notPred, s)}}, true
}

// isTraceRootIdentityIntrinsic reports whether i is one of the
// trace-scoped intrinsics resolved from the trace's root span —
// rootName / rootServiceName, bare or trace:-scoped spelling — as opposed
// to traceDuration, which every span of the trace contributes to.
func isTraceRootIdentityIntrinsic(i traceql.Intrinsic) bool {
	lookup, ok := traceScopedLookupOf(i)
	return ok && lookup.rootIdentity
}

// traceScopedInSubquery wraps pred (a predicate over traceScopedValueAlias)
// around valueNode and narrows the result back down to the bare TraceId
// column an outer `TraceId IN (...)` membership test needs — CH rejects
// a multi-column subquery on the right of a single-column IN. This is the
// SQL-HAVING shape expressed as nested subqueries instead: `SELECT TraceId
// FROM (SELECT * FROM (<valueNode>) WHERE <pred>)`.
func traceScopedInSubquery(valueNode chplan.Node, pred chplan.Expr, s schema.Traces) chplan.Expr {
	filtered := &chplan.Filter{Input: valueNode, Predicate: pred}
	proj := &chplan.Project{
		Input:       filtered,
		Projections: []chplan.Projection{{Expr: &chplan.ColumnRef{Name: s.TraceIDColumn}}},
	}
	return &chplan.InSubquery{Left: &chplan.ColumnRef{Name: s.TraceIDColumn}, Subquery: proj}
}

// lowerTraceScopedBinary intercepts a comparison against one of the
// trace-scoped root-identity intrinsics (rootName / rootServiceName /
// traceDuration). These have no per-span column — the value depends on
// every span in the trace — so attributeHasNoBacking used to fold every
// comparison against them to constant-false. Reference Tempo instead
// computes the value from the whole trace and answers real matches
// (issue #1711); this lowers to `TraceId IN (<per-trace aggregate,
// filtered by the comparison>)`, evaluated as its own GROUP BY over the
// Spans table so ClickHouse aggregates root identity / duration once
// per trace and the outer predicate only ever compares real values.
//
// That membership form needs an operand fixed at plan time. A comparison
// against an operand read from the span row (`{ rootName = name }`) and any
// arithmetic over the intrinsic are instead row expressions over the trace's
// value joined onto each span — see lowerTraceScopedPeer and lowerFieldExpr.
//
// Returns handled=false when neither operand references a trace-scoped
// intrinsic (the caller continues with the next interceptor / generic
// lowering).
func lowerTraceScopedBinary(b *traceql.BinaryOperation, op chplan.BinaryOp, s schema.Traces, value bool) (chplan.Expr, bool, error) {
	// An operand that is not an attribute reads as the zero Attribute, whose
	// IntrinsicNone is not trace-scoped, so the intrinsic test alone decides.
	lAttr, _ := fieldExprAttribute(b.LHS)
	rAttr, _ := fieldExprAttribute(b.RHS)

	var attr traceql.Attribute
	var valueSide traceql.FieldExpression
	intrinsicOnLeft := true
	switch {
	case isTraceScopedIntrinsic(lAttr.Intrinsic):
		attr, valueSide = lAttr, b.RHS
	case isTraceScopedIntrinsic(rAttr.Intrinsic):
		attr, valueSide = rAttr, b.LHS
		intrinsicOnLeft = false
	default:
		return nil, false, nil
	}

	rhs, rowOperand, err := lowerTraceScopedPeer(valueSide, s)
	if err != nil {
		return nil, true, err
	}
	// Arithmetic (`traceDuration * 2`, `traceDuration - duration`) is a
	// per-span VALUE, not a predicate over the trace: the membership form
	// would hand the enclosing comparison a boolean in its place. It reads
	// the joined per-trace value whatever the other operand is. So does a
	// comparison in a value position (`by(traceDuration > 1ms)`): the caller
	// joins the lookup it reads onto the spans through the same windowed
	// lookup a bare trace-scoped key reads (withTraceScopedValues), where the
	// membership form's own scan of the spans table has no window.
	if rowOperand || isArithmeticOp(op) || value {
		expr, err := traceScopedRowExpr(attr.Intrinsic, op, rhs, intrinsicOnLeft)
		return expr, true, err
	}
	// The membership predicate reads the per-trace value on its left, so an
	// intrinsic written on the right flips the comparison to keep its meaning.
	effectiveOp := op
	if !intrinsicOnLeft {
		effectiveOp = flipComparisonOp(op)
	}
	// traceDuration's per-trace aggregate is Int64 nanoseconds while
	// rootName / rootServiceName are Strings, so only the duration case
	// makes the comparison numeric and needs its dynamic peer parsed.
	left := chplan.Expr(&chplan.ColumnRef{Name: traceScopedValueAlias})
	left, rhs = coerceNumericFieldAccess(effectiveOp, left, rhs, numericIntrinsicColumn(attr.Intrinsic))
	pred := &chplan.Binary{Op: effectiveOp, Left: left, Right: rhs}
	membership, ok := traceScopedMembership(attr.Intrinsic, pred, s)
	return membership, ok, nil
}

// lowerTraceScopedPeer lowers the operand a trace-scoped intrinsic is
// compared with. rowOperand reports whether that operand reads the span row
// — a span intrinsic or attribute (`name`, `span.foo`, `duration`), or
// another trace-scoped intrinsic, which is a per-trace value every span of
// the trace carries — rather than a value fixed at plan time.
//
// A plan-time operand keeps the per-trace membership test
// (traceScopedMembership): the traces whose value satisfies the comparison
// are one set, the same for every span. A row operand cannot be answered that
// way — each span compares its OWN trace's value with its OWN operand — so it
// lowers to a row predicate over the trace's value joined onto the span
// (traceScopedRowExpr, resolved by the caller's lookup join). Folding the
// operand into the membership's per-trace subquery instead references the
// outer span's columns from inside it, a correlated subquery ClickHouse
// rejects (NOT_IMPLEMENTED) as an IN argument.
//
// A trace-scoped peer lowers straight to its own joined value: the generic
// attribute lowering has no column for it and would read it as "".
func lowerTraceScopedPeer(e traceql.FieldExpression, s schema.Traces) (expr chplan.Expr, rowOperand bool, err error) {
	if attr, ok := fieldExprAttribute(e); ok && isTraceScopedIntrinsic(attr.Intrinsic) {
		column, err := traceScopedLookupColumn(attr.Intrinsic)
		if err != nil {
			return nil, false, err
		}
		return &chplan.ColumnRef{Name: column}, true, nil
	}
	expr, err = lowerFieldExpr(e, s)
	if err != nil {
		return nil, false, err
	}
	return expr, exprReadsRow(expr), nil
}

// exprReadsRow reports whether e reads any column of the row it is evaluated
// against, as opposed to being a constant fixed at plan time.
func exprReadsRow(e chplan.Expr) bool {
	reads := false
	chplan.InspectExpr(e, func(x chplan.Expr) bool {
		switch x.(type) {
		case *chplan.ColumnRef, *chplan.BareIdent:
			reads = true
		}
		return !reads
	})
	return reads
}

// traceScopedRowExpr is `<the span's trace's value of i> <op> <peer>`, a row
// expression over the per-trace value the lookup join puts on every span:
// a predicate for a comparison op, a value for an arithmetic one. The operands
// keep their source order (intrinsicOnLeft): `duration - traceDuration` is not
// `traceDuration - duration`, and an ordering comparison read in source order
// needs no flipped operator.
//
// It keeps the generic binary lowering's two operand rules: a numeric
// comparison or arithmetic parses a Map-carried peer (traceDuration is Int64
// nanoseconds), and a comparison against a peer read from an attribute map is
// guarded by its existence probe, because reference Tempo answers every
// comparison against an attribute the span never carried with false rather
// than comparing the map's "" default.
//
// The numeric decision is taken on the bare lookup columns, before
// withRootlessDefault wraps a root-identity one: the wrapping ifNull is a
// function call, which coerceNumericFieldAccess would read as numeric and
// parse a String peer to NULL.
func traceScopedRowExpr(i traceql.Intrinsic, op chplan.BinaryOp, peer chplan.Expr, intrinsicOnLeft bool) (chplan.Expr, error) {
	column, err := traceScopedLookupColumn(i)
	if err != nil {
		return nil, err
	}
	value := chplan.Expr(&chplan.ColumnRef{Name: column})
	value, peer = coerceNumericFieldAccess(op, value, peer, numericIntrinsicColumn(i))
	value, peer = withRootlessDefault(value), withRootlessDefault(peer)
	lhs, rhs := value, peer
	if !intrinsicOnLeft {
		lhs, rhs = peer, value
	}
	expr := chplan.Expr(&chplan.Binary{Op: op, Left: lhs, Right: rhs})
	if !needsAbsenceGuard(op, lhs, rhs) {
		return expr, nil
	}
	return guardAbsentAttribute(expr, peer), nil
}

// traceScopedLookup is one trace-scoped intrinsic: its bare and trace:-scoped
// spellings, whether it is resolved from the trace's root span, and the
// column a TraceLookupFilter lookup carries its per-trace value under. Each
// intrinsic has its own column so one predicate can compare several of them,
// and none collides with a spans-table column or with
// chplan.TraceLookupKeyColumn.
type traceScopedLookup struct {
	intrinsic    traceql.Intrinsic
	scoped       traceql.Intrinsic
	rootIdentity bool
	column       string
}

// traceScopedLookups is the one list of trace-scoped intrinsics: every
// predicate over the set (isTraceScopedIntrinsic,
// isTraceRootIdentityIntrinsic) and every per-intrinsic choice
// (traceScopedValueNode, traceScopedLookupColumn) reads it. Its order is the
// order traceScopedLookupNodes builds their lookups in.
var traceScopedLookups = []traceScopedLookup{
	{
		intrinsic: traceql.IntrinsicTraceRootSpan, scoped: traceql.ScopedIntrinsicTraceRootName,
		rootIdentity: true, column: "_cerb_root_name",
	},
	{
		intrinsic: traceql.IntrinsicTraceRootService, scoped: traceql.ScopedIntrinsicTraceRootService,
		rootIdentity: true, column: "_cerb_root_service_name",
	},
	{
		intrinsic: traceql.IntrinsicTraceDuration, scoped: traceql.ScopedIntrinsicTraceDuration,
		column: "_cerb_trace_duration",
	},
}

// traceScopedLookupOf returns the traceScopedLookups entry naming i in either
// spelling; ok is false when i is not trace-scoped.
func traceScopedLookupOf(i traceql.Intrinsic) (traceScopedLookup, bool) {
	for _, l := range traceScopedLookups {
		if i == l.intrinsic || i == l.scoped {
			return l, true
		}
	}
	return traceScopedLookup{}, false
}

// isTraceScopedLookupColumn reports whether name is the lookup column of a
// trace-scoped intrinsic rather than a column of the spans table.
func isTraceScopedLookupColumn(name string) bool {
	for _, l := range traceScopedLookups {
		if l.column == name {
			return true
		}
	}
	return false
}

// traceScopedLookupColumn returns the lookup column of trace-scoped
// intrinsic i, and an error when i is not trace-scoped: a row expression
// over an unknown column would only fail later, inside ClickHouse.
func traceScopedLookupColumn(i traceql.Intrinsic) (string, error) {
	l, ok := traceScopedLookupOf(i)
	if !ok {
		return "", fmt.Errorf("traceql: intrinsic %s has no per-trace lookup column", i)
	}
	return l.column, nil
}

// withRootlessDefault gives a root-identity lookup column — the span row's
// view of its trace's rootName / rootServiceName, read from the column
// the lookup join provides — the value reference Tempo reports for a trace
// with no root span. Any other expression is returned unchanged.
//
// rootName / rootServiceName come from the trace's root span, so a trace
// without one has no lookup row. Reference Tempo gives such a trace an empty
// RootSpanName / RootServiceName (vparquet4 traceToParquet) and compares that,
// so the value is ifNull'd to "": the LEFT JOIN default is already "" under
// ClickHouse's join_use_nulls=0, and the ifNull keeps the answer the same
// where a deployment sets join_use_nulls=1. traceDuration has a lookup row
// for every trace with a span in the scan, so its column is read as is.
func withRootlessDefault(e chplan.Expr) chplan.Expr {
	ref, ok := e.(*chplan.ColumnRef)
	if !ok {
		return e
	}
	for _, l := range traceScopedLookups {
		if l.column == ref.Name && l.rootIdentity {
			return &chplan.FuncCall{Fn: chplan.FnIfNull, Args: []chplan.Expr{ref, &chplan.LitString{V: rootlessRootIdentity}}}
		}
	}
	return e
}

// traceScopedFilter is the Filter of input by pred, joining the per-trace
// lookup of every trace-scoped intrinsic a row expression in pred reads
// (traceScopedRowExpr). A pred with no such expression is a plain Filter.
//
// Top-level conjuncts that read no lookup stay a plain Filter directly on
// input, below the join: they need no per-trace value, and a Filter over the
// scan keeps the PREWHERE placement and column pruning the emitter and
// optimizer give that shape. Only the conjuncts that do read a lookup go to
// the TraceLookupFilter above it.
func traceScopedFilter(input chplan.Node, pred chplan.Expr, s schema.Traces) chplan.Node {
	var plain, joined []chplan.Expr
	for _, conjunct := range andConjuncts(pred) {
		if len(traceScopedLookupsRead(conjunct)) > 0 {
			joined = append(joined, conjunct)
		} else {
			plain = append(plain, conjunct)
		}
	}
	if len(joined) == 0 {
		return &chplan.Filter{Input: input, Predicate: pred}
	}
	if len(plain) > 0 {
		input = &chplan.Filter{Input: input, Predicate: conjoinAll(plain)}
	}
	joinedPred := conjoinAll(joined)
	return &chplan.TraceLookupFilter{Input: input, Lookups: traceScopedLookupNodes(s, joinedPred), Predicate: joinedPred}
}

// withTraceScopedValues joins onto input's span rows the per-trace value of
// every trace-scoped intrinsic exprs read (lowerAttributeValue,
// traceScopedRowExpr), as columns of the output row, for a value position
// outside a spanset filter: a group key, an aggregate argument, a compare()
// selection. input is returned unchanged when exprs read no lookup column, so
// a value that names no trace-scoped intrinsic keeps its plain plan.
func withTraceScopedValues(input chplan.Node, s schema.Traces, exprs ...chplan.Expr) chplan.Node {
	lookups := traceScopedLookupNodes(s, exprs...)
	if len(lookups) == 0 {
		return input
	}
	return &chplan.TraceLookupFilter{Input: input, Lookups: lookups, ExposeLookups: true}
}

// traceScopedLookupNodes returns the per-trace lookup relation of every
// trace-scoped intrinsic whose column exprs read, in traceScopedLookups
// order, each keyed by chplan.TraceLookupKeyColumn.
func traceScopedLookupNodes(s schema.Traces, exprs ...chplan.Expr) []chplan.Node {
	read := traceScopedLookupsRead(exprs...)
	lookups := make([]chplan.Node, 0, len(read))
	for _, l := range read {
		node, _ := traceScopedValueNode(l.intrinsic, s, chplan.TraceLookupKeyColumn, l.column)
		lookups = append(lookups, node)
	}
	return lookups
}

// traceScopedLookupsRead returns the lookups whose column exprs read, in
// traceScopedLookups order.
func traceScopedLookupsRead(exprs ...chplan.Expr) []traceScopedLookup {
	readCols := map[string]bool{}
	for _, e := range exprs {
		chplan.InspectExpr(e, func(x chplan.Expr) bool {
			if ref, ok := x.(*chplan.ColumnRef); ok {
				readCols[ref.Name] = true
			}
			return true
		})
	}
	var out []traceScopedLookup
	for _, l := range traceScopedLookups {
		if readCols[l.column] {
			out = append(out, l)
		}
	}
	return out
}

// andConjuncts flattens the top-level AND chain of e into its conjuncts.
func andConjuncts(e chplan.Expr) []chplan.Expr {
	if b, ok := e.(*chplan.Binary); ok && b.Op == chplan.OpAnd {
		return append(andConjuncts(b.Left), andConjuncts(b.Right)...)
	}
	return []chplan.Expr{e}
}

// conjoinAll ANDs conjuncts left to right; it is andConjuncts' inverse.
func conjoinAll(conjuncts []chplan.Expr) chplan.Expr {
	var out chplan.Expr
	for _, c := range conjuncts {
		out = conjoin(out, c)
	}
	return out
}

// lowerStaticArray turns a TraceQL array Static (TypeStringArray /
// TypeIntArray / TypeFloatArray / TypeBooleanArray) into chplan literal
// elements via the public array accessors.
func lowerStaticArray(st traceql.Static) ([]chplan.Expr, error) {
	if strs, ok := st.StringArray(); ok {
		out := make([]chplan.Expr, len(strs))
		for i, v := range strs {
			out[i] = &chplan.LitString{V: v}
		}
		return out, nil
	}
	if ints, ok := st.IntArray(); ok {
		out := make([]chplan.Expr, len(ints))
		for i, v := range ints {
			out[i] = &chplan.LitInt{V: int64(v)}
		}
		return out, nil
	}
	if floats, ok := st.FloatArray(); ok {
		out := make([]chplan.Expr, len(floats))
		for i, v := range floats {
			out[i] = &chplan.LitFloat{V: v}
		}
		return out, nil
	}
	if bools, ok := st.BooleanArray(); ok {
		out := make([]chplan.Expr, len(bools))
		for i, v := range bools {
			out[i] = &chplan.LitBool{V: v}
		}
		return out, nil
	}
	return nil, fmt.Errorf("traceql: IN comparison RHS literal type %s is not an array", st.Type)
}

// stringifyListForMap rewrites numeric / bool list literals into the
// String form the OTel-CH Map(String, String) carriers store, so an
// `IN` test against a map subscript compares like-typed values rather
// than tripping NO_COMMON_TYPE.
func stringifyListForMap(elems []chplan.Expr) []chplan.Expr {
	out := make([]chplan.Expr, len(elems))
	for i, e := range elems {
		switch v := e.(type) {
		case *chplan.LitBool:
			if v.V {
				out[i] = &chplan.LitString{V: "true"}
			} else {
				out[i] = &chplan.LitString{V: "false"}
			}
		default:
			out[i] = e
		}
	}
	return out
}

// stringifyNumericMaterializedForStringOp wraps an attribute reference that
// is materialized into a NUMERIC column (FieldAccess.MaterializedColumnNumeric,
// cerberus issue #2869) in toString(...) for the two comparison shapes
// ClickHouse cannot evaluate against schema.NumericMaterializedAttributeColumnType
// (Nullable(Int32)) at all:
//
//   - a regex match (=~ / !~) — match() rejects an Int32 argument;
//   - a comparison against a string literal that is not an Int32, such as
//     "abc", "4.5" or "3000000000" — ClickHouse converts the literal to the
//     column's type and THROWS when it cannot, aborting the whole query
//     where reference TraceQL simply does not match that span.
//
// toString rather than a retreat to the attribute map: the column is
// Nullable and its DEFAULT is toInt32OrNull(<map>[<key>]), so an absent or
// non-numeric attribute is already NULL — and toString propagates that NULL,
// so the row is dropped exactly as the numeric comparison would have dropped
// it. Reading the map instead would compare against its ” default and make
// `{ span.http.status_code != "abc" }` MATCH every span that never carried
// the attribute. The column also stays index-eligible, which the map read
// would have given up.
//
// A literal that IS an Int32 ("500", "4") keeps the bare column: ClickHouse
// parses it to the column's type, so the comparison is both valid and
// numerically ordered — turning it into a string compare would make
// `> "4"` lexicographic and answer false for 1000. Numeric literals and
// attribute-to-attribute peers keep it for the same reason, and a
// String-typed materialized column is never touched: match() and a String
// compare both accept it as-is.
func stringifyNumericMaterializedForStringOp(op chplan.BinaryOp, lhs, rhs chplan.Expr) (chplan.Expr, chplan.Expr) {
	regexOp := op == chplan.OpMatch || op == chplan.OpNotMatch
	if !regexOp && !nonInt32StringLit(lhs) && !nonInt32StringLit(rhs) {
		return lhs, rhs
	}
	return stringifyNumericMaterialized(lhs), stringifyNumericMaterialized(rhs)
}

// nonInt32StringLit reports whether e is a string literal ClickHouse could
// NOT convert to the numeric materialized column's own type
// (schema.NumericMaterializedAttributeColumnType). The parser is deliberately
// ParseInt/32 rather than ParseFloat: "4.5", "1e3" and "3000000000" all parse
// as floats yet none converts to Int32, so a float-shaped test would leave
// exactly the literals that abort the query on the untouched column path.
func nonInt32StringLit(e chplan.Expr) bool {
	lit, ok := e.(*chplan.LitString)
	if !ok {
		return false
	}
	_, err := strconv.ParseInt(strings.TrimSpace(lit.V), 10, 32)
	return err != nil
}

// stringifyNumericMaterialized returns e wrapped in toString when it is a
// numeric materialized-column FieldAccess, and e itself otherwise.
func stringifyNumericMaterialized(e chplan.Expr) chplan.Expr {
	f, ok := e.(*chplan.FieldAccess)
	if !ok || !f.MaterializedColumnNumeric {
		return e
	}
	return &chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{f}}
}

// coerceBoolFieldAccess rewrites a LitBool compared against an attribute
// read into the OTel-CH string encoding ("true" / "false"). Only equality
// ops apply — TraceQL's type checker (binaryTypeValid) rejects ordered
// comparisons on booleans before lowering ever runs.
//
// It reads BOTH lowered spellings of an attribute (see attributeReadArms),
// and that is the whole of cerberus issue #3226. The unscoped read is not a
// FieldAccess, so while it went unrecognised here the literal stayed a Go
// bool and ClickHouse refused the comparison outright:
//
//	Code: 386. DB::Exception: There is no supertype for types String, UInt8
//	because some of them are String/FixedString/Enum and some of them are
//	not: while executing function equals on arguments
//	if(mapContainsKey(SpanAttributes, 'cache.hit'_String),
//	   arrayElement(SpanAttributes, 'cache.hit'_String),
//	   ResourceAttributes.key_cache.hit) String,
//	1_UInt8 UInt8. (NO_COMMON_TYPE)
//
// — a 502 on every `{ .cache.hit = true }`, in both polarities, while
// `{ span.cache.hit = true }` and `{ resource.cache.hit = true }` both
// answered. (chDB renders the same exception with `Bool` where production
// ClickHouse says `UInt8`; the operand types are the same mismatch.) It was
// exactly one cell of the scope x literal-kind matrix: unscoped int, float,
// string, regex and ordered comparison all answered, because those route
// through coerceFieldAccess / lowerStatic, which already knew the shape.
//
// Skipped when the FieldAccess side is a numeric materialized column
// (FieldAccess.MaterializedColumnNumeric, cerberus issue #2869): that
// column is a real ClickHouse numeric type, not the String carrier
// boolToString's rewrite assumes, so stringifying the literal would turn a
// harmless (if semantically odd) `span.http.status_code = true` into a
// NO_COMMON_TYPE error instead of a Bool-vs-Int32 compare ClickHouse
// already accepts on its own.
func coerceBoolFieldAccess(op chplan.BinaryOp, lhs, rhs chplan.Expr) (chplan.Expr, chplan.Expr) {
	if op != chplan.OpEq && op != chplan.OpNe {
		return lhs, rhs
	}
	boolToString := func(e chplan.Expr) chplan.Expr {
		b, ok := e.(*chplan.LitBool)
		if !ok {
			return e
		}
		if b.V {
			return &chplan.LitString{V: "true"}
		}
		return &chplan.LitString{V: "false"}
	}
	// Either operand may be the attribute read; the OTHER one is the bool
	// literal to stringify. Both spellings of the read qualify — the
	// unscoped `.cache.hit` resolves to the same String-valued map cells as
	// `span.cache.hit`, and reading only the scoped shape here is what made
	// `{ .cache.hit = true }` reach ClickHouse as `String = UInt8` and come
	// back as a 502 (NO_COMMON_TYPE) where its scoped spelling answered.
	if arms, _, ok := attributeReadArms(lhs); ok {
		if readsNumericColumn(arms) {
			return lhs, rhs
		}
		return lhs, boolToString(rhs)
	}
	if arms, _, ok := attributeReadArms(rhs); ok {
		if readsNumericColumn(arms) {
			return lhs, rhs
		}
		return boolToString(lhs), rhs
	}
	return lhs, rhs
}

// coerceNumericFieldAccess wraps FieldAccess children in toFloat64(...)
// when the parent Binary needs numeric semantics:
//
//   - Arithmetic ops (+ / - / * / / / % / ^) always coerce both sides,
//     recursing into nested arithmetic so a chain like `.a + .b + .c`
//     yields `toFloat64(.a) + toFloat64(.b) + toFloat64(.c)`.
//
//   - Comparison ops (= / != / < / <= / > / >=) coerce both sides only
//     when at least one side is a numeric expression (literal int /
//     float, an arithmetic Binary, or an already-coerced FuncCall).
//     The "both sides" rule covers commutative comparisons where the
//     literal appears on the left (`500 <= span.http.status_code`).
//
//   - Regex / logical ops (=~ / !~ / AND / OR) leave both sides alone
//     because their operands are strings or booleans.
//
// FieldAccess that resolves to an intrinsic column (e.g. Duration,
// already Int64) doesn't reach this path — intrinsics lower to a
// ColumnRef, not a FieldAccess. So the wrap is restricted to the
// Map(String, String) carriers by construction.
//
// numericPeer is the caller's answer to the question the lowered
// expressions cannot answer for themselves: does the SOURCE query put a
// statically numeric operand on one side? A numeric intrinsic (duration,
// childCount, a nested-set position, traceDuration) lowers to a bare
// ColumnRef, which isNumericExpr deliberately does not treat as numeric —
// it cannot tell Duration from SpanName. Without the hint
// `{ duration > span.foo }` emitted `Duration > SpanAttributes['foo']`,
// a UInt64-vs-String compare ClickHouse rejects with NO_COMMON_TYPE,
// aborting the whole query (issue #2033). The reference backend types
// attributes per span instead: a span whose `foo` is not a number simply
// does not match. The OrNull wrap reproduces exactly that — unparseable
// values evaluate NULL and WHERE drops the row.
func coerceNumericFieldAccess(op chplan.BinaryOp, lhs, rhs chplan.Expr, numericPeer bool) (chplan.Expr, chplan.Expr) {
	if isArithmeticOp(op) {
		return coerceFieldAccess(lhs), coerceFieldAccess(rhs)
	}
	if isComparisonOp(op) && (numericPeer || isNumericExpr(lhs) || isNumericExpr(rhs)) {
		return coerceFieldAccess(lhs), coerceFieldAccess(rhs)
	}
	// Two bare attribute accesses under an ORDERING comparison (`span.a > span.b`,
	// `a <= b`) carry numeric intent: Tempo compares them by their typed value,
	// but OTel-CH stores every attribute as String, so a raw compare is
	// lexicographic — `'10' > '5'` is false. Coerce both via toFloat64OrNull, the
	// same path the literal-hint branch above takes. Equality (`=` / `!=`) stays a
	// string compare (the common attribute-equality / label-matcher case); a
	// legitimately-string ordering compare coerces to NULL and drops — the
	// identical trade-off the literal-hint path already accepts.
	if isOrderingComparisonOp(op) {
		if isAttributeRead(lhs) && isAttributeRead(rhs) {
			return coerceFieldAccess(lhs), coerceFieldAccess(rhs)
		}
	}
	return lhs, rhs
}

// binaryHasNumericOperand reports whether either operand of b resolves to
// a NUMERIC ClickHouse expression — the numericPeer answer
// coerceNumericFieldAccess needs and cannot derive from the lowered tree.
//
// The question is deliberately asked of the SOURCE operands rather than of
// the lowered plan: a numeric intrinsic and a string intrinsic both lower
// to a bare ColumnRef, indistinguishable downstream.
//
// It is answered from the COLUMN each intrinsic resolves to rather than
// from the language's static type, because the two answer different
// questions — the type system says what the value means, the schema says
// what ClickHouse will compare. They agree today over every intrinsic the
// parser can produce, and this file is the one that has to be right when
// they stop agreeing.
func binaryHasNumericOperand(b *traceql.BinaryOperation) bool {
	return numericIntrinsicOperand(b.LHS) || numericIntrinsicOperand(b.RHS)
}

// numericIntrinsicOperand reports whether e is an attribute reference to
// an intrinsic backed by a numeric column.
func numericIntrinsicOperand(e traceql.FieldExpression) bool {
	a, ok := fieldExprAttribute(e)
	return ok && numericIntrinsicColumn(a.Intrinsic)
}

// numericIntrinsicColumn lists the intrinsics whose lowering yields a
// numeric ClickHouse expression: the durations (Duration, the per-trace
// max(end)-min(start) aggregate, an event's offset from span start), the
// child count, and the synthetic nested-set positions. Every other
// intrinsic resolves to a String column, where a comparison against an
// attribute needs no coercion because the attribute maps are String-valued
// too.
// The scoped spellings need no entries of their own: the parser
// normalises `span:duration` onto IntrinsicDuration and `trace:duration`
// onto IntrinsicTraceDuration (scopedIntrinsic in ast/parser.go), so the
// ScopedIntrinsic* constants never reach lowering.
func numericIntrinsicColumn(i traceql.Intrinsic) bool {
	switch i {
	case traceql.IntrinsicDuration,
		traceql.IntrinsicTraceDuration,
		traceql.IntrinsicEventTimeSinceStart,
		traceql.IntrinsicChildCount,
		traceql.IntrinsicNestedSetLeft, traceql.IntrinsicNestedSetRight,
		traceql.IntrinsicNestedSetParent:
		return true
	}
	return false
}

// isOrderingComparisonOp reports whether op is an ordering comparison
// (`<` `<=` `>` `>=`) — the comparison subset that implies numeric intent on two
// attribute operands. Equality (`=` `!=`) is excluded: attribute equality is
// string-valued (label-matcher semantics).
func isOrderingComparisonOp(op chplan.BinaryOp) bool {
	switch op {
	case chplan.OpLt, chplan.OpLe, chplan.OpGt, chplan.OpGe:
		return true
	}
	return false
}

// attributeReadArms decomposes a lowered attribute read into the
// FieldAccess value arms it can resolve to, plus the function that puts a
// rewritten set of arms back into the same shape. ok is false for anything
// that is not an attribute read (an intrinsic ColumnRef, a literal, an
// already-coerced FuncCall).
//
// There are exactly two shapes, and this is the ONLY function that knows
// that:
//
//   - a scoped read (`span.x` / `resource.x`) is one *chplan.FieldAccess,
//     and rebuilding it is just taking the single rewritten arm;
//   - an unscoped read (`.x`) is unscopedAttributeExpr's coalesce,
//     `if(mapContains(span,'x'), span['x'], resource['x'])`, whose two
//     value arms are ordinary FieldAccess reads and whose condition is not
//     a value at all — rebuilding it keeps the condition and swaps the arms.
//
// Three callers need that decomposition for three different reasons —
// numericAttributeValue rewrites the arms, attributeExistsPredicate folds them
// into an existence probe, and coerceBoolFieldAccess only asks what kind of
// column they are — which is why this returns the arms AND a rebuild rather
// than being a plain map: a caller that does not rewrite ignores the
// rebuild, and no caller has to restate the shape.
//
// It exists because restating it is how the same bug kept reopening. Each
// helper was written against the scoped shape, and each in turn silently
// mishandled the unscoped one: numeric comparison reverted to a
// lexicographic string compare until coerceFieldAccess grew an arm for it,
// `{ .attr = "string" }` matched nothing until #3203 stopped isNumericExpr
// classifying the coalesce as numeric, and a bool literal stayed a
// ClickHouse UInt8 against a String column — a 502 on every
// `{ .cache.hit = true }` — until coerceBoolFieldAccess grew one too.
func attributeReadArms(e chplan.Expr) (arms []*chplan.FieldAccess, rebuild func([]chplan.Expr) chplan.Expr, ok bool) {
	switch v := e.(type) {
	case *chplan.FieldAccess:
		return []*chplan.FieldAccess{v}, func(rewritten []chplan.Expr) chplan.Expr {
			return rewritten[0]
		}, true
	case *chplan.FuncCall:
		if v.Fn != chplan.FnIf || len(v.Args) != 3 {
			return nil, nil, false
		}
		span, spanOK := v.Args[1].(*chplan.FieldAccess)
		resource, resourceOK := v.Args[2].(*chplan.FieldAccess)
		if !spanOK || !resourceOK {
			return nil, nil, false
		}
		cond := v.Args[0]
		return []*chplan.FieldAccess{span, resource}, func(rewritten []chplan.Expr) chplan.Expr {
			return &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{cond, rewritten[0], rewritten[1]}}
		}, true
	}
	return nil, nil, false
}

// readsNumericColumn reports whether any arm of an attribute read is routed
// to a materialized column of a native ClickHouse numeric type
// (schema.MaterializedColumnKindNumeric, cerberus issue #2869).
//
// Such a column is Nullable and DEFAULT to<Type>OrNull(<map>[<key>]), so it
// already carries both the numeric type and the "NULL for absent or
// non-numeric" semantics its callers would otherwise be synthesising:
// coerceBoolFieldAccess leaves the bool operand unstringified and
// attributeExistsPredicate builds no existence probe. That holds for a read
// whose every arm is such a column, as the scoped `span.http.status_code`
// is.
//
// It does not hold for a mixed unscoped read, whose span arm is a numeric
// column and whose resource arm is the String map (`.http.status_code`).
// The test answers true for it, and the read reaches ClickHouse as
// if(cond, Nullable(Int32), String), which has no common type: ClickHouse
// rejects it with code 386. A string, regex or bool comparison over that
// read fails that way (#4587). numericAttributeValue does not call this
// test: it converts each arm by its own carrier, so the two sides meet as
// numbers.
func readsNumericColumn(arms []*chplan.FieldAccess) bool {
	for _, arm := range arms {
		if arm.MaterializedColumnNumeric {
			return true
		}
	}
	return false
}

// coerceFieldAccess converts every attribute read inside expr to its
// number (numericAttributeValue, read as Float64), recursing into
// arithmetic Binary nodes so a nested `.a + .b` becomes
// `toFloat64OrNull(.a) + toFloat64OrNull(.b)`. Non-arithmetic
// sub-expressions (literals, ColumnRefs, FuncCalls already produced by a
// deeper coercion) pass through unchanged.
func coerceFieldAccess(expr chplan.Expr) chplan.Expr {
	// Arithmetic recurses before the attribute-read decomposition: `.a + .b`
	// is not an attribute read, it is a tree of two of them.
	if v, ok := expr.(*chplan.Binary); ok && isArithmeticOp(v.Op) {
		return &chplan.Binary{
			Op:    v.Op,
			Left:  coerceFieldAccess(v.Left),
			Right: coerceFieldAccess(v.Right),
		}
	}
	value, _ := numericAttributeValue(expr, chplan.FnToFloat64OrNull)
	return value
}

// numericAttributeValue returns the number an attribute read holds, read
// from whichever carrier holds it, and reports whether expr was an
// attribute read at all. Anything else — an intrinsic ColumnRef, a
// literal, an already-converted FuncCall — comes back unchanged, with
// false. It is the one place a numeric reading of an attribute is built:
// the filter path's comparisons and arithmetic (coerceFieldAccess), the
// integer arithmetic operands (lowerIntegerOperand), the `!` operand's
// type probe (negateAttributeValue), the spanset aggregates
// (scalarAggLeaf), the `*_over_time` metrics (metricsAggregateAttr) and
// histogram_over_time (lowerMetricsHistogramOverTime) all call it.
//
// parse is the String-to-number conversion: FnToFloat64OrNull for a value
// read as any number, FnToInt64OrNull for one only an integer qualifies
// as. Each arm of the read (attributeReadArms: one for a scoped read, the
// span and resource sides for an unscoped one) is converted by its own
// carrier:
//
//   - the attribute map (Map(String, String)) and the JSON attribute column
//     both read as a String — chsql renders a JSON-strategy FieldAccess as
//     the path's String subcolumn coalesced to the empty string
//     (jsonAttrCoalesce), the same text a Map subscript answers, the empty
//     string for an absent key included — so the arm is wrapped in parse.
//     That read sees a JSON value only when it is a JSON string; a JSON
//     number or bool reads as absent (#4588);
//   - a numeric materialized column (FieldAccess.MaterializedColumnNumeric,
//     e.g. Nullable(Int32) for http.status_code) is already the number,
//     provisioned DEFAULT to<Type>OrNull(<map>[<key>]) (see
//     schema.NumericMaterializedAttributeColumnType), so the arm is read as
//     it is: parse takes only a String, and ClickHouse rejects the column
//     with ILLEGAL_TYPE_OF_ARGUMENT;
//   - a String-typed materialized column holds the map's text and is
//     wrapped like the map.
//
// Per arm rather than per read because an unscoped read can mix them: only
// the span side of `.http.status_code` is a materialized column, and
// if(cond, Nullable(Int32), String) has no common type — ClickHouse
// rejects it before any conversion of the whole if() could run. With each
// arm converted the two sides meet as numbers.
//
// The parse is the OrNull form, so every carrier answers NULL for a span
// that does not carry the attribute or carries something that is not a
// number of the asked kind, as the numeric column already does: a bare
// cast aborts the whole query on the first such span (ClickHouse "Cannot
// parse string"), and OrZero would count the span as a real 0. NULL is
// what WHERE drops and every ClickHouse aggregate skips; how that matches
// reference Tempo is each caller's to state, because it differs by path
// (scalarAggLeaf, metricsAggregateAttr, lowerMetricsHistogramOverTime).
//
// The String carriers keep no record of the attribute's OTel type, so a
// string attribute whose text is a number reads as that number here, where
// reference Tempo reads a string as no number at all (Static.Float is NaN
// for TypeString). #4595 tracks that divergence.
func numericAttributeValue(expr chplan.Expr, parse chplan.Fn) (chplan.Expr, bool) {
	arms, rebuild, ok := attributeReadArms(expr)
	if !ok {
		return expr, false
	}
	values := make([]chplan.Expr, len(arms))
	for i, arm := range arms {
		if arm.MaterializedColumnNumeric {
			values[i] = arm
			continue
		}
		values[i] = &chplan.FuncCall{Fn: parse, Args: []chplan.Expr{arm}}
	}
	return rebuild(values), true
}

// isAttributeRead reports whether e reads an attribute value: either a
// scoped FieldAccess or the unscoped span-then-resource coalesce
// unscopedAttributeExpr builds. Both carry the same "bare attribute"
// numeric intent under an ordering comparison, so both must answer yes or
// `.a > .b` silently reverts to a lexicographic string compare while
// `span.a > span.b` does not.
func isAttributeRead(e chplan.Expr) bool {
	switch v := e.(type) {
	case *chplan.FieldAccess:
		return true
	case *chplan.FuncCall:
		return v.Fn == chplan.FnIf && len(v.Args) == 3 &&
			isAttributeRead(v.Args[1]) && isAttributeRead(v.Args[2])
	}
	return false
}

// isArithmeticOp reports whether op is one of the numeric arithmetic
// operators where both operands must compute as numbers.
func isArithmeticOp(op chplan.BinaryOp) bool {
	switch op {
	case chplan.OpAdd, chplan.OpSub, chplan.OpMul, chplan.OpDiv, chplan.OpMod, chplan.OpPow:
		return true
	}
	return false
}

// isComparisonOp reports whether op is one of the value-comparison
// operators eligible for numeric-attribute coercion. Excludes regex
// (=~ / !~) which operate on strings, and AND / OR which compose
// booleans.
func isComparisonOp(op chplan.BinaryOp) bool {
	switch op {
	case chplan.OpEq, chplan.OpNe, chplan.OpLt, chplan.OpLe, chplan.OpGt, chplan.OpGe:
		return true
	}
	return false
}

// isNumericExpr reports whether expr has numeric semantics on the CH
// side — a numeric literal, an arithmetic Binary, a FuncCall (which in
// this lowering only comes from a prior toFloat64 wrap), or a FieldAccess
// routed to a numeric materialized column (cerberus issue #2869). Used to
// decide whether a comparison's "other side" needs a numeric peer, which
// is what triggers FieldAccess coercion.
//
// The FieldAccess case matters for a comparison BETWEEN two attributes,
// e.g. `span.http.status_code = span.some_string_attr`: without it,
// neither side looks numeric to this function, coerceNumericFieldAccess's
// equality branch never fires, and the numeric materialized column (a
// real Int32) would be compared directly against the other side's String
// map subscript — a ClickHouse NO_COMMON_TYPE error. Counting it as
// numeric makes the OTHER (String) side get wrapped in toFloat64OrNull,
// same as it already would have if the numeric side were a literal.
//
// ColumnRef deliberately does NOT count as numeric here: the only
// intrinsic ColumnRef that's numeric in OTel-CH is Duration, and a
// `Duration > 100ms` comparison doesn't need attribute coercion (both
// sides are already typed Int64). Treating ColumnRef as non-numeric
// keeps `{ name = "checkout" }` (string intrinsic) from incorrectly
// triggering toFloat64 wraps on the literal side.
func isNumericExpr(expr chplan.Expr) bool {
	if b, ok := expr.(*chplan.Binary); ok {
		return isArithmeticOp(b.Op)
	}
	switch v := expr.(type) {
	case *chplan.LitInt, *chplan.LitFloat:
		return true
	case *chplan.FuncCall:
		// An UNSCOPED attribute read is itself a FuncCall — the
		// `if(mapContains(span,'k'), span['k'], resource['k'])`
		// span-then-resource coalesce unscopedAttributeExpr builds — and it
		// is String-valued, exactly like the scoped FieldAccess it stands in
		// for. Answering "numeric" for it made `{ .duration = "slow" }`
		// coerce both sides through toFloat64OrNull, so the string compare
		// became NULL = 'slow' and the query matched nothing where reference
		// Tempo matches the span. Every other FuncCall reaching an operand
		// position here is a numeric helper or arithmetic.
		return !isAttributeRead(v)
	case *chplan.FieldAccess:
		return v.MaterializedColumnNumeric
	}
	return false
}

// lowerNestedSetBinary intercepts comparisons against the nested-set
// intrinsics (`nestedSetParent` / `nestedSetLeft` / `nestedSetRight`).
//
// Tempo materialises a nested-set tree model per trace at ingest time:
// every span gets left/right interval bounds plus the parent's left
// bound, with root spans carrying nestedSetParent == -1, rooted non-root
// spans a positive position (>= 1), and spans unreachable from a real root
// left at 0. The OTel-CH schema has no
// equivalent columns, but cerberus recomputes the exact numbering at
// query time from the (TraceId, SpanId, ParentSpanId) adjacency via
// chplan.NestedSetAnnotate (see select.go / nested_set_annotate.go).
//
// Two lowering shapes result:
//
//   - A `nestedSetParent <op> <int>` idiom whose truth is expressible from
//     raw root-ness even across the unnumbered-0 domain (e.g.
//     `nestedSetParent < 0`, what
//     Grafana's Traces Drilldown stamps on every query) reduces to a
//     cheap `ParentSpanId = ”` / `!= ”` test with no annotation pass.
//   - Every other position-dependent comparison
//     (`nestedSetParent = 5`, `nestedSetLeft > 0`,
//     `nestedSetParent = span.a`, float literals, …) compares against
//     the synthetic NestedSet*Column the annotation pass materialises.
//     lowerSpansetFilter detects the synthetic column reference and
//     wraps the scan in a NestedSetAnnotate so the recursive numbering
//     CTE backs the column. This matches reference Tempo's content, not
//     just its 2xx status.
//
// Returns handled=false when neither side references a nested-set
// intrinsic (the caller continues with generic lowering).
func lowerNestedSetBinary(b *traceql.BinaryOperation, op chplan.BinaryOp, s schema.Traces) (chplan.Expr, bool, error) {
	var attr traceql.Attribute
	var other traceql.FieldExpression
	flipped, negated := false, false
	if a, neg, ok := nestedSetIntrinsicOperand(b.LHS); ok {
		attr, other, negated = a, b.RHS, neg
	} else if a, neg, ok := nestedSetIntrinsicOperand(b.RHS); ok {
		attr, other, flipped, negated = a, b.LHS, true, neg
	} else {
		return nil, false, nil
	}
	if flipped {
		op = flipComparisonOp(op)
	}
	if negated {
		// `-nestedSetParent = 2` means `nestedSetParent = -2`: negating one
		// side of a comparison flips its direction exactly like swapping the
		// operands does (flipComparisonOp is its own inverse either way), and
		// the other side is negated in turn — folded directly when it is
		// already a literal (matching how the parser folds a unary minus over
		// a constant elsewhere), or wrapped in a UnaryOperation so it goes
		// through lowerUnaryMinus's existing span-referencing path when it
		// is not.
		op = flipComparisonOp(op)
		if lit, ok := fieldExprStatic(other); ok {
			negatedLit, ok := traceql.NegateStatic(lit)
			if !ok {
				return nil, true, fmt.Errorf("traceql: cannot negate a %s literal", lit.Type)
			}
			other = &negatedLit
		} else {
			other = &traceql.UnaryOperation{Op: traceql.OpSub, Expression: other}
		}
	}

	// Fast path: a `nestedSetParent <op> <int-literal>` comparison whose
	// truth is expressible from ParentSpanId root-ness across all three
	// domains (root=-1, unnumbered=0, rooted non-root>=1) reduces without a
	// recursive numbering pass.
	if attr.Intrinsic == traceql.IntrinsicNestedSetParent {
		if lit, ok := fieldExprStatic(other); ok && lit.Type == traceql.TypeInt {
			if expr, ok := rootnessReduction(op, lit, s); ok {
				return expr, true, nil
			}
		}
	}

	// General path: compare against the synthetic nested-set column the
	// annotation pass materialises. The other operand lowers normally
	// (literal, span attribute, …); numeric coercion wraps any Map
	// subscript so an `= span.a` comparison resolves Int64-vs-Float.
	col, ok := nestedSetColumn(attr.Intrinsic)
	if !ok {
		return nil, true, fmt.Errorf("traceql: intrinsic %s is not a nested-set position", attr.Intrinsic)
	}
	rhs, err := lowerFieldExpr(other, s)
	if err != nil {
		return nil, true, err
	}
	left := chplan.Expr(&chplan.ColumnRef{Name: col})
	// The nested-set columns are Int64 positions, so the comparison always
	// has a numeric side even when the AST operand order was flipped.
	left, rhs = coerceNumericFieldAccess(op, left, rhs, true)
	return &chplan.Binary{Op: op, Left: left, Right: rhs}, true, nil
}

const (
	// rootSpanNestedSetParent is Tempo's sentinel for a real root span.
	rootSpanNestedSetParent int64 = -1
	// unnumberedNestedSetParent is Tempo's zero value for an orphan, cycle,
	// or any other span its root-seeded walk cannot reach.
	unnumberedNestedSetParent int64 = 0
)

// rootnessReduction returns the cheap ParentSpanId-based predicate for a
// `nestedSetParent <op> <int>` comparison whose result can be represented by
// ParentlessCond, its negation, or a constant across Tempo's
// root (-1), unnumbered (0), and rooted non-root (>=1) domains. It reports
// ok=false when distinguishing an orphan from a rooted non-root requires the
// annotation pass.
func rootnessReduction(op chplan.BinaryOp, lit traceql.Static, s schema.Traces) (chplan.Expr, bool) {
	v64, _ := lit.Int()
	v := int64(v64)
	root, err := evalIntCmp(rootSpanNestedSetParent, op, v)
	if err != nil {
		return nil, false
	}
	unnumbered, err := evalIntCmp(unnumberedNestedSetParent, op, v)
	if err != nil {
		return nil, false
	}
	rootedNonRoot, constant := nonRootCmpConstant(op, v)
	if !constant {
		return nil, false
	}
	// A span-level root is a span without a parent (ParentlessCond).
	switch {
	case root && !unnumbered && !rootedNonRoot:
		return parentlessIn(s.ParentSpanIDColumn, false), true
	case !root && unnumbered && rootedNonRoot:
		return parentlessIn(s.ParentSpanIDColumn, true), true
	case root == unnumbered && unnumbered == rootedNonRoot:
		return &chplan.LitBool{V: root}, true
	default:
		return nil, false
	}
}

// nestedSetIntrinsicAttr returns the attribute when e references one of
// the nested-set intrinsics.
func nestedSetIntrinsicAttr(e traceql.FieldExpression) (traceql.Attribute, bool) {
	a, ok := fieldExprAttribute(e)
	if !ok {
		return traceql.Attribute{}, false
	}
	switch a.Intrinsic {
	case traceql.IntrinsicNestedSetParent, traceql.IntrinsicNestedSetLeft, traceql.IntrinsicNestedSetRight:
		return a, true
	}
	return traceql.Attribute{}, false
}

// nestedSetIntrinsicOperand is nestedSetIntrinsicAttr extended to see
// through a leading unary minus — `-nestedSetParent` parses to
// UnaryOperation{OpSub, Attribute(nestedSetParent)} (issue #2159's
// rejection-parity gap: reference Tempo accepts `{ -nestedSetParent = 2 }`,
// cerberus previously fell through to lowerAttributeExpr's blanket
// nested-set rejection because the fast/general paths below only ever
// matched a BARE attribute operand). negated reports whether e was such a
// wrapped form, so the caller can push the negation onto the other side of
// the comparison instead.
func nestedSetIntrinsicOperand(e traceql.FieldExpression) (attr traceql.Attribute, negated, ok bool) {
	if a, ok := nestedSetIntrinsicAttr(e); ok {
		return a, false, true
	}
	u, ok := asUnaryOperation(e)
	if !ok || u.Op != traceql.OpSub {
		return traceql.Attribute{}, false, false
	}
	a, ok := nestedSetIntrinsicAttr(u.Expression)
	if !ok {
		return traceql.Attribute{}, false, false
	}
	return a, true, true
}

// fieldExprStatic unwraps a FieldExpression into its Static literal
// (pointer or value form).
func fieldExprStatic(e traceql.FieldExpression) (traceql.Static, bool) {
	switch v := e.(type) {
	case *traceql.Static:
		if v == nil {
			return traceql.Static{}, false
		}
		return *v, true
	case traceql.Static:
		return v, true
	}
	return traceql.Static{}, false
}

// evalIntCmp evaluates `a op v` for two int64s. Errors on non-comparison
// ops (arithmetic / regex / logical never reach the nested-set path
// with a valid TraceQL parse, but fail loudly rather than guess).
func evalIntCmp(a int64, op chplan.BinaryOp, v int64) (bool, error) {
	switch op {
	case chplan.OpEq:
		return a == v, nil
	case chplan.OpNe:
		return a != v, nil
	case chplan.OpLt:
		return a < v, nil
	case chplan.OpLe:
		return a <= v, nil
	case chplan.OpGt:
		return a > v, nil
	case chplan.OpGe:
		return a >= v, nil
	}
	return false, fmt.Errorf("traceql: operator %s is unsupported on nestedSetParent", op)
}

// nonRootCmpConstant reports whether `p op v` has the same truth value
// for every possible non-root nested-set parent position p (p >= 1),
// and what that value is. When the result varies with p the comparison
// needs real nested-set positions and cannot be lowered.
func nonRootCmpConstant(op chplan.BinaryOp, v int64) (value, constant bool) {
	switch op {
	case chplan.OpEq:
		if v < 1 {
			return false, true
		}
	case chplan.OpNe:
		if v < 1 {
			return true, true
		}
	case chplan.OpLt:
		if v <= 1 {
			return false, true
		}
	case chplan.OpLe:
		if v < 1 {
			return false, true
		}
	case chplan.OpGt:
		if v < 1 {
			return true, true
		}
	case chplan.OpGe:
		if v <= 1 {
			return true, true
		}
	}
	return false, false
}

// lowerNestedIntrinsicBinary intercepts comparisons against the nested
// intrinsics (`event:name` / `link:traceID` / `link:spanID`), which map
// to direct subfields of the OTel-CH Nested columns — Events.Name,
// Links.TraceId, Links.SpanId — rather than to a flat span column or
// the per-row Attributes map. The lowering is a chplan.NestedArrayExists
// with an empty Key: the emitter compares each Nested-array element
// directly (`arrayExists(x -> x <op> <literal>, Events.Name)`).
//
// Returns handled=false when neither side references a nested intrinsic
// (the caller continues with the next interception / generic lowering).
func lowerNestedIntrinsicBinary(b *traceql.BinaryOperation, op chplan.BinaryOp, s schema.Traces) (chplan.Expr, bool, error) {
	build := func(a traceql.Attribute, valueSide traceql.FieldExpression, valueOp chplan.BinaryOp) (chplan.Expr, bool, error) {
		col, sub, ok := nestedIntrinsicTarget(a, s)
		if !ok {
			return nil, false, nil
		}
		val, err := lowerFieldExpr(valueSide, s)
		if err != nil {
			return nil, true, err
		}
		return &chplan.NestedArrayExists{
			Column:   col,
			SubField: sub,
			Op:       valueOp,
			Value:    val,
		}, true, nil
	}
	if a, ok := fieldExprAttribute(b.LHS); ok {
		if expr, handled, err := build(a, b.RHS, op); handled {
			return expr, true, err
		}
	}
	if a, ok := fieldExprAttribute(b.RHS); ok {
		if expr, handled, err := build(a, b.LHS, flipComparisonOp(op)); handled {
			return expr, true, err
		}
	}
	return nil, false, nil
}

// nestedIntrinsicTarget maps a nested intrinsic to (Nested column,
// subfield). Returns ok=false for every other attribute, or when the
// configured schema has no column for the scope.
func nestedIntrinsicTarget(a traceql.Attribute, s schema.Traces) (col, sub string, ok bool) {
	switch a.Intrinsic {
	case traceql.IntrinsicEventName:
		if s.EventsColumn == "" {
			return "", "", false
		}
		return s.EventsColumn, eventName, true
	case traceql.IntrinsicLinkTraceID:
		if s.LinksColumn == "" {
			return "", "", false
		}
		return s.LinksColumn, linkTraceID, true
	case traceql.IntrinsicLinkSpanID:
		if s.LinksColumn == "" {
			return "", "", false
		}
		return s.LinksColumn, linkSpanID, true
	}
	return "", "", false
}

// lowerNestedAttrBinary recognises the
//
//	<link|event>.<name> <op> <literal>
//
// shape and returns a chplan.NestedArrayExists. The LHS/RHS may be in
// either order in upstream TraceQL ASTs; we normalise so the attribute
// reference is always the implicit `x[?]` and the literal is the RHS
// of the comparison. Returns ok=false when neither side is a link- or
// event-scoped attribute (the caller falls back to flat Binary lowering).
func lowerNestedAttrBinary(b *traceql.BinaryOperation, op chplan.BinaryOp, s schema.Traces) (chplan.Expr, bool) {
	if lhsAttr, ok := nestedScopedAttr(b.LHS); ok {
		col, key, ok := nestedAttrTarget(lhsAttr, s)
		if !ok {
			return nil, false
		}
		val, err := lowerFieldExpr(b.RHS, s)
		if err != nil {
			return nil, false
		}
		return &chplan.NestedArrayExists{
			Column:   col,
			SubField: nestedAttributes,
			Key:      key,
			Op:       op,
			Value:    val,
		}, true
	}
	if rhsAttr, ok := nestedScopedAttr(b.RHS); ok {
		col, key, ok := nestedAttrTarget(rhsAttr, s)
		if !ok {
			return nil, false
		}
		val, err := lowerFieldExpr(b.LHS, s)
		if err != nil {
			return nil, false
		}
		return &chplan.NestedArrayExists{
			Column:   col,
			SubField: nestedAttributes,
			Key:      key,
			Op:       flipComparisonOp(op),
			Value:    val,
		}, true
	}
	return nil, false
}

// nestedScopedAttr returns the attribute if e is a link- or event-scoped
// attribute reference (pointer or value form), so callers can branch
// without re-running the same type-switch twice.
func nestedScopedAttr(e traceql.FieldExpression) (traceql.Attribute, bool) {
	switch v := e.(type) {
	case *traceql.Attribute:
		if v == nil {
			return traceql.Attribute{}, false
		}
		if v.Scope == traceql.AttributeScopeLink || v.Scope == traceql.AttributeScopeEvent {
			return *v, true
		}
	case traceql.Attribute:
		if v.Scope == traceql.AttributeScopeLink || v.Scope == traceql.AttributeScopeEvent {
			return v, true
		}
	}
	return traceql.Attribute{}, false
}

// nestedAttrTarget maps a link- / event-scoped attribute to the Nested
// parent column it lives under (LinksColumn or EventsColumn) plus the
// attribute key to look up inside each row's Attributes map. Returns
// ok=false when the configured schema has no column for that scope —
// the caller falls back to the generic lowering and the resulting SQL
// will error at emit time (better than silently writing the wrong
// column name).
func nestedAttrTarget(a traceql.Attribute, s schema.Traces) (col, key string, ok bool) {
	switch a.Scope {
	case traceql.AttributeScopeLink:
		if s.LinksColumn == "" {
			return "", "", false
		}
		return s.LinksColumn, a.Name, true
	case traceql.AttributeScopeEvent:
		if s.EventsColumn == "" {
			return "", "", false
		}
		return s.EventsColumn, a.Name, true
	}
	return "", "", false
}

// lowerNestedArrayFold lowers an array operator the parser folds an `||` of
// `=` or `=~`, or an `&&` of `!=` or `!~`, into (OpIn, OpRegexMatchAny,
// OpNotIn, OpRegexMatchNone) when its attribute is an event or link field
// the schema has a column for: the per-element comparisons the unfolded
// spelling lowers to, one chplan.NestedArrayExists per element of elems,
// joined as the fold joined them. An event or link attribute holds its value
// as text, so a non-string element compares as its text. ok is false for
// any other attribute, which the caller lowers as the unfolded spelling's
// generic lowering does.
func lowerNestedArrayFold(op traceql.Operator, attr traceql.Attribute, elems []chplan.Expr, s schema.Traces) (chplan.Expr, bool) {
	col, sub, ok := nestedIntrinsicTarget(attr, s)
	key := ""
	if !ok {
		if _, nested := nestedScopedAttr(attr); !nested {
			return nil, false
		}
		sub = nestedAttributes
		if col, key, ok = nestedAttrTarget(attr, s); !ok {
			return nil, false
		}
		elems = literalTexts(elems)
	}
	elemOp, combine := foldElementOps(op)
	var tree chplan.Expr
	for _, elem := range elems {
		cmp := &chplan.NestedArrayExists{Column: col, SubField: sub, Key: key, Op: elemOp, Value: elem}
		if tree == nil {
			tree = cmp
			continue
		}
		tree = &chplan.Binary{Op: combine, Left: tree, Right: cmp}
	}
	return tree, true
}

// foldElementOps returns, for an array operator the parser folds a chain of
// comparisons into, the comparison each element takes and the connective
// that joins them: `=` under OR for OpIn, `!=` under AND for OpNotIn, `=~`
// under OR for OpRegexMatchAny and `!~` under AND for OpRegexMatchNone.
func foldElementOps(op traceql.Operator) (elem, combine chplan.BinaryOp) {
	switch op {
	case traceql.OpNotIn:
		return chplan.OpNe, chplan.OpAnd
	case traceql.OpRegexMatchAny:
		return chplan.OpMatch, chplan.OpOr
	case traceql.OpRegexMatchNone:
		return chplan.OpNotMatch, chplan.OpAnd
	}
	return chplan.OpEq, chplan.OpOr
}

// literalTexts returns elems with each integer, float or boolean literal
// replaced by its text, the form a Map(String, String) value holds it in.
func literalTexts(elems []chplan.Expr) []chplan.Expr {
	out := make([]chplan.Expr, len(elems))
	for i, e := range elems {
		switch v := e.(type) {
		case *chplan.LitInt:
			out[i] = &chplan.LitString{V: strconv.FormatInt(v.V, 10)}
		case *chplan.LitFloat:
			out[i] = &chplan.LitString{V: strconv.FormatFloat(v.V, 'f', -1, 64)}
		case *chplan.LitBool:
			out[i] = &chplan.LitString{V: strconv.FormatBool(v.V)}
		default:
			out[i] = e
		}
	}
	return out
}

// flipComparisonOp swaps the direction of an asymmetric comparison so
// `<literal> <op> <attr>` rewrites cleanly to `<attr> <flipped> <literal>`.
// = / != / AND / OR are symmetric and pass through unchanged.
func flipComparisonOp(op chplan.BinaryOp) chplan.BinaryOp {
	switch op {
	case chplan.OpLt:
		return chplan.OpGt
	case chplan.OpLe:
		return chplan.OpGe
	case chplan.OpGt:
		return chplan.OpLt
	case chplan.OpGe:
		return chplan.OpLe
	}
	return op
}

// lowerAttribute resolves a TraceQL attribute reference to a chplan
// expression against the appropriate carrier column.
//
// Scope mapping:
//   - .name (no prefix), span.name → SpanAttributes['name']
//   - resource.name        → ResourceAttributes['name']
//   - intrinsic duration   → Duration
//   - intrinsic name       → SpanName
//   - intrinsic kind       → SpanKind
//   - intrinsic status     → StatusCode
//   - intrinsic statusMessage → StatusMessage
//   - intrinsic traceID    → TraceId
//   - intrinsic spanID     → SpanId
//   - intrinsic parent     → ParentSpanId
//   - intrinsic instrumentation:name    → ScopeName
//   - intrinsic instrumentation:version → ScopeVersion
//
// Intrinsics / scopes with no OTel-CH backing column resolve to the
// reference StaticNil cell — an empty string — when used in a value
// position (`| select(rootName)`, `| by(traceDuration)`, an aggregate
// operand). Reference Tempo executes the missing field to StaticNil,
// which renders as an empty/absent cell and (for by()) collapses every
// span into one nil-keyed group; `/api/search` returns 2xx, so cerberus
// must not 422. The earlier loud-rejection posture was itself the
// wrong_rejection the rejection-parity layer exists to catch. A nested
// intrinsic (event:name / link:traceID / link:spanID) in value position
// is handled by the dedicated group / select paths before reaching
// here; a bare reference that still arrives resolves to the same empty
// cell. Comparisons never reach this path — lowerAbsentFieldBinary /
// lowerTraceScopedBinary / lowerNestedSetBinary / lowerNestedIntrinsicBinary
// intercept them.
func lowerAttribute(a traceql.Attribute, s schema.Traces) (chplan.Expr, error) {
	if a.Intrinsic != traceql.IntrinsicNone {
		if col := intrinsicColumn(a.Intrinsic, s); col != "" {
			return &chplan.ColumnRef{Name: col}, nil
		}
		// Unbacked intrinsic in value position: the missing-cell empty
		// string mirrors reference's StaticNil render.
		return &chplan.LitString{V: ""}, nil
	}
	carrier := s.AttributesColumn
	switch a.Scope {
	case traceql.AttributeScopeNone:
		// An UNSCOPED attribute (`.foo`) is not a span attribute. Reference
		// Tempo's categorizeConditions appends a scope-none condition to
		// BOTH the span and the resource collectors, and its
		// span.AttributeFor resolves the value by NAME with span-first
		// precedence, then resource. Reading only the span map made
		// `{ .service.name = "gateway" }` — an entirely idiomatic query, and
		// the form Grafana's query editor produces for a bare attribute —
		// match nothing, because service.name is a RESOURCE attribute.
		// Silent under-matching, not an error.
		//
		// So resolve the same way: span value when the span map carries the
		// key, resource value otherwise. A coalesce rather than an OR of two
		// predicates, because that is what reference computes — with span
		// attrs {k: "a"} and resource attrs {k: "b"}, `.k = "b"` does NOT
		// match there, and must not here.
		return unscopedAttributeExpr(a.Name, s), nil
	case traceql.AttributeScopeResource:
		carrier = s.ResourceAttributesColumn
	case traceql.AttributeScopeSpan:
		carrier = s.AttributesColumn
	case traceql.AttributeScopeInstrumentation:
		// The upstream OTel-CH traces schema materialises ScopeName /
		// ScopeVersion but no scope-attributes map; a custom
		// instrumentation.<key> is absent on every span. Reference
		// resolves it to StaticNil — the empty missing-key cell — so
		// resolve to '' rather than reading SpanAttributes or rejecting.
		if s.ScopeAttributesColumn == "" {
			return &chplan.LitString{V: ""}, nil
		}
		carrier = s.ScopeAttributesColumn
	}
	matCol := materializedAttributeColumnFor(a.Scope, a.Name, s)
	return &chplan.FieldAccess{
		Source:             &chplan.ColumnRef{Name: carrier},
		Path:               a.Name,
		MaterializedColumn: matCol,
		// Only a genuinely-routed column can be numeric-typed — an
		// unmaterialized FieldAccess always reads the String-valued
		// attribute map, so the kind lookup is skipped entirely rather
		// than asked and discarded (matCol == "" already answers "not
		// numeric" on its own, but skipping avoids a schema lookup keyed
		// on a name that was never routed to a column at all).
		MaterializedColumnNumeric: matCol != "" && schema.MaterializedAttributeColumnKindFor(a.Name) == schema.MaterializedColumnKindNumeric,
	}, nil
}

// unscopedAttributeExpr renders reference Tempo's span-then-resource
// name lookup for an unscoped attribute (`.foo`) as
//
//	if(mapContains(<span attrs>, 'foo'), <span attrs>['foo'], <resource attrs>['foo'])
//
// Each side is a FieldAccess so a materialized column, and the JSON
// attribute strategy, still apply per scope exactly as they do for the
// explicitly-scoped spellings.
//
// Event, link and instrumentation scopes come after resource in
// reference's own order; the OTel-CH traces schema materialises no map for
// them by default, so the two that exist here are the two that can carry a
// value.
func unscopedAttributeExpr(name string, s schema.Traces) chplan.Expr {
	spanSide := attributeFieldAccess(traceql.AttributeScopeSpan, s.AttributesColumn, name, s)
	resourceSide := attributeFieldAccess(traceql.AttributeScopeResource, s.ResourceAttributesColumn, name, s)
	return &chplan.FuncCall{
		Fn: chplan.FnIf,
		Args: []chplan.Expr{
			&chplan.FuncCall{
				Fn: chplan.FnMapContainsKey,
				Args: []chplan.Expr{
					&chplan.ColumnRef{Name: s.AttributesColumn},
					&chplan.LitString{V: name},
				},
			},
			spanSide,
			resourceSide,
		},
	}
}

// attributeFieldAccess builds the scoped map/materialized-column read
// lowerAttribute returns for an explicitly-scoped attribute. Shared so the
// unscoped coalesce above cannot drift from the scoped spellings.
func attributeFieldAccess(scope traceql.AttributeScope, carrier, name string, s schema.Traces) chplan.Expr {
	matCol := materializedAttributeColumnFor(scope, name, s)
	return &chplan.FieldAccess{
		Source:                    &chplan.ColumnRef{Name: carrier},
		Path:                      name,
		MaterializedColumn:        matCol,
		MaterializedColumnNumeric: matCol != "" && schema.MaterializedAttributeColumnKindFor(name) == schema.MaterializedColumnKindNumeric,
	}
}

// materializedAttributeColumnFor reports the schema-provisioned top-level
// column name for a materialized span/resource attribute (cerberus issue
// #2776), or "" when scope/key is not one cerberus was told to route —
// the map-fallback case. Only span and resource scopes carry a materialized
// registry (schema.Traces.MaterializedSpanAttributeColumns /
// MaterializedResourceAttributeColumns); instrumentation-scope attributes
// never reach here (lowerAttribute resolves that scope before calling this
// helper). Both maps are nil unless an operator opted in
// (CERBERUS_SCHEMA_TRACES_MATERIALIZED_ATTRS_ENABLED), matching
// Logs.MaterializedResourceColumns' own nil-means-off contract.
func materializedAttributeColumnFor(scope traceql.AttributeScope, key string, s schema.Traces) string {
	switch scope {
	case traceql.AttributeScopeSpan:
		return s.MaterializedSpanAttributeColumns[key]
	case traceql.AttributeScopeResource:
		return s.MaterializedResourceAttributeColumns[key]
	default:
		return ""
	}
}

func intrinsicColumn(i traceql.Intrinsic, s schema.Traces) string {
	switch i {
	case traceql.IntrinsicDuration:
		return s.DurationColumn
	case traceql.IntrinsicName:
		return s.SpanNameColumn
	case traceql.IntrinsicKind:
		return s.SpanKindColumn
	case traceql.IntrinsicStatus:
		return s.StatusCodeColumn
	case traceql.IntrinsicStatusMessage:
		return s.StatusMessageColumn
	case traceql.IntrinsicTraceID:
		return s.TraceIDColumn
	case traceql.IntrinsicSpanID:
		return s.SpanIDColumn
	case traceql.IntrinsicParent:
		return s.ParentSpanIDColumn
	case traceql.IntrinsicInstrumentationName:
		return s.ScopeNameColumn
	case traceql.IntrinsicInstrumentationVersion:
		return s.ScopeVersionColumn
	}
	return ""
}

// lowerStatic turns a TraceQL Static literal into a chplan literal.
//
// TypeStatus and TypeKind map to the TitleCase string the OTel-CH
// exporter writes into StatusCode / SpanKind. Tempo's Status.String() /
// Kind.String() emits lowercase ("error", "client", …); we re-case
// here so `{ status = error }` matches CH's `'Error'` row.
func lowerStatic(st traceql.Static) (chplan.Expr, error) {
	switch st.Type {
	case traceql.TypeString:
		return &chplan.LitString{V: st.EncodeToString(false)}, nil
	case traceql.TypeInt:
		i, _ := st.Int()
		return &chplan.LitInt{V: int64(i)}, nil
	case traceql.TypeFloat:
		return &chplan.LitFloat{V: st.Float()}, nil
	case traceql.TypeBoolean:
		b, _ := st.Bool()
		return &chplan.LitBool{V: b}, nil
	case traceql.TypeDuration:
		// Durations encode as nanoseconds; emit as int64 since the
		// Duration column in OTel-CH is Int64 ns.
		d, _ := st.Duration()
		return &chplan.LitInt{V: d.Nanoseconds()}, nil
	case traceql.TypeStatus:
		s, ok := st.Status()
		if !ok {
			return nil, fmt.Errorf("traceql: static status literal has no Status() value")
		}
		return &chplan.LitString{V: statusString(s)}, nil
	case traceql.TypeKind:
		k, ok := st.Kind()
		if !ok {
			return nil, fmt.Errorf("traceql: static kind literal has no Kind() value")
		}
		return &chplan.LitString{V: kindString(k)}, nil
	}
	return nil, fmt.Errorf("traceql: static literal type %s is unsupported", st.Type)
}

// statusString maps Tempo's Status enum to the StatusCode string the
// OTel-CH exporter writes. Tempo's Status.String() is lowercase; CH
// rows carry TitleCase ("Unset" / "Ok" / "Error").
func statusString(s traceql.Status) string {
	switch s {
	case traceql.StatusError:
		return "Error"
	case traceql.StatusOk:
		return "Ok"
	case traceql.StatusUnset:
		return "Unset"
	}
	// Defensive: future enum values surface as-is rather than silently
	// producing an empty filter.
	return s.String()
}

// kindString maps Tempo's Kind enum to the SpanKind string the OTel-CH
// exporter writes. Tempo's Kind.String() is lowercase; CH rows carry
// TitleCase ("Internal" / "Client" / "Server" / "Producer" / "Consumer";
// "Unspecified" is the conventional unset value).
func kindString(k traceql.Kind) string {
	switch k {
	case traceql.KindUnspecified:
		return "Unspecified"
	case traceql.KindInternal:
		return "Internal"
	case traceql.KindClient:
		return "Client"
	case traceql.KindServer:
		return "Server"
	case traceql.KindProducer:
		return "Producer"
	case traceql.KindConsumer:
		return "Consumer"
	}
	return k.String()
}

func mapBinaryOp(op traceql.Operator) (chplan.BinaryOp, error) {
	switch op {
	case traceql.OpEqual:
		return chplan.OpEq, nil
	case traceql.OpNotEqual:
		return chplan.OpNe, nil
	case traceql.OpLess:
		return chplan.OpLt, nil
	case traceql.OpLessEqual:
		return chplan.OpLe, nil
	case traceql.OpGreater:
		return chplan.OpGt, nil
	case traceql.OpGreaterEqual:
		return chplan.OpGe, nil
	case traceql.OpRegex:
		return chplan.OpMatch, nil
	case traceql.OpNotRegex:
		return chplan.OpNotMatch, nil
	case traceql.OpAnd:
		return chplan.OpAnd, nil
	case traceql.OpOr:
		return chplan.OpOr, nil
	case traceql.OpAdd:
		return chplan.OpAdd, nil
	case traceql.OpSub:
		return chplan.OpSub, nil
	case traceql.OpMult:
		return chplan.OpMul, nil
	case traceql.OpDiv:
		return chplan.OpDiv, nil
	case traceql.OpMod:
		return chplan.OpMod, nil
	case traceql.OpPower:
		return chplan.OpPow, nil
	}
	return "", fmt.Errorf("traceql: operator %s is unsupported", op)
}
