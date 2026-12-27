package logql

import (
	"slices"
	"strconv"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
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
// which the key reads more than once, and their hash.
const (
	seriesLabelsAlias = "_logql_series_labels"
	seriesHashAlias   = "_logql_series_hash"
)

// groupedLabelColumn is the column of a [hashedSeriesKey] that holds the i-th
// label its reader groups by.
func groupedLabelColumn(i int) string { return "_logql_grouped_" + strconv.Itoa(i) }

// hashedSeriesKey is the key columns of a window whose reader needs of a series
// only the labels by groups by, where identity is its canonical labels map: the
// [seriesHash] of the map, which is far shorter than the map, and the value of
// each grouped label. The reader takes the values from their columns
// ([hashedGroupBy]) rather than resolving a label among its spellings again:
// ClickHouse substitutes the inner reads for each outer one when it pushes a
// filter down, so a second resolution multiplies what the statement costs to
// plan.
//
// The identity holds each grouped label under its own name
// ([pipelineRow.groupingEntries]), so a value is one lookup.
func hashedSeriesKey(rows *rowLayers, identity chplan.Expr, by *syntax.Grouping) []chplan.Projection {
	labels := rows.define(seriesLabelsAlias, identity)
	key := []chplan.Projection{{Expr: seriesHash(labels), Alias: seriesHashAlias}}
	if by == nil {
		return key
	}
	for i, label := range by.Groups {
		value := &chplan.MapAccess{Map: &chplan.ColumnRef{Name: seriesLabelsAlias}, Key: &chplan.LitString{V: groupedName(label)}}
		key = append(key, chplan.Projection{Expr: value, Alias: groupedLabelColumn(i)})
	}
	return key
}

// hashedGroupBy is the i-th grouping key of an aggregation over input, and
// whether input keeps its series under a [hashedSeriesKey].
func hashedGroupBy(input chplan.Node, i int) (chplan.Expr, bool) {
	w, ok := input.(*chplan.RangeWindow)
	if !ok || len(w.GroupBy) == 0 {
		return nil, false
	}
	if key, ok := w.GroupBy[0].(*chplan.ColumnRef); !ok || key.Name != seriesHashAlias {
		return nil, false
	}
	return &chplan.ColumnRef{Name: groupedLabelColumn(i)}, true
}

// seriesHash is a 128-bit hash of a canonical labels map, as wide as the one
// ClickHouse's own uniqExact tells strings apart by. It hashes the names and
// values as one string, because ClickHouse hashes a map one element at a time,
// which costs more than grouping by the map does. Two maps never share a
// string: a `~` in a name or value is written `~0` and each end is written `~1`.
func seriesHash(labels chplan.Expr) chplan.Expr {
	const mark, escapedMark, end, part = "~", "~0", "~1", "s"
	escaped := &chplan.Lambda{
		Params: []string{part},
		Body:   fnCall(chplan.FnReplaceAll, &chplan.BareIdent{Name: part}, &chplan.LitString{V: mark}, &chplan.LitString{V: escapedMark}),
	}
	parts := fnCall(chplan.FnArrayConcat, fnCall(chplan.FnMapKeys, labels), fnCall(chplan.FnMapValues, labels))
	return fnCall(chplan.FnSipHash128, fnCall(chplan.FnArrayStringConcat, fnCall(chplan.FnArrayMap, escaped, parts), &chplan.LitString{V: end}))
}
