package chsql

import "github.com/tsouza/cerberus/internal/chplan"

// seriesKeyFrag renders a [chplan.SeriesKey] at a level that holds one row
// per series: the series' dense rank over its Order columns, ascending, as
// [chplan.SeriesKeyColumn]. dense_rank compares the columns with the same
// comparator an ORDER BY of them uses, so two series' keys compare as their
// Order columns do.
func seriesKeyFrag(k *chplan.SeriesKey) Frag {
	order := make([]OrderKey, len(k.Order))
	for i, column := range k.Order {
		order[i] = OrderKey{Expr: Col(column)}
	}
	return As(Window(Call("dense_rank"), nil, order), chplan.SeriesKeyColumn)
}
