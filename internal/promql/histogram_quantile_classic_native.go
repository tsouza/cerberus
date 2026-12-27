package promql

import (
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// The boot-wired strategy seam for the ONE range-mode classic-histogram
// stage whose fan-out cost is dominated by a captured-column replica: the
// per-series `rate` window fold under
// `histogram_quantile(phi, <agg> by(le) (rate(<bucket>[range])))`.
//
// It follows the same contract as the timeSeries*ToGrid seam in
// lower_strategy.go — the native/fan-out choice is made ONCE at boot from
// the resolved chopt.EnabledSet and injected as a strategy; the per-query
// path calls the interface method with no feature-flag or version read, and
// the native impl DELEGATES to its embedded fan-out fallback for any shape
// it cannot express, so the method always returns a valid lowering.

// classicHistogramWindowInput carries everything the per-series window stage
// needs, already resolved by the caller: the matchers-filtered scan, the
// matched aggregation shape, the fan-out window, and the schema / grid
// context. It is the intrinsic SHAPE description — no feature or version
// state rides here.
type classicHistogramWindowInput struct {
	// scan is the raw histogram-table Scan; pred is the label-matcher
	// predicate over it; leMatchers is the `le` restriction (#1478) both
	// arms apply beneath their own collapse.
	scan       *chplan.Scan
	pred       chplan.Expr
	leMatchers []*labels.Matcher

	// shape is the matched `<agg> by(le) (<fn>(<bucket>[range]))` idiom;
	// win is the fan-out window it implies (lookback / offset / minSamples).
	shape histogramAggShape
	win   histogramWindow

	s   schema.Metrics
	ctx lowerCtx
}

// ClassicHistogramWindowLowerer lowers the per-(series, anchor) classic-
// histogram window stage to a chplan node publishing the classic-histogram
// row contract `(anchor_ts, Attributes, BucketCounts, ExplicitBounds)`. It
// ALWAYS returns a valid lowering: the native impl emits the native ladder
// aggregate for a shape it handles and delegates to its embedded fan-out
// fallback otherwise; the fan-out impl builds the RangeBucketFanout +
// reshape pair directly.
type ClassicHistogramWindowLowerer interface {
	// LowerClassicHistogramWindow returns the per-series stage node for in.
	// It never returns nil.
	LowerClassicHistogramWindow(in classicHistogramWindowInput) chplan.Node
}

// FanoutClassicHistogramWindowLowerer is the concrete DEFAULT
// ClassicHistogramWindowLowerer: the bounded sample-side RangeBucketFanout
// wearing the array-expression ladder fold. It is the fallback the native
// impl embeds AND the strategy a fan-out-only deployment wires directly, so
// the dispatch site never needs a nil check.
type FanoutClassicHistogramWindowLowerer struct{}

// LowerClassicHistogramWindow builds the RangeBucketFanout + two-Project
// reshape the classic-histogram range path has always emitted.
func (FanoutClassicHistogramWindowLowerer) LowerClassicHistogramWindow(in classicHistogramWindowInput) chplan.Node {
	return lowerClassicHistogramFanout(in, true)
}

// lowerClassicHistogramFanout is LowerClassicHistogramWindow with the
// PeakIndependentOfGrid declaration made explicit rather than unconditional.
//
// peakIndependentOfGrid is true for the fan-out-ONLY lowering, where the
// fan-out is the whole plan and its route-A cost was measured (see below), and
// false for the DELTA complement the native lowerer builds, which is a
// different construction site seeing a subset of rows and has never been
// measured (#2688).
//
// Deciding it at construction rather than clearing it afterwards is not a
// style choice: a post-hoc chplan.Walk over the returned subtree runs on every
// classic-histogram lowering, and that cost is real enough to push the
// internal/promql mutation phase past its per-mutant timeout.
func lowerClassicHistogramFanout(in classicHistogramWindowInput, peakIndependentOfGrid bool) chplan.Node {
	if red, ok := classicLayoutWindowReductions[in.shape.windowFn]; ok {
		return lowerClassicLayoutWindowFanout(in, red, peakIndependentOfGrid)
	}
	fanout := buildHistogramBucketFanout(
		in.scan, in.pred, in.leMatchers, in.win,
		[]chplan.Expr{histogramIdentityExpr(in.s)}, []string{in.s.AttributesColumn},
		classicBucketWindowAggs(in.s, in.shape.windowFn), in.s, in.ctx,
	)
	// The classic bucket-ladder fold's peak does not shrink when the anchor
	// grid is sliced, so ModeAuto must not predictively shard it — see
	// chplan.RangeBucketFanout.PeakIndependentOfGrid. Set HERE, at the one
	// lowering whose route-A cost was actually measured (2.84 GB peak on a
	// APM-style panel), and deliberately NOT on the exponential/native
	// siblings, whose route A is where #2385's OOMs happen.
	if f, ok := fanout.(*chplan.RangeBucketFanout); ok {
		f.PeakIndependentOfGrid = peakIndependentOfGrid
	}
	anchorRef := &chplan.ColumnRef{Name: stepGridAnchorColumn}
	rangeStart, rangeEnd := fanoutWindowBoundsExpr(anchorRef, in.win)
	return classicBucketWindowReshape(
		fanout,
		// countValues=nil and resets=nil — see classicBucketWindowStage's
		// identical call for why the classic caller reads durationToZero
		// off each rung's own values rather than a separate count series,
		// and detects each rung's reset on that rung alone.
		histogramWindowFold(in.shape.windowFn, histogramWindowInputs{
			rangeStart:  rangeStart,
			rangeEnd:    rangeEnd,
			temporality: classicBucketWindowTemporalityExpr(in.s, in.shape.windowFn),
		}),
		[]chplan.Projection{
			{Expr: anchorRef, Alias: stepGridAnchorColumn},
			{Expr: &chplan.ColumnRef{Name: in.s.AttributesColumn}, Alias: in.s.AttributesColumn},
		},
		in.s,
	)
}

// NativeClassicHistogramWindowLowerer is the boot-wired
// ClassicHistogramWindowLowerer that emits the ClickHouse-native ladder
// aggregate (a chplan.RangeBucketGridNative) for shape-eligible windows.
// cmd/cerberus wires it ONLY when chopt resolved the ts_grid_histogram
// feature at boot. It embeds a concrete Fallback: a shape it cannot handle
// delegates rather than returning nil.
type NativeClassicHistogramWindowLowerer struct {
	// Fallback is the concrete lowerer for shapes the native path cannot
	// handle. Boot wires it to FanoutClassicHistogramWindowLowerer{}.
	Fallback ClassicHistogramWindowLowerer
}

// LowerClassicHistogramWindow returns the native ladder aggregate for an
// eligible window, or delegates to the embedded Fallback otherwise.
//
// A schema that declares an AggregationTemporality column splits into
// COMPLEMENTARY arms, exactly as [NativeRateLowerer] splits the scalar
// counter path: the native aggregate reads a cumulative counter and has no
// DELTA semantics, so DELTA-temporality rows keep the fan-out's own
// delta-sum branch (counterIncreaseFold) while every other row rides the
// native ladder. Both arms publish the identical
// `(anchor_ts, Attributes, BucketCounts, ExplicitBounds)` column list in the
// identical order, so the positional UnionAll between them is sound and the
// across-series merge above is unaffected.
func (n NativeClassicHistogramWindowLowerer) LowerClassicHistogramWindow(in classicHistogramWindowInput) chplan.Node {
	if !nativeClassicHistogramEligible(in) {
		return n.Fallback.LowerClassicHistogramWindow(in)
	}
	if in.s.AggregationTemporalityColumn == "" {
		return nativeClassicHistogramNode(in, in.pred)
	}
	cumulative := nativeClassicHistogramNode(in,
		andPredicate(in.pred, temporalityPredicate(in.s.AggregationTemporalityColumn, chplan.OpNe)))
	delta := in
	delta.pred = andPredicate(in.pred, temporalityPredicate(in.s.AggregationTemporalityColumn, chplan.OpEq))
	return &chplan.UnionAll{Inputs: []chplan.Node{
		cumulative,
		n.lowerDeltaComplement(delta),
	}}
}

// nativeClassicHistogramEligible is the intrinsic SHAPE check. Each clause
// names a semantic the native aggregate cannot reproduce, never a feature
// flag:
//
//   - windowFn must be `rate`. timeSeriesRateToGrid divides the window's
//     extrapolated increase by the window seconds, which is what `rate`
//     means; `increase` / `sum_over_time` / `delta` / `irate` / `idelta` are
//     different reductions with no member of the family behind them.
//   - the grid must be MATERIALISED (Step > 0 with both bounds pinned): the
//     aggregate takes (start, end, step) as constant parameters, so there is
//     nothing to hand it in instant mode.
//   - a subquery inner's epoch-aligned grid (ctx.stepAligned) is left on the
//     fan-out: chplan.RangeBucketGridNative carries no StepAlign field, so a
//     re-anchoring consumer would re-derive the wrong grid for it.
//   - the grid step, the window and the offset must each be a WHOLE number of
//     seconds. timeSeriesRateToGrid takes grid_step and window as whole-second
//     UInt32 parameters and its start/end as whole-second DateTime bounds, so a
//     sub-second `[500ms]` window would silently truncate to 0 (and a
//     sub-second step to a grid the aggregate cannot express). The array fold
//     evaluates those durations at nanosecond precision, so a sub-second shape
//     stays on it rather than being answered at the wrong resolution.
func nativeClassicHistogramEligible(in classicHistogramWindowInput) bool {
	if in.shape.windowFn != rateWindowFn {
		return false
	}
	if in.ctx.step <= 0 || in.ctx.start.IsZero() || in.ctx.end.IsZero() {
		return false
	}
	if in.ctx.stepAligned {
		return false
	}
	if in.win.lookback <= 0 {
		return false
	}
	return wholeSeconds(in.ctx.step) && wholeSeconds(in.win.lookback) && wholeSeconds(in.win.offset) &&
		wholeSecondInstant(in.ctx.start)
}

// wholeSeconds reports whether d is an exact multiple of one second — the
// resolution every parameter of the timeSeries*ToGrid family is expressed in.
func wholeSeconds(d time.Duration) bool {
	return d%time.Second == 0
}

// wholeSecondInstant reports whether t falls on a whole second. The native
// timeSeries*ToGrid family renders its grid bounds as whole-second DateTimes
// and steps its anchors from the start bound, so a grid start (or an instant
// anchor) inside a second moves every anchor and window edge to the second
// before it; such a window stays on the fan-out. A later grid end inside a
// second bounds the same anchors, so only the start is checked.
func wholeSecondInstant(t time.Time) bool {
	return t.Nanosecond() == 0
}

// nativeClassicHistogramNode builds the native ladder aggregate over the
// matchers-filtered, `le`-restricted scan. pred is the predicate for THIS
// arm (the caller folds the temporality split into it), so the two arms of a
// split read complementary row sets from the same table.
func nativeClassicHistogramNode(in classicHistogramWindowInput, pred chplan.Expr) chplan.Node {
	var rawSide chplan.Node = in.scan
	if pred != nil {
		rawSide = &chplan.Filter{Input: in.scan, Predicate: pred}
	}
	// `le` matcher restriction (#1478) — narrows BucketCounts /
	// ExplicitBounds to the retained rungs BEFORE the unnest reads them, so
	// the native ladder is built over the restricted layout exactly as the
	// fan-out's aggregation is. No-op when leMatchers is empty.
	rawSide = classicBucketLeRestriction(rawSide, in.leMatchers, in.s)
	rawSide = closeNativeClassicHistogramInput(rawSide, in.s)

	return &chplan.RangeBucketGridNative{
		Input: rawSide,
		Start: in.ctx.start.UTC(),
		End:   in.ctx.end.UTC(),
		Step:  in.ctx.step,
		Range: in.win.lookback,
		// The fan-out's window is `(anchor - Offset - Range, anchor - Offset]`
		// and the aggregate's is the same span, so Offset threads through
		// unchanged — see chplan.RangeBucketGridNative.Offset.
		Offset: in.win.offset,
		// The child Project binds the canonical series identity once; every
		// native-grid level consumes that closed output by its public alias.
		GroupBy:           []chplan.Expr{&chplan.ColumnRef{Name: in.s.AttributesColumn}},
		GroupByAliases:    []string{in.s.AttributesColumn},
		AnchorAlias:       stepGridAnchorColumn,
		TimestampCol:      in.s.TimestampColumn,
		BucketCountsCol:   in.s.BucketCountsColumn,
		ExplicitBoundsCol: in.s.ExplicitBoundsColumn,
	}
}

func closeNativeClassicHistogramInput(input chplan.Node, s schema.Metrics) chplan.Node {
	roles := []chplan.Column{
		{Name: s.AttributesColumn, Role: chplan.RoleAttributes},
		{Name: s.TimestampColumn, Role: chplan.RoleTimestamp},
		{Name: s.BucketCountsColumn, Role: chplan.RoleHistogramField, HistogramField: chplan.HistogramFieldBucketCounts},
		{Name: s.ExplicitBoundsColumn, Role: chplan.RoleHistogramField, HistogramField: chplan.HistogramFieldExplicitBounds},
	}
	return &chplan.Project{
		Input: input,
		Roles: roles,
		Projections: []chplan.Projection{
			{Expr: histogramIdentityExpr(s), Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: s.BucketCountsColumn}, Alias: s.BucketCountsColumn},
			{Expr: &chplan.ColumnRef{Name: s.ExplicitBoundsColumn}, Alias: s.ExplicitBoundsColumn},
		},
	}
}

// temporalityPredicate renders `<col> <op> DELTA`. OpNe admits CUMULATIVE
// and the legacy UNSPECIFIED reading, which is the row set the native
// cumulative-counter aggregate is defined on; OpEq selects the complement.
func temporalityPredicate(column string, op chplan.BinaryOp) chplan.Expr {
	return &chplan.Binary{
		Op:    op,
		Left:  &chplan.ColumnRef{Name: column},
		Right: &chplan.LitInt{V: schema.AggregationTemporalityDelta},
	}
}

// andPredicate conjoins two selector predicates, tolerating a nil left side
// (a selector with no label matchers at all).
func andPredicate(left, right chplan.Expr) chplan.Expr {
	if left == nil {
		return right
	}
	return &chplan.Binary{Op: chplan.OpAnd, Left: left, Right: right}
}

// lowerDeltaComplement builds the DELTA arm of the temporality union WITHOUT
// chplan.RangeBucketFanout.PeakIndependentOfGrid.
//
// That flag is documented as a per-CONSTRUCTION-SITE declaration — "only a
// site that has MEASURED route A to fit sets it true", with the zero value
// documented as the safe one. The measurement behind it (2.84 GB on an
// APM-style panel, where slicing recovered 8.7% of peak for 23x the ClickHouse
// work) was taken on the fan-out-ONLY lowering, where the fan-out IS the whole
// plan and processes every row.
//
// This site is a different one. Here the fan-out is one arm of a complementary
// union — it sees only AggregationTemporality == DELTA rows, while the native
// ladder takes the rest — so the measured profile does not transfer, and this
// site has never been measured. It inherited the flag purely by reusing the
// fallback constructor.
//
// Leaving it set is not neutral. The solver reads it as
// AnchorGridDivides() == false, raises sawIndivisibleAnchorGrid, and refuses
// the WHOLE plan — including the native arm, whose peak genuinely does divide
// with the anchor grid. On an all-cumulative deployment (the common case, and
// the one in issue #2677's production incident) this arm matches zero rows, so
// the plan was being refused on the cost characteristics of an arm doing no
// work at all (#2688).
//
// Not setting it does not assert that slicing the delta arm is profitable; it
// restores the documented default for a site with no measurement behind it,
// which is what lets the arm that DOES benefit be considered on its own
// merits.
//
// The Fallback interface cannot express this, so a concrete
// FanoutClassicHistogramWindowLowerer takes the direct path and any other
// implementation keeps its own behaviour unchanged.
func (n NativeClassicHistogramWindowLowerer) lowerDeltaComplement(delta classicHistogramWindowInput) chplan.Node {
	if _, ok := n.Fallback.(FanoutClassicHistogramWindowLowerer); ok {
		return lowerClassicHistogramFanout(delta, false)
	}
	return n.Fallback.LowerClassicHistogramWindow(delta)
}

// QuantileRankWalkLowerer decides how a chplan.HistogramQuantile node
// computes the classic-histogram rank walk itself — the arrayCumSum /
// arrayFirstIndex / linear-interpolation chain chsql.emitHistogramQuantile
// renders, or the ClickHouse-native quantilePrometheusHistogram(phi)(le, cum)
// aggregate (server >= 25.10, chopt.FeatureQuantilePromHistogram).
//
// It is a NARROWER seam than [ClassicHistogramWindowLowerer]: that strategy
// picks how the range-mode per-series `rate` WINDOW stage is computed (the
// input feeding a HistogramQuantile node); this one picks how the quantile
// node ITSELF is computed, and applies uniformly to every classic-histogram-
// quantile shape this codebase builds — instant bare selector, instant
// cross-series merge, range-mode bare and aggregated, and the float-array
// variant. ClickHouse aggregate parameters must be constant, so computed phi
// expressions retain the ordinary rank walk. The strategy marks literal-phi
// nodes native without changing the bucket semantics.
type QuantileRankWalkLowerer interface {
	// LowerQuantileRankWalk returns hq, with UseNativeQuantileAggregate set
	// according to the strategy. It never returns nil.
	LowerQuantileRankWalk(hq *chplan.HistogramQuantile) *chplan.HistogramQuantile
}

// FanoutQuantileRankWalkLowerer is the concrete DEFAULT
// QuantileRankWalkLowerer: it returns hq unchanged, so
// chsql.emitHistogramQuantile renders the hand-rolled rank walk.
type FanoutQuantileRankWalkLowerer struct{}

// LowerQuantileRankWalk returns hq unchanged.
func (FanoutQuantileRankWalkLowerer) LowerQuantileRankWalk(hq *chplan.HistogramQuantile) *chplan.HistogramQuantile {
	return hq
}

// NativeQuantileRankWalkLowerer is the boot-wired QuantileRankWalkLowerer
// that marks literal-phi HistogramQuantile nodes native. cmd/cerberus wires it ONLY
// when chopt resolved the quantile_prom_histogram feature at boot. Two
// nodes are never marked: a histogram_fraction node (hq.Fraction), since
// the aggregate answers quantiles, not fractions; and one over a signed
// ladder (hq.BucketCountsSigned), whose rungs can be NaN — the aggregate
// walks the ranks with a linear scan, which parts from BucketQuantile's
// binary search at a NaN rung.
type NativeQuantileRankWalkLowerer struct{}

// LowerQuantileRankWalk sets hq.UseNativeQuantileAggregate and returns hq.
func (NativeQuantileRankWalkLowerer) LowerQuantileRankWalk(hq *chplan.HistogramQuantile) *chplan.HistogramQuantile {
	hq.UseNativeQuantileAggregate = hq.PhiExpr == nil && hq.Fraction == nil && !hq.BucketCountsSigned
	return hq
}

// KernelQuantileRankWalkLowerer is the boot-wired QuantileRankWalkLowerer that
// has the native kernel named Function answer literal-phi HistogramQuantile
// nodes. choptwire wires it only when chopt resolved the
// xcerb_histogram_quantile feature, that is when every server passed the
// kernel's self-check. A histogram_fraction node (hq.Fraction) and a computed
// phi are left to Fallback alone: the kernel answers quantiles, and a computed
// phi is a scalar subquery whose type is not the kernel's.
//
// Fallback decides every node's generated SQL, which answers what the kernel
// does not. choptwire wires FanoutQuantileRankWalkLowerer, whose answers are the
// kernel's bit for bit; NativeQuantileRankWalkLowerer's are not.
type KernelQuantileRankWalkLowerer struct {
	Function string
	Fallback QuantileRankWalkLowerer
}

// LowerQuantileRankWalk returns Fallback's node, with NativeKernel set when
// the kernel can answer it.
func (k KernelQuantileRankWalkLowerer) LowerQuantileRankWalk(hq *chplan.HistogramQuantile) *chplan.HistogramQuantile {
	hq = k.Fallback.LowerQuantileRankWalk(hq)
	if hq.PhiExpr == nil && hq.Fraction == nil {
		hq.NativeKernel = k.Function
	}
	return hq
}
