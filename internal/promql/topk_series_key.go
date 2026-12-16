package promql

import (
	"slices"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// rangeTopKTieOrder returns the input and tie keys a range topk, bottomk or
// limitk over input orders its tied series by. tieKeys are the label-set keys
// [topKTieKeys] derived from input.
//
// When input is a range grid node that keeps one row per series until its
// ARRAY JOIN, reached through nodes that pass every tie column through
// unchanged ([withSeriesKey]), the grid node is asked for a
// [chplan.SeriesKey] over those tie columns and the TopK breaks ties on the
// key alone: it orders series exactly as the tie columns do, at the cost of
// a UInt64 per grid row. Sorting by the tie columns themselves would
// materialise the series' label Map once per grid row, which ClickHouse
// otherwise keeps lazily replicated from the series row.
//
// Any other input keeps tieKeys and is returned unchanged.
func rangeTopKTieOrder(input chplan.Node, tieKeys []chplan.Expr) (chplan.Node, []chplan.Expr) {
	order := make([]string, len(tieKeys))
	for i, key := range tieKeys {
		ref, ok := key.(*chplan.ColumnRef)
		if !ok {
			return input, tieKeys
		}
		order[i] = ref.Name
	}
	keyed, ok := withSeriesKey(input, order)
	if !ok {
		return input, tieKeys
	}
	return keyed, []chplan.Expr{&chplan.ColumnRef{Name: chplan.SeriesKeyColumn}}
}

// withSeriesKey returns a copy of n whose output carries the
// [chplan.SeriesKeyColumn] key ranking series by order, or false when n
// cannot carry one. The switch is the closed list of node kinds that carry
// it: the grid nodes that keep a row per series below their ARRAY JOIN, a
// Filter, which keeps its input's columns, and a Project that passes every
// order column through by name or as a constant ([projectWithSeriesKey]).
// Every other node,
// including any
// that changes labels (label_replace, an aggregation, a binary operator, a
// union of arms whose keys would be ranked separately), returns false.
func withSeriesKey(n chplan.Node, order []string) (chplan.Node, bool) {
	switch v := n.(type) {
	case *chplan.RangeWindowGridNative:
		if len(v.Recollapse) > 0 || v.SeriesKey != nil || !groupsBy(v.GroupBy, order) {
			return nil, false
		}
		c := *v
		c.SeriesKey = &chplan.SeriesKey{Order: slices.Clone(order)}
		return &c, true
	case *chplan.RangeWindowStaleResample:
		columns, ok := v.InputColumns()
		if !ok || v.SeriesKey != nil || !subsetOf(order, columns.MetricName, columns.Attributes) {
			return nil, false
		}
		c := *v
		c.SeriesKey = &chplan.SeriesKey{Order: slices.Clone(order)}
		return &c, true
	case *chplan.Filter:
		input, ok := withSeriesKey(v.Input, order)
		if !ok {
			return nil, false
		}
		c := *v
		c.Input = input
		return &c, true
	case *chplan.Project:
		return projectWithSeriesKey(v, order)
	default:
		return nil, false
	}
}

// projectWithSeriesKey forwards a series key through p, appending the key
// column to its projections. Each order column must be published by
// exactly one projection, either as the input column of the same name or
// as a string constant. A constant orders every row alike, so it drops out
// of the order the key is ranked by below p; at least one order column
// must remain.
func projectWithSeriesKey(p *chplan.Project, order []string) (chplan.Node, bool) {
	inner := make([]string, 0, len(order))
	for _, column := range order {
		switch projectPublishes(p, column) {
		case publishedAsInput:
			inner = append(inner, column)
		case publishedAsConstant:
		default:
			return nil, false
		}
	}
	input, ok := withSeriesKey(p.Input, inner)
	if !ok {
		return nil, false
	}
	c := *p
	c.Input = input
	c.Projections = append(slices.Clone(p.Projections), chplan.Projection{
		Expr:  &chplan.ColumnRef{Name: chplan.SeriesKeyColumn},
		Alias: chplan.SeriesKeyColumn,
	})
	if len(p.Roles) > 0 {
		c.Roles = append(slices.Clone(p.Roles), chplan.Column{Name: chplan.SeriesKeyColumn, Role: chplan.RoleOpaque})
	}
	return &c, true
}

// projectionSource is how a Project publishes one of its output columns.
type projectionSource int

const (
	publishedOtherwise projectionSource = iota
	publishedAsInput
	publishedAsConstant
)

// projectPublishes classifies how p publishes column: as the input column
// of the same name, as a string constant, or otherwise (computed, absent,
// or published more than once).
func projectPublishes(p *chplan.Project, column string) projectionSource {
	source, found := publishedOtherwise, 0
	for _, projection := range p.Projections {
		if chplan.ProjectionOutputName(projection) != column {
			continue
		}
		found++
		switch e := projection.Expr.(type) {
		case *chplan.ColumnRef:
			if e.Name == column {
				source = publishedAsInput
			}
		case *chplan.InlineString, *chplan.LitString:
			source = publishedAsConstant
		}
	}
	if found != 1 {
		return publishedOtherwise
	}
	return source
}

// groupsBy reports whether every order column is one of the grouping keys,
// each a plain column reference.
func groupsBy(keys []chplan.Expr, order []string) bool {
	names := make([]string, 0, len(keys))
	for _, key := range keys {
		if ref, ok := key.(*chplan.ColumnRef); ok {
			names = append(names, ref.Name)
		}
	}
	return subsetOf(order, names...)
}

// subsetOf reports whether every name in order is one of names.
func subsetOf(order []string, names ...string) bool {
	for _, column := range order {
		if !slices.Contains(names, column) {
			return false
		}
	}
	return len(order) > 0
}

// topKTieOrder resolves the input, tie keys and output columns of a TopK
// over input: the label-set [topKTieKeys], or, on a range query, the series
// key [rangeTopKTieOrder] substitutes for them. columns is the TopK's
// output column list; when the input gains the key column and columns is
// empty (`SELECT *`), it becomes the input's own column list so the key
// stays out of the TopK's output.
func topKTieOrder(input chplan.Node, s schema.Metrics, ctx lowerCtx, columns []string) (chplan.Node, []chplan.Expr, []string) {
	tieKeys := topKTieKeys(input, s)
	if ctx.step <= 0 {
		return input, tieKeys, columns
	}
	keyed, keys := rangeTopKTieOrder(input, tieKeys)
	if keyed == input {
		return input, tieKeys, columns
	}
	if len(columns) == 0 {
		for _, column := range input.RowType().Columns {
			columns = append(columns, column.Name)
		}
	}
	return keyed, keys, columns
}
