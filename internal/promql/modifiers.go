package promql

import (
	"fmt"
	"time"

	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/promql/parser/posrange"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/qlcommon"
	"github.com/tsouza/cerberus/internal/schema"
)

// evalAnchor describes the time-anchor that a VectorSelector's `@` and
// `offset` modifiers resolve to. The absolute anchor is set only when
// [evalAnchor.anchored] reports so; an unanchored evalAnchor means "use
// eval time, lower as `now64(9)` in SQL". Offset is the shift to subtract
// from the anchor.
//
// Whether an anchor is set is its own flag rather than a zero End: every
// instant, the zero time.Time (0001-01-01T00:00:00Z, `@ -62135596800`)
// included, is a valid `@` pin.
//
// `@ start()` / `@ end()` resolve to the query-range start / end times
// when the API layer threads them through via [LowerAt]. Plain [Lower]
// (no range context) rejects start/end modifiers because the anchor
// times are not known at lowering time.
type evalAnchor struct {
	end    time.Time
	hasEnd bool
	Offset time.Duration
}

// anchorAt returns an evalAnchor pinned at t with no offset.
func anchorAt(t time.Time) evalAnchor {
	var a evalAnchor
	a.setEnd(t)
	return a
}

// setEnd pins a at t.
func (a *evalAnchor) setEnd(t time.Time) {
	a.end, a.hasEnd = t.UTC(), true
}

// anchored reports whether a carries an absolute anchor.
func (a evalAnchor) anchored() bool { return a.hasEnd }

// End returns the absolute anchor. It is meaningful only when
// [evalAnchor.anchored] reports true.
func (a evalAnchor) End() time.Time { return a.end }

// lowerCtx carries the query-time information needed by some modifier
// lowerings (`@ start()` / `@ end()`). Zero-value start/end means "no
// range threaded", and the start/end modifier path returns an error so
// callers see the misconfiguration rather than a silently wrong query.
//
// inRangeVector marks recursive descents into a range-vector context
// (under a matrix selector wrapped by rate / *_over_time / subquery).
// `lowerVectorSelector` checks the flag to decide whether to apply
// PromQL's instant-vector Latest-With-Respect-to-T (LWR) projection:
// at the top level (and under aggregations / arithmetic on instant
// vectors) we collapse to one row per series with the latest sample
// within the staleness window; under a range vector we leave every
// in-window sample for the RangeWindow node to consume.
type lowerCtx struct {
	start time.Time
	end   time.Time
	// step is the query_range step duration. When > 0 the lowering is
	// in "range mode" — synthetic-vector lowerings whose result would
	// otherwise have no driving input (`time()`, `vector(scalar)`,
	// zero-arg date fns, `absent(...)`) materialise a StepGrid source
	// so the emitted SQL produces one row per step in `[start, end]`,
	// matching Prom's `query_range` semantics ("emit one sample per
	// (start, end, step) regardless of input data"). step == 0 means
	// instant mode (start == end == eval ts) — the OneRow source is
	// kept for byte-stable SQL on the existing fixtures.
	step          time.Duration
	inRangeVector bool
	// lookbackDelta is the request's `lookback_delta`; read it through
	// [lowerCtx.lookback], which applies the default.
	lookbackDelta time.Duration
	// metadataFullRange marks a lowering driven by a Prometheus metadata
	// endpoint (/series, /labels, /label/<name>/values). Metadata
	// enumerates which series/labels/values have ANY sample in the
	// requested [start,end] window — NOT the latest-per-series staleness
	// semantics of an instant query. When set, the bare-selector path
	// emits a closed [start,end] Timestamp filter (start/end carried in
	// ctx.start/ctx.end; a zero bound is omitted) and collapses to one
	// row per series WITHOUT the 5m LWR staleness window — so a series
	// whose only sample sits early in the window still surfaces. Set only
	// by [LowerMetadataRange]; every query-evaluation path leaves it
	// false and keeps the instant/range LWR semantics.
	metadataFullRange bool
	// absentTables are metric tables known not to exist
	// ([WithAbsentTables]); the lowering reads none of them
	// ([lowerCtx.scanTables]).
	absentTables []string
	// tableless are the selectors of the query that read no table
	// ([lowerCtx.withTablelessSelectors]); nil when there is none.
	tableless tablelessSelectors
	// expHistogramParts are the nodes the split of the query's unpinned
	// selectors built ([splitRegexExpHistogramSelectors]); nil when the
	// query was not split.
	expHistogramParts *expHistogramParts
	// narrowing is the sink a split query's lowering records its
	// [Narrowing] on ([lowerSplitOrUnsplit]); nil when the caller did not
	// ask for one — see [LowerOpts.Narrowing].
	narrowing *Narrowing
	// storedBucketBounds collects the histogram_quantile arguments the
	// lowering gated on stored `le` labels ([storedBucketBoundGate]), for
	// the query path's [Narrowing] ([lowerFitted]); nil when no narrowing
	// was asked for.
	storedBucketBounds *storedBucketBoundSites
	// foldStoredBucketBounds folds every such argument to the empty vector,
	// as the naming assumption does, instead of gating it: the lowering of
	// that Narrowing's plan.
	foldStoredBucketBounds bool
	// catalog narrows a metadataFullRange lowering to a SINGLE-COLUMN
	// catalog answer — the distinct values of one known label, or the label
	// names each matched row carries. It is nil for /series (which needs the
	// whole label set per row) and for every query-evaluation path.
	//
	// When set, the selector seam leaves the row's raw identity columns
	// alone ([selectorAttributesExpr] skips the resource merge, so no
	// per-row renamed map is built) and the metadata seam projects the one
	// catalog column instead of the Sample quadruple
	// ([wrapMetadataCatalog]). Set only by [LowerMetadataLabelValues] /
	// [LowerMetadataLabelNames].
	catalog *metadataCatalog
	// latestSampleWindow marks an inRangeVector selector whose consumer
	// picks the latest raw sample per window instead of reading every
	// sample — the Identity RangeWindow a subquery over a bare selector
	// evaluates its inner instant steps with. Such a consumer needs stale
	// markers encoded rather than dropped (see [lowerCtx.staleMarkerMode]).
	latestSampleWindow bool
	// lowerers is the BOOT-WIRED polymorphic dispatch table for the
	// ClickHouse-native timeSeries*ToGrid family (rate / staleness). It is
	// decided ONCE at boot from the resolved chopt.EnabledSet and threaded in
	// via [LowerAtRangeOpts]; the per-query lowering reads it WITHOUT any
	// feature-flag or server-version conditional (a nil strategy field IS the
	// fan-out fallback). The zero value is the all-fan-out default, so every
	// caller that does not opt in (every path but the query_range handler)
	// lowers byte-identically to the pre-seam behaviour. See
	// [RangeLowerers] and [lowerRangeVectorCall] / [wrapRangeLatestPerSeries]
	// for the per-query dispatch sites.
	lowerers RangeLowerers

	// attributesPreMerged signals that the selector input already carries
	// the resource-attribute merge AND the dedicated-column overlay in its
	// `Attributes` column — i.e. each arm projected the full
	// [selectorAttributesSource] shape itself, so neither the raw
	// `ResourceAttributes` nor the dedicated `ServiceName` column is in
	// scope above the arm (e.g. the classic-histogram companion UnionAll,
	// whose arms collapse to the canonical Sample quadruple). When set,
	// [selectorAttributesExpr] returns the bare `Attributes` ColumnRef:
	// re-deriving either layer here would reference out-of-scope columns.
	attributesPreMerged bool

	// stepAligned marks a ctx built by subqueryGridCtx for a subquery inner
	// evaluated on PromQL's epoch-aligned (phase 0) sub-step grid — start /
	// end / step here are already floored to that grid, not the outer
	// request's own [start, end]. It threads through to
	// chplan.RangeWindow.StepAlign / chplan.RangeLWR.StepAlign on any
	// windowed node this ctx lowers, so the sharded-pushdown solver
	// (internal/solver) and chplan.ReanchorRange know the node's grid is
	// anchored to epoch 0 rather than to the shard's own bounds. Every
	// non-subquery-inner ctx leaves this false.
	stepAligned bool

	// scalarAnchorColumn names the column holding the current evaluation
	// step in the scope where a computed scalar argument is about to be
	// embedded — the key [scalarStepValue] looks its per-step value up
	// by. It is empty for every ordinary lowering, which means "the
	// canonical Sample timestamp column", because that is what a
	// row-position embedding (a Project or Filter over real samples) has
	// in scope. The lowerings that embed a scalar directly above a
	// chplan.StepGrid override it: there the step is named `anchor_ts`
	// and the Sample timestamp column is the projection's own output, not
	// something it can read.
	//
	// This is a column NAME rather than a chplan.Expr on purpose: one ctx
	// lowers arbitrarily many scalar arguments (`scalar(a) + scalar(b)`,
	// limitRatioPredicate's four ratio slots), and each must get its own
	// ColumnRef node so the IR stays a tree rather than becoming a DAG
	// that clone / walk cannot handle.
	scalarAnchorColumn string

	// pinScalarsOnce disables per-step binding of computed scalar
	// arguments. Reference Prometheus re-evaluates a scalar argument at
	// every step of a range query, so per-step is the correct default and
	// the zero value asks for it; the flag exists for the embedding
	// positions whose ClickHouse form cannot accept a per-row expression,
	// and each of those call sites says which constraint it is honouring.
	// Setting it is a known divergence at that position, never an
	// optimisation.
	pinScalarsOnce bool

	// needSampleTimestamp marks a descent whose CONSUMER reads the selected
	// sample's own timestamp rather than the evaluation step — set only by
	// the range-mode `timestamp(<vector-selector>)` lowering, the one PromQL
	// shape for which the two differ observably (see [timestampResultExpr]).
	// The range-mode selector seam threads it onto
	// chplan.RangeLWR.SampleTimestamp, which publishes the extra column the
	// projection above then reads. False for every other lowering, so no
	// other query shape changes.
	needSampleTimestamp bool

	// guards is the sink [registerScalarGuard] appends to. Nil when the
	// caller did not ask for guards — see [LowerOpts.Guards].
	guards *[]ScalarGuard
	// annotations is the sink [lowerCtx.recordAnnotation] appends to. Nil
	// when the caller did not ask for annotations — see
	// [LowerOpts.Annotations].
	annotations *Annotations

	// infoMetricSelector marks a lowering of info()'s second-argument
	// synthetic selector (internal/promql's lowerInfoMetric) — the
	// info-metric side of an `info(v, {label matchers})` join. Reference
	// Prometheus's info() (promql/info.go) reads only the info series'
	// LABELS for the identity-label join; it never requires the info side
	// to carry a meaningful float value. When set, expHistogramSelectorRouting
	// exempts a selector naming (or matching) an exponential-histogram
	// metric from its usual hard rejection: the selector routes to
	// ExpHistogramTable with a placeholder numeric column standing in for
	// Value (see wrapHistogramCompanionProject), the same shape the
	// `_count`/`_sum` companion routing already produces, so
	// lowerVectorSelector's ordinary LWR / per-series-latest machinery
	// still applies and the info-metric side's real Attributes/Timestamp
	// reach the join. Every other lowering path leaves this false and
	// keeps the hard rejection (cerberus issue #2574).
	infoMetricSelector bool
	// infoArg is the position in the query text of the second-argument
	// selector of the info() call being lowered, the key the instant-domain
	// fit records that call's info-metric read span under
	// ([domainFit.spanInfoRead]); lowerInfoMetric's synthetic selector
	// carries it.
	infoArg posrange.PositionRange

	// absencePresenceSelector marks a lowering of absent()'s or
	// absent_over_time()'s inner selector for an UNPINNED (regex,
	// negated, or absent) `__name__` matcher — set by
	// lowerAbsencePresenceSelector (absent.go) before delegating to
	// lowerVectorSelector. Reference Prometheus's absent()/
	// absent_over_time() only ask whether ANY sample matched; neither
	// ever reads a Value, the identical property that already exempts
	// info()'s info-metric selector (infoMetricSelector, above) from
	// expHistogramSelectorRouting's hard rejection. lowerRegexHistogramSelector
	// checks both flags together so a regex/negated `__name__` matcher
	// that happens to match an exponential-histogram metric's own bare
	// name gets a presence-only arm too, instead of silently
	// contributing zero rows to the union and making absent() report a
	// live metric as ABSENT (cerberus issue #2443's regex/negated
	// sibling). Every other lowering path leaves this false.
	absencePresenceSelector bool

	// wantsTemporalityColumn asks augmentSelectorAttributes to widen its
	// canonical 4-column selector Project (MetricName, Attributes,
	// TimeUnix, Value) with a 5th passthrough column,
	// schema.Metrics.AggregationTemporalityColumn, so a rate() / increase()
	// range-vector call over an unambiguous Sum- or Histogram-table scan
	// can resolve it downstream from chplan.RoleTemporality —
	// see issue #1628). lowerRangeVectorCall sets this ONLY when it has
	// already confirmed, via the SAME resolveSelectorRouting call the inner
	// lowerVectorSelector is about to make, that the selector resolves to a
	// single Sum/Histogram scan — so augmentSelectorAttributes does not
	// re-derive that eligibility itself, it only widens the projection.
	// Every other selector lowering leaves this false, keeping their
	// emitted SQL byte-identical to before #1628.
	wantsTemporalityColumn bool

	// resourceBounds carries the operator-tunable cost ceilings for the
	// histogram resource-bound guards (histogram_merge_bound.go,
	// classic_bucket_window_bound.go and their siblings — cerberus issue
	// #2667). It is resolved from [LowerOpts.ResourceBounds] via
	// [ResourceBounds.withDefaults] at the SAME single lowering-entry seam
	// [lowerers] is resolved at ([Lower], [LowerAt], [LowerAtRange],
	// [LowerAtRangeOpts], [LowerMetadataRange]), so every ctx built by this
	// package's own entry points always carries a non-zero, safe value —
	// never the unset zero value, which would reject a merge as soon as it
	// does any work at all (see [ResourceBounds]'s own doc). A ctx derived
	// from an existing one via a plain struct copy (the `c := ctx; c.foo =
	// ...` pattern this file's own with* helpers use) inherits it for free.
	resourceBounds ResourceBounds

	// tagGroups is the boot-wired on/off switch for chopt.FeatureTSGridTagGroups
	// (cerberus issue #2750), resolved ONCE from [LowerOpts.TagGroups] at the
	// same lowering-entry seam resourceBounds is — every ctx this package's
	// entry points build carries a definite value, never an accidental
	// version/capability check inside the guard itself. Read only by
	// [guardNameDropCollision] (internal/promql/duplicate_labelset_guard.go):
	// when true, the guard's collapsing Aggregate groups on
	// timeSeriesTagsToGroup(Attributes) instead of the raw Attributes Map,
	// rehydrating via timeSeriesGroupToTags in a wrapping Project. The zero
	// value (false) reproduces the pre-#2750 Map-grouped shape byte-for-byte,
	// so every caller that does not opt in (every path but the deployed prom
	// handler, which threads chopt.EnabledSet's verdict from cmd/cerberus)
	// keeps the established SQL.
	tagGroups bool

	// throwDuplicateSeriesIf is the boot-wired on/off switch for
	// chopt.FeatureTSThrowDuplicateSeriesIf (cerberus issue #3038), resolved
	// ONCE from [LowerOpts.ThrowDuplicateSeriesIf] at the same lowering-entry
	// seam resourceBounds and tagGroups are. Read only by
	// [duplicateLabelsetGuardExpr] (lower.go), the single HAVING builder
	// shared by every duplicate-labelset name-drop guard site
	// (guardNameDropCollision and guardNameDropCollisionByTagGroup in
	// duplicate_labelset_guard.go, plus wrapDropNameCollisionGuard here in
	// lower.go): when true, the guard's HAVING calls
	// timeSeriesThrowDuplicateSeriesIf, which names the actual colliding
	// tags, instead of throwIf(uniqExact(MetricName) > 1, <static message>).
	// Independent of tagGroups — see chopt.FeatureTSThrowDuplicateSeriesIf's
	// own doc for why the two are deliberately separate gates. The zero
	// value (false) reproduces the pre-#3038 throwIf shape byte-for-byte, so
	// every caller that does not opt in keeps the established SQL.
	throwDuplicateSeriesIf bool

	// domain is what [fitInstantDomain] decided for the query: the time
	// shift of each node in a shifted region and the selectors that read
	// nothing. nil when the query was not fitted.
	domain *domainFit

	// request holds the query's own start and end, the instants `@ start()`
	// and `@ end()` name wherever they sit, once a subquery grid has
	// replaced start and end with its own steps ([lowerCtx.onGrid]). nil
	// means start and end are still the request's.
	request *[2]time.Time

	// shiftMillis is the time shift of the region being lowered: its
	// evaluation instants sit shiftMillis milliseconds after the instants
	// Prometheus evaluates it at. Every place an evaluation instant
	// becomes a value reads it through [lowerCtx.evalMillis].
	shiftMillis int64

	// isolatedEval is the state of the evaluator Prometheus runs the
	// lowered expression with, when the expression is the inner expression
	// of an isolated subquery ([lowerIsolatedSubquery]) rather than a
	// query: the fit judges its `@` pins by it.
	isolatedEval *promEval

	// rootFrame is the shift, in milliseconds, of the frame the lowered
	// expression reports its timestamps in: zero for a query, which
	// reports Prometheus's own, and the shift of the enclosing region for
	// the inner expression of an isolated subquery ([unshiftRoot]).
	rootFrame int64

	// rangeInstant reports that the lowering is the one instant of a range
	// evaluation — a range query whose start is its end, or a run of one
	// instant of a range split into runs ([lowerRangeInParts],
	// [lowerIsolatedSubquery]) — lowered as the instant query at that
	// instant ([lowerCtx.atRangeInstant]), whose rows name that instant as
	// their timestamp ([stampRangeInstant]). rangeInstantStep is that range
	// evaluation's step.
	rangeInstant     bool
	rangeInstantStep time.Duration
}

// atRangeInstant returns c lowered as an instant query when c is a range
// evaluation of one instant, and c unchanged otherwise. Prometheus
// evaluates a range of one instant exactly as the instant query at that
// instant, and reports its one step at that instant; the lowering does
// the same, so every operator sees the instant shape its operands
// produce, and [stampRangeInstant] names the instant on the root's rows.
func (c lowerCtx) atRangeInstant() lowerCtx {
	if !c.rangeMode() || !c.start.Equal(c.end) {
		return c
	}
	c.rangeInstantStep = c.step
	c.step = 0
	c.rangeInstant = true
	return c
}

// rangeInstantWindow returns rw, an instant window anchored at the
// evaluation instant, re-anchored on the one-step grid of the range
// evaluation of one instant c lowers ([lowerCtx.atRangeInstant]) — the
// window [applyStepGridFanout] builds for that range — or nil when c is no
// such evaluation or rw is pinned elsewhere by `@`. A range-window strategy
// that answers a query_range grid (a native timeSeries*ToGrid aggregate, the
// downsample tier) answers that one-step grid as well, so the range
// function keeps the strategy the range query reads it with.
func (c lowerCtx) rangeInstantWindow(rw *chplan.RangeWindow) *chplan.RangeWindow {
	if !c.rangeInstant || !rw.End.Equal(c.end) {
		return nil
	}
	grid := *rw
	grid.Start, grid.End = c.end.UTC(), c.end.UTC()
	grid.Step, grid.OuterRange = c.rangeInstantStep, 0
	return &grid
}

// rangeInstantStrategy reports whether picked, what a range-window strategy
// returned for grid (rangeInstantWindow), is a strategy's own answer to that
// one-step grid: a native timeSeries*ToGrid node, the native staleness
// resample, or the window routed to the downsample tier. The plain fan-out
// window is not — the instant shape answers it — and neither is a union of
// a native arm with a fan-out arm, whose fan-out arm a grid of one instant
// emits in the instant shape, so the two arms list different columns.
func rangeInstantStrategy(picked chplan.Node, grid *chplan.RangeWindow) bool {
	switch n := picked.(type) {
	case *chplan.RangeWindowGridNative, *chplan.RangeWindowStaleResample:
		return true
	case *chplan.RangeWindow:
		return n != grid && n.DownsampleTier
	}
	return false
}

// requestStart is the instant `@ start()` names: the query's start, which
// no subquery grid replaces (Prometheus's PreprocessExpr substitutes it
// throughout the query).
func (c lowerCtx) requestStart() time.Time {
	if c.request != nil {
		return c.request[0]
	}
	return c.start
}

// requestEnd is the instant `@ end()` names; see [lowerCtx.requestStart].
func (c lowerCtx) requestEnd() time.Time {
	if c.request != nil {
		return c.request[1]
	}
	return c.end
}

// onGrid returns a copy of c whose start, end and step are a grid's
// instead of the request's, keeping the request's start and end for
// `@ start()` and `@ end()`.
func (c lowerCtx) onGrid(start, end time.Time, step time.Duration) lowerCtx {
	if c.request == nil {
		c.request = &[2]time.Time{c.start, c.end}
	}
	c.start, c.end, c.step = start, end, step
	return c
}

// withSampleTimestamp returns a copy of c that asks the range-mode selector
// seam to publish the selected sample's own timestamp alongside the per-anchor
// value. Only the `timestamp(<vector-selector>)` lowering calls it.
func (c lowerCtx) withSampleTimestamp() lowerCtx {
	c.needSampleTimestamp = true
	return c
}

// withPinnedScalars returns a copy of c that binds a computed scalar
// argument once per statement instead of per evaluation step, for an
// embedding position whose ClickHouse form cannot accept a per-row
// expression. Callers document the position's constraint at the call
// site.
func (c lowerCtx) withPinnedScalars() lowerCtx {
	c.pinScalarsOnce = true
	return c
}

// withStepGridAnchor returns a copy of c whose computed scalar arguments
// key their per-step lookup off a StepGrid's own anchor column rather
// than off the canonical Sample timestamp column. Used by the lowerings
// that embed a scalar expression directly above a chplan.StepGrid, where
// the Sample timestamp column is what the projection is about to
// produce, not something it can read.
func (c lowerCtx) withStepGridAnchor() lowerCtx {
	c.scalarAnchorColumn = stepGridAnchorColumn
	return c
}

// stepColumn names the column holding the current evaluation step where a
// computed scalar argument lowered under c is embedded.
func (c lowerCtx) stepColumn(s schema.Metrics) string {
	if c.scalarAnchorColumn != "" {
		return c.scalarAnchorColumn
	}
	return s.TimestampColumn
}

// scalarsBindPerStep reports whether a computed scalar argument lowered
// under c must produce one value per evaluation step. Instant mode has a
// single evaluation, so the question only arises in range mode.
func (c lowerCtx) scalarsBindPerStep() bool {
	return c.step > 0 && !c.pinScalarsOnce
}

// withAttributesPreMerged returns a copy of c with attributesPreMerged
// set, used by the companion-union path whose arms merge resource
// attributes per-arm before the union collapses the column set.
func (c lowerCtx) withAttributesPreMerged() lowerCtx {
	out := c
	out.attributesPreMerged = true
	return out
}

// withInfoMetricSelector returns a copy of c with infoMetricSelector set,
// used by lowerInfoMetric to mark the synthetic selector it builds for
// info()'s info-metric (second-argument) side — see infoMetricSelector's
// doc comment for why that role exempts an exp-histogram-named selector
// from expHistogramSelectorRouting's hard rejection.
func (c lowerCtx) withInfoMetricSelector() lowerCtx {
	out := c
	out.infoMetricSelector = true
	return out
}

// withInfoArg returns a copy of c whose infoArg is the position of the
// second-argument selector of the info() call call, when it has one.
func (c lowerCtx) withInfoArg(call *parser.Call) lowerCtx {
	out := c
	out.infoArg = posrange.PositionRange{}
	if len(call.Args) > infoSelectorArg {
		out.infoArg = call.Args[infoSelectorArg].PositionRange()
	}
	return out
}

// withAbsencePresenceSelector returns a copy of c with
// absencePresenceSelector set, used by lowerAbsencePresenceSelector
// (absent.go) to mark the selector it builds for absent()'s/
// absent_over_time()'s UNPINNED `__name__` matcher case — see
// absencePresenceSelector's doc comment for why that role exempts an
// exp-histogram-matching selector from the regex-histogram union's
// missing bare arm.
func (c lowerCtx) withAbsencePresenceSelector() lowerCtx {
	out := c
	out.absencePresenceSelector = true
	return out
}

// rangeMode reports whether lowering carries a complete `query_range`
// evaluation window: a step AND both bounds. Every grid-driven shape —
// synthetic sources fanning across [start, end], matrix RangeWindow
// fan-out, the subquery anchor grid — is gated on all three being
// present, because a partial triple (a bare Lower(), an instant eval)
// has no grid to fan across and would take its window from a zero time.
func (c lowerCtx) rangeMode() bool {
	return c.step > 0 && !c.start.IsZero() && !c.end.IsZero()
}

// instantLookback aliases the single shared owner of the Prometheus
// staleness window, [qlcommon.InstantLookback]. See its doc comment
// for the full rationale and the list of consumers (#1470). It is the
// window a query reads when its request names no `lookback_delta`
// ([lowerCtx.lookback]).
const instantLookback = qlcommon.InstantLookback

// lookback is the staleness window every instant selection of the query
// reads: the request's `lookback_delta` (LowerOpts.LookbackDelta) when it
// is positive, [instantLookback] otherwise — reference Prometheus's
// newQuery falls back to its engine-wide default the same way.
func (c lowerCtx) lookback() time.Duration {
	if c.lookbackDelta > 0 {
		return c.lookbackDelta
	}
	return instantLookback
}

func anchorFromSelector(vs *parser.VectorSelector, ctx lowerCtx) (evalAnchor, error) {
	a := evalAnchor{Offset: vs.OriginalOffset}
	switch vs.StartOrEnd {
	case parser.START:
		if ctx.requestStart().IsZero() {
			return evalAnchor{}, fmt.Errorf("promql: `@ start()` modifier requires query range context (use LowerAt)")
		}
		a.setEnd(ctx.requestStart().UTC())
	case parser.END:
		if ctx.requestEnd().IsZero() {
			return evalAnchor{}, fmt.Errorf("promql: `@ end()` modifier requires query range context (use LowerAt)")
		}
		a.setEnd(ctx.requestEnd().UTC())
	case 0:
		// no start/end modifier; fall through to literal @ handling
	default:
		return evalAnchor{}, fmt.Errorf("promql: unexpected StartOrEnd token %v", vs.StartOrEnd)
	}
	if vs.Timestamp != nil {
		// Upstream stores @ as Unix milliseconds. A literal @<ts>
		// modifier takes precedence over start()/end() (they can't
		// both be set — the parser enforces that).
		a.setEnd(time.UnixMilli(*vs.Timestamp).UTC())
	}
	// No absolute @-pin: anchor the window to the query's eval instant
	// (ctx.end) so an instant /api/v1/query at time=T evaluates the
	// (T-range, T] window AT T — not at ClickHouse wall-clock now64(9).
	// EVERY range-vector lowering reaches the window anchor through this
	// one helper (matrix selector, sum_over_time / rate / increase / delta
	// / deriv, predict_linear, holt_winters, quantile_over_time,
	// histogram_quantile over-time, the bare-selector LWR staleness
	// window), so doing the back-fill HERE makes eval-instant anchoring
	// uniform and removes the per-caller duplication whose omission was the
	// rc.8 instant-window empty-hole bug: lowerRangeVectorCall + range_fns
	// left End zero, so emit rendered now64(9) and the window silently
	// became (serverNow-range, serverNow], ignoring time=T.
	//
	// Guarded on !a.anchored(): an @ / @start() / @end() / @<ts> pin (set
	// above) is preserved untouched. A genuinely context-free Lower() (no
	// eval range) leaves ctx.end zero, so the anchor stays unset and emit falls
	// back to now64(9) — the correct neutral anchor when there is no
	// requested eval instant. In range mode the per-step / broadcast paths
	// re-pin End to the grid anchor as before; writing ctx.end here first
	// is idempotent with that.
	if !a.anchored() && !ctx.end.IsZero() {
		a.setEnd(ctx.end.UTC())
	}
	return a, nil
}

// hasModifier reports whether vs has anything that affects the time
// anchor — `@`, `offset`, or `@ start()` / `@ end()`.
func hasModifier(vs *parser.VectorSelector) bool {
	return vs.Timestamp != nil || vs.OriginalOffset != 0 || vs.StartOrEnd != 0
}

// hasAbsoluteAt reports whether vs pins an ABSOLUTE evaluation anchor —
// `@<unix-ts>` (vs.Timestamp), `@ start()`, or `@ end()` (vs.StartOrEnd).
// A bare `offset <d>` (no `@`) does NOT count: `offset` is a relative
// shift applied against the surrounding query's eval time, so it remains
// per-step in range mode and the per-step LWR wrap stays correct.
//
// The signal drives the "fixed-anchor" OneRow + broadcast optimization in
// range mode: when this is true and ctx.step > 0, the same anchor value
// applies at every step grid point, so the SQL evaluates the LWR window
// ONCE and broadcasts the per-series result across the step grid via a
// CrossJoin instead of fanning the LWR window across N step anchors.
//
// Closes follow-up #2 from Pool-AK's per-step LWR rework (PR #347).
func hasAbsoluteAt(vs *parser.VectorSelector) bool {
	return vs.Timestamp != nil || vs.StartOrEnd != 0
}

// rangeGridShape classifies how a range-vector lowering must be shaped for
// the surrounding query's evaluation mode. Every range-vector lowering
// (`lowerRangeVectorCall`, predict_linear, holt_winters,
// quantile_over_time, absent_over_time) reaches the decision through
// [rangeGridShapeFor], so the pinned-vs-fanned rule has exactly one
// definition — the per-site copies of the `ctx.step > 0 && …` gate each
// omitted the pin check independently, which is how `@` came to be
// silently discarded on every path but `lowerRangeVectorCall`.
type rangeGridShape int

const (
	// gridSingleAnchor: one window at one anchor. An instant query, or a
	// context-free Lower() with no eval range at all — the window keeps
	// the anchor [anchorFromSelector] resolved and nothing re-anchors it.
	gridSingleAnchor rangeGridShape = iota
	// gridFanout: range mode, no absolute pin. Re-anchor the window onto
	// every step in [start, end] so each grid point emits its own window
	// value.
	gridFanout
	// gridBroadcast: range mode with an absolute `@` pin. Reference PromQL
	// evaluates the SAME pinned window [anchor-range, anchor] at EVERY
	// step. Most range functions can evaluate once and broadcast that value;
	// eval-sensitive functions such as predict_linear retain the pinned
	// input window but evaluate their result at each grid timestamp. Fanning
	// the membership window itself would overwrite the pin.
	gridBroadcast
)

// rangeGridShapeFor picks the grid shape for a range-vector lowering over
// vs under ctx. A bare `offset` does NOT force gridBroadcast: offset is a
// relative shift against each step's eval time, so it stays per-step and
// rides along on the fan-out via RangeWindow.Offset.
func rangeGridShapeFor(vs *parser.VectorSelector, ctx lowerCtx) rangeGridShape {
	if ctx.step <= 0 || ctx.start.IsZero() || ctx.end.IsZero() {
		return gridSingleAnchor
	}
	if hasAbsoluteAt(vs) {
		return gridBroadcast
	}
	return gridFanout
}

// applyStepGridFanout re-anchors rw onto the request's step grid. The
// emitter selects the per-anchor fan-out shape on OuterRange > 0 and then
// sub-pivots on Step, so both fields have to be set together — which is
// why this is one function rather than four assignments at each call
// site. Only valid for [gridFanout]: it overwrites rw.End, which is
// precisely what must NOT happen under an `@` pin.
func applyStepGridFanout(rw *chplan.RangeWindow, ctx lowerCtx) {
	rw.Start = ctx.start.UTC()
	rw.End = ctx.end.UTC()
	rw.Step = ctx.step
	rw.OuterRange = ctx.end.Sub(ctx.start)
}

// windowRightBoundExpr renders the right (eval-time) edge of a
// selector's window: `<anchor> [- <offset>]`. Shared by timeBoundExpr
// (the `<=` filter predicate) and the histogram window fold's
// extrapolation arithmetic (histogramExtrapolationFactorExpr), which both
// need the IDENTICAL expression for the window they read — building it
// twice would risk the filter's window and the extrapolation's window
// drifting apart.
//
// `a.Offset != 0` so a negative offset (Prom's forward-shift form,
// `metric offset -5m` evaluates at `t - (-5m) = t + 5m`) still emits the
// subtract — CH interval arithmetic flips the sign for us and renders
// `anchor - toIntervalNanosecond(-N)` as `anchor + N`.
func windowRightBoundExpr(a evalAnchor) chplan.Expr {
	base := anchorBaseExpr(a)
	if a.Offset == 0 {
		return base
	}
	return &chplan.Binary{
		Op:   chplan.OpSub,
		Left: base,
		Right: &chplan.FuncCall{
			Fn:   chplan.FnToIntervalNanosecond,
			Args: []chplan.Expr{&chplan.LitInt{V: a.Offset.Nanoseconds()}},
		},
	}
}

// timeBoundExpr builds `<col> <= <anchor>` for an instant-vector
// VectorSelector with `@` or `offset`. The anchor is `now64(9)` (or a
// chplan.TimeLiteral) optionally minus a nanosecond interval.
func timeBoundExpr(col string, a evalAnchor) chplan.Expr {
	return &chplan.Binary{
		Op:    chplan.OpLe,
		Left:  &chplan.ColumnRef{Name: col},
		Right: windowRightBoundExpr(a),
	}
}

// andInstantWindow ANDs the instant staleness window
// `(anchor - instantLookback, anchor]` onto pred, resolving the anchor
// from vs under ctx.
//
// It is the histogram-table counterpart of the predicate
// [wrapInstantLatestPerSeries] builds for plain selectors, and carries the
// same rule: a bare selector resolves to the newest sample per series
// WITHIN the staleness lookback, so the window needs BOTH edges. The upper
// bound alone lets a sample from arbitrarily far in the past satisfy a
// query whose series has long gone stale — reference PromQL returns no
// result there, cerberus would return a quantile over an hour-old
// histogram. The histogram lowerings reach the window through this one
// helper so the two edges cannot drift apart per call site.
func andInstantWindow(pred chplan.Expr, vs *parser.VectorSelector, col string, ctx lowerCtx) (chplan.Expr, error) {
	anchor, err := anchorFromSelector(vs, ctx)
	if err != nil {
		return nil, err
	}
	pred = andExpr(pred, timeBoundExpr(col, anchor))
	return andExpr(pred, stalenessLowerBoundExpr(col, anchor, ctx.lookback())), nil
}

// anchorBaseExpr returns the SQL expression for an `evalAnchor`'s
// reference time. An unset anchor renders as `now64(9)`; an absolute
// anchor renders as the canonical [chplan.TimeLiteral]. The Offset field is NOT applied here — callers compose the
// subtract themselves (timeBoundExpr applies an offset; the LWR
// staleness predicate composes its own offset+lookback delta).
func anchorBaseExpr(a evalAnchor) chplan.Expr {
	if !a.anchored() {
		return chplan.NowNano()
	}
	return chplan.TimeLiteral(a.End())
}
