package logql

import (
	"slices"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// A range aggregation's window holds state per series, keyed on the series'
// labels. A label the stream selector matched through a top-level column
// ([selectorMatchedLabels]) is one of them, and such a column can have as many
// values as there are records: a TraceId has one per trace. What the vector
// aggregation around the range aggregation reads of a series decides how much
// of the labels the key needs:
//
//   - one that merges series ([mergesSeries]) needs the labels it groups by, so
//     a matched label it does not group by stays out of the key
//     ([lowerCtx.readsSeriesLabel]);
//   - one that answers its groups, not its series, needs to tell series apart
//     but not their labels, so the key is a hash of them beside the labels it
//     groups by ([lowerCtx.readsOnlyGroups], [hashedSeriesKey]);
//   - any other answers the series, with every label.

// mergesSeries reports whether e aggregates a range aggregation and answers
// the same whether that keeps two series apart or merges them: a `sum` of a
// function that adds up over its samples. Every other pair needs each series:
// a `max` or an `avg` of counts, a `count` of series, a `sum` of averages.
//
// These are the aggregations whose grouping the reference pushes down into the
// sample extractor (pkg/logql/syntax/ast.go::canInjectVectorGrouping), which
// itself adds the samples up with the series merged. Such a range aggregation
// has no grouping of its own: neither parser accepts one.
func mergesSeries(e *syntax.VectorAggregationExpr) bool {
	inner, ok := e.Left.(*syntax.RangeAggregationExpr)
	if !ok || e.Operation != syntax.OpTypeSum {
		return false
	}
	switch inner.Operation {
	case syntax.OpRangeTypeBytes, syntax.OpRangeTypeBytesRate, syntax.OpRangeTypeSum, syntax.OpRangeTypeRate, syntax.OpRangeTypeCount:
		return true
	}
	return false
}

// mergesSeries reports whether the vector aggregation around the range
// aggregation being lowered merges its series.
func (c lowerCtx) mergesSeries() bool {
	return c.enclosing != nil && !c.variantSplitsSeries && mergesSeries(c.enclosing)
}

// readsSeriesLabel reports whether the label name of the series can change the
// answer. Where series are merged, only a label they are grouped by can.
func (c lowerCtx) readsSeriesLabel(name string) bool {
	if !c.mergesSeries() {
		return true
	}
	g := c.enclosing.Grouping
	return g != nil && slices.Contains(g.Groups, name) != g.Without
}

// readsOnlyGroups reports whether the vector aggregation around the range
// aggregation being lowered keeps its series apart and answers one sample per
// group of them, labelled with the `by (...)` labels alone. `without (...)`
// answers the other labels, and topk, bottomk and sort answer the series.
func (c lowerCtx) readsOnlyGroups() bool {
	if c.enclosing == nil || c.mergesSeries() {
		return false
	}
	if g := c.enclosing.Grouping; g != nil && g.Without {
		return false
	}
	switch c.enclosing.Operation {
	case syntax.OpTypeSum, syntax.OpTypeAvg, syntax.OpTypeMin, syntax.OpTypeMax, syntax.OpTypeCount, syntax.OpTypeStddev, syntax.OpTypeStdvar:
		return true
	}
	return false
}

// matchesManyValues reports whether the selector matched a label through a
// top-level column by other than an equality, so that the column's distinct
// values multiply the series.
func (r pipelineRow) matchesManyValues() bool {
	return slices.ContainsFunc(r.synthetic.matched, func(l syntheticLabel) bool {
		_, one := l.value.(*chplan.LitString)
		return !one
	})
}

// The columns of a [hashedSeriesKey]: the labels as the row stage defines them,
// which a key with grouped labels reads twice, and their hash.
const (
	seriesLabelsAlias = "_logql_series_labels"
	seriesHashAlias   = "_logql_series_hash"
)

// hashedSeriesKey is the key columns of a window whose reader needs of a series
// only the labels by groups by, where identity is its canonical labels map: a
// 128-bit hash of the map, which is far shorter than the map, and the grouped
// labels as the map has them, when there are any. The hash is as wide as the
// one ClickHouse's own uniqExact tells strings apart by.
func hashedSeriesKey(rows *rowLayers, identity chplan.Expr, by *syntax.Grouping, s schema.Logs) []chplan.Projection {
	hash := func(labels chplan.Expr) chplan.Projection {
		return chplan.Projection{Expr: fnCall(chplan.FnSipHash128, labels), Alias: seriesHashAlias}
	}
	if by == nil || len(by.Groups) == 0 {
		return []chplan.Projection{hash(identity)}
	}
	var read []chplan.Expr
	for _, label := range by.Groups {
		for _, key := range groupKeySpellings(label) {
			read = append(read, &chplan.LitString{V: key})
		}
	}
	labels := rows.define(seriesLabelsAlias, identity)
	grouped := mapFilterExpr(labels, &chplan.InList{Left: &chplan.BareIdent{Name: projectionKeyParam}, List: read})
	return []chplan.Projection{hash(labels), {Expr: grouped, Alias: s.ResourceAttributesColumn}}
}

// groupKeySpellings is every key [levelAwareGroupKey] reads label from a series
// identity under.
func groupKeySpellings(label string) []string {
	if isDetectedLevelGroupingLabel(label) {
		return []string{DetectedLevelLabel}
	}
	return labelSpellings(label)
}
