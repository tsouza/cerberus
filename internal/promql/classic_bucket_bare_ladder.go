package promql

import (
	"math"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// classic_bucket_bare_ladder.go builds the bucket ladder a bare classic
// selector hands histogram_quantile: `histogram_quantile(phi, x_bucket)`.
//
// Prometheus reads each `le` series of `x_bucket` as a series of its own, so
// an instant selection takes every rung's own newest sample in the lookback
// window (the evaluator's vectorSelectorSingle in the promql package's
// engine.go at the pinned v0.316.0-cerberus-parser.2), and a stale marker
// ends the rungs it was written for. A stored classic-histogram row carries the whole ladder of one
// scrape, so the rows of one series in the window can disagree on the
// layout: after a bucket-layout change the old layout's rungs stay in the
// lookback next to the new layout's until their own newest sample ages out.
// The ladder of one series at one instant is therefore, for each bound any
// row in the window carries, the cumulative count of the newest row that
// carries it — kept only when that row is newer than every stale marker in
// the window, the marker a scrape failure writes into every rung the series
// exposed (parity_chdb.go's appendClassicStaleMarker reads a NoRecordedValue
// row the same way).
//
// The selection runs in two aggregation levels:
//
//	Project  [keys, BucketCounts, ExplicitBounds]      (one ladder per series)
//	  Aggregate groupBy=[keys]  having=<newest layout row is no stale marker>
//	            funcs=[groupArray((ts, bounds, counts, flags)), max(stale_ts)]
//	    Aggregate groupBy=[keys, ExplicitBounds]       (one row per layout)
//	              funcs=[argMax(BucketCounts, TimeUnix), max(TimeUnix),
//	                     argMax(Flags, TimeUnix), maxIf(TimeUnix, <stale>)]
//
// The first level keeps the newest row of each layout, which costs what the
// newest row of the series costs, and every rung of a layout shares that
// row. A series almost always carries one layout in its window; the second
// level then hands that row's ladder through as stored. Only a series with
// several layouts in the window pays for the merge: every layout's rungs,
// keyed by bound, folded by `maxMap` over (row time, cumulative count) so
// each bound keeps its newest row's count, then kept by liveness and by the
// selector's `le` matchers.
//
// The output is the cumulative ladder (chplan.HistogramQuantile's
// BucketCountsColumn contract): the finite bounds as ExplicitBounds and
// one cumulative count per bound plus the trailing +Inf rung, which is the
// row's total, as readSeededClassicHistograms flattens it. Rungs taken from
// different rows can dip; the kernel's monotonic repair lifts them
// (chplan.HistogramQuantile).

// Aliases of the two aggregation levels. The `_hq_` prefix keeps them out of
// the user-label namespace, as for every other histogram_quantile alias.
const (
	// hqBareLayoutAlias is the first level's layout key: a row's
	// ExplicitBounds.
	hqBareLayoutAlias = "_hq_layout"
	// hqBareLayoutCountsAlias, hqBareLayoutTimeAlias and
	// hqBareLayoutFlagsAlias are the newest row of a layout: its
	// BucketCounts, its time and its Flags.
	hqBareLayoutCountsAlias = "_hq_layout_counts"
	hqBareLayoutTimeAlias   = "_hq_layout_ts"
	hqBareLayoutFlagsAlias  = "_hq_layout_flags"
	// hqBareLayoutStaleAlias is the time of the layout's newest stale
	// marker, the zero time when it holds none.
	hqBareLayoutStaleAlias = "_hq_layout_stale_ts"
	// hqBareLayoutsAlias is the second level's list of the series' layouts.
	hqBareLayoutsAlias = "_hq_layouts"
	// hqBareStaleAlias is the time of the series' newest stale marker.
	hqBareStaleAlias = "_hq_stale_ts"
	// hqBareLadderAlias is the series' ladder before it is unpacked: the
	// (keys, values) pair of its finite bounds and cumulative counts.
	hqBareLadderAlias = "_hq_ladder"
)

// Positions of a hqBareLayoutsAlias entry, the tuple
// (layout time, layout bounds, layout counts[, layout flags]).
const (
	bareLayoutTimePos   = 1
	bareLayoutBoundsPos = 2
	bareLayoutCountsPos = 3
	bareLayoutFlagsPos  = 4
)

// Positions of a (keys, values) pair: the `maxMap` result, whose values are
// (row time, cumulative count) rungs, and the kept ladder, whose values are
// cumulative counts. The ladder (hqBareLadderAlias) is a (keys, values) pair
// too: its finite bounds and its cumulative counts, and with `le` matchers a
// third part, whether they keep any rung.
const (
	bareKeysPos     = 1
	bareValuesPos   = 2
	bareHasRungsPos = 3
	bareRungTimePos = 1
	bareRungCumPos  = 2
)

// bareLadderMergeAgg is the aggregate arrayReduce folds the layouts' rungs
// with: per bound, the greatest (row time, cumulative count) tuple, which is
// the newest row's count. It is arrayReduce's aggregate-name argument, data
// ClickHouse interprets (chplan.FnArrayReduce).
const bareLadderMergeAgg = "maxMap"

// bareLadderMinRungs is BucketQuantile's `len(buckets) < 2` guard
// (promql/quantile.go): the +Inf rung and at least one finite bound.
const bareLadderMinRungs = 2

// bareLastElement subscripts an array's last element.
const bareLastElement = -1

// Lambda parameter and binding names. The `kb` prefix keeps them apart from
// the bound-runs merge's own (classic_bucket_bound_runs.go).
const (
	bareParamLayout = "kbl"
	bareParamCount  = "kbc"
	bareParamBound  = "kbb"
	bareParamPrev   = "kbp"
	bareParamRung   = "kbr"
	bareParamKeep   = "kbk"
	bareParamRungs  = "kbs"
	bareParamLadder = "kbd"
)

// classicBareRows is the row set the layout level reads: input with each
// row's non-finite interior bounds dropped
// ([classicBucketFiniteBoundsRestriction]).
func classicBareRows(input chplan.Node, s schema.Metrics) chplan.Node {
	return classicBucketFiniteBoundsRestriction(input, s)
}

// classicBareLayoutKeys appends the layout key to a series grouping.
func classicBareLayoutKeys(keys []chplan.Expr, aliases []string, s schema.Metrics) ([]chplan.Expr, []string) {
	return append(append([]chplan.Expr{}, keys...), &chplan.ColumnRef{Name: s.ExplicitBoundsColumn}),
		append(append([]string{}, aliases...), hqBareLayoutAlias)
}

// classicBareLayoutAggs is the layout level's functions: the newest row of
// one (series, layout) group, and the time of its newest stale marker. A
// schema without an established Flags column reads no marker.
func classicBareLayoutAggs(s schema.Metrics) []chplan.AggFunc {
	ts := &chplan.ColumnRef{Name: s.TimestampColumn}
	aggs := []chplan.AggFunc{
		{Fn: chplan.FnArgMax, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.BucketCountsColumn}, ts}, Alias: hqBareLayoutCountsAlias},
		{Fn: chplan.FnMax, Args: []chplan.Expr{ts}, Alias: hqBareLayoutTimeAlias},
	}
	if s.StaleMarkerFlagsColumn() == "" {
		return aggs
	}
	latest := staleLatestFlagsExpr(s)
	return append(
		aggs,
		chplan.AggFunc{Fn: latest.Fn, Args: latest.Args, Alias: hqBareLayoutFlagsAlias},
		chplan.AggFunc{
			Fn:          chplan.FnMax,
			Combinators: []chplan.AggCombinator{chplan.CombIf},
			Args:        []chplan.Expr{ts, staleMarkerFlagSet(&chplan.ColumnRef{Name: s.StaleMarkerFlagsColumn()})},
			Alias:       hqBareLayoutStaleAlias,
		},
	)
}

// classicBareInstantLayouts is the layout level of an instant selection:
// one row per (series, layout) over rows.
func classicBareInstantLayouts(rows chplan.Node, s schema.Metrics) chplan.Node {
	keys, aliases := classicBareLayoutKeys([]chplan.Expr{histogramIdentityExpr(s)}, []string{s.AttributesColumn}, s)
	return &chplan.Aggregate{
		Roles:              metricRoles(s),
		Input:              rows,
		GroupBy:            keys,
		GroupByAliases:     aliases,
		AggFuncs:           classicBareLayoutAggs(s),
		DropEmptyOnNoGroup: true,
	}
}

// classicBareLadder is the series level over layouts, the layout level's
// output, and the ladder projection: one row per series, its key columns
// published under aliases, the cumulative ladder as BucketCounts and the
// finite bounds as ExplicitBounds. leMatchers are the selector's `le`
// matchers, which select rungs of the ladder.
func classicBareLadder(layouts chplan.Node, aliases []string, leMatchers []*labels.Matcher, s schema.Metrics) chplan.Node {
	flags := s.StaleMarkerFlagsColumn() != ""
	entry := []chplan.Expr{
		&chplan.ColumnRef{Name: hqBareLayoutTimeAlias},
		&chplan.ColumnRef{Name: hqBareLayoutAlias},
		&chplan.ColumnRef{Name: hqBareLayoutCountsAlias},
	}
	if flags {
		entry = append(entry, &chplan.ColumnRef{Name: hqBareLayoutFlagsAlias})
	}
	aggs := []chplan.AggFunc{{Fn: chplan.FnGroupArray, Args: []chplan.Expr{call(chplan.FnTuple, entry...)}, Alias: hqBareLayoutsAlias}}
	var having chplan.Expr
	if flags {
		aggs = append(aggs, chplan.AggFunc{
			Fn:    chplan.FnMax,
			Args:  []chplan.Expr{&chplan.ColumnRef{Name: hqBareLayoutStaleAlias}},
			Alias: hqBareStaleAlias,
		})
		// The series' newest row is a stale marker: every rung ended.
		having = notStaleMarkerFlags(call(
			chplan.FnArgMax,
			&chplan.ColumnRef{Name: hqBareLayoutFlagsAlias},
			&chplan.ColumnRef{Name: hqBareLayoutTimeAlias},
		))
	}
	keys := make([]chplan.Expr, len(aliases))
	for i, a := range aliases {
		keys[i] = &chplan.ColumnRef{Name: a}
	}
	series := &chplan.Aggregate{
		Roles:              metricRoles(s),
		Input:              layouts,
		GroupBy:            keys,
		GroupByAliases:     aliases,
		AggFuncs:           aggs,
		Having:             having,
		DropEmptyOnNoGroup: true,
	}

	ladder := classicBareMergedLadder(leMatchers, s)
	if len(leMatchers) == 0 {
		// One layout in the window: its newest row is every rung's newest
		// sample, newer than any stale marker the HAVING let through.
		single := &chplan.Binary{
			Op:    chplan.OpEq,
			Left:  call(chplan.FnLength, &chplan.ColumnRef{Name: hqBareLayoutsAlias}),
			Right: &chplan.LitInt{V: 1},
		}
		only := func(pos int64) chplan.Expr {
			return tupleAt(&chplan.Subscript{Container: &chplan.ColumnRef{Name: hqBareLayoutsAlias}, Key: &chplan.LitInt{V: 1}}, pos)
		}
		// A bound the layout lists twice is one entry listed twice, not
		// two samples: the rung keeps its first count, and the repeated
		// entry's mass reaches the next distinct rung, as the stored
		// row's bucket series reach Prometheus. The kernel's coalescing
		// would instead sum the repeated rungs (chplan.HistogramQuantile).
		firstOfRun := func() chplan.Expr { return classicBareFirstOfRunMask(only(bareLayoutBoundsPos)) }
		layoutCounts := call(
			chplan.FnArrayFilter,
			lambda(bare(bareParamKeep), bareParamCount, bareParamKeep),
			classicBareLayoutCumulative(only(bareLayoutBoundsPos), only(bareLayoutCountsPos)),
			call(chplan.FnArrayPushBack, firstOfRun(), &chplan.LitBool{V: true}),
		)
		layoutBounds := call(
			chplan.FnArrayFilter,
			lambda(bare(bareParamKeep), bareParamBound, bareParamKeep),
			only(bareLayoutBoundsPos),
			firstOfRun(),
		)
		ladder = call(chplan.FnIf, single, call(chplan.FnTuple, layoutBounds, layoutCounts), ladder)
	}

	// The ladder is projected once and unpacked one level up, so the merge
	// that builds it is written out once: each of the two columns reading
	// it directly would carry the whole merge, which ClickHouse analyses
	// once per copy.
	laddered := make([]chplan.Projection, 0, len(aliases)+1)
	unpacked := make([]chplan.Projection, 0, len(aliases)+2)
	for _, a := range aliases {
		laddered = append(laddered, chplan.Projection{Expr: &chplan.ColumnRef{Name: a}, Alias: a})
		unpacked = append(unpacked, chplan.Projection{Expr: &chplan.ColumnRef{Name: a}, Alias: a})
	}
	laddered = append(laddered, chplan.Projection{Expr: ladder, Alias: hqBareLadderAlias})
	ladderRef := &chplan.ColumnRef{Name: hqBareLadderAlias}
	unpacked = append(
		unpacked,
		chplan.Projection{Expr: tupleAt(ladderRef, bareValuesPos), Alias: s.BucketCountsColumn},
		chplan.Projection{Expr: tupleAt(chplan.CloneExpr(ladderRef), bareKeysPos), Alias: s.ExplicitBoundsColumn},
	)
	merged := chplan.Node(&chplan.Project{Roles: metricScanRoles(s, s.HistogramTable), Input: series, Projections: laddered})
	if len(leMatchers) > 0 {
		// The matchers may select no bucket series of a histogram, which then
		// is not in the selection at all.
		merged = &chplan.Filter{Input: merged, Predicate: tupleAt(chplan.CloneExpr(ladderRef), bareHasRungsPos)}
	}
	return &chplan.Project{
		Roles:       metricScanRoles(s, s.HistogramTable),
		Input:       merged,
		Projections: unpacked,
	}
}

// classicBareFirstOfRunMask flags, over a layout's ascending bounds, the
// first bound of every run of equal bounds. It compares each bound with the
// one before it by zipping the array against itself shifted right by one
// behind a leading NaN, which compares unequal to everything, so no lambda
// reads the bounds through a capture.
func classicBareFirstOfRunMask(bounds chplan.Expr) chplan.Expr {
	shifted := call(
		chplan.FnArraySlice,
		call(chplan.FnArrayPushFront, chplan.CloneExpr(bounds), &chplan.LitFloat{V: math.NaN()}),
		&chplan.LitInt{V: 1},
		call(chplan.FnLength, chplan.CloneExpr(bounds)),
	)
	return call(
		chplan.FnArrayMap,
		lambda(&chplan.Binary{Op: chplan.OpNe, Left: bare(bareParamBound), Right: bare(bareParamPrev)}, bareParamBound, bareParamPrev),
		chplan.CloneExpr(bounds),
		shifted,
	)
}

// classicBareLayoutCumulative is one layout's cumulative ladder: the
// running count at each of its finite bounds, then the +Inf rung, the
// row's total. Its length is always length(bounds) + 1, whichever of the
// two stored shapes counts has (with or without the overflow bucket), and
// its counts are Float64, the type of a merged ladder.
func classicBareLayoutCumulative(bounds, counts chplan.Expr) chplan.Expr {
	n := func() chplan.Expr { return call(chplan.FnLength, chplan.CloneExpr(bounds)) }
	floats := func() chplan.Expr {
		return call(chplan.FnArrayMap, lambda(call(chplan.FnToFloat64, bare(bareParamCount)), bareParamCount), chplan.CloneExpr(counts))
	}
	return call(
		chplan.FnArrayConcat,
		call(chplan.FnArrayResize, call(chplan.FnArraySlice, call(chplan.FnArrayCumSum, floats()), &chplan.LitInt{V: 1}, n()), n()),
		call(chplan.FnArray, call(chplan.FnArraySum, floats())),
	)
}

// classicBareMergedLadder renders the merged ladder of a series' layouts
// (hqBareLayoutsAlias): the (keys, values) pair of the kept rungs' finite
// bounds and cumulative counts. A kept ladder whose top rung is not +Inf, or that
// holds fewer than bareLadderMinRungs rungs, is the NaN BucketQuantile
// answers, handed over as empty arrays; only an `le` matcher can leave one
// behind, and with matchers the pair carries, at bareHasRungsPos, whether any
// rung is kept. The kept rungs are bound once ([hqLet]) and read by every part
// of the ladder.
func classicBareMergedLadder(leMatchers []*labels.Matcher, s schema.Metrics) chplan.Expr {
	// kept is the (bounds, cumulative counts) pair of the kept rungs.
	kept := hqLet(bareParamRungs, classicBareRungsExpr(s), func(rungs chplan.Expr) chplan.Expr {
		keys := func() chplan.Expr { return tupleAt(rungs, bareKeysPos) }
		values := func() chplan.Expr { return tupleAt(rungs, bareValuesPos) }
		keep := func() chplan.Expr {
			return call(
				chplan.FnArrayMap,
				lambda(classicBareRungKeptExpr(bare(bareParamBound), bare(bareParamRung), leMatchers, s), bareParamBound, bareParamRung),
				keys(), values(),
			)
		}
		return call(
			chplan.FnTuple,
			call(chplan.FnArrayFilter, lambda(bare(bareParamKeep), bareParamBound, bareParamKeep), keys(), keep()),
			call(
				chplan.FnArrayFilter,
				lambda(bare(bareParamKeep), bareParamCount, bareParamKeep),
				call(chplan.FnArrayMap, lambda(tupleAt(bare(bareParamRung), bareRungCumPos), bareParamRung), values()),
				keep(),
			),
		)
	})
	return hqLet(bareParamLadder, kept, func(ladder chplan.Expr) chplan.Expr {
		keptBounds := func() chplan.Expr { return tupleAt(ladder, bareKeysPos) }
		valid := andExpr(
			&chplan.Binary{Op: chplan.OpGe, Left: call(chplan.FnLength, keptBounds()), Right: &chplan.LitInt{V: bareLadderMinRungs}},
			&chplan.Binary{
				Op:    chplan.OpEq,
				Left:  &chplan.Subscript{Container: keptBounds(), Key: &chplan.LitInt{V: bareLastElement}},
				Right: &chplan.LitFloat{V: math.Inf(1)},
			},
		)
		pair := func(bounds, counts chplan.Expr) chplan.Expr {
			parts := []chplan.Expr{bounds, counts}
			if len(leMatchers) > 0 {
				parts = append(parts, &chplan.Binary{Op: chplan.OpGt, Left: call(chplan.FnLength, keptBounds()), Right: &chplan.LitInt{V: 0}})
			}
			return call(chplan.FnTuple, parts...)
		}
		return call(
			chplan.FnIf, valid,
			pair(call(chplan.FnArrayPopBack, keptBounds()), tupleAt(chplan.CloneExpr(ladder), bareValuesPos)),
			pair(call(chplan.FnEmptyArrayFloat64), call(chplan.FnEmptyArrayFloat64)),
		)
	})
}

// classicBareRungsExpr folds the series' layouts into one rung per bound:
// `maxMap` over every layout's (bound, (layout time, cumulative count))
// entries. A layout whose newest row is a stale marker carries no rung:
// every rung it held ended at that marker.
func classicBareRungsExpr(s schema.Metrics) chplan.Expr {
	layouts := func() chplan.Expr {
		all := chplan.Expr(&chplan.ColumnRef{Name: hqBareLayoutsAlias})
		if s.StaleMarkerFlagsColumn() == "" {
			return all
		}
		return call(
			chplan.FnArrayFilter,
			lambda(notStaleMarkerFlags(tupleAt(bare(bareParamLayout), bareLayoutFlagsPos)), bareParamLayout),
			all,
		)
	}
	layoutBounds := func() chplan.Expr { return tupleAt(bare(bareParamLayout), bareLayoutBoundsPos) }
	keys := call(
		chplan.FnArrayMap,
		lambda(call(chplan.FnArrayConcat, layoutBounds(), call(chplan.FnArray, &chplan.LitFloat{V: math.Inf(1)})), bareParamLayout),
		layouts(),
	)
	values := call(
		chplan.FnArrayMap,
		lambda(call(
			chplan.FnArrayMap,
			lambda(call(
				chplan.FnTuple,
				tupleAt(bare(bareParamLayout), bareLayoutTimePos),
				bare(bareParamCount),
			), bareParamCount),
			classicBareLayoutCumulative(layoutBounds(), tupleAt(bare(bareParamLayout), bareLayoutCountsPos)),
		), bareParamLayout),
		layouts(),
	)
	return call(chplan.FnArrayReduce, &chplan.LitString{V: bareLadderMergeAgg}, keys, values)
}

// classicBareRungKeptExpr reports whether the merged rung at bound, whose
// (row time, cumulative count) is rung, takes part in the ladder: its row
// is newer than the series' newest stale marker, and its `le` passes the
// selector's `le` matchers.
func classicBareRungKeptExpr(bound, rung chplan.Expr, leMatchers []*labels.Matcher, s schema.Metrics) chplan.Expr {
	var kept chplan.Expr
	if s.StaleMarkerFlagsColumn() != "" {
		kept = &chplan.Binary{
			Op:    chplan.OpGt,
			Left:  tupleAt(rung, bareRungTimePos),
			Right: &chplan.ColumnRef{Name: hqBareStaleAlias},
		}
	}
	kept = andExpr(kept, leMatchersPredicate(leMatchers, classicBucketBoundLeExpr(bound)))
	if kept == nil {
		return &chplan.LitBool{V: true}
	}
	return kept
}

// classicBucketBoundLeExpr spells a bucket bound the way its `le` label
// does: "+Inf" for the overflow rung, Prometheus's fixed float format
// otherwise. It is classicBucketLeStringExpr for a bound read by value
// rather than by position.
func classicBucketBoundLeExpr(bound chplan.Expr) chplan.Expr {
	return call(
		chplan.FnIf,
		&chplan.Binary{Op: chplan.OpEq, Left: bound, Right: &chplan.LitFloat{V: math.Inf(1)}},
		&chplan.LitString{V: bucketBoundInfLabel},
		promFixedFloatBoundStringExpr(chplan.CloneExpr(bound)),
	)
}
