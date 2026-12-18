package chplan

import "slices"

// SeriesKeyColumn is the output column a node's [SeriesKey] is published
// under.
const SeriesKeyColumn = "_series_key"

// SeriesKey asks a range node for a compact per-series identity column: a
// UInt64 computed once per series, at a level where each series is one row,
// and carried onto every row the node produces from it. A consumer that
// orders or groups by series identity can use the key instead of the label
// columns, which a ClickHouse sort or grouping would otherwise materialise
// once per row.
//
// The key is the series' dense rank in Order: Order names the node's own
// series columns (output columns that are not per-row columns,
// [IsSeriesRowRole], in significance order), and two series' keys compare
// exactly as their Order columns compare in ClickHouse. The column is
// published as [SeriesKeyColumn], with [RoleOpaque].
//
// Relabel, when set, replaces the series column its Alias names with its
// Expr, an expression of the node's series columns, evaluated once per
// series before the key is ranked: the node publishes the relabelled column
// and the key ranks it. It moves a per-row label rewrite the key orders by
// (label_replace, label_join) to the level the key is computed at.
//
// The nodes that carry a key are the range grid nodes
// ([RangeWindowGridNative], [RangeWindowStaleResample]), a range-matrix
// [RangeWindow], and a [UnionAll] of such nodes, whose arms are ranked
// together as one set of series.
//
// The TopK tie order of a range topk, bottomk or limitk is the one consumer
// today; it is the first instance of the series identity key planned in
// cerberus issue #4892, which can extend this type with other key kinds.
type SeriesKey struct {
	Order   []string
	Relabel *Projection
}

// Equal reports whether two keys (either may be nil) ask for the same
// column.
func (k *SeriesKey) Equal(o *SeriesKey) bool {
	if k == nil || o == nil {
		return k == o
	}
	if (k.Relabel == nil) != (o.Relabel == nil) || (k.Relabel != nil && !k.Relabel.Equal(*o.Relabel)) {
		return false
	}
	return slices.Equal(k.Order, o.Order)
}

// Clone returns a deep copy of k; nil stays nil.
func (k *SeriesKey) Clone() *SeriesKey {
	if k == nil {
		return nil
	}
	c := &SeriesKey{Order: slices.Clone(k.Order)}
	if k.Relabel != nil {
		c.Relabel = &Projection{Expr: cloneExpr(k.Relabel.Expr), Alias: k.Relabel.Alias}
	}
	return c
}

// withSeriesKey appends k's column to schema when k is set.
func withSeriesKey(schema Schema, k *SeriesKey) Schema {
	if k == nil {
		return schema
	}
	schema.Columns = append(slices.Clone(schema.Columns), Column{Name: SeriesKeyColumn, Role: RoleOpaque})
	return schema
}

// IsSeriesRowRole reports whether a column of role holds a per-row value of a
// range node's output — the anchor, the sample timestamp or the sample value
// — rather than the identity of the series the row belongs to.
func IsSeriesRowRole(role ColumnRole) bool {
	return role == RoleAnchor || role == RoleTimestamp || role == RoleValue
}
