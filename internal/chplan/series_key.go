package chplan

import "slices"

// SeriesKeyColumn is the output column a grid node's [SeriesKey] is
// published under.
const SeriesKeyColumn = "_series_key"

// SeriesKey asks a range grid node for a compact per-series identity
// column: a UInt64 computed once per series, at the level where each series
// is still one row, and carried onto every grid row the node's ARRAY JOIN
// produces from it. A consumer that orders or groups by series identity can
// use the key instead of the label columns, which a ClickHouse sort or
// grouping would otherwise materialise once per grid row.
//
// The key is the series' dense rank in Order: Order names the node's own
// series columns (a subset of its grouping columns, in significance order),
// and two series' keys compare exactly as their Order columns compare in
// ClickHouse. The column is published as [SeriesKeyColumn], with
// [RoleOpaque].
//
// The TopK tie order of a range topk, bottomk or limitk is the one consumer
// today; it is the first instance of the series identity key planned in
// cerberus issue #4892, which can extend this type with other key kinds.
type SeriesKey struct {
	Order []string
}

// Equal reports whether two keys (either may be nil) ask for the same
// column.
func (k *SeriesKey) Equal(o *SeriesKey) bool {
	if k == nil || o == nil {
		return k == o
	}
	return slices.Equal(k.Order, o.Order)
}

// Clone returns a deep copy of k; nil stays nil.
func (k *SeriesKey) Clone() *SeriesKey {
	if k == nil {
		return nil
	}
	return &SeriesKey{Order: slices.Clone(k.Order)}
}

// withSeriesKey appends k's column to schema when k is set.
func withSeriesKey(schema Schema, k *SeriesKey) Schema {
	if k == nil {
		return schema
	}
	schema.Columns = append(schema.Columns, Column{Name: SeriesKeyColumn, Role: RoleOpaque})
	return schema
}
