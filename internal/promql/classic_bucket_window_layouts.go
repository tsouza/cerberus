package promql

import (
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// classic_bucket_window_layouts.go lowers the range-mode per-series window
// stage of `histogram_quantile(phi, <agg> by (le) (<fn>(<bucket>[range])))`
// for the four window functions whose reduction of one `le` rung across time
// is decomposable — sum_over_time, avg_over_time, max_over_time and
// min_over_time — in two levels instead of one.
//
// # The reduction
//
// Prometheus folds every `le` rung as its own float series:
// funcSumOverTime (promql/functions.go:1780) sums the rung's in-window
// samples, funcAvgOverTime (functions.go:1423) divides that Kahan sum by the
// sample count, and funcMaxOverTime / funcMinOverTime (functions.go:1766 /
// 1773, through compareOverTime at functions.go:1737) keep its largest or
// smallest sample. A rung exists at a sample only when that sample's bucket
// layout carries its bound; the +Inf rung exists at every sample.
//
// Each of those folds is a fold of partial folds: the sum of a rung over a
// window is the sum of its sums over any partition of the window's samples,
// the maximum the maximum of the partial maxima, and the mean the summed
// partial sums over the summed partial counts. The two levels partition each
// (series, anchor) window by bucket layout:
//
//   - Before the fan-out, every row reduces itself to its finite layout
//     (one bound per distinct finite bound, ascending —
//     [classicBucketRowEntriesExpr]) and its cumulative ladder at those
//     bounds, with the row's total observation count as a trailing +Inf
//     rung. Two rows with the same reduced layout carry ladders of the same
//     length whose positions name the same rungs.
//   - Level one is the fan-out's own collapse, keyed by (anchor, series,
//     layout): the base aggregate under ClickHouse's -ForEach combinator
//     folds the layout's ladders position by position, so the group's state
//     is one ladder, however many samples the window holds. avg_over_time
//     also counts the group's rows.
//   - Level two groups the level-one rows by (anchor, series) — one row per
//     layout the window saw, usually one — and folds each rung across the
//     layouts carrying its bound with the sort-and-split runs of
//     classic_bucket_bound_runs.go, the +Inf rung across every layout.
//
// The result is the (bounds, cumulative ladder) tuple the single-level
// window fold publishes as hqWindowLadderAlias, so
// [classicBucketWindowLadderReshape] and the merge above it read it
// unchanged.
//
// # Exactness
//
// Bucket counts are UInt64 and every rung value a float64 of an integer, so
// each partial sum, and the sum of the partial sums, is exact below 2^53 —
// the same value in any order, and the same value the single-level window
// fold's arraySum / arrayAvg computes. The mean is then one division of that
// exact sum by the sample count: the direct mean funcAvgOverTime computes
// while its Kahan sum does not overflow. The maximum and the minimum are
// order-free outright.
//
// # Cost
//
// The single-level stage collected every in-window sample's ExplicitBounds,
// BucketCounts and TimeUnix into each window that covers it, Lookback/Step+1
// windows per sample, and then sorted every window's flattened entries; its
// fold-cost check had to materialise that collection before it could refuse
// it. A level-one group holds one ladder however many samples it folds, and
// the level-two fold sorts one entry per (layout, bound) rather than one per
// (sample, bound). The fan-out therefore carries no growing accumulator for
// its fold-cost check to bound; its pre-collapse row bound still applies.
// What still grows with the window is the number of level-one groups, one
// per distinct layout the window holds: a series whose layout changes at
// every sample costs a group per sample, and such a shape is bounded by the
// per-query memory cap, which ClickHouse enforces and cerberus answers as
// the classic-histogram memory-limit error.

// Level-one and level-two column names.
const (
	// hqWindowLayoutAlias is the level-one key: a row's reduced finite
	// layout.
	hqWindowLayoutAlias = "_hq_window_layout"
	// hqWindowLayoutLadderAlias is the level-one fold of the group's
	// ladders, one value per rung of hqWindowLayoutAlias plus the trailing
	// +Inf rung.
	hqWindowLayoutLadderAlias = "_hq_window_layout_ladder"
	// hqWindowLayoutRowsAlias is the level-one group's row count, for the
	// reductions that divide by it.
	hqWindowLayoutRowsAlias = "_hq_window_layout_rows"

	// The level-two lists of the level-one columns, one entry per layout.
	hqWindowLayoutsAlias        = "_hq_window_layouts"
	hqWindowLayoutLaddersAlias  = "_hq_window_layout_ladders"
	hqWindowLayoutRowsListAlias = "_hq_window_layout_rows_list"
)

// runsLayoutRowsSuffix names the level-two fold's lambda parameter for a
// layout's row count. Like every name of that fold it carries
// runsPrefixLayout, so it never shadows a name of the bound runs it nests in.
const runsLayoutRowsSuffix = "rn"

// classicLayoutWindowReduction is one window function's two-level reduction.
type classicLayoutWindowReduction struct {
	// partial is the level-one base aggregate, applied under -ForEach to
	// the group's ladders.
	partial chplan.Fn
	// countsRows adds the level-one row count, which fold then receives.
	countsRows bool
	// fold reduces one rung's level-one partials across the layouts that
	// carry it. rows holds those layouts' row counts, positionally aligned,
	// when countsRows is set, and is nil otherwise.
	fold func(partials, rows chplan.Expr) chplan.Expr
}

// classicLayoutWindowReductions maps each window function the two-level
// stage lowers to its reduction. A window function absent here keeps the
// single-level stage of [lowerClassicHistogramFanout]. Every function here
// has a one-sample floor (histogramWindowMinSamples), so no level needs the
// fan-out's sample-count HAVING, which could not be split across layouts.
var classicLayoutWindowReductions = map[string]classicLayoutWindowReduction{
	sumOverTimeWindowFn: {
		partial: chplan.FnSum,
		fold:    func(partials, _ chplan.Expr) chplan.Expr { return call(chplan.FnArraySum, partials) },
	},
	avgOverTimeWindowFn: {
		partial:    chplan.FnSum,
		countsRows: true,
		fold: func(partials, rows chplan.Expr) chplan.Expr {
			return &chplan.Binary{Op: chplan.OpDiv, Left: call(chplan.FnArraySum, partials), Right: call(chplan.FnArraySum, rows)}
		},
	},
	maxOverTimeWindowFn: {
		partial: chplan.FnMax,
		fold:    func(partials, _ chplan.Expr) chplan.Expr { return call(chplan.FnArrayMax, partials) },
	},
	minOverTimeWindowFn: {
		partial: chplan.FnMin,
		fold:    func(partials, _ chplan.Expr) chplan.Expr { return call(chplan.FnArrayMin, partials) },
	},
}

// lowerClassicLayoutWindowFanout is the two-level per-series window stage
// for a window function of classicLayoutWindowReductions. It publishes the
// same `(anchor_ts, Attributes, BucketCounts, ExplicitBounds)` row contract
// as the single-level stage.
func lowerClassicLayoutWindowFanout(in classicHistogramWindowInput, red classicLayoutWindowReduction, peakIndependentOfGrid bool) chplan.Node {
	layouts := histogramBucketFanoutOver(
		classicBucketLadderRows(histogramBucketFanoutRows(in.scan, in.pred, in.leMatchers, in.s), in.s), in.win,
		[]chplan.Expr{histogramIdentityExpr(in.s), &chplan.ColumnRef{Name: in.s.ExplicitBoundsColumn}},
		[]string{in.s.AttributesColumn, hqWindowLayoutAlias},
		classicLayoutWindowPartialAggs(red, in.s), in.s, in.ctx,
	)
	// The same declaration as the single-level stage's — see
	// lowerClassicHistogramFanout. One statement fits here too: the issue's
	// 720,000-row hour at a one-minute step peaks at 314-342 MiB on 26.3 and
	// 26.8 (test/chserver's TestClassicBucketRange_WindowFoldAtIssueScale).
	if f, ok := layouts.(*chplan.RangeBucketFanout); ok {
		f.PeakIndependentOfGrid = peakIndependentOfGrid
	}

	anchorRef := &chplan.ColumnRef{Name: stepGridAnchorColumn}
	attrsRef := &chplan.ColumnRef{Name: in.s.AttributesColumn}
	series := &chplan.Aggregate{
		Roles:              metricRoles(in.s),
		Input:              layouts,
		GroupBy:            []chplan.Expr{anchorRef, attrsRef},
		GroupByAliases:     []string{stepGridAnchorColumn, in.s.AttributesColumn},
		AggFuncs:           classicLayoutWindowSeriesAggs(red),
		DropEmptyOnNoGroup: true,
	}
	return classicBucketWindowLadderReshape(
		series,
		classicLayoutWindowLadderExpr(red),
		[]chplan.Projection{
			{Expr: anchorRef, Alias: stepGridAnchorColumn},
			{Expr: attrsRef, Alias: in.s.AttributesColumn},
		},
		in.s,
	)
}

// classicBucketLadderRows rewrites every row of input in place to its
// reduced form: ExplicitBounds becomes the row's distinct finite bounds,
// ascending, and BucketCounts the row's cumulative float ladder at those
// bounds followed by its total observation count, the +Inf rung — see
// [classicBucketRowEntriesExpr] and [classicBucketRowTotalColumnExpr]. The
// two replacements render the same entries expression, which ClickHouse
// evaluates once per row.
func classicBucketLadderRows(input chplan.Node, s schema.Metrics) chplan.Node {
	entries := func() chplan.Expr {
		return classicBucketRowEntriesExpr(
			&chplan.ColumnRef{Name: s.ExplicitBoundsColumn}, &chplan.ColumnRef{Name: s.BucketCountsColumn}, nil,
		)
	}
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: input,
		Replacements: []chplan.Projection{
			{
				Expr: call(
					chplan.FnArrayConcat,
					tupleAt(entries(), runsTupleValues),
					call(chplan.FnArray, classicBucketRowTotalColumnExpr(s)),
				),
				Alias: s.BucketCountsColumn,
			},
			{Expr: tupleAt(entries(), runsTupleBounds), Alias: s.ExplicitBoundsColumn},
		},
	}
}

// classicLayoutWindowPartialAggs is level one's functions: red.partial
// under -ForEach over the reduced ladders, and the row count when red
// divides by it.
func classicLayoutWindowPartialAggs(red classicLayoutWindowReduction, s schema.Metrics) []chplan.AggFunc {
	aggs := []chplan.AggFunc{{
		Fn:          red.partial,
		Combinators: []chplan.AggCombinator{chplan.CombForEach},
		Args:        []chplan.Expr{&chplan.ColumnRef{Name: s.BucketCountsColumn}},
		Alias:       hqWindowLayoutLadderAlias,
	}}
	if red.countsRows {
		aggs = append(aggs, chplan.AggFunc{Fn: chplan.FnCount, Alias: hqWindowLayoutRowsAlias})
	}
	return aggs
}

// classicLayoutWindowSeriesAggs is level two's functions: the lists, one
// entry per layout, of the level-one columns classicLayoutWindowLadderExpr
// reads.
func classicLayoutWindowSeriesAggs(red classicLayoutWindowReduction) []chplan.AggFunc {
	list := func(column, alias string) chplan.AggFunc {
		return chplan.AggFunc{Fn: chplan.FnGroupArray, Args: []chplan.Expr{&chplan.ColumnRef{Name: column}}, Alias: alias}
	}
	aggs := []chplan.AggFunc{
		list(hqWindowLayoutAlias, hqWindowLayoutsAlias),
		list(hqWindowLayoutLadderAlias, hqWindowLayoutLaddersAlias),
	}
	if red.countsRows {
		aggs = append(aggs, list(hqWindowLayoutRowsAlias, hqWindowLayoutRowsListAlias))
	}
	return aggs
}

// classicLayoutWindowLadderExpr renders level two's fold of one (anchor,
// series) group as tuple(union bounds, cumulative ladder): one rung per
// distinct finite bound across the group's layouts, folded by red.fold over
// the layouts carrying it, and the trailing +Inf rung folded over every
// layout.
func classicLayoutWindowLadderExpr(red classicLayoutWindowReduction) chplan.Expr {
	layouts := chplan.Expr(&chplan.ColumnRef{Name: hqWindowLayoutsAlias})
	ladders := chplan.Expr(&chplan.ColumnRef{Name: hqWindowLayoutLaddersAlias})
	var rowsList chplan.Expr
	bounds, ladder := prefixed(runsPrefixLayout, runsRowBoundsSuffix), prefixed(runsPrefixLayout, runsRowCountsSuffix)
	rowsParam := prefixed(runsPrefixLayout, runsLayoutRowsSuffix)
	n := call(chplan.FnLength, bare(bounds))
	// Each layout's entries: its finite bounds, the ladder's rungs at them
	// (every position but the trailing +Inf one), and — for a reduction
	// that divides by it — the layout's row count stamped on each entry.
	elems := []chplan.Expr{bare(bounds), call(chplan.FnArraySlice, bare(ladder), &chplan.LitInt{V: firstPosition}, n)}
	params := []string{bounds, ladder}
	lists := []chplan.Expr{layouts, ladders}
	if red.countsRows {
		rowsList = &chplan.ColumnRef{Name: hqWindowLayoutRowsListAlias}
		elems = append(elems, call(chplan.FnArrayWithConstant, n, bare(rowsParam)))
		params = append(params, rowsParam)
		lists = append(lists, rowsList)
	}
	entries := call(chplan.FnArrayMap, append([]chplan.Expr{lambda(call(chplan.FnTuple, elems...), params...)}, lists...)...)
	// The +Inf rung is every ladder's last position.
	infs := call(
		chplan.FnArrayMap,
		lambda(&chplan.Subscript{Container: bare(ladder), Key: call(chplan.FnLength, bare(ladder))}, ladder),
		ladders,
	)
	return classicBucketRowsEntriesFlattened(runsPrefixLayout, entries, red.countsRows, func(eb, ev, en chplan.Expr) chplan.Expr {
		payloads := []chplan.Expr{ev}
		if red.countsRows {
			payloads = append(payloads, en)
		}
		return classicBucketBoundRunsExpr(runsPrefixLayout, eb, payloads, func(union chplan.Expr, runs []chplan.Expr) chplan.Expr {
			run, rowsRun := runsPrefixLayout+runsRunSuffix, runsPrefixLayout+runsRunOrderSuffix
			var rungs chplan.Expr
			if red.countsRows {
				rungs = call(chplan.FnArrayMap, lambda(red.fold(bare(run), bare(rowsRun)), run, rowsRun), runs[0], runs[1])
			} else {
				rungs = call(chplan.FnArrayMap, lambda(red.fold(bare(run), nil), run), runs[0])
			}
			return call(chplan.FnTuple, union, call(chplan.FnArrayConcat, rungs, call(chplan.FnArray, red.fold(infs, rowsList))))
		})
	})
}
