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
// When input reaches, through nodes that keep each tie column's value
// ([withSeriesKey]), a range node that can rank its series once per series,
// that node is asked for a [chplan.SeriesKey] over the tie columns and the
// TopK breaks ties on the key alone: it orders series exactly as the tie
// columns do, at the cost of a UInt64 per row. Sorting by the tie columns
// themselves compares the series' label Map on every tied row.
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
	keyed, ok := withSeriesKey(input, chplan.SeriesKey{Order: order})
	if !ok {
		return input, tieKeys
	}
	return keyed, []chplan.Expr{&chplan.ColumnRef{Name: chplan.SeriesKeyColumn}}
}

// withSeriesKey returns a copy of n whose output carries the
// [chplan.SeriesKeyColumn] key, or false when n cannot carry it. key.Order
// names n's output columns the key ranks series by; key.Relabel, when set, is
// a label rewrite a node above n applies to one of n's columns, which the
// node that computes the key applies instead.
//
// The switch is the closed list of node kinds that carry a key:
//
//   - a range node that ranks its own series ([keyedRangeNode]): the grid
//     nodes, a range-matrix RangeWindow, and a UnionAll of those, which
//     takes no relabel;
//   - a Filter, which keeps its input's columns, unless it reads the column
//     a pending relabel rewrites;
//   - a Project that publishes every order column by name, as a constant,
//     or — once — as a label rewrite of its input ([projectWithSeriesKey]);
//   - an Aggregate that groups by every order column, whose groups then
//     share one key ([aggregateWithSeriesKey]).
//
// Every other node, including any that changes labels otherwise (an
// aggregation that drops a label, a binary operator), returns false.
func withSeriesKey(n chplan.Node, key chplan.SeriesKey) (chplan.Node, bool) {
	switch v := n.(type) {
	case *chplan.Filter:
		if key.Relabel != nil && chplan.ReadsAnyColumn(v.Predicate, map[string]struct{}{key.Relabel.Alias: {}}) {
			return nil, false
		}
		input, ok := withSeriesKey(v.Input, key)
		if !ok {
			return nil, false
		}
		c := *v
		c.Input = input
		return &c, true
	case *chplan.Project:
		return projectWithSeriesKey(v, key)
	case *chplan.Aggregate:
		return aggregateWithSeriesKey(v, key)
	default:
		return keyedRangeNode(n, key)
	}
}

// keyedRangeNode returns a copy of n carrying key, when n is a range node
// that ranks its own series: a [chplan.RangeWindowGridNative] or
// [chplan.RangeWindowStaleResample], whose grid level already holds one row
// per series; a range-matrix [chplan.RangeWindow], whose rows are folded per
// series; or a [chplan.UnionAll] of such nodes, ranked together. key must
// name the node's own series columns ([seriesKeyFits]). A UnionAll takes no
// relabel: rewriting the labels of the union's per-series rows ahead of its
// rank holds the rewrite's intermediates for every series of both arms at
// once, so label_replace over a union keeps the label-set tie keys.
func keyedRangeNode(n chplan.Node, key chplan.SeriesKey) (chplan.Node, bool) {
	if !rankableRangeNode(n) || !seriesKeyFits(n.RowType(), key) {
		return nil, false
	}
	if _, union := n.(*chplan.UnionAll); union && key.Relabel != nil {
		return nil, false
	}
	switch v := n.(type) {
	case *chplan.RangeWindowGridNative:
		c := *v
		c.SeriesKey = key.Clone()
		return &c, true
	case *chplan.RangeWindowStaleResample:
		c := *v
		c.SeriesKey = key.Clone()
		return &c, true
	case *chplan.RangeWindow:
		c := *v
		c.SeriesKey = key.Clone()
		return &c, true
	case *chplan.UnionAll:
		c := *v
		c.SeriesKey = key.Clone()
		return &c, true
	default:
		return nil, false
	}
}

// rankableRangeNode reports whether n is a range node, with no key of its
// own, that can rank its series: a grid node, a single-function
// range-matrix RangeWindow over plain rows, or a UnionAll of two or more such
// nodes that all publish the union's column names.
func rankableRangeNode(n chplan.Node) bool {
	switch v := n.(type) {
	case *chplan.RangeWindowGridNative:
		return v.SeriesKey == nil
	case *chplan.RangeWindowStaleResample:
		_, ok := v.InputColumns()
		return ok && v.SeriesKey == nil
	case *chplan.RangeWindow:
		return foldableRangeWindow(v)
	case *chplan.UnionAll:
		if v.SeriesKey != nil || len(v.Inputs) < minUnionArms {
			return false
		}
		names := schemaColumnNames(v.RowType())
		for _, arm := range v.Inputs {
			if _, isUnion := arm.(*chplan.UnionAll); isUnion || !rankableRangeNode(arm) || !slices.Equal(schemaColumnNames(arm.RowType()), names) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// minUnionArms is the fewest arms a UnionAll has.
const minUnionArms = 2

// foldableRangeWindow reports whether r is a range-matrix RangeWindow that a
// key can fold per series: one function over plain rows, with anchors.
func foldableRangeWindow(r *chplan.RangeWindow) bool {
	if r.SeriesKey != nil || r.OuterRange <= 0 || len(r.Variants) > 0 || r.DownsampleTier || r.Identity {
		return false
	}
	switch r.Input.(type) {
	case *chplan.MetricsAggregate, *chplan.MetricsHistogramOverTime, *chplan.MetricsCompare:
		return false
	}
	return !r.RowType().Open
}

// seriesKeyFits reports whether key ranks series columns of schema: its
// order names series columns, and its relabel rewrites one series column
// from series columns.
func seriesKeyFits(schema chplan.Schema, key chplan.SeriesKey) bool {
	series := make(map[string]struct{})
	for _, column := range schema.Columns {
		if !chplan.IsSeriesRowRole(column.Role) && column.Name != chplan.SeriesKeyColumn {
			series[column.Name] = struct{}{}
		}
	}
	for _, column := range key.Order {
		if _, ok := series[column]; !ok {
			return false
		}
	}
	if key.Relabel == nil {
		return len(key.Order) > 0
	}
	if _, ok := series[key.Relabel.Alias]; !ok {
		return false
	}
	return len(key.Order) > 0 && readsOnly(key.Relabel.Expr, series)
}

// readsOnly reports whether every column e reads is one of names.
func readsOnly(e chplan.Expr, names map[string]struct{}) bool {
	only := true
	chplan.InspectExpr(e, func(sub chplan.Expr) bool {
		if ref, ok := sub.(*chplan.ColumnRef); ok {
			if _, named := names[ref.Name]; !named {
				only = false
			}
		}
		return only
	})
	return only
}

// schemaColumnNames lists schema's column names in order.
func schemaColumnNames(schema chplan.Schema) []string {
	names := make([]string, len(schema.Columns))
	for i, column := range schema.Columns {
		names[i] = column.Name
	}
	return names
}

// projectWithSeriesKey forwards a series key through p, appending the key
// column to its projections. Each order column must be published by exactly
// one projection: as the input column of the same name, as a string
// constant, or as a label rewrite (label_replace, label_join) of p's input.
// A constant orders every row alike, so it drops out of the order the key is
// ranked by below p. A label rewrite moves into the key as its relabel: the
// node below publishes the rewritten column, and p passes it through. At
// most one rewrite moves, and at least one order column must remain.
//
// A relabel pending from above p rewrites a column p must pass through by
// name, from columns p passes through by name, and no other projection of p
// may read that column, which below p holds the rewritten labels.
func projectWithSeriesKey(p *chplan.Project, key chplan.SeriesKey) (chplan.Node, bool) {
	if key.Relabel != nil && !projectKeepsRelabel(p, key.Relabel) {
		return nil, false
	}
	inner := chplan.SeriesKey{Relabel: key.Relabel}
	projections := slices.Clone(p.Projections)
	for _, column := range key.Order {
		switch projectPublishes(p, column) {
		case publishedAsInput:
			inner.Order = append(inner.Order, column)
		case publishedAsConstant:
		default:
			relabel, i, ok := projectRelabel(p, column)
			if !ok || inner.Relabel != nil {
				return nil, false
			}
			inner.Relabel = relabel
			inner.Order = append(inner.Order, column)
			projections[i] = chplan.Projection{Expr: &chplan.ColumnRef{Name: column}, Alias: column}
		}
	}
	input, ok := withSeriesKey(p.Input, inner)
	if !ok {
		return nil, false
	}
	c := *p
	c.Input = input
	c.Projections = append(projections, chplan.Projection{
		Expr:  &chplan.ColumnRef{Name: chplan.SeriesKeyColumn},
		Alias: chplan.SeriesKeyColumn,
	})
	if len(p.Roles) > 0 {
		c.Roles = append(slices.Clone(p.Roles), chplan.Column{Name: chplan.SeriesKeyColumn, Role: chplan.RoleOpaque})
	}
	return &c, true
}

// projectRelabel returns the projection of p publishing column as a label
// rewrite of p's input column of the same name, reading only columns p
// passes through by name, with no other projection of p reading that
// column, and its index.
func projectRelabel(p *chplan.Project, column string) (*chplan.Projection, int, bool) {
	for i, projection := range p.Projections {
		if chplan.ProjectionOutputName(projection) != column {
			continue
		}
		switch projection.Expr.(type) {
		case *chplan.LabelReplace, *chplan.LabelJoin:
		default:
			return nil, 0, false
		}
		relabel := &chplan.Projection{Expr: projection.Expr, Alias: column}
		if !projectKeepsRelabel(p, relabel) {
			return nil, 0, false
		}
		return relabel, i, true
	}
	return nil, 0, false
}

// projectKeepsRelabel reports whether p lets relabel move below it: every
// column relabel reads is passed through by name, and no projection of p
// other than the one publishing relabel's column reads that column.
func projectKeepsRelabel(p *chplan.Project, relabel *chplan.Projection) bool {
	reads := true
	chplan.InspectExpr(relabel.Expr, func(sub chplan.Expr) bool {
		if ref, ok := sub.(*chplan.ColumnRef); ok && ref.Name != relabel.Alias && projectPublishes(p, ref.Name) != publishedAsInput {
			reads = false
		}
		return reads
	})
	if !reads {
		return false
	}
	rewritten := map[string]struct{}{relabel.Alias: {}}
	for _, projection := range p.Projections {
		if chplan.ProjectionOutputName(projection) == relabel.Alias {
			continue
		}
		if chplan.ReadsAnyColumn(projection.Expr, rewritten) {
			return false
		}
	}
	return true
}

// aggregateWithSeriesKey forwards a series key through a, which must group
// by every order column under its own name: each group's rows share the
// order columns' values, so they share one key, and a carries it as the
// group's any(key). A relabel cannot cross a, whose groups would change
// with the labels.
func aggregateWithSeriesKey(a *chplan.Aggregate, key chplan.SeriesKey) (chplan.Node, bool) {
	if key.Relabel != nil {
		return nil, false
	}
	for _, column := range key.Order {
		if !aggregateGroupsBy(a, column) {
			return nil, false
		}
	}
	input, ok := withSeriesKey(a.Input, key)
	if !ok {
		return nil, false
	}
	c := *a
	c.Input = input
	c.AggFuncs = append(slices.Clone(a.AggFuncs), chplan.AggFunc{
		Fn:    chplan.FnAny,
		Args:  []chplan.Expr{&chplan.ColumnRef{Name: chplan.SeriesKeyColumn}},
		Alias: chplan.SeriesKeyColumn,
	})
	if len(a.Roles) > 0 {
		c.Roles = append(slices.Clone(a.Roles), chplan.Column{Name: chplan.SeriesKeyColumn, Role: chplan.RoleOpaque})
	}
	return &c, true
}

// aggregateGroupsBy reports whether a groups by its input column of column's
// name and publishes it under that name.
func aggregateGroupsBy(a *chplan.Aggregate, column string) bool {
	for i, key := range a.GroupBy {
		ref, ok := key.(*chplan.ColumnRef)
		if !ok || ref.Name != column {
			continue
		}
		if i < len(a.GroupByAliases) && a.GroupByAliases[i] != "" && a.GroupByAliases[i] != column {
			continue
		}
		return true
	}
	return false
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
