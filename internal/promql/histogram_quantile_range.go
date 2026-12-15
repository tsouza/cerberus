package promql

import (
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// Range-mode rewrites for `histogram_quantile(phi, X)` against the
// OTel-CH classic-histogram table.
//
// The instant-mode lowerings (`lowerHistogramQuantile` /
// `lowerHistogramQuantileAgg`) emit a single quantile row per series and
// surface `TimeUnix = now64(9)` in the wrapping Project. That is correct
// for `/api/v1/query` (instant eval = "now") but wrong for
// `/api/v1/query_range` — every step in `[start, end]` carries the same
// `now64(9)` value, so the matrix pivot collapses N anchors onto one
// "now" point.
//
// The fix mirrors the structural template established by Pool-AK's
// per-step LWR rework (PR #347) and the matrix fan-out for
// quantile_over_time / predict_linear / holt_winters (PRs #348 / #349):
// in range mode the rewrite fans each histogram sample over only the
// anchors whose per-anchor lookback window covers it (the single-pass
// `chplan.RangeBucketFanout` introduced for histograms by the
// RangeLWR-style rework, #804), aggregates BucketCounts /
// ExplicitBounds per (series, anchor), and surfaces `anchor_ts` as the
// per-row TimeUnix.
//
// The bare-selector and aggregated (`sum by(le)(rate(<bucket>[r]))`)
// shapes share the rewrite scaffold; they differ only in:
//
//   - The per-anchor lookback duration: `instantLookback` (5m) for the
//     bare-selector path, `shape.windowRange` for the aggregated path.
//   - The bucket aggregation function: `argMax(BucketCounts, TimeUnix)`
//     + `argMax(ExplicitBounds, TimeUnix)` for the bare path (LWR-like
//     "latest histogram sample per (series, anchor)"); `sumForEach`
//     for the aggregated path (sums element-wise across rows in the
//     rate window, same as instant mode).
//   - The group-by labels: full Attributes for bare; user-supplied
//     `by/without` clause plus the bucket layout for aggregated. The
//     bare path needs no layout key — argMax reads counts AND bounds
//     off the one newest row, so its ladder is consistent by
//     construction.
//
// Both variants surface the canonical 4-column Sample row contract to
// downstream consumers (matrix pivot in handler.go), keyed by the
// per-step anchor_ts.
//
// Modifiers split the same three ways every other range-vector lowering
// splits them, through the one [rangeGridShapeFor] decision:
//
//   - `offset <d>` is a relative shift against each step's eval time, so
//     it rides the fan-out: the per-anchor window becomes
//     `(anchor - offset - lookback, anchor - offset]` via
//     [chplan.RangeBucketFanout.Offset], and the emitted anchor timestamp
//     is unchanged.
//   - An absolute `@` pin fixes the window for the WHOLE query, so the
//     quantile is evaluated once by the instant-mode lowering (which
//     already resolves the pin through [anchorFromSelector]) and
//     [broadcastHistogramAtPin] fans that per-series value across the step
//     grid.
//
// Neither case may fall back to a bare instant lowering: that emits one
// row per series stamped at a single anchor, which the matrix pivot
// renders as a single point for the entire requested range.

// stalenessMinSamples is the sample floor for a staleness-lookback window:
// a bare selector resolves to at most one sample, so one is enough.
const stalenessMinSamples = 1

// rateMinSamples is the sample floor reference PromQL's rate / increase
// family imposes — two points are needed to span a delta, and an anchor
// whose window holds fewer emits NOTHING (not a zero). The leading steps of
// a range query are exactly where that bites: the first anchors see only
// the one scrape at the range start.
const rateMinSamples = 2

// histogramWindow is the per-anchor sample window a histogram fan-out
// reads: `(anchor - offset - lookback, anchor - offset]`, together with the
// number of samples that window must hold for the anchor to emit. lookback
// is the staleness horizon (instantLookback for the bare / value-fn paths,
// the inner range-vector function's `[range]` for the aggregated ones);
// offset is the selector's `offset` modifier, which shifts the window
// without moving the emitted anchor timestamp; minSamples is the collapsed
// function's "no sample emitted" floor. Keeping the three together means a
// lowering cannot pass one and forget the others — dropping offset silently
// reads the wrong window, and dropping minSamples silently emits at anchors
// reference PromQL leaves empty, rather than failing.
type histogramWindow struct {
	lookback   time.Duration
	offset     time.Duration
	minSamples int
}

// windowFor builds the staleness fan-out window for a bare selector.
func windowFor(vs *parser.VectorSelector, lookback time.Duration) histogramWindow {
	return histogramWindow{lookback: lookback, offset: vs.OriginalOffset, minSamples: stalenessMinSamples}
}

// aggWindowFor builds the fan-out window for the aggregated idiom
// `sum by(le)(<fn>(<bucket>[range]))`. The lookback is the matched
// `[range]`; the sample floor is the matched function's, so a `rate` window
// drops the leading anchors that hold a single scrape while a
// `sum_over_time` window keeps them.
func aggWindowFor(shape histogramAggShape) histogramWindow {
	return histogramWindow{
		lookback:   shape.windowRange,
		offset:     shape.selector.OriginalOffset,
		minSamples: shape.minSamples(),
	}
}

// fanoutWindowBoundsExpr renders the [rangeStart, rangeEnd] SQL
// expressions for one anchor's fan-out window `(anchor - offset -
// lookback, anchor - offset]` — the range-mode counterpart of
// windowRightBoundExpr / windowLeftBoundExpr, needed for the identical
// reason: the `rate` / `increase` window fold's boundary-extrapolation
// correction (histogramExtrapolationFactorExpr) has to read the SAME
// window edges [chplan.RangeBucketFanout] itself filters each anchor's
// rows against, or the two would silently drift apart.
func fanoutWindowBoundsExpr(anchorRef chplan.Expr, win histogramWindow) (start, end chplan.Expr) {
	end = anchorRef
	if win.offset != 0 {
		end = &chplan.Binary{
			Op:   chplan.OpSub,
			Left: anchorRef,
			Right: &chplan.FuncCall{
				Fn:   chplan.FnToIntervalNanosecond,
				Args: []chplan.Expr{&chplan.LitInt{V: win.offset.Nanoseconds()}},
			},
		}
	}
	start = &chplan.Binary{
		Op:   chplan.OpSub,
		Left: end,
		Right: &chplan.FuncCall{
			Fn:   chplan.FnToIntervalNanosecond,
			Args: []chplan.Expr{&chplan.LitInt{V: win.lookback.Nanoseconds()}},
		},
	}
	return start, end
}

// latestSampleAgg collapses a filtered histogram scan to the newest
// sample per series, and drops a series whose newest sample is a stale
// marker ([staleLatestHaving]); a caller reading a range selection drops
// the marker rows from its scan instead, so there the HAVING never fires.
// Reference PromQL resolves a bare selector to at most ONE sample per
// series, so without this collapse the quantile is
// evaluated against every stored sample and the same series is emitted
// once per row it happens to have. The range lowerings get the identical
// collapse from [chplan.RangeBucketFanout], keyed by (series, anchor)
// instead of series alone.
//
// The group key goes through [canonicalGroupKeyExpr]: this reads the raw
// table column, so it is a series-identity BINDING site, and without the
// wrap one logical series stored under two Map key orders collapses as
// two groups — each keeping only its own subset's newest sample.
func latestSampleAgg(input chplan.Node, aggs []chplan.AggFunc, s schema.Metrics) chplan.Node {
	return latestSampleAggBy(input, []chplan.Expr{histogramIdentityExpr(s)}, []string{s.AttributesColumn}, aggs, s)
}

// latestSampleAggBy is [latestSampleAgg] partitioned by keys, published
// under aliases.
func latestSampleAggBy(input chplan.Node, keys []chplan.Expr, aliases []string, aggs []chplan.AggFunc, s schema.Metrics) chplan.Node {
	return &chplan.Aggregate{
		Roles:              metricRoles(s),
		Input:              input,
		GroupBy:            keys,
		GroupByAliases:     aliases,
		AggFuncs:           aggs,
		Having:             staleLatestHaving(s),
		DropEmptyOnNoGroup: true,
	}
}

// histogramIdentityExpr is the Prometheus-visible identity for histogram
// rows. Histogram lowerings group directly over their scans, bypassing the
// selector projection that ordinarily merges ResourceAttributes into labels.
func histogramIdentityExpr(s schema.Metrics) chplan.Expr {
	return selectorAttributesSource(nil, s)
}

// classicBucketLatestAggs renders the newest-sample aggregates for a
// classic histogram row. argMax(<col>, TimeUnix) picks the value at the
// row with the highest TimeUnix in the group — the series for the instant
// path, the (series, anchor) pair for the fan-out.
func classicBucketLatestAggs(s schema.Metrics) []chplan.AggFunc {
	return []chplan.AggFunc{
		latestArgMax(s.BucketCountsColumn, s),
		latestArgMax(s.ExplicitBoundsColumn, s),
	}
}

// nativeExpHistLatestAggs is classicBucketLatestAggs for an exponential
// histogram row: the per-row Scale / ZeroCount / ±Offset / ±BucketCounts
// fields the merge and interpolation kernels read.
func nativeExpHistLatestAggs(s schema.Metrics) []chplan.AggFunc {
	aggs := []chplan.AggFunc{
		latestArgMax(s.ScaleColumn, s),
		latestArgMax(s.ZeroCountColumn, s),
		latestArgMax(s.PositiveOffsetColumn, s),
		latestArgMax(s.PositiveBucketCountsColumn, s),
		latestArgMax(s.NegativeOffsetColumn, s),
		latestArgMax(s.NegativeBucketCountsColumn, s),
	}
	// ZeroThreshold only exists when the physical schema persists the
	// OTLP zero_threshold field — the upstream OTel-CH DDL doesn't, so
	// the default schema leaves the column empty and the emitter renders
	// a constant-0 zero-bucket width.
	if s.ZeroThresholdColumn != "" {
		aggs = append(aggs, latestArgMax(s.ZeroThresholdColumn, s))
	}
	return aggs
}

// latestArgMax is `argMax(<col>, TimeUnix) AS <col>`.
func latestArgMax(col string, s schema.Metrics) chplan.AggFunc {
	return chplan.AggFunc{
		Fn: chplan.FnArgMax,
		Args: []chplan.Expr{
			&chplan.ColumnRef{Name: col},
			&chplan.ColumnRef{Name: s.TimestampColumn},
		},
		Alias: col,
	}
}

// broadcastHistogramAtPin fans a histogram lowering pinned by an absolute
// `@` across the request's step grid. inner is the INSTANT-mode tree —
// one row per series at the pinned anchor, in the canonical Sample
// contract — and reference PromQL evaluates that same pinned window at
// every step, varying only the output timestamp. A CrossJoin with a
// StepGrid over `[start, end]` supplies the timestamps and the outer
// Project restamps TimeUnix from the grid anchor, so downstream consumers
// see the identical 4-column shape the fan-out path emits.
//
// `anchor_ts` comes from the grid and `Attributes` / `Value` from inner,
// so the bare names resolve unambiguously. inner's own TimeUnix is the
// evaluation stamp every instant-mode histogram lowering emits — a plain
// `now64(9)`, never the pinned anchor — so the grid's `anchor_ts` has to
// replace it rather than merge with it, and it is simply not projected.
// Derived histogram samples drop `__name__`, so MetricName is the empty
// literal on both paths.
func broadcastHistogramAtPin(inner chplan.Node, s schema.Metrics, ctx lowerCtx) chplan.Node {
	grid := &chplan.StepGrid{Start: ctx.start.UTC(), End: ctx.end.UTC(), Step: ctx.step}
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: &chplan.CrossJoin{Left: grid, Right: inner},
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: stepGridAnchorColumn}, Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
		},
	}
}

// lowerHistogramQuantileClassicBareRange builds the range-mode plan tree
// for `histogram_quantile(phi, <bare-VectorSelector>)`.
//
// The tree mirrors lowerHistogramQuantileClassicAggRange — the lookback
// derives from instantLookback (PromQL's 5-minute staleness default),
// the bucket aggregation is `argMax` (LWR-canonical "newest histogram
// sample in window"), and there is no user `by/without` clause so the
// GroupBy is the full Attributes column.
func lowerHistogramQuantileClassicBareRange(
	vs *parser.VectorSelector,
	phi phiArg,
	s schema.Metrics,
	ctx lowerCtx,
) chplan.Node {
	scan := &chplan.Scan{Roles: metricScanRoles(s, s.HistogramTable), Table: s.HistogramTable}
	// `_bucket` suffix strip — see stripBucketSuffix in
	// histogram_quantile.go. Grafana classic-histogram dashboards
	// fire `rate(<X>_bucket[r])`; the OTel-CH histogram row carries
	// the bare `<X>` MetricName, so the strip is what makes the
	// filter find rows.
	pred, leMatchers := histogramQuantileMatcherPredicate(vs.LabelMatchers, s, nameResolutionWindow(vs, ctx))

	groupBy := []chplan.Expr{histogramIdentityExpr(s)}
	groupByAliases := []string{s.AttributesColumn}
	attrsRebuild := chplan.Expr(&chplan.ColumnRef{Name: s.AttributesColumn})
	return buildHistogramRangeTree(
		scan, pred, leMatchers, windowFor(vs, ctx.lookback()),
		groupBy, groupByAliases, attrsRebuild,
		classicBucketShaping{aggs: classicBucketLatestAggs(s)}, phi, s, ctx,
	)
}

// lowerHistogramQuantileClassicAggRange builds the range-mode plan tree
// for `histogram_quantile(phi, sum [by/without] (rate(<bucket>[r])))`.
//
// The lookback is the rate's [range] duration; the bucket aggregation
// collects every in-window row's layout and counts per anchor and merges
// them over the union of bounds, mirroring the instant-mode classic-agg
// path — see classicBucketMergeShaping and classicBucketMergeRunsExpr.
func lowerHistogramQuantileClassicAggRange(
	shape histogramAggShape,
	phi phiArg,
	s schema.Metrics,
	ctx lowerCtx,
) chplan.Node {
	vs := shape.selector
	scan := &chplan.Scan{Roles: metricScanRoles(s, s.HistogramTable), Table: s.HistogramTable}
	// `_bucket` suffix strip — see stripBucketSuffix in
	// histogram_quantile.go.
	pred, leMatchers := histogramQuantileMatcherPredicate(vs.LabelMatchers, s, nameResolutionWindow(vs, ctx))
	// A range selection: both window strategies read this predicate.
	pred = withHistogramRangeStaleDrop(pred, s)

	// Stage 1: reduce each (series, anchor) window to one row carrying that
	// series' window-folded bucket ladder, applying the range-vector
	// function's reduction and its per-series sample floor. Keying the stage
	// on series identity rather than the user's `by/without` labels is what
	// gives that floor something to count within: under `sum by(le)` the user
	// grouping is EMPTY, so the floor would otherwise ask whether the whole
	// anchor held two scrapes instead of whether this series did.
	//
	// WHICH physical shape performs that reduction — the bounded sample-side
	// fan-out wearing the array-expression ladder fold, or the ClickHouse-
	// native ladder aggregate — is the boot-wired ctx.lowerers.ClassicHistogram
	// strategy's decision, taken once from the resolved feature set. There is
	// no feature-flag or server-version read here; both impls publish the same
	// `(anchor_ts, Attributes, BucketCounts, ExplicitBounds)` contract.
	anchorRef := &chplan.ColumnRef{Name: stepGridAnchorColumn}
	perSeries := ctx.lowerers.ClassicHistogram.LowerClassicHistogramWindow(classicHistogramWindowInput{
		scan:       scan,
		pred:       pred,
		leMatchers: leMatchers,
		shape:      shape,
		win:        aggWindowFor(shape),
		s:          s,
		ctx:        ctx,
	})

	// Stage 2: the user's aggregation across those per-series rows,
	// within each anchor.
	userGroupBy, userAliases, attrsRebuild := histogramAggGroupBy(
		shape.agg, &chplan.ColumnRef{Name: s.AttributesColumn}, s,
	)
	shaping := ctx.lowerers.ClassicBucketMerge.LowerClassicBucketMerge(shape.classicFold, shape.classicFoldIsSum, s)
	collapse := &chplan.Aggregate{
		Roles:              metricRoles(s),
		Input:              perSeries,
		GroupBy:            append([]chplan.Expr{anchorRef}, userGroupBy...),
		GroupByAliases:     append([]string{stepGridAnchorColumn}, userAliases...),
		AggFuncs:           shaping.aggs,
		DropEmptyOnNoGroup: true,
	}
	rebuilt, cumulative := shaping.reshape(collapse, []chplan.Projection{
		{Expr: anchorRef, Alias: stepGridAnchorColumn},
		{Expr: attrsRebuild, Alias: s.AttributesColumn},
	}, s)
	return histogramRangeQuantileTree(rebuilt, cumulative, phi, s, ctx)
}

// buildHistogramRangeTree assembles the shared range-mode plan tree
// for the classic-histogram quantile rewrites. The bare-selector and
// aggregated paths pass distinct (lookback, groupBy, shaping) values;
// the resulting tree shape is otherwise identical.
//
// Plan shape (in chsql output order):
//
//	Project [MetricName='', Attributes, anchor_ts AS TimeUnix, Value]
//	  HistogramQuantile phi groupBy=[anchor_ts, Attributes]
//	    <shaping reshape: one Project for the newest-row path, two for
//	     the layout merge — see classicBucketShaping.reshape>
//	      RangeBucketFanout groupBy=[<user-labels>] funcs=<shaping.aggs>
//	        Filter(Scan, <matchers>)
//
// The RangeBucketFanout node replaces the O(rows × N) StepGrid CROSS
// JOIN + per-anchor lookback Filter + per-(series, anchor) Aggregate
// that earlier revisions emitted with the single-pass bounded
// sample-side fan-out RangeLWR (#804) introduced — see
// chplan.RangeBucketFanout for the semantics.
func buildHistogramRangeTree(
	scan *chplan.Scan,
	pred chplan.Expr,
	leMatchers []*labels.Matcher,
	win histogramWindow,
	userGroupBy []chplan.Expr,
	userAliases []string,
	attrsRebuild chplan.Expr,
	shaping classicBucketShaping,
	phi phiArg,
	s schema.Metrics,
	ctx lowerCtx,
) chplan.Node {
	anchorRef := &chplan.ColumnRef{Name: stepGridAnchorColumn}

	agg := buildLatestHistogramBucketFanout(scan, pred, leMatchers, win, userGroupBy, userAliases, shaping.aggs, s, ctx)

	// Reshape the aggregate output into the histogram-row contract
	// HistogramQuantile consumes (Attributes + BucketCounts + ExplicitBounds)
	// while preserving anchor_ts as a passthrough column so the
	// downstream HistogramQuantile GroupBy can pick it up.
	rebuilt, cumulative := shaping.reshape(agg, []chplan.Projection{
		{Expr: anchorRef, Alias: stepGridAnchorColumn},
		{Expr: attrsRebuild, Alias: s.AttributesColumn},
	}, s)
	return histogramRangeQuantileTree(rebuilt, cumulative, phi, s, ctx)
}

// histogramRangeQuantileTree caps a range-mode classic-histogram collapse
// with the quantile interpolation and the Sample-row contract.
//
// `rebuilt` must already surface the histogram-row contract per (anchor,
// series): anchor_ts + Attributes + BucketCounts + ExplicitBounds.
// HistogramQuantile emits one row per (anchor, series) — the emitter's
// SELECT projects each GroupBy entry then the per-row
// quantile-interpolation expression as `Value` — and the outer Project
// re-aliases anchor_ts → TimeUnix so the canonical Sample contract holds
// for the matrix pivot.
//
// The bare and aggregated paths share this tail but not the collapse
// beneath it: the bare path picks one newest row per (series, anchor),
// while the aggregated path reduces each series' window and only then
// folds across series.
func histogramRangeQuantileTree(
	rebuilt chplan.Node,
	cumulative bool,
	phi phiArg,
	s schema.Metrics,
	ctx lowerCtx,
) chplan.Node {
	anchorRef := &chplan.ColumnRef{Name: stepGridAnchorColumn}
	hq := &chplan.HistogramQuantile{
		Input:                  rebuilt,
		Phi:                    phi.lit,
		PhiExpr:                phi.expr,
		Fraction:               phi.fraction,
		BucketCountsColumn:     s.BucketCountsColumn,
		ExplicitBoundsColumn:   s.ExplicitBoundsColumn,
		BucketCountsCumulative: cumulative,
		GroupBy: []chplan.Expr{
			anchorRef,
			&chplan.ColumnRef{Name: s.AttributesColumn},
		},
		GroupByAliases:   []string{stepGridAnchorColumn, s.AttributesColumn},
		MetricNameColumn: s.MetricNameColumn,
		AttributesColumn: s.AttributesColumn,
		TimestampColumn:  s.TimestampColumn,
	}
	hq = ctx.lowerers.QuantileRankWalk.LowerQuantileRankWalk(hq)

	return &chplan.Project{
		Roles: metricRoles(s),
		Input: hq,
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: anchorRef, Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
		},
	}
}

// lowerHistogramQuantileNativeBareRange builds the range-mode plan tree
// for `histogram_quantile(phi, <bare-exp-hist-VectorSelector>)`.
//
// The shape mirrors lowerHistogramQuantileClassicBareRange exactly,
// substituting the per-row exp-histogram fields (Scale / ZeroCount /
// ZeroThreshold / PositiveOffset / PositiveBucketCounts /
// NegativeOffset / NegativeBucketCounts) for the classic-side
// BucketCounts + ExplicitBounds pair. The per-anchor LWR projects the
// newest exp-histogram row per (series, anchor) via argMax(<col>, TimeUnix)
// before HistogramQuantileNative walks the merged distribution.
//
// Plan shape (in chsql output order):
//
//	Project [MetricName='', Attributes, anchor_ts AS TimeUnix, Value]
//	  HistogramQuantileNative phi groupBy=[anchor_ts, Attributes]
//	    Project [anchor_ts, Attributes, Scale, ZeroCount, ZeroThreshold,
//	             PositiveOffset, PositiveBucketCounts,
//	             NegativeOffset, NegativeBucketCounts]
//	      RangeBucketFanout groupBy=[Attributes] funcs=[
//	          argMax(Scale, TimeUnix), argMax(ZeroCount, TimeUnix),
//	          argMax(ZeroThreshold, TimeUnix),
//	          argMax(PositiveOffset, TimeUnix),
//	          argMax(PositiveBucketCounts, TimeUnix),
//	          argMax(NegativeOffset, TimeUnix),
//	          argMax(NegativeBucketCounts, TimeUnix)]
//	        Filter(Scan, <matchers>)
func lowerHistogramQuantileNativeBareRange(
	vs *parser.VectorSelector,
	phi phiArg,
	s schema.Metrics,
	ctx lowerCtx,
) chplan.Node {
	scan := &chplan.Scan{Roles: metricScanRoles(s, s.ExpHistogramTable), Table: s.ExpHistogramTable}
	pred := buildPredicate(vs.LabelMatchers, s)

	groupBy := []chplan.Expr{histogramIdentityExpr(s)}
	groupByAliases := []string{s.AttributesColumn}
	attrsRebuild := chplan.Expr(&chplan.ColumnRef{Name: s.AttributesColumn})

	return buildHistogramNativeRangeTree(
		scan, pred, windowFor(vs, ctx.lookback()),
		groupBy, groupByAliases, attrsRebuild,
		nativeExpHistValuedLatestAggs(s), phi, s, ctx,
	)
}

// lowerHistogramQuantileNativeAggRange builds the range-mode plan tree
// for `histogram_quantile(phi, sum [by/without] (rate(<sel>_exp_hist[r])))`.
//
// The lookback is the rate's [range] duration. Like the instant native
// sibling this runs the two reductions in reference Prometheus's order:
// the fan-out keys on SERIES identity and collects that series'
// in-window exp-histogram fields into groupArrays, the reshape Project
// folds them across TIME into one distribution per (anchor, series), and
// only then does the across-series Aggregate merge those distributions
// on the user's `by`/`without` labels via the same
// expHistogramMergeOffsetExpr / expHistogramMergeBucketsExpr helpers the
// instant path uses. Keying the fan-out on the user's labels instead
// would put its MinSamples floor on the wrong axis — under `sum by(le)`
// there are no labels left, so two samples from two different series
// would satisfy a floor meant to require two samples from one (#1629).
//
// Plan shape (in chsql output order):
//
//	Project [MetricName='', Attributes, anchor_ts AS TimeUnix, Value]
//	  HistogramQuantileNative phi groupBy=[anchor_ts, Attributes]
//	    Project [anchor_ts, <attrs-rebuilt>, merged Scale / ZeroCount /
//	             ZeroThreshold / {Pos,Neg}{Offset,BucketCounts}]
//	      Aggregate groupBy=[anchor_ts, <user-labels>] funcs=<merge aggs>
//	        Project [anchor_ts, Attributes, window-folded Scale / ZeroCount /
//	                 {Pos,Neg}{Offset,BucketCounts}]
//	          RangeBucketFanout groupBy=[Attributes] funcs=<window aggs>
//	            Filter(Scan, <matchers>)
func lowerHistogramQuantileNativeAggRange(
	shape histogramAggShape,
	phi phiArg,
	s schema.Metrics,
	ctx lowerCtx,
) chplan.Node {
	vs := shape.selector
	scan := &chplan.Scan{Roles: metricScanRoles(s, s.ExpHistogramTable), Table: s.ExpHistogramTable}
	pred := buildPredicate(vs.LabelMatchers, s)

	// Two stages, like the instant native sibling — see
	// histogram_quantile_native_window.go. The fan-out underneath keys on
	// SERIES identity so its MinSamples floor lands per series; the
	// across-series aggregation this returns keys on the user's
	// `by/without` labels, binding them from the per-series stage's
	// already-canonical Attributes column.
	groupBy, groupByAliases, attrsRebuild := histogramAggGroupBy(
		shape.agg, &chplan.ColumnRef{Name: s.AttributesColumn}, s,
	)
	return buildHistogramNativeRangeTreeMerge(
		scan, pred, aggWindowFor(shape), shape,
		groupBy, groupByAliases, attrsRebuild,
		phi, s, ctx,
	)
}

// buildHistogramNativeRangeTree assembles the bare-selector range-mode
// plan tree for the native-histogram quantile rewrite. The Aggregate
// surfaces the per-row exp-histogram fields directly under their
// schema-canonical names so the wrapping reshape Project can pass them
// through unchanged into HistogramQuantileNative.
func buildHistogramNativeRangeTree(
	scan *chplan.Scan,
	pred chplan.Expr,
	win histogramWindow,
	userGroupBy []chplan.Expr,
	userAliases []string,
	attrsRebuild chplan.Expr,
	expHistAggs []chplan.AggFunc,
	phi phiArg,
	s schema.Metrics,
	ctx lowerCtx,
) chplan.Node {
	anchorRef := &chplan.ColumnRef{Name: stepGridAnchorColumn}

	agg := buildLatestHistogramBucketFanout(scan, pred, nil, win, userGroupBy, userAliases, expHistAggs, s, ctx)

	// Pass-through reshape: anchor_ts + attrs + per-row exp-histogram
	// fields (already aliased to their schema-canonical names by the
	// fanout).
	rebuiltProjs := []chplan.Projection{
		{Expr: anchorRef, Alias: stepGridAnchorColumn},
		{Expr: attrsRebuild, Alias: s.AttributesColumn},
		{Expr: &chplan.ColumnRef{Name: s.ScaleColumn}, Alias: s.ScaleColumn},
		{Expr: &chplan.ColumnRef{Name: s.ZeroCountColumn}, Alias: s.ZeroCountColumn},
	}
	if s.ZeroThresholdColumn != "" {
		rebuiltProjs = append(rebuiltProjs, chplan.Projection{Expr: &chplan.ColumnRef{Name: s.ZeroThresholdColumn}, Alias: s.ZeroThresholdColumn})
	}
	rebuiltProjs = append(rebuiltProjs, []chplan.Projection{
		{Expr: &chplan.ColumnRef{Name: s.PositiveOffsetColumn}, Alias: s.PositiveOffsetColumn},
		{Expr: &chplan.ColumnRef{Name: s.PositiveBucketCountsColumn}, Alias: s.PositiveBucketCountsColumn},
		{Expr: &chplan.ColumnRef{Name: s.NegativeOffsetColumn}, Alias: s.NegativeOffsetColumn},
		{Expr: &chplan.ColumnRef{Name: s.NegativeBucketCountsColumn}, Alias: s.NegativeBucketCountsColumn},
		{Expr: &chplan.ColumnRef{Name: s.CountColumn}, Alias: s.CountColumn},
		{Expr: &chplan.ColumnRef{Name: s.SumColumn}, Alias: s.SumColumn},
	}...)
	rebuilt := &chplan.Project{
		Roles:       metricScanRoles(s, s.ExpHistogramTable),
		Input:       agg,
		Projections: rebuiltProjs,
	}

	hq := &chplan.HistogramQuantileNative{
		Input:                      rebuilt,
		Phi:                        phi.lit,
		PhiExpr:                    phi.expr,
		ScaleColumn:                s.ScaleColumn,
		ZeroCountColumn:            s.ZeroCountColumn,
		ZeroThresholdColumn:        s.ZeroThresholdColumn,
		PositiveOffsetColumn:       s.PositiveOffsetColumn,
		PositiveBucketCountsColumn: s.PositiveBucketCountsColumn,
		NegativeOffsetColumn:       s.NegativeOffsetColumn,
		NegativeBucketCountsColumn: s.NegativeBucketCountsColumn,
		CountColumn:                s.CountColumn,
		SumColumn:                  s.SumColumn,
		GroupBy: []chplan.Expr{
			anchorRef,
			&chplan.ColumnRef{Name: s.AttributesColumn},
		},
		GroupByAliases:   []string{stepGridAnchorColumn, s.AttributesColumn},
		MetricNameColumn: s.MetricNameColumn,
		AttributesColumn: s.AttributesColumn,
		TimestampColumn:  s.TimestampColumn,
	}

	return &chplan.Project{
		Roles: metricRoles(s),
		Input: hq,
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: anchorRef, Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
		},
	}
}

// buildHistogramNativeRangeTreeMerge assembles the aggregated-idiom
// range-mode plan tree for the native-histogram quantile rewrite, as
// the same two reductions the instant sibling applies — per series
// across TIME, then across SERIES — with the anchor column threaded
// through both.
//
// Stage 1 is the fan-out, keyed on SERIES identity rather than on the
// user's `by/without` labels. That placement is what makes its
// MinSamples floor mean what reference PromQL means by it: keyed on the
// user's labels, `sum by(le)` left histogramAggGroupBy with no key at
// all, so `HAVING uniqExact(TimeUnix) >= 2` asked whether the whole
// anchor held two scrapes and two samples from two different series
// satisfied a floor meant to require two samples from one (#1629). The
// per-series reshape above it then folds each series' in-window rows
// into one distribution.
//
// Stage 2 is an ordinary Aggregate keyed by (anchor, <user keys>). The
// fan-out's output schema is byte-identical to the Aggregate it
// replaced, so stacking the two reductions needs no new node — the
// second one consumes the first exactly as the instant path's
// across-series Aggregate consumes expHistogramWindowStage.
func buildHistogramNativeRangeTreeMerge(
	scan *chplan.Scan,
	pred chplan.Expr,
	win histogramWindow,
	shape histogramAggShape,
	userGroupBy []chplan.Expr,
	userAliases []string,
	attrsRebuild chplan.Expr,
	phi phiArg,
	s schema.Metrics,
	ctx lowerCtx,
) chplan.Node {
	anchorRef := &chplan.ColumnRef{Name: stepGridAnchorColumn}
	rangeStart, rangeEnd := fanoutWindowBoundsExpr(anchorRef, win)
	resets := expHistogramResetMaskFor(shape.windowFn)

	// Stage 1: per-(anchor, series) window reduction. The fan-out owns
	// the sample floor natively through RangeBucketFanout.MinSamples,
	// which emits it as a HAVING — so the per-series reshape here does
	// not repeat minSamplesFilter's wrapping Filter.
	winIn := histogramWindowInputs{
		rangeStart:  rangeStart,
		rangeEnd:    rangeEnd,
		countValues: expHistogramWindowCountValuesExpr(),
		temporality: expHistogramWindowTemporalityExpr(s, shape.windowFn),
		resets:      resets,
	}
	winIn = winIn.withLowerers(ctx.lowerers)
	fold := histogramWindowFold(shape.windowFn, winIn)
	perSeries := expHistogramWindowReshape(
		guardExpHistogramWindowReduction(buildRangeHistogramBucketFanout(
			scan, pred, nil, win,
			[]chplan.Expr{histogramIdentityExpr(s)},
			[]string{s.AttributesColumn},
			expHistogramValuedWindowAggs(s, shape.windowFn), s, ctx,
		), ctx),
		expHistogramValuedWindowAggs(s, shape.windowFn),
		[]string{stepGridAnchorColumn, s.AttributesColumn},
		resets,
		// countValues: the range-mode fanout collects the SAME
		// hqWindowCountArrayAlias groupArray expHistogramWindowAggs adds
		// for the instant path — see expHistogramWindowCountValuesExpr.
		fold,
		shape.windowFn,
		winIn,
		expHistogramValuedWindowScalars(fold, s),
		s,
	)

	// Stage 2: the user's aggregation across those per-series rows,
	// within each anchor.
	agg := &chplan.Aggregate{
		Roles:              metricRoles(s),
		Input:              perSeries,
		GroupBy:            append([]chplan.Expr{anchorRef}, userGroupBy...),
		GroupByAliases:     append([]string{stepGridAnchorColumn}, userAliases...),
		AggFuncs:           hqQuantileRankScalarMergeAggs(s),
		DropEmptyOnNoGroup: true,
	}

	// Reshape: fold per-row arrays into a single merged distribution.
	// Mirrors the inner Project in lowerHistogramQuantileNativeAgg.
	// Routed through expHistogramMergeSortStage first — see its doc.
	rebuilt := &chplan.Project{
		Roles: metricScanRoles(s, s.ExpHistogramTable),
		Input: expHistogramMergeSortStage(agg, ctx.resourceBounds.HistogramMergeMaxCostUnits),
		Projections: append(
			[]chplan.Projection{
				{Expr: anchorRef, Alias: stepGridAnchorColumn},
				{Expr: attrsRebuild, Alias: s.AttributesColumn},
			},
			hqQuantileRankScalarMergeProjections(s)...,
		),
	}

	hq := &chplan.HistogramQuantileNative{
		Input:                      rebuilt,
		Phi:                        phi.lit,
		PhiExpr:                    phi.expr,
		ScaleColumn:                s.ScaleColumn,
		ZeroCountColumn:            s.ZeroCountColumn,
		ZeroThresholdColumn:        s.ZeroThresholdColumn,
		PositiveOffsetColumn:       s.PositiveOffsetColumn,
		PositiveBucketCountsColumn: s.PositiveBucketCountsColumn,
		NegativeOffsetColumn:       s.NegativeOffsetColumn,
		NegativeBucketCountsColumn: s.NegativeBucketCountsColumn,
		CountColumn:                s.CountColumn,
		SumColumn:                  s.SumColumn,
		GroupBy: []chplan.Expr{
			anchorRef,
			&chplan.ColumnRef{Name: s.AttributesColumn},
		},
		GroupByAliases:   []string{stepGridAnchorColumn, s.AttributesColumn},
		MetricNameColumn: s.MetricNameColumn,
		AttributesColumn: s.AttributesColumn,
		TimestampColumn:  s.TimestampColumn,
	}

	return &chplan.Project{
		Roles: metricRoles(s),
		Input: hq,
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: anchorRef, Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
		},
	}
}

// buildHistogramBucketFanout renders the single-pass bounded
// sample-side fan-out shared by every histogram-range lowering (classic
// + native, bare + agg, plus the native value-function path): a
// scan-side metric-bounded Filter feeding a chplan.RangeBucketFanout
// that fans each sample over only the ≤ lookback/step + 1 anchors whose
// half-open staleness window covers it, then collapses each (series,
// anchor) bucket with the variant-specific aggregate funcs.
//
// This supersedes the StepGrid CROSS JOIN + per-anchor lookback Filter +
// per-(series, anchor) Aggregate that earlier revisions emitted — the
// same O(rows × N) compute fan-out RangeLWR (#804) killed for bare
// selectors. The output schema is byte-identical to the Aggregate node
// it replaces: `(anchor_ts, <userAliases...>, <aggFuncs[i].Alias...>)`,
// so the wrapping reshape Project + HistogramQuantile{,Native} consume
// it unchanged.
//
// The anchor key is implicit — it is prepended by the fanout node under
// stepGridAnchorColumn — so callers pass ONLY the user group keys in
// userGroupBy / userAliases (the full Attributes column for the bare
// paths, the `by/without` projection for the aggregated paths).
func buildHistogramBucketFanout(
	scan *chplan.Scan,
	pred chplan.Expr,
	leMatchers []*labels.Matcher,
	win histogramWindow,
	userGroupBy []chplan.Expr,
	userAliases []string,
	aggFuncs []chplan.AggFunc,
	s schema.Metrics,
	ctx lowerCtx,
) chplan.Node {
	return histogramBucketFanoutOver(histogramBucketFanoutRows(scan, pred, leMatchers, s), win, userGroupBy, userAliases, aggFuncs, s, ctx)
}

// histogramBucketFanoutRows is the row set [buildHistogramBucketFanout] fans
// out: scan under pred, with the `le` restriction applied.
func histogramBucketFanoutRows(scan *chplan.Scan, pred chplan.Expr, leMatchers []*labels.Matcher, s schema.Metrics) chplan.Node {
	// Scan-side metric-bounded Filter: apply label matchers so the
	// fan-out reads a metric-bounded row set; this is the
	// PREWHERE-eligible shape the chsql emitter keeps fast.
	var rawSide chplan.Node = scan
	if pred != nil {
		rawSide = &chplan.Filter{Input: scan, Predicate: pred}
	}
	// `le` matcher restriction (#1478) — narrows BucketCounts /
	// ExplicitBounds to the retained rungs before the fan-out ever reads
	// them, so RangeBucketFanout's own aggregation (argMax / sumForEach)
	// operates on the restricted per-bucket shape like any other classic
	// histogram row. No-op (returns rawSide unchanged) when leMatchers is
	// empty — every non-classic-histogram caller passes nil.
	return classicBucketLeRestriction(rawSide, leMatchers, s)
}

// histogramBucketFanoutOver is the fan-out of [buildHistogramBucketFanout]
// over a row set the caller has already filtered and shaped.
func histogramBucketFanoutOver(
	rawSide chplan.Node,
	win histogramWindow,
	userGroupBy []chplan.Expr,
	userAliases []string,
	aggFuncs []chplan.AggFunc,
	s schema.Metrics,
	ctx lowerCtx,
) chplan.Node {
	fanoutGroupBy := canonicalGroupKeyExprs(userGroupBy, s)
	rawSide = closeRangeBucketFanoutInput(rawSide, s.TimestampColumn, fanoutGroupBy, aggFuncs)

	return &chplan.RangeBucketFanout{
		Input:    rawSide,
		Start:    ctx.start.UTC(),
		End:      ctx.end.UTC(),
		Step:     ctx.step,
		Lookback: win.lookback,
		Offset:   win.offset,
		// The fan-out keys read the raw table column, so this is a
		// series-identity binding site — see [canonicalGroupKeyExpr].
		// Canonicalising here rather than at each caller keeps the one
		// path that reaches this node from splitting into a canonical
		// and a non-canonical variant.
		GroupBy:        fanoutGroupBy,
		GroupByAliases: userAliases,
		AggFuncs:       aggFuncs,
		MinSamples:     win.minSamples,
		AnchorAlias:    stepGridAnchorColumn,
		TimestampCol:   s.TimestampColumn,
	}
}

// buildRangeHistogramBucketFanout is [buildHistogramBucketFanout] for a
// range selection: stale-marker rows never reach the window (see
// stale_marker.go).
func buildRangeHistogramBucketFanout(
	scan *chplan.Scan,
	pred chplan.Expr,
	leMatchers []*labels.Matcher,
	win histogramWindow,
	userGroupBy []chplan.Expr,
	userAliases []string,
	aggFuncs []chplan.AggFunc,
	s schema.Metrics,
	ctx lowerCtx,
) chplan.Node {
	return buildHistogramBucketFanout(scan, withHistogramRangeStaleDrop(pred, s), leMatchers, win, userGroupBy, userAliases, aggFuncs, s, ctx)
}

// buildLatestHistogramBucketFanout is [buildHistogramBucketFanout] for an
// instant selection: aggFuncs pick each (series, anchor)'s newest row, and
// a (series, anchor) whose newest row is a stale marker produces no row
// (see stale_marker.go).
func buildLatestHistogramBucketFanout(
	scan *chplan.Scan,
	pred chplan.Expr,
	leMatchers []*labels.Matcher,
	win histogramWindow,
	userGroupBy []chplan.Expr,
	userAliases []string,
	aggFuncs []chplan.AggFunc,
	s schema.Metrics,
	ctx lowerCtx,
) chplan.Node {
	return dropStaleLatestHistograms(
		buildHistogramBucketFanout(scan, pred, leMatchers, win, userGroupBy, userAliases, withStaleLatestAgg(aggFuncs, s), s, ctx),
		s,
	)
}

// closeRangeBucketFanoutInput makes the fan-out's physical input contract
// explicit. Its emitter reads input-only columns by semantic role, so an open
// Scan schema is not sufficient even when the storage names happen to match.
// The matcher Filter remains below this projection and can still read every
// storage column it needs.
func closeRangeBucketFanoutInput(input chplan.Node, timestamp string, groupBy []chplan.Expr, aggFuncs []chplan.AggFunc) chplan.Node {
	names := make([]string, 0, 1+len(groupBy)+len(aggFuncs))
	seen := make(map[string]struct{})
	add := func(name string) {
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	collect := func(expr chplan.Expr) {
		chplan.InspectExpr(expr, func(part chplan.Expr) bool {
			if column, ok := part.(*chplan.ColumnRef); ok {
				add(column.Name)
			}
			return true
		})
	}
	add(timestamp)
	for _, expr := range groupBy {
		collect(expr)
	}
	for _, agg := range aggFuncs {
		for _, expr := range agg.Params {
			collect(expr)
		}
		for _, expr := range agg.Args {
			collect(expr)
		}
	}

	inputSchema := input.RowType()
	roles := make([]chplan.Column, len(names))
	projections := make([]chplan.Projection, len(names))
	for i, name := range names {
		roles[i] = chplan.Column{Name: name}
		if column, ok := inputSchema.ByName(name); ok {
			roles[i] = column
		}
		expr := chplan.Expr(&chplan.ColumnRef{Name: name})
		if roles[i].Role == chplan.RoleAttributes {
			expr = chplan.CanonicalAttributesExpr(expr)
		}
		projections[i] = chplan.Projection{Expr: expr, Alias: name}
	}
	return &chplan.Project{Input: input, Projections: projections, Roles: roles}
}
