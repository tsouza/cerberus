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
	// groupLabels describes each of groupKeys as reference Tempo's spanset
	// attribute for its by() stage (groupLabel), in the same order.
	groupLabels []groupLabel
	// selected is every attribute a select() stage of the pipeline, or of a
	// spanset-operation operand it reads, names: first-seen order, no
	// repeats. Reference Tempo's select() returns its input spansets
	// unchanged (SelectOperation.evaluate); the attributes are fetched for
	// every span the query returns, in the fetch layer's second pass. So a
	// select() never narrows the rows a later stage reads, and the
	// attributes decorate the final span rows once (decorateSelected).
	selected []traceql.Attribute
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
//     stage's spans are prev's and its group keys gain k.
//   - coalesce() merges each trace's spansets back into one, so the stage's
//     spans are prev's with no group key.
//   - A spanset aggregate or scalar filter evaluates once per spanset —
//     per trace, or per group under a by() (groupPerSpanset) — and its
//     spans are the spans of the spansets it passes (spanGranularOperand).
//   - select(...) returns the spansets it reads unchanged: its spans, group
//     keys and node are prev's span rows, and its attributes join the
//     pipeline's selected list.
func lowerFollowingStage(prev pipelineStage, el traceql.PipelineElement, s schema.Traces) (pipelineStage, error) {
	if g, ok := asGroupOperation(el); ok {
		spans, key, err := groupSpans(prev.spans, g, s)
		if err != nil {
			return pipelineStage{}, err
		}
		keys := append(slices.Clip(prev.groupKeys), key)
		return pipelineStage{
			node:        groupAggregate(spans, spansetGroupKey(keys), s),
			spans:       spans,
			groupKeys:   keys,
			groupLabels: append(slices.Clip(prev.groupLabels), groupLabel{name: g.String(), kind: groupValueKind(g.Expression)}),
			selected:    prev.selected,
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
			node:        prev.spans,
			spans:       prev.spans,
			groupKeys:   prev.groupKeys,
			groupLabels: prev.groupLabels,
			selected:    withSelected(prev.selected, sel.Attrs()),
		}, nil
	}
	node, err := lowerFollowingElement(prev.spans, el, s)
	if err != nil {
		return pipelineStage{}, err
	}
	if len(prev.groupKeys) > 0 {
		groupPerSpanset(node, spansetGroupKey(prev.groupKeys), s)
	}
	return pipelineStage{
		node:        node,
		spans:       spanGranularOperand(node, s),
		groupKeys:   prev.groupKeys,
		groupLabels: prev.groupLabels,
		selected:    prev.selected,
	}, nil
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
		key = nullWhenAbsent(attr, key, s)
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
func nullWhenAbsent(a traceql.Attribute, read chplan.Expr, s schema.Traces) chplan.Expr {
	present, ok := attributePresent(a, s)
	if !ok {
		return read
	}
	return &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{present, read, &chplan.LitNull{}}}
}

// attributePresent returns the predicate that a span carries the attribute
// a, the presence Attribute.execute resolves: the span map for a span
// attribute, the resource map for a resource attribute, either for an
// unscoped one (lowerAttribute reads it span first, then resource), and the
// instrumentation-scope map for an instrumentation attribute, false when the
// schema has none. ok is false for an intrinsic and for an event or link
// attribute.
func attributePresent(a traceql.Attribute, s schema.Traces) (present chplan.Expr, ok bool) {
	if a.Intrinsic != traceql.IntrinsicNone {
		return nil, false
	}
	contains := func(carrier string) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnMapContainsKey, Args: []chplan.Expr{
			&chplan.ColumnRef{Name: carrier},
			&chplan.LitString{V: a.Name},
		}}
	}
	switch a.Scope {
	case traceql.AttributeScopeSpan:
		return contains(s.AttributesColumn), true
	case traceql.AttributeScopeResource:
		return contains(s.ResourceAttributesColumn), true
	case traceql.AttributeScopeNone:
		return &chplan.Binary{
			Op:    chplan.OpOr,
			Left:  contains(s.AttributesColumn),
			Right: contains(s.ResourceAttributesColumn),
		}, true
	case traceql.AttributeScopeInstrumentation:
		if s.ScopeAttributesColumn == "" {
			return &chplan.LitBool{V: false}, true
		}
		return contains(s.ScopeAttributesColumn), true
	}
	return nil, false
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
