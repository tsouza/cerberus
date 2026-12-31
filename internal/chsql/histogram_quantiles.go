package chsql

import (
	"fmt"
	"math"
	"slices"
	"strconv"

	"github.com/tsouza/cerberus/internal/chplan"
)

const (
	hqLevelsRawColumn = "_cerb_hq_levels_raw"
	hqLevelsColumn    = "_cerb_hq_levels"
	hqLevelColumn     = "_cerb_hq_level"
)

// emitHistogramQuantiles prepares one classic bucket ladder and expands all
// requested constant quantiles from it. The plural ClickHouse aggregate is
// used when the singular native aggregate was selected; otherwise the legacy
// Prometheus-compatible interpolation shares every preparation stage and only
// repeats the irreducibly phi-dependent rank search.
func (e *emitter) emitHistogramQuantiles(q *chplan.HistogramQuantiles) error {
	if q.Histogram == nil || len(q.Levels) == 0 {
		return fmt.Errorf("%w: HistogramQuantiles requires a histogram and levels", ErrUnsupported)
	}
	if q.Histogram.NativeKernel != "" {
		// Each level reads its own literal phi; the plan's phi is not read.
		kernel, h := *q, *q.Histogram
		h.PhiExpr = nil
		kernel.Histogram = &h
		return e.emitHistogramQuantilesKernel(&kernel)
	}
	prepared, h, helpers, err := e.classicLadderStages("HistogramQuantiles", q.Histogram)
	if err != nil {
		return err
	}
	// Each level reads its own literal phi; the plan's phi is not read.
	levelsOf := *h
	levelsOf.PhiExpr = nil
	h = &levelsOf

	levels := prepared.bind(h, helpers, func(helpers hqClassicHelperColumns) Frag {
		if h.UseNativeQuantileAggregate {
			raw := sharedPrometheusQuantilesAggregate(h, q.Levels, helpers)
			return hqLet([]hqBinding{{hqLevelsRawColumn, raw}}, sharedPrometheusQuantilesValues(h, q.Levels, helpers))
		}
		// Each level's rank-walk stop index bound to its own parameter, then
		// each level's interpolation over its own index.
		stops := make([]hqBinding, len(q.Levels))
		values := make([]Frag, len(q.Levels))
		for i, level := range q.Levels {
			levelHistogram := *h
			levelHistogram.Phi = level.Phi
			levelHelpers := helpers
			levelHelpers.idx = hqClassicIdxColumn + "_" + strconv.Itoa(i)
			stops[i] = hqBinding{levelHelpers.idx, newHQClassicWriters(&levelHistogram, helpers).idx()}
			values[i] = histogramQuantileValueFrag(&levelHistogram, levelHelpers)
		}
		return hqLet(stops, Array(values...))
	})
	valued := NewQuery()
	for _, column := range prepared.carried {
		valued.Select(Col(column))
	}
	valued.Select(As(levels, hqLevelsColumn)).From(Subquery(prepared.query))

	return e.emitSelect(hqLevelRows(valued, hqLevelGrouping{
		groupBy:          h.GroupBy,
		groupByAliases:   h.GroupByAliases,
		attributesColumn: h.AttributesColumn,
		labelName:        q.LabelName,
	}, q.Levels))
}

// hqLevelGrouping is the part of a plural quantile plan that shapes its
// output rows: the per-series group keys and the label that names each level.
type hqLevelGrouping struct {
	groupBy          []chplan.Expr
	groupByAliases   []string
	attributesColumn string
	labelName        string
}

// hqLevelRows expands valued's hqLevelsColumn array into one row per level.
// Each row projects the group keys under their aliases (a key past the end of
// the alias list stays unaliased), stamps labelName=Level.Label into the key
// aliased as the attributes column, and carries the level's quantile as
// `Value`.
func hqLevelRows(valued *QueryBuilder, g hqLevelGrouping, levels []chplan.HistogramQuantileLevel) *QueryBuilder {
	expanded := NewQuery().Select(Star(), As(
		Call("arrayJoin", Call("arrayZip", hqLevelLabels(levels), Col(hqLevelsColumn))),
		hqLevelColumn,
	)).From(Subquery(valued))

	query := NewQuery().From(Subquery(expanded))
	g.selectKeys(query)
	return query.Select(As(TupleIndex(Col(hqLevelColumn), 2), "Value"))
}

// selectKeys projects the group keys onto query under their aliases (a key
// past the end of the alias list stays unaliased), stamping
// labelName=Level.Label into the key aliased as the attributes column, read
// off the level tuple query's rows carry under hqLevelColumn.
func (g hqLevelGrouping) selectKeys(query *QueryBuilder) {
	for _, key := range g.keys() {
		query.SelectAs(key.value, key.alias)
	}
}

// keys is each group key's output value and alias ("" past the end of the
// alias list), the one published as the attributes column stamped by
// [hqLevelGrouping.levelKey].
func (g hqLevelGrouping) keys() []hqNativeKey {
	keys := make([]hqNativeKey, len(g.groupBy))
	for i, group := range g.groupBy {
		alias := ""
		if i < len(g.groupByAliases) {
			alias = g.groupByAliases[i]
		}
		keys[i] = hqNativeKey{value: g.levelKey(func(b *Builder) { _ = b.Expr(group) }, alias), alias: alias}
	}
	return keys
}

// hqLevelLabels is the array of level labels, positionally aligned with the
// per-level quantile array the plural emitters zip it with.
func hqLevelLabels(levels []chplan.HistogramQuantileLevel) Frag {
	labels := make([]Frag, len(levels))
	for i, level := range levels {
		labels[i] = InlineLit(level.Label)
	}
	return Array(labels...)
}

// levelKey is the output value of the group key published as alias, on a row
// whose expanded level is hqLevelColumn: the key itself, except that the key
// published as the attributes column also carries labelName=Level.Label. A
// stored labelName key is stripped before the append: Prometheus sets the
// quantile label, and mapConcat keeps duplicate keys rather than letting the
// later one win.
func (g hqLevelGrouping) levelKey(key Frag, alias string) Frag {
	if alias != g.attributesColumn {
		return key
	}
	stored := Call("mapFilter", Lambda2("k", "v", Neq(BareIdent("k"), InlineLit(g.labelName))), key)
	return ParsedMapType(Call("mapConcat", stored, Call("map", InlineLit(g.labelName), TupleIndex(Col(hqLevelColumn), 1))))
}

func sharedPrometheusQuantilesAggregate(h *chplan.HistogramQuantile, levels []chplan.HistogramQuantileLevel, helpers hqClassicHelperColumns) Frag {
	w := newHQClassicWriters(h, helpers)
	nameParts := []Frag{InlineLit("quantilesPrometheusHistogram(")}
	for i, level := range levels {
		if i > 0 {
			nameParts = append(nameParts, InlineLit(","))
		}
		nameParts = append(nameParts, Call("toString", InlineLit(aggregatePhi(level.Phi))))
	}
	nameParts = append(nameParts, InlineLit(")"))
	aggregate := Call("concat", nameParts...)
	inf := verbatim("inf")
	bounds := Call("arrayPushBack", w.bounds(), inf)
	counts := If(Neq(w.cumCount(), w.boundCount()), w.cum(), Call("arrayPushBack", w.cum(), w.observations()))
	return Call("arrayReduce", aggregate, bounds, counts)
}

// aggregatePhi maps phi into the [0, 1] domain quantilesPrometheusHistogram
// accepts as a parameter; NaN maps to 0. The out-of-domain answer itself is
// decided by sharedPrometheusQuantilesValues, which never reads the aggregate
// for such a level.
func aggregatePhi(phi float64) float64 {
	if math.IsNaN(phi) {
		return 0
	}
	return math.Min(1, math.Max(0, phi))
}

func sharedPrometheusQuantilesValues(h *chplan.HistogramQuantile, levels []chplan.HistogramQuantileLevel, helpers hqClassicHelperColumns) Frag {
	w := newHQClassicWriters(h, helpers)
	nan := verbatim("nan")
	values := make([]Frag, len(levels))
	for i, level := range levels {
		levelHistogram := *h
		levelHistogram.Phi, levelHistogram.PhiExpr = level.Phi, nil
		raw := Subscript(Col(hqLevelsRawColumn), InlineLit(i+1))
		values[i] = hqPhiDomain(&levelHistogram, w, w.emptyLadderNaN(nan, raw))
	}
	return Array(values...)
}

// emitHistogramQuantilesNative shares the expensive exponential-histogram
// bucket normalisation, cumulative walks and populated-bound discovery. Each
// phi still has its own rank position and interpolation, but those operate on
// the shared prepared arrays instead of rebuilding the histogram N times.
func (e *emitter) emitHistogramQuantilesNative(q *chplan.HistogramQuantilesNative) error {
	if q.Histogram == nil || len(q.Levels) == 0 {
		return fmt.Errorf("%w: HistogramQuantilesNative requires a histogram and levels", ErrUnsupported)
	}
	h := *q.Histogram
	fields := []struct {
		field    chplan.HistogramField
		target   *string
		optional bool
	}{
		{chplan.HistogramFieldCount, &h.CountColumn, false},
		{chplan.HistogramFieldSum, &h.SumColumn, false},
		{chplan.HistogramFieldScale, &h.ScaleColumn, false},
		{chplan.HistogramFieldZeroThreshold, &h.ZeroThresholdColumn, true},
		{chplan.HistogramFieldZeroCount, &h.ZeroCountColumn, false},
		{chplan.HistogramFieldPositiveOffset, &h.PositiveOffsetColumn, false},
		{chplan.HistogramFieldPositiveBucketCounts, &h.PositiveBucketCountsColumn, false},
		{chplan.HistogramFieldNegativeOffset, &h.NegativeOffsetColumn, false},
		{chplan.HistogramFieldNegativeBucketCounts, &h.NegativeBucketCountsColumn, false},
	}
	for _, requirement := range fields {
		if requirement.optional && *requirement.target == "" {
			continue
		}
		column, err := histogramFieldChildColumn("HistogramQuantilesNative", h.Input, requirement.field, requirement.optional)
		if err != nil {
			return err
		}
		*requirement.target = column
	}
	sub, err := e.subqueryFrag(h.Input)
	if err != nil {
		return err
	}

	// The levels expand first, through an ARRAY JOIN of the (label, phi)
	// pairs over the input rows, and one quantile reads its row's phi as a
	// computed one. The quantile's expressions are then analysed once for
	// every level, where a quantile per level repeats them all in the SELECT.
	grouping := hqLevelGrouping{
		groupBy:          h.GroupBy,
		groupByAliases:   h.GroupByAliases,
		attributesColumn: h.AttributesColumn,
		labelName:        q.LabelName,
	}
	h.Phi, h.PhiExpr = 0, &chplan.FuncCall{Fn: chplan.FnTupleElement, Args: []chplan.Expr{
		&chplan.BareIdent{Name: hqLevelColumn}, &chplan.LitInt{V: hqLevelPhiAt},
	}}
	var constant Frag
	if !slices.ContainsFunc(q.Levels, func(l chplan.HistogramQuantileLevel) bool { return !hqOutsideDomain(l.Phi) }) {
		constant = hqNativeOutsideDomain(TupleIndex(Col(hqLevelColumn), hqLevelPhiAt))
	}
	levels := func(from Frag) Frag {
		return Subquery(NewQuery().Select(Star(), As(Call("arrayJoin", Call("arrayZip", hqLevelLabels(q.Levels), hqLevelPhis(q.Levels))), hqLevelColumn)).From(from))
	}
	// As in the single-phi emitter, when every output key is an input column
	// the fields are read straight off the ARRAY JOIN materialization
	// boundary's tuple.
	row := h.Input.RowType()
	if keys, fields, ok := hqNativeInlineUnpack(&h, row); ok {
		stages := &hqNativeStages{from: levels(histogramInputBoundary(sub, row))}
		published := make([]hqNativeKey, len(keys))
		for i, key := range keys {
			published[i] = hqNativeKey{value: grouping.levelKey(histogramInputField(key.index), key.alias), alias: key.alias}
		}
		return e.emitSelect(hqNativeQuantileRows(stages, &h, constant, fields, published))
	}
	stages := &hqNativeStages{from: levels(sub)}
	published := grouping.keys()
	for i, group := range h.GroupBy {
		published[i].alias = hqNativeKeyName(group, published[i].alias)
	}
	return e.emitSelect(hqNativeQuantileRows(stages, &h, constant, nil, published))
}

// hqLevelPhiAt is the position of a level's phi in the (label, phi) pairs
// [emitHistogramQuantilesNative] expands, after its label.
const hqLevelPhiAt = 2

// hqLevelPhis is the array of level phis, positionally aligned with
// hqLevelLabels.
func hqLevelPhis(levels []chplan.HistogramQuantileLevel) Frag {
	phis := make([]Frag, len(levels))
	for i, level := range levels {
		phis[i] = InlineLit(level.Phi)
	}
	return Array(phis...)
}
