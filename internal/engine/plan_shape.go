package engine

import (
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
)

// planShapeFacts is everything the per-query settings rules read off a plan,
// gathered by ONE traversal (inspectPlanShape). Each rule is then a lookup on
// this record rather than its own full-tree walk: before this existed the
// dispatch seam ran eleven independent walks per query — one per predicate,
// most of them chplan.WalkDeep with a closure each — over the same nodes, and
// the walk cost showed up directly in the per-request allocation count
// (internal/api/prom's TestAllocs_HandleQuery_Small).
//
// Two traversal depths are recorded, because the predicates that were merged
// did not all agree on one:
//
//   - the DEEP facts follow both Node.Children and the plan subtrees embedded
//     in Expr slots (chplan.WalkDeep's reach). Every fact that gates a
//     ClickHouse setting or a memory bound is deep, because a node a walk
//     fails to see is a bound that never fires.
//   - the SPINE facts (the spine* fields) follow Node.Children only
//     (chplan.Walk's reach). They feed the aggregation-in-order and
//     condition-cache eligibility checks, which reason about the row-flow
//     spine: an Aggregate inside a scalar subquery is not "the" aggregate the
//     sort key is matched against.
type planShapeFacts struct {
	// plan is the inspected plan, kept for planShapeID (the log_comment
	// shape id), which renders the tree rather than reading a fact.
	plan chplan.Node

	// planLanguage is the query language the plan was lowered from (Lang.Name),
	// set by the dispatch seam: the plan itself does not record it. See
	// applyHistogramAdaptiveAggregatorOff.
	planLanguage string

	// hasJoin is chplan.HasJoin's answer: any node chplan.IsJoinNode
	// classifies as join-bearing.
	hasJoin bool
	// distinctSpillHarmful: a spill harms the statement's DISTINCT. No plan
	// carries such a shape, so the inspection never sets it; a statement a
	// handler builds reports it through StatementShape (statementFacts). See
	// applyDistinctSpillSettings.
	distinctSpillHarmful bool
	// hasCompare: a chplan.MetricsCompare node — TraceQL compare().
	hasCompare bool
	// nativeHistogramAnalyzerHazard: a node chplan.NativeHistogramAnalyzerHazard
	// reports — see applyNativeHistogramAnalyzerFix for the two shapes and
	// why both.
	nativeHistogramAnalyzerHazard bool
	// sortedSlabOverTime: a RangeWindow with SortedSlabOverTime set.
	sortedSlabOverTime bool
	// expHistogramWindowGrouping: BOTH an exponential-histogram node AND a
	// RangeBucketFanout — see applyExpHistogramTwoLevelBound for why neither
	// conjunct alone is the predicate.
	expHistogramWindowGrouping bool
	// classicBucketLayout: the per-series aggregate of the classic-bucket
	// stale-marker layout (classicBucketLayoutAggregate) somewhere in the
	// plan — see applyClassicBucketLayoutTwoLevelBound.
	classicBucketLayout bool
	// sampleWindow: a node that reduces every series' samples over a window
	// (sampleWindowNode) somewhere in the plan.
	sampleWindow bool
	// stagingWindow: a sample window other than a selector's latest-sample
	// grid. That grid keys on the metric name, which its lowering reads as a
	// LowCardinality whatever the stored column's type is (internal/promql's
	// closedStaleResampleInput), and the adaptive aggregator takes no such key.
	stagingWindow bool
	// histogramWindow: an exponential-histogram counter window
	// (histogramSampleWindowNode), whose rows carry whole bucket arrays.
	histogramWindow bool
	// foreignSampleReduction: a node that reduces samples (an Aggregate, a
	// reducing RangeBucketFanout) with no sample window at or beneath it — a
	// cross-series merge over raw rows, an instant histogram selector's
	// lookback, an instant classic bucket-array window. A ClickHouse
	// setting applies to every subquery of the statement, so
	// applyHistogramAdaptiveAggregatorOff stamps only a plan where this is
	// false.
	foreignSampleReduction bool
	// wideWindowReduction: above a sample window evaluated at several steps, a
	// reduction that keeps a group per step of each series or of each group
	// another reduction reads again: a vector match that groups its operands
	// (groupsOperands), or an aggregate over an aggregate. Its groups can
	// outnumber the window's series many times over, which decides how
	// applyHistogramAdaptiveAggregatorOff stamps the plan.
	wideWindowReduction bool
	// tsGridNative: a node from the experimental timeSeries*ToGrid family —
	// see planHasTSGridNative for the member list.
	tsGridNative bool
	// vectorJoin: a vector-vector join (chplan.VectorJoin,
	// HistogramFloatVectorJoin, HistogramVectorJoin or MixedVectorJoin) —
	// see applyVectorJoinAnalyzerRewritesOff.
	vectorJoin bool
	// hasStructuralJoin: a chplan.StructuralJoin, whose recursive closure is
	// keyed on TraceId by construction (eligibleForTraceIDBitmapFilter).
	hasStructuralJoin bool
	// traceIDPredicate: an equality / membership predicate on the bare
	// trace-id column named at inspection time — the other half of
	// eligibleForTraceIDBitmapFilter.
	traceIDPredicate bool
	// filterAboveRowScope: a Filter over a Project marked
	// chplan.Project.OneScopeRows that reads a value computed above the scan's
	// scope, which filterReadsAboveRowScope says.
	filterAboveRowScope bool
	// hasNowExpr: a literal now()/now64() FuncCall anywhere in any Expr tree
	// (the result-cache rule's second, independent leg).
	hasNowExpr bool
	// timeShifted: a Scan anywhere reads its rows at shifted instants
	// (chplan.Scan.TimeShiftMillis), so no literal in the plan names the
	// window it reads.
	timeShifted bool
	// classicHistogramQuantile: the plan carries a classic-histogram
	// quantile (chplan.HistogramQuantile, alone or inside a
	// chplan.HistogramQuantiles) anywhere, embedded plans included. It
	// decides whether a ClickHouse memory-limit abort of the statement is
	// reported as the quantile's (wrapClassicHistogramMemoryLimit).
	classicHistogramQuantile bool
	// nativeKernel: a classic-histogram quantile answered by a native kernel
	// (chplan.HistogramQuantile.NativeKernel) — see applyNativeKernelBounds.
	nativeKernel bool

	// lazyLimits counts Limit(OrderBy(...)) nodes with a positive Count;
	// lazyLimit is the Count of the last one seen. EligibleForLazyMaterialization
	// requires exactly one.
	lazyLimits int
	lazyLimit  int64

	// Result-cache window facts, over every chplan.GridCarrier:
	//   - rangeCarriers counts the carriers with Step > 0;
	//   - zeroDataEnd is set when any carrier's DataWindowEnd is the zero
	//     time (the "resolve at emit time" sentinel, i.e. a live edge);
	//   - latestDataEnd is the max DataWindowEnd across all carriers;
	//   - zeroRangeGrid is set when a range-mode carrier's Start or End is
	//     the zero time.
	rangeCarriers int
	zeroDataEnd   bool
	latestDataEnd time.Time
	zeroRangeGrid bool

	// expHistogramNode / windowedFanout are the two conjuncts
	// expHistogramWindowGrouping is derived from once the walk completes.
	expHistogramNode bool
	windowedFanout   bool

	// Spine facts (chplan.Walk reach only): the sole Aggregate and its
	// count, the sole physical Scan table and its count (spineScanUnion is
	// set by a union or table-less Scan, which has no single sort key), and
	// whether a Filter / Scan sits on the spine at all.
	spineAggregate  *chplan.Aggregate
	spineAggregates int
	spineScanTable  string
	spineScans      int
	spineScanUnion  bool
	spineHasFilter  bool
	spineHasScan    bool
}

// inspectPlanShape gathers planShapeFacts for plan in one traversal.
// traceIDColumn is the schema's trace-id column name, read at inspection time
// so the trace-id predicate fact is a bool rather than a set of column names
// (an empty name matches nothing, exactly as eligibleForTraceIDBitmapFilter
// always required).
//
// perf-sentinel: memory-bounding — this is the single plan walk every
// memory-bounding predicate reads (compare(), the sorted slab, the
// exp-histogram window, the join spill's chplan.HasJoin). A shape it fails to
// see is a bound that never fires.
func inspectPlanShape(plan chplan.Node, traceIDColumn string) planShapeFacts {
	f := planShapeFacts{plan: plan}
	f.visit(plan, true, traceIDColumn)
	f.expHistogramWindowGrouping = f.expHistogramNode && f.windowedFanout
	return f
}

// visit records n's facts and descends into its children (on the same spine
// flag) and into the plan subtrees embedded in its Expr slots (off the
// spine), inspecting every sub-expression on the way — the same reach
// chplan.WalkDeep composed with chplan.InspectNodeExprs + chplan.InspectExpr
// has.
//
// It reports what n's subtree, n and its embedded plans included, holds of
// sample windows and of the reductions above them (windowReach), which is how
// the walk tells a merge above a window (allowed under the adaptive-aggregator
// stamp) from a sample reduction with no window beneath it
// (foreignSampleReduction).
func (f *planShapeFacts) visit(n chplan.Node, spine bool, traceIDColumn string) windowReach {
	if n == nil {
		return windowReach{}
	}
	f.recordNode(n, spine)
	var below windowReach
	for _, c := range n.Children() {
		reach := f.visit(c, spine, traceIDColumn)
		if (reach.stepSeries || reach.stepGroups) && groupsOperands(n) {
			f.wideWindowReduction = true
		}
		below = below.or(reach)
	}
	chplan.InspectNodeExprs(n, func(e chplan.Expr) {
		chplan.InspectExprNodes(e, func(sub chplan.Expr) bool {
			f.recordExpr(sub, traceIDColumn)
			return true
		}, func(embedded chplan.Node) {
			below = below.or(f.visit(embedded, false, traceIDColumn))
		})
	})
	if sampleWindowNode(n) {
		f.sampleWindow = true
		if _, latest := n.(*chplan.RangeWindowStaleResample); !latest {
			f.stagingWindow = true
		}
		f.histogramWindow = f.histogramWindow || histogramSampleWindowNode(n)
		if folded, ok := n.(*chplan.RangeWindowGridNativeVectorAgg); ok {
			return windowReach{window: true, stepGroups: evaluatesSteps(folded.Input)}
		}
		return windowReach{window: true, stepSeries: evaluatesSteps(n)}
	}
	if !reducesSamples(n) {
		return below
	}
	if !below.window {
		f.foreignSampleReduction = true
		return below
	}
	if below.stepGroups {
		f.wideWindowReduction = true
	}
	return windowReach{window: true, stepGroups: below.stepSeries || below.stepGroups}
}

// windowReach is what a plan subtree holds of sample windows
// (sampleWindowNode).
type windowReach struct {
	// window: the subtree holds one.
	window bool
	// stepSeries: the rows of one evaluated at several steps leave the
	// subtree unreduced, one per series and step.
	stepSeries bool
	// stepGroups: such rows leave the subtree reduced into groups, one per
	// group and step.
	stepGroups bool
}

// or is the reach of two subtrees together.
func (r windowReach) or(o windowReach) windowReach {
	return windowReach{
		window:     r.window || o.window,
		stepSeries: r.stepSeries || o.stepSeries,
		stepGroups: r.stepGroups || o.stepGroups,
	}
}

// evaluatesSteps reports whether n is evaluated at the steps of a range
// rather than at one instant.
func evaluatesSteps(n chplan.Node) bool {
	grid, ok := n.(chplan.GridCarrier)
	if !ok {
		return false
	}
	_, _, step := grid.EvalGrid()
	return step > 0
}

// groupsOperands reports whether n is a vector match that aggregates an
// operand by a key it computes from the labels: one on(...) or ignoring(...)
// some labels. A match on every label, and a set operator, do not count: above
// a window the adaptive aggregator stages, they can peak higher with it off when
// they keep many groups, and peak lower when they keep few
// (applyHistogramAdaptiveAggregatorOff has the measurements).
func groupsOperands(n chplan.Node) bool {
	switch v := n.(type) {
	case *chplan.VectorJoin:
		return v.Match.On || len(v.Match.Labels) > 0
	case *chplan.HistogramVectorJoin:
		return v.Match.On || len(v.Match.Labels) > 0
	case *chplan.HistogramFloatVectorJoin:
		return v.Match.On || len(v.Match.Labels) > 0
	case *chplan.MixedVectorJoin:
		return v.Match.On || len(v.Match.Labels) > 0
	}
	return false
}

// sampleWindowNode reports whether n reduces every series' samples over a
// window: a range window, a ts_grid carrier, an instant selector's lookback
// (latestSampleAggregate), or an exponential-histogram counter window
// (histogramSampleWindowNode). Its aggregate reads many rows per series key.
func sampleWindowNode(n chplan.Node) bool {
	switch v := n.(type) {
	case *chplan.RangeWindow, *chplan.RangeBucketGridNative, *chplan.RangeWindowGridNative,
		*chplan.RangeWindowGridNativeInstant, *chplan.RangeWindowGridNativeVectorAgg, *chplan.RangeWindowStaleResample:
		return true
	case *chplan.Aggregate:
		if latestSampleAggregate(v) {
			return true
		}
	}
	return histogramSampleWindowNode(n)
}

// latestSampleAggregate reports whether a is the lookback of a scalar
// selector evaluated at one instant: it takes each series' value at its
// latest timestamp, argMax over the value and timestamp columns. A histogram
// selector's lookback takes bucket arrays instead, which have no value role.
func latestSampleAggregate(a *chplan.Aggregate) bool {
	for _, agg := range a.AggFuncs {
		if agg.Fn != chplan.FnArgMax || len(agg.Args) != 2 {
			continue
		}
		value, isValue := agg.Args[0].(*chplan.ColumnRef)
		at, isAt := agg.Args[1].(*chplan.ColumnRef)
		if !isValue || !isAt {
			continue
		}
		columns := a.Input.RowType()
		v, okValue := columns.ByName(value.Name)
		ts, okAt := columns.ByName(at.Name)
		if okValue && okAt && v.Role == chplan.RoleValue && ts.Role == chplan.RoleTimestamp {
			return true
		}
	}
	return false
}

// reducesSamples reports whether n, which is no sample window
// (sampleWindowNode), reduces rows into per-group state: an Aggregate, or a
// RangeBucketFanout that carries its own aggregates. A Project, Filter or
// quantile node over such a reduction does not reduce anything itself.
func reducesSamples(n chplan.Node) bool {
	switch v := n.(type) {
	case *chplan.Aggregate:
		return true
	case *chplan.RangeBucketFanout:
		return len(v.AggFuncs) > 0
	}
	return false
}

// recordNode records the node-kind facts for n.
func (f *planShapeFacts) recordNode(n chplan.Node, spine bool) {
	if gc, ok := n.(chplan.GridCarrier); ok {
		f.recordGridCarrier(gc)
	}
	if chplan.IsJoinNode(n) {
		f.hasJoin = true
	}
	if chplan.NativeHistogramAnalyzerHazard(n) {
		f.nativeHistogramAnalyzerHazard = true
		f.expHistogramNode = true
	}
	switch v := n.(type) {
	case *chplan.VectorJoin, *chplan.HistogramFloatVectorJoin, *chplan.HistogramVectorJoin, *chplan.MixedVectorJoin:
		f.vectorJoin = true
	case *chplan.MetricsCompare:
		f.hasCompare = true
	case *chplan.StructuralJoin:
		f.hasStructuralJoin = true
	case *chplan.HistogramQuantile, *chplan.HistogramQuantiles:
		// HistogramQuantiles' Children() skip the HistogramQuantile it
		// wraps, so the plural node is matched itself.
		f.classicHistogramQuantile = true
		f.nativeKernel = f.nativeKernel || chplan.CallsNativeKernel(n)
	case *chplan.RangeBucketFanout:
		f.windowedFanout = true
	case *chplan.RangeWindow:
		if v.SortedSlabOverTime {
			f.sortedSlabOverTime = true
		}
		if v.DownsampleTier || v.NativeGroupArray {
			f.tsGridNative = true
		}
	case *chplan.RangeBucketGridNative, *chplan.RangeWindowGridNative, *chplan.RangeWindowGridNativeInstant,
		*chplan.RangeWindowStaleResample:
		f.tsGridNative = true
	case *chplan.Limit:
		if v.Count > 0 {
			if _, isOrderBy := v.Input.(*chplan.OrderBy); isOrderBy {
				f.lazyLimits++
				f.lazyLimit = v.Count
			}
		}
	case *chplan.Aggregate:
		if spine {
			f.spineAggregate = v
			f.spineAggregates++
		}
		if classicBucketLayoutAggregate(v) {
			f.classicBucketLayout = true
		}
	case *chplan.Scan:
		if v.TimeShiftMillis != 0 {
			f.timeShifted = true
		}
		if spine {
			f.spineHasScan = true
			if len(v.UnionTables) > 0 || v.Table == "" {
				f.spineScanUnion = true
			} else {
				f.spineScanTable = v.Table
				f.spineScans++
			}
		}
	case *chplan.Filter:
		if spine {
			f.spineHasFilter = true
		}
		if filterReadsAboveRowScope(v) {
			f.filterAboveRowScope = true
		}
	}
}

// classicBucketLayoutAggregate reports whether a is the per-series aggregate
// of internal/promql's classic-bucket stale-marker layout
// (staleMarkerBucketLayout): it takes each series' union of bucket bounds
// through groupUniqArrayArray and carries the series' rows through itself as
// one groupArray of row tuples, which the stages above it expand again.
//
// groupUniqArrayArray over a column is what identifies it: the layout is the
// only lowering that aggregates an array column into its distinct elements.
// The groupArray of a tuple is the other half, and requiring both keeps a
// future union aggregate that carries no rows out of the predicate.
func classicBucketLayoutAggregate(a *chplan.Aggregate) bool {
	var union, rows bool
	for _, agg := range a.AggFuncs {
		if len(agg.Args) != 1 {
			continue
		}
		switch agg.Fn {
		case chplan.FnGroupUniqArrayArray:
			union = true
		case chplan.FnGroupArray:
			if call, ok := agg.Args[0].(*chplan.FuncCall); ok && call.Fn == chplan.FnTuple {
				rows = true
			}
		}
	}
	return union && rows
}

// histogramSampleWindowNode reports whether n is an exponential-histogram
// counter window: an instant query reduces the window in an Aggregate, a
// query_range in the RangeBucketFanout that fans every series out per anchor,
// and both carry the same aggregates (histogramSampleWindowAggregate).
func histogramSampleWindowNode(n chplan.Node) bool {
	switch v := n.(type) {
	case *chplan.Aggregate:
		return histogramSampleWindowAggregate(v.Input, v.AggFuncs)
	case *chplan.RangeBucketFanout:
		return histogramSampleWindowAggregate(v.Input, v.AggFuncs)
	}
	return false
}

// histogramSampleWindowAggregate reports whether aggs over input are the
// per-series counter window over exponential-histogram samples that
// internal/promql builds for rate(), increase() and irate() (counterWindowFn,
// through expHistogramValuedWindowStageBy): per group it collects the sample
// timestamps and the exponential bucket arrays through groupArray, and it
// reads the series' aggregation temporality.
//
// The temporality read is what tells a counter window from a bare-selector
// lookback or a sum_over_time() window, which collect the same arrays
// without it; a cross-series merge collects bucket arrays but no timestamps.
// The lowering reads temporality only when the schema declares
// AggregationTemporalityColumn, so a schema override that clears that column
// leaves no counter window this predicate can see, and those deployments do
// not get the adaptive-aggregator stamp.
//
// The input's RowType is resolved only for a node carrying at least two
// groupArray-of-column aggregates, so the scalar aggregations every other
// plan carries pay nothing.
func histogramSampleWindowAggregate(input chplan.Node, aggs []chplan.AggFunc) bool {
	groupArrays := 0
	for _, agg := range aggs {
		if agg.Fn == chplan.FnGroupArray && len(agg.Args) == 1 {
			if _, ok := agg.Args[0].(*chplan.ColumnRef); ok {
				groupArrays++
			}
		}
	}
	if groupArrays < minSampleWindowGroupArrays {
		return false
	}
	columns := input.RowType()
	var timestamps, arrays, temporality bool
	for _, agg := range aggs {
		if len(agg.Args) != 1 {
			continue
		}
		ref, ok := agg.Args[0].(*chplan.ColumnRef)
		if !ok {
			continue
		}
		column, ok := columns.ByName(ref.Name)
		if !ok {
			continue
		}
		switch {
		case column.Role == chplan.RoleTemporality:
			temporality = true
		case agg.Fn != chplan.FnGroupArray:
		case column.Role == chplan.RoleTimestamp:
			timestamps = true
		case column.HistogramField == chplan.HistogramFieldPositiveBucketCounts,
			column.HistogramField == chplan.HistogramFieldNegativeBucketCounts:
			arrays = true
		}
	}
	return timestamps && arrays && temporality
}

// minSampleWindowGroupArrays is the fewest groupArray-of-column aggregates a
// counter window carries: one over the timestamps and one over a bucket
// array.
const minSampleWindowGroupArrays = 2

// recordGridCarrier records the result-cache window facts of one carrier —
// the DATA edge (DataWindowEnd, offset-adjusted) for every carrier, and the
// request grid's Start/End only for range-mode ones, exactly as
// eligibleForResultCache judges them.
func (f *planShapeFacts) recordGridCarrier(gc chplan.GridCarrier) {
	dataEnd := gc.DataWindowEnd()
	if dataEnd.IsZero() {
		f.zeroDataEnd = true
	} else if dataEnd.After(f.latestDataEnd) {
		f.latestDataEnd = dataEnd
	}
	start, end, step := gc.EvalGrid()
	if step <= 0 {
		return
	}
	f.rangeCarriers++
	if start.IsZero() || end.IsZero() {
		f.zeroRangeGrid = true
	}
}

// recordExpr records the expression-level facts for one sub-expression: a
// literal now()/now64() call, and a predicate that tests the bare trace-id
// column for equality or membership (traceIDPredicateExpr).
func (f *planShapeFacts) recordExpr(e chplan.Expr, traceIDColumn string) {
	if fc, ok := e.(*chplan.FuncCall); ok && (fc.Fn == chplan.FnNow || fc.Fn == chplan.FnNow64) {
		f.hasNowExpr = true
	}
	if traceIDColumn != "" && !f.traceIDPredicate && traceIDPredicateExpr(e, traceIDColumn) {
		f.traceIDPredicate = true
	}
}

// lazyMaterializationLimit returns the sole Limit(OrderBy(...)) Count, or
// ok=false when there is none or more than one — see
// EligibleForLazyMaterialization for why exactly one.
func (f planShapeFacts) lazyMaterializationLimit() (limit int64, ok bool) {
	if f.lazyLimits != 1 {
		return 0, false
	}
	return f.lazyLimit, true
}

// singleAggregate returns the sole spine Aggregate, or ok=false when there is
// none or more than one.
func (f planShapeFacts) singleAggregate() (*chplan.Aggregate, bool) {
	if f.spineAggregates != 1 {
		return nil, false
	}
	return f.spineAggregate, true
}

// singleScanTable returns the one physical table the spine scans, or
// ok=false when there is not exactly one (zero Scans, a multi-table union,
// or two Scans from a join).
func (f planShapeFacts) singleScanTable() (table string, ok bool) {
	if f.spineScanUnion || f.spineScans != 1 {
		return "", false
	}
	return f.spineScanTable, true
}

// filterReadsAboveRowScope reports whether f is a filter of a LogQL per-row
// stage on a value the stage computes above the scan's scope: walking f's
// input through the stage's Filters and Projects down to the Project marked
// chplan.Project.OneScopeRows, which reads the scan's scope, f reads a value
// one of those Projects, the marked one included, defines or replaces. A
// value defined inside the scan's scope, under the marked Project, does not
// count, and neither does a filter whose input reaches a node other than a
// Filter or a Project first. A LogQL log query's filters all sit under its
// marked Project, so none of them counts.
//
// A filter whose only such value is a level value, chplan.LogLevelSourceAlias
// or chplan.DetectedLevelAlias, counts only when the stage under it defines
// a value besides the level values, such as a parser's labels: merged into
// the table's PREWHERE, the level filter then runs before the stage reads
// the line for that value. A stage that computes nothing but the level, a
// detected_level matcher with or without a line filter, has no such read to
// spare: on 24.8 the setting spares it about a thousandth of its bytes at
// most while it can triple its peak memory
// (https://github.com/tsouza/cerberus/issues/4469). The lowering leaves such
// a matcher over the scope, on the normalised level, while the WHERE-order
// fact (chplan.SchemaStrategies.PrewhereInWhereOrder) is unset, which it is
// until a fleet pass has read every node, and in the scope once it is set,
// so neither arrangement gets the stamp.
func filterReadsAboveRowScope(f *chplan.Filter) bool {
	above, defined := map[string]bool{}, map[string]bool{}
	marked := false
	for n := f.Input; ; {
		if filter, ok := n.(*chplan.Filter); ok {
			n = filter.Input
			continue
		}
		p, ok := n.(*chplan.Project)
		if !ok {
			if !marked {
				return false
			}
			break
		}
		for _, projections := range [][]chplan.Projection{p.Projections, p.Replacements} {
			for _, projection := range projections {
				if projection.Alias == "" {
					continue
				}
				defined[projection.Alias] = true
				if !marked {
					above[projection.Alias] = true
				}
			}
		}
		marked = marked || p.OneScopeRows
		n = p.Input
	}
	if !chplan.ReadsAnyColumn(f.Predicate, above) {
		return false
	}
	for _, level := range []string{chplan.LogLevelSourceAlias, chplan.DetectedLevelAlias} {
		delete(above, level)
		delete(defined, level)
	}
	return chplan.ReadsAnyColumn(f.Predicate, above) || len(defined) > 0
}
