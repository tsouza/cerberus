// See aggregate.go for the no-reflection / no-pointer-aliasing rule
// covering this file. group(...) and coalesce() lower exclusively
// through the upstream-fork-exposed public fields on
// traceql.GroupOperation / traceql.CoalesceOperation — no reflect, no
// unsafe.

package traceql

import (
	"fmt"
	"slices"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// Aliases for the per-group representative columns emitted by
// `| group(...)` and `| coalesce()`. The /api/search response handler
// decodes these to rebuild spanset rows.
const (
	groupKeyAlias = "GroupKey"
)

// pipelineStage is one lowered pipeline stage in the two forms its readers
// take it in.
//
// Reference Tempo hands every stage the spansets the stage before it
// returned, and its metrics evaluator observes every span of each spanset
// the pipeline returns (grafana/tempo pkg/traceql/ast_execute.go,
// engine_metrics.go). A stage of cerberus's flat-row plan model, by
// contrast, may collapse its spans: a spanset aggregate to one row per
// trace, by() to one row per group, coalesce() to one row per span identity.
// Those rows are what the /api/search envelope reads off the last stage, and
// they carry neither the span columns nor the timestamp a following stage or
// a metrics function reads.
type pipelineStage struct {
	// node is the stage as the /api/search envelope reads it when the stage
	// ends the pipeline.
	node chplan.Node
	// spans is the span rows of every spanset the stage returns — what a
	// following stage, a metrics function and a spanset-operation operand
	// read. They carry every span column.
	spans chplan.Node
	// groupKeys are the keys of the by() stages that split each trace's spans
	// into spansets, in pipeline order; empty means one spanset per trace.
	groupKeys []chplan.Expr
	// spansetAttrs are the attributes reference Tempo gives each spanset the
	// stage returns, in stage order: each by() stage's key and each spanset
	// aggregate's value since the last coalesce(), which returns spansets
	// with none (CoalesceOperation.evaluate). select() adds none
	// (SelectOperation.evaluate); its attributes are fetched for every span
	// the query returns (spanAttributesOf).
	spansetAttrs []spansetAttr
	// aggregates is true for a spanset aggregate stage, whose value is the
	// last of spansetAttrs.
	aggregates bool
	// selected is true once a select() stage has run: reference Tempo
	// evaluates every later stage in its second pass (lowerSpansetStage).
	selected bool
}

// returnsSpanRows reports whether the stage's node is its span rows, as it
// is for a spanset filter, a spanset operation and select(). A spanset
// aggregate, by() and coalesce() collapse their spans into per-trace or
// per-group rows for the /api/search envelope instead.
func (p pipelineStage) returnsSpanRows() bool {
	return p.node == p.spans
}

// lowerFollowingStage lowers el over the spansets prev returns.
//
//   - by(k) keeps every span and splits each spanset further by k, so the
//     stage's spans are prev's and its group keys and spanset attributes
//     gain k.
//   - coalesce() merges each trace's spansets back into one, so the stage's
//     spans are prev's with no group key and no spanset attribute.
//   - A spanset aggregate or scalar filter evaluates once per spanset —
//     per trace, or per group under a by() (groupPerSpanset) — and its
//     spans are the spans of the spansets it passes (spanGranularOperand).
//     Its spanset attributes gain the aggregate's value (aggregateAttr).
//   - select(...) returns the spansets it reads unchanged: its spans, group
//     keys and spanset attributes are prev's, and its node is prev's span
//     rows.
//   - A spanset filter or spanset operation evaluates over each spanset prev
//     returns (lowerSpansetStage).
func lowerFollowingStage(prev pipelineStage, el traceql.PipelineElement, fetchDependent bool, s schema.Traces) (pipelineStage, error) {
	if filters, ok := spansetExpressionFilters(el); ok {
		return lowerSpansetStage(prev, el, filters, fetchDependent, s)
	}
	if g, ok := asGroupOperation(el); ok {
		spans, key, err := groupSpans(prev.spans, g, s)
		if err != nil {
			return pipelineStage{}, err
		}
		keys := append(slices.Clip(prev.groupKeys), key)
		attr, err := groupAttr(g, key, materializedCarriedBy(spans.RowType(), s))
		if err != nil {
			return pipelineStage{}, err
		}
		return pipelineStage{
			node:         groupAggregate(spans, spansetGroupKey(keys), s),
			spans:        spans,
			groupKeys:    keys,
			spansetAttrs: append(slices.Clip(prev.spansetAttrs), attr),
			selected:     prev.selected,
		}, nil
	}
	if isCoalesceOperation(el) {
		return pipelineStage{node: lowerCoalesce(prev.spans, s), spans: prev.spans, selected: prev.selected}, nil
	}
	if sel, ok := asSelectOperation(el); ok {
		if len(sel.Attrs()) == 0 {
			return pipelineStage{}, fmt.Errorf("traceql: `| select(...)` requires at least one attribute")
		}
		return pipelineStage{
			node:         prev.spans,
			spans:        prev.spans,
			groupKeys:    prev.groupKeys,
			spansetAttrs: prev.spansetAttrs,
			selected:     true,
		}, nil
	}
	node, err := lowerFollowingElement(prev.spans, el, s)
	if err != nil {
		return pipelineStage{}, err
	}
	if len(prev.groupKeys) > 0 {
		groupPerSpanset(node, spansetGroupKey(prev.groupKeys), s)
	}
	attrs := prev.spansetAttrs
	a, aggregates := stageAggregate(el)
	aggregates = aggregates && spansetAggregate(node, s) != nil
	if aggregates {
		attrs = append(slices.Clip(attrs), aggregateAttr(a, node, prev.groupKeys, len(attrs), s))
	}
	return pipelineStage{
		node:         node,
		spans:        spanGranularOperand(node, s),
		groupKeys:    prev.groupKeys,
		spansetAttrs: attrs,
		aggregates:   aggregates,
		selected:     prev.selected,
	}, nil
}

// lowerSpansetStage lowers el, a spanset filter or a spanset operation over
// the spanset filters filters, over the spansets prev returns.
//
// Reference Tempo evaluates such a stage over each input spanset
// (SpansetFilter.evaluate in pkg/traceql/ast.go, SpansetOperation.evaluate in
// pkg/traceql/ast_execute.go): it keeps the spans of the spanset the
// expression matches, and drops a spanset none of whose spans it matches.
// A spanset it keeps is a clone of the input's, so the spanset attributes
// prev gave it — a by() key, a spanset aggregate's value — and the split into
// spansets stay. When prev's span rows are a closed span envelope (a
// structural relation or a set operation), every column a filter reads is
// carried onto them once, so the arms of a set operation over them keep one
// column list.
//
// Every filter of the stage is restricted to the spans Tempo's fetch layer
// returns for the whole query, as a first filter is (withFetchedSpans), and
// evaluates its expression span by span over prev's span rows, as
// FieldExpression.execute does. Three shapes are rejected (#4640):
//
//   - a spanset operation after by(), which would relate spans across the
//     several spansets by() splits a trace into, where Tempo relates spans
//     within one;
//   - a stage after select(), which reads, in Tempo's second pass, as nil
//     every field the stages before select() did not load (#4603);
//   - a query one of whose spanset filters reads a value the fetch layer may
//     not have loaded (fetchDependent, readsFetchLayer).
func lowerSpansetStage(prev pipelineStage, el traceql.PipelineElement, filters []*traceql.SpansetFilter, fetchDependent bool, s schema.Traces) (pipelineStage, error) {
	_, filter := el.(*traceql.SpansetFilter)
	source := prev.spans
	unsupported := ""
	switch {
	case prev.selected:
		unsupported = "after select()"
	case !filter && len(prev.groupKeys) > 0:
		unsupported = "after by()"
	case fetchDependent:
		unsupported = "in a query whose spanset filters read a value the fetch layer may not load"
	}
	if unsupported != "" {
		return pipelineStage{}, fmt.Errorf("traceql: pipeline stage %s is unsupported %s", el, unsupported)
	}
	var carry []string
	for _, f := range filters {
		pred, err := spansetFilterPredicate(f, source, s)
		if err != nil {
			return pipelineStage{}, err
		}
		for _, c := range uncarriedSpanColumns(pred, source.RowType()) {
			if !slices.Contains(carry, c) {
				carry = append(carry, c)
			}
		}
	}
	source = carrySpanColumns(source, carry, s)
	operand, err := lowerPipelineElement(el, source, s)
	if err != nil {
		return pipelineStage{}, err
	}
	return pipelineStage{
		node:         operand.spans,
		spans:        operand.spans,
		groupKeys:    prev.groupKeys,
		spansetAttrs: prev.spansetAttrs,
	}, nil
}

// spansetExpressionFilters returns the spanset filters of el when el is a
// spanset filter or a spanset operation over spanset filters, the spanset
// expressions the grammar admits after a `|`; ok is false for any other
// stage.
func spansetExpressionFilters(el traceql.PipelineElement) (filters []*traceql.SpansetFilter, ok bool) {
	if !appendSpansetFilters(&filters, el) {
		return nil, false
	}
	return filters, true
}

// appendSpansetFilters appends the spanset filters of el to filters, in
// order, and reports whether el is a spanset filter or a spanset operation
// over spanset filters. An operand of a spanset operation that is a
// parenthesised pipeline, which the grammar admits only in a pipeline's
// first stage, is not. The filters of a chain of operations collect into
// one slice: each operation returning its own copied the filters beneath it
// once per operation, time quadratic in the chain.
func appendSpansetFilters(filters *[]*traceql.SpansetFilter, el traceql.PipelineElement) bool {
	switch v := el.(type) {
	case *traceql.SpansetFilter:
		*filters = append(*filters, v)
		return true
	case traceql.SpansetOperation:
		return appendSpansetFilters(filters, v.LHS) && appendSpansetFilters(filters, v.RHS)
	case *traceql.SpansetOperation:
		return appendSpansetFilters(filters, v.LHS) && appendSpansetFilters(filters, v.RHS)
	}
	return false
}

// fieldExprAny reports whether match holds for e or for any field expression
// inside it.
func fieldExprAny(e traceql.FieldExpression, match func(traceql.FieldExpression) bool) bool {
	if match(e) {
		return true
	}
	switch v := e.(type) {
	case *traceql.BinaryOperation:
		return fieldExprAny(v.LHS, match) || fieldExprAny(v.RHS, match)
	case traceql.UnaryOperation:
		return fieldExprAny(v.Expression, match)
	case *traceql.UnaryOperation:
		return fieldExprAny(v.Expression, match)
	}
	return false
}

// readsFetchLayer reports whether a spanset filter of p reads a value
// reference Tempo's fetch layer may not have loaded for the span. The
// lowering restricts every first-pass spanset filter, a later stage's
// included, to the spans the fetch layer returns (withFetchedSpans), and
// then compares each span's stored values. When the fetch request does not
// keep AllConditions, Tempo can return a span for which it loaded only some
// fields, and these constructs then read a value Tempo does not; a query
// holding one is rejected whatever its request:
//
//   - a comparison with nil (`= nil`, `!= nil`), whose condition the fetch
//     reads in its own way (#4634);
//   - an ordering with a literal on the left, whose
//     condition keeps the operator as written, so the fetch loads only
//     values the comparison is false on (#4648);
//   - a nested-set position, which Tempo reads as 0 on a span it did not
//     load it for (#4643).
//
// A pipeline of one stage has no later stage to reject, so it is not read.
func readsFetchLayer(p traceql.Pipeline) bool {
	if len(p.Elements) < 2 {
		return false
	}
	for _, el := range p.Elements {
		filters, _ := spansetExpressionFilters(el)
		for _, f := range filters {
			if fieldExprAny(f.Expression, fetchDecides) {
				return true
			}
		}
	}
	return false
}

// fetchDecides reports whether e itself is one of the constructs
// readsFetchLayer lists.
func fetchDecides(e traceql.FieldExpression) bool {
	if isNestedSetPosition(e) {
		return true
	}
	if u, ok := asUnaryOperation(e); ok {
		return u.Op == traceql.OpExists || u.Op == traceql.OpNotExists
	}
	b, ok := e.(*traceql.BinaryOperation)
	if !ok || !slices.Contains(literalLeftOperators, b.Op) {
		return false
	}
	_, static := asStatic(b.LHS)
	return static
}

// literalLeftOperators are the comparisons whose fetch condition, with a
// literal on the left, loads only the values the comparison is false on: the
// orderings. `=` and `!=` are symmetric, and validation rejects a regex match
// with a literal on the left.
var literalLeftOperators = []traceql.Operator{
	traceql.OpLess, traceql.OpLessEqual, traceql.OpGreater, traceql.OpGreaterEqual,
}

// asStatic unwraps e into a Static when it is one, in value or pointer form.
func asStatic(e traceql.FieldExpression) (traceql.Static, bool) {
	switch v := e.(type) {
	case traceql.Static:
		return v, true
	case *traceql.Static:
		return *v, true
	}
	return traceql.Static{}, false
}

// isNestedSetPosition reports whether e reads a nested-set position:
// nestedSetLeft, nestedSetRight or nestedSetParent.
func isNestedSetPosition(e traceql.FieldExpression) bool {
	a, ok := fieldExprAttribute(e)
	if !ok {
		return false
	}
	_, ok = nestedSetColumn(a.Intrinsic)
	return ok
}

// spansetGroupKey is the one GROUP BY key that stands for keys: the key
// itself for a single by(), and the tuple of the keys for chained by()
// stages, whose spansets are the spans sharing every key.
func spansetGroupKey(keys []chplan.Expr) chplan.Expr {
	if len(keys) == 1 {
		return keys[0]
	}
	return &chplan.FuncCall{Fn: chplan.FnTuple, Args: keys}
}

// groupPerSpanset regroups the spanset aggregate a stage after by() just
// lowered (lowerAggregate's GROUP BY TraceId, under any HAVING Filters) by
// key as well, so it evaluates once per by() group, as reference Tempo's
// Aggregate evaluates once per input spanset. key takes the GroupKey alias,
// the by() stage's own alias for it. The aggregate is the stage's own,
// built for it alone, so it is regrouped in place. A select() stage holds no
// aggregate and is left as it is.
func groupPerSpanset(node chplan.Node, key chplan.Expr, s schema.Traces) {
	agg := spansetAggregate(node, s)
	if agg == nil {
		return
	}
	agg.GroupBy = append(slices.Clip(agg.GroupBy), key)
	agg.GroupByAliases = append(slices.Clip(agg.GroupByAliases), groupKeyAlias)
}

// groupSpans returns the spans a `| by(<field-expr>)` stage groups, with
// every column its key reads, and that key.
//
// The by() stage itself lowers to groupAggregate over them: one
// representative span per (trace, group key), the shape the /api/search
// envelope reads.
func groupSpans(prev chplan.Node, g traceql.GroupOperation, s schema.Traces) (chplan.Node, chplan.Expr, error) {
	if g.Expression == nil {
		return nil, nil, fmt.Errorf("traceql: `| group(...)` requires a field expression")
	}
	// A group key on a nested-set intrinsic (`by(nestedSetParent)`) has
	// no flat OTel-CH column; recompute the numbering with a
	// NestedSetAnnotate pass and group by the synthetic column. Reference
	// Tempo materialises the same positions, so `/api/search` accepts it.
	if col, ok := nestedSetColumnForFieldExpr(g.Expression); ok {
		return annotateNestedSet(prev, s), &chplan.ColumnRef{Name: col}, nil
	}
	// A group key on a nested intrinsic (`by(event:name)`,
	// `by(link:traceID)`) reads the per-span Nested subfield array
	// (Events.Name, Links.TraceId). Reference Tempo groups spans by the
	// event/link value; cerberus groups by the Nested-array column so
	// `/api/search` returns 2xx rather than rejecting. The array column
	// is a valid GROUP BY key in ClickHouse (one group per distinct
	// per-span array).
	if col, sub, ok := nestedIntrinsicGroupTarget(g.Expression, s); ok {
		return prev, &chplan.ColumnRef{Name: col + "." + sub}, nil
	}
	// The key reads only the materialized columns the grouped rows carry
	// (materializedCarriedBy). A bare attribute key is also the group's
	// value, so a numeric-kind column in it is read through the attribute
	// map as well (readAttributeOutputFrom), and it is NULL on a span
	// without the attribute (nullWhenAbsent). A key that compares or
	// computes keeps the numeric column its comparison reads.
	key, err := lowerValueFieldExpr(g.Expression, materializedCarriedBy(prev.RowType(), s))
	if err != nil {
		return nil, nil, err
	}
	if attr, bare := fieldExprAttribute(g.Expression); bare {
		readAttributeOutputFrom(key, prev.RowType())
		if key, err = nullWhenAbsent(attr, key, s); err != nil {
			return nil, nil, err
		}
	}
	// A key that computes over a nested-set intrinsic (`by(nestedSetLeft >
	// 1)`) reads the synthetic columns as a bare one does.
	if predicateUsesNestedSetColumns(key) {
		prev = annotateNestedSet(prev, s)
	}
	// A key reading a trace-scoped intrinsic (`by(rootName)`,
	// `by(rootName = name)`) groups by each span's own trace's value, joined
	// onto the spans.
	return withTraceScopedValues(prev, s, key), key, nil
}

// nullWhenAbsent returns read, the value of the attribute a, made NULL on a
// span that does not carry a. Reference Tempo's Attribute.execute answers nil
// for such a span, and Static.MapKey keeps nil apart from the empty string,
// so a by() key groups the spans without the attribute on their own, apart
// from those whose value is "". The attribute map and its materialized
// column both read "" there, so the presence comes from the map
// (attributePresent). An intrinsic, or an event or link attribute, is
// returned unchanged.
func nullWhenAbsent(a traceql.Attribute, read chplan.Expr, s schema.Traces) (chplan.Expr, error) {
	if a.Intrinsic != traceql.IntrinsicNone || a.Scope == traceql.AttributeScopeEvent || a.Scope == traceql.AttributeScopeLink {
		return read, nil
	}
	present, err := attributePresent(a, s)
	if err != nil {
		return nil, err
	}
	return &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{present, read, &chplan.LitNull{}}}, nil
}

// attributePresent returns the predicate that a span carries the span,
// resource, instrumentation or unscoped attribute a: the `a != nil` existence
// probe (lowerNilComparison) of its scope, and for an unscoped attribute,
// which lowerAttribute reads from the span map and then the resource map,
// the probe of either.
func attributePresent(a traceql.Attribute, s schema.Traces) (chplan.Expr, error) {
	if a.Scope != traceql.AttributeScopeNone {
		return lowerNilComparison(traceql.OpExists, a, s)
	}
	span, resource := a, a
	span.Scope, resource.Scope = traceql.AttributeScopeSpan, traceql.AttributeScopeResource
	onSpan, err := lowerNilComparison(traceql.OpExists, span, s)
	if err != nil {
		return nil, err
	}
	onResource, err := lowerNilComparison(traceql.OpExists, resource, s)
	if err != nil {
		return nil, err
	}
	return &chplan.Binary{Op: chplan.OpOr, Left: onSpan, Right: onResource}, nil
}

// groupAggregate builds the per-group Aggregate a by() stage lowers to: the
// group key plus the representative envelope columns the Tempo /api/search
// wrap projection decodes.
//
// The aggregate piggybacks the same per-group envelope columns
// lowerAggregate carries (`any(SpanName) AS MetricName`,
// `any(ResourceAttributes) AS ResourceAttrs`, `min(Timestamp) AS
// TimeUnix`, TraceStartNs / TraceEndNs) so the Tempo handler's
// spanset-aggregate wrap projection (isSpansetAggregateShape →
// spansetAggregateSampleProjections) shapes the rows into real search
// summaries. Value is the per-group span count — the natural scalar for a
// grouped spanset (mirrors Tempo's UI which reports group sizes).
//
// The grouping is per trace: by() splits each trace's spanset into one
// spanset per distinct key value (Tempo's GroupOperation.evaluate groups the
// spans of one input spanset at a time), so two traces that share a key value
// stay two groups. TraceId therefore leads the GROUP BY.
func groupAggregate(prev chplan.Node, key chplan.Expr, s schema.Traces) chplan.Node {
	return &chplan.Aggregate{
		Input:          prev,
		GroupBy:        []chplan.Expr{&chplan.ColumnRef{Name: s.TraceIDColumn}, key},
		GroupByAliases: []string{aggTraceIDAlias, groupKeyAlias},
		AggFuncs: append([]chplan.AggFunc{
			{Fn: chplan.FnAny, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.SpanIDColumn}}, Alias: s.SpanIDColumn},
		}, spansetEnvelopeAggFuncs(s)...),
	}
}

// nestedIntrinsicGroupTarget returns the (Nested column, subfield) a
// field expression resolves to when it is a bare nested intrinsic
// reference (event:name / link:traceID / link:spanID — the shapes a
// group key takes), or ok=false otherwise. Reuses nestedIntrinsicTarget
// (lower.go), the same mapping the comparison path uses.
func nestedIntrinsicGroupTarget(e traceql.FieldExpression, s schema.Traces) (col, sub string, ok bool) {
	a, ok := fieldExprAttribute(e)
	if !ok {
		return "", "", false
	}
	return nestedIntrinsicTarget(a, s)
}

// nestedSetColumnForFieldExpr returns the synthetic nested-set column a
// field expression resolves to when it is a bare nested-set intrinsic
// reference (the only shape group / aggregate keys take), or ok=false
// otherwise.
func nestedSetColumnForFieldExpr(e traceql.FieldExpression) (string, bool) {
	a, ok := fieldExprAttribute(e)
	if !ok {
		return "", false
	}
	return nestedSetColumn(a.Intrinsic)
}

// annotateNestedSet wraps n in a NestedSetAnnotate so the recursive
// numbering CTE materialises the synthetic nested-set columns. Shared by
// the group / aggregate key paths and lowerSpansetFilter.
func annotateNestedSet(n chplan.Node, s schema.Traces) chplan.Node {
	return nestedSetAnnotate(n, s)
}

// dropGroupByBeforeMetrics returns pipeline without the contiguous run of
// `by(...)` stages that ends it, for a pipeline that feeds a metrics function
// (`{...} | by(X) | rate()`, `{...} | by(X) | compare({...})`).
//
// Tempo's metrics evaluator observes the spans of every spanset the pipeline
// returns, one span at a time, and labels a series only from the metrics
// function's own by-clause. A by() stage splits each spanset into groups and
// keeps every span, so the metric observes the same spans with or without
// the trailing by() stages: `{ } | by(name) | rate()` answers the one
// unlabelled series `{ } | rate()` answers, whatever the group key. Lowered
// as a stage instead, by() collapses the spans to one row per group, which
// leaves the metric no span timestamps to bucket.
//
// Only by() stages with nothing between them and the metrics function are
// dropped. One followed by another stage (`{ } | by(name) | count() > 1 |
// rate()`, where it decides which spans the scalar filter passes) is kept.
func dropGroupByBeforeMetrics(pipeline traceql.Pipeline) traceql.Pipeline {
	els := pipeline.Elements
	keep := len(els)
	for keep > 0 {
		if _, ok := asGroupOperation(els[keep-1]); !ok {
			break
		}
		keep--
	}
	return traceql.Pipeline{Elements: els[:keep]}
}

// asGroupOperation unwraps a pipeline element into a GroupOperation when it is
// one (value or pointer form, matching lowerPipelineElement's two cases).
func asGroupOperation(el traceql.PipelineElement) (traceql.GroupOperation, bool) {
	switch v := el.(type) {
	case traceql.GroupOperation:
		return v, true
	case *traceql.GroupOperation:
		return *v, true
	}
	return traceql.GroupOperation{}, false
}

// isCoalesceOperation reports whether el is a coalesce() stage, in value or
// pointer form.
func isCoalesceOperation(el traceql.PipelineElement) bool {
	switch el.(type) {
	case traceql.CoalesceOperation, *traceql.CoalesceOperation:
		return true
	}
	return false
}

// lowerCoalesce handles `| coalesce()` — Tempo's spanset-flattening
// pipeline element. In Tempo's runtime, coalesce() merges the spansets of
// each trace (typically the groups of a preceding `by(...)`) into a single
// spanset holding all of their spans; a stage after it reads those spans
// unchanged (lowerFollowingStage).
//
// As the last stage, coalesce() lowers to a `DISTINCT (TraceId, SpanId)`
// Aggregate that groups by the span-identity columns and keeps one row per
// span, the rows the /api/search envelope reads.
//
// Like groupAggregate, the aggregate piggybacks the spanset-envelope
// columns so the search wrap projection produces real summaries
// instead of referencing a non-existent `Value` column. Value here is
// the per-(TraceId, SpanId) row count — i.e. how many duplicate rows
// the dedup collapsed.
func lowerCoalesce(prev chplan.Node, s schema.Traces) chplan.Node {
	return &chplan.Aggregate{
		Input: prev,
		GroupBy: []chplan.Expr{
			&chplan.ColumnRef{Name: s.TraceIDColumn},
			&chplan.ColumnRef{Name: s.SpanIDColumn},
		},
		GroupByAliases: []string{s.TraceIDColumn, s.SpanIDColumn},
		AggFuncs:       spansetEnvelopeAggFuncs(s),
	}
}

// spansetEnvelopeAggFuncs returns the per-group envelope AggFunc list
// shared by group() / coalesce(): the count-shaped Value plus the
// envelope columns lowerAggregate (aggregate.go) established — the
// alias set isSpansetAggregateShape keys on. Includes
// `any(ParentSpanId) AS ParentSpanId` alongside SpanName /
// ResourceAttributes for the same reason aggregate.go does (issue
// #1481 — see anyAggFunc's doc comment): it lets the /api/search
// root-resolution machinery detect and correct an arbitrarily-picked
// non-root representative row instead of surfacing it unverified.
func spansetEnvelopeAggFuncs(s schema.Traces) []chplan.AggFunc {
	return []chplan.AggFunc{
		{Fn: chplan.FnCount, Args: []chplan.Expr{&chplan.LitInt{V: 1}}, Alias: aggValueAlias},
		anyAggFunc(s.SpanNameColumn, aggMetricNameAlias),
		anyAggFunc(s.ResourceAttributesColumn, aggResourceAttrsAlias),
		anyAggFunc(s.ParentSpanIDColumn, aggParentSpanIDAlias),
		minAggFunc(s.TimestampColumn, aggTimeUnixAlias),
		traceStartNsAggFunc(s.TimestampColumn),
		traceEndNsAggFunc(s.TimestampColumn, s.DurationColumn),
	}
}
