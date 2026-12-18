package chsql

import (
	"fmt"
	"slices"
	"strconv"

	"github.com/tsouza/cerberus/internal/chplan"
)

// This file renders a [chplan.SeriesKey]: the per-series key a range node
// publishes beside its rows. Every keyed node is rendered through a series
// frame — its output held one row per series, each per-row column an array —
// which is ranked once per series and exploded back into the node's rows:
//
//	SELECT <node columns>, _series_key
//	FROM (SELECT *, dense_rank() OVER (ORDER BY <order>) AS _series_key
//	      FROM (SELECT * REPLACE (<relabel> AS <column>) FROM (<frame>)))
//	ARRAY JOIN <array> AS _series_row_0, …
//	[WHERE _series_row_<value> IS NOT NULL]
//
// A grid node's frame is the level that already holds one row per series
// beneath its own ARRAY JOIN. A range-matrix RangeWindow's frame folds its
// rows per series. A UnionAll's frame is the union of its arms' frames, so
// the arms' series are ranked together and a series present in two arms gets
// one key.

// The prefixes of the per-row array columns a node's frame holds, of the
// arrays a UnionAll's frame re-selects from its arms' frames, and of the
// element aliases the explode reads an array under. The union's arrays are
// named apart from its arms': ClickHouse resolves a name to an alias of the
// same SELECT before a column of its source, so an arm array re-selected
// under its own name would be read back as the re-selected one.
const (
	seriesRowsAliasPrefix      = "_series_rows_"
	seriesUnionRowsAliasPrefix = "_series_union_rows_"
	seriesRowAliasPrefix       = "_series_row_"
)

// seriesRowsAlias names a node frame's i-th per-row array column.
func seriesRowsAlias(i int) string { return seriesRowsAliasPrefix + strconv.Itoa(i) }

// seriesUnionRowsAlias names a UnionAll frame's i-th per-row array column.
func seriesUnionRowsAlias(i int) string { return seriesUnionRowsAliasPrefix + strconv.Itoa(i) }

// seriesRowAlias names the exploded element of a frame's i-th array.
func seriesRowAlias(i int) string { return seriesRowAliasPrefix + strconv.Itoa(i) }

// seriesFrame is a range node's output held one row per series.
//
// level is the per-series subquery. It publishes the series columns under
// the node's output names and the array columns arrays names. columns maps each per-row output column to the array it
// is exploded from and the expression that renders it from one element;
// several columns may read one array. absent, when non-negative, is the array
// whose NULL elements are absent rows.
type seriesFrame struct {
	level   Frag
	series  []string
	arrays  []string
	columns map[string]frameColumn
	absent  int
}

// frameColumn is how one per-row column is rendered from the exploded
// element of the frame's array number array.
type frameColumn struct {
	array int
	elem  func(Frag) Frag
}

// identityElem renders an element unchanged.
func identityElem(x Frag) Frag { return x }

// unkeyedColumns is schema without its [chplan.SeriesKeyColumn]: the columns
// a keyed node renders from its frame.
func unkeyedColumns(schema chplan.Schema) []chplan.Column {
	return slices.DeleteFunc(slices.Clone(schema.Columns), func(c chplan.Column) bool {
		return c.Name == chplan.SeriesKeyColumn
	})
}

// seriesColumnNames names the columns of columns that identify a series:
// every column that is not a per-row column ([chplan.IsSeriesRowRole]).
func seriesColumnNames(columns []chplan.Column) []string {
	var out []string
	for _, c := range columns {
		if !chplan.IsSeriesRowRole(c.Role) {
			out = append(out, c.Name)
		}
	}
	return out
}

// emitKeyedFrame renders a node's rows from its frame f, with the series key
// key: f relabelled per key.Relabel, ranked, and exploded into columns, the
// node's own output columns, followed by the key.
func (e *emitter) emitKeyedFrame(f seriesFrame, key *chplan.SeriesKey, columns []chplan.Column) error {
	if err := validateSeriesKey(f, key); err != nil {
		return err
	}
	level := f.level
	if key.Relabel != nil {
		relabel := key.Relabel
		level = NewQuery().From(level).Select(StarReplace([]Frag{As(exprFrag(relabel.Expr), relabel.Alias)})).Frag()
	}
	ranked := NewQuery().From(level).Select(Star(), seriesKeyFrag(key))

	outer := NewQuery().From(ranked.Frag())
	for _, c := range columns {
		fc, perRow := f.columns[c.Name]
		if !perRow {
			outer.Select(Col(c.Name))
			continue
		}
		outer.Select(As(fc.elem(Col(seriesRowAlias(fc.array))), c.Name))
	}
	outer.Select(Col(chplan.SeriesKeyColumn))
	for i, array := range f.arrays {
		outer.ArrayJoin(As(Col(array), seriesRowAlias(i)))
	}
	if f.absent >= 0 {
		outer.Where(IsNotNull(Col(seriesRowAlias(f.absent))))
	}
	return e.emitSelect(outer)
}

// validateSeriesKey rejects a key whose order or relabel names a column that
// is not one of the frame's series columns.
func validateSeriesKey(f seriesFrame, key *chplan.SeriesKey) error {
	if len(key.Order) == 0 {
		return fmt.Errorf("%w: SeriesKey with an empty order", ErrUnsupported)
	}
	for _, column := range key.Order {
		if !slices.Contains(f.series, column) {
			return fmt.Errorf("%w: SeriesKey orders by %q, which is not a series column", ErrUnsupported, column)
		}
	}
	if key.Relabel != nil && !slices.Contains(f.series, key.Relabel.Alias) {
		return fmt.Errorf("%w: SeriesKey relabels %q, which is not a series column", ErrUnsupported, key.Relabel.Alias)
	}
	return nil
}

// gridNativeFrame is a RangeWindowGridNative's frame: the per-series grid
// level beneath its ARRAY JOIN, its anchor axis and its grid as the two
// arrays.
func (e *emitter) gridNativeFrame(r *chplan.RangeWindowGridNative) (seriesFrame, error) {
	arrayLevel, outerKeyFrags, _, _, err := e.nativeGridArrayLevel(r)
	if err != nil {
		return seriesFrame{}, err
	}
	level := NewQuery().From(arrayLevel.Frag())
	level.Select(outerKeyFrags...)
	level.Select(As(Col(nativeGridTSAlias), seriesRowsAlias(gridFrameAnchors)))
	level.Select(As(Col(nativeGridArrayAlias), seriesRowsAlias(gridFrameValues)))
	columns := map[string]frameColumn{
		RangeWindowAnchorAlias: {array: gridFrameAnchors, elem: ToDateTime64Nanos},
		r.ValueColumn: {array: gridFrameValues, elem: func(x Frag) Frag {
			return nativeGridCellValue(r.Func, r.Range.Seconds(), x)
		}},
	}
	columns[r.TimestampColumn] = columns[RangeWindowAnchorAlias]
	return seriesFrame{
		level:   level.Frag(),
		series:  seriesColumnNames(unkeyedColumns(r.RowType())),
		arrays:  gridFrameArrayNames(),
		columns: columns,
		absent:  gridFrameValues,
	}, nil
}

// The arrays of a grid node's frame: the anchor axis and the grid.
const (
	gridFrameAnchors = iota
	gridFrameValues
	gridFrameArrays
)

// gridFrameArrayNames names a grid node frame's arrays.
func gridFrameArrayNames() []string {
	names := make([]string, gridFrameArrays)
	for i := range names {
		names[i] = seriesRowsAlias(i)
	}
	return names
}

// staleResampleFrame is a RangeWindowStaleResample's frame: its per-series
// resample grid level, its anchor axis and its grid as the two arrays.
func (e *emitter) staleResampleFrame(r *chplan.RangeWindowStaleResample) (seriesFrame, error) {
	grids, columns, err := e.staleResampleGrids(r)
	if err != nil {
		return seriesFrame{}, err
	}
	level := NewQuery().From(grids)
	level.Select(Col(columns.MetricName), Col(columns.Attributes))
	level.Select(As(Col(nativeGridTSAlias), seriesRowsAlias(gridFrameAnchors)))
	level.Select(As(Col(nativeGridArrayAlias), seriesRowsAlias(gridFrameValues)))
	return seriesFrame{
		level:  level.Frag(),
		series: []string{columns.MetricName, columns.Attributes},
		arrays: gridFrameArrayNames(),
		columns: map[string]frameColumn{
			columns.Timestamp: {array: gridFrameAnchors, elem: ToDateTime64Nanos},
			columns.Value: {array: gridFrameValues, elem: func(x Frag) Frag {
				return Call("toFloat64", Call("assumeNotNull", x))
			}},
		},
		absent: gridFrameValues,
	}, nil
}

// rangeWindowFrame is a range-matrix RangeWindow's frame: the window's own
// rows, grouped by series, its anchor and its value gathered into one array
// each. The window's timestamp column is not gathered: every matrix emitter
// renders it from the anchor ([projectAnchorAsTimestampColumn]), so the frame
// renders it from the anchor element the same way.
func (e *emitter) rangeWindowFrame(r *chplan.RangeWindow) (seriesFrame, error) {
	if r.OuterRange <= 0 || len(r.Variants) > 0 || r.DownsampleTier || r.Identity {
		return seriesFrame{}, fmt.Errorf("%w: a SeriesKey needs a reducing single-function range-matrix RangeWindow", ErrUnsupported)
	}
	unkeyed := *r
	unkeyed.SeriesKey = nil
	rows, err := e.subqueryFrag(&unkeyed)
	if err != nil {
		return seriesFrame{}, err
	}
	columns := unkeyedColumns(r.RowType())
	derived := map[string]derivedColumn{}
	if alias := anchorTimestampAlias(r); alias != "" {
		derived[alias] = derivedColumn{from: RangeWindowAnchorAlias, elem: func(anchor Frag) Frag {
			if r.Offset == 0 {
				return anchor
			}
			return offsetUnshiftAnchorFrag(anchor, r.Offset.Nanoseconds())
		}}
	}
	return foldFrame(rows, columns, derived)
}

// derivedColumn is a per-row column a fold does not gather: it renders it
// from the element of the per-row column from instead.
type derivedColumn struct {
	from string
	elem func(Frag) Frag
}

// foldFrame folds rows, whose output columns are columns, into one row per
// series: grouped by the series columns, each per-row column not in derived
// gathered into its own array, in the same order across arrays. A derived
// column is rendered from the array of the column it derives from.
func foldFrame(rows Frag, columns []chplan.Column, derived map[string]derivedColumn) (seriesFrame, error) {
	series := seriesColumnNames(columns)
	level := NewQuery().From(rows)
	keys := make([]Frag, len(series))
	for i, name := range series {
		keys[i] = Col(name)
	}
	level.Select(keys...)
	frameColumns := make(map[string]frameColumn)
	var arrays []string
	for _, c := range columns {
		if !chplan.IsSeriesRowRole(c.Role) {
			continue
		}
		if _, ok := derived[c.Name]; ok {
			continue
		}
		frameColumns[c.Name] = frameColumn{array: len(arrays), elem: identityElem}
		arrays = append(arrays, seriesRowsAlias(len(arrays)))
		level.Select(As(Call("groupArray", Col(c.Name)), arrays[len(arrays)-1]))
	}
	for name, d := range derived {
		source, ok := frameColumns[d.from]
		if !ok || !slices.ContainsFunc(columns, func(c chplan.Column) bool { return c.Name == name }) {
			return seriesFrame{}, fmt.Errorf("%w: fold derives %q from %q, which it does not gather", ErrUnsupported, name, d.from)
		}
		frameColumns[name] = frameColumn{array: source.array, elem: d.elem}
	}
	level.GroupBy(keys...)
	return seriesFrame{level: level.Frag(), series: series, arrays: arrays, columns: frameColumns, absent: -1}, nil
}

// unionFrame is a UnionAll's frame: the union of its arms' frames, each
// rewritten to hold every per-row column of the union, in the union's column
// order, as its own array of rendered values with the absent rows removed.
func (e *emitter) unionFrame(u *chplan.UnionAll) (seriesFrame, error) {
	columns := unkeyedColumns(u.RowType())
	series := seriesColumnNames(columns)
	var perRow []string
	for _, c := range columns {
		if chplan.IsSeriesRowRole(c.Role) {
			perRow = append(perRow, c.Name)
		}
	}
	arms := make([]Frag, len(u.Inputs))
	for i, in := range u.Inputs {
		f, err := e.armFrame(in)
		if err != nil {
			return seriesFrame{}, err
		}
		if !slices.Equal(f.series, series) {
			return seriesFrame{}, fmt.Errorf("%w: UnionAll arm %d publishes series columns %v, not the union's %v", ErrUnsupported, i, f.series, series)
		}
		arms[i] = renderedFrameLevel(f, series, perRow)
	}
	frameColumns := make(map[string]frameColumn, len(perRow))
	arrays := make([]string, len(perRow))
	for i, name := range perRow {
		frameColumns[name] = frameColumn{array: i, elem: identityElem}
		arrays[i] = seriesUnionRowsAlias(i)
	}
	return seriesFrame{
		level:   Paren(UnionAll(arms...)),
		series:  series,
		arrays:  arrays,
		columns: frameColumns,
		absent:  -1,
	}, nil
}

// armFrame is the frame of one UnionAll arm: a node that can carry a key
// itself.
func (e *emitter) armFrame(n chplan.Node) (seriesFrame, error) {
	switch v := n.(type) {
	case *chplan.RangeWindowGridNative:
		return e.gridNativeFrame(v)
	case *chplan.RangeWindowStaleResample:
		return e.staleResampleFrame(v)
	case *chplan.RangeWindow:
		return e.rangeWindowFrame(v)
	default:
		return seriesFrame{}, fmt.Errorf("%w: a keyed UnionAll arm cannot be a %T", ErrUnsupported, n)
	}
}

// renderedFrameLevel re-selects f's level with the series columns, then one
// array per per-row column of perRow, named [seriesUnionRowsAlias], holding the column's rendered values:
// f's element expression applied to each element, the elements f marks
// absent removed first.
func renderedFrameLevel(f seriesFrame, series, perRow []string) Frag {
	q := NewQuery().From(f.level)
	for _, name := range series {
		q.Select(Col(name))
	}
	for i, name := range perRow {
		fc := f.columns[name]
		array := Col(f.arrays[fc.array])
		if f.absent >= 0 {
			array = Call("arrayFilter", Lambda2(frameElemParam, frameValueParam, IsNotNull(BareIdent(frameValueParam))), array, Col(f.arrays[f.absent]))
		}
		q.Select(As(Call("arrayMap", Lambda1(frameElemParam, fc.elem(BareIdent(frameElemParam))), array), seriesUnionRowsAlias(i)))
	}
	return q.Frag()
}

// The lambda parameters [renderedFrameLevel] renders an array's elements
// through.
const (
	frameElemParam  = "x"
	frameValueParam = "v"
)
