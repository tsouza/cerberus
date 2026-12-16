package promql

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"

	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/cerbtrace"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/qlcommon"
	"github.com/tsouza/cerberus/internal/schema"
)

// tracer emits the `lower` pipeline-stage span for PromQL lowering.
var tracer = otel.Tracer("github.com/tsouza/cerberus/internal/promql")

// Lower turns a parsed PromQL expression into a chplan tree, using s for
// table and column name conventions.
//
// Supports: VectorSelector, MatrixSelector (only as a Call argument),
// range-vector Call (`rate` / `increase` / `delta` / `*_over_time`),
// instant-vector Call (`abs`, `sqrt`, `ln`, ...), AggregateExpr with
// `by (...)`, ParenExpr, BinaryExpr with scalar/vector arithmetic,
// SubqueryExpr (bare-vector, over range-vector calls, outer reducer
// over subquery). Nested subqueries reachable through the parser (e.g.
// `max_over_time(rate(m[1m])[5m:30s])[1h:5m]`,
// `sum_over_time(max_over_time(rate(m[5m])[10m:1m])[1h:5m])`) lower
// via the Call / ParenExpr / AggregateExpr intermediaries the parser
// requires between two `SubqueryExpr` nodes; direct
// `SubqueryExpr.Expr = *SubqueryExpr` is parser-impossible but
// `lowerSubqueryOverSubquery` handles it defensively.
// Classic-histogram `histogram_quantile(phi, <selector>)` is supported
// via lowerHistogramQuantile against the OTel-CH classic histogram
// table (BucketCounts × ExplicitBounds arrays).
func Lower(ctx context.Context, expr parser.Expr, s schema.Metrics) (chplan.Node, error) {
	_, span := tracer.Start(ctx, cerbtrace.SpanLower, trace.WithAttributes(cerbtrace.AttrQL.String("promql")))
	defer span.End()
	lctx := lowerCtx{
		lowerers:       RangeLowerers{}.withDefaults(),
		resourceBounds: DefaultResourceBounds().withDefaults(),
	}
	expr, err := preprocessQuery(expr, lctx.start, lctx.end, lctx.step)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}
	plan, err := lowerFitted(expr, s, lctx)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}
	span.SetAttributes(cerbtrace.AttrPlanNodeCount.Int(cerbtrace.CountNodes(plan)))
	return plan, nil
}

// LowerAt is the time-aware variant of [Lower] used by handlers that
// know the query's evaluation range (start / end). It threads those
// times through to the `@ start()` / `@ end()` modifier resolution so
// `metric @ start()` lowers against the request's start time instead
// of erroring out.
//
// For an instant query the API layer passes start == end == ts; for a
// query_range it passes the request's start / end.
//
// LowerAt is the instant-mode entry point — it leaves step at zero, so
// the synthetic-vector lowerings continue to emit a single `OneRow`
// row (the instant query produces a single sample at the eval ts).
// Range-mode callers use [LowerAtRange] to thread a step duration in
// so the same synthetic shapes materialise as a StepGrid fanned across
// the eval window.
func LowerAt(ctx context.Context, expr parser.Expr, s schema.Metrics, start, end time.Time) (chplan.Node, error) {
	return LowerAtRange(ctx, expr, s, start, end, 0)
}

// LowerAtRange is the range-mode variant of [LowerAt]: it threads the
// query_range step duration through to the lowering context so the
// no-driving-vector synthetic shapes (`time()`, `vector(N)`, zero-arg
// date fns, `absent(...)`) emit one row per step in `[start, end]`
// instead of a single row at the eval anchor.
//
// step == 0 is equivalent to [LowerAt] (instant mode); the lowering
// keeps the OneRow source so existing per-fixture SQL stays
// byte-stable. Callers that pass step > 0 MUST also pass non-zero
// start / end (the StepGrid emitter renders them as inline DateTime64
// literals).
func LowerAtRange(ctx context.Context, expr parser.Expr, s schema.Metrics, start, end time.Time, step time.Duration) (chplan.Node, error) {
	return LowerAtRangeOpts(ctx, expr, s, start, end, step, LowerOpts{})
}

// LowerOpts carries optional, per-request lowering knobs that are
// off-by-default. A zero LowerOpts reproduces [LowerAtRange]'s behaviour
// byte-for-byte, so every caller that doesn't opt in stays on the
// established lowering paths.
type LowerOpts struct {
	// Lowerers is the BOOT-WIRED polymorphic dispatch table for the
	// ClickHouse-native timeSeries*ToGrid family. cmd/cerberus builds it ONCE
	// at boot from the resolved chopt.EnabledSet (per-function: native rate and
	// native staleness are independent), wiring each field to a CONCRETE
	// strategy (the native impl with an embedded fan-out fallback, or the
	// fan-out impl directly), and threads it through the prom handler -> lang
	// adapter into here. The zero value (nil strategy fields) is the
	// "no caller opted in" sentinel, resolved to the all-fan-out table at the
	// lowering-entry seam, so a caller that does not opt in lowers
	// byte-identically to the pre-seam path. The per-query lowering dispatches
	// through this table as a plain interface method call — NO feature-flag /
	// version conditional AND NO nil/presence check; the only per-query
	// decisions are AST node-type and query-SHAPE eligibility, which live inside
	// each strategy. See [RangeLowerers].
	Lowerers RangeLowerers

	// Guards is the sink for the scalar-parameter domain checks lowering
	// cannot settle on its own — see [ScalarGuard]. A caller that can
	// execute a second statement before the main one (the query
	// handlers, through the engine) passes a non-nil pointer and gets
	// reference Prometheus's evaluation-time rejections; a caller that
	// only wants the plan (the spec harness, [Lower] and friends) leaves
	// it nil and no guard plan is built.
	Guards *[]ScalarGuard

	// Annotations is the sink for the warnings and infos reference
	// Prometheus attaches to the query's answer — see [Annotations]. A
	// caller that can return them and run the statement answering their
	// conditions (the query handlers, through the engine) passes a non-nil
	// pointer; every other caller leaves it nil and no annotation or
	// condition plan is built.
	Annotations *Annotations

	// Narrowing is the sink for the cheaper lowering a query split into
	// the float series and the native histograms of its unpinned
	// selectors answers through when its probe reads no row — see
	// [Narrowing]. Like Guards it is wired by the query path, which can run
	// the probe as a statement of its own; every other caller leaves it nil
	// and gets the split plan alone.
	Narrowing *Narrowing

	// ResourceBounds carries the operator-tunable cost ceilings for the
	// cross-series histogram-merge resource-bound guards (cerberus issue
	// #2667) — see [ResourceBounds]'s own doc. The zero value is resolved
	// to [DefaultResourceBounds] by [ResourceBounds.withDefaults] at this
	// options-carrying entry point, mirroring how a zero Lowerers resolves
	// to the all-fan-out table, so a caller that does not opt in (every
	// caller but the deployed prom handler, which threads the
	// CERBERUS_PROMQL_*_MAX_COST_UNITS-resolved value from cmd/cerberus)
	// keeps the shipped defaults.
	ResourceBounds ResourceBounds

	// TagGroups threads chopt.FeatureTSGridTagGroups's resolved verdict
	// (cerberus issue #2750) into the instant-mode duplicate-labelset guard
	// (internal/promql/duplicate_labelset_guard.go's guardNameDropCollision):
	// when true, its collapsing Aggregate groups on a
	// timeSeriesTagsToGroup(Attributes) UInt64 id instead of the raw
	// Attributes Map, rehydrating via timeSeriesGroupToTags in a wrapping
	// Project. The zero value (false) keeps the pre-#2750 Map-grouped SQL
	// byte-identical, mirroring every other feature-gated field on this
	// struct — every caller but the deployed prom handler (which threads
	// chopt.EnabledSet's verdict from cmd/cerberus) leaves it unset.
	TagGroups bool

	// ThrowDuplicateSeriesIf threads chopt.FeatureTSThrowDuplicateSeriesIf's
	// resolved verdict (cerberus issue #3038) into the duplicate-labelset
	// guard's shared HAVING builder, duplicateLabelsetGuardExpr: when true,
	// it emits timeSeriesThrowDuplicateSeriesIf (which names the actual
	// colliding tags) instead of throwIf(uniqExact(MetricName) > 1, <static
	// message>). The zero value (false) keeps the pre-#3038 throwIf SQL
	// byte-identical, mirroring TagGroups's own posture — every caller but
	// the deployed prom handler (which threads chopt.EnabledSet's verdict
	// from cmd/cerberus) leaves it unset. Independent of TagGroups: see
	// chopt.FeatureTSThrowDuplicateSeriesIf's own doc for why the two gates
	// are deliberately separate.
	ThrowDuplicateSeriesIf bool

	// LookbackDelta is the request's `lookback_delta`: the staleness window
	// every instant selection of the query reads, inside subqueries too, as
	// reference Prometheus's engine reads its per-query lookback. Zero or
	// negative selects the default window ([instantLookback]).
	LookbackDelta time.Duration
}

// LowerAtRangeOpts is the options-carrying variant of [LowerAtRange].
// The query_range handler adapters pass a populated LowerOpts so the
// experimental native-rate path can be enabled per deployment; every
// other caller uses [Lower] / [LowerAt] / [LowerAtRange] and gets the
// zero-options (default) behaviour.
func LowerAtRangeOpts(ctx context.Context, expr parser.Expr, s schema.Metrics, start, end time.Time, step time.Duration, opts LowerOpts) (chplan.Node, error) {
	_, span := tracer.Start(ctx, cerbtrace.SpanLower, trace.WithAttributes(cerbtrace.AttrQL.String("promql")))
	defer span.End()
	lctx := lowerCtx{
		start:                  start,
		end:                    end,
		step:                   step,
		lowerers:               opts.Lowerers.withDefaults(),
		guards:                 opts.Guards,
		annotations:            opts.Annotations,
		narrowing:              opts.Narrowing,
		resourceBounds:         opts.ResourceBounds.withDefaults(),
		tagGroups:              opts.TagGroups,
		throwDuplicateSeriesIf: opts.ThrowDuplicateSeriesIf,
		lookbackDelta:          opts.LookbackDelta,
		absentTables:           absentTablesFrom(ctx),
	}
	expr, err := preprocessQuery(expr, start, end, step)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}
	for _, a := range staticAnnotations(expr, start, end, step) {
		lctx.recordAnnotation(a)
	}
	plan, split, err := lowerRangeInParts(expr, s, lctx)
	if !split {
		plan, err = lowerFitted(expr, s, lctx)
	}
	if err != nil {
		span.RecordError(err)
		return nil, err
	}
	span.SetAttributes(cerbtrace.AttrPlanNodeCount.Int(cerbtrace.CountNodes(plan)))
	return plan, nil
}

// lowerFitted fits expr at ctx ([fitInstantDomain]) and lowers it. A range
// of one instant is lowered as the instant query at that instant
// ([lowerCtx.atRangeInstant]).
func lowerFitted(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	ctx = ctx.atRangeInstant()
	if ctx.narrowing == nil || ctx.storedBucketBounds != nil || ctx.foldStoredBucketBounds {
		return lowerFittedSplit(expr, s, ctx)
	}
	sites := &storedBucketBoundSites{}
	ctx.storedBucketBounds = sites
	plan, err := lowerFittedSplit(expr, s, ctx)
	if err != nil || len(sites.sites) == 0 || ctx.narrowing.Probe != nil {
		return plan, err
	}
	// The query gates some histogram_quantile argument on stored `le`
	// labels and has no other narrowing: offer the plan with every gated
	// argument folded, which the query path runs when no gate holds.
	foldCtx := ctx
	foldCtx.storedBucketBounds = nil
	foldCtx.foldStoredBucketBounds = true
	foldCtx.narrowing = nil
	var foldGuards []ScalarGuard
	if ctx.guards != nil {
		foldCtx.guards = &foldGuards
	}
	// The gated lowering already recorded the query's annotations; the
	// folded plan answers the same query, so its own are not kept.
	foldCtx.annotations = nil
	if fold, ferr := lowerFittedSplit(expr, s, foldCtx); ferr == nil {
		*ctx.narrowing = sites.narrowing(fold, foldGuards, s)
	}
	return plan, nil
}

// lowerFittedSplit is [lowerFitted] past its stored-`le` narrowing: expr
// lowered split into the float series and the native histograms of its
// unpinned selectors when it has any ([splitRegexExpHistogramSelectors]).
func lowerFittedSplit(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	split, parts := splitRegexExpHistogramSelectors(expr, s, ctx)
	if parts == nil {
		return lowerFittedOnce(expr, s, ctx)
	}
	return lowerSplitOrUnsplit(split, expr, parts, s, ctx)
}

// lowerFittedOnce is [lowerFitted] over expr as it stands.
func lowerFittedOnce(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	ctx = ctx.withTablelessSelectors(expr, s)
	fitted, domain, err := fitInstantDomain(expr, ctx)
	if err != nil {
		return nil, err
	}
	expr = fitted
	ctx = ctx.withDomain(domain)
	plan, err := lowerRoot(expr, s, ctx)
	if err != nil {
		return nil, err
	}
	if ctx.expHistogramParts != nil && ctx.narrowing != nil {
		ctx.expHistogramParts.probe = expHistogramSplitProbe(expr, s, ctx)
	}
	return stampDistinctSampleRows(plan), nil
}

// LowerMetadataRange lowers a bare metadata matcher (one match[] selector
// from /api/v1/series, /api/v1/labels, or /api/v1/label/<name>/values)
// over the FULL [start,end] request window.
//
// Reference Prometheus answers these metadata endpoints by enumerating
// every series/label/value with ANY sample anywhere in [start,end]. That
// is NOT the instant-query contract [LowerAt] implements: an instant
// lowering anchors a 5-minute LWR staleness window at `end` and collapses
// to the latest sample per series — which silently drops any series whose
// only sample sits earlier in the requested window (the rc.9 /series
// empty-window bug, and the same defect in /labels + /label/<name>/values
// once you account for late-arriving samples). LowerMetadataRange is the
// single chokepoint that gives all three endpoints the correct full-range
// window: the [metadataFullRange] flag routes the bare-selector path to
// [wrapMetadataFullRange], which emits a closed `Timestamp >= start AND
// Timestamp <= end` filter (a zero start/end omits that bound — whole-
// table scan, matching reference defaults) with NO staleness collapse.
// Every start and end is answered: a bound before 1900, where a parsed time
// string would clamp, compares Unix nanoseconds instead
// ([metadataWindowPredicate]).
func LowerMetadataRange(ctx context.Context, expr parser.Expr, s schema.Metrics, start, end time.Time) (chplan.Node, error) {
	_, span := tracer.Start(ctx, cerbtrace.SpanLower, trace.WithAttributes(cerbtrace.AttrQL.String("promql")))
	defer span.End()
	plan, err := lower(matchReplacementCharNames(expr), s, lowerCtx{
		start:             start,
		end:               end,
		metadataFullRange: true,
		absentTables:      absentTablesFrom(ctx),
		lowerers:          RangeLowerers{}.withDefaults(),
		resourceBounds:    DefaultResourceBounds().withDefaults(),
	})
	if err != nil {
		span.RecordError(err)
		return nil, err
	}
	plan = stampDistinctSampleRows(plan)
	span.SetAttributes(cerbtrace.AttrPlanNodeCount.Int(cerbtrace.CountNodes(plan)))
	return plan, nil
}

// lowerRoot lowers the ROOT of a query expression. It is [lower] plus
// [lowerHistogramNativeRoot]'s histogram-native dispatch table — see that
// function's own doc for what it recognises and why the distinction has
// to happen at a root rather than inside [lowerVectorSelector].
//
// Metadata lowering ([LowerMetadataRange]) deliberately does NOT route
// through here: it enumerates series and labels rather than evaluating an
// expression, consumes no Value column, and already has its own
// full-range bare-selector path.
func lowerRoot(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	plan, ok, err := lowerHistogramNativeRoot(expr, s, ctx)
	if !ok {
		plan, err = lower(expr, s, ctx)
	}
	if err != nil {
		return nil, err
	}
	if err := ctx.domain.checkBeyondRead(); err != nil {
		return nil, err
	}
	plan = stampRangeInstant(plan, s, ctx)
	if err := frameStorage(ctx.domain, append([]chplan.Node{plan}, ctx.guardPlans()...)...); err != nil {
		return nil, ctx.domain.unframedErr
	}
	return unshiftRoot(plan, expr, s, ctx), nil
}

// lowerHistogramNativeRoot is [lowerRoot]'s histogram-native dispatch
// table: the shapes over an exponential (native) histogram that return a
// HISTOGRAM-VALUED sample — a bare selector, `sum`/`avg`
// `[by/without] (<selector>)`, and histogram-valued range functions over
// a range-vector selector — plus scalar binary operations that preserve
// or drop that value and histogram-aware wrappers such as label_replace
// that preserve the payload. Their answers have a wire representation
// only when the histogram-valued shape (possibly under such a wrapper) is
// the whole query — or, since cerberus issue #2543, the whole INNER
// expression of a bare top-level subquery ([lowerHistogramNativeSubqueryInner],
// subquery.go): a subquery's inner is re-evaluated at every anchor of its
// own grid exactly the way a query's root is evaluated once, so the
// identical recognizer chain applies, just against a different grid.
//
// It is factored out of [lowerRoot] itself for exactly that reuse:
// lowerRoot was the sole caller until #2543, because `lower`'s
// `*parser.SubqueryExpr` case calls [lowerSubquery] directly and every
// `lowerSubqueryOver*` helper called its own generic lowering entry point
// (lowerVectorSelector / lowerBinary / lowerAggregate) unconditionally,
// never lowerRoot's table — so a subquery's inner never got the same
// chance a query's root always has. ok is false when expr matched none of
// the recognizers below; lowerRoot's caller falls through to [lower], and
// lowerHistogramNativeSubqueryInner's caller falls through to its own
// per-shape generic lowering, unchanged from before #2543.
//
// The distinction cannot be made inside [lowerVectorSelector], because the
// selector in `sum(m_exp_hist)` and the selector in `m_exp_hist` arrive
// there identically — same node, same instant-mode context. Most consumers
// PromQL can wrap around a selector (arithmetic, a range-vector function,
// every reducer other than `sum`) read a `Value`
// column that a histogram row does not publish, so answering the nested
// shape with a histogram projection would either fail in ClickHouse with
// code 47 or, worse, silently reduce the placeholder Value. Deciding
// here — where the absence of a parent is a fact rather than an
// inference — keeps every shape that has grown NO histogram-aware lowering
// on [expHistogramSelectorRouting]'s explicit rejection, and never widens
// the exemption by accident: a nested selector never reaches this function.
//
// This function's OWN body directly dispatches only
// [bareExpHistogramMatrixSelector] and [labelReplaceOverExpHistogram]
// before delegating the bulk of direct histogram-valued recognition to a
// single call into [lowerExpHistogramValuedShape] — that function, one
// recursion level below this one (and recursively from inside itself),
// is where [bareExpHistogramSelector], [sumOrAvgOverExpHistogram] and
// [rangeFnOverExpHistogram] actually live. Those three are ordered but
// not mutually exclusive in principle, and the order is arbitrary: they
// recognise disjoint root node types (a selector, an aggregation, a
// range-vector call), so none can shadow another. Histogram-preserving
// wrappers dispatch before them (within [lowerExpHistogramValuedShape]'s
// own table) because their operand is one of those payload shapes.
// the direct dispatch alone does not answer `sum(rate(...))` — which needs
// both reductions. [lowerExpHistogramValuedShape] (called just below, and
// recursively from inside itself) is what closes that gap:
// mergeableExpHistogramAggregate recognises a `sum`/`avg` wrapping ANY
// already-histogram-valued shape, not only a bare selector, so
// `sum(rate(m_exp_hist[5m]))` recurses into the `rate()` dispatch and feeds
// its result to [lowerExpHistogramSumOrAvgOverPlan] (issue #2296, closed by
// #2245). The scaling scalar-binop recognizer intentionally precedes the
// dropping recognizer so histogram / scalar keeps its value while scalar /
// histogram drops it. [expHistogramDroppingHistogramBinop] is the
// histogram/histogram sibling of that same drop path (cerberus issue
// #2277) — it never shadows [expHistogramHistogramBinop]'s own +/- merge
// above since the two recognisers key off disjoint operator sets.
// `and`/`or`/`unless` between two histogram-valued shapes (cerberus
// issue #2324) are recognised by [expHistogramSetOp], registered inside
// [lowerExpHistogramValuedShape] itself (histogram_native_set_op.go)
// rather than as its own direct dispatch here — unlike the drop path,
// its result composes: registering it there lets a set op nest under a
// further `sum`/`avg` ([mergeableExpHistogramAggregate]'s recursion) or
// chain with another set op (`a or b or c`) the same way
// [expHistogramHistogramBinop] already does for `+`/`-`.
// [expHistogramDroppingVectorBinop] is the THIRD leg of the same drop
// family (cerberus issue #2331): a float-VECTOR operand (as opposed to
// [expHistogramDroppingScalarBinop]'s compile-time scalar LITERAL)
// combined, vector-vector, with a histogram-valued operand via an
// arithmetic or comparison op reference doesn't answer with a value.
// It is disjoint from both siblings by construction — excluded from
// [expHistogramDroppingScalarBinop]'s shape because neither operand is a
// scalar literal, and from [expHistogramDroppingHistogramBinop]'s
// because at most one operand is histogram-valued — so ordering it last
// cannot shadow either.
// [expHistogramFloatVectorScalingBinop] is registered ahead of that drop
// leg (cerberus issue #2339): MUL (either operand order) and
// histogram-left DIV between a histogram-valued operand and a genuine
// float-VECTOR operand are reference's supported histogram-SCALING
// shapes — the row-by-row match a float-vector operand needs before
// [scaleHistogramProjection]'s per-bucket fold can apply, via
// [chplan.HistogramFloatVectorJoin]. Registering the scaling recognizer
// first mirrors [expHistogramScalarBinop]'s own precedence over
// [expHistogramDroppingScalarBinop] for the literal-scalar case: a
// scalable shape keeps its value rather than falling into a broader
// drop recognizer checked later.
//
// `or` between a float-valued operand and a histogram-valued operand
// (cerberus issue #2330) is the exactly-one-side sibling of that shape,
// recognised by [mixedExpHistogramSetOp] (histogram_native_mixed_or.go)
// — but registered as its OWN direct dispatch just below, not inside
// [lowerExpHistogramValuedShape]: unlike the both-histogram case, its
// result does not get the same GENERAL recursive reach. Each wrapper
// family that composes over a Mixed node therefore registers its own
// root-only recognizer in the dispatch list below — `sum`/`avg` first
// (cerberus issue #2346), then the families cerberus issue #2449 added,
// each in its own `histogram_native_mixed_or_*.go` file. That list is the
// authoritative set; it is deliberately not restated here, because a
// second copy is what goes stale when a family is added. A wrapper with no
// recognizer of its own falls through to internal/promql/binary.go's
// lowerVectorSetOp rejection, which is what
// test/rejection-parity/catalogue records for this site.
func lowerHistogramNativeRoot(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (chplan.Node, bool, error) {
	// A bare top-level range-vector selector over an exp-histogram
	// metric (`demo_latency_exp_hist[5m]`, cerberus issue #2548) —
	// checked first because a *parser.MatrixSelector is disjoint from
	// every other recognizer's AST node type below and, unlike a bare
	// VectorSelector, can never appear nested under a wrapper (see
	// [bareExpHistogramMatrixSelector]'s own doc for why).
	if ms, vs, ok := bareExpHistogramMatrixSelector(expr, s, ctx); ok {
		plan, err := lowerExpHistogramBareMatrix(ms, vs, s, ctx)
		return plan, true, err
	}
	if call, ok := labelReplaceOverExpHistogram(expr, s, ctx); ok {
		plan, err := lowerLabelReplaceOverExpHistogram(call, s, ctx)
		return plan, true, err
	}
	if plan, ok, err := lowerExpHistogramValuedShape(expr, s, ctx); ok {
		return plan, true, err
	}
	// `or` between a float-valued operand and a histogram-valued operand
	// (cerberus issue #2330), and every wrapper composition around that
	// same mixed shape (cerberus issues #2346/#2449) — see
	// [lowerMixedRelationFamily] for the dispatch and the per-recognizer
	// rationale.
	if plan, ok, err := lowerMixedRelationFamily(expr, s, ctx); ok {
		return plan, true, err
	}
	// sum_over_time() / avg_over_time() and last_over_time() /
	// first_over_time() over a bare exp-histogram selector used to have
	// their own direct dispatch entries here (cerberus issue #2480). As of
	// cerberus issue #2619 both are recognised inside
	// [lowerExpHistogramValuedShape] instead ([overTimeOverExpHistogram] /
	// [lastFirstOverExpHistogram], histogram_native_float_fn.go), which
	// this function already calls just above (the `plan, ok, err :=
	// lowerExpHistogramValuedShape(expr, s, ctx)` check) — a separate
	// entry re-testing the identical `expr` here would never fire, since
	// that earlier call already claims the shape. Moving the recognizers
	// there rather than duplicating them is what lets
	// [mergeableExpHistogramAggregate]'s recursive call reach them too, so
	// `sum(avg_over_time(m_exp_hist[5m]))` / `sum(last_over_time(
	// m_exp_hist[5m]))` compose the same way `sum(rate(m_exp_hist[5m]))`
	// already did.
	if shape, ok := resetsOrChangesOverExpHistogram(expr, s, ctx); ok {
		plan, err := lowerExpHistogramResetsOrChanges(shape, s, ctx)
		return plan, true, err
	}
	// count_over_time() / present_over_time() (cerberus issue #2480): the
	// window-counting sibling of sum_over_time / avg_over_time — see
	// histogram_native_count_present_over_time.go's own doc for why they
	// need a windowed COUNT rather than either the drop treatment
	// (rangeVectorFloatOnlyDropFuncs) or the fold treatment
	// (overTimeOverExpHistogram, now composed via
	// [lowerExpHistogramValuedShape] above) applies.
	if fn, ms, vs, ok := countPresentOverExpHistogram(expr, s, ctx); ok {
		plan, err := lowerCountPresentOverExpHistogram(fn, ms, vs, s, ctx)
		return plan, true, err
	}
	// ts_of_first_over_time() / ts_of_last_over_time() (cerberus issue
	// #2482): the timestamp-reporting siblings of last_over_time /
	// first_over_time (now composed via [lowerExpHistogramValuedShape]
	// above) — see histogram_native_ts_of_first_last_over_time.go's own
	// doc for why they need their own lowering (the output is a float
	// TIMESTAMP value with `__name__` DROPPED, not a preserved histogram
	// sample). [histogramNativeRangeVectorRetry] retries this same
	// recognizer for the NESTED case (cerberus issue #2619) — its output
	// is a plain float, not histogram-valued, so it does not belong in
	// [lowerExpHistogramValuedShape]'s producer chain the way its
	// histogram-preserving siblings do.
	if fn, ms, vs, ok := tsOfFirstLastOverExpHistogram(expr, s, ctx); ok {
		plan, err := lowerTsOfFirstLastOverExpHistogram(fn, ms, vs, s, ctx)
		return plan, true, err
	}
	// The SUBQUERY sibling of the five bare recognizers just above
	// (cerberus issue #2545): count_over_time / present_over_time /
	// last_over_time / first_over_time / resets / changes /
	// ts_of_first_over_time / ts_of_last_over_time wrapping a subquery
	// whose own inner already resolved histogram-native. Checked here,
	// ahead of the generic `lower()` dispatch that would otherwise reach
	// [lowerOuterRangeFnOverSubquery]'s explicit rejection for these eight
	// names too — see histogram_native_subquery_select.go's own doc for
	// the full function-by-function reference citation.
	if shape, ok := selectFnOverExpHistogramSubquery(expr, s, ctx); ok {
		plan, err := lowerSelectFnOverExpHistogramSubquery(shape, s, ctx)
		return plan, true, err
	}
	// count()/group() over a bare selector or any already histogram-valued
	// expression — see [lowerExpHistogramCountFamily]'s own doc; factored
	// out (cerberus issue #2549) so [lowerAggregate]'s generic fallback can
	// retry the identical shape when it is NESTED under a further wrapper,
	// rather than restating the two recognisers there.
	if plan, ok, err := lowerExpHistogramCountFamily(expr, s, ctx); ok {
		return plan, true, err
	}
	if agg, ok := countValuesOverExpHistogramValue(expr, s, ctx); ok {
		input, matched, err := lowerExpHistogramValuedShape(agg.Expr, s, ctx)
		if err != nil {
			return nil, true, err
		}
		if !matched {
			return nil, true, fmt.Errorf("promql: internal invariant violated: count_values input is not histogram-valued: %v", agg.Expr)
		}
		plan, err := lowerExpHistogramCountValuesOverPlan(agg, input, s, ctx)
		return plan, true, err
	}
	if agg, vs, ok := droppingAggregationOverExpHistogram(expr, s, ctx); ok {
		plan, err := lowerExpHistogramDroppingAggregation(agg, vs, s, ctx)
		return plan, true, err
	}
	if histSide, ok := expHistogramDroppingScalarBinop(expr, s, ctx); ok {
		plan, err := lowerExpHistogramScalarBinop(histSide, "", nil, s, ctx, droppingBinop(expr))
		return plan, true, err
	}
	if _, _, ok := expHistogramDroppingHistogramBinop(expr, s, ctx); ok {
		plan, err := lowerExpHistogramDroppingHistogramBinop(droppingBinop(expr), s, ctx)
		return plan, true, err
	}
	if histSide, floatSide, op, matching, ok := expHistogramFloatVectorScalingBinop(expr, s, ctx); ok {
		plan, err := lowerExpHistogramFloatVectorScalingBinop(histSide, floatSide, op, matching, s, ctx)
		return plan, true, err
	}
	if histSide, floatSide, ok := expHistogramDroppingVectorBinop(expr, s, ctx); ok {
		plan, err := lowerExpHistogramDroppingVectorBinop(droppingBinop(expr), histSide, floatSide, s, ctx)
		return plan, true, err
	}
	// A wrapper around a NESTED drop-family shape (cerberus issue #2528):
	// an aggregation of ANY operator, or label_replace/label_join, whose
	// own argument is itself one of the four drop shapes just above —
	// `sum(demo_latency_exp_hist + 0)`, `topk(3, ...)`, `count(...)`,
	// `label_replace(demo_latency_exp_hist + 0, ...)`. None of the four
	// direct dispatches above match here because THEY key off the whole
	// expression being a bare binop or a restricted aggregation-op set;
	// this composes those same recognisers one level down through
	// [lowerExpHistogramDroppingShape] (histogram_native_dropping_shape.go)
	// — the "drop" family's own reusable recogniser/lowering pair, the
	// sibling [lowerExpHistogramValuedShape] has had since the "preserve"
	// family's earliest fix. See that function's own doc for why its
	// result composes under further wrapping without needing a bespoke
	// recogniser per wrapper.
	if plan, ok, err := lowerExpHistogramDroppingShape(expr, s, ctx); ok {
		return plan, true, err
	}
	return nil, false, nil
}

// lowerMixedRelationFamily is the one dispatch for a mixed float/histogram
// `or` and every wrapper recognizer composed directly over one: the
// [lowerMixedExpHistogramFamily] table, then the two vector-vector
// comparison families. It runs wherever such an expression is lowered as a
// whole relation — the query root ([lowerHistogramNativeRoot]) and an
// operand of a vector set operator ([lowerVectorSetOpOperand]) — so a
// wrapper [isMixedRelationShape] reports as a mixed relation lowers the
// same way in both places. ok is false when no recognizer matched.
func lowerMixedRelationFamily(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (chplan.Node, bool, error) {
	if plan, ok, err := lowerMixedExpHistogramFamily(expr, s, ctx); ok {
		return plan, true, err
	}
	// Vector-vector `==`/`!=`/`<`/`<=`/`>`/`>=`, with or without `bool`,
	// where BOTH operands are themselves a mixed `or` — neither side a
	// scalar literal (cerberus issue #2449, the eighth wrapper family, and
	// the piece PR #2521's own vector-vector arithmetic pass named as its
	// next remaining scope). Checked here for the identical reason every
	// sibling recognizer above is: a mixed `or` operand never resolves as
	// purely histogram-valued, so nothing above this line can have
	// consumed the shape yet, and this recognizer's own scalar-literal
	// exclusion keeps it disjoint from
	// [comparisonOverMixedExpHistogramSetOp] just above (that one requires
	// exactly one side to fold to a scalar; this one requires neither side
	// to). histogram_native_mixed_or_vector_comparison.go has the
	// composition's own doc comment for the four-combination semantics
	// decision — notably, that reference's `bool` modifier does NOT keep
	// every matched pair regardless of type compatibility, contrary to
	// what the arithmetic pass's own header had assumed.
	if lhs, rhs, op, match, card, include, returnBool, ok := comparisonVectorVectorOverMixedExpHistogramSetOp(expr, s, ctx); ok {
		plan, err := lowerWithBespokeMixedOperandPolicy(mixedVectorComparisonFamily, mixedRootAdmission, func() (chplan.Node, error) {
			return lowerComparisonVectorVectorOverMixedExpHistogramSetOp(lhs, rhs, op, match, card, include, returnBool, s, ctx)
		})
		return plan, true, err
	}
	// `==`/`!=`/`<`/`<=`/`>`/`>=`, with or without `bool`, where exactly
	// ONE operand is a mixed `or` and the OTHER is an ordinary, non-mixed,
	// non-histogram-valued vector (cerberus issue #2449's tenth and final
	// wrapper family's comparison half). Checked here for the identical
	// reason its both-mixed sibling just above is, with the same
	// disjointness guarantee. histogram_native_mixed_or_vector_plain_comparison.go
	// has the composition's own doc comment.
	if mixedSetOp, plainExpr, mixedOnLeft, op, match, card, include, returnBool, ok := comparisonVectorPlainOverMixedExpHistogramSetOp(expr, s, ctx); ok {
		plan, err := lowerWithBespokeMixedOperandPolicy(mixedVectorComparisonFamily, mixedRootAdmission, func() (chplan.Node, error) {
			return lowerComparisonVectorPlainOverMixedExpHistogramSetOp(mixedSetOp, plainExpr, mixedOnLeft, op, match, card, include, returnBool, s, ctx)
		})
		return plan, true, err
	}
	return nil, false, nil
}

// lowerMixedExpHistogramFamily dispatches `or` between a float-valued
// operand and a histogram-valued operand (cerberus issue #2330 — the
// exactly-one-side sibling of [expHistogramSetOp]'s both-sides-histogram
// case [lowerExpHistogramValuedShape] handles) and every wrapper
// composition [lowerRoot] tries around that same mixed shape. Reached only
// through [lowerMixedRelationFamily] — from [lowerRoot], a vector set
// operator's operand and a mixed `or`'s float arm — never from inside
// [lowerExpHistogramValuedShape]'s own recursive dispatch table; see
// [mixedExpHistogramSetOp]'s doc comment for why. Split out of lowerRoot's
// own body (this function used to be eight sequential `if` blocks inline
// there) purely to keep that function's golangci-lint maintainability-index
// score over the repo's floor — the dispatch order and every recognizer's
// own rationale are unchanged from when they lived there.
func lowerMixedExpHistogramFamily(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (chplan.Node, bool, error) {
	if b, ok := mixedExpHistogramSetOp(expr, s, ctx); ok {
		plan, err := lowerWithBespokeMixedOperandPolicy(mixedLeafFamily, mixedRootAdmission, func() (chplan.Node, error) {
			return lowerMixedExpHistogramSetOp(b, s, ctx)
		})
		return plan, true, err
	}
	// `sum`/`avg` [by/without] wrapping that same mixed shape (cerberus
	// issue #2346 — the WHERE-recognized follow-on this file's own
	// [mixedExpHistogramSetOp] doc comment named as deliberately
	// unattempted). Checked right after the leaf case for the same
	// reason: [lowerExpHistogramValuedShape] (called before this
	// function, from lowerRoot) already tried and failed to resolve a
	// mixed `or` aggregand as purely histogram-valued, so nothing before
	// this function can have consumed the shape yet.
	if agg, b, ok := sumOrAvgOverMixedExpHistogramSetOp(expr, s, ctx); ok {
		plan, err := lowerWithBespokeMixedOperandPolicy(mixedSumAvgFamily, mixedRootAdmission, func() (chplan.Node, error) {
			return lowerSumOrAvgOverMixedExpHistogramSetOp(agg, b, s, ctx)
		})
		return plan, true, err
	}
	// `sum`/`avg` [by/without] wrapping a FOLD-family range function
	// (rate/increase/delta/irate/idelta/sum_over_time/avg_over_time) over a
	// SUBQUERY whose own inner is that same mixed shape (cerberus issue
	// #3265 Part 2 — `sum(rate((a or b)[range:step]))`). Checked right after
	// the non-subquery case for the identical reason: neither
	// [lowerExpHistogramValuedShape] nor [rangeFnOverExpHistogramSubquery]
	// (which requires a PURELY histogram-valued subquery inner) can have
	// resolved this shape, so nothing above this line has consumed it yet.
	// histogram_native_mixed_or_subquery_outer_aggregate_fold.go has the
	// composition's own doc comment for why this needs its own machinery
	// distinct from this package's other subquery/aggregate composers.
	if agg, sub, windowFn, b, ok := sumOrAvgOverMixedOrSubqueryFoldFn(expr, s, ctx); ok {
		plan, err := lowerWithBespokeMixedOperandPolicy(mixedSubqueryFamily, mixedRootAdmission, func() (chplan.Node, error) {
			return lowerSumOrAvgOverMixedOrSubqueryFoldFn(agg, sub, windowFn, b, s, ctx)
		})
		return plan, true, err
	}
	// `count`/`group` [by/without] wrapping that same mixed shape
	// (cerberus issue #2595 — the sum/avg composition's own sibling this
	// function's earlier doc comment named as deliberately unattempted).
	// Checked right after sum/avg for the same reason: a mixed `or`
	// aggregand never resolves as purely histogram-valued, so nothing
	// before this function can have consumed the shape yet.
	// histogram_native_mixed_or_aggregate_presence.go has the
	// composition's own doc comment for why these two ops need no
	// histogram-side branch at all, unlike sum/avg.
	if agg, b, ok := countOrGroupOverMixedExpHistogramSetOp(expr, s, ctx); ok {
		plan, err := lowerCountOrGroupOverMixedExpHistogramSetOp(agg, b, s, ctx)
		return plan, true, err
	}
	// `min`/`max`/`stddev`/`stdvar` [by/without] wrapping that same mixed
	// shape (cerberus issue #2595's second sibling family). Checked here
	// for the identical reason: a mixed `or` aggregand never resolves as
	// purely histogram-valued, so nothing above this line can have
	// consumed the shape yet. histogram_native_mixed_or_aggregate_float_
	// only.go has the composition's own doc comment for why these four
	// ops reduce over the float arm alone, with no histogram branch or
	// recombine.
	if agg, b, ok := floatOnlyAggOverMixedExpHistogramSetOp(expr, s, ctx); ok {
		plan, err := lowerWithBespokeMixedOperandPolicy(mixedFloatAggregateFamily, mixedRootAdmission, func() (chplan.Node, error) {
			return lowerFloatOnlyAggOverMixedExpHistogramSetOp(agg, b, s, ctx)
		})
		return plan, true, err
	}
	// `topk`/`bottomk` [by/without] wrapping that same mixed shape
	// (cerberus issue #2600, the last of #2595's three siblings). Checked
	// here for the identical reason: a mixed `or` aggregand never
	// resolves as purely histogram-valued, so nothing above this line can
	// have consumed the shape yet. histogram_native_mixed_or_aggregate_
	// topk.go has the composition's own doc comment for why the
	// shadow-resolved float arm alone, with no histogram branch, already
	// answers reference's per-sample "drop every histogram row from
	// K-selection" rule.
	if agg, b, ok := topKOverMixedExpHistogramSetOp(expr, s, ctx); ok {
		plan, err := lowerTopKOverMixedExpHistogramSetOp(agg, b, s, ctx)
		return plan, true, err
	}
	// `count_values` wrapping that same mixed shape (cerberus issue
	// #2595's third and last sibling family). Checked here for the
	// identical reason: a mixed `or` aggregand never resolves as purely
	// histogram-valued, so nothing above this line can have consumed the
	// shape yet. histogram_native_mixed_or_aggregate_count_values.go has
	// the composition's own doc comment for why the two arms' stringified
	// values can never collide, so a plain union suffices.
	if agg, b, ok := countValuesOverMixedExpHistogramSetOp(expr, s, ctx); ok {
		plan, err := lowerWithBespokeMixedOperandPolicy(mixedCountValuesFamily, mixedRootAdmission, func() (chplan.Node, error) {
			return lowerCountValuesOverMixedExpHistogramSetOp(agg, b, s, ctx)
		})
		return plan, true, err
	}
	// `label_replace`/`label_join` wrapping that same mixed shape (cerberus
	// issue #2449 — the generic-forwarder follow-on to #2346's sum/avg
	// composition just above). Checked here for the identical reason: a
	// mixed `or` argument never resolves as purely histogram-valued, so
	// nothing above this line can have consumed the shape yet.
	// histogram_native_mixed_or_label.go has the composition's own doc
	// comment for why it needs no bespoke reduction the way sum/avg did.
	if call, b, ok := labelCallOverMixedExpHistogramSetOp(expr, s, ctx); ok {
		plan, err := lowerLabelCallOverMixedExpHistogramSetOp(call, b, s, ctx)
		return plan, true, err
	}
	// Direct mixed math uses the same kernels as ordinary inputs. The adapter
	// validates root admission before eagerly preparing the union, preserving
	// operand-before-bound errors and the direct canonical output boundary.
	if call, b, ok := mathCallOverMixedExpHistogramSetOp(expr, s, ctx); ok {
		plan, err := lowerMathCallOverMixedExpHistogramSetOp(call, b, s, ctx)
		return plan, true, err
	}
	// Scalar `*` / histogram-left `/` wrapping that same mixed shape
	// (cerberus issue #2449 — the sixth wrapper family, and the piece
	// histogram_native_mixed_or_arithmetic.go's own header explicitly
	// named as out of ITS scope because these two ops SCALE the
	// histogram-shaped rows rather than dropping them). Checked ahead of
	// the drop-family recognizer lowerRoot tries just below this
	// function, mirroring [expHistogramScalarBinop]'s own precedence over
	// [expHistogramDroppingScalarBinop] for the bare-histogram case: a
	// scalable shape keeps its value rather than falling into the
	// broader drop recognizer. histogram_native_mixed_or_scale.go has the
	// composition's own doc comment for why no discriminator-keyed
	// chplan.Case is needed to scale both arms safely.
	if b, op, scalar, scalarOnLeft, ok := mulOrDivScaleOverMixedExpHistogramSetOp(expr, s, ctx); ok {
		plan, err := lowerWithBespokeMixedOperandPolicy(mixedScaleFamily, mixedRootAdmission, func() (chplan.Node, error) {
			return lowerMulOrDivScaleOverMixedExpHistogramSetOpExpr(b, op, scalar, scalarOnLeft, s, ctx)
		})
		return plan, true, err
	}
	// A scalar arithmetic binop (`+`, `-`, `*`, `/`, `%`, `^`, `atan2`)
	// wrapping that same mixed shape (cerberus issue #2449 — the fourth
	// wrapper family, and the issue's own originally-named example,
	// `(a or b) + 1`). Checked here for the identical reason: a mixed
	// `or` argument never resolves as purely histogram-valued, so
	// nothing above this line can have consumed the shape yet.
	// histogram_native_mixed_or_arithmetic.go has the composition's own
	// doc comment for why only the DROP-family ops (not MUL / histogram-
	// left DIV, and not comparisons) are recognised here.
	// A trim operator (`</`, `>/`) with a scalar point wrapping that same
	// mixed shape: the histogram rows are trimmed and the float rows
	// dropped (histogram_native_trim.go). Checked ahead of the drop-family
	// recognizers for the same reason as the scale family above.
	if setOp, trim, ok := trimOverMixedExpHistogramSetOp(expr, s, ctx); ok {
		plan, err := lowerWithBespokeMixedOperandPolicy(mixedTrimFamily, mixedRootAdmission, func() (chplan.Node, error) {
			return lowerTrimOverMixedExpHistogramSetOp(setOp, trim, s, ctx)
		})
		return plan, true, err
	}
	if b, op, scalar, scalarOnLeft, ok := arithmeticOverMixedExpHistogramSetOp(expr, s, ctx); ok {
		plan, err := lowerArithmeticOverMixedExpHistogramSetOp(b, op, scalar, scalarOnLeft, s, ctx)
		return plan, true, err
	}
	// A scalar comparison binop (`==`, `!=`, `<`, `<=`, `>`, `>=`, with or
	// without `bool`) wrapping that same mixed shape (cerberus issue
	// #2449 — the fifth wrapper family, and the shape the arithmetic
	// composition just above deliberately left unattempted because a
	// comparison lowers through a structurally different Filter /
	// bool-Project shape). Checked here for the identical reason: a mixed
	// `or` argument never resolves as purely histogram-valued, so nothing
	// above this line can have consumed the shape yet.
	// histogram_native_mixed_or_comparison.go has the composition's own
	// doc comment for why every comparison op drops the histogram side
	// unconditionally, regardless of `bool`.
	if b, op, scalar, scalarOnLeft, returnBool, ok := comparisonOverMixedExpHistogramSetOp(expr, s, ctx); ok {
		plan, err := lowerUnderMixedOperandPolicy(mixedComparisonFamily, mixedRootAdmission, mixedFloatOnly, func() (chplan.Node, error) {
			return lowerComparisonOverMixedExpHistogramSetOpExpr(b, op, scalar, scalarOnLeft, returnBool, s, ctx)
		})
		return plan, true, err
	}
	// Vector-vector `+`/`-`/`*`/`/` where BOTH operands are themselves a
	// mixed `or` — neither side a scalar literal (cerberus issue #2449,
	// the seventh wrapper family and the piece every prior pass on this
	// issue named as its own remaining scope: the discriminator-keyed
	// `chplan.Case`/CH `if()` mechanism the issue itself asked for).
	// Checked here for the identical reason every sibling recognizer
	// above is: a mixed `or` operand never resolves as purely
	// histogram-valued, so nothing above this line can have consumed the
	// shape yet, and this recognizer's own scalar-literal exclusion keeps
	// it disjoint from [arithmeticOverMixedExpHistogramSetOp] /
	// [mulOrDivScaleOverMixedExpHistogramSetOp] just above (each requires
	// exactly one side to fold to a scalar; this one requires neither
	// side to). histogram_native_mixed_or_vector_arithmetic.go has the
	// composition's own doc comment for the four-combination semantics
	// decision, including the histogram,histogram `+`/`-` merge
	// ([lowerMixedVVAdditiveArithmetic]), and group_left()/group_right()
	// support (cerberus issue #2449's ninth wrapper family).
	if lhs, rhs, op, match, card, include, ok := vectorVectorArithmeticOverMixedExpHistogramSetOp(expr, s, ctx); ok {
		plan, err := lowerWithBespokeMixedOperandPolicy(mixedVectorArithmeticFamily, mixedRootAdmission, func() (chplan.Node, error) {
			return lowerVectorVectorArithmeticOverMixedExpHistogramSetOp(lhs, rhs, op, match, card, include, s, ctx)
		})
		return plan, true, err
	}
	// Vector-vector `+`/`-`/`*`/`/`/`^`/`%`/`atan2` where exactly ONE
	// operand is a mixed `or` and the OTHER is an ordinary, non-mixed,
	// non-histogram-valued vector (cerberus issue #2449 — the tenth and
	// final wrapper family, e.g. `(a or b) * demo_num_cpus`). Checked
	// after the both-mixed recognizer just above so a both-mixed pair
	// always resolves there first; this recognizer's own disjointness
	// check (`lhsOk == rhsOk` rejects) keeps the two mutually exclusive
	// regardless of order. histogram_native_mixed_or_vector_plain_arithmetic.go
	// has the composition's own doc comment for why the plain side is
	// simply the degenerate always-float-discriminator case of the
	// existing four-combination fold, needing no new fold logic at all.
	if mixedSetOp, plainExpr, mixedOnLeft, op, match, card, include, ok := vectorPlainArithmeticOverMixedExpHistogramSetOp(expr, s, ctx); ok {
		plan, err := lowerWithBespokeMixedOperandPolicy(mixedVectorArithmeticFamily, mixedRootAdmission, func() (chplan.Node, error) {
			return lowerVectorPlainArithmeticOverMixedExpHistogramSetOp(mixedSetOp, plainExpr, mixedOnLeft, op, match, card, include, s, ctx)
		})
		return plan, true, err
	}
	return nil, false, nil
}

// lower lowers expr, every scan of whose selectors reads only the rows
// Prometheus's storage read hands them ([domainFit.boundReads]).
func lower(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (plan chplan.Node, err error) {
	defer func() {
		if err == nil {
			if err = ctx.domain.boundReads(expr, plan); err != nil {
				plan = nil
			}
		}
	}()
	ctx = ctx.atNode(expr)
	switch e := expr.(type) {
	case *parser.VectorSelector:
		return lowerVectorSelector(e, s, ctx)
	case *parser.Call:
		return lowerCall(e, s, ctx)
	case *parser.AggregateExpr:
		return lowerAggregate(e, s, ctx)
	case *parser.ParenExpr:
		return lower(e.Expr, s, ctx)
	case *parser.BinaryExpr:
		return lowerBinary(e, s, ctx)
	case *parser.SubqueryExpr:
		plan, err := lowerSubquery(e, s, ctx)
		if err != nil {
			return nil, err
		}
		// Instant bare subquery (no outer range-vector fn wrapping it): bound
		// the inner scan to the eval window, the same way
		// lowerOuterRangeFnOverSubquery does for `<fn>(<subquery>)`. Bare
		// subqueries route here, not through that path, so without this
		// `rate(m[5m])[90d:1s]` / `up[5m:1m]` on /api/v1/query read FULL
		// RETENTION (#1109 GAP-2 axis-1, bare shape). Gated on instant
		// (step == 0); range mode widens via widenSubquerySpine inside
		// lowerOuterRangeFnOverSubquery and never reaches a bare top-level
		// subquery (a range query over a matrix-typed expr is rejected upstream).
		if ctx.step == 0 {
			if a, aerr := subqueryAnchor(e, ctx); aerr == nil && a.anchored() {
				widenSubquerySpine(plan, a.End().Add(-e.Range), a.End())
			}
		}
		// A bare subquery is a raw range vector — no reducer, so no
		// `dropName` — and must report each series' own `__name__`.
		// Widening runs first: it walks RangeWindow spines and would not
		// see past the canonical Project wrapBareSubqueryName adds.
		return wrapBareSubqueryName(plan, s), nil
	case *parser.MatrixSelector:
		return lowerMatrixSelector(e, s, ctx)
	case *parser.UnaryExpr:
		return lowerUnary(e, s, ctx)
	case *parser.NumberLiteral:
		// A scalar root, or `range()` / `step()` folded by
		// [preprocessQuery]: one sample per evaluation instant.
		return syntheticScalarVector(&chplan.LitFloat{V: e.Val}, nil, s, ctx), nil
	default:
		return nil, fmt.Errorf("promql: unsupported expression %T", expr)
	}
}

// stripSelectorModifierForRangeVector returns a copy of vs with its `@` /
// `offset` modifiers cleared and a copy of ctx with inRangeVector set. Every
// range-vector-consuming lowering path (rate / *_over_time, subqueries, the
// RangeWindow wrappers) applies this same prep before recursing into
// lowerVectorSelector: the caller's own window bound owns the selector's
// timing instead of a duplicate modifier-derived predicate, and
// inRangeVector suppresses the bare-selector LWR wrap so every in-window
// sample survives.
func stripSelectorModifierForRangeVector(vs *parser.VectorSelector, ctx lowerCtx) (parser.VectorSelector, lowerCtx) {
	vsNoMod := *vs
	vsNoMod.Timestamp = nil
	vsNoMod.OriginalOffset = 0
	vsNoMod.Offset = 0
	vsNoMod.StartOrEnd = 0
	rangeCtx := ctx
	rangeCtx.inRangeVector = true
	return vsNoMod, rangeCtx
}

// lowerMatrixSelector handles a TOP-LEVEL range-vector selector —
// `up[5m]` sent to /api/v1/query. Reference Prometheus answers these
// with resultType "matrix": every RAW sample in `(eval − range, eval]`
// per series, original timestamps preserved (no per-step alignment, no
// staleness lookback). The lowering is therefore the bare selector
// path with the LWR collapse suppressed plus the window bound — the
// canonical 4-column row shape carries the per-sample timestamps the
// handler's instant-matrix pivot groups on.
//
// MatrixSelector in ARGUMENT position (`rate(up[5m])`) never reaches
// here — lowerCall routes it into the range-vector machinery first.
// On /api/v1/query_range the handler rejects matrix-typed expressions
// before lowering (mirroring upstream's "invalid expression type"
// guard), so this path is instant-only by construction.
func lowerMatrixSelector(ms *parser.MatrixSelector, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	vs, ok := ms.VectorSelector.(*parser.VectorSelector)
	if !ok {
		return nil, fmt.Errorf("promql: matrix selector's inner must be a VectorSelector, got %T", ms.VectorSelector)
	}
	anchor, err := anchorFromSelector(vs, ctx)
	if err != nil {
		return nil, err
	}
	if !anchor.anchored() && !ctx.end.IsZero() {
		anchor.setEnd(ctx.end.UTC())
	}

	// Strip the modifier — the window bound below carries the anchor;
	// inRangeVector suppresses the LWR wrap so every in-window sample
	// survives.
	vsNoMod, rangeCtx := stripSelectorModifierForRangeVector(vs, ctx)
	inner, err := lowerVectorSelector(&vsNoMod, s, rangeCtx)
	if err != nil {
		return nil, err
	}

	// (anchor − range, anchor] window — left-open / right-closed, the
	// PromQL range-selector contract.
	pred := &chplan.Binary{
		Op:    chplan.OpAnd,
		Left:  timeBoundExpr(s.TimestampColumn, anchor),
		Right: stalenessLowerBoundExpr(s.TimestampColumn, anchor, ms.Range),
	}
	// Project the canonical 4-column Sample shape explicitly (the bare
	// Filter-over-Scan would emit `SELECT *`, dragging every physical
	// table column onto the wire). Matrix selectors PRESERVE
	// `__name__` — the samples are raw, not derived.
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: &chplan.Filter{Input: inner, Predicate: pred},
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: s.MetricNameColumn}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
		},
	}, nil
}

// lowerHistogramSelectorInput builds the selector's input subtree for the
// classic-histogram companion (`_count` / `_sum`) and `_bucket` fan-out
// paths, returning the (possibly wrapped) input node, the residual
// predicate the LWR / range-vector wrapper must still apply, and whether
// the wrap already folded the resource-attribute merge into its
// Attributes projection (`attributesPreMerged`).
//
// For the bare-selector path (neither bucketSuffixed nor
// companionValueColumn set) the input is the raw scan, pred is returned
// unchanged, and attributesPreMerged is false — the caller merges
// resource attributes at the selector seam.
//
//   - `_bucket` (bucketSuffixed != ""): the scan-side filter feeds into
//     the fan-out Project, which applies any `le=<bound>` matcher to each
//     row's synthesised bucket bounds before arrayJoin expands them
//     ([keepBucketPairs]). `pred` is baked into the fan-out's input Filter
//     and returned nil so the downstream wrapper doesn't re-apply it.
//   - `_count` / `_sum` (companionValueColumn != ""): wrap the scan in the
//     companion Project that aliases the source Count / Sum column as
//     `Value`. pred passes through to the downstream wrapper.
//
// Both companion paths set attributesPreMerged=true because their
// canonical-quadruple output drops the raw ResourceAttributes and
// dedicated (ServiceName) columns — so the merge AND the dedicated-column
// overlay must both be folded in per-arm (they are, via
// [selectorLabelProjections]) rather than stacked above the union.
func lowerHistogramSelectorInput(
	scan *chplan.Scan,
	pred chplan.Expr,
	bucketSuffixed string,
	bucketLeMatchers []*labels.Matcher,
	companionValueColumn string,
	s schema.Metrics,
	cat *metadataCatalog,
	mode staleMarkerMode,
	layout staleLayoutWindow,
) (chplan.Node, chplan.Expr, bool) {
	switch {
	case bucketSuffixed != "":
		var fanInput chplan.Node = scan
		if pred = withStaleMarkerDrop(pred, mode, s); pred != nil {
			fanInput = &chplan.Filter{Input: scan, Predicate: pred}
		}
		return wrapHistogramBucketFanout(fanInput, bucketSuffixed, bucketLeMatchers, s, cat, mode, layout), nil, true
	case companionValueColumn != "":
		return wrapHistogramCompanionProject(scan, companionValueColumn, s, cat, mode), pred, true
	}
	return scan, withStaleMarkerDrop(pred, mode, s), false
}

// expHistogramSelectorRouting resolves how lowerVectorSelector should
// handle a selector that names (or companion-suffixes) an exp-histogram
// metric — split out of lowerVectorSelector's if/else chain to keep that
// function's cyclomatic complexity in check (see #1704).
//
// ok is false when metricName has nothing to do with an exp-histogram
// metric at all, and the caller's existing classic-histogram / bucket
// handling applies unchanged.
//
// When ok is true and err is nil, the `_count` / `_sum` companion suffix
// is in play: the OTel-CH exp-histogram exporter writes Count/Sum as
// columns on a single row keyed by the bare `<base>_exp_hist` name, the
// same companion convention the classic-histogram path serves — just
// reading from ExpHistogramTable instead of HistogramTable. Unlike the
// classic case there is no hostmetrics/standalone-gauge name collision to
// fan across: `_exp_hist` is cerberus's own synthetic marker suffix, not
// an upstream naming convention any other emitter could produce, so this
// is always a single-arm projection (the caller never routes it through
// the multi-table companion union).
//
// When ok is true and err is non-nil, every other shape over a pinned
// exp-histogram selector — one wrapped in
// resets()/changes()/min()/arithmetic/etc. — has no scalar
// Value column to read: the exp-histogram row shape (Sum/Count/Scale/
// PositiveCounts/NegativeCounts) is disjoint from the Sample contract
// these functions reduce over. histogram_quantile()/histogram_count()/
// histogram_sum() detect this shape themselves before ever reaching
// lowerVectorSelector (see their own s.IsExpHistogramMetric checks), and
// the companion arm above is the one column-backed exception — so any
// selector that reaches here is a shape none of those paths recognise.
// err rejects it explicitly rather than silently matching zero rows
// against the Gauge/Sum tables.
//
// Three shapes no longer reach here at all: a BARE selector, `sum` or
// `avg` `[by/without] (<selector>)`, and `rate`/`increase` over a
// range-vector selector. All three return a histogram-valued sample, which [lowerRoot]
// answers with a chplan.HistogramProjection before the recursive descent
// that leads to lowerVectorSelector ever starts. That is the whole of the
// narrowing — the selector nested under anything ELSE still arrives here
// and is still rejected unless that consumer explicitly drops histogram
// samples, as the float-only functions do. Each histogram-valued shape earns
// its exemption by not reading a Value:
// `sum()` adds the bucket ladders themselves (`avg()` divides that sum
// by the group's member count), and `rate`/`increase` difference them
// across time. `sum(rate(...))`, which stacks the two
// reductions, is answered by neither and still arrives here.
//
// Metadata enumeration (/series, /labels — ctx.metadataFullRange) is
// exempted: it doesn't consume a Value column, only MetricName +
// Attributes, so a hard error there would break legitimate series/label
// discovery for a real metric. It still resolves against Gauge/Sum like
// before this function existed — the exp-histogram table can't join that
// merge() fan-out (disjoint row shape, see TablesForUnknownName) — a
// separate, already-documented gap this function doesn't newly introduce.
//
// info()'s second-argument (info-metric) selector is likewise exempted
// (ctx.infoMetricSelector — cerberus issue #2574): unlike metadata
// enumeration it DOES need real Attributes data from the exp-histogram
// table (the identity-label join reads them), so it routes to
// ExpHistogramTable rather than falling back to Gauge/Sum. It reuses the
// `_count`/`_sum` companion machinery with an arbitrary real column
// (CountColumn) standing in for Value — chplan.InfoJoin never reads the
// info side's Value for real (see its own doc comment), so which column
// backs the placeholder is immaterial, only that lowerVectorSelector's
// ordinary Sample-shape / LWR pipeline has something to project.
func expHistogramSelectorRouting(metricName string, s schema.Metrics, ctx lowerCtx, matchers []*labels.Matcher) (tables []string, newMatchers []*labels.Matcher, companionValueColumn, companionBare string, ok bool, err error) {
	if bare, col, hasCompanion := s.HistogramCompanionColumn(metricName); hasCompanion && s.IsExpHistogramMetric(bare) && s.ExpHistogramTable != "" {
		return []string{s.ExpHistogramTable}, rewriteMetricName(matchers, bare), col, bare, true, nil
	}
	if s.IsExpHistogramMetric(metricName) && ctx.infoMetricSelector && s.ExpHistogramTable != "" {
		return []string{s.ExpHistogramTable}, matchers, s.CountColumn, metricName, true, nil
	}
	if s.IsExpHistogramMetric(metricName) && !ctx.metadataFullRange {
		return nil, nil, "", "", true, fmt.Errorf(
			"promql: %q is an exponential histogram metric; only a bare %q selector, "+
				"sum()/avg()/count() over one, rate()/increase()/delta()/irate()/idelta()/sum_over_time()/avg_over_time()/resets()/changes() over one, "+
				"histogram_quantile(), histogram_count(), histogram_sum(), and the %q/%q "+
				"companion selectors are supported",
			metricName, metricName, metricName+"_count", metricName+"_sum",
		)
	}
	return nil, nil, "", "", false, nil
}

// selectorRouting is resolveSelectorRouting's result: the physical
// table(s) + matcher rewrite lowerVectorSelector's LWR/range-vector
// pipeline should scan, plus whichever companion/bucket bookkeeping
// downstream steps (lowerHistogramSelectorInput, needCompanionUnion)
// need to pick the right Project/UnionAll shape.
type selectorRouting struct {
	tables                []string
	matchers              []*labels.Matcher
	companionValueColumn  string
	bucketSuffixed        string
	bucketLeMatchers      []*labels.Matcher
	companionSuffixed     string
	companionBare         string
	expHistogramCompanion bool
	// storedSuffix is the companion suffix whose stored base matchers'
	// pinned `__name__` was rewritten to ([buildCompanionPredicate]);
	// empty when it names its rows as stored.
	storedSuffix string
}

// resolveSelectorRouting picks which physical table(s) a vector selector
// scans and how its matchers should be rewritten, covering the
// `_bucket` classic-histogram fan-out, the exp-histogram companion /
// rejection routing (expHistogramSelectorRouting), and the classic
// `_count`/`_sum` histogram-companion suffix — in that priority order.
// Split out of lowerVectorSelector to keep that function's cyclomatic
// complexity in check (see #1704); defaultTables is the TablesFor /
// TablesForUnknownName result the caller already resolved, used as-is
// when none of the three special cases match.
func resolveSelectorRouting(metricName string, s schema.Metrics, ctx lowerCtx, defaultTables []string, matchers []*labels.Matcher) (selectorRouting, error) {
	route := selectorRouting{tables: defaultTables, matchers: matchers}

	// `<base>_bucket` takes a parallel-but-distinct path: the OTel-CH
	// histogram row stores per-bucket counts as the `BucketCounts` array
	// with `ExplicitBounds` carrying the bucket edges. Prom exposes the
	// same data as N+1 separate series under `<base>_bucket{le=<bound>}`,
	// so the bare-selector lowering fans the array into N+1 Sample-shape
	// rows via arrayJoin. See wrapHistogramBucketFanout for the plan
	// shape. The bucket suffix is detected via isClassicBucketSelector;
	// the matcher-strip + `le` matcher split happens in splitBucketMatchers.
	if bareBucket, ok := isClassicBucketSelector(metricName, s); ok {
		route.tables = []string{s.HistogramTable}
		route.bucketSuffixed = metricName
		scanMatchers, leMatchers := splitBucketMatchers(matchers, bareBucket)
		route.matchers = scanMatchers
		route.bucketLeMatchers = leMatchers
		route.storedSuffix = bucketSuffix
		return route, nil
	}

	if expTables, expMatchers, expCol, expBare, expOK, expErr := expHistogramSelectorRouting(metricName, s, ctx, matchers); expOK {
		if expErr != nil {
			return selectorRouting{}, expErr
		}
		route.tables = expTables
		route.matchers = expMatchers
		route.expHistogramCompanion = true
		route.companionValueColumn = expCol
		route.companionSuffixed = metricName
		route.companionBare = expBare
		if expBare != metricName {
			route.storedSuffix = strings.TrimPrefix(metricName, expBare)
		}
		return route, nil
	}

	// Classic-histogram companion routing: `<base>_count` / `<base>_sum`
	// are Prom-convention companion names whose data lives, in the OTel-CH
	// layout, as `Count` / `Sum` columns on rows written under the bare
	// `<base>` name in the histogram table. Reroute the scan + strip the
	// suffix off the `__name__` matcher + alias the column as `Value` so
	// the downstream Sample-row contract holds. Mirrors stripBucketSuffix
	// (PR #637) for the `_bucket` companion, and the per-arm row-key
	// rewrite schema.Metrics.ExemplarSources drives on the exemplars path.
	//
	// Two physical layouts may carry the matching rows:
	//
	//   1. The OTel-CH histogram exporter writes Count/Sum as columns on
	//      a single row keyed by the BARE `<base>` name in the histogram
	//      table.
	//   2. The OTel-hostmetrics / sqlquery emitters write the suffixed
	//      name (`system_cpu_logical_count`, `system_processes_count`,
	//      `system_filesystem_inodes_count`,
	//      `system_processes_created_count`, …) as a cumulative Sum
	//      under the suffixed name in the sum table.
	//
	// When Sum is configured and distinct from Histogram, the caller
	// fans the scan across both layouts via a UnionAll of per-arm
	// Projects (needCompanionUnion / lowerCompanionUnion), keyed off
	// companionValueColumn / companionSuffixed / companionBare below.
	// When the union path doesn't apply (no Sum table configured, or Sum
	// equals Histogram by config), the caller falls back to the
	// single-arm histogram projection — same shape as before this
	// multi-table fan-out.
	if bare, col, ok := s.HistogramCompanionColumn(metricName); ok && s.HistogramTable != "" {
		route.tables = []string{s.HistogramTable}
		route.companionValueColumn = col
		route.companionSuffixed = metricName
		route.companionBare = bare
		// The single-arm fallback rewrites matchers in-place to the bare
		// name so the legacy histogram-companion-only emit shape stays
		// byte-stable — but ONLY when there is no distinct Sum/Gauge value
		// table to scan under the literal suffixed name (else the union path
		// owns the rewrite per-arm).
		if len(literalCompanionValueTables(s)) == 0 {
			route.matchers = rewriteMetricName(matchers, bare)
			route.storedSuffix = strings.TrimPrefix(metricName, bare)
		}
	}

	return route, nil
}

// lowerVectorSelector turns `metric{label="val"}` into Scan + Filter.
// `@` and `offset` modifiers add a `Timestamp <= anchor` predicate so the
// instant evaluation reflects the requested shifted time.
//
// When ctx.inRangeVector is false (the default — top-level selector,
// under aggregations, or inside instant arithmetic) cerberus also
// applies PromQL's Latest-With-Respect-to-T (LWR) rule: filter the
// scan to samples with `Timestamp <= anchor` AND
// `anchor - Timestamp < 5m` (Prom's default staleness window), then
// collapse to one row per series via `argMax(Value, TimeUnix)` /
// `max(TimeUnix)` grouped by `(MetricName, Attributes)`. That's the
// per-series-latest-within-lookback contract any downstream aggregation
// must aggregate over. Range-vector consumers (rate / *_over_time /
// subqueries) bypass the LWR wrap by setting `inRangeVector` before
// recursing — the RangeWindow node owns the in-window aggregation
// itself.
func lowerVectorSelector(v *parser.VectorSelector, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if ctx.isExpHistogramPart(v) {
		// The native-histogram half of a split selector reached a consumer
		// no native-histogram lowering recognised; [lowerSplitOrUnsplit]
		// lowers the query unsplit instead.
		return nil, errExpHistogramPartUnconsumed
	}
	metricName := metricNameFromMatchers(v.LabelMatchers)
	if hasUnpinnedMetricNameMatcher(v.LabelMatchers) && s.HistogramTable != "" {
		return lowerRegexHistogramSelector(v, s, ctx)
	}
	// Resolve the candidate physical tables for this matcher.
	//
	// `TablesFor` admits the OTel-emitter reality that cerberus's
	// original suffix heuristic (`TableFor`) missed: hostmetrics /
	// sqlquery / prometheus-self ship cumulative sums under bare names
	// (`system_cpu_time`, `clickhouse_event`, `otelcol_process_uptime`)
	// that the Prom convention reserves for gauges. Returning the
	// (Gauge, Sum) pair for unsuffixed names lets the scan resolve
	// against either physical layout — the MetricName PREWHERE makes
	// the empty arm cost-free.
	//
	// Suffixed names (`_total` / `_count` / `_sum` / `_bucket`) still
	// route to a single table via TableFor; histogram-companion +
	// bucket selectors below override to the histogram table without
	// touching the union path. Existing fixtures stay byte-stable.
	//
	// When s.HistogramTable == "", every unsuffixed-name selector lands
	// here regardless of pin-ness; when a histogram table is configured,
	// only a pinned selector does, since hasUnpinnedMetricNameMatcher
	// above already routed anything unpinned (a regex `__name__`
	// matcher, a negated matcher, or no `__name__` matcher at all)
	// through lowerRegexHistogramSelector instead, which unions this same
	// (Gauge, Sum) pair with the histogram companion/bucket arms. Either
	// way the pair here must stay (Gauge, Sum) rather than gauge-only:
	// metrics the OTel emitters store as cumulative sums under bare names
	// (`cerberus_query_inflight`, `system_*`, `otelcol_*`) need the Sum
	// arm too, or `{__name__=~".*cerberus_query_inflight.*"}` (the exact
	// shape Grafana's Metrics Drilldown breakdown tab sends) returns
	// empty for every sum-stored metric.
	tables := s.TablesForUnknownName()
	if metricName != "" {
		tables = s.TablesFor(metricName)
	}

	// Resolve the `_bucket` / exp-histogram / classic-histogram-companion
	// routing (see resolveSelectorRouting's doc comment for the full
	// per-case rationale) and apply it to the scan tables + matchers
	// before building the LWR / range-vector pipeline below.
	route, err := resolveSelectorRouting(metricName, s, ctx, tables, v.LabelMatchers)
	if err != nil {
		return nil, err
	}
	tables = route.tables
	matchers := route.matchers
	companionValueColumn := route.companionValueColumn
	bucketSuffixed := route.bucketSuffixed
	bucketLeMatchers := route.bucketLeMatchers
	companionSuffixed := route.companionSuffixed
	companionBare := route.companionBare
	expHistogramCompanion := route.expHistogramCompanion

	// Multi-arm companion union: when both histogram + sum tables are
	// in play for a `_count` / `_sum` selector, hand off to the
	// dedicated builder which assembles the per-arm Projects, stitches
	// them with chplan.UnionAll, and wraps the union with the right
	// LWR / range-vector shape for ctx.
	if !expHistogramCompanion && needCompanionUnion(s, companionValueColumn, companionSuffixed, companionBare) {
		return lowerCompanionUnion(
			v, s, ctx, matchers,
			companionBare, companionSuffixed, companionValueColumn,
		)
	}

	tables, err = ctx.scanTables(tables)
	if err != nil {
		return nil, err
	}
	scan := scanFromTables(tables, s)

	// A regex `__name__` matcher tests the name the rows carry on the wire:
	// the stored name, or a companion's own name over rows stored under its
	// base.
	wireName := storedMetricName(s)
	if route.storedSuffix != "" {
		wireName = syntheticMetricName(s, route.storedSuffix)
	}
	matchers, membership := resolvedNameMatchers(matchers, tables, wireName, s, nameResolutionWindow(v, ctx))
	pred := andExpr(membership, buildCompanionPredicate(matchers, route.storedSuffix, s))
	// Build the input subtree the LWR / range-vector pipeline consumes.
	// For the classic-histogram companion path we project the source
	// column (Count / Sum) as `Value` so downstream nodes still see the
	// canonical (MetricName, Attributes, TimeUnix, Value) shape.
	//
	// For the `_bucket` companion path the fan-out is more involved —
	// arrayJoin over BucketCounts × ExplicitBounds produces N+1 rows per
	// source row with the synthetic `le` label baked into Attributes.
	// Any user-supplied `le` matcher narrows each row's synthesised
	// bucket pairs before arrayJoin (the label doesn't exist on the raw
	// scan row).
	staleMode := ctx.staleMarkerMode(s)
	// Its one error is selectorAnchor's, which the anchor resolution below
	// returns for the same selector anyway.
	layout, err := staleLayoutWindowFor(v, ctx)
	if err != nil {
		return nil, err
	}
	selectorInput, pred, attributesPreMerged := lowerHistogramSelectorInput(
		scan, pred, bucketSuffixed, bucketLeMatchers, companionValueColumn, s, ctx.catalog, staleMode, layout,
	)

	// Resolve the effective evaluation anchor for this selector.
	// `@`/offset modifiers shadow the surrounding ctx; absent a
	// modifier we pick up ctx.end (the query's eval timestamp) so
	// the LWR predicate below has something to compare against.
	anchor, err := selectorAnchor(v, ctx)
	if err != nil {
		return nil, err
	}

	// When an enclosing vector aggregation's by-clause references a
	// label that routes to a dedicated top-level OTel-CH column
	// (currently only `service.name` / `service_name` → ServiceName),
	// inflate Attributes with one synthesised key per such column so
	// the downstream LWR / RangeWindow groups partition over the
	// effective series identity. Without this, rows with distinct
	// ServiceName collapse into a single Attributes bucket, breaking
	// `sum by (service_name) (rate({__name__=~".+"}[5m]))`.
	// The Project lands between the Scan/Filter and the per-mode
	// wraps so PREWHERE-eligible matchers stay on the raw Scan
	// (the chsql emitter's promotion path is untouched).
	//
	// Order-of-operations for `pred`: when the augmenting Project
	// kicks in it preserves only the canonical Sample quadruple
	// (MetricName, Attributes, TimeUnix, Value) on its output side —
	// any raw scan column the matcher predicate references
	// (`ServiceName` in particular, via the `service_name` coalesce
	// chain) goes out of scope above the
	// Project. The downstream LWR / range-vector wrappers would then
	// apply the matcher Filter ON TOP of the augmented Project and CH
	// rejects the query with `Unknown expression or function
	// identifier 'ServiceName'` (HTTP 502, error 47) on shapes like
	// `topk(10, sum by (service_name) (rate({__name__=~".+",service_name="api"}[5m])))`.
	// The fix sinks `pred` to a Filter immediately above the raw
	// scan-side input BEFORE augmenting — at that layer every raw
	// column (including ServiceName) is still in scope and the
	// chsql emitter's PREWHERE promotion path still sees the matcher
	// Filter directly above the Scan. The downstream wrappers then
	// receive `pred=nil` and only attach the LWR / staleness time
	// bounds (which reference TimeUnix, preserved by the augment).
	//
	// The bucket-suffix case at L188-204 bakes pred into the
	// fan-out's inner Filter and zeroes pred before this point, so
	// the branch below is a no-op for that path.
	//
	// The guard now fires whenever the selector Project will be emitted —
	// not only for the outer-by overlay but also for the always-on
	// resource-attribute merge (which references `ResourceAttributes` and
	// drops the raw `ServiceName` column out of scope above the Project,
	// same as the outer-by case). `isBareAttributesRef` is the same
	// decision `augmentSelectorAttributes` uses, so the pred sink and the
	// Project wrap stay in lock-step.
	//
	// A raw (Gauge, Sum) scan that encodes stale markers also needs the
	// Project — its Value projection is where the marker's Value is
	// rewritten, reading the raw Flags column — so the same guard covers it.
	// Every other input already projected its own Value from the raw scan
	// (see lowerHistogramSelectorInput), with any marker already encoded.
	attrCtx := ctx
	valueExpr := chplan.Expr(&chplan.ColumnRef{Name: s.ValueColumn})
	if attributesPreMerged {
		attrCtx = ctx.withAttributesPreMerged()
	} else {
		valueExpr = staleMarkerValueExpr(valueExpr, staleMode, s)
	}
	nameExpr := selectorMetricNameExpr(metricName, route, ctx, s)
	spellings := selectorSpellingsOf(metricName)
	if pred != nil && !isIdentitySelectorProjection(nameExpr, selectorAttributesExpr(attrCtx, s), valueExpr, s) {
		selectorInput = &chplan.Filter{Input: selectorInput, Predicate: pred}
		pred = nil
	}
	selectorInput = augmentSelectorProjection(selectorInput, attrCtx, s, nameExpr, valueExpr)

	if ctx.inRangeVector {
		// Inside a range vector / subquery the surrounding node owns
		// the per-window aggregation. We still apply the modifier's
		// `Timestamp <= anchor` bound when present (matching the pre-
		// LWR behaviour) so the range-vector pipeline only sees
		// samples up to the requested instant.
		if hasModifier(v) {
			timeBound := timeBoundExpr(s.TimestampColumn, anchor)
			if pred == nil {
				pred = timeBound
			} else {
				pred = &chplan.Binary{Op: chplan.OpAnd, Left: pred, Right: timeBound}
			}
		}
		if pred == nil {
			return selectorInput, nil
		}
		return &chplan.Filter{Input: selectorInput, Predicate: pred}, nil
	}
	// Range mode (ctx.step > 0): build the per-step LWR by cross-joining
	// the raw scan with a StepGrid and collapsing latest-per-(series,
	// anchor). Anchor modifiers (`offset`) are honoured by shifting the
	// predicate against `anchor_ts` rather than a single end_ts.
	if ctx.rangeMode() {
		// `@<absolute>` / `@ start()` / `@ end()` pin a single anchor
		// across all steps — every step evaluates the same fixed-time
		// LWR. Collapse the StepGrid fan-out: run the LWR once at the
		// pinned anchor (yielding one row per series, same shape as
		// instant mode) and broadcast across the step grid via
		// CrossJoin so the matrix pivot still receives one row per
		// (series, step).
		if hasAbsoluteAt(v) {
			return wrapRangeAbsoluteAtBroadcast(selectorInput, pred, anchor, ctx, s, spellings), nil
		}
		return wrapRangeLatestPerSeries(selectorInput, pred, anchor, ctx, s, spellings), nil
	}
	// Metadata enumeration (/series, /labels, /label/<name>/values): full
	// [start,end] window, no LWR staleness collapse — see
	// [wrapMetadataFullRange]. Checked before the instant LWR wrap because
	// metadata lowerings run with step==0 and inRangeVector==false, so they
	// fall through to exactly this seam.
	if ctx.metadataFullRange {
		if ctx.catalog != nil {
			return wrapMetadataCatalog(selectorInput, pred, ctx.start, ctx.end, s, ctx.catalog), nil
		}
		return wrapMetadataFullRange(selectorInput, pred, ctx.start, ctx.end, s), nil
	}
	// Instant-vector context: the LWR wrapper applies both the
	// `Timestamp <= anchor` upper bound and the staleness lower
	// bound, so we DON'T pre-add the modifier's timeBoundExpr here —
	// that would duplicate the upper-bound predicate.
	return wrapInstantLatestPerSeries(selectorInput, pred, anchor, ctx.lookback(), s, spellings), nil
}

// wrapHistogramCompanionProject wraps a histogram-table Scan in a
// Project that synthesises the canonical Sample-row shape:
// `(MetricName, Attributes, TimeUnix, toFloat64(<col>) AS Value)`. The
// LWR / RangeWindow / Aggregate nodes downstream reference
// `s.ValueColumn` ("Value") generically — projecting the histogram-row
// `Count` / `Sum` column under that alias keeps the rest of the
// lowering pipeline schema-agnostic about which companion suffix it's
// servicing.
//
// `toFloat64` is required because OTel-CH's histogram `Count` is
// `UInt64` while the canonical PromQL `Value` is `Float64`. CH would
// otherwise silently up-cast inside arithmetic, but emitting the cast
// here keeps the downstream rate / arithmetic expressions consistent
// with the gauge / sum-table path (where `Value` is already
// `Float64`).
func wrapHistogramCompanionProject(scan *chplan.Scan, sourceColumn string, s schema.Metrics, cat *metadataCatalog, mode staleMarkerMode) chplan.Node {
	projections := []chplan.Projection{
		{Expr: &chplan.ColumnRef{Name: s.MetricNameColumn}, Alias: s.MetricNameColumn},
	}
	// Merge resource attributes here (raw ResourceAttributes in scope on
	// the histogram Scan); the canonical quadruple this Project exposes
	// drops the raw column, so the selector seam above treats this path as
	// attributes-pre-merged. Catalog mode keeps the raw sources instead —
	// see [catalogAttributesProjections].
	projections = append(projections, selectorLabelProjections(cat, s)...)
	projections = append(
		projections,
		chplan.Projection{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
		chplan.Projection{
			Expr: staleMarkerValueExpr(&chplan.FuncCall{
				Fn:   chplan.FnToFloat64,
				Args: []chplan.Expr{&chplan.ColumnRef{Name: sourceColumn}},
			}, mode, s),
			Alias: s.ValueColumn,
		},
	)
	var input chplan.Node = scan
	if drop := withStaleMarkerDrop(nil, mode, s); drop != nil {
		input = &chplan.Filter{Input: scan, Predicate: drop}
	}
	return &chplan.Project{Roles: metricRoles(s), Input: input, Projections: projections}
}

// needCompanionUnion reports whether the classic-histogram-companion
// multi-arm UnionAll lowering applies. All five guards must hold:
// (1) the lowering identified a companion-suffix metric (non-empty
// `companionValueColumn`); (2) the suffixed user-visible name is
// non-empty (the histogram-arm Project synthesises it as a literal);
// (3) the bare base name is non-empty (the histogram-arm filter
// targets it); (4) a Sum table is configured; (5) the Sum table is
// physically distinct from the Histogram table so the two arms read
// from different physical layouts. Any miss falls through to the
// single-arm histogram emit path that PR #710 already covers.
func needCompanionUnion(s schema.Metrics, companionValueColumn, companionSuffixed, companionBare string) bool {
	if companionValueColumn == "" || companionSuffixed == "" || companionBare == "" {
		return false
	}
	// The union is needed when the suffixed name can live somewhere other than
	// the histogram companion's bare-name row — i.e. there is at least one
	// distinct Sum/Gauge value table to scan under the LITERAL suffixed name.
	// (Gauge is the standalone-`<x>_sum`-gauge case; Sum is hostmetrics.)
	return len(literalCompanionValueTables(s)) > 0
}

// literalCompanionValueTables returns the distinct value tables a
// `_count`/`_sum`-suffixed name may live in UNDER ITS LITERAL NAME — the Sum
// table (OTel-hostmetrics cumulative sums) and the Gauge table (standalone
// gauges literally named `<x>_sum`/`<x>_count`, e.g. yace CloudWatch statistic
// suffixes). The histogram table is excluded — it is the bare-name arm. Sum
// precedes Gauge for a stable union arm order; empties and duplicates drop.
func literalCompanionValueTables(s schema.Metrics) []string {
	var out []string
	for _, t := range []string{s.SumTable, s.GaugeTable} {
		if t == "" || t == s.HistogramTable || slices.Contains(out, t) {
			continue
		}
		out = append(out, t)
	}
	return out
}

// lowerCompanionUnion builds the chplan subtree for a
// `<base>_count` / `<base>_sum` selector that resolves against both
// the histogram + sum tables. The output mirrors the surrounding
// lowering's wrap shape (LWR for instant queries, range-mode pivot
// for query_range, identity passthrough for nested range-vector
// callers) so the union plugs into the broader pipeline transparently.
//
// MetricName + non-MetricName matchers are baked into each per-arm
// Filter — the outer pred passed to wrapRange* / wrapInstant* is nil
// because the arm-level Filters already narrowed every relevant row.
func lowerCompanionUnion(
	v *parser.VectorSelector, s schema.Metrics, ctx lowerCtx,
	matchers []*labels.Matcher,
	bareName, suffixedName, sourceColumn string,
) (chplan.Node, error) {
	staleMode := ctx.staleMarkerMode(s)
	literalTables := literalCompanionValueTables(s)
	read, err := ctx.scanTables(append([]string{s.HistogramTable}, literalTables...))
	if err != nil {
		return nil, err
	}
	var inputs []chplan.Node
	if slices.Contains(read, s.HistogramTable) {
		inputs = append(inputs, buildHistogramCompanionArm(s, matchers, bareName, suffixedName, sourceColumn, ctx.catalog, staleMode))
	}
	// One literal-suffixed-name arm per distinct value table the name may live
	// in: the Sum table (hostmetrics cumulative sums) and the Gauge table
	// (standalone `<x>_sum`/`<x>_count` gauges — the yace CloudWatch-suffix
	// case). Empty arms are cost-free under the per-arm MetricName filter.
	for _, t := range literalTables {
		if slices.Contains(read, t) {
			inputs = append(inputs, buildLiteralNameCompanionArm(s, matchers, suffixedName, t, ctx.catalog, staleMode))
		}
	}
	selectorInput := chplan.Node(&chplan.UnionAll{Inputs: inputs})
	anchor, err := selectorAnchor(v, ctx)
	if err != nil {
		return nil, err
	}
	// Each arm already merged resource attributes (the raw
	// ResourceAttributes column is dropped by the UnionAll's canonical
	// quadruple), so the post-union augment overlays only the outer-by
	// top-level columns on top of the already-merged Attributes.
	selectorInput = augmentSelectorAttributes(selectorInput, ctx.withAttributesPreMerged(), s)
	if ctx.inRangeVector {
		// Nested range-vector consumer (rate / *_over_time / subquery):
		// the surrounding RangeWindow owns the per-window aggregation.
		// The `@`/offset modifier still pins a per-step time bound — we
		// add it as a thin Filter on top of the canonical Sample shape
		// the union produces. Absent a modifier the union flows through
		// unchanged.
		if hasModifier(v) {
			timeBound := timeBoundExpr(s.TimestampColumn, anchor)
			return &chplan.Filter{Input: selectorInput, Predicate: timeBound}, nil
		}
		return selectorInput, nil
	}
	if ctx.rangeMode() {
		if hasAbsoluteAt(v) {
			return wrapRangeAbsoluteAtBroadcast(selectorInput, nil, anchor, ctx, s, spellingsOne), nil
		}
		return wrapRangeLatestPerSeries(selectorInput, nil, anchor, ctx, s, spellingsOne), nil
	}
	// Metadata enumeration over the (Gauge, Sum) union: full [start,end]
	// window, no LWR staleness collapse — same seam as the single-table
	// path above. pred is nil here (already applied per union arm).
	if ctx.metadataFullRange {
		if ctx.catalog != nil {
			return wrapMetadataCatalog(selectorInput, nil, ctx.start, ctx.end, s, ctx.catalog), nil
		}
		return wrapMetadataFullRange(selectorInput, nil, ctx.start, ctx.end, s), nil
	}
	return wrapInstantLatestPerSeries(selectorInput, nil, anchor, ctx.lookback(), s, spellingsOne), nil
}

// buildHistogramCompanionArm assembles the histogram-table arm of the
// classic-histogram-companion UnionAll. The arm scans the histogram
// table with the MetricName filter rewritten to the BARE base name
// (the OTel-CH histogram row keyed by `<base>`), projects the
// companion column (Count or Sum) as the canonical `Value`, and
// synthesises `MetricName` as the SUFFIXED user-visible name so the
// downstream pipeline (LWR / range-vector / matrix pivot) sees a
// uniform `MetricName = '<base>_count'` / `'<base>_sum'` label across
// both arms of the union.
//
// Non-MetricName matchers (attribute / service / regex matchers the
// user wrote alongside `__name__`) flow through unchanged so the arm's
// scan-side Filter still narrows on every other matcher. The bare
// `__name__` rewrite is local to this arm — the literal-name arms
// (`buildLiteralNameCompanionArm`) see the suffixed name in matcher
// form.
func buildHistogramCompanionArm(
	s schema.Metrics, matchers []*labels.Matcher,
	bareName, suffixedName, sourceColumn string,
	cat *metadataCatalog,
	mode staleMarkerMode,
) chplan.Node {
	armMatchers := rewriteMetricName(matchers, bareName)
	scan := &chplan.Scan{Roles: metricScanRoles(s, s.HistogramTable), Table: s.HistogramTable}
	var armInput chplan.Node = scan
	if pred := withStaleMarkerDrop(buildCompanionPredicate(armMatchers, strings.TrimPrefix(suffixedName, bareName), s), mode, s); pred != nil {
		armInput = &chplan.Filter{Input: scan, Predicate: pred}
	}
	projections := []chplan.Projection{
		{Expr: &chplan.LitString{V: suffixedName}, Alias: s.MetricNameColumn},
	}
	// Merge resource attributes per-arm: the raw ResourceAttributes column
	// is in scope here (the arm scans the histogram table directly) but is
	// dropped from the canonical quadruple the UnionAll exposes, so the
	// post-union seam cannot reference it. Catalog mode passes the raw
	// sources through instead — see [catalogAttributesProjections].
	projections = append(projections, selectorLabelProjections(cat, s)...)
	projections = append(
		projections,
		chplan.Projection{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
		chplan.Projection{
			Expr: staleMarkerValueExpr(&chplan.FuncCall{
				Fn:   chplan.FnToFloat64,
				Args: []chplan.Expr{&chplan.ColumnRef{Name: sourceColumn}},
			}, mode, s),
			Alias: s.ValueColumn,
		},
	)
	return &chplan.Project{Roles: metricRoles(s), Input: armInput, Projections: projections}
}

// buildLiteralNameCompanionArm assembles a literal-suffixed-name arm of the
// classic-histogram-companion UnionAll. The arm scans `table` with the
// MetricName filter kept on the SUFFIXED user-visible name
// (`system_cpu_logical_count`, `aws_applicationelb_request_count_sum`, etc.)
// and projects the canonical Sample-row quadruple directly. Used for BOTH the
// Sum table (OTel-hostmetrics cumulative sums under the suffixed name) and the
// Gauge table (a standalone gauge literally named `<x>_sum`/`<x>_count`). The
// Value column is already `Float64`, so no `toFloat64` cast is required (the
// histogram arm needs the cast because its Count column is UInt64).
func buildLiteralNameCompanionArm(
	s schema.Metrics, matchers []*labels.Matcher, suffixedName, table string,
	cat *metadataCatalog,
	mode staleMarkerMode,
) chplan.Node {
	// Defensive: thread the suffixed name back through rewriteMetricName
	// so any non-Equal `__name__` matchers in the input list (regex
	// alternations etc.) flow unchanged and only the canonical
	// `__name__ = <suffixed>` literal is normalised. The lowering's
	// metricNameFromMatchers contract already pinned the suffixed name
	// as the canonical Equal matcher, so this is a no-op for the
	// production input shape but the helper stays robust against
	// alternate matcher shapes upstream callers might thread in.
	//
	// `table` is the SUFFIXED-name value table this arm scans — the Sum
	// table (OTel-hostmetrics cumulative sums under the suffixed name) or
	// the Gauge table (a STANDALONE gauge literally named `<x>_sum` /
	// `<x>_count`, e.g. yace CloudWatch statistic suffixes). Both store the
	// value in the canonical Value column (Float64), so no toFloat64 cast is
	// needed (unlike the histogram arm's UInt64 Count column).
	armMatchers := rewriteMetricName(matchers, suffixedName)
	scan := &chplan.Scan{Roles: metricScanRoles(s, table), Table: table}
	var armInput chplan.Node = scan
	if pred := withStaleMarkerDrop(buildPredicate(armMatchers, s), mode, s); pred != nil {
		armInput = &chplan.Filter{Input: scan, Predicate: pred}
	}
	projections := []chplan.Projection{
		{Expr: &chplan.ColumnRef{Name: s.MetricNameColumn}, Alias: s.MetricNameColumn},
	}
	// Merge resource attributes per-arm (see buildHistogramCompanionArm):
	// raw ResourceAttributes is in scope on the sum table but dropped by
	// the canonical quadruple the UnionAll exposes. Catalog mode passes the
	// raw sources through instead.
	projections = append(projections, selectorLabelProjections(cat, s)...)
	projections = append(
		projections,
		chplan.Projection{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
		chplan.Projection{
			Expr:  staleMarkerValueExpr(&chplan.ColumnRef{Name: s.ValueColumn}, mode, s),
			Alias: s.ValueColumn,
		},
	)
	return &chplan.Project{Roles: metricRoles(s), Input: armInput, Projections: projections}
}

// selectorMetricNameExpr is the MetricName a selector projects: for a plain
// read, [seriesNameExpr]'s; for a companion or bucket read, which names its
// rows itself, the stored name.
func selectorMetricNameExpr(metricName string, route selectorRouting, ctx lowerCtx, s schema.Metrics) chplan.Expr {
	plain := route.storedSuffix == "" && route.companionValueColumn == "" && route.bucketSuffixed == "" && !route.expHistogramCompanion
	if !plain {
		return &chplan.ColumnRef{Name: s.MetricNameColumn}
	}
	return seriesNameExpr(metricName, ctx, s)
}

// augmentSelectorAttributes wraps `input` with a Project that rebinds
// the Attributes column to `mapConcat(Attributes, <synthesised top-
// level columns>)` so every projected series carries the dedicated
// top-level OTel-CH columns the schema configures. The function returns
// `input` unchanged only when the rebind would be an identity map — a
// schema with neither a ResourceAttributes column nor a dedicated one.
//
// The Project's column shape preserves the canonical Sample-row
// quadruple (MetricName, Attributes, TimeUnix, Value) the downstream
// LWR / RangeWindow consumes. The dedicated top-level column
// (ServiceName) is read by `augmentAttributesForTopLevelExpr` from the
// row's input scope — when `input` is a Scan / Filter the column is
// directly addressable; when `input` is a `wrapHistogramCompanion-
// Project` the column flows through unchanged because the histogram
// companion Project preserves every original Scan column the next
// SELECT references (CH resolves `ServiceName` against the inner
// subquery's underlying table).
//
// Mirrors the LogQL augmenting wrap in
// [internal/logql.withDetectedLevelAndColumns] (PR #666 / task #218)
// at a different layer: LogQL inflates the post-RangeWindow identity
// map; PromQL inflates the pre-RangeWindow per-row Attributes so the
// RangeWindow's `GROUP BY Attributes` already partitions over the
// distinct ServiceName values.
func augmentSelectorAttributes(input chplan.Node, ctx lowerCtx, s schema.Metrics) chplan.Node {
	return augmentSelectorAttributesValue(input, ctx, s, &chplan.ColumnRef{Name: s.ValueColumn})
}

// augmentSelectorAttributesValue is [augmentSelectorAttributes] with the
// Value projection supplied by the caller: the bare Value column, or on a
// raw scan the stale-marker-encoding expression [staleMarkerValueExpr]
// builds. The Project is skipped only when both the Attributes and the
// Value projections are identities.
func augmentSelectorAttributesValue(input chplan.Node, ctx lowerCtx, s schema.Metrics, valueExpr chplan.Expr) chplan.Node {
	return augmentSelectorProjection(input, ctx, s, &chplan.ColumnRef{Name: s.MetricNameColumn}, valueExpr)
}

// augmentSelectorProjection is [augmentSelectorAttributesValue] with the
// MetricName projection supplied by the caller too: the stored name
// column, or the series name of a latest-sample read
// ([selectorMetricNameExpr]).
func augmentSelectorProjection(input chplan.Node, ctx lowerCtx, s schema.Metrics, nameExpr, valueExpr chplan.Expr) chplan.Node {
	attrsExpr := selectorAttributesExpr(ctx, s)
	if isIdentitySelectorProjection(nameExpr, attrsExpr, valueExpr, s) {
		// No resource merge (schema cleared ResourceAttributesColumn) AND
		// no outer-by overlay — the Project would be a no-op identity, so
		// skip it to keep custom-schema-without-ResourceAttributes
		// fixtures byte-identical.
		return input
	}
	projections := []chplan.Projection{
		{Expr: nameExpr, Alias: s.MetricNameColumn},
		{Expr: attrsExpr, Alias: s.AttributesColumn},
		{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
		{Expr: valueExpr, Alias: s.ValueColumn},
	}
	// A rate() / increase() range-vector call over an unambiguous Sum- or
	// Histogram-table scan needs the AggregationTemporality column past
	// this Project's otherwise-canonical 4-column narrowing — see
	// lowerCtx.wantsTemporalityColumn and issue #1628.
	roles := metricRoles(s)
	if ctx.wantsTemporalityColumn && s.AggregationTemporalityColumn != "" {
		projections = append(projections, chplan.Projection{
			Expr:  &chplan.ColumnRef{Name: s.AggregationTemporalityColumn},
			Alias: s.AggregationTemporalityColumn,
		})
		roles = append(roles, chplan.Column{Name: s.AggregationTemporalityColumn, Role: chplan.RoleTemporality})
	}
	return &chplan.Project{
		Roles:       roles,
		Input:       input,
		Projections: projections,
	}
}

// augmentDeltaPrefixAggregateAttributes is augmentSelectorAttributes' small
// variant for the DELTA-prefix aggregate table (cerberus issue #2389,
// design comment "§4.2 revision"). It calls the EXACT SAME, UNCHANGED
// selectorAttributesExpr(ctx, s) augmentSelectorAttributes calls for the
// primary selector arm's Attributes projection — see
// TestDeltaPrefixAggregateArm_AttributesExprMatchesInput in lower_test.go
// for the structural-equality guard this identity is load-bearing for — but
// projects the DELTA-prefix aggregate table's own row shape
// (MetricNameColumn, shaped Attributes, the bucket-boundary column, the
// partial-sum column) instead of the canonical Sample quadruple
// (MetricName, Attributes, TimeUnix, Value[, AggregationTemporality]).
//
// The bucket/sum columns are projected under their OWN raw names
// ("BucketStart" / "PartialSum" — see chsql's
// deltaPrefixAggregateBucketColumn / deltaPrefixAggregateSumColumn, which
// read them back by those same literal names) rather than being renamed
// onto s.TimestampColumn / s.ValueColumn: they are cerberus's own invented
// columns on a table cerberus alone provisions (schema.Metrics.
// DeltaPrefixTable's doc), not a reuse of the base Sum table's timestamp /
// value columns, so borrowing those names here would suggest an identity
// that doesn't hold.
//
// Unlike augmentSelectorAttributes, this NEVER skips the Project — even
// when selectorAttributesExpr resolves to a bare Attributes passthrough
// (isBareAttributesRef, which lets augmentSelectorAttributes return `input`
// unchanged): the aggregate table's own column names never match a raw
// Scan's columns regardless of whether the Attributes rebind itself
// happens to be a no-op, so the rename is load-bearing every time.
func augmentDeltaPrefixAggregateAttributes(input chplan.Node, ctx lowerCtx, s schema.Metrics) chplan.Node {
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: input,
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: s.MetricNameColumn}, Alias: s.MetricNameColumn},
			{Expr: selectorAttributesExpr(ctx, s), Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: s.DeltaPrefixBucketColumn}, Alias: s.DeltaPrefixBucketColumn},
			{Expr: &chplan.ColumnRef{Name: s.DeltaPrefixSumColumn}, Alias: s.DeltaPrefixSumColumn},
		},
	}
}

// deltaPrefixAggregateMetricNameMatchers returns the subset of ms matching
// the `__name__` label, in original order — used to filter
// buildDeltaPrefixAggregateArm's scan to the SAME metric-name predicate the
// primary selector arm resolves (see rangeVectorCounterTemporalityColumn /
// resolveSelectorRouting), without pulling in the query's other label
// matchers. The DELTA-prefix aggregate table has no per-sample columns to
// filter non-name matchers against beyond what its own raw
// Attributes/ResourceAttributes/dedicated columns already carry, and any
// further narrowing happens at the GROUP BY join emitted by chsql's
// deltaPrefixAggregateSource, exactly as it already does for the primary
// arm's TimeUnix/Value pair.
func deltaPrefixAggregateMetricNameMatchers(ms []*labels.Matcher) []*labels.Matcher {
	var out []*labels.Matcher
	for _, m := range ms {
		if m.Name == model.MetricNameLabel {
			out = append(out, m)
		}
	}
	return out
}

// attachDeltaPrefixAggregateArm side-feeds the exact, retention-independent
// DELTA-prefix aggregate mechanism (cerberus issue #2389) onto rw whenever
// funcName is eligible for it: rate()/increase()
// (deltaPrefixAggregateEligibleFunc) over an unambiguous Sum/Histogram-table
// scan (temporalityCol != "" — the SAME eligibility
// rangeVectorCounterTemporalityColumn already resolved before this call, so
// this never fires for the bucket-fanout / companion-union / catalog shapes
// that pre-merge Attributes) on a deployment whose schema names a
// DELTA-prefix table (s.DeltaPrefixTable != "" — see that field's doc:
// populated only when CERBERUS_SCHEMA_DELTA_PREFIX_ENABLED opts in). This
// populates the FIELD unconditionally under those conditions; whether chsql
// actually CONSUMES it is a separate, emit-time gate
// (config.Config.DeltaPrefixReadEnabled) so populating it here changes no
// emitted SQL by itself. rangeCtx is passed UNCHANGED — the same ctx value
// lowerVectorSelector received as attrCtx for this eligible path
// (attributesPreMerged never applies to it; see
// rangeVectorCounterTemporalityColumn's doc) — so
// selectorAttributesExpr(rangeCtx, s) here produces a structurally Equal
// Expr to rw.Input's own Attributes projection.
func attachDeltaPrefixAggregateArm(
	rw *chplan.RangeWindow,
	funcName string,
	vs *parser.VectorSelector,
	s schema.Metrics,
	temporalityCol string,
	rangeCtx lowerCtx,
) {
	if s.DeltaPrefixTable != "" && temporalityCol != "" && deltaPrefixAggregateEligibleFunc(funcName) {
		rw.DeltaPrefixAggregateInput = buildDeltaPrefixAggregateArm(vs.LabelMatchers, s, rangeCtx)
	}
}

// buildDeltaPrefixAggregateArm builds chplan.RangeWindow.DeltaPrefixAggregateInput
// (cerberus issue #2389): a Scan of s.DeltaPrefixTable, filtered to the same
// MetricName matcher(s) the primary selector arm uses, wrapped by
// augmentDeltaPrefixAggregateAttributes so its Attributes projection is
// built by the identical selectorAttributesExpr(ctx, s) call the primary
// arm's own augmentSelectorAttributes uses.
func buildDeltaPrefixAggregateArm(matchers []*labels.Matcher, s schema.Metrics, ctx lowerCtx) chplan.Node {
	scan := &chplan.Scan{Roles: metricScanRoles(s, s.DeltaPrefixTable), Table: s.DeltaPrefixTable}
	var input chplan.Node = scan
	if pred := buildPredicate(deltaPrefixAggregateMetricNameMatchers(matchers), s); pred != nil {
		input = &chplan.Filter{Input: scan, Predicate: pred}
	}
	return augmentDeltaPrefixAggregateAttributes(input, ctx, s)
}

// deltaPrefixAggregateEligibleFunc reports whether c.Func.Name is one of the
// two range functions the exact DELTA-prefix aggregate mechanism applies
// to. This is a NARROWER set than counterTemporalityRangeFn's ("rate",
// "increase", "irate"): the reconstructed prefix value only ever feeds
// deltaFirstValFrag's boundary correction for extrapolationKind.isCounter()
// (chsql's rate/increase extrapolation), which irate's last-two-samples
// shape never routes through. Building chplan.RangeWindow.DeltaPrefixAggregateInput
// for an irate() call would be inert (chsql's irate emitter never reads the
// field) but wasteful — so lowering skips it.
func deltaPrefixAggregateEligibleFunc(funcName string) bool {
	return funcName == "rate" || funcName == "increase"
}

// downsampleTierEligibleFunc reports whether funcName is one of the three
// range functions the operator opt-in downsampled long-range tier (cerberus
// issue #2751) ever answers. See chopt.FeatureDownsampleTier's own doc for
// why rate() / increase() / delta() are hard-excluded: PromQL defines
// irate() / idelta() / last_over_time() as functions of exactly the
// trailing one or two samples in the window, which is exactly what the
// tier's timeSeriesLastTwoSamples state retains — so those three are exact
// by construction over it, while the other three would need every sample
// the tier's own bucketing discards to detect a counter reset between them.
func downsampleTierEligibleFunc(funcName string) bool {
	switch funcName {
	case "irate", "idelta", lastOverTimeWindowFn:
		return true
	}
	return false
}

// attachDownsampleTierArm side-feeds the downsampled long-range tier
// (cerberus issue #2751, extended by #2858) onto rw whenever funcName is
// eligible for it (downsampleTierEligibleFunc) over an unambiguous scan of a
// table the tier is actually fed from. Unlike attachDeltaPrefixAggregateArm
// this does NOT gate on counterTemporalityRangeFn(funcName) first — idelta()
// and last_over_time() are not counterTemporalityRangeFn members (neither
// ever needs a RoleTemporality input: idelta never counter-corrects
// and last_over_time is temporality-agnostic), so this resolves its own
// eligibility verdict directly via rangeVectorCounterTemporalityColumn /
// rangeVectorSingleGaugeTable, purely as eligibility oracles — neither
// resolved value is ever carried into the range-window child schema.
//
// irate() and idelta() accept only an unambiguous Sum/Histogram-table
// resolution (rangeVectorCounterTemporalityColumn != "") — a gauge has no
// counter-reset semantics for either. last_over_time() additionally accepts
// an unambiguous GAUGE-table resolution (rangeVectorSingleGaugeTable,
// cerberus issue #2858): it is temporality-agnostic by definition, so the
// tier's Gauge-sourced rows (internal/schema/ddl's
// renderDownsampleTierGaugeView) answer it exactly as its Sum-sourced rows
// do.
//
// A Histogram-table verdict slipping through irate()/idelta()'s check (the
// tier's Sum-sourced MV reads only the Sum table — see internal/schema/ddl's
// renderDownsampleTierView) is safe, not silently wrong: the arm's Scan
// filters on MetricName, and a histogram metric's rows simply never exist in
// the tier table, so the query reads back empty and the boot-wired
// DownsampleTier*Lowerer's own row-count guard (chsql's
// emitRangeWindowDownsampleTier) drops the series exactly as PromQL would
// for missing data — see schema.DownsampleTierTable's doc for why this whole
// mechanism degrades safely rather than silently.
//
// This populates the FIELD unconditionally under those conditions; whether
// the emitter actually CONSUMES it is the separate, boot-wired
// DownsampleTier*Lowerer's resolution-aware eligibility check
// (rw.DownsampleTier), so populating it here changes no emitted SQL by
// itself — mirroring attachDeltaPrefixAggregateArm's own two-phase
// contract.
func attachDownsampleTierArm(
	rw *chplan.RangeWindow,
	funcName string,
	vs *parser.VectorSelector,
	s schema.Metrics,
	rangeCtx lowerCtx,
) {
	if !downsampleTierEligibleFunc(funcName) {
		return
	}
	if rangeVectorCounterTemporalityColumn(vs, s, rangeCtx) != "" {
		rw.DownsampleTierInput = buildDownsampleTierArm(vs.LabelMatchers, s, rangeCtx)
		return
	}
	if funcName == lastOverTimeWindowFn && rangeVectorSingleGaugeTable(vs, s, rangeCtx) {
		rw.DownsampleTierInput = buildDownsampleTierArm(vs.LabelMatchers, s, rangeCtx)
	}
}

// buildDownsampleTierArm builds chplan.RangeWindow.DownsampleTierInput
// (cerberus issue #2751): a Scan of schema.DownsampleTierTable, filtered by
// the SAME full label-matcher set the primary selector arm applies (unlike
// buildDeltaPrefixAggregateArm's narrower MetricName-only filter — the tier
// table carries the full Attributes/ResourceAttributes/ServiceName series
// identity, so there is no later join step to defer the rest of the
// matchers to), wrapped by augmentDownsampleTierAttributes so its Attributes
// projection is built by the identical selectorAttributesExpr(ctx, s) call
// the primary arm's own augmentSelectorAttributes uses.
func buildDownsampleTierArm(matchers []*labels.Matcher, s schema.Metrics, ctx lowerCtx) chplan.Node {
	scan := &chplan.Scan{Roles: metricScanRoles(s, schema.DownsampleTierTable), Table: schema.DownsampleTierTable}
	var input chplan.Node = scan
	if pred := buildPredicate(matchers, s); pred != nil {
		input = &chplan.Filter{Input: scan, Predicate: pred}
	}
	return augmentDownsampleTierAttributes(input, ctx, s)
}

// augmentDownsampleTierAttributes is augmentDeltaPrefixAggregateAttributes'
// sibling for the downsample-tier table (cerberus issue #2751): the same
// selectorAttributesExpr(ctx, s) tower, projecting the tier's own row shape
// (MetricNameColumn, shaped Attributes, schema.DownsampleTierBucketColumn,
// schema.DownsampleTierSamplesColumn) instead of the DELTA-prefix table's
// (MetricName, Attributes, BucketStart, PartialSum) quadruple. Never skips
// the Project, for the same reason augmentDeltaPrefixAggregateAttributes
// never does: the tier table's own column names never match a raw Scan's.
func augmentDownsampleTierAttributes(input chplan.Node, ctx lowerCtx, s schema.Metrics) chplan.Node {
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: input,
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: s.MetricNameColumn}, Alias: s.MetricNameColumn},
			{Expr: selectorAttributesExpr(ctx, s), Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: schema.DownsampleTierBucketColumn}, Alias: schema.DownsampleTierBucketColumn},
			{Expr: &chplan.ColumnRef{Name: schema.DownsampleTierSamplesColumn}, Alias: schema.DownsampleTierSamplesColumn},
			{Expr: &chplan.ColumnRef{Name: schema.DownsampleTierTemporalityColumn}, Alias: schema.DownsampleTierTemporalityColumn},
		},
	}
}

// selectorAttributesExpr returns the rebound Attributes expression for the
// selector Project: the base resource-merge
// (`mapUpdate(sanitize(ResourceAttributes), Attributes)`) with the
// dedicated top-level-column overlay (`mapConcat(<base>, mapFilter(…))`)
// composed on top. When neither applies it is the bare Attributes
// ColumnRef, and [augmentSelectorAttributes] skips the Project entirely.
//
// The overlay is unconditional because a dedicated column carries part of
// the series identity on every row, not only on rows a by-clause happens
// to group by: `service.name` is removed from the ResourceAttributes arm
// (see [dedicatedResourceKeys]) on the promise that this path re-adds it,
// so gating the overlay on the query shape dropped `service_name` from
// every bare selector's projected labels.
func selectorAttributesExpr(ctx lowerCtx, s schema.Metrics) chplan.Expr {
	base := mergeResourceAttributesExpr(s)
	if ctx.catalog != nil {
		// Catalog mode answers with ONE column resolved at the leaf, so the
		// merged map is never read: building it here would rebuild every
		// row's whole attribute map (two mapFromArrays over a per-key regex)
		// only for the catalog projection to subscript one key out of it.
		// Leaving Attributes bare also keeps the raw ResourceAttributes /
		// dedicated columns in scope for [catalogLabelValuesExpr], and keeps
		// the matcher predicate un-sunk so it lands on one Filter with the
		// metadata window bound. The dedicated-column overlay is skipped for
		// the same reason: [dedicatedLabelColumns] already resolves those
		// columns directly.
		return &chplan.ColumnRef{Name: s.AttributesColumn}
	}
	if ctx.attributesPreMerged {
		// The selector input already carries BOTH the merge and the
		// dedicated-column overlay in its Attributes column — each
		// companion-union arm folds them in via [selectorAttributesSource].
		// Re-deriving either here would reference an out-of-scope
		// ResourceAttributes / ServiceName: the arms collapse to the
		// canonical Sample quadruple, so the raw columns are gone above the
		// union.
		return &chplan.ColumnRef{Name: s.AttributesColumn}
	}
	if overlay := augmentAttributesForTopLevelExpr(s, base); overlay != nil {
		return canonicalAttributesExpr(overlay)
	}
	return canonicalAttributesExpr(base)
}

// rewriteMetricName returns a copy of matchers where the pinned
// `__name__` matcher (WireArmWireNamePinned) carries the supplied name
// in place of its original value. Used by the exp-histogram / classic
// -histogram companion routing (expHistogramSelectorRouting,
// resolveSelectorRouting, buildHistogramCompanionArm,
// buildLiteralNameCompanionArm) to redirect the scan-side `__name__`
// filter onto whichever physical table's stored name the caller has
// already resolved — the bare base name for a histogram-table arm, the
// literal suffixed name for a companion Sum/Gauge arm.
//
// This is a TABLE-ROUTING rewrite, not a wire-domain classification
// decision: unlike WireArms.ResolveName (which trims a caller-supplied
// wire suffix off a pinned matcher's existing value, or reports
// DecisionUnsatisfiable when the value doesn't carry it),
// rewriteMetricName unconditionally substitutes the caller's target
// name regardless of the matcher's original value. It only shares
// WireArms's PINNED-MATCHER CLASSIFICATION (m.Name == "__name__" &&
// m.Type == MatchEqual) — the exact predicate #1756 centralized after
// finding it reimplemented, subtly-inconsistently, at multiple call
// sites (see wireArms's doc comment). Deriving that classification from
// wireArms here, instead of re-checking m.Name/m.Type inline, is what
// #1761 migrates: this was the fourth independent reimplementation of
// that same pinned-name predicate.
//
// Non-`__name__` matchers and non-Equal `__name__` matchers (e.g.
// `__name__=~"foo|bar"`) flow through unchanged: the rewrite only
// applies to a single equality matcher, which is the only shape
// `metricNameFromMatchers` recognises in the first place.
//
// Copy-on-write semantics mirror stripBucketSuffix: a fresh slice +
// fresh matcher are allocated, the input is never mutated. The parser
// can reuse the matcher slice across lowering passes and a mutation
// here would silently bleed back into later passes.
func rewriteMetricName(matchers []*labels.Matcher, name string) []*labels.Matcher {
	out := make([]*labels.Matcher, len(matchers))
	w := wireArms(matchers)
	for i, m := range matchers {
		if w.Arms[i] == WireArmWireNamePinned && m.Value != name {
			// A pinned matcher is an equality, which labels.NewMatcher builds
			// without compiling a pattern, so building it cannot fail.
			out[i] = labels.MustNewMatcher(labels.MatchEqual, m.Name, name)
			continue
		}
		out[i] = m
	}
	return out
}

// scanFromTables returns the chplan.Scan node for a metric-matcher
// lowering. A single-element `tables` slice routes to the legacy
// `Scan{Table: …}` shape so existing fixtures and emit paths remain
// byte-stable; a multi-element slice routes to `Scan{UnionTables: …}`
// which the chsql emitter renders as a CH `merge(currentDatabase(),
// '<regex>')` table function call (see `chsql.scanTableFrag`). The
// multi-element path supports the OTel-emitter case where a bare
// (unsuffixed) metric name could be either a Gauge or a cumulative
// Sum — the suffix heuristic alone can't disambiguate. The caller
// always passes at least one candidate (schema.Metrics.TablesFor /
// TablesForUnknownName never return an empty slice), so a zero-length
// slice is a programmer error and fails fast rather than emitting an
// invalid empty Scan.
func scanFromTables(tables []string, s schema.Metrics) *chplan.Scan {
	if len(tables) == 0 {
		panic("promql: scanFromTables called with no candidate tables")
	}
	if len(tables) == 1 {
		return &chplan.Scan{Roles: metricScanRoles(s, tables[0]), Table: tables[0]}
	}
	// Defensive copy: the caller's slice may be a return from
	// schema.Metrics.TablesFor whose backing array is shared with
	// the schema. A downstream optimizer pass that wanted to
	// in-place mutate UnionTables would corrupt the schema; the
	// copy keeps the plan-tree slice independent.
	owned := append([]string(nil), tables...)
	return &chplan.Scan{Roles: metricRoles(s), UnionTables: owned}
}

// wrapInstantLatestPerSeries adds the LWR + staleness predicates on
// top of (scan, pred) and collapses to one row per `(MetricName,
// Attributes)` series via `argMax(Value, TimeUnix)`. The output
// preserves the canonical Sample-row schema — MetricName, Attributes,
// TimeUnix, Value — so the surrounding plan tree (Aggregate, Project,
// Filter, ...) keeps consuming the same column shape it did before
// the LWR wrap landed. A selector whose stored spellings vary then merges
// its series by wire name ([mergeStoredSpellings]).
//
// Schema-preservation is what lets `wrapWithSampleProjection` upstream
// keep its non-derived-shape path: the root after this wrap is a
// chplan.Project whose output columns match the table's canonical
// names, so `isDerivedShape` returns false and the handler-side
// projection is a pass-through.
//
// Aliasing detail: the inner Aggregate projects the per-series TimeUnix
// + Value pair through temporary aliases (`lwr_ts`, `lwr_value`) so
// `argMax(Value, TimeUnix)` is unambiguous. CH otherwise rejects the
// query with ILLEGAL_AGGREGATION on the (TimeUnix-the-alias /
// TimeUnix-the-column) shadow inside the same SELECT projection list.
// The outer Project re-aliases back to the canonical names so the
// surrounding plan tree continues to see the same `MetricName /
// Attributes / TimeUnix / Value` shape.
func wrapInstantLatestPerSeries(scan chplan.Node, pred chplan.Expr, anchor evalAnchor, lookback time.Duration, s schema.Metrics, spellings selectorSpellings) chplan.Node {
	lwr := timeBoundExpr(s.TimestampColumn, anchor)
	staleness := stalenessLowerBoundExpr(s.TimestampColumn, anchor, lookback)
	combined := pred
	for _, p := range []chplan.Expr{lwr, staleness} {
		if combined == nil {
			combined = p
			continue
		}
		combined = &chplan.Binary{Op: chplan.OpAnd, Left: combined, Right: p}
	}
	filtered := &chplan.Filter{Input: scan, Predicate: combined}

	const (
		lwrTsAlias    = "lwr_ts"
		lwrValueAlias = "lwr_value"
	)

	agg := &chplan.Aggregate{
		Roles: metricRoles(s),
		Input: filtered,
		GroupBy: []chplan.Expr{
			&chplan.ColumnRef{Name: s.MetricNameColumn},
			&chplan.ColumnRef{Name: s.AttributesColumn},
		},
		GroupByAliases: []string{s.MetricNameColumn, s.AttributesColumn},
		AggFuncs: []chplan.AggFunc{
			{
				Fn:    chplan.FnMax,
				Args:  []chplan.Expr{&chplan.ColumnRef{Name: s.TimestampColumn}},
				Alias: lwrTsAlias,
			},
			{
				Fn: chplan.FnArgMax,
				Args: []chplan.Expr{
					&chplan.ColumnRef{Name: s.ValueColumn},
					&chplan.ColumnRef{Name: s.TimestampColumn},
				},
				Alias: lwrValueAlias,
			},
		},
	}

	latest := chplan.Node(&chplan.Project{
		Roles: metricRoles(s),
		Input: agg,
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: s.MetricNameColumn}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: lwrTsAlias}, Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: lwrValueAlias}, Alias: s.ValueColumn},
		},
	})
	if spellings == spellingsVary {
		latest = mergeStoredSpellings(latest, spellingMerge{
			nameCol: s.MetricNameColumn, attrsCol: s.AttributesColumn, valueCol: s.ValueColumn,
			tsCol: s.TimestampColumn, keepTs: true, roles: metricRoles(s),
		})
	}
	return dropStaleLatestSamples(latest, s)
}

// wrapMetadataFullRange filters (scan, pred) to the closed [start,end]
// request window and collapses to one row per `(MetricName, Attributes)`
// series via `any()`. It is the metadata-endpoint analogue of
// [wrapInstantLatestPerSeries]: same canonical 4-column Sample output
// shape, but with two deliberate differences that implement metadata
// enumeration semantics instead of instant-query semantics —
//
//   - WINDOW: a closed `Timestamp >= start AND Timestamp <= end` filter
//     (each bound omitted when zero — a no-bound side scans the whole
//     table, matching reference Prometheus's min/max-retention default —
//     and compared exactly otherwise, see [metadataWindowPredicate]),
//     NOT the instant `(end - 5m, end]` LWR + staleness window. A series
//     whose only sample sits early in [start,end] must still surface.
//   - COLLAPSE: `any(TimeUnix)` / `any(Value)` per series — we only need
//     existence-of-a-series, not the latest-per-series value — so there
//     is no `argMax`/`max` LWR pick. The downstream /series dedup and the
//     /labels + /label/<name>/values DISTINCT projections fold the
//     one-row-per-series output exactly as they did the instant shape.
//
// Collapsing here (rather than streaming every in-window sample) bounds
// the row count to the number of distinct series, keeping a wide
// metadata window cheap on the wire.
func wrapMetadataFullRange(scan chplan.Node, pred chplan.Expr, start, end time.Time, s schema.Metrics) chplan.Node {
	input := scan
	if combined := metadataWindowPredicate(pred, start, end, s); combined != nil {
		input = &chplan.Filter{Input: scan, Predicate: combined}
	}

	const (
		metaTsAlias    = "meta_ts"
		metaValueAlias = "meta_value"
	)
	agg := &chplan.Aggregate{
		Roles: metricRoles(s),
		Input: input,
		GroupBy: []chplan.Expr{
			&chplan.ColumnRef{Name: s.MetricNameColumn},
			&chplan.ColumnRef{Name: s.AttributesColumn},
		},
		GroupByAliases: []string{s.MetricNameColumn, s.AttributesColumn},
		AggFuncs: []chplan.AggFunc{
			{Fn: chplan.FnAny, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.TimestampColumn}}, Alias: metaTsAlias},
			{Fn: chplan.FnAny, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.ValueColumn}}, Alias: metaValueAlias},
		},
	}
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: agg,
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: s.MetricNameColumn}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: metaTsAlias}, Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: metaValueAlias}, Alias: s.ValueColumn},
		},
	}
}

// metadataWindowPredicate ANDs the closed `[start,end]` metadata window
// onto pred. A zero bound means "no bound on that side", matching
// reference Prometheus's min/max-retention default. Every other bound is
// compared exactly through [chplan.AtLeastBound] / [chplan.AtMostBound]: a
// bound no stored sample lies beyond is omitted, and a bound before the
// earliest instant a time literal names exactly compares Unix
// nanoseconds instead. Returns nil when there is nothing to filter on (no
// matchers, no effective window), so callers emit no Filter at all.
//
// Shared by [wrapMetadataFullRange] and [wrapMetadataCatalog] so the two
// metadata seams can never drift on window semantics.
func metadataWindowPredicate(pred chplan.Expr, start, end time.Time, s schema.Metrics) chplan.Expr {
	combined := pred
	addBound := func(b chplan.Expr) {
		if combined == nil {
			combined = b
			return
		}
		combined = &chplan.Binary{Op: chplan.OpAnd, Left: combined, Right: b}
	}
	ts := &chplan.ColumnRef{Name: s.TimestampColumn}
	if b, ok := chplan.AtLeastBound(start); ok && !start.IsZero() {
		addBound(b.Expr(ts))
	}
	if b, ok := chplan.AtMostBound(end); ok && !end.IsZero() {
		addBound(b.Expr(ts))
	}
	return combined
}

// wrapRangeLatestPerSeries builds the per-step LWR for a vector
// selector evaluated over a query_range window. It delegates to the
// boot-wired ctx.lowerers.Staleness strategy, which emits either the
// native chplan.RangeWindowStaleResample or, for the shape it cannot
// express (in.sampleTimestamp) and on a fan-out-only deployment, the
// generic chplan.RangeLWR. A selector whose stored spellings vary merges
// its series by wire name (stalenessLowerInput.mergeName):
//
//	RangeLWR step=<step> lookback=5m [offset=<o>] ts=TimeUnix value=Value start=<s> end=<e>
//	  Scan + matchers_filter
//
// The RangeLWR emitter (internal/chsql.emitRangeLWR) renders the
// single-pass, bounded sample-side fan-out: each sample fans out to ONLY
// the ≤ lookback/step + 1 anchors whose staleness window
// `(anchor - offset - 5m, anchor - offset]` contains it, then a
// `GROUP BY (MetricName, Attributes, anchor_ts)` with
// `argMax(Value, TimeUnix)` collapses each (series, anchor) bucket to its
// newest in-window sample. Both the native and fan-out shapes produce the
// canonical 4-column Sample contract `(MetricName, Attributes,
// TimeUnix = anchor_ts, Value)`, one row per (series, anchor) that had
// data, at O(rows × lookback/step) intermediate cardinality (constant in
// the grid width N) instead of the O(rows × N) a StepGrid CROSS JOIN +
// per-anchor argMax would cost.
//
// The half-open window edges, the offset-shifts-the-window-not-the-anchor
// semantics, and the staleness-gap "no sample → no row" rule are all
// preserved by the RangeLWR emitter (see range_lwr.go). The
// `@<absolute>` pinned-anchor shape is routed away upstream
// (wrapRangeAbsoluteAtBroadcast), so anchor.End is zero here and only
// anchor.Offset shifts the window.
//
// Output schema preservation lets the surrounding plan tree (aggregations,
// arithmetic, instant fns) keep consuming the same column shape it did
// before — each (series) produces N rows (one per step inside
// `[start, end]` that had data) rather than a single row at `end_ts`.
func wrapRangeLatestPerSeries(scan chplan.Node, pred chplan.Expr, anchor evalAnchor, ctx lowerCtx, s schema.Metrics, spellings selectorSpellings) chplan.Node {
	// Inner Scan/Filter — apply matchers via PREWHERE-eligible filter
	// the optimizer already promotes. The `(scan, pred)` split keeps the
	// downstream PREWHERE path unchanged; when pred is nil (no matchers)
	// the scan flows directly into the RangeLWR.
	rawSide := scan
	if pred != nil {
		rawSide = &chplan.Filter{Input: scan, Predicate: pred}
	}

	// BOOT-WIRED native dispatch (PURE polymorphic — no branching here): hand
	// the resolved staleness input to the boot-wired staleness strategy. The
	// decision of WHETHER the native timeSeriesResampleToGridWithStaleness path
	// is active was made ONCE at boot (the ts_grid_resample feature) and is
	// encoded in the injected ctx.lowerers.Staleness impl — there is NO
	// feature-flag / version read AND NO nil/presence check here. The strategy
	// ALWAYS returns a valid lowering: the native impl emits the resample node,
	// the concrete fan-out impl emits the RangeLWR. Both produce the IDENTICAL
	// canonical 4-column Sample row shape (proven on the chDB substrate by the
	// resample dual-emit parity test), so the surrounding plan tree is
	// unaffected by which strategy is wired.
	return dropStaleLatestSamples(ctx.lowerers.Staleness.LowerStaleness(stalenessLowerInput{
		input:       rawSide,
		start:       ctx.start.UTC(),
		end:         ctx.end.UTC(),
		step:        ctx.step,
		lookback:    ctx.lookback(),
		offset:      anchor.Offset,
		stepAligned: ctx.stepAligned,
		// Intrinsic query SHAPE, not feature state: only the range-mode
		// `timestamp(<vector-selector>)` lowering reads the selected sample's
		// own timestamp, and the native resample cannot publish it, so the
		// strategy uses this to route that one shape to the fan-out.
		sampleTimestamp: ctx.needSampleTimestamp,
		mergeName:       spellingMergeName(spellings, s),

		metricNameCol: s.MetricNameColumn,
		attributesCol: s.AttributesColumn,
		timestampCol:  s.TimestampColumn,
		valueCol:      s.ValueColumn,
	}), s)
}

// wrapRangeAbsoluteAtBroadcast is the range-mode lowering for a bare
// vector selector pinned by an ABSOLUTE `@` modifier (`@<unix-ts>`,
// `@ start()`, `@ end()`). The pinned anchor is fixed across every step
// in `[start, end]`, so every step evaluates the SAME LWR window and
// yields the same per-series value (merged by wire name for a selector
// whose stored spellings vary, [mergeStoredSpellings]). Rather than emit
// the N-anchor
// StepGrid fan-out that the bare-selector path uses, this wrap:
//
//  1. Evaluates the LWR ONCE against the pinned anchor — produces 1 row
//     per series with the canonical `[MetricName, Attributes, lwr_value]`
//     shape (TimeUnix is dropped so it doesn't collide with the StepGrid's
//     anchor_ts in the outer scope).
//  2. CrossJoins with a StepGrid spanning the request window — yields
//     N (series, step) rows total.
//  3. Projects the StepGrid's anchor_ts as TimeUnix and the inner
//     lwr_value as Value — restoring the canonical 4-column Sample
//     contract for downstream consumers.
//
// Plan shape:
//
//	Project [MetricName, Attributes, anchor_ts AS TimeUnix, lwr_value AS Value]
//	  CrossJoin
//	    StepGrid(start, end, step)
//	    Project [MetricName, Attributes, lwr_value]
//	      Aggregate by(MetricName, Attributes) argMax(Value, TimeUnix) AS lwr_value
//	        Filter (matchers AND TimeUnix <= @ts AND TimeUnix > @ts - 5m)
//	          Scan(<table>)
//
// Response shape is unchanged: matrixFromCursor still receives N rows
// per series (one per step, all carrying the same Value at distinct
// step timestamps), so the JSON payload preserves Prom's expected
// N-sample matrix for a fixed-anchor query.
//
// The win is SQL complexity: the bucket-aggregate fan-out collapses to a
// single-pass LWR over the raw scan + a trivial broadcast — CH evaluates
// the staleness window once instead of N times, and the PREWHERE-eligible
// matchers stay on the bare scan (the optimizer promotes them as usual).
//
// Closes follow-up #2 from Pool-AK's PR #347.
func wrapRangeAbsoluteAtBroadcast(scan chplan.Node, pred chplan.Expr, anchor evalAnchor, ctx lowerCtx, s schema.Metrics, spellings selectorSpellings) chplan.Node {
	// Inner: LWR collapsed once at the pinned anchor. The filter is the
	// same shape wrapInstantLatestPerSeries uses — Timestamp <= anchor
	// AND Timestamp > anchor - lookback — with offset (if any) folded
	// in via timeBoundExpr / stalenessLowerBoundExpr. Honoring offset
	// here lets `metric @ 1700000000 offset 5m` slide the LWR window
	// back by 5m and still produce a stable per-series result.
	lwr := timeBoundExpr(s.TimestampColumn, anchor)
	staleness := stalenessLowerBoundExpr(s.TimestampColumn, anchor, ctx.lookback())
	combined := pred
	for _, p := range []chplan.Expr{lwr, staleness} {
		if combined == nil {
			combined = p
			continue
		}
		combined = &chplan.Binary{Op: chplan.OpAnd, Left: combined, Right: p}
	}
	filtered := &chplan.Filter{Input: scan, Predicate: combined}

	const lwrValueAlias = "lwr_value"

	innerAgg := &chplan.Aggregate{
		Roles: metricRoles(s),
		Input: filtered,
		GroupBy: []chplan.Expr{
			&chplan.ColumnRef{Name: s.MetricNameColumn},
			&chplan.ColumnRef{Name: s.AttributesColumn},
		},
		GroupByAliases: []string{s.MetricNameColumn, s.AttributesColumn},
		AggFuncs: []chplan.AggFunc{{
			Fn: chplan.FnArgMax,
			Args: []chplan.Expr{
				&chplan.ColumnRef{Name: s.ValueColumn},
				&chplan.ColumnRef{Name: s.TimestampColumn},
			},
			Alias: lwrValueAlias,
		}},
	}
	// A selector whose stored spellings vary merges them by the time of
	// each latest sample ([mergeStoredSpellings]) before the broadcast.
	merge := spellings == spellingsVary
	if ctx.needSampleTimestamp || merge {
		innerAgg.AggFuncs = append(innerAgg.AggFuncs, chplan.AggFunc{
			Fn:    chplan.FnMax,
			Args:  []chplan.Expr{&chplan.ColumnRef{Name: s.TimestampColumn}},
			Alias: chplan.RangeLWRSampleTimestampColumn,
		})
	}
	inner := chplan.Node(innerAgg)
	if merge {
		inner = mergeStoredSpellings(innerAgg, spellingMerge{
			nameCol: s.MetricNameColumn, attrsCol: s.AttributesColumn, valueCol: lwrValueAlias,
			tsCol: chplan.RangeLWRSampleTimestampColumn, keepTs: ctx.needSampleTimestamp, roles: metricRoles(s),
		})
	}
	// Drop TimeUnix from the inner output so it doesn't collide with
	// the StepGrid's anchor_ts column once the two sides CrossJoin —
	// the outer Project re-projects anchor_ts into the TimeUnix slot.
	innerProject := &chplan.Project{
		Roles: metricRoles(s),
		Input: inner,
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: s.MetricNameColumn}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: lwrValueAlias}, Alias: lwrValueAlias},
		},
	}
	// `timestamp(<selector> @ T)` in range mode reads the selected sample's
	// OWN timestamp, which the argMax above keeps the value of and throws
	// away. `max(TimeUnix)` over the same group IS that timestamp — argMax
	// picks the newest sample at or before the pin, so the newest timestamp
	// and the selecting timestamp coincide. It rides through under its own
	// name; the canonical TimeUnix slot stays the step anchor.
	if ctx.needSampleTimestamp {
		innerProject.Projections = append(innerProject.Projections, chplan.Projection{
			Expr:  &chplan.ColumnRef{Name: chplan.RangeLWRSampleTimestampColumn},
			Alias: chplan.RangeLWRSampleTimestampColumn,
		})
	}

	joined := &chplan.CrossJoin{
		Left:  &chplan.StepGrid{Start: ctx.start.UTC(), End: ctx.end.UTC(), Step: ctx.step},
		Right: innerProject,
	}

	// Re-shape the joined output into the canonical Sample 4-column
	// contract with TimeUnix sourced from the step grid's anchor_ts.
	out := &chplan.Project{
		Roles: metricRoles(s),
		Input: joined,
		Projections: []chplan.Projection{
			{Expr: &chplan.ColumnRef{Name: s.MetricNameColumn}, Alias: s.MetricNameColumn},
			{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
			{Expr: &chplan.ColumnRef{Name: chplan.RangeWindowAnchorColumn}, Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: lwrValueAlias}, Alias: s.ValueColumn},
		},
	}
	if ctx.needSampleTimestamp {
		out.Projections = append(out.Projections, chplan.Projection{
			Expr:  &chplan.ColumnRef{Name: chplan.RangeLWRSampleTimestampColumn},
			Alias: chplan.RangeLWRSampleTimestampColumn,
		})
	}
	return dropStaleLatestSamples(out, s)
}

// selectorAnchor resolves the effective evaluation anchor for a vector
// selector, threading through `@` / offset / start() / end() modifiers
// and falling back to the surrounding query's end timestamp. The zero
// anchor means "use `now64(9)` at the SQL level" — picked up by
// `timeBoundExpr` callers.
//
// `@<ts>` and `@ start()/@ end()` set the absolute anchor directly;
// `offset` shifts the anchor by a fixed delta and keeps whatever base
// anchor the rest of the resolution produced. So `up offset 5m`
// against a query with eval_ts = T anchors at `(T, offset=5m)` —
// `timeBoundExpr` then renders `Timestamp <= T - 5m` and the
// staleness predicate renders `Timestamp > T - 5m - lookback`.
func selectorAnchor(vs *parser.VectorSelector, ctx lowerCtx) (evalAnchor, error) {
	if hasModifier(vs) {
		a, err := anchorFromSelector(vs, ctx)
		if err != nil {
			return evalAnchor{}, err
		}
		// `up offset 5m` (no `@`) leaves anchorFromSelector with no
		// anchor because the selector itself doesn't pin an absolute
		// time. Without threading ctx.end through, the SQL
		// renders `now64(9)` and the LWR window would skew off the
		// real eval timestamp — bug-shaped for instant queries that
		// resolve eval_ts in the API layer. So back-fill End from
		// the surrounding query whenever an offset would otherwise
		// land on no anchor.
		if !a.anchored() && !ctx.end.IsZero() {
			a.setEnd(ctx.end.UTC())
		}
		return a, nil
	}
	// No modifier — anchor the LWR window to the surrounding query's
	// end time when threaded through LowerAt. Otherwise leave the
	// anchor unset so the SQL renders `now64(9)`.
	if !ctx.end.IsZero() {
		return anchorAt(ctx.end.UTC()), nil
	}
	return evalAnchor{}, nil
}

// windowLeftBoundExpr renders the left (window-start) edge of a
// selector's window: `<anchor> - <lookback> [- <offset>]`. Shared by
// stalenessLowerBoundExpr (the `>` filter predicate) and the histogram
// window fold's extrapolation arithmetic (histogramExtrapolationFactorExpr)
// for the same reason windowRightBoundExpr is — the filter and the
// extrapolation correction must read the identical window.
func windowLeftBoundExpr(a evalAnchor, lookback time.Duration) chplan.Expr {
	anchor := anchorBaseExpr(a)
	offsetNs := lookback.Nanoseconds() + a.Offset.Nanoseconds()
	return &chplan.Binary{
		Op:   chplan.OpSub,
		Left: anchor,
		Right: &chplan.FuncCall{
			Fn:   chplan.FnToIntervalNanosecond,
			Args: []chplan.Expr{&chplan.LitInt{V: offsetNs}},
		},
	}
}

// stalenessLowerBoundExpr renders the strict-lower-bound half of the
// LWR window:  `<col> > (<anchor> - <lookback>)`. Combined with the
// non-strict upper bound `<col> <= <anchor>` (from timeBoundExpr), the
// pair matches Prometheus's `Timestamp <= T AND T - Timestamp <
// lookback` rule.
func stalenessLowerBoundExpr(col string, a evalAnchor, lookback time.Duration) chplan.Expr {
	return &chplan.Binary{
		Op:    chplan.OpGt,
		Left:  &chplan.ColumnRef{Name: col},
		Right: windowLeftBoundExpr(a, lookback),
	}
}

// metricNameFromMatchers returns the value of the __name__ matcher (if any
// exists with MatchType == Equal); empty string otherwise. Used to pick the
// CH table for VectorSelectors that name a specific metric.
func metricNameFromMatchers(ms []*labels.Matcher) string {
	for _, m := range ms {
		if m.Name == model.MetricNameLabel && m.Type == labels.MatchEqual {
			return m.Value
		}
	}
	return ""
}

// buildPredicate AND-folds the label matchers into a single chplan.Expr.
// __name__ goes against the MetricName column; everything else goes against
// `Attributes[<label>]` via MapAccess.
func buildPredicate(matchers []*labels.Matcher, s schema.Metrics) chplan.Expr {
	return buildCompanionPredicate(matchers, "", s)
}

// buildCompanionPredicate is [buildPredicate] over the rows a classic or
// exponential histogram stores under the base name of the companion series
// suffix names (`_bucket`, `_count`, `_sum`), for matchers whose pinned
// `__name__` equality was rewritten to that base ([rewriteMetricName],
// [splitBucketMatchers]): that equality selects the stored bases
// [companionBasePredicate] gives, and every other `__name__` matcher tests
// the companion's own name, the base and the suffix, as the name the
// series carries on the wire. An empty suffix is [buildPredicate] itself.
func buildCompanionPredicate(matchers []*labels.Matcher, suffix string, s schema.Metrics) chplan.Expr {
	var out chplan.Expr
	for _, m := range matchers {
		cond := matcherToExpr(m, s)
		switch {
		case suffix == "" || m.Name != model.MetricNameLabel:
		case m.Type == labels.MatchEqual:
			cond = companionBasePredicate(m, suffix, s)
		default:
			cond = metricNamePredicateOn(m, s, syntheticMetricName(s, suffix))
		}
		if out == nil {
			out = cond
			continue
		}
		out = &chplan.Binary{Op: chplan.OpAnd, Left: out, Right: cond}
	}
	return out
}

// BuildCompanionMatcherPredicate is the exported wrapper around
// [buildCompanionPredicate] for callers outside the promql package — the
// /api/v1/query_exemplars handler in internal/api/prom — that need to turn
// a VectorSelector's matcher list into the same chplan.Expr the PromQL
// `/query` and `/query_range` lowering paths produce. suffix is the
// companion suffix whose stored base the matchers' pinned name was
// rewritten to ([RewriteMetricName]), empty for rows keyed by the queried
// name.
//
// The two paths must share the matcher → predicate translation so the
// exemplars endpoint applies the same Attributes-map lookup, the same
// regex semantics, and the same MetricName-column / schema-aware
// top-level-column routing the rest of PromQL uses. Sharing keeps
// "what does `label=~regex` mean" defined in exactly one place;
// schema-aware matcher rewrites (e.g. pushing `service.name` to
// [schema.Metrics.ServiceNameColumn] instead of the Attributes map)
// live in [matcherToExpr] and flow to every caller automatically.
//
// Returns nil for an empty matcher list — callers fold a nil
// predicate into "no WHERE clause" rather than emitting a `WHERE true`
// equivalent.
func BuildCompanionMatcherPredicate(matchers []*labels.Matcher, suffix string, s schema.Metrics) chplan.Expr {
	return buildCompanionPredicate(matchers, suffix, s)
}

// RewriteMetricName is the exported wrapper around [rewriteMetricName] for
// callers outside the promql package — the `/api/v1/query_exemplars`
// handler in internal/api/prom, which retargets a companion selector at
// the bare-named histogram row exactly the way the sample lowering does.
//
// Returns a copy: the input matcher slice is never mutated, and matchers
// other than the pinned `__name__` equality pass through untouched.
func RewriteMetricName(matchers []*labels.Matcher, name string) []*labels.Matcher {
	return rewriteMetricName(matchers, name)
}

// matcherToExpr resolves a single PromQL label matcher into the
// chplan predicate that lands on the inner Scan's Filter. The three
// routing branches are:
//
//  1. `__name__` — references the dedicated MetricName column.
//
//  2. A label that names a top-level OTel-CH column (currently only
//     `service.name` / `service_name` → `ServiceName`). The lookup
//     coalesces the dedicated column with the Attributes-map fallback
//     so producers that wrote either side (OTel-collector → top-level
//     column; raw inserts → Attributes-map key) both resolve.
//     `nullIf(<col>, ”)` rewrites the String-default-empty sentinel
//     back to NULL so `coalesce` selects the map fallback when the
//     dedicated column is unpopulated. Mirrors the LogQL fix from
//     PR #669 / task #217 in [internal/logql.matcherToExpr].
//
//  3. A non-service, non-`__name__` label when the schema names a
//     ResourceAttributes column (and the label is allowlisted, if an
//     allowlist is configured) — resolves against BOTH the metric
//     Attributes map AND the ResourceAttributes map, Attributes winning
//     on collision. See [resourceMatcherFallback] / the branch-3 comment
//     below for the coalesce-over-nullIf precedence + negative-matcher
//     emptiness floor.
//
//  4. Anything else — falls through to the Attributes-map lookup
//     (with the dot/underscore candidate expansion documented on
//     [attributeLookup]).
func matcherToExpr(m *labels.Matcher, s schema.Metrics) chplan.Expr {
	if m.Name == model.MetricNameLabel {
		return metricNamePredicate(m, s)
	}
	return &chplan.Binary{
		Op:    matchOp(m.Type),
		Left:  rawLabelValueExpr(s, m.Name),
		Right: &chplan.LitString{V: m.Value},
	}
}

// rawLabelValueExpr resolves the Prom label promLabel to the expression
// that yields ITS VALUE on a RAW metric row — branches 2 to 4 of
// [matcherToExpr]'s routing, factored out so the matcher predicate and the
// label-values catalog projection ([catalogLabelValuesExpr]) resolve a
// label the SAME way. Any divergence between the two would let the catalog
// advertise values no selector can match, or hide values a selector does
// match.
//
// The row is raw: the caller must not have replaced Attributes with the
// merged/renamed read-path projection, because this expression reads the
// dedicated column and the ResourceAttributes map directly.
//
// `__name__` is NOT handled here — it resolves against the MetricName
// column and, in matcher position, carries its own dotted-candidate
// fan-out ([metricNamePredicate]).
//
// The merged-row counterpart is [mergedLabelValueExpr].
func rawLabelValueExpr(s schema.Metrics, promLabel string) chplan.Expr {
	var lhs chplan.Expr
	mapLookup := attributeLookup(s.AttributesColumn, promLabel)
	if col := schemaTopLevelColumn(s, promLabel); col != "" {
		lhs = &chplan.FuncCall{
			Fn: chplan.FnCoalesce,
			Args: []chplan.Expr{
				&chplan.FuncCall{
					Fn: chplan.FnNullIf,
					Args: []chplan.Expr{
						&chplan.ColumnRef{Name: col},
						&chplan.LitString{V: ""},
					},
				},
				mapLookup,
			},
		}
	} else if resArm := resourceMatcherFallback(s, promLabel); resArm != nil {
		// BRANCH 3 — Attributes ∪ ResourceAttributes, Attributes-win.
		//
		//   coalesce(nullIf(Attributes[cands], ''),
		//            nullIf(ResourceAttributes[cands], ''),
		//            '')
		//
		// The metric-level Attributes map is arg 0, so a non-empty
		// Attributes value shadows the resource value — byte-for-byte the
		// same precedence the read-path projection's
		// `mapUpdate(sanitize(ResourceAttributes), Attributes)` produces.
		//
		// Each map side is `nullIf(<lookup>, '')` because CH's
		// `Map(String,String)['missing']` returns the empty-string default
		// (not NULL); without nullIf, coalesce would always stop at the
		// Attributes arm and never consult ResourceAttributes. The trailing
		// `''` re-floors the LHS so "absent in BOTH maps" yields the empty
		// string (not NULL): a negative matcher `{env!="prod"}` must KEEP a
		// row that has no `env` at all (Prom "absent label → empty string"),
		// and CH three-valued logic would otherwise drop the NULL row.
		args := []chplan.Expr{
			&chplan.FuncCall{
				Fn:   chplan.FnNullIf,
				Args: []chplan.Expr{mapLookup, &chplan.LitString{V: ""}},
			},
			resArm,
		}
		// The dot/underscore candidate chain inside resArm cannot reach a
		// configured resource key whose Prom spelling differs from it by any
		// OTHER separator (`a-b`, `a b`) — those keys are only discoverable
		// by inverting the sanitisation over the configured allowlist, which
		// [configuredResourceKeysFor] does exactly. Each extra key becomes
		// one more coalesce arm AFTER the candidate chain, so an allowlist
		// entry never displaces a spelling the chain already resolves.
		for _, k := range configuredResourceKeysFor(s, promLabel) {
			args = append(args, &chplan.FuncCall{
				Fn: chplan.FnNullIf,
				Args: []chplan.Expr{
					&chplan.MapAccess{
						Map: &chplan.ColumnRef{Name: s.ResourceAttributesColumn},
						Key: &chplan.LitString{V: k},
					},
					&chplan.LitString{V: ""},
				},
			})
		}
		lhs = &chplan.FuncCall{Fn: chplan.FnCoalesce, Args: append(args, &chplan.LitString{V: ""})}
	} else {
		lhs = mapLookup
	}
	return lhs
}

// metricNamePredicate resolves a `__name__` matcher against the
// dedicated MetricName column. Equality and negated-equality matchers
// whose value is a Prometheus-grammar name carrying at least one
// rewritable underscore fan out across every OTel-dotted candidate from
// [format.PromLabelToOTelCandidates] ([format.MetricNameEqualityCandidates]:
// any other value selects itself alone, as no other stored name is
// advertised under it), because the `__name__` catalog
// surface (`/api/v1/label/__name__/values`) Prom-normalises stored
// dotted MetricNames (`k8s.node.cpu.usage` → `k8s_node_cpu_usage`)
// through [format.WireMetricName] — so the matcher side must accept the
// underscored alias for rows whose stored name is still dotted, or
// every catalog-advertised kubeletstats / k8scluster / semconv-dotted
// metric returns an empty result the moment Grafana (or
// Drilldown-Metrics) queries the name it was just shown. This is the
// `__name__` analogue of the Attributes-map candidate chain in
// [attributeLookup] (PR #658), and it is the SOLE place the dotted
// candidate set is resolved: the metadata endpoints in
// internal/api/prom fan their match[] selectors out over the
// classic-histogram companion suffixes only and rely on this predicate
// for the storage-spelling resolution, so the candidate set is spent
// once per arm as a flat IN tuple rather than multiplied into the arm
// count.
//
// Shapes emitted:
//
//   - `__name__="<v>"`  → `MetricName IN (v, c1, …)`
//   - `__name__!="<v>"` → `MetricName NOT IN (v, c1, …)`
//     (a user excluding the advertised alias expects the dotted
//     storage rows excluded too — the candidates are one logical
//     series set, so the negation must reject every spelling).
//     The IN / NOT IN tuple is the flat, constant-depth, parameterised
//     equivalent of an OR / AND chain of (in)equalities: a span-metric
//     name fans out to a 2^6 = 64-element candidate powerset, and the
//     metadata handlers UNION-ALL one such arm per classic-histogram
//     companion into one combined query — an inline OR-chain blew past ClickHouse's 256KB
//     `max_query_size` (code 62) on the metrics-explorer broad probe,
//     while the IN tuple renders the column once + N `?` placeholders.
//   - `__name__=~"<re>"`  → `match(MetricName, re) OR
//     (match(replaceRegexpAll(MetricName, '[^a-zA-Z0-9_:]', '_'), re)
//     AND <grammar>)`. The regex cannot be re-expanded
//     across the candidate powerset (that would change its meaning), so
//     instead the COLUMN side is normalised: the second arm mirrors
//     `format.OTelToPromMetric` in SQL so an underscored pattern
//     (`.*container_cpu_usage.*`, the exact shape Grafana's Metrics
//     Drilldown breakdown tab sends for every catalog-advertised name)
//     matches rows whose stored name is still dotted
//     (`container.cpu.usage`). <grammar> ([grammarWireSpelling]) holds
//     exactly for the stored names the wire spells in the Prometheus
//     grammar, so the regex reads each series under its stored name and
//     under the name every endpoint returns it by, and under no spelling
//     no endpoint returns.
//   - `__name__!~"<re>"` → `NOT match(MetricName, re) AND (NOT
//     match(<normalised>, re) OR NOT <grammar>)`: the stored and wire spellings are
//     one logical series set, so the negation must reject both.
//
// The wire spells a stored name in the Prometheus grammar exactly when
// these candidates of that spelling hold it, and by the stored name
// itself otherwise ([format.WireMetricName]), so an equality on any
// advertised name selects the stored names advertised under it. A value
// holding U+FFFD reaches this function as a regex
// ([matchReplacementCharNames]).
//
// The regex shapes are evaluated once per stored name rather than once
// per row wherever the lowering bounds the instants the scan reads: see
// [resolvedNameMatchers].
//
// Values with no rewritable underscore (`up`, `gen`) — and values that
// produce a single candidate — keep the legacy single-comparison
// emit, byte-stable with the pre-fan-out fixtures. The InList is
// `isCheapPredicate`-shaped (InList over ColumnRef / LitString), so
// the chsql emitter's PREWHERE promotion treats it exactly like the
// single equality it replaces.
// promMetricNormalizePattern is the SQL-side mirror of
// [format.OTelToPromMetric] over the names the wire spells in the
// Prometheus grammar ([format.WireMetricName]): every character outside
// the Prom metric-name grammar `[a-zA-Z0-9_:]` is rewritten to `_`. Used
// by the regex `__name__` arm of [metricNamePredicate] to compare the
// Prom-normalised spelling of a stored (possibly dotted) MetricName
// against the user's regex. Over a name the wire spells as stored, it
// rewrites a multi-byte character to one `_` where the Go normaliser
// writes one per byte; the raw arm already reads that name's wire
// spelling. Keep in lock-step with the Go-side normaliser in
// internal/api/format/otelname.go.
const promMetricNormalizePattern = "[^a-zA-Z0-9_:]"

func metricNamePredicate(m *labels.Matcher, s schema.Metrics) chplan.Expr {
	return metricNamePredicateOn(m, s, func() chplan.Expr {
		return &chplan.ColumnRef{Name: s.MetricNameColumn}
	})
}

// metricNamePredicateOn is [metricNamePredicate] with the name-bearing
// expression injected, for callers whose rows expose the metric name
// somewhere other than the raw MetricName column — notably the
// classic-histogram quantile paths, whose Prometheus wire name is the
// synthetic `concat(MetricName, '_bucket')` ladder rather than the bare
// stored name (see [histogramQuantileMatcherPredicate]).
//
// nameExpr MUST mint a fresh node per call: the regex branch places the
// name in two independent plan positions (raw + Prom-normalised) and
// chplan trees are walked and rewritten in place, so a shared pointer
// would alias them.
func metricNamePredicateOn(m *labels.Matcher, s schema.Metrics, nameExpr func() chplan.Expr) chplan.Expr {
	single := &chplan.Binary{
		Op:    matchOp(m.Type),
		Left:  nameExpr(),
		Right: &chplan.LitString{V: m.Value},
	}
	if m.Type == labels.MatchRegexp || m.Type == labels.MatchNotRegexp {
		normalized := &chplan.Binary{
			Op: matchOp(m.Type),
			Left: &chplan.FuncCall{
				Fn: chplan.FnRegexReplaceAll,
				Args: []chplan.Expr{
					nameExpr(),
					&chplan.LitString{V: promMetricNormalizePattern},
					&chplan.LitString{V: "_"},
				},
			},
			Right: &chplan.LitString{V: m.Value},
		}
		// The spelling of the whole name the arm's rows carry: a synthetic
		// companion name is spelled by itself, not by its stored base.
		grammar := grammarWireSpelling(nameExpr())
		// The normalised match comes first, so under ClickHouse's
		// short-circuit evaluation of AND / OR the spelling check may be
		// skipped for a name whose normalised spelling the regex does not
		// match. Either order gives the same answer.
		if m.Type == labels.MatchNotRegexp {
			wire := &chplan.Binary{Op: chplan.OpOr, Left: normalized, Right: &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{grammar}}}
			return &chplan.Binary{Op: chplan.OpAnd, Left: single, Right: wire}
		}
		wire := &chplan.Binary{Op: chplan.OpAnd, Left: normalized, Right: grammar}
		return &chplan.Binary{Op: chplan.OpOr, Left: single, Right: wire}
	}
	if m.Type != labels.MatchEqual && m.Type != labels.MatchNotEqual {
		return single
	}
	if !format.PromLabelNeedsDottedFallback(m.Value) {
		return single
	}
	return storedNameSetPredicate(m, format.MetricNameEqualityCandidates(m.Value), nameExpr)
}

// companionBasePredicate resolves the `__name__` (in)equality m, its value
// rewritten to the stored base of the companion series suffix names,
// against the MetricName column of the histogram rows stored under that
// base: the stored bases whose companion, base and suffix, an equality on
// the companion's own name selects ([format.MetricNameEqualityCandidates]),
// the names the wire spells that companion by ([format.WireMetricName]).
// A suffix adds a separator, which can take a companion past the
// candidates' cap while its base stays under it, so these are not the
// base's own candidates: `q_w_e_r_t_y_u_count` selects the stored base
// `q_w_e_r_t_y_u` alone, never `q.w.e.r.t.y.u`, whose companion the wire
// spells as stored. Any other matcher resolves as [matcherToExpr] does.
func companionBasePredicate(m *labels.Matcher, suffix string, s schema.Metrics) chplan.Expr {
	if m.Type != labels.MatchEqual && m.Type != labels.MatchNotEqual {
		return matcherToExpr(m, s)
	}
	var bases []string
	for _, name := range format.MetricNameEqualityCandidates(m.Value + suffix) {
		if base, ok := strings.CutSuffix(name, suffix); ok {
			bases = append(bases, base)
		}
	}
	return storedNameSetPredicate(m, bases, func() chplan.Expr { return &chplan.ColumnRef{Name: s.MetricNameColumn} })
}

// storedNameSetPredicate renders the (in)equality m as membership of the
// metric name nameExpr gives in names, the stored names m selects — a
// plain comparison with m's value when that is the one name.
func storedNameSetPredicate(m *labels.Matcher, names []string, nameExpr func() chplan.Expr) chplan.Expr {
	if len(names) == 1 && names[0] == m.Value {
		return &chplan.Binary{
			Op:    matchOp(m.Type),
			Left:  nameExpr(),
			Right: &chplan.LitString{V: m.Value},
		}
	}
	// Render the candidate set as a single flat, parameterised
	// `MetricName IN (?, …)` (NOT IN for the `!=` matcher) rather than a
	// left-associative OR/AND chain of equality Binary nodes. The flat IN
	// is the load-bearing shape: a heavily-underscored span-metric name
	// (e.g. `traces_service_graph_request_server_seconds_sum`) fans out to
	// the 2^6 = 64-element powerset of dotted re-expansions, and the
	// metadata handlers UNION-ALL one such arm per classic-histogram
	// companion into one combined query. An OR-chain renders 64 inline `(MetricName = 'lit'
	// OR …)` terms *per arm*; crossed with the arm fan-out the rendered
	// SQL crossed ClickHouse's 256KB `max_query_size` at position 262124
	// (code 62, "Max query size exceeded") on the metrics-explorer broad
	// probe. An IN tuple renders the column once + N `?` placeholders —
	// compact text, constant parser depth — regardless of N. InList is
	// classified cheap + PREWHERE-promotable by the chsql emitter (see
	// internal/chsql/prewhere.go), so this preserves the
	// granule-prune posture the single-equality emit had.
	list := make([]chplan.Expr, len(names))
	for i, name := range names {
		list[i] = &chplan.LitString{V: name}
	}
	return &chplan.InList{
		Left:    nameExpr(),
		List:    list,
		Negated: m.Type == labels.MatchNotEqual,
	}
}

// Patterns of [grammarWireSpelling], each matched against a whole string
// as every regex match is: a name of Prometheus's metric-name grammar; one
// whose only characters outside it are the `.` and `/` separators, after a
// first character of the grammar; one whose Prometheus-grammar spelling
// starts with `__`; and the separator sequences the candidate enumeration
// reaches, below its cap (the dot powerset, the dot / slash / underscore
// zones) and past it (the uniform expansions). promGrammarCharPattern is a
// character of the grammar other than `_`: dropping every one from a name
// of grammar characters and separators leaves its separators. No pattern
// can match an invalid UTF-8 byte, in either reading, so none needs the
// emitter's invalid-UTF-8 guard.
const (
	promMetricNamePattern        = `[a-zA-Z_:][a-zA-Z0-9_:]*`
	promSeparatedNamePattern     = `[a-zA-Z_:][a-zA-Z0-9_:./]*`
	promDoubleUnderscorePattern  = `_[_./][a-zA-Z0-9_:./]*`
	promCappedSeparatorsPattern  = `[_.]*|\.*/*_*`
	promUniformSeparatorsPattern = `\.*|/*`
	promGrammarCharPattern       = `[a-zA-Z0-9:]`
	// afterFirstCharOffset is the 1-based offset of a name's second
	// character, where substring starts the separators after the first.
	afterFirstCharOffset = 2
)

// grammarWireSpelling returns the predicate that holds exactly for a
// metric name, read by name — a stored name, or the synthetic
// companion name a classic-histogram arm carries — that the wire spells in
// the Prometheus grammar ([format.WireMetricName]): a name of the grammar, or one the
// equality candidates of its grammar spelling hold — every character
// outside the grammar a `.` or `/` separator after a first character of
// the grammar, a grammar spelling not starting with `__`, and the
// separators after the first character in a sequence the candidate
// enumeration reaches. It is the SQL mirror of format's
// isPromLabelCandidate over OTelToPromMetric, and
// TestGrammarWireSpelling_ChDB_MatchesWireMetricName holds the two to the
// same answers.
func grammarWireSpelling(name chplan.Expr) chplan.Expr {
	match := func(subject chplan.Expr, pattern string) chplan.Expr {
		return &chplan.Binary{Op: chplan.OpMatch, Left: subject, Right: &chplan.LitString{V: pattern}}
	}
	// The separators after the first character, in order, for a name the
	// separated-name pattern accepts; the conjunction below reads them only
	// for such a name.
	separators := func() chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnRegexReplaceAll, Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnSubstring, Args: []chplan.Expr{chplan.CloneExpr(name), &chplan.LitInt{V: afterFirstCharOffset}}},
			&chplan.LitString{V: promGrammarCharPattern},
			&chplan.LitString{V: ""},
		}}
	}
	underCap := &chplan.Binary{
		Op: chplan.OpAnd,
		Left: &chplan.Binary{
			Op:    chplan.OpLe,
			Left:  &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{separators()}},
			Right: &chplan.LitInt{V: format.MaxRewritableUnderscores},
		},
		Right: match(separators(), promCappedSeparatorsPattern),
	}
	reached := &chplan.Binary{Op: chplan.OpOr, Left: underCap, Right: match(separators(), promUniformSeparatorsPattern)}
	separated := &chplan.Binary{
		Op: chplan.OpAnd,
		Left: &chplan.Binary{
			Op:    chplan.OpAnd,
			Left:  match(chplan.CloneExpr(name), promSeparatedNamePattern),
			Right: &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{match(chplan.CloneExpr(name), promDoubleUnderscorePattern)}},
		},
		Right: reached,
	}
	return &chplan.Binary{Op: chplan.OpOr, Left: match(name, promMetricNamePattern), Right: separated}
}

// attributeLookup returns the chplan.Expr that resolves a Prom matcher
// name `key` against the CH Map column `col`. For names with no
// rewritable underscore (e.g. `job`, `__name__`) it returns a plain
// MapAccess — the byte-stable emit shape the fixtures match.
//
// For names with at least one rewritable underscore (e.g. `cerberus_ql`)
// it emits a left-associative `if(mapContains(col, k1), col[k1],
// col[k2])` chain over every candidate from
// [format.PromLabelToOTelCandidates]. The chain returns the first
// matching value or the last candidate's empty-default — which
// matches Prometheus's "label absent → empty string" semantics for
// the matcher comparison.
//
// Why not `coalesce(col[k1], col[k2])`? CH's `Attributes['missing']`
// returns the value-type's default (empty string for `Map(String,
// String)`), not NULL, so `coalesce` would short-circuit on the very
// first lookup even when the row's actual key is the dotted form.
// `mapContains` distinguishes "key present with empty value" from
// "key absent" cleanly. The runtime cost is one extra `mapContains`
// per candidate beyond the first — CH evaluates this against the
// column's per-row map and the optimizer can hoist common
// sub-expressions, so the overhead is bounded.
//
// Fixture impact: every PromQL fixture whose matcher name contains an
// internal underscore now emits the if-chain. The chplan IR snapshot
// expands accordingly; `just update-golden promql` regenerates the SQL
// + chplan sections in lock-step.
// attributeLookupKeys returns the storage keys [attributeLookup] probes
// for the Prom label `key`, in probe order. Callers that need to know
// which spellings the chain already covers (see
// [configuredResourceKeysFor]) read it instead of re-deriving the rule.
func attributeLookupKeys(key string) []string {
	if !format.PromLabelNeedsDottedFallback(key) {
		return []string{key}
	}
	return format.PromLabelToOTelCandidates(key)
}

func attributeLookup(col, key string) chplan.Expr {
	return attributeLookupExpr(&chplan.ColumnRef{Name: col}, key)
}

// attributeLookupExpr is attributeLookup over an already-shaped label map.
// Histogram paths group directly over their scans, so they use this form to
// resolve labels from the ResourceAttributes-merged series identity.
func attributeLookupExpr(m chplan.Expr, key string) chplan.Expr {
	if !format.PromLabelNeedsDottedFallback(key) {
		return &chplan.MapAccess{
			Map: m,
			Key: &chplan.LitString{V: key},
		}
	}
	return qlcommon.OTelDottedFallbackChain(m, format.PromLabelToOTelCandidates(key))
}

func matchOp(t labels.MatchType) chplan.BinaryOp {
	switch t {
	case labels.MatchEqual:
		return chplan.OpEq
	case labels.MatchNotEqual:
		return chplan.OpNe
	case labels.MatchRegexp:
		return chplan.OpMatch
	case labels.MatchNotRegexp:
		return chplan.OpNotMatch
	}
	// The switch covers all four labels.MatchType values; a new one added
	// upstream surfaces here as a parser divergence rather than silently
	// degrading to Equal.
	panic(fmt.Sprintf("promql: unexpected match type %v", t))
}

// PromQL label-manipulation function names, shared by lowerCall's own
// dispatch below and the histogram_native_* lowering paths that special-case
// these two functions (they rewrite the __name__/le labels a native
// histogram carrier tracks, so need to recognise them ahead of the generic
// dispatch).
const (
	fnLabelReplace = "label_replace"
	fnLabelJoin    = "label_join"
)

// PromQL function names more than one lowering path dispatches on.
const (
	fnClampMin        = "clamp_min"
	fnClampMax        = "clamp_max"
	fnSortByLabel     = "sort_by_label"
	fnSortByLabelDesc = "sort_by_label_desc"
)

// lowerCall dispatches PromQL function calls. The arg shape decides the
// path: a MatrixSelector means a range-vector function (rate, increase,
// *_over_time); the clamp family takes a vector + scalar bounds; everything
// else is treated as an instant-vector math function (abs, sqrt, ln, ...)
// if recognised. Unrecognised functions surface a clear "unsupported"
// error to the caller.
func lowerCall(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	ctx = ctx.atNode(c)
	// `quantile_over_time(phi, v[range])` takes a scalar first; the
	// range-vector lives at c.Args[1]. Route it before the generic
	// "is c.Args[0] a MatrixSelector?" check below — including the
	// subquery form `quantile_over_time(phi, rate(m[5m])[1h:5m])`, whose
	// range-vector arg is a SubqueryExpr rather than a MatrixSelector and
	// so needs its own outer-reducer dispatch (#1456).
	if c.Func.Name == "quantile_over_time" {
		if len(c.Args) == 2 {
			if sq, ok := c.Args[1].(*parser.SubqueryExpr); ok {
				return lowerOuterRangeFnOverSubquery(c, sq, s, ctx)
			}
		}
		return lowerQuantileOverTime(c, s, ctx)
	}
	if len(c.Args) >= 1 {
		// Parentheses are transparent grouping in PromQL — peel them (and
		// any step-invariant wrapper) before deciding the argument's
		// shape, so `rate((m[5m]))` dispatches identically to `rate(m[5m])`.
		arg0 := peelWrappers(c.Args[0])
		if _, ok := arg0.(*parser.MatrixSelector); ok {
			return lowerRangeVectorCall(c, s, ctx)
		}
		if sq, ok := arg0.(*parser.SubqueryExpr); ok {
			return lowerCallOverSubquery(c, sq, s, ctx)
		}
	}
	if isHistogramValueFn(c.Func.Name) {
		return lowerHistogramValueFn(c, s, ctx)
	}
	switch c.Func.Name {
	case "absent":
		return lowerAbsent(c, s, ctx)
	case "clamp", fnClampMin, fnClampMax:
		return lowerClamp(c, s, ctx)
	case "histogram_quantile":
		return lowerHistogramQuantile(c, s, ctx)
	case "histogram_quantiles":
		return lowerHistogramQuantiles(c, s, ctx)
	case fnLabelReplace:
		return lowerLabelReplace(c, s, ctx)
	case fnLabelJoin:
		return lowerLabelJoin(c, s, ctx)
	case "info":
		return lowerInfo(c, s, ctx)
	case "time":
		return lowerTime(c, s, ctx)
	case "vector":
		return lowerVector(c, s, ctx)
	case "year", "month", "day_of_month", "day_of_week", "day_of_year",
		"days_in_month", "hour", "minute", timestampFunctionName:
		return lowerDateFn(c, s, ctx)
	case "sort", "sort_desc":
		return lowerSort(c, s, ctx)
	case fnSortByLabel, fnSortByLabelDesc:
		return lowerSortByLabel(c, s, ctx)
	case "scalar", fnMinOf, fnMaxOf:
		return lowerScalarTopLevel(c, s, ctx)
	case fnStartTimestamp:
		return lowerStartTimestamp(c, s, ctx)
	case "start", "end":
		// preprocessQuery folds `start()` and `end()` to the request's
		// start and end in every lowering entry that carries a request
		// range, as the reference engine's foldQueryContextFunctions does.
		// Only [Lower], which carries none, leaves a call for this arm: with
		// no request there is no instant for it to name, the same reason
		// `@ start()` / `@ end()` reject there.
		return nil, fmt.Errorf("promql: function %s() requires query range context (use LowerAt)", c.Func.Name)
	case "pi":
		// Bare top-level `pi()` (or any scalar-foldable call the parser
		// admits as a top-level expression). The /api/v1/query handler
		// answers these in Go via TryFoldScalar without touching CH, but
		// the lowering path must still materialise a one-row synthetic
		// vector so query_range + the surface-parity prober (which drive
		// lower→emit directly) accept the symbol. lowerScalarArg folds
		// pi() to a LitFloat; syntheticScalarVector wraps it as the
		// canonical single-sample shape.
		return lowerScalarTopLevel(c, s, ctx)
	}
	if chFn, ok := instantFnCH[c.Func.Name]; ok {
		return lowerInstantFn(c, s, chFn, ctx)
	}
	return nil, fmt.Errorf("promql: function %s is not a recognized lowering target", c.Func.Name)
}

// lowerCallOverSubquery lowers `<fn>(<subquery>)` — c's single argument is
// sq. Split out of [lowerCall] itself (cerberus issue #2569) purely to keep
// that function's own golangci-lint `nestif` complexity score under the
// repo's floor; the dispatch order and every recognizer's own rationale
// below are unchanged from when this block lived inline there.
//
// The histogram-native SELECT/FOLD-family composition (cerberus issue
// #2569): `<fn>((h)[5m:1m])` for the SELECT/COUNT family (count_over_time,
// present_over_time, last_over_time, first_over_time, resets, changes,
// ts_of_first_over_time, ts_of_last_over_time — cerberus issue #2545) and
// the FOLD family (rate, increase, delta, irate, idelta, sum_over_time,
// avg_over_time) already lowers correctly when that whole expression is
// the query ROOT (or a subquery's own inner, cerberus issue #2543) —
// [lowerHistogramNativeRoot]'s dispatch table tries
// [selectFnOverExpHistogramSubquery] / [rangeFnOverExpHistogramSubquery]
// ahead of `lower()`/[lowerCall], but ONLY at those two entry points. The
// identical shape reached via a wrapper's own operand lowering —
// `sum(count_over_time((h)[5m:1m]))`, `abs(rate((h)[5m:1m]))`,
// `label_replace(last_over_time((h)[5m:1m]), ...)` — comes through here
// directly, bypassing that table entirely and falling into
// [lowerOuterRangeFnOverSubquery]'s own histogram-shape guard below.
// Retrying both recognizers here, before that guard, closes the gap for
// EVERY wrapper in one place rather than needing a bespoke retry per
// wrapper site — mirroring how [lowerAggregate] / [lowerRangeVectorCall]
// already retry [lowerExpHistogramCountFamily] /
// [resetsOrChangesOverExpHistogram] for their own nested equivalents
// (cerberus issue #2549). Neither recognizer depends on being called from
// a root: both gate purely on `s.ExpHistogramTable`, the call's own
// function name and argument shape, and the subquery's inner already
// resolving histogram-native, so retrying them here is sound regardless of
// what wraps this call.
func lowerCallOverSubquery(c *parser.Call, sq *parser.SubqueryExpr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if shape, ok := selectFnOverExpHistogramSubquery(c, s, ctx); ok {
		return lowerSelectFnOverExpHistogramSubquery(shape, s, ctx)
	}
	if shape, ok := rangeFnOverExpHistogramSubquery(c, s, ctx); ok {
		return lowerExpHistogramRangeFnOverSubquery(shape, s, ctx)
	}
	// A subquery whose own inner is a BARE mixed float/histogram `or`
	// (cerberus issue #2577) has no recognizer here on purpose. It used to
	// have one, which rewrote `<fn>(((a) or (b))[r:s])` into
	// `<fn>((a)[r:s]) or <fn>((b)[r:s])` and recombined the two folds.
	// That identity holds only while the `or`'s shadow is all-or-nothing
	// per series, and it is not: `or` matches on a signature that DROPS
	// `__name__` — upstream's `rangeEval` prepends `labels.MetricName` to
	// the `ignoring(...)` name list before hashing (`promql/engine.go`) —
	// so a histogram series and a
	// float series carrying byte-identical attributes share one signature
	// and the histogram shadows the float only at the anchors it actually
	// covers. Folding each arm over its FULL window before shadowing cannot
	// reproduce that per-anchor puncture, and it LOST the float series
	// outright (cerberus issue #3227). Falling through instead reaches
	// [lowerOuterRangeFnOverSubquery] → [lowerHistogramOrMixedSubqueryOuterFnInput],
	// which folds directly over the per-anchor-correct Mixed relation
	// [lowerSubquery] already builds and so needs no such identity.
	//
	// The `sum`/`avg`-wrapped sibling below keeps its own recognizer
	// (cerberus issue #2581): it never distributed either — see
	// histogram_native_mixed_or_subquery_aggregate_range_fn.go's own doc
	// for the window-purity collision drop that shape needs and that a
	// bare `or` does not.
	if shape, ok := sumOrAvgMixedOrSubqueryOuterFnRecognized(c, s, ctx); ok {
		return lowerWithBespokeMixedOperandPolicy(mixedSubqueryFamily, mixedOperandAdmission, func() (chplan.Node, error) {
			return lowerSumOrAvgMixedOrSubqueryOuterFn(shape, s, ctx)
		})
	}
	// `<range-vector-fn>(<subquery>)` — the canonical Grafana shape
	// `max_over_time(rate(m[5m])[1h:5m])`. Lowers to a chained RangeWindow:
	// outer reducer over the inner matrix.
	return lowerOuterRangeFnOverSubquery(c, sq, s, ctx)
}

// newRangeVectorWindow is the RangeWindow lowerRangeVectorCall's generic
// path reduces c's range selector ms with, over inner, the selector's rows,
// anchored at anchor. integral's optional strategy is the one extra scalar
// this path carries, bound as the subquery paths bind it;
// threadOuterRangeFnScalars leaves the window as it is for every other
// function that reaches here.
func newRangeVectorWindow(c *parser.Call, inner chplan.Node, ms *parser.MatrixSelector, anchor evalAnchor, s schema.Metrics, ctx lowerCtx) (*chplan.RangeWindow, error) {
	rw := &chplan.RangeWindow{
		Input:           inner,
		Func:            c.Func.Name,
		Range:           ms.Range,
		End:             anchor.End(),
		Offset:          anchor.Offset,
		TimestampColumn: s.TimestampColumn,
		ValueColumn:     s.ValueColumn,
		GroupBy:         []chplan.Expr{&chplan.ColumnRef{Name: s.AttributesColumn}},
	}
	if _, _, err := threadOuterRangeFnScalars(c, rw, s, ctx); err != nil {
		return nil, err
	}
	rw.StartBeyond, rw.EndBeyond = ctx.domain.windowBeyond(ms)
	return rw, nil
}

// dropFloatOnlyRangeVectorHistograms answers the empty plan a float-only
// range-vector reducer ([rangeVectorFloatOnlyDropFuncs]) gives a window of
// exclusively histogram samples ([dropExpHistogramSamplesForRangeVector]);
// matched is false for any other function or selector.
func dropFloatOnlyRangeVectorHistograms(fn string, ms *parser.MatrixSelector, s schema.Metrics, ctx lowerCtx) (chplan.Node, bool, error) {
	if !rangeVectorFloatOnlyDropFuncs[fn] {
		return nil, false, nil
	}
	return dropExpHistogramSamplesForRangeVector(ms, s, ctx)
}

// matrixSelectorArg validates that c carries exactly one range-vector
// argument (plus `integral`'s optional strategy scalar) and unwraps it to
// the (MatrixSelector, its inner VectorSelector) pair lowerRangeVectorCall's
// generic path operates on. Split out of
// lowerRangeVectorCall itself so that function's own maintainability index
// stays clear of golangci-lint's `maintidx` floor (.golangci.yml) — this
// block is a self-contained validate-and-unwrap step with no dependency on
// anything lowerRangeVectorCall does afterward.
func matrixSelectorArg(c *parser.Call) (*parser.MatrixSelector, *parser.VectorSelector, error) {
	if len(c.Args) != 1 && (c.Func.Name != fnIntegral || len(c.Args) != integralWithStrategyArity) {
		return nil, nil, fmt.Errorf("promql: %s expects exactly 1 argument, got %d", c.Func.Name, len(c.Args))
	}
	arg := peelWrappers(c.Args[0])
	ms, ok := arg.(*parser.MatrixSelector)
	if !ok {
		return nil, nil, fmt.Errorf("promql: %s argument must be a range-vector selector, got %T",
			c.Func.Name, arg)
	}
	vs, ok := ms.VectorSelector.(*parser.VectorSelector)
	if !ok {
		return nil, nil, fmt.Errorf("promql: matrix selector's inner must be a VectorSelector, got %T",
			ms.VectorSelector)
	}
	return ms, vs, nil
}

// histogramNativeRangeVectorRetry gives a range-vector call reached through
// the generic [lower] dispatcher — nested under a wrapper (scalar
// arithmetic, an aggregation, an instant math function, unary minus...)
// rather than being the query's own root — the same retry against the
// native-histogram recognizers [lowerHistogramNativeRoot] already tries at
// the root. matched reports whether a recognizer claimed the call; when it
// did not, the caller falls through to its own generic dispatch.
//
// resets()/changes() (cerberus issue #2549): every such wrapper's own
// operand lowering falls back to the generic dispatcher, which reaches
// [lowerRangeVectorCall] (every resets()/changes() call carries a
// MatrixSelector argument) before its own switch ever sees it. Both
// functions already answer a plain FLOAT sample once resolved
// (histogram_native_resets.go's own doc explains why nothing about them
// needs the histogram-VALUED family's
// [lowerExpHistogramArgAsCanonicalFloat] "preserve"/"drop" opt-in) — they
// just need the same chance to retry as histogram-native that a query's
// root always had.
//
// count_over_time()/present_over_time() (cerberus issue #2591):
// [lowerHistogramNativeRoot] only tries [countPresentOverExpHistogram]
// when the call IS the query's own root (or a subquery's own inner). The
// moment it is wrapped by anything else — unary minus
// (`-present_over_time(m[5m])`), an aggregation, an instant math function
// — every such wrapper's own operand lowering falls back to the generic
// dispatcher, which reaches [lowerRangeVectorCall] before its own switch
// ever sees it, and that switch has no histogram-aware opt-in for either
// name — it falls into the generic RangeWindow path and hits
// [expHistogramSelectorRouting]'s catch-all rejection. Retrying the
// recognizer here, exactly like [resetsOrChangesOverExpHistogram] above,
// closes the gap the same way cerberus issue #2549 closed it for
// count()/group().
//
// ts_of_first_over_time()/ts_of_last_over_time() (cerberus issue #2619):
// the identical gap for the last two SELECT-family names
// [lowerHistogramNativeRoot] only tries at the query's own root (or a
// subquery's own inner) via [tsOfFirstLastOverExpHistogram]. Unlike
// last_over_time/first_over_time — which answer a histogram-VALUED sample
// and so compose through [lowerExpHistogramValuedShape]'s producer chain
// instead (cerberus issue #2619's other half, histogram_native_float_fn.go)
// — these two report a plain float TIMESTAMP, so `sum()`/`avg()`/`count()`
// wrapping them is ordinary float aggregation once the operand itself
// resolves; retrying the recognizer here, exactly like its two siblings
// above, is all a wrapper needs.
func histogramNativeRangeVectorRetry(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Node, bool, error) {
	if shape, ok := resetsOrChangesOverExpHistogram(c, s, ctx); ok {
		node, err := lowerExpHistogramResetsOrChanges(shape, s, ctx)
		return node, true, err
	}
	if fn, ms, vs, ok := countPresentOverExpHistogram(c, s, ctx); ok {
		node, err := lowerCountPresentOverExpHistogram(fn, ms, vs, s, ctx)
		return node, true, err
	}
	if fn, ms, vs, ok := tsOfFirstLastOverExpHistogram(c, s, ctx); ok {
		node, err := lowerTsOfFirstLastOverExpHistogram(fn, ms, vs, s, ctx)
		return node, true, err
	}
	return nil, false, nil
}

// lowerRangeVectorCall handles range-vector functions: rate, increase,
// delta, and the `*_over_time` family. The single argument is a
// MatrixSelector wrapping a VectorSelector; we lower the VectorSelector
// and wrap the result in a RangeWindow capturing the function name +
// range duration.
func lowerRangeVectorCall(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if node, matched, err := histogramNativeRangeVectorRetry(c, s, ctx); matched {
		return node, err
	}
	switch c.Func.Name {
	case fnPredictLinear:
		return lowerPredictLinear(c, s, ctx)
	case fnHoltWinters, "double_exponential_smoothing":
		// `double_exponential_smoothing` (and its legacy `holt_winters`
		// alias) applies Holt-Winters double-exponential smoothing over
		// the lookback window. The chsql emitter renders the sequential
		// recurrence as an `arrayFold` over the windowed value array and
		// is verified reference-exact against
		// prometheus/promql/functions.go::funcDoubleExponentialSmoothing
		// (incl. the calcTrendValue seeding). `lowerHoltWinters`
		// enforces the (0,1) smoothing/trend-factor guards and emits the
		// canonical "holt_winters" IR Func regardless of which spelling
		// the query used.
		return lowerHoltWinters(c, s, ctx)
	case "absent_over_time":
		return lowerAbsentOverTime(c, s, ctx)
	}
	// `first_over_time(v[range])` — the time-EARLIEST sample value in the
	// window, mirroring last_over_time exactly. It flows through the
	// generic RangeWindow over-time path below: the shared chsql over-time
	// emitter's `first_over_time` reducer returns `window_vals[1]` (the
	// arrayBy (ts, value)-sorted earliest element), reference-exact against
	// prometheus/promql/functions.go::funcFirstOverTime. Like
	// last_over_time it preserves `__name__` via the
	// wrapRangeWindowPreserveName special-case below.
	ms, vs, err := matrixSelectorArg(c)
	if err != nil {
		return nil, err
	}
	// deriv / mad_over_time / stddev_over_time / stdvar_over_time read
	// only the window's float samples in reference Prometheus and answer
	// an empty vector — no error — when the window holds exclusively
	// histogram samples; see [rangeVectorFloatOnlyDropFuncs] and
	// [dropExpHistogramSamplesForRangeVector]. Every other function
	// reaching this generic fallthrough either never sees a histogram
	// selector here (rate/increase/delta/... are claimed upstream by
	// lowerRoot's histogram-valued recognisers) or must PRESERVE the
	// histogram sample rather than drop it (last_over_time /
	// first_over_time), so the check is keyed on the function name
	// rather than applied unconditionally.
	if node, matched, err := dropFloatOnlyRangeVectorHistograms(c.Func.Name, ms, s, ctx); matched {
		return node, err
	}

	anchor, err := anchorFromSelector(vs, ctx)
	if err != nil {
		return nil, err
	}

	// The RangeWindow already encodes the window's eval anchor; emitting a
	// duplicate time-bound predicate on the inner Filter would double-count.
	// Build the inner Scan/Filter without the modifier-derived bound here.
	// The inRangeVector flag also suppresses the bare-selector LWR wrap so
	// every in-window sample reaches the RangeWindow node.
	vsNoModifier, rangeCtx := stripSelectorModifierForRangeVector(vs, ctx)
	// rate() / increase() / irate() apply Prometheus's counter-reset rule,
	// which assumes CUMULATIVE storage — reading a DELTA-temporality counter
	// the same way silently inflates every window (see issue #1628). Decide
	// UPFRONT, via the same routing resolveSelectorRouting is about to make
	// inside lowerVectorSelector, whether this selector resolves to a
	// single, unambiguous Sum- or Histogram-table scan: a Gauge-table scan
	// has no AggregationTemporality column, and the Scan.UnionTables
	// cross-table routing (ambiguous unsuffixed names that could live in
	// either table) deliberately drops the Sum-only column from its
	// projection so the union's column list still matches — either shape
	// keeps temporalityCol empty, reproducing every pre-#1628 emitted query
	// byte for byte. Deciding this BEFORE lowerVectorSelector runs (rather
	// than inspecting its output afterward) is what lets
	// rangeCtx.wantsTemporalityColumn ask augmentSelectorAttributes to keep
	// the column in scope past its otherwise-canonical 4-column narrowing
	// Project — inspecting the already-built, already-narrowed output
	// cannot recover a column that Project already dropped.
	var temporalityCol string
	if counterTemporalityRangeFn(c.Func.Name) {
		temporalityCol = rangeVectorCounterTemporalityColumn(vs, s, rangeCtx)
	}
	rangeCtx.wantsTemporalityColumn = temporalityCol != ""
	inner, err := lowerVectorSelector(&vsNoModifier, s, rangeCtx)
	if err != nil {
		return nil, err
	}
	rw, err := newRangeVectorWindow(c, inner, ms, anchor, s, ctx)
	if err != nil {
		return nil, err
	}
	if ctx.bucketRowsAnswer(rw) {
		attachDeltaPrefixAggregateArm(rw, c.Func.Name, vs, s, temporalityCol, rangeCtx)
		attachDownsampleTierArm(rw, c.Func.Name, vs, s, rangeCtx)
	}
	// Name-drop collision guard. When the function drops `__name__` and the
	// selector spans several metrics, two source series that differ only by
	// name land on one label set — the case reference Prometheus refuses
	// (engine.go's `ContainsSameLabelset` guard) and cerberus used to answer
	// with a silently merged series. Widening the window's grouping key with
	// MetricName is what makes the collision observable at all; the wrap below
	// re-collapses the widened rows and aborts on any group that held more
	// than one name.
	// This runs BEFORE the shape switch so the fan-out, native and
	// `@`-broadcast lowerings all inherit the widened key.
	guardNameCollision := rangeFnCollidesOnNameDrop(c.Func.Name, vs.LabelMatchers, inner, s)
	if guardNameCollision {
		appendNameGroupKey(rw, s)
	}
	shape := rangeGridShapeFor(vs, ctx)
	// node is the lowering that flows to the name-preservation seam below.
	// Outside range mode it is the fan-out RangeWindow rw; in plain range mode
	// the boot-wired rate strategy re-derives it (native or fan-out). The
	// name-preservation wrap keys off c.Func.Name (PromQL semantics), never off
	// the dispatch, so the two concerns compose without a dispatch-site branch.
	node := chplan.Node(rw)
	switch shape {
	case gridBroadcast:
		// `@`-pinned range-vector call (`rate(m[5m] @ <ts>)`,
		// `... @ start()` / `@ end()`) under query_range. Reference
		// PromQL evaluates the SAME pinned window [anchor - range,
		// anchor] at EVERY step in [start, end] — the `@` fixes the
		// anchor, only the OUTPUT timestamps vary. The bare matrix
		// fan-out below would instead re-anchor the window onto each
		// step grid point (the clobber overwrites rw.End with
		// ctx.end), so the pin is lost and `rate(m[5m] @ T)` fans the
		// rate across the grid rather than broadcasting the single
		// pinned value. Keep rw as the INSTANT shape (Step=0,
		// End=anchor.End, no OuterRange) — it produces one row per
		// series at the pinned window — then broadcast that value
		// across the step grid via a CrossJoin(StepGrid). This is the
		// range-vector sibling of wrapRangeAbsoluteAtBroadcast (the
		// bare-selector `@`-pin path).
		var nameExpr chplan.Expr
		if rangeFnPreservesName(c.Func.Name) {
			nameExpr = preservedNameExpr(rw, vs.LabelMatchers, s)
		} else if guardNameCollision {
			// The broadcast Project has to carry the widened key out of the
			// pinned window, otherwise the guard below has no name column to
			// count. It is blanked again by the guard's own projection, so the
			// wire shape is unchanged.
			nameExpr = &chplan.ColumnRef{Name: s.MetricNameColumn}
		}
		broadcast := wrapRangeWindowAtBroadcast(rw, ctx, s, nameExpr, &chplan.ColumnRef{Name: s.ValueColumn})
		if guardNameCollision {
			// The broadcast relation is matrix-shaped whatever rw is: the
			// CrossJoin fans the single pinned value across the step grid and
			// projects `anchor_ts` from the grid side, already unshifted.
			return wrapDropNameCollisionGuard(broadcast, s, ctx,
				&chplan.ColumnRef{Name: chplan.RangeWindowAnchorColumn},
				&chplan.ColumnRef{Name: s.ValueColumn}), nil
		}
		return broadcast, nil
	case gridFanout:
		// In range mode, fan the range function across the request's step
		// grid — see lowerRangeVectorCallFanout's own doc for the full
		// rationale (split out to keep this switch under the maintidx
		// budget as changes/resets/irate/idelta strategies were added).
		node = lowerRangeVectorCallFanout(c, s, ctx, rw)
	case gridSingleAnchor:
		// A range evaluation of one instant keeps any strategy its one-step
		// grid takes (lowerCtx.rangeInstantWindow); the plain fan-out window
		// is answered in the instant shape.
		if grid := ctx.rangeInstantWindow(rw); grid != nil {
			if picked := lowerRangeVectorCallStrategy(c, s, ctx, grid); rangeInstantStrategy(picked, grid) {
				node, rw = picked, grid
				break
			}
		}
		// Route the instant (single-anchor) shape through the SAME
		// boot-wired strategy table the matrix shape uses above — see
		// lowerRangeVectorCallInstant's own doc (cerberus issue #2748).
		node = lowerRangeVectorCallInstant(c, s, ctx, rw)
	}
	// `last_over_time` and `first_over_time` preserve `__name__`
	// per Prometheus semantics — they're position-shift reducers that
	// pick a single sample from the window, so the emitted sample carries
	// the source metric's name. Every other range-vector fn (rate,
	// increase, delta, sum_over_time, ...) produces a derived sample
	// and Prom drops `__name__` for them. See upstream:
	//
	//	prometheus/prometheus@cerberus-parser/promql/engine.go
	//	`dropName := (e.Func.Name != "last_over_time" && e.Func.Name != "first_over_time")`
	//
	// The RangeWindow output schema is (Attributes, [anchor_ts,] Value)
	// — MetricName is dropped by the windowed-array GROUP BY Attributes.
	// To preserve `__name__` we wrap the RangeWindow with a canonical
	// 4-column Project that pins MetricName to the matcher's literal
	// name. The HTTP-layer `wrapWithSampleProjection` recognises this
	// shape (via `projectionExposesCanonical`) and skips its
	// derived-shape `LitString{""} AS MetricName` synthesis, so the
	// literal flows through and `__name__` appears on the wire.
	//
	// A single `__name__="x"` equality matcher pins one name for every
	// row, so the projection can use a literal. A regex matcher
	// (`__name__=~"foo|bar"`) spans several metrics whose names differ
	// per series, so `preservedNameExpr` threads MetricName through the
	// window's grouping key instead.
	//
	// That synthesis is only needed when the returned node is STILL a
	// derived shape lacking a real MetricName column (chplan.IsDerivedShape
	// — the SAME classifier the HTTP layer's wrapWithSampleProjection uses,
	// see that function's own doc): NativeLastOverTimeLowerer's
	// RangeWindowStaleResample is ALREADY the canonical 4-column shape — its
	// GROUP BY reads the real per-row MetricName column, so `__name__`
	// rides through natively for both a pinned literal and a multi-name
	// regex selector alike (see nativeLastOverTimeNode's own doc). Wrapping
	// it again would double a Project that is a no-op at best and, for the
	// regex case, would silently re-collapse the very per-name split the
	// native GROUP BY already performed.
	//
	// This is deliberately a SHAPE check (`chplan.IsDerivedShape`), not the
	// `node != chplan.Node(rw)` pointer check an earlier version of this
	// function used. Pointer inequality was a correct proxy only as long as
	// every *chplan.RangeWindow-typed strategy left `node` aliasing `rw`
	// unchanged and only a genuinely different node TYPE (RangeWindowStaleResample)
	// signalled "already canonical". SortedSlabOverTimeLowerer breaks that
	// assumption for first_over_time (cerberus issue #2804): its eligible
	// branch returns `&out`, a shallow COPY of rw with SortedSlabOverTime
	// set — a different pointer, but still a plain *chplan.RangeWindow with
	// the exact same derived (Attributes, [anchor_ts,] Value) output schema
	// rw itself has, still missing MetricName. Under the old pointer check
	// that copy would have wrongly skipped this wrap and silently dropped
	// `__name__` from every sorted-slab first_over_time result — the shape
	// check gets both cases right from the one classifier both this
	// function and the HTTP layer already share.
	if rangeFnPreservesName(c.Func.Name) {
		if !chplan.IsDerivedShape(node, canonicalSampleColumns(s)) {
			return node, nil
		}
		// Wrap whichever *chplan.RangeWindow the strategy actually returned
		// — NOT the original rw unconditionally. node and rw are the SAME
		// pointer for the plain fan-out fallback, but a strategy that
		// returns a shallow copy carrying its own flag (SortedSlabOverTime,
		// DownsampleTier, ...) is a DIFFERENT *chplan.RangeWindow value;
		// wrapping the stale original rw here would silently discard that
		// flag and re-emit the un-optimised fan-out SQL despite the
		// strategy having chosen the faster shape. The type assertion can
		// only fail for a derived-shape node this range-vector call path
		// never produces (every branch above returns rw itself or a
		// *chplan.RangeWindow copy of it), so rw is a safe, unreachable-in-
		// practice fallback rather than a silent behavioural difference.
		target := rw
		if asWindow, ok := node.(*chplan.RangeWindow); ok {
			target = asWindow
		}
		return wrapRangeWindowPreserveName(target, s, preservedNameExpr(target, vs.LabelMatchers, s)), nil
	}
	if guardNameCollision {
		return wrapDropNameCollisionGuard(node, s, ctx, dropNameGuardAnchor(node, rw),
			&chplan.ColumnRef{Name: s.ValueColumn}), nil
	}
	return node, nil
}

// lowerRangeVectorCallFanout builds the query_range gridFanout lowering:
// fan the range function across the request's step grid, then dispatch
// c.Func.Name to its boot-wired strategy. Split out of lowerRangeVectorCall
// to keep that function's cyclomatic complexity under the maintidx budget
// as changes/resets/irate/idelta strategies were added (issue #2759).
//
// Fanning: each anchor in [start, end] (spaced by step) emits one row per
// series with the per-anchor function value. The emitter already supports
// this via OuterRange + Step (the matrix path used by subqueries); we just
// need to flip the switch when LowerAtRange threaded a non-zero step.
// Without this, `rate(m[5m])` over query_range degenerates to a single
// anchor at end_ts and the matrix pivot only sees one sample per series —
// the same root cause as the bare-selector range-mode bug Pool-AK is
// fixing.
//
// BOOT-WIRED native dispatch (PURE polymorphic — no branching here): hand
// the fan-out RangeWindow to the boot-wired strategy for c.Func.Name. The
// decision of WHETHER a native/annotation path is active was made ONCE at
// boot (the relevant chopt feature) and is encoded in the injected
// ctx.lowerers.* impl — there is NO feature-flag / version read AND NO
// nil/presence check here. Every strategy ALWAYS returns a valid lowering:
// the native/annotation impl emits its own node for a shape-eligible window
// (rate/increase/changes/resets/deriv/delta/irate/idelta: timeSeries*ToGrid
// for a shape-eligible window; last_over_time: the SAME
// timeSeriesResampleToGridWithStaleness aggregate ts_grid_resample rides,
// with [range] as the staleness parameter; sum_over_time/avg_over_time/
// first_over_time/stddev_over_time/stdvar_over_time/mad_over_time: the
// sorted-slab decomposition, chplan.RangeWindow.SortedSlabOverTime (cerberus
// issue #2761, widened to this full set by #2804), which has no native
// ts_grid competitor at all;
// changes/resets/irate/idelta additionally fall back to
// chplan.RangeWindow.LagAdjacency for a shape-eligible window when their own
// native path is off or ineligible) and delegates to its embedded fan-out
// fallback for any other shape; the
// fan-out impl returns this RangeWindow unchanged. All intrinsic SHAPE /
// AST-node dispatch lives INSIDE the impl. A rate/increase/changes/resets/
// deriv/delta/irate/idelta native node carries the same
// Func/Range/Step/Start/End/Offset/columns/GroupBy as the fan-out
// RangeWindow — only the emitter differs — and produces the identical
// per-(series, anchor) row shape (proven byte-identical on the chDB
// substrate; see test/spec/promql/native_rate_range_step.txtar and the
// dual-emit parity tests). last_over_time's native node
// (chplan.RangeWindowStaleResample) carries a DIFFERENT shape — it has no
// GroupBy field, grouping instead on the fixed (MetricName, Attributes) pair
// — because it is already the canonical 4-column output, not a windowed
// array feeding an outer reducer; see nativeLastOverTimeNode's own doc.
//
// For a window with no dedicated strategy at all — quantile_over_time (no
// sorted-slab reducer in overTimeArrayValueFrag's switch) and
// min/max/count/present_over_time (already skip the array-fold entirely via
// overTimeDirectAggFrag, so they never need one) — the Rate strategy's
// fan-out fallback returns rw unchanged, so the caller's node stays rw. For
// rate / increase / delta / sum_over_time / avg_over_time / stddev_over_time
// / stdvar_over_time / mad_over_time the returned node IS the lowering
// (native, fixed-accumulator, sorted-slab, or fan-out RangeWindow); all
// eight drop `__name__`, so they never match the name-preservation wrap and
// flow through as-is. last_over_time / first_over_time's returned node also
// IS the lowering when a dedicated strategy fires for them — but unlike
// those eight they DO match the name-preservation wrap (they are the two
// functions that keep `__name__`), so the caller checks whether the
// returned node ALREADY exposes the canonical (MetricName, Attributes,
// Timestamp, Value) shape (`!chplan.IsDerivedShape(node, ...)` below) to
// decide whether the synthesis wrap is now redundant. That check is
// SHAPE-based, not pointer-based, because first_over_time's sorted-slab arm
// returns a plain `*chplan.RangeWindow` copy (a different pointer than rw,
// but the SAME derived shape rw has, still missing MetricName) while
// last_over_time's native arm returns a `*chplan.RangeWindowStaleResample`
// (a different pointer AND a different, already-canonical shape) — a bare
// pointer inequality cannot tell those two apart, and first_over_time is the
// case that makes the difference observable: skipping the wrap for it would
// silently drop `__name__` from every sorted-slab first_over_time result.
//
// The function family is selected by c.Func.Name — pure AST/func dispatch,
// NOT a feature/version branch (that decision is baked into WHICH concrete
// strategy boot wired into each field). Each strategy is always non-nil
// (withDefaults) and keeps its own intrinsic shape-eligibility inside the
// impl. rate / increase / delta / changes / resets / deriv / irate / idelta /
// last_over_time / sum_over_time / avg_over_time / first_over_time /
// stddev_over_time / stdvar_over_time / mad_over_time each route to their
// own boot-wired strategy
// (changes/resets/irate/idelta may ADDITIONALLY resolve to the lagInFrame
// annotation shape, chplan.RangeWindow.LagAdjacency, layered BENEATH each
// function's own native ts_grid strategy — irate/idelta gained their own
// native timeSeriesInstantRateToGrid / timeSeriesInstantDeltaToGrid
// competitor (cerberus issue #2746), so as of that feature all four of
// changes / resets / irate / idelta share the identical three-tier
// Native{Fallback: LagAdjacency{Fallback: Fanout{}}} shape; increase reuses
// rate's timeSeriesRateToGrid aggregate, multiplied back by the window
// seconds; rate/increase/delta may ADDITIONALLY resolve to the
// fixed-accumulator decomposition, chplan.RangeWindow.FixedAccumulatorExtrapolated,
// layered beneath each function's own native ts_grid strategy — delta gained
// its own native ts_grid_delta competitor (cerberus issue #2745), so all
// three of rate / increase / delta share the same three-tier
// Native{Fallback: FixedAccumulator{Fallback: Fanout{}}} shape;
// sum_over_time/avg_over_time/first_over_time/stddev_over_time/
// stdvar_over_time/mad_over_time have no native ts_grid competitor at all —
// their only non-fan-out arm is the sorted-slab decomposition,
// chplan.RangeWindow.SortedSlabOverTime, cerberus issue #2761 (widened to
// this full set by #2804 — see the `case "sum_over_time", ...` arm above for
// why last_over_time stays OUT of this set despite sharing the
// rangeFnPreservesName / __name__-preserving behaviour); last_over_time has
// no such narrowed-fallback sibling of its own — its NativeLastOverTimeLowerer
// embeds the bare fan-out directly); every OTHER range fn (quantile_over_time
// and the direct-aggregate *_over_time family) keeps the fan-out rw via the
// rate strategy's pass-through (those funcs have no native timeSeries*ToGrid
// aggregate, lagInFrame annotation, fixed-accumulator, or sorted-slab
// decomposition proven equivalent, or — for min/max/count/present_over_time —
// need none at all).
func lowerRangeVectorCallFanout(c *parser.Call, s schema.Metrics, ctx lowerCtx, rw *chplan.RangeWindow) chplan.Node {
	applyStepGridFanout(rw, ctx)
	return lowerRangeVectorCallStrategy(c, s, ctx, rw)
}

// lowerRangeVectorCallStrategy hands rw, a window on a query_range grid, to
// the boot-wired strategy for c.Func.Name — lowerRangeVectorCallFanout's
// dispatch, which lowerRangeVectorCall also runs for the one-step grid of a
// range evaluation of one instant.
func lowerRangeVectorCallStrategy(c *parser.Call, s schema.Metrics, ctx lowerCtx, rw *chplan.RangeWindow) chplan.Node {
	// rate/increase/delta are the only functions whose array-fold fallback
	// tier reads chplan.RangeWindow.NativeGroupArray (cerberus issue #2749) —
	// setting it unconditionally here is inert for every other func name,
	// mirroring how ArgAndMaxFusion/VectorAgg thread broadly and no-op where
	// unread (see RangeLowerers.NativeGroupArray's own doc).
	rw.NativeGroupArray = ctx.lowerers.NativeGroupArray
	switch c.Func.Name {
	case "increase":
		return ctx.lowerers.Increase.LowerIncrease(rw, s)
	case "delta":
		return ctx.lowerers.Delta.LowerDelta(rw, s)
	case "changes":
		return ctx.lowerers.Changes.LowerChanges(rw, s)
	case "resets":
		return ctx.lowerers.Resets.LowerResets(rw, s)
	case "deriv":
		return ctx.lowerers.Deriv.LowerDeriv(rw, s)
	case "irate":
		return ctx.lowerers.Irate.LowerIrate(rw, s)
	case "idelta":
		return ctx.lowerers.Idelta.LowerIdelta(rw, s)
	case lastOverTimeWindowFn:
		return ctx.lowerers.LastOverTime.LowerLastOverTime(rw, s)
	// sum_over_time / avg_over_time / first_over_time / stddev_over_time /
	// stdvar_over_time / mad_over_time (cerberus issue #2761, widened by
	// #2804) all ride the SAME OverTimeLowerer — overTimeArrayValueFrag's
	// switch (internal/chsql/range_window.go) already renders every one of
	// their per-window reducers over an arbitrary sliced values array, so
	// the sorted-slab decomposition's `vals` slice (sortedSlabWindowValsFrag)
	// feeds all six identically; only the byte-identical-contract PROOF
	// differs per function (see range_window_sorted_slab_chdb_test.go and
	// duplicate_timestamp_seed_chdb_test.go's dupTSSortedSlabEligible).
	// last_over_time is DELIBERATELY excluded from this list — see the
	// `case "last_over_time"` arm just above and chopt.FeatureSortedSlabOverTime's
	// own doc for why last_over_time's existing native
	// FeatureTSGridLastOverTime arm (a staleness-window resample, not a
	// generic array reduction) already answers the "avoid the array-fold
	// fan-out" question for last_over_time with more precise semantics than
	// a second, competing sorted-slab arm would — extending sorted-slab to
	// it would create two overlapping mechanisms for one function with no
	// precedence rule between them. quantile_over_time / min_over_time /
	// max_over_time / count_over_time / present_over_time stay OUT of this
	// list too: quantile_over_time has no sorted-slab reducer wired in
	// overTimeArrayValueFrag's switch, and min/max/count/present_over_time
	// already skip the array-fold entirely via overTimeDirectAggFrag's
	// direct CH group aggregate (chsql/range_window.go), so they never reach
	// an OverTimeLowerer at all.
	case "sum_over_time", "avg_over_time",
		"first_over_time", "stddev_over_time", "stdvar_over_time", "mad_over_time":
		return ctx.lowerers.OverTime.LowerOverTime(rw, s)
	default:
		return ctx.lowerers.Rate.LowerRate(rw, s)
	}
}

// lowerRangeVectorCallInstant builds the gridSingleAnchor (instant) lowering
// for lowerRangeVectorCall's generic range-vector dispatch: rate / changes /
// resets / deriv (cerberus issue #2748 — predict_linear has its own top-level
// lowering, range_fns.go's lowerPredictLinear, which already routes every
// grid shape including gridSingleAnchor through ctx.lowerers.PredictLinear).
// Split out to keep lowerRangeVectorCall's own cyclomatic complexity down,
// mirroring why lowerRangeVectorCallFanout was split out for the matrix
// shape.
//
// Unlike the fanout dispatcher this does NOT call applyStepGridFanout: rw
// already carries the instant shape it was built with (Step == 0, End
// pinned, Start zero) and must stay that way — fanning would turn it into
// the matrix shape this switch is not for.
//
// BOOT-WIRED native dispatch, mirroring lowerRangeVectorCallFanout exactly:
// no feature-flag or version read here. Each of the four explicit cases
// (changes/resets/deriv) — and rate via the shared default — hands rw to its
// OWN boot-wired strategy; the strategy's Instant field (set only when BOTH
// that function's matrix feature and ts_grid_instant resolved at boot)
// decides internally whether an eligible instant window gets the native
// RangeWindowGridNativeInstant lowering or the unchanged fan-out rw.
//
// Every OTHER function this generic path can reach (last_over_time,
// sum_over_time/avg_over_time, irate/idelta, increase/delta, and the
// first_over_time / *_over_time siblings with no dedicated strategy at all)
// falls to the shared `default: … Rate.LowerRate(rw, s)` branch exactly like
// the fanout dispatcher's own default does. That is safe rather than a
// mis-dispatch: nativeTSGridInstantNode (like nativeTSGridMatrixNode) gates
// on `rw.Func == "rate"`, so calling Rate for a non-rate rw always falls
// through to FanoutRateLowerer, which returns rw unchanged — byte-identical
// to this shape's behaviour before this dispatcher existed, when
// gridSingleAnchor called no strategy at all.
func lowerRangeVectorCallInstant(c *parser.Call, s schema.Metrics, ctx lowerCtx, rw *chplan.RangeWindow) chplan.Node {
	switch c.Func.Name {
	case "changes":
		return ctx.lowerers.Changes.LowerChanges(rw, s)
	case "resets":
		return ctx.lowerers.Resets.LowerResets(rw, s)
	case "deriv":
		return ctx.lowerers.Deriv.LowerDeriv(rw, s)
	default:
		return ctx.lowerers.Rate.LowerRate(rw, s)
	}
}

// nativeTSGridRateNode returns a chplan.RangeWindowGridNative when rw is a
// SHAPE-eligible `rate(<counter>[<range>])` query_range RangeWindow; otherwise
// nil (the NativeRateLowerer then delegates to its embedded fan-out fallback).
// This is the intrinsic query-shape eligibility predicate ONLY — it reads NO
// feature flag or server version. The boot decision of whether the native path
// is active lives in WHICH strategy cmd/cerberus wired (NativeRateLowerer vs
// FanoutRateLowerer); this function is a pure shape classifier called only from
// inside NativeRateLowerer.LowerRate, so it stays on the per-query path under
// the no-feature-branch rule. The predicate is intentionally narrow — every clause
// that fails sends the query down the unchanged fan-out path:
//
//   - rw.Func must be "rate". increase() rides its own dedicated lowerer
//     (NativeIncreaseLowerer, via the shared nativeTSGridMatrixNode
//     eligibility funnel — see its own doc), reusing this same
//     timeSeriesRateToGrid aggregate multiplied back by the window
//     seconds. delta() rides its own dedicated lowerer too
//     (NativeDeltaLowerer, same eligibility funnel, timeSeriesDeltaToGrid —
//     a differential sweep proved the aggregate applies NO counter-reset
//     correction, matching PromQL's extrapolatedRate(isCounter=false,
//     isRate=false), see chopt.FeatureTSGridDelta's own doc).
//   - The window must be the materialised range grid: Step > 0 and both
//     Start and End pinned. (The caller only reaches this with rw in
//     matrix shape, but the guard is explicit so the node's invariants
//     hold regardless of caller.)
//   - rw.Identity must be false (the bare-vector subquery no-op path is
//     not a rate) and rw.Input must be a plain Scan / Filter — the
//     row-shape relation timeSeriesRateToGrid consumes — optionally
//     wrapped in the canonical selector-attributes Project (the always-on
//     resource-attribute merge / outer-by overlay). That Project re-exposes
//     exactly the `(MetricName, Attributes, TimeUnix, Value)` quadruple the
//     native emitter reads from its `FROM (<input>)` subquery, so it is
//     transparent for eligibility. Inputs that route through
//     MetricsAggregate / MetricsHistogramOverTime / MetricsCompare keep
//     their own emit branches.
//
// The OuterRange field is intentionally NOT copied: it is a fan-out-only
// emit knob (the matrix anchor span) that the native grid encodes
// directly via Start/End/Step.
//
// recollapse carries the boot-resolved ts_grid_recollapse decision (see
// NativeRateLowerer.Recollapse): when set, an eligible input additionally has
// its label-shaping Project deferred past the aggregate. It is threaded rather
// than read here for the same reason the native/fan-out choice is — the
// per-query path reads no feature flag.
func nativeTSGridRateNode(rw *chplan.RangeWindow, s schema.Metrics, recollapse bool) *chplan.RangeWindowGridNative {
	return nativeTSGridMatrixNode(rw, "rate", s, recollapse)
}

// nativeTSGridMatrixNode returns a chplan.RangeWindowGridNative when rw is a
// SHAPE-eligible query_range matrix-function RangeWindow whose Func matches
// wantFunc; otherwise nil (the calling Native*Lowerer then delegates to its
// embedded fan-out fallback). It is the generalisation of the rate-only
// predicate to the whole timeSeries*ToGrid matrix family — rate, changes,
// resets — which share ONE node shape (RangeWindowGridNative) and ONE eligibility
// contract: the only per-func difference is the aggregate-name triple the
// emitter selects from chsql.nativeTSGridFn off RangeWindowGridNative.Func (the
// plain ToGrid name plus the -State/-Merge pair the deferred-shaping shape
// needs).
//
// Like the rate predicate it reads NO feature flag or server version — the
// boot decision of whether the native path is active lives in WHICH strategy
// cmd/cerberus wired (Native*Lowerer vs Fanout*Lowerer); this is a pure shape
// classifier called only from inside a Native*Lowerer. The clauses, every one
// of which sends the query down the unchanged fan-out path on failure:
//
//   - rw.Func must equal wantFunc. The caller passes its own family token
//     ("rate" / "changes" / "resets"), so a rate strategy never claims a
//     changes window and vice versa. The 4th aggregate param binds to the
//     PromQL matrix [range] (rw.Range) for ALL three (NOT a 5m staleness
//     lookback — that is the bare-selector resample shape, a different node).
//   - The window must be the materialised range grid: Step > 0 and both Start
//     and End pinned.
//   - rw.Identity must be false (the bare-vector subquery no-op path) and
//     rw.Input must be a plain Scan / Filter, optionally wrapped in the
//     canonical selector-attributes Project — the row-shape relation the
//     native emitter consumes.
//
// The OuterRange field is intentionally NOT copied: it is a fan-out-only emit
// knob (the matrix anchor span) that the native grid encodes directly via
// Start/End/Step.
//
// recollapse is the boot-resolved ts_grid_recollapse decision. This function is
// the ONLY construction site for RangeWindowGridNative, which makes it the single
// eligibility funnel for the deferred label-shaping shape: with recollapse set
// AND the input carrying a hoistable shaping Project, the node additionally
// gets Recollapse + a widened raw GroupBy (see [hoistShaping]). Every miss
// keeps the unchanged two-level node — the hoist is purely additive, and never
// falls back to "no native node at all".
func nativeTSGridMatrixNode(rw *chplan.RangeWindow, wantFunc string, s schema.Metrics, recollapse bool) *chplan.RangeWindowGridNative {
	if rw.Func != wantFunc {
		return nil
	}
	if rw.Identity || rw.Step <= 0 || rw.Start.IsZero() || rw.End.IsZero() {
		return nil
	}
	// The aggregate extrapolates to the edges of the window it reads, never
	// past a window cut back to the stored range.
	if rw.StartBeyond != 0 || rw.EndBeyond != 0 {
		return nil
	}
	// timeSeries*ToGrid (here timeSeriesRateToGrid / timeSeriesPredictLinearToGrid
	// per wantFunc) takes grid_step and window as whole-second integers and its
	// start/end as whole-second DateTime bounds (nativeGridTimeBoundFrag), so a
	// sub-second Step, matrix [range] (rw.Range), or Offset has no faithful
	// native representation — see NativeStalenessLowerer.LowerStaleness for the
	// verified failure mode (issue #3068). Falling back to nil routes to the
	// fan-out RangeWindow, which fans out at nanosecond precision instead.
	if !wholeSeconds(rw.Step) || !wholeSeconds(rw.Range) || !wholeSeconds(rw.Offset) || !wholeSecondInstant(rw.Start) {
		return nil
	}
	if !isNativeRateInput(rw.Input, s) {
		return nil
	}
	// A DELTA-temporality counter needs the per-row runtime branch
	// chsql.CounterOrDeltaSum applies (see issue #1628); ClickHouse's
	// timeSeries*ToGrid aggregates have no such per-row branch, so any
	// window that carries a TemporalityColumn falls back to the fan-out
	// path unconditionally rather than risk emitting the CUMULATIVE-only
	// answer for a DELTA series. This is a correctness guard, not a shape
	// classifier: it fires even for a CUMULATIVE-temporality window,
	// trading the native path's performance for the runtime branch that
	// proves the answer right regardless of what the data turns out to be.
	if rangeWindowTemporalityColumn(rw) != "" {
		return nil
	}
	input, groupBy := rw.Input, rw.GroupBy
	var recollapseProjections []chplan.Projection
	if recollapse {
		if hoisted, projections, rawGroupBy, ok := hoistShaping(rw, s); ok {
			input, recollapseProjections, groupBy = hoisted, projections, rawGroupBy
		}
	}
	if input.RowType().Open {
		var ok bool
		input, ok = closeNativeMatrixInput(input, groupBy, s)
		if !ok {
			return nil
		}
	}
	return &chplan.RangeWindowGridNative{
		Input:           input,
		Func:            rw.Func,
		Range:           rw.Range,
		Step:            rw.Step,
		Start:           rw.Start,
		End:             rw.End,
		Offset:          rw.Offset,
		TimestampColumn: rw.TimestampColumn,
		ValueColumn:     rw.ValueColumn,
		GroupBy:         groupBy,
		// Recollapse is empty unless the shaping hoist fired, and an empty
		// Recollapse emits byte-for-byte the pre-hoist two-level shape.
		Recollapse: recollapseProjections,
		// Scalars carries predict_linear's literal horizon t (empty for
		// rate/changes/resets/deriv). The native emitter threads it into
		// timeSeriesPredictLinearToGrid's 5th parametric arg; the caller
		// (NativePredictLinearLowerer) gates eligibility to a whole-second
		// literal before reaching here, so any element present is native-safe.
		Scalars: rw.Scalars,
	}
}

// closeNativeMatrixInput gives the native matrix emitter a truthful closed
// child schema when label-shaping hoist exposes the raw Scan / Filter(Scan).
// GroupBy owns every raw identity and recollapse dependency at this boundary;
// timestamp and value are the remaining physical aggregate inputs. Matcher
// columns stay below this Project and therefore remain in scope.
func closeNativeMatrixInput(input chplan.Node, groupBy []chplan.Expr, s schema.Metrics) (chplan.Node, bool) {
	names := make([]string, 0, len(groupBy)+2)
	seen := map[string]bool{}
	for _, expr := range groupBy {
		ref, ok := expr.(*chplan.ColumnRef)
		if !ok || ref.Name == "" {
			return nil, false
		}
		if !seen[ref.Name] {
			names = append(names, ref.Name)
			seen[ref.Name] = true
		}
	}
	for _, name := range []string{s.TimestampColumn, s.ValueColumn} {
		if name == "" {
			return nil, false
		}
		if !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}

	declared := chplan.Schema{Columns: metricRoles(s)}
	columns := make([]chplan.Column, len(names))
	for i, name := range names {
		columns[i] = chplan.Column{Name: name}
		if column, ok := declared.ByName(name); ok {
			columns[i] = column
		}
	}
	return closeToColumns(input, columns), true
}

// closeToColumns wraps input in a Project that re-declares exactly
// `columns` — each read by name and aliased to itself — so the node above
// sees a CLOSED schema carrying those columns' roles and nothing else. It
// is the one spelling of "close a raw Scan / Filter(Scan) to a declared
// column set": the native matrix and instant grid nodes and the native
// staleness resample all sit directly on a selector whose custom schema may
// have left it a raw Scan, and each needs its public sample roles resolvable
// above any matcher Filter without narrowing the columns that Filter reads.
func closeToColumns(input chplan.Node, columns []chplan.Column) *chplan.Project {
	projections := make([]chplan.Projection, len(columns))
	for i, column := range columns {
		projections[i] = chplan.Projection{Expr: &chplan.ColumnRef{Name: column.Name}, Alias: column.Name}
	}
	return &chplan.Project{Input: input, Projections: projections, Roles: columns}
}

// nativeTSGridInstantNode returns a chplan.RangeWindowGridNativeInstant when rw
// is a SHAPE-eligible INSTANT `rate(<counter>[<range>])` (or changes / resets /
// deriv / predict_linear) RangeWindow; otherwise nil (the calling
// Native*Lowerer then delegates to its embedded Fallback). It is the
// single-anchor sibling of [nativeTSGridMatrixNode] — the same eligibility
// contract, with the grid-shape clause inverted (instant rather than
// materialised range grid) and no Recollapse: the deferred label-shaping
// hoist exists to amortise the aggregate's cost across many grid points, a
// concern that does not apply to a query with exactly one.
//
// Like nativeTSGridMatrixNode it reads NO feature flag or server version —
// the boot decision of whether the instant arm is active lives in whether
// cmd/cerberus set the calling Native*Lowerer's own Instant field (true only
// when BOTH that function's matrix feature — ts_grid_range / ts_grid_changes
// / ts_grid_resets / ts_grid_deriv / ts_grid_predict_linear — AND
// ts_grid_instant resolved at boot; see chopt.FeatureTSGridInstant's own
// doc). This function is a pure shape classifier called only from inside a
// Native*Lowerer whose Instant field is already true. The clauses, every one
// of which sends the query down the unchanged fan-out path on failure:
//
//   - rw.Func must equal wantFunc, and wantFunc must be one of "rate",
//     "changes", "resets", "deriv", "predict_linear" — the exact set cerberus
//     issue #2748 scoped instant coverage to. "increase" and "delta" are
//     deliberately excluded (see chplan.RangeWindowGridNativeInstant's own
//     doc); no caller passes them here today, but the guard is explicit
//     rather than assumed.
//   - The window must be genuinely instant: Step == 0 and End pinned (the
//     gridSingleAnchor shape — see rangeGridShapeFor). A materialised range
//     grid (Step > 0) is nativeTSGridMatrixNode's own territory.
//   - rw.Range and rw.Offset must be whole seconds — the same clause
//     nativeTSGridMatrixNode and nativeLastOverTimeNode apply (issue #3068):
//     the native aggregate's window arguments are second-resolution, so a
//     sub-second value would be truncated rather than honoured.
//   - rw.Identity must be false and rw.Input must be a plain Scan / Filter,
//     optionally wrapped in the canonical selector-attributes Project — the
//     same row-shape relation nativeTSGridMatrixNode requires
//     (isNativeRateInput).
//   - the RoleTemporality input must be absent — mirrors nativeTSGridMatrixNode's
//     identical guard: the native aggregate has no DELTA-temporality runtime
//     branch (issue #1628), so a temporality-bearing window stays on the
//     fan-out unconditionally rather than risk the CUMULATIVE-only answer.
//     This is a pure shape-classifier guard, same as nativeTSGridMatrixNode's:
//     it is the CALLER (NativeRateLowerer.LowerRate) that narrows a
//     temporality-bearing instant rate() window with a CUMULATIVE/DELTA union
//     split (cerberus issue #2843), by calling this function with a
//     temporality-cleared copy — exactly how it already narrows the matrix
//     case via nativeTSGridRateNode. changes/resets/deriv/predict_linear are
//     never temporality-gated at all (counterTemporalityRangeFn), so this
//     guard only ever fires for rate() on a schema with
//     AggregationTemporalityColumn set, and only when called directly with
//     the original (uncleared) rw.
func nativeTSGridInstantNode(rw *chplan.RangeWindow, wantFunc string, s schema.Metrics) *chplan.RangeWindowGridNativeInstant {
	if rw.Func != wantFunc {
		return nil
	}
	if rw.Identity || rw.Step > 0 || rw.End.IsZero() {
		return nil
	}
	// As in nativeTSGridMatrixNode, the aggregate cannot extrapolate past a
	// window cut back to the stored range.
	if rw.StartBeyond != 0 || rw.EndBeyond != 0 {
		return nil
	}
	// Same whole-second contract as nativeTSGridMatrixNode /
	// nativeLastOverTimeNode (issue #3068): the native aggregate takes
	// second-resolution window arguments, so a sub-second range or offset
	// would be truncated — a 500ms range becomes a 0s window — while the
	// fan-out path keeps nanosecond precision. Fall back rather than answer
	// wrong.
	if !wholeSeconds(rw.Range) || !wholeSeconds(rw.Offset) || !wholeSecondInstant(rw.End) {
		return nil
	}
	if !isNativeRateInput(rw.Input, s) {
		return nil
	}
	if rangeWindowTemporalityColumn(rw) != "" {
		return nil
	}
	input := rw.Input
	if input.RowType().Open {
		// A resource-empty custom schema deliberately leaves the selector as
		// a raw Scan. Close its public sample boundary here, above any matcher
		// Filter, so the native node can resolve the physical value role
		// without narrowing columns needed by that predicate.
		input = closeToColumns(input, metricRoles(s))
	}
	return &chplan.RangeWindowGridNativeInstant{
		Input:           input,
		Func:            rw.Func,
		Range:           rw.Range,
		Anchor:          rw.End,
		Offset:          rw.Offset,
		TimestampColumn: rw.TimestampColumn,
		ValueColumn:     rw.ValueColumn,
		GroupBy:         rw.GroupBy,
		// Scalars carries predict_linear's whole-second literal horizon t
		// (empty for rate/changes/resets/deriv); the caller
		// (NativePredictLinearLowerer) gates eligibility to that literal
		// domain before reaching here, mirroring nativeTSGridMatrixNode.
		Scalars: rw.Scalars,
	}
}

// nativeLastOverTimeNode returns a chplan.RangeWindowStaleResample when rw is a
// SHAPE-eligible query_range `last_over_time(<v>[<range>])` RangeWindow;
// otherwise nil (NativeLastOverTimeLowerer then delegates to its embedded
// fan-out fallback). Unlike nativeTSGridMatrixNode's family (which builds a
// RangeWindowGridNative), this reuses the SAME native aggregate
// FeatureTSGridResample's NativeStalenessLowerer already rides
// (timeSeriesResampleToGridWithStaleness) — last_over_time's "most recent
// in-window sample, absent when none" contract IS that aggregate's own
// contract, with the matrix [range] supplying the staleness parameter
// (Lookback) in place of the bare-selector shape's fixed 5m instantLookback.
//
// Like nativeTSGridMatrixNode it reads NO feature flag or server version —
// the boot decision lives in WHICH strategy cmd/cerberus wired
// (NativeLastOverTimeLowerer vs FanoutLastOverTimeLowerer); this is a pure
// shape classifier called only from inside NativeLastOverTimeLowerer. Every
// clause that fails sends the query down the unchanged fan-out path:
//
//   - rw.Func must be "last_over_time" (the caller's own dispatch already
//     guarantees this; kept explicit so the classifier is total on its own).
//   - The window must be the materialised range grid: Step > 0 and both
//     Start and End pinned.
//   - rw.Identity must be false and rw.Input must be a plain Scan / Filter,
//     optionally wrapped in the canonical selector-attributes Project — the
//     row-shape relation the native emitter consumes (isNativeRateInput).
//   - rw.GroupBy must be EXACTLY the plain [Attributes] key.
//     chplan.RangeWindowStaleResample groups by its child's fixed
//     (RoleMetricName, RoleAttributes) pair — unlike RangeWindowGridNative it carries no
//     GroupBy field at all, so it cannot express a widened key.
//     last_over_time never widens rw.GroupBy in practice
//     (rangeFnCollidesOnNameDrop is unconditionally false for a
//     name-preserving function — see rangeFnPreservesName), but the check is
//     kept explicit rather than assumed.
//   - the RoleTemporality input must be absent. last_over_time is not among
//     counterTemporalityRangeFn's members (it never applies the
//     counter-reset rule), so this is normally already true; kept as the
//     same defensive guard nativeTSGridMatrixNode applies.
//   - rw.DeltaPrefixAggregateInput, rw.Variants, rw.ScalarExprs and
//     rw.Scalars must all be empty/nil: none of DELTA-prefix
//     reconstruction, LogQL variant fusion, or a scalar argument apply to
//     last_over_time, and RangeWindowStaleResample has no field for any of
//     them.
//
// The OuterRange field is intentionally NOT copied, mirroring
// nativeTSGridMatrixNode: it is a fan-out-only emit knob the native grid
// encodes directly via Start/End/Step.
//
// The node's output is ALREADY the canonical 4-column Sample shape
// (MetricName, Attributes, RoleTimestamp, RoleValue) — its GROUP BY reads the
// real per-row MetricName column, so it carries `__name__` through natively
// for both a single pinned name and a multi-name regex selector alike. The
// caller (NativeLastOverTimeLowerer.LowerLastOverTime) therefore returns it
// directly rather than routing it through wrapRangeWindowPreserveName, which
// exists to SYNTHESISE that same shape only for the plain fan-out
// RangeWindow (whose own output carries no MetricName column at all).
func nativeLastOverTimeNode(rw *chplan.RangeWindow, s schema.Metrics) *chplan.RangeWindowStaleResample {
	if rw.Func != lastOverTimeWindowFn {
		return nil
	}
	if rw.Identity || rw.Step <= 0 || rw.Start.IsZero() || rw.End.IsZero() {
		return nil
	}
	// The timeSeries*ToGrid family (this node renders through
	// timeSeriesResampleToGridWithStaleness) takes step_s/window_s as
	// whole-second integers, so a sub-second Step or Range (last_over_time's
	// matrix [range] literal, which becomes this node's Lookback) has no
	// faithful native representation — see NativeStalenessLowerer.LowerStaleness
	// for the verified failure mode (issue #3068). The fan-out RangeWindow this
	// function's caller (NativeLastOverTimeLowerer.LowerLastOverTime) falls back
	// to on nil fans out at nanosecond precision instead.
	if !wholeSeconds(rw.Step) || !wholeSeconds(rw.Range) || !wholeSeconds(rw.Offset) || !wholeSecondInstant(rw.Start) {
		return nil
	}
	if !isNativeRateInput(rw.Input, s) {
		return nil
	}
	if rangeWindowTemporalityColumn(rw) != "" {
		return nil
	}
	if len(rw.GroupBy) != 1 || !isIdentityColumnRef(rw.GroupBy[0], s.AttributesColumn) {
		return nil
	}
	if rw.DeltaPrefixAggregateInput != nil || len(rw.Variants) != 0 ||
		len(rw.ScalarExprs) != 0 || len(rw.Scalars) != 0 {
		return nil
	}
	return &chplan.RangeWindowStaleResample{
		Input:    closedStaleResampleInput(rw.Input, s.MetricNameColumn, s.AttributesColumn, rw.TimestampColumn, rw.ValueColumn),
		Start:    rw.Start,
		End:      rw.End,
		Step:     rw.Step,
		Lookback: rw.Range,
		Offset:   rw.Offset,
	}
}

// isNativeRateInput reports whether n is an input the native
// timeSeriesRateToGrid emitter can consume directly. That is a plain
// Scan / Filter chain ([isPlainScanFilter]) OPTIONALLY wrapped in the
// canonical selector-attributes Project ([isCanonicalSampleProject]) —
// the always-on resource-attribute merge / outer-by overlay
// [augmentSelectorAttributes] inserts above the Filter. The native
// emitter reads its input as `FROM (<input>)` selecting the canonical
// `(MetricName, Attributes, TimeUnix, Value)` aliases, so that Project is
// transparent: peeling it for the eligibility check keeps the native path
// firing once the resource arm is active, instead of silently regressing
// the query to the heavier arrayJoin fan-out (the experimental flag's
// whole point is the lighter native aggregate).
func isNativeRateInput(n chplan.Node, s schema.Metrics) bool {
	for {
		switch node := n.(type) {
		case *chplan.Project:
			if !isCanonicalSampleProject(node, s) && !isClassicBucketFanoutProject(node, s) {
				return false
			}
			n = node.Input
		case *chplan.Filter:
			n = node.Input
		case *chplan.Scan:
			return true
		default:
			return false
		}
	}
}

// isCanonicalSampleProject reports whether p is the canonical
// selector-attributes Project: exactly four projections aliased to the
// schema's MetricName / Attributes / Timestamp / Value columns (the
// quadruple [augmentSelectorAttributes] and the histogram-companion
// projects emit). Only the alias SET is checked — not the Attributes
// expression — because the native emitter consumes the column by NAME
// from its subquery regardless of how the map was rebound (bare column,
// resource merge, or outer-by overlay).
func isCanonicalSampleProject(p *chplan.Project, s schema.Metrics) bool {
	if len(p.Projections) != 4 {
		return false
	}
	want := map[string]struct{}{
		s.MetricNameColumn: {},
		s.AttributesColumn: {},
		s.TimestampColumn:  {},
		s.ValueColumn:      {},
	}
	for _, proj := range p.Projections {
		if _, ok := want[proj.Alias]; !ok {
			return false
		}
		delete(want, proj.Alias)
	}
	return len(want) == 0
}

// counterTemporalityRangeFn reports whether a range function reads its
// window as a COUNTER — i.e. whether its per-window arithmetic differs
// between a CUMULATIVE and a DELTA AggregationTemporality, and so needs
// chplan.RoleTemporality threaded through the child schema to the emitter's
// runtime branch (chsql.CounterOrDeltaSum for the whole-window sum
// rate/increase reduce, chsql.CounterOrDeltaPairDelta for irate's
// last-two-samples pair).
//
// The set is exactly PromQL's counter functions. `delta` and `idelta`
// are deliberately absent: both are gauge functions that never applied
// the counter-reset rule, so neither has a temporality-dependent branch
// to make. `resets` / `changes` are absent for the same reason — they
// count shape events in the raw sample series rather than reconstructing
// an increase from it. See issues #1628 and #1963.
func counterTemporalityRangeFn(name string) bool {
	switch name {
	case "rate", "increase", "irate":
		return true
	}
	return false
}

// resolveUnambiguousScanTable resolves vs to the single physical table its
// selector routing collapses to, or "" when it doesn't collapse to exactly
// one. It calls the SAME resolveSelectorRouting the inner lowerVectorSelector
// is about to call for this exact selector, so no caller of this function
// ever disagrees with the real lowering about which table(s) the selector
// resolves to — see rangeCtx.wantsTemporalityColumn's doc for why this has
// to run BEFORE lowerVectorSelector rather than inspect its output.
//
// Shared by rangeVectorCounterTemporalityColumn (accepts Sum/Histogram, for
// irate()/idelta()/rate()/increase()'s temporality-aware reads) and
// rangeVectorSingleGaugeTable (accepts Gauge, for last_over_time()'s
// downsample-tier eligibility — cerberus issue #2858) so the two callers can
// never disagree about what "an unambiguous scan" means. A caller-visible
// resolveSelectorRouting error is not this function's to report — the real
// lowerVectorSelector call right after it will hit the identical error and
// report it through the normal path — so an error conservatively answers ""
// instead.
func resolveUnambiguousScanTable(vs *parser.VectorSelector, s schema.Metrics, ctx lowerCtx) string {
	metricName := metricNameFromMatchers(vs.LabelMatchers)
	if hasUnpinnedMetricNameMatcher(vs.LabelMatchers) && s.HistogramTable != "" {
		// The regex-histogram fan-out (lowerRegexHistogramSelector) unions
		// several arms — never a single unambiguous scan.
		return ""
	}
	tables := s.TablesForUnknownName()
	if metricName != "" {
		tables = s.TablesFor(metricName)
	}
	route, err := resolveSelectorRouting(metricName, s, ctx, tables, vs.LabelMatchers)
	if err != nil || len(route.tables) != 1 {
		return ""
	}
	// The `_bucket` fan-out (wrapHistogramBucketFanout) and the `_count` /
	// `_sum` / exp-histogram companion routing (buildHistogramCompanionArm,
	// lowerCompanionUnion, expHistogramSelectorRouting) all pre-merge
	// resource attributes themselves and pass augmentSelectorAttributes a
	// ctx with attributesPreMerged set — which makes selectorAttributesExpr
	// return the bare Attributes ColumnRef, taking augmentSelectorAttributes'
	// EARLY RETURN before it ever reaches a column-widening branch.
	// route.tables reporting a single table doesn't rule any of these out
	// (the companion-union case still reports route.tables == [HistogramTable]
	// even though its real output is a multi-column UnionAll with a second
	// arm). Restricting eligibility to a route with NONE of these set is what
	// keeps this to the plain-selector path augmentSelectorAttributes
	// actually widens.
	if route.bucketSuffixed != "" || route.companionValueColumn != "" || route.expHistogramCompanion {
		return ""
	}
	return route.tables[0]
}

// rangeVectorCounterTemporalityColumn reports which column
// the RangeWindow child schema should identify as chplan.RoleTemporality for a
// counterTemporalityRangeFn call over vs, or "" when none applies.
//
// The column only applies when resolveUnambiguousScanTable resolves to the
// Sum or (classic) Histogram table: a Gauge-table scan carries no
// AggregationTemporality column in production, the exp-histogram /
// companion-union arms stay out of #1628's scope (see the nil-temporality
// call sites in histogram_quantile_range.go / histogram_quantile_native_window.go),
// and the (Gauge, Sum) Scan.UnionTables ambiguous-routing shape (an
// unsuffixed metric name that could live in either table) deliberately drops
// the Sum-only column from its projection so the union's column list still
// matches — resolveUnambiguousScanTable's own len(route.tables) != 1 check
// answers "" for exactly that shape.
func rangeVectorCounterTemporalityColumn(vs *parser.VectorSelector, s schema.Metrics, ctx lowerCtx) string {
	if s.AggregationTemporalityColumn == "" {
		return ""
	}
	table := resolveUnambiguousScanTable(vs, s, ctx)
	if table != s.SumTable && table != s.HistogramTable {
		return ""
	}
	return s.AggregationTemporalityColumn
}

// rangeVectorSingleGaugeTable reports whether vs resolves to an unambiguous
// Gauge-table scan — last_over_time()'s downsample-tier eligibility
// counterpart of rangeVectorCounterTemporalityColumn's Sum/Histogram check
// (cerberus issue #2858). last_over_time() is temporality-agnostic by
// definition (schema.DownsampleTierTemporalityColumn's own doc), so unlike
// irate()/idelta() — which stay Sum/Histogram-only, since a gauge has no
// counter-reset rule for either — it is ALSO eligible for the tier over a
// Gauge-table resolution.
func rangeVectorSingleGaugeTable(vs *parser.VectorSelector, s schema.Metrics, ctx lowerCtx) bool {
	if s.GaugeTable == "" {
		return false
	}
	return resolveUnambiguousScanTable(vs, s, ctx) == s.GaugeTable
}

// noRecollapse spells out the [nativeTSGridMatrixNode] recollapse argument for
// the range functions with no -State/-Merge pair proven exact under merged
// partial states (see chsql.nativeTSGridFn): only rate is re-collapse-eligible
// today, so every other family passes this rather than a bare false.
const noRecollapse = false

// hoistShaping attempts the deferred-label-shaping rewrite on rw: it peels the
// label-shaping Project off rw.Input so the shaping tower can be re-evaluated
// once per raw SERIES above the aggregate instead of once per raw ROW beneath
// it, returning the peeled input, the deferred projections, and the widened raw
// GroupBy the three-level emit needs.
//
// The peel is re-validated with [isNativeRateInput] because peeling changes
// what the input chain IS: that predicate accepts a Scan / Filter chain wrapped
// in AT MOST ONE canonical Project, so a chain carrying a second relation under
// the shaping Project (an intervening Limit, or a nested Project) reads as
// eligible before the peel and ineligible after it, and handing the emitter a
// relation it cannot read is a production 502.
//
// Today the caller's own [isNativeRateInput] check IMPLIES this one: the only
// Project it tolerates is the canonical one, which is the same Project the
// classifier peels. The re-validation is the coupling guard for that
// implication, which nothing else enforces — the two predicates accept
// deliberately different sets (the classifier does not require the canonical
// four-alias set, only an identity timestamp/value pass-through), so widening
// either one would otherwise silently break it.
func hoistShaping(rw *chplan.RangeWindow, s schema.Metrics) (input chplan.Node, recollapse []chplan.Projection, rawGroupBy []chplan.Expr, ok bool) {
	hoisted, projections, raw, ok := hoistableShapingProject(rw.Input, rw.GroupBy, rw.TimestampColumn, rw.ValueColumn)
	if !ok {
		return nil, nil, nil, false
	}
	if !isNativeRateInput(hoisted, s) {
		return nil, nil, nil, false
	}
	return hoisted, projections, raw, true
}

// hoistableShapingProject classifies in as a label-shaping Project whose
// per-row work can be deferred past a native grid aggregate, returning the
// relation BELOW it, the shaping expressions to re-evaluate above the aggregate
// (each aliased to the output column name it replaces), and the RAW grouping
// keys the aggregate must group on instead of the shaped ones.
//
// The rewrite is only value-preserving under a narrow set of conditions, and
// every one of them is a REFUSAL rather than a repair — the caller keeps the
// unchanged two-level shape, which is correct at the old cost:
//
//   - in is a Project with projections and NO Replacements. Replacements
//     rebind columns in place on the PASS-THROUGH row shape and are only
//     meaningful when Projections is empty (see chplan.Project), so a node
//     carrying both is malformed — refuse rather than guess which slot names
//     the row shape.
//   - Every groupBy entry is a plain ColumnRef naming one of the Project's
//     aliases, and no key repeats. A computed key, or a key the Project does
//     not define, cannot be split into a shaped half and a raw half.
//   - timestampCol and valueCol pass through as EXACT identity ColumnRefs.
//     This is the load-bearing discriminator against the histogram-companion
//     Project ([wrapHistogramCompanionProject]), which emits the same four
//     canonical aliases over the same shaping tower but derives Value as
//     `toFloat64(<Count>)`: hoisting that one would strip both the cast and
//     the rename, feeding the aggregate a column that is not there.
//   - At least one group key is genuinely shaped (its Project expression is
//     not an identity ColumnRef) and the shaping reads at least one column.
//     There is nothing to defer otherwise, and a constant tower would
//     re-collapse every series onto a single key.
//   - No pass-through key is read by the shaping. A group key is classified as
//     a shaping INPUT the moment some deferred expression reads it
//     (chplan.RangeWindowGridNative.PartitionRecollapseGroupBy), and shaping inputs
//     never surface above the merge level, so such a key would silently drop out
//     of the output series identity.
//
// The returned rawGroupBy lists the pass-through keys first (in groupBy order),
// then the raw columns the shaping reads in first-seen order. The output column
// NAME set is therefore unchanged by the hoist; only the internal key ORDER can
// differ from the pre-hoist one.
func hoistableShapingProject(in chplan.Node, groupBy []chplan.Expr, timestampCol, valueCol string) (input chplan.Node, recollapse []chplan.Projection, rawGroupBy []chplan.Expr, ok bool) {
	proj, isProject := in.(*chplan.Project)
	if !isProject || len(proj.Projections) == 0 || len(proj.Replacements) > 0 {
		return nil, nil, nil, false
	}
	byAlias := make(map[string]chplan.Expr, len(proj.Projections))
	for _, p := range proj.Projections {
		if p.Alias == "" {
			return nil, nil, nil, false
		}
		if _, dup := byAlias[p.Alias]; dup {
			return nil, nil, nil, false
		}
		byAlias[p.Alias] = p.Expr
	}
	// An absent alias fails the identity check as well: byAlias yields a nil
	// Expr, which is not a *chplan.ColumnRef.
	if !isIdentityColumnRef(byAlias[timestampCol], timestampCol) || !isIdentityColumnRef(byAlias[valueCol], valueCol) {
		return nil, nil, nil, false
	}

	var passThrough []string
	seenKey := make(map[string]struct{}, len(groupBy))
	for _, g := range groupBy {
		ref, isRef := g.(*chplan.ColumnRef)
		if !isRef {
			return nil, nil, nil, false
		}
		if _, dup := seenKey[ref.Name]; dup {
			return nil, nil, nil, false
		}
		seenKey[ref.Name] = struct{}{}
		shaped, defined := byAlias[ref.Name]
		if !defined {
			return nil, nil, nil, false
		}
		if isIdentityColumnRef(shaped, ref.Name) {
			passThrough = append(passThrough, ref.Name)
			continue
		}
		recollapse = append(recollapse, chplan.Projection{Expr: shaped, Alias: ref.Name})
	}
	if len(recollapse) == 0 {
		return nil, nil, nil, false
	}

	var rawRefs []string
	rawSeen := make(map[string]struct{}, len(recollapse))
	for _, p := range recollapse {
		chplan.InspectExpr(p.Expr, func(x chplan.Expr) bool {
			ref, isRef := x.(*chplan.ColumnRef)
			if !isRef {
				return true
			}
			if _, dup := rawSeen[ref.Name]; !dup {
				rawSeen[ref.Name] = struct{}{}
				rawRefs = append(rawRefs, ref.Name)
			}
			return true
		})
	}
	if len(rawRefs) == 0 {
		return nil, nil, nil, false
	}
	for _, name := range passThrough {
		if _, shapingInput := rawSeen[name]; shapingInput {
			return nil, nil, nil, false
		}
	}

	rawGroupBy = make([]chplan.Expr, 0, len(passThrough)+len(rawRefs))
	for _, name := range passThrough {
		rawGroupBy = append(rawGroupBy, &chplan.ColumnRef{Name: name})
	}
	for _, name := range rawRefs {
		rawGroupBy = append(rawGroupBy, &chplan.ColumnRef{Name: name})
	}
	return proj.Input, recollapse, rawGroupBy, true
}

// isIdentityColumnRef reports whether x is exactly `ColumnRef(name)` — the
// shape a projection takes when it carries a column through untouched.
func isIdentityColumnRef(x chplan.Expr, name string) bool {
	ref, ok := x.(*chplan.ColumnRef)
	return ok && ref.Name == name
}

// rangeFnPreservesName reports whether a PromQL range function keeps
// `__name__` on its output. Mirrors upstream:
//
//	prometheus/prometheus@cerberus-parser/promql/engine.go
//	`dropName := (e.Func.Name != "last_over_time" && e.Func.Name != "first_over_time")`
func rangeFnPreservesName(fn string) bool {
	return fn == lastOverTimeWindowFn || fn == "first_over_time"
}

// preservedNameExpr picks the expression a preserve-name wrapper should
// project as the MetricName column, for the LEAF shape — a range function
// applied directly to a matrix selector, where the matchers are in scope.
//
// A single `__name__="x"` equality matcher pins the same name onto every
// row, so a literal is enough and the window's grouping key is left
// alone. Anything else — `__name__=~"a|b"`, or a selector carrying no
// name matcher — spans several metrics whose names differ per series. A
// literal cannot express that: `last_over_time({__name__=~"a|b"}[5m])`
// would answer with rows whose `__name__` is absent, and, worse, two
// metrics sharing an attribute set would collapse into a single series
// because MetricName is not part of the grouping key. So the name rides
// through the window on the group key and is projected per row.
//
// The SPINE sibling of this function is [subqueryPreservedNameExpr] in
// subquery.go: an outer reducer over a subquery has no matcher context at
// all (its input is another lowered plan, not a selector), so it always
// takes the per-series column route — widening every RangeWindow between
// the reducer and the name-bearing Project. Same design, applied one
// level down.
func preservedNameExpr(rw *chplan.RangeWindow, ms []*labels.Matcher, s schema.Metrics) chplan.Expr {
	if name := metricNameFromMatchers(ms); name != "" {
		return &chplan.LitString{V: name}
	}
	if s.MetricNameColumn == "" {
		// A schema with no metric-name column has no per-series name to
		// carry; the literal keeps the canonical 4-column shape intact.
		return &chplan.LitString{V: ""}
	}
	return appendNameGroupKey(rw, s)
}

// appendNameGroupKey adds `MetricName` to a RangeWindow's grouping key so
// the windowed-array emitter projects it per row (the emitter projects
// exactly the group keys, so a column absent from GroupBy is absent from
// the window's output relation). Idempotent: a window that already groups
// on the name keeps a single key. Returns the ColumnRef a caller projects.
func appendNameGroupKey(rw *chplan.RangeWindow, s schema.Metrics) *chplan.ColumnRef {
	nameRef := &chplan.ColumnRef{Name: s.MetricNameColumn}
	for _, g := range rw.GroupBy {
		if isIdentityColumnRef(g, s.MetricNameColumn) {
			return nameRef
		}
	}
	rw.GroupBy = append(append(make([]chplan.Expr, 0, len(rw.GroupBy)+1), rw.GroupBy...), nameRef)
	return nameRef
}

// wrapRangeWindowPreserveName wraps a RangeWindow with a canonical
// 4-column Project that projects `name` as the MetricName column, so the
// HTTP-layer `wrapWithSampleProjection` recognises the canonical shape
// and preserves `__name__` on the wire. Used by `last_over_time` /
// `first_over_time` — at the leaf (lowerRangeVectorCall) and over a
// subquery spine (lowerOuterRangeFnOverSubquery) — to mirror Prom's
// `dropName=false` for those two fns. `name` is either a literal (a
// pinned `__name__=` matcher) or a ColumnRef the window now carries on
// its grouping key.
//
// The matrix-shape RangeWindow (OuterRange > 0) carries per-row anchors
// in the `anchor_ts` column; the instant shape doesn't expose a real
// TimeUnix at all (the SQL emits only Attributes + Value), so the
// projection synthesises one via the same `now64() - 5s` expression
// the handler uses for derived-shape Projects. A matrix projection also
// forwards the raw anchor after the canonical quartet. The HTTP adapter walks
// through this wrapper to recover the underlying matrix window, so its schema
// must keep the anchor role the adapter then selects as the result grid.
func wrapRangeWindowPreserveName(rw *chplan.RangeWindow, s schema.Metrics, name chplan.Expr) chplan.Node {
	var tsExpr chplan.Expr
	matrix := rw.OuterRange > 0 || rw.DownsampleTier
	if matrix {
		// The matrix RangeWindow keeps anchor_ts offset-SHIFTED for the
		// window/reduce math; PromQL reports a reducing window's result on the
		// UNSHIFTED grid, so add Offset back (matching the emitter's
		// gridAnchorFrag and the handler's matrixWindowOffset). A raw range
		// vector / subquery (Identity) reports its actual shifted time; a zero
		// offset needs no relabel. Without this, last_over_time / first_over_time
		// (the only *_over_time fns that keep __name__ and so route through this
		// preserve-name wrapper) re-shifted their output past this Project.
		//
		// rw.DownsampleTier is ORed in separately from rw.OuterRange > 0
		// (cerberus issue #2804 investigation): emitRangeWindowDownsampleTier
		// (internal/chsql/range_window_downsample_tier.go) ALWAYS projects a
		// real per-row anchor_ts column whenever DownsampleTier is set —
		// downsampleTierEligible requires Step > 0 and Start/End pinned but
		// deliberately never reads OuterRange (see that function's own doc),
		// so its numAnchors math is a pure Start/End/Step computation,
		// independent of OuterRange. That decouples the invariant the plain
		// fan-out family upholds — OuterRange > 0 exactly when the emitter
		// takes chsql's own matrix (anchor_ts-bearing) path,
		// emitWindowedArray's own `if r.OuterRange > 0` gate — so `OuterRange
		// > 0` alone under-fires for a DEGENERATE but legitimate tier-routed
		// shape: a query_range request with Start == End (a single-point
		// grid) computes OuterRange = End.Sub(Start) = 0 while Step still
		// carries a real value, and downsampleTierEligible's own numAnchors
		// formula (`chplan.GridAnchors(Start, End, Step)`) still resolves to exactly one
		// anchor and still emits anchor_ts. Without this clause the wrap fell
		// to the synthesized-`now()` branch below for that shape, stamping
		// the WRONG timestamp on an otherwise-correct row rather than
		// reading the real anchor_ts the emitter actually produced —
		// TestDownsampleTier_ChdbCorruptedBucketPostMergeFilter's
		// last_over_time@anchor lookup silently missed its row over exactly
		// this shape (start == end == anchor) before this clause was added.
		tsExpr = &chplan.ColumnRef{Name: chplan.RangeWindowAnchorColumn}
		if rw.Offset != 0 && !rw.Identity {
			tsExpr = chplan.OffsetReanchoredAnchorExpr(rw.Offset)
		}
	} else {
		// Mirror `synthesizedAnchor()` in internal/api/prom/handler.go:
		// the instant-shape RangeWindow doesn't expose a real per-row
		// anchor, so we stamp `now64(9) - toIntervalNanosecond(5e9)`.
		tsExpr = chplan.NowNanoMinusStaleness()
	}
	projections := []chplan.Projection{
		{Expr: name, Alias: s.MetricNameColumn},
		{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
		{Expr: tsExpr, Alias: s.TimestampColumn},
		{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
	}
	roles := metricRoles(s)
	if matrix {
		projections = append(projections, chplan.Projection{
			Expr:  &chplan.ColumnRef{Name: chplan.RangeWindowAnchorColumn},
			Alias: chplan.RangeWindowAnchorColumn,
		})
		roles = append(roles, chplan.Column{
			Name: chplan.RangeWindowAnchorColumn,
			Role: chplan.RoleAnchor,
		})
	}
	return &chplan.Project{Roles: roles, Input: rw, Projections: projections}
}

// rangeFnCollidesOnNameDrop reports whether a range-function call can
// collapse two distinct series onto one label set by dropping `__name__`,
// which is the condition reference Prometheus refuses to answer:
//
//	prometheus/prometheus@cerberus-parser/promql/engine.go
//	`if !ev.enableDelayedNameRemoval && mat.ContainsSameLabelset() {
//	     ev.errorf("vector cannot contain metrics with the same labelset") }`
//
// Three conditions have to hold together, and each one that fails leaves
// the query on the unchanged, unguarded path:
//
//   - The function drops the name. `last_over_time` / `first_over_time`
//     keep it (rangeFnPreservesName), so their output series stay
//     distinguishable and nothing can collide.
//   - The selector is not pinned to ONE metric name. `rate(cpu[5m])`
//     reads a single name, so after the drop every output row still comes
//     from a distinct label set — there is nothing to collide with. Only a
//     regex name matcher (`{__name__=~"a|b"}`) or a selector carrying no
//     name matcher at all (`{job="x"}`) spans several names.
//   - The window's input still exposes a real per-series name to compare
//     (nodeCarriesMetricName). An inner that already dropped the name has
//     no identity left for the guard to read, and inventing one would be
//     worse than leaving the shape alone.
func rangeFnCollidesOnNameDrop(fn string, ms []*labels.Matcher, inner chplan.Node, s schema.Metrics) bool {
	return !rangeFnPreservesName(fn) &&
		s.MetricNameColumn != "" &&
		metricNameFromMatchers(ms) == "" &&
		nodeCarriesMetricName(inner, s)
}

// duplicateLabelsetGuardExpr is the HAVING gate that aborts the query when
// one output group was fed by more than one metric name. It is the single
// builder shared by every instant AND range-vector name-drop guard site:
// guardNameDropCollision and guardNameDropCollisionByTagGroup
// (duplicate_labelset_guard.go) and wrapDropNameCollisionGuard (this file).
//
// It rides as a real `chplan.Aggregate.Having` rather than an extra
// SELECT-list column for the reason spelled out on that field: ClickHouse's
// analyzer prunes a SELECT expression nothing downstream reads, a `throwIf`
// / `timeSeriesThrowDuplicateSeriesIf` side effect included, so a
// column-shaped guard silently never fires. Both idioms return 0 on
// success, so `= 0` is the gate either way — the same idiom
// collapseInfoSeriesBySignature uses for the info() tie guard.
//
// `groupID` is the UInt64 tag-group-id expression
// timeSeriesThrowDuplicateSeriesIf's own second argument requires
// (chplan.FnTimeSeriesThrowDuplicateSeriesIf's doc has the verified
// signature); it is read only when ctx.throwDuplicateSeriesIf is set, and
// callers on the throwIf path may pass nil. Every caller derives it from
// whatever already names each group's tag set at its own site: a fresh
// timeSeriesTagsToGroup(Attributes) call where the group key IS the raw
// Attributes Map (every call site but one), or a reference to the existing
// tag-group id column where the group key already IS that id
// (guardNameDropCollisionByTagGroup, ctx.tagGroups). Verified directly
// against a real ClickHouse server (chopt.FeatureTSThrowDuplicateSeriesIf's
// own doc has the query shapes and the server version) that neither shape
// hits the alias-scoping/ILLEGAL_AGGREGATION rejection
// chopt.FeatureTSGridTagGroups's own doc records for the grouping-key
// swap: that rejection fires only when the SAME expression used for GROUP
// BY is re-derived a second time inside an AGGREGATE function's own
// SELECT-list argument, and a HAVING predicate is neither — it runs after
// grouping, against the query's already-computed columns.
func duplicateLabelsetGuardExpr(s schema.Metrics, ctx lowerCtx, groupID chplan.Expr) chplan.Expr {
	if !ctx.throwDuplicateSeriesIf {
		return duplicateLabelsetAbortExpr(
			&chplan.Binary{
				Op:    chplan.OpGt,
				Left:  &chplan.FuncCall{Fn: chplan.FnUniqExact, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.MetricNameColumn}}},
				Right: &chplan.LitInt{V: 1},
			},
			ctx, groupID,
		)
	}
	return duplicateLabelsetAbortExpr(
		// count() > 1 is equivalent to uniqExact(MetricName) > 1 at
		// every one of this guard's call sites: `groupID`'s own
		// Input already emits at most one row per distinct name
		// within a group (the selector/window seam beneath every
		// caller groups by (name, label set[, step]) first — see
		// each call site's own "any is exact, not a pick" comment),
		// so a surviving row count and a surviving distinct-name
		// count are the same number. count() is also
		// timeSeriesThrowDuplicateSeriesIf's own documented idiom.
		&chplan.Binary{
			Op:    chplan.OpGt,
			Left:  &chplan.FuncCall{Fn: chplan.FnCount},
			Right: &chplan.LitInt{V: 1},
		},
		ctx, groupID,
	)
}

// duplicateLabelsetAbortExpr wraps a caller-supplied COLLISION TEST in
// whichever abort idiom the request's capability set selects, and is the
// single place that choice is made:
//
//   - `throwIf(<collides>, <upstream's own message>)` by default, and
//   - `timeSeriesThrowDuplicateSeriesIf(<collides>, <groupID>)` when
//     chopt.FeatureTSThrowDuplicateSeriesIf is on, where ClickHouse
//     renders a message naming the actual colliding tags.
//
// Both idioms return 0 on success, so `= 0` is the gate either way.
//
// It takes the test rather than deriving it because the two guard shapes
// this file serves count different things over different relations.
// [duplicateLabelsetGuardExpr]'s own callers sit on a relation already
// collapsed to one row per (label set, name), so a row count answers the
// question; [subqueryNameCollisionFilter]'s relation holds one row per
// (series, subquery anchor), where a row count would fire on a single
// series' own anchors and only a DISTINCT-name count is the question.
func duplicateLabelsetAbortExpr(collides chplan.Expr, ctx lowerCtx, groupID chplan.Expr) chplan.Expr {
	abort := &chplan.FuncCall{
		Fn:   chplan.FnThrowIf,
		Args: []chplan.Expr{collides, &chplan.InlineString{V: chplan.DuplicateLabelsetMessage}},
	}
	if ctx.throwDuplicateSeriesIf {
		abort = &chplan.FuncCall{
			Fn:   chplan.FnTimeSeriesThrowDuplicateSeriesIf,
			Args: []chplan.Expr{collides, groupID},
		}
	}
	return &chplan.Binary{Op: chplan.OpEq, Left: abort, Right: &chplan.LitInt{V: 0}}
}

// subqueryNameCollisionCountAlias is the per-group distinct-`__name__`
// count [subqueryNameCollisionAgg] publishes and
// [subqueryNameCollisionFilter] reads back.
const subqueryNameCollisionCountAlias = "_drop_name_series_names"

// subqueryNameCollisionAgg and subqueryNameCollisionFilter are the two
// halves of the name-drop guard a SELECT-family reduction over a
// SUBQUERY-ANCHOR relation needs (cerberus issue #3232). The first rides
// in the reduction's own AggFuncs; the second reads the column it
// publishes and aborts the query.
//
// # What is being guarded
//
// count_over_time / present_over_time / ts_of_first_over_time /
// ts_of_last_over_time / resets / changes all drop `__name__` from their
// output. Their reduction groups by the published Attributes column, so
// two series that differ ONLY by `__name__` — which a mixed float /
// histogram `or` produces whenever its two arms carry byte-identical
// attributes, since `or` matches on a signature that drops `__name__` —
// arrive in ONE group and are answered as a single sample carrying a
// value neither series has.
//
// Reference refuses that query rather than answering it: the two series
// both reach the subquery's Matrix, the name drop collapses them onto one
// label set, and `Matrix.ContainsSameLabelset()` raises
// `vector cannot contain metrics with the same labelset`
// (prometheus/prometheus@cerberus-parser/promql/engine.go — the same site
// [rangeFnCollidesOnNameDrop] cites).
//
// # Why the test is EXACT rather than conservative
//
// A group holds two distinct names precisely when reference has two
// series colliding after the drop. Every name these six answer emits a
// row for a series with at least one in-window sample, so "two names fed
// this group" and "two output series would share a label set" are the
// same fact. A totally-shadowed `or` arm contributes NO row to the
// relation — the shadow already removed it at every anchor — so the
// guard cannot fire on a query reference answers with one series, and a
// pair of arms differing on any label lands in two groups and never
// meets.
//
// # Why a Filter over an aggregated column rather than a HAVING
//
// [wrapDropNameCollisionGuard] rides as `chplan.Aggregate.Having` because
// ClickHouse's analyzer prunes a SELECT expression nothing downstream
// reads, `throwIf` side effect included. A Filter reading a materialised
// aggregate column satisfies that constraint just as well — the column IS
// read, by the enclosing WHERE — and unlike a HAVING it composes with
// [chplan.RangeBucketFanout], which the query_range fan-out mode of these
// same reductions builds and which carries no Having slot. One mechanism
// covers all three grid modes rather than two mechanisms covering one
// each. It also makes the guard visible to the optimizer's own
// projection pushdown for free: an AggFunc's arguments are already
// enumerated as required columns (`rangeBucketFanoutColumns` /
// `aggregateColumns`, internal/optimizer/projection_pushdown.go), so the
// `__name__` column the test reads cannot be narrowed away beneath it.
func subqueryNameCollisionAgg(s schema.Metrics) chplan.AggFunc {
	return chplan.AggFunc{
		Fn:    chplan.FnUniqExact,
		Args:  []chplan.Expr{&chplan.ColumnRef{Name: s.MetricNameColumn}},
		Alias: subqueryNameCollisionCountAlias,
	}
}

func subqueryNameCollisionFilter(input chplan.Node, s schema.Metrics, ctx lowerCtx) chplan.Node {
	collides := &chplan.Binary{
		Op:    chplan.OpGt,
		Left:  &chplan.ColumnRef{Name: subqueryNameCollisionCountAlias},
		Right: &chplan.LitInt{V: 1},
	}
	return &chplan.Filter{
		Input:     input,
		Predicate: duplicateLabelsetAbortExpr(collides, ctx, timeSeriesTagsToGroupExpr(s)),
	}
}

// timeSeriesTagsToGroupExpr renders `timeSeriesTagsToGroup(Attributes)` —
// [duplicateLabelsetGuardExpr]'s groupID for every name-drop guard call site
// whose Aggregate groups on the raw Attributes Map rather than an
// already-computed tag-group id (guardNameDropCollisionByTagGroup is the
// one exception: its group key already IS that id, so it passes the
// existing column reference instead of calling this).
func timeSeriesTagsToGroupExpr(s schema.Metrics) chplan.Expr {
	return &chplan.FuncCall{
		Fn:   chplan.FnTimeSeriesTagsToGroup,
		Args: []chplan.Expr{&chplan.ColumnRef{Name: s.AttributesColumn}},
	}
}

// wrapDropNameCollisionGuard re-collapses a name-dropping range function's
// per-(label set, name) rows back onto the per-label-set rows PromQL
// reports, aborting instead when a group was fed by more than one name.
//
// The caller has already widened the window's grouping key with MetricName
// (appendNameGroupKey), which is what makes the collision observable at
// all: without it ClickHouse's `GROUP BY Attributes` merges the two source
// series inside the window and there is nothing left to detect — and the
// merged value is wrong on its own terms, since it reduces two metrics'
// interleaved samples as if they were one series.
//
// `anchorTS` is the expression this wrap reports as the sample timestamp,
// or nil for the instant shape that exposes no per-row anchor (mirroring
// wrapRangeWindowPreserveName's two branches). When it is non-nil the
// window is matrix-shaped and `anchor_ts` joins the guard's grouping key,
// so the check is per (label set, anchor) exactly like upstream's
// per-timestamp Matrix scan.
//
// The output carries an EMPTY MetricName — the name really is dropped,
// per `dropName` — over the same columns the unguarded window exposed:
// the canonical Sample quadruple, plus the raw `anchor_ts` passthrough a
// matrix window owes an enclosing reducer (an outer `*_over_time` over a
// subquery reads its per-row anchor from that column, not from TimeUnix).
// Naming all four canonical outputs is what lets the HTTP layer's
// `projectionExposesCanonical` read the result through unchanged.
//
// `value` is the expression projected as the Value column. Callers that
// forward the surviving row's own value pass `&chplan.ColumnRef{Name:
// s.ValueColumn}`; a subquery-inner `quantile_over_time` with an
// out-of-range literal phi passes the PromQL-spec ±Inf / NaN constant
// instead, folding in the substitution `projectValueOverInner` performs on
// the unguarded paths. Stacking that helper on top of this wrap instead
// would take its non-RangeWindow branch and drop the `anchor_ts`
// passthrough — the same reason wrapRangeWindowAtBroadcast takes a `value`.
func wrapDropNameCollisionGuard(
	node chplan.Node, s schema.Metrics, ctx lowerCtx, anchorTS, value chplan.Expr,
) chplan.Node {
	groupBy := []chplan.Expr{&chplan.ColumnRef{Name: s.AttributesColumn}}
	aliases := []string{s.AttributesColumn}
	projections := []chplan.Projection{
		{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
		{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
	}
	tsExpr := anchorTS
	if anchorTS == nil {
		// Mirror wrapRangeWindowPreserveName's instant branch (and the
		// handler's synthesizedAnchor()): no per-row anchor exists.
		tsExpr = chplan.NowNanoMinusStaleness()
	} else {
		groupBy = append(groupBy, &chplan.ColumnRef{Name: chplan.RangeWindowAnchorColumn})
		aliases = append(aliases, chplan.RangeWindowAnchorColumn)
		projections = append(projections, chplan.Projection{
			Expr:  &chplan.ColumnRef{Name: chplan.RangeWindowAnchorColumn},
			Alias: chplan.RangeWindowAnchorColumn,
		})
	}
	agg := &chplan.Aggregate{
		Roles:          metricRoles(s),
		Input:          node,
		GroupBy:        groupBy,
		GroupByAliases: aliases,
		// `any` is exact here, not a pick: the HAVING guard has already
		// aborted every group that held more than one name, so a surviving
		// group holds exactly one row.
		AggFuncs: []chplan.AggFunc{{
			Fn:    chplan.FnAny,
			Args:  []chplan.Expr{&chplan.ColumnRef{Name: s.ValueColumn}},
			Alias: s.ValueColumn,
		}},
		Having: duplicateLabelsetGuardExpr(s, ctx, timeSeriesTagsToGroupExpr(s)),
	}
	return &chplan.Project{
		Roles: metricRoles(s),
		Input: agg,
		Projections: append(
			projections,
			chplan.Projection{Expr: tsExpr, Alias: s.TimestampColumn},
			chplan.Projection{Expr: value, Alias: s.ValueColumn},
		),
	}
}

// dropNameGuardAnchor picks the timestamp expression
// [wrapDropNameCollisionGuard] reports for the fan-out / single-anchor
// shapes, or nil when the window is instant-shaped and exposes no anchor.
//
// It mirrors wrapRangeWindowPreserveName exactly, including the offset
// re-anchor: the fan-out matrix window keeps `anchor_ts` offset-SHIFTED for
// the window math while PromQL reports a reducing window on the UNSHIFTED
// grid. The native (timeSeries*ToGrid) node is the documented exception —
// its anchor axis is already the unshifted request grid, so re-shifting it
// here would double-shift `rate(m[r] offset o)`; this is the same carve-out
// the handler's matrixWindowOffset makes.
func dropNameGuardAnchor(node chplan.Node, rw *chplan.RangeWindow) chplan.Expr {
	if rw.OuterRange <= 0 {
		return nil
	}
	anchor := chplan.Expr(&chplan.ColumnRef{Name: chplan.RangeWindowAnchorColumn})
	if _, native := node.(*chplan.RangeWindowGridNative); native {
		return anchor
	}
	if rw.Offset != 0 && !rw.Identity {
		return chplan.OffsetReanchoredAnchorExpr(rw.Offset)
	}
	return anchor
}

// wrapRangeWindowAtBroadcast broadcasts an INSTANT-shape range-vector
// RangeWindow (rate / increase / *_over_time / ...) pinned by an
// absolute `@` modifier across the request's step grid. The pinned
// window is evaluated ONCE (rw is left in its instant shape: Step=0,
// End=anchor.End), yielding one row per series with the canonical
// `(Attributes, Value)` shape the instant range emitter produces. A
// CrossJoin with a StepGrid spanning [start, end] then fans that single
// per-series value across every step timestamp, and the outer Project
// restores the matrix 4-column contract `(Attributes, anchor_ts,
// anchor_ts AS TimeUnix, Value)` the non-pinned range path emits — so
// downstream consumers (aggregations, arithmetic) see the identical
// column shape whether or not the inner carried an `@` pin.
//
// `name` is the expression projected as the MetricName column, or nil
// when the range function drops `__name__`. `last_over_time` /
// `first_over_time` preserve it (dropName=false in Prom); for them the
// caller supplies `preservedNameExpr`'s literal-or-column choice and the
// projection exposes the canonical 4-column Sample contract
// `(MetricName, Attributes, anchor_ts AS TimeUnix, Value)`, mirroring
// wrapRangeWindowPreserveName's matrix branch. Every other range fn
// passes nil, so MetricName is omitted.
//
// `value` is the expression projected as the Value column. Callers that
// forward the window's own value pass `&chplan.ColumnRef{Name:
// s.ValueColumn}`; `quantile_over_time` with an out-of-range literal phi
// passes the PromQL-spec ±Inf / NaN constant instead, folding the
// substitution that projectValueOverInner does on the non-pinned paths
// into this projection. Reusing projectValueOverInner here would restamp
// every broadcast row: its generic branch projects the inner's own
// TimeUnix and drops `anchor_ts`, which is precisely the column the
// broadcast exists to carry.
func wrapRangeWindowAtBroadcast(
	rw *chplan.RangeWindow, ctx lowerCtx, s schema.Metrics, name, value chplan.Expr,
) chplan.Node {
	grid := &chplan.StepGrid{Start: ctx.start.UTC(), End: ctx.end.UTC(), Step: ctx.step}
	joined := &chplan.CrossJoin{Left: grid, Right: rw}

	projections := make([]chplan.Projection, 0, 4)
	if name != nil {
		projections = append(projections,
			chplan.Projection{Expr: name, Alias: s.MetricNameColumn})
	}
	projections = append(
		projections,
		chplan.Projection{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
		chplan.Projection{Expr: &chplan.ColumnRef{Name: chplan.RangeWindowAnchorColumn}, Alias: chplan.RangeWindowAnchorColumn},
		chplan.Projection{Expr: &chplan.ColumnRef{Name: chplan.RangeWindowAnchorColumn}, Alias: s.TimestampColumn},
		chplan.Projection{Expr: value, Alias: s.ValueColumn},
	)
	return &chplan.Project{Roles: metricRoles(s), Input: joined, Projections: projections}
}

// rangeBucketAlias is the GroupByAliases name [lowerAggregate] gives the
// per-step bucket column it injects into a range-mode Aggregate's own group
// key. It is deliberately NOT s.TimestampColumn: [wrapAggregateForSample]
// re-aliases it to the canonical timestamp column only in the WRAPPING
// Project's own projection list, one layer above the raw Aggregate. The
// const is package-level (rather than local to lowerAggregate) specifically
// so [guardKeysOnTimestamp] in duplicate_labelset_guard.go can recognize
// this alias too — a range-bucketed Aggregate is already per-step even
// though its own GroupByAliases never spell the canonical column name.
const rangeBucketAlias = "bucket_ts"

// nativeGridVectorAggFns is the set of chplan.Fn values [lowerAggregate]
// will fold directly into an eligible native per-series grid via
// chplan.RangeWindowGridNativeVectorAgg (cerberus issue #2763) instead of
// building the ordinary exploded-then-grouped Aggregate. It is exactly the
// set proven element-wise-correct over an already-finished per-series grid:
// summing (or min/max/avg/count-ing) FINISHED rates across series is exactly
// element-wise, unlike raw sample pooling — see chplan.
// RangeWindowGridNativeVectorAgg's own doc for the fuller argument and the
// empirical chDB verification behind it. FnStddevPop / FnVarPop (stddev/
// stdvar) and FnQuantile / FnAny (quantile/group) are deliberately absent:
// none of them is element-wise over a finished per-series grid, so they
// keep lowering through the ordinary Aggregate path over the exploded rows,
// permanently — this is a scope boundary, not a gap to close later.
var nativeGridVectorAggFns = map[chplan.Fn]struct{}{
	chplan.FnSum:        {},
	chplan.FnMinSkipNaN: {},
	chplan.FnMaxSkipNaN: {},
	chplan.FnAvg:        {},
	chplan.FnCount:      {},
}

// nativeGridVectorAggUnionFns is the aggregate set the rate()/increase()
// temporality-union shape [rateIncreaseTemporalityUnionArms] accepts
// (cerberus issue #2852, extended to avg/count by #2884). Since #2884 it is
// the SAME membership as nativeGridVectorAggFns — it is kept as its own set
// because admission here rests on the per-Fn composition proofs below,
// which the plain-grid set does not need, and TestNativeGridVectorAggUnionFns_
// TracksTheGridSet pins the two equal so they cannot drift apart silently.
// Every entry has its own composition proof, because "re-apply the same Fn
// a second time" only holds for three of the five:
//
//   - sum/min/max compose correctly by re-applying the SAME associative Fn a
//     second time, at the combining Aggregate [buildTemporalityUnionVectorAgg]
//     builds, over the UNION of the native arm's own already-pre-reduced (one
//     row per output series per anchor) row and the raw per-series
//     DELTA-temporality arm's not-yet-reduced rows: sum(sum(A), b1, b2, ...)
//     == sum(A ∪ B), and likewise min(min(A), B) == min(A ∪ B) / max(max(A),
//     B) == max(A ∪ B), because sum/min/max are associative over their own
//     already-combined partial result.
//   - avg does NOT compose that way: naively re-averaging would average the
//     native arm's single already-averaged row as one bare observation among
//     |B| raw ones, wrong unless the native arm's own group had exactly one
//     contributing series. [buildTemporalityUnionAvgVectorAgg] instead reads
//     the native arm's own PARTIAL (sum, count) pair
//     (chplan.RangeWindowGridNativeVectorAgg.PartialCountAlias), re-shapes
//     the raw delta rows to carry a matching literal-1 partial count, SUMs
//     both partials independently across the union (sum(A) + sum(b_i) and
//     count(A) + count(b_i), each a sound associative combine on its own),
//     and divides once at a final wrapping Project: (sum_A + Σb_i) /
//     (count_A + |B|) is the exact weighted average PromQL's avg() defines,
//     for any split between the two arms.
//   - count does NOT compose by re-applying `count` either: it would count
//     the native arm's one pre-reduced row as a single unit instead of the
//     |A| series it actually summarizes, wrong unless |A| == 1.
//     [buildTemporalityUnionCountVectorAgg] instead reads the native arm's
//     own already-pre-counted Value (RangeWindowGridNativeVectorAgg with
//     Fn: FnCount — the exact same per-group count the BARE, non-union fold
//     already relies on, cerberus issue #2763) as a plain addend, re-shapes
//     the raw delta rows' Value to the constant 1 (each raw row IS exactly
//     one real observation), and SUMs the union: |A| + Σ_i 1 == |A| + |B| ==
//     the total count. This is why the combining Aggregate's own Fn is
//     FnSum for count, not the user's FnCount — count's own associativity
//     proof needs sum's, not its own, once the native side is pre-reduced.
//
// countForEachAbsentSentinel (range_window_grid_native_vector_agg.go — the
// count-specific literal-0-vs-NULL trap the milestone this issue closes
// calls out by name) is not reachable from either union composition below,
// for two DIFFERENT reasons:
//
//   - count's own union composition ([buildTemporalityUnionCountVectorAgg])
//     reuses RangeWindowGridNativeVectorAgg's existing Fn: FnCount branch
//     UNCHANGED — the exact same emitter code path #2763's bare (non-union)
//     count fold already ships. That branch's own `grid_val != 0` filter is
//     already scoped correctly (a real, present count cell can never
//     legitimately be 0 — see the emitter's own doc), so nothing new is
//     added here for count to get wrong.
//   - avg's own union composition ([buildTemporalityUnionAvgVectorAgg],
//     PartialCountAlias) never reaches that `!= 0` filter at all: it filters
//     on the SUM side's `IS NOT NULL` instead — the correct filter for a
//     column (a rate) where 0 IS a legitimate reading — and reads the
//     partial count UNFILTERED. That is sound, not merely convenient: a
//     position that survives the sum-side filter has, by construction, at
//     least one non-NULL contributor at that position, so countForEach's
//     reading there is provably >= 1 and can never BE the absent
//     sentinel — there is no `!= 0` check to misapply to a column where 0
//     could otherwise be a legitimate count in the first place, because
//     none of the surviving rows can ever hit it.
var nativeGridVectorAggUnionFns = map[chplan.Fn]struct{}{
	chplan.FnSum:        {},
	chplan.FnMinSkipNaN: {},
	chplan.FnMaxSkipNaN: {},
	chplan.FnAvg:        {},
	chplan.FnCount:      {},
}

// rateIncreaseTemporalityUnionArms recognizes the
// Project{Input: UnionAll{RangeWindowGridNative, RangeWindow}} shape
// [derivedRateArm] builds for a temporality-bearing rate()/increase() range
// window (cerberus issue #2843's union split: NativeRateLowerer.LowerRate /
// NativeIncreaseLowerer.LowerIncrease). Returns the native CUMULATIVE arm and
// the raw DELTA-temporality fan-out arm when input matches that shape AND
// the native arm's own Func is "rate" or "increase"; ok=false otherwise.
//
// derivedRateArm(UnionAll{...}) is no longer the ONLY construction site
// pairing a *RangeWindowGridNative with a *RangeWindow inside a UnionAll:
// irate()'s own temporality union (derivedIrateArm, internal/promql/
// lower_strategy.go, cerberus issue #2803) builds a POSITIONALLY IDENTICAL
// shape. The Func check below is what keeps the two apart — deliberately,
// not by oversight: irate's trailing-pair counter-reset correction makes
// its per-cell value semantically different from rate/increase's plain
// division, and nativeGridVectorAggUnionFns' sum/min/max/avg/count
// composition proofs were verified only against rate/increase's shape (no
// fixture has ever combined ts_grid_vector_agg with irate, bare or
// unioned). Widening this match to admit "irate" too is a real, separate
// engineering decision for a future issue to make and verify, not a side
// effect of the two arms happening to share a node layout.
//
// delta() is deliberately never recognized here: it never threads
// TemporalityColumn (counterTemporalityRangeFn excludes it — delta() applies
// no counter-reset rule, so it never splits into this union in the first
// place; NativeDeltaLowerer.LowerDelta always returns a bare
// RangeWindowGridNative for an eligible shape, which the existing
// nativeGridVectorAggFns branch above already folds directly.
func rateIncreaseTemporalityUnionArms(input chplan.Node) (native *chplan.RangeWindowGridNative, delta *chplan.RangeWindow, ok bool) {
	project, isProject := input.(*chplan.Project)
	if !isProject {
		return nil, nil, false
	}
	union, isUnion := project.Input.(*chplan.UnionAll)
	if !isUnion || len(union.Inputs) != 2 {
		return nil, nil, false
	}
	native, isNative := union.Inputs[0].(*chplan.RangeWindowGridNative)
	delta, isDelta := union.Inputs[1].(*chplan.RangeWindow)
	if !isNative || !isDelta {
		return nil, nil, false
	}
	if native.Func != "rate" && native.Func != "increase" {
		return nil, nil, false
	}
	return native, delta, true
}

// temporalityUnionCombineGroupBy builds the combining Aggregate's own GROUP
// BY — the outer by/without key aliases plus the per-step anchor — shared by
// every buildTemporalityUnion*VectorAgg builder below (sum/min/max, avg,
// count) so the three don't restate the same key-widening independently. The
// anchor reads chplan.RangeWindowAnchorColumn (the name every arm's own
// Project re-keys its anchor column to — see each builder's own deltaArm
// construction) and re-aliases it to rangeBucketAlias, matching the ordinary
// (non-native) range-bucketed Aggregate's own group-key alias so
// wrapAggregateForSample's downstream reference resolves identically
// whichever path built the Aggregate.
func temporalityUnionCombineGroupBy(aliases []string) (groupBy []chplan.Expr, combineAliases []string) {
	groupBy = make([]chplan.Expr, 0, len(aliases)+1)
	combineAliases = make([]string, 0, len(aliases)+1)
	for _, alias := range aliases {
		groupBy = append(groupBy, &chplan.ColumnRef{Name: alias})
		combineAliases = append(combineAliases, alias)
	}
	groupBy = append(groupBy, &chplan.ColumnRef{Name: chplan.RangeWindowAnchorColumn})
	combineAliases = append(combineAliases, rangeBucketAlias)
	return groupBy, combineAliases
}

// buildTemporalityUnionVectorAgg folds an outer sum/min/max vector
// aggregation into the CUMULATIVE-native arm of a rate()/increase()
// temporality union (cerberus issue #2852) — the [nativeGridVectorAggFns]
// narrowing above, extended past the bare-RangeWindowGridNative shape to the
// Project{UnionAll{RangeWindowGridNative, RangeWindow}} shape
// [rateIncreaseTemporalityUnionArms] recognizes. Produces
// UnionAll{RangeWindowGridNativeVectorAgg, <re-keyed raw DELTA arm>} under a
// combining Aggregate that re-applies the SAME associative aggFunc once
// more — see [nativeGridVectorAggUnionFns]'s own doc for why sum/min/max
// compose this way (aggFunc.Fn is guaranteed to be one of the three by the
// caller — avg and count route to [buildTemporalityUnionAvgVectorAgg] /
// [buildTemporalityUnionCountVectorAgg] instead, see their own docs).
//
// The native arm folds the outer by/without key directly into its own
// pre-explode grid exactly like the bare-RangeWindowGridNative branch above,
// except its AnchorAlias is the plain anchor column
// (chplan.RangeWindowAnchorColumn) rather than rangeBucketAlias: passing the
// SAME name for both means RangeWindowGridNativeVectorAgg's own emitter (see
// its doc: it always emits RangeWindowAnchorAlias, and AnchorAlias again only
// when the two differ) does not additionally project a second, redundant
// anchor column — keeping its output column list (outer keys, anchor, Value)
// exactly 1:1 positional with deltaArm's own re-keyed Project below, which
// UnionAll requires (chplan.UnionAll's own doc: "Every Inputs element MUST
// project the same output column shape").
//
// deltaArm re-projects the raw per-series DELTA-temporality rows onto the
// SAME outer-key columns — evaluating the identical groupBy expressions the
// native arm's own GroupBy field evaluates, one level lower, since both arms'
// raw rows expose the same Attributes column the outer by/without keys read —
// plus the plain anchor and Value columns. It is deliberately NOT
// pre-reduced: the wrapping Aggregate performs its GROUP BY reduction over
// these raw rows in the SAME pass that folds in the native arm's
// already-reduced row, which is exactly what makes the sum/min/max
// composition in nativeGridVectorAggUnionFns's doc hold.
func buildTemporalityUnionVectorAgg(
	native *chplan.RangeWindowGridNative,
	delta *chplan.RangeWindow,
	groupBy []chplan.Expr,
	aliases []string,
	aggFunc chplan.AggFunc,
	s schema.Metrics,
) *chplan.Aggregate {
	nativeArm := &chplan.RangeWindowGridNativeVectorAgg{
		Input:          native,
		Fn:             aggFunc.Fn,
		GroupBy:        groupBy,
		GroupByAliases: aliases,
		AnchorAlias:    chplan.RangeWindowAnchorColumn,
	}

	deltaProjections := make([]chplan.Projection, 0, len(groupBy)+2)
	for i, ge := range groupBy {
		deltaProjections = append(deltaProjections, chplan.Projection{Expr: ge, Alias: aliases[i]})
	}
	deltaProjections = append(
		deltaProjections,
		chplan.Projection{Expr: &chplan.ColumnRef{Name: chplan.RangeWindowAnchorColumn}, Alias: chplan.RangeWindowAnchorColumn},
		chplan.Projection{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
	)
	deltaArm := &chplan.Project{Roles: metricRoles(s), Input: delta, Projections: deltaProjections}

	combineGroupBy, combineAliases := temporalityUnionCombineGroupBy(aliases)

	return &chplan.Aggregate{
		Roles:              metricRoles(s),
		Input:              &chplan.UnionAll{Inputs: []chplan.Node{nativeArm, deltaArm}},
		GroupBy:            combineGroupBy,
		GroupByAliases:     combineAliases,
		AggFuncs:           []chplan.AggFunc{aggFunc},
		DropEmptyOnNoGroup: true,
	}
}

// temporalityUnionPartialSumAlias / temporalityUnionPartialCountAlias name
// the two intermediate columns [buildTemporalityUnionAvgVectorAgg]'s
// combining Aggregate produces before its wrapping Project divides them —
// package-scoped consts (rather than locals) purely so both the Aggregate
// construction and the dividing Project reference the identical literal, the
// same self-consistency reason rangeBucketAlias is a const.
const (
	temporalityUnionPartialSumAlias   = "temporality_union_partial_sum"
	temporalityUnionPartialCountAlias = "temporality_union_partial_count"
)

// buildTemporalityUnionAvgVectorAgg folds an outer avg() into the
// rate()/increase() temporality union (cerberus issue #2884): unlike
// sum/min/max, avg cannot re-apply itself at the combining Aggregate (see
// [nativeGridVectorAggUnionFns]'s own doc for why), so this builds a
// partial-sum/partial-count combine instead.
//
// The native arm requests RangeWindowGridNativeVectorAgg's PARTIAL-emission
// mode (PartialCountAlias set) instead of the finished average: it publishes
// its own per-group SUM under the ordinary Value contract (byte-identical to
// what Fn: FnSum would project there — see PartialCountAlias's own doc) and
// its own per-group COUNT under temporalityUnionPartialCountAlias. The delta
// arm mirrors that shape: its raw Value column carries the actual observed
// rate (the arm's contribution to the partial SUM) and a literal 1 under the
// SAME count alias (each raw row IS exactly one real observation — the
// identical reasoning [buildTemporalityUnionCountVectorAgg] applies to its
// own delta arm). Both columns then SUM independently across the union —
// sum(A) + Σb_i for the numerator, count(A) + |B| for the denominator, each
// on its own a sound associative combine — and a final wrapping Project
// divides once: (sum_A + Σb_i) / (count_A + |B|) is the correctly-weighted
// average PromQL's avg() defines for any split of series between the two
// arms, not merely an average of the two arms' own per-arm averages.
func buildTemporalityUnionAvgVectorAgg(
	native *chplan.RangeWindowGridNative,
	delta *chplan.RangeWindow,
	groupBy []chplan.Expr,
	aliases []string,
	s schema.Metrics,
) *chplan.Project {
	nativeArm := &chplan.RangeWindowGridNativeVectorAgg{
		Input:             native,
		Fn:                chplan.FnAvg,
		GroupBy:           groupBy,
		GroupByAliases:    aliases,
		AnchorAlias:       chplan.RangeWindowAnchorColumn,
		PartialCountAlias: temporalityUnionPartialCountAlias,
	}

	deltaProjections := make([]chplan.Projection, 0, len(groupBy)+3)
	for i, ge := range groupBy {
		deltaProjections = append(deltaProjections, chplan.Projection{Expr: ge, Alias: aliases[i]})
	}
	deltaProjections = append(
		deltaProjections,
		chplan.Projection{Expr: &chplan.ColumnRef{Name: chplan.RangeWindowAnchorColumn}, Alias: chplan.RangeWindowAnchorColumn},
		chplan.Projection{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
		// Each raw DELTA-temporality row is exactly one real observation,
		// so it contributes a partial count of 1 — see the type doc above.
		chplan.Projection{Expr: &chplan.LitFloat{V: 1}, Alias: temporalityUnionPartialCountAlias},
	)
	deltaArm := &chplan.Project{Roles: metricRoles(s), Input: delta, Projections: deltaProjections}

	combineGroupBy, combineAliases := temporalityUnionCombineGroupBy(aliases)

	agg := &chplan.Aggregate{
		Roles:          metricRoles(s),
		Input:          &chplan.UnionAll{Inputs: []chplan.Node{nativeArm, deltaArm}},
		GroupBy:        combineGroupBy,
		GroupByAliases: combineAliases,
		AggFuncs: []chplan.AggFunc{
			{Fn: chplan.FnSum, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.ValueColumn}}, Alias: temporalityUnionPartialSumAlias},
			{Fn: chplan.FnSum, Args: []chplan.Expr{&chplan.ColumnRef{Name: temporalityUnionPartialCountAlias}}, Alias: temporalityUnionPartialCountAlias},
		},
		DropEmptyOnNoGroup: true,
	}

	// This division cannot see a zero denominator: GROUP BY itself never
	// produces a group for a (key, anchor) pair with zero contributing rows
	// from EITHER arm, so temporalityUnionPartialCountAlias — the sum of at
	// least one arm's own real per-row/per-group contribution — is always
	// >= 1 on any row that reaches this Project. (DropEmptyOnNoGroup on the
	// Aggregate above has no bearing on this: per chplan.Aggregate's own
	// doc it only guards the DIFFERENT empty-GroupBy case, and combineGroupBy
	// here is never empty — it always carries at least the per-step
	// anchor.) This mirrors the same zero-row-group-never-happens guarantee
	// the ordinary (non-native) avg(Value) Aggregate already relies on for
	// its own division-free `avg` combinator.
	projections := make([]chplan.Projection, 0, len(combineAliases)+1)
	for _, alias := range combineAliases {
		projections = append(projections, chplan.Projection{Expr: &chplan.ColumnRef{Name: alias}, Alias: alias})
	}
	projections = append(projections, chplan.Projection{
		Expr: &chplan.Binary{
			Op:    chplan.OpDiv,
			Left:  &chplan.ColumnRef{Name: temporalityUnionPartialSumAlias},
			Right: &chplan.ColumnRef{Name: temporalityUnionPartialCountAlias},
		},
		Alias: s.ValueColumn,
	})
	return &chplan.Project{Roles: metricRoles(s), Input: agg, Projections: projections}
}

// buildTemporalityUnionCountVectorAgg folds an outer count() into the
// rate()/increase() temporality union (cerberus issue #2884): unlike
// sum/min/max, count cannot re-apply itself at the combining Aggregate (see
// [nativeGridVectorAggUnionFns]'s own doc for why), so the combining
// Aggregate's own Fn here is FnSum, not FnCount.
//
// The native arm is the ORDINARY (non-partial) RangeWindowGridNativeVectorAgg
// with Fn: FnCount — byte-identical to the bare (non-union) count fold
// cerberus issue #2763 already ships, publishing its own per-group count as
// a plain Value. The delta arm re-projects its Value to the constant literal
// 1: each raw DELTA-temporality row IS exactly one real observation, so its
// contribution to a count combine is the constant 1, not its own (irrelevant
// here) rate value. Summing the union — |A| (the native arm's own
// pre-counted Value) plus Σ_i 1 over the |B| raw delta rows — equals the
// exact total count |A| + |B|, for any split of series between the two arms.
func buildTemporalityUnionCountVectorAgg(
	native *chplan.RangeWindowGridNative,
	delta *chplan.RangeWindow,
	groupBy []chplan.Expr,
	aliases []string,
	s schema.Metrics,
) *chplan.Aggregate {
	nativeArm := &chplan.RangeWindowGridNativeVectorAgg{
		Input:          native,
		Fn:             chplan.FnCount,
		GroupBy:        groupBy,
		GroupByAliases: aliases,
		AnchorAlias:    chplan.RangeWindowAnchorColumn,
	}

	deltaProjections := make([]chplan.Projection, 0, len(groupBy)+2)
	for i, ge := range groupBy {
		deltaProjections = append(deltaProjections, chplan.Projection{Expr: ge, Alias: aliases[i]})
	}
	deltaProjections = append(
		deltaProjections,
		chplan.Projection{Expr: &chplan.ColumnRef{Name: chplan.RangeWindowAnchorColumn}, Alias: chplan.RangeWindowAnchorColumn},
		// Each raw DELTA-temporality row is exactly one real observation —
		// see the type doc above.
		chplan.Projection{Expr: &chplan.LitFloat{V: 1}, Alias: s.ValueColumn},
	)
	deltaArm := &chplan.Project{Roles: metricRoles(s), Input: delta, Projections: deltaProjections}

	combineGroupBy, combineAliases := temporalityUnionCombineGroupBy(aliases)

	return &chplan.Aggregate{
		Roles:          metricRoles(s),
		Input:          &chplan.UnionAll{Inputs: []chplan.Node{nativeArm, deltaArm}},
		GroupBy:        combineGroupBy,
		GroupByAliases: combineAliases,
		AggFuncs: []chplan.AggFunc{{
			Fn:    chplan.FnSum,
			Args:  []chplan.Expr{&chplan.ColumnRef{Name: s.ValueColumn}},
			Alias: s.ValueColumn,
		}},
		DropEmptyOnNoGroup: true,
	}
}

// tryNativeGridVectorAgg is lowerAggregate's ts_grid_vector_agg dispatch: it
// tries, in order, the plain bare-RangeWindowGridNative fold (cerberus issue
// #2763) and the rate()/increase() temporality-union fold (issue #2852),
// returning the first eligible node — or ok=false when input matches neither
// shape or aggFunc.Fn isn't in that shape's own eligible set, in which case
// the caller falls through to the ordinary exploded-then-grouped Aggregate.
// Split out of lowerAggregate itself (guard clauses instead of nested ifs)
// purely to keep that call site flat; groupBy/aliases are the plain user
// by/without keys, not yet widened by lowerAggregate's own range-bucket
// injection — see the two branches' own docs for why each needs exactly that.
func tryNativeGridVectorAgg(
	input chplan.Node, groupBy []chplan.Expr, aliases []string, aggFunc chplan.AggFunc, s schema.Metrics,
) (chplan.Node, bool) {
	if nativeGrid, ok := input.(*chplan.RangeWindowGridNative); ok {
		if _, eligible := nativeGridVectorAggFns[aggFunc.Fn]; !eligible {
			return nil, false
		}
		return &chplan.RangeWindowGridNativeVectorAgg{
			Input:          nativeGrid,
			Fn:             aggFunc.Fn,
			GroupBy:        groupBy,
			GroupByAliases: aliases,
			AnchorAlias:    rangeBucketAlias,
		}, true
	}
	// ts_grid_vector_agg composed with the rate()/increase() temporality-split
	// UnionAll (cerberus issue #2852, extended to avg/count by #2884): input
	// isn't a bare RangeWindowGridNative — rate()/increase() against a schema
	// with a per-row AggregationTemporality column always splits into
	// derivedRateArm(UnionAll{RangeWindowGridNative, RangeWindow})
	// (issue #2843) — but its CUMULATIVE arm still is one, so fold the outer
	// aggregation into just that arm when the shape matches and the outer Fn
	// is one of the five proven to compose correctly across the union (see
	// nativeGridVectorAggUnionFns' own doc for each Fn's own composition
	// proof — sum/min/max share one, avg and count each need their own
	// dedicated builder below since neither composes by re-applying itself).
	native, delta, ok := rateIncreaseTemporalityUnionArms(input)
	if !ok {
		return nil, false
	}
	if _, eligible := nativeGridVectorAggUnionFns[aggFunc.Fn]; !eligible {
		return nil, false
	}
	// A Recollapse on native composes cleanly here too (cerberus issue
	// #2888, closed): RangeWindowGridNativeVectorAgg's emitter (chsql)
	// interposes an extra level that restores every Recollapse-hoisted
	// shaped key back to its original column name (e.g. "Attributes")
	// before evaluating groupBy against it, mirroring the restoration
	// [emitRangeWindowGridNative] itself already relies on. No guard is
	// needed on any branch of this function.
	switch aggFunc.Fn {
	case chplan.FnAvg:
		return buildTemporalityUnionAvgVectorAgg(native, delta, groupBy, aliases, s), true
	case chplan.FnCount:
		return buildTemporalityUnionCountVectorAgg(native, delta, groupBy, aliases, s), true
	default:
		return buildTemporalityUnionVectorAgg(native, delta, groupBy, aliases, aggFunc, s), true
	}
}

// lowerAggregate handles `sum by (job) (...)`, `sum without (instance) (...)`,
// `count(...)`, `stddev(...)`, `stdvar(...)`, `group(...)`, and
// `quantile(0.95, ...)`. The shape-changing aggregates `topk`/`bottomk` are
// handled separately via lowerTopK — they produce K rows per partition
// rather than one, so they map to a TopK plan node (CH's `LIMIT K BY`)
// instead of the regular Aggregate. `count_values` is handled separately
// via lowerCountValues (one row per (partition, distinct value) pair).
//
// The Aggregate is wrapped with a Project that re-shapes its output into
// the Sample contract (MetricName, Attributes, TimeUnix, Value) so the
// API layer can stream rows through `chclient.Sample` directly. PromQL
// aggregations drop `__name__`, so the projected MetricName is the empty
// string; the projected Attributes is built from the group-key columns.
func lowerAggregate(a *parser.AggregateExpr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	ctx = ctx.atNode(a)
	// min/max/stddev/stdvar/quantile/topk/bottomk over a histogram-VALUED
	// argument (or over an already-dropped nested shape), NESTED under a
	// further wrapper (cerberus issue #2562) —
	// `histogram_quantile(0.5, topk(1, demo_latency_exp_hist))`,
	// `sum(min(demo_latency_exp_hist))`, `abs(stddev(rate(demo_latency_exp_hist[5m])))`,
	// … . [lowerHistogramNativeRoot] only tries this dispatch when the
	// aggregation IS the query's own root; every wrapper reaches its
	// operand through this function's own op-specific dispatch below —
	// TOPK/BOTTOMK straight to [lowerTopK], the rest through the generic
	// `lower(a.Expr, ...)` fallback further down — both of which would
	// otherwise reach [lowerVectorSelector]'s ordinary path and
	// [expHistogramSelectorRouting]'s hard rejection on the histogram
	// selector underneath, rather than the reference "drop the sample,
	// evaluate to empty" answer these ops get at the query root.
	// [lowerExpHistogramDroppingShape] is the same reusable recogniser
	// [lowerHistogramNativeRoot] itself calls (histogram_native_dropping_
	// shape.go) — reusing it here, rather than only
	// [droppingAggregationOverExpHistogram], also reshapes the result to
	// the composable canonical float shape (floatShapedExpHistogramDrop)
	// so a further wrapper around THIS aggregation keeps working, and
	// picks up `topk(3, hist + 1)`-style nested-drop-family arguments too.
	// Checked first, ahead of every op-specific branch, so it closes the
	// nested gap for the five non-early-dispatched ops (min/max/stddev/
	// stdvar/quantile) that reach the generic `lower(a.Expr, ...)` path as
	// well — mirroring how [lowerExpHistogramCountFamily] is threaded both
	// here and in lowerHistogramNativeRoot for count()/group().
	if plan, ok, err := lowerExpHistogramDroppingShape(a, s, ctx); ok {
		return plan, err
	}
	if a.Op == parser.TOPK || a.Op == parser.BOTTOMK {
		return lowerTopK(a, s, ctx)
	}
	if a.Op == parser.LIMITK {
		return lowerLimitK(a, s, ctx)
	}
	if a.Op == parser.COUNT_VALUES {
		return lowerCountValues(a, s, ctx)
	}
	if a.Op == parser.LIMIT_RATIO {
		return lowerLimitRatio(a, s, ctx)
	}
	// count()/group() over an exp-histogram shape, NESTED under a further
	// wrapper (cerberus issue #2549) — `count(m_exp_hist) * 2`,
	// `sum(count(m_exp_hist))`, `abs(group(m_exp_hist))`,
	// `count(rate(m_exp_hist[5m])) * 2`. [lowerHistogramNativeRoot] only
	// tries [lowerExpHistogramCountFamily] when this aggregation IS the
	// query's own root; every wrapper reaches its operand through this
	// function's own generic `lower(a.Expr, ...)` fallback below, which
	// would otherwise hit [lowerVectorSelector]'s ordinary path and
	// [expHistogramSelectorRouting]'s hard rejection. See that function's
	// own doc for why count()/group() need this rather than the
	// histogram-VALUED family's [lowerExpHistogramArgAsCanonicalFloat]
	// opt-in: their own OUTPUT is float-valued, not histogram-valued.
	if plan, ok, err := lowerExpHistogramCountFamily(a, s, ctx); ok {
		return plan, err
	}

	input, err := lower(a.Expr, s, ctx)
	if err != nil {
		return nil, err
	}

	family := mixedAggregateFamily(a.Op)
	input, err = prepareMixedAggregatePlan(input, family)
	if err != nil {
		return nil, err
	}
	if expHistogramAggOpIsMergeable(a.Op) && mixedRowsNeedPreparation(input) {
		return lowerSumOrAvgOverMixedPlan(a, input, s, ctx)
	}
	wrapped, err := lowerPlainAggregateOverInput(a, input, s, ctx, ordinaryPlainAggregateLayout)
	if err != nil {
		return nil, err
	}
	// quantile(phi, V) with phi outside [0, 1] is well-defined in
	// PromQL — see prometheus/promql/quantile.go: phi<0 → -Inf,
	// phi>1 → +Inf. CH's `quantile` aggregate rejects out-of-range
	// phi at the wire layer, so buildAggFunc has already clamped
	// the emitted phi to 0.5; here we wrap the Aggregate output in
	// a Project that overrides Value with the PromQL-spec Inf
	// constant. The per-group identity (MetricName / Attributes /
	// TimeUnix) carries through unchanged from the inner Project.
	if a.Op == parser.QUANTILE {
		return wrapQuantilePhiGuard(wrapped, a, s, ctx)
	}
	return wrapped, nil
}

// wrapQuantilePhiGuard applies PromQL's quantile phi-domain rules to
// the aggregate's output Value. A literal out-of-range phi folds to
// the ±Inf / NaN constant at lowering time (outOfRangePhiInf). A
// computed phi buildAggFunc bound as the aggregate's sanitised
// parameter (sentinel 0.5 when out of domain) is re-lowered here, with
// the same binding, and the guard projects NaN / -Inf / +Inf over the
// sentinel quantile per Prom's quantile() helper. Any other computed
// phi's aggregate collected each group's values, and the quantile,
// domain rules included, is applied to them at the phi each row's step
// evaluates to ([perStepQuantileValueExpr]); the rows carry their step's
// timestamp, which a per-step phi reads.
func wrapQuantilePhiGuard(wrapped chplan.Node, a *parser.AggregateExpr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if !quantilePhiComputed(a) {
		phi, _ := tryScalarLiteral(a.Param)
		if infValue, outOfRange := outOfRangePhiInf(phi); outOfRange {
			return projectValueOverInner(wrapped, s, derivedSampleProjectionLayout(wrapped), func(sampleRoleRefs) chplan.Expr { return &chplan.LitFloat{V: infValue} }), nil
		}
		return wrapped, nil
	}
	phiE, constant, err := quantileConstantPhi(a, s, ctx)
	if err != nil {
		return nil, err
	}
	if constant {
		return projectValueOverInner(wrapped, s, derivedSampleProjectionLayout(wrapped), func(refs sampleRoleRefs) chplan.Expr {
			return outOfRangePhiGuardExpr(phiE, refs.Value)
		}), nil
	}
	phiE, err = lowerScalarArg(a.Param, s, ctx)
	if err != nil {
		return nil, err
	}
	return projectValueOverInner(wrapped, s, derivedSampleProjectionLayout(wrapped), func(refs sampleRoleRefs) chplan.Expr {
		return perStepQuantileValueExpr(refs.Value, phiE)
	}), nil
}

// lowerCountValues lowers `count_values("label", expr) [by(g) | without(g)]`.
// The shape is: for each distinct value of `expr` (within each grouped
// partition), emit a row whose Attributes carry the unique value as a
// synthetic label binding (`<label>=<stringified value>`) plus the
// preserved per-partition labels, and whose Value is the count of input
// series that hit that value.
//
// SQL shape (no grouping):
//
//	SELECT '' AS MetricName,
//	       CAST(map('<label>', <fmtValue>), 'Map(String,String)') AS Attributes,
//	       now64(9) AS TimeUnix,
//	       count() AS Value
//	FROM (<inner>)
//	GROUP BY <fmtValue>
//
// SQL shape (with `by(g)`):
//
//	SELECT '' AS MetricName,
//	       mapWithoutEmpty(map('g', gkey_0, '<label>', <fmtValue>)) AS Attributes,
//	       now64(9) AS TimeUnix,
//	       count() AS Value
//	FROM (<inner>)
//	GROUP BY Attributes['g'], <fmtValue>
//
// SQL shape (with `without(g1, g2)`):
//
//	SELECT '' AS MetricName,
//	       mapConcat(gkey_0, map('<label>', cv_val)) AS Attributes,
//	       now64(9) AS TimeUnix,
//	       count() AS Value
//	FROM (<inner>)
//	GROUP BY mapFilter((k, v) -> NOT (k IN ('g1', 'g2', '<label>')), Attributes) AS gkey_0,
//	         <fmtValue> AS cv_val
//
// SQL shape (with `without()` — degenerate empty without-set):
//
//	GROUP BY mapFilter((k, v) -> NOT (k IN ('<label>')), Attributes) AS gkey_0,
//	         <fmtValue> AS cv_val
//
// The without variant follows the same template as `sum without (...)`
// (see aggregateGroupBy / wrapAggregateForSample): the partition key is
// the Attributes map with the removed labels — and `<label>` itself —
// stripped via mapFilter, and the output Attributes is that partition map
// with the synthetic `<label>=cv_val` binding appended via `mapConcat`.
// Prometheus sets the synthetic label on each sample before grouping, so
// a stored label of the same name never partitions; stripping it from the
// partition map also keeps mapConcat, which keeps duplicate keys rather
// than letting the later one win, from producing a map with two values
// for `<label>`.
func lowerCountValues(a *parser.AggregateExpr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	label, err := countValuesLabel(a)
	if err != nil {
		return nil, err
	}

	// count_values over an expression whose result has already crossed the
	// native-histogram row boundary, NESTED under a further wrapper
	// (cerberus issue #2568) — `histogram_quantile(0.5, count_values("v",
	// <exp-histogram selector>))`. [lowerHistogramNativeRoot] only tries
	// [countValuesOverExpHistogramValue] when count_values IS the query's
	// own root; every wrapper reaches count_values through this function's
	// own generic `lower(a.Expr, ...)` fallback below, which would
	// otherwise hit [lowerVectorSelector]'s ordinary path and
	// [expHistogramSelectorRouting]'s hard rejection instead of the real
	// answer bare `count_values("v", <exp-histogram selector>)` gets — the
	// same bug class as #2562, but count_values belongs to the "preserve"
	// family ([lowerExpHistogramValuedShape]) rather than the "drop" one
	// ([lowerExpHistogramDroppingShape]), so it is threaded here rather
	// than through [lowerAggregate]'s own drop-family dispatch.
	if agg, ok := countValuesOverExpHistogramValue(a, s, ctx); ok {
		input, matched, err := lowerExpHistogramValuedShape(agg.Expr, s, ctx)
		if err != nil {
			return nil, err
		}
		if !matched {
			return nil, fmt.Errorf("promql: internal invariant violated: count_values input is not histogram-valued: %v", agg.Expr)
		}
		return lowerExpHistogramCountValuesOverPlan(agg, input, s, ctx)
	}

	input, err := lower(a.Expr, s, ctx)
	if err != nil {
		return nil, err
	}
	if err := requireMixedPlanPolicy(input, mixedCountValuesFamily, mixedBespoke); err != nil {
		return nil, err
	}
	valueKey := promFixedFloatStringExpr(&chplan.ColumnRef{Name: s.ValueColumn})
	if mixedRowsNeedPreparation(input) {
		// Shadow resolution belongs to the completed operand. Serialize each
		// surviving sample by its kind: histogram placeholder Values are not
		// real floats and must never enter the float value-label group.
		valueKey = mixedCountValuesValueKey(input, valueKey, s)
	}
	return lowerCountValuesOverPlan(
		a,
		label,
		input,
		valueKey,
		s,
		ctx,
	), nil
}

func mixedCountValuesValueKey(input chplan.Node, floatKey chplan.Expr, s schema.Metrics) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
		&chplan.Binary{
			Op:    chplan.OpEq,
			Left:  requireSampleRole(input.RowType(), chplan.RoleDiscriminator),
			Right: &chplan.LitInt{V: mixedDiscriminatorFloat},
		},
		floatKey,
		nativeHistogramStringExpr(s),
	}}
}

// lowerCountValuesOverPlan applies the shared count_values grouping and
// sample projection to input. valueKey is already the exact string that
// becomes the synthetic label: ordinary float rows pass
// [promFixedFloatStringExpr] over Value (Go's 'f' layout, the format
// reference count_values uses), while the native-histogram consumer passes
// Prometheus's histogram String representation built from the published
// thirteen-column row contract.
func lowerCountValuesOverPlan(
	a *parser.AggregateExpr,
	label string,
	input chplan.Node,
	valueKey chplan.Expr,
	s schema.Metrics,
	ctx lowerCtx,
) chplan.Node {
	const (
		valueKeyAlias = "cv_val"
		countAlias    = "cv_count"
	)

	// The partition and the output label map follow Prometheus's
	// set-label-then-group order — see countValuesPartition.
	part := countValuesPartitionOf(a, label, s)
	groupBy, aliases := part.groupBy, part.aliases

	// Range mode (ctx.step > 0): PromQL's count_values partitions
	// **per evaluation step**, not across the whole range. The inner
	// plan's range shape re-aliases the per-step anchor onto TimeUnix
	// (see wrapRangeLatestPerSeries), so grouping by TimeUnix gives
	// the per-anchor partitioning, and the wrapping Project surfaces
	// the anchor as the sample timestamp. Without this thread the
	// aggregate collapsed every anchor into one row stamped
	// `now64(9)`, which the matrix pivot then dropped — every
	// range-mode count_values returned an empty matrix (surfaced by
	// the showcase-promql count_values panel).
	const anchorAlias = "cv_anchor"
	rangeMode := ctx.step > 0
	if rangeMode {
		groupBy = append(groupBy, &chplan.ColumnRef{Name: s.TimestampColumn})
		aliases = append(aliases, anchorAlias)
	}

	// Append the value-as-label group key; the wrapping Project
	// references it by alias to bind the synthetic `<label>` column. A
	// `<label>` the without-list removes again never partitions.
	if !part.labelRemoved {
		groupBy = append(groupBy, valueKey)
		aliases = append(aliases, valueKeyAlias)
	}

	agg := &chplan.Aggregate{
		Roles:          metricRoles(s),
		Input:          input,
		GroupBy:        groupBy,
		GroupByAliases: aliases,
		// Alias count() as cv_count (not Value) so CH's name resolution
		// in the GROUP BY clause doesn't pick up the aggregate alias
		// when it sees `toString(Value)` — CH otherwise errors with
		// `Aggregate function count() AS Value is found in GROUP BY`.
		// The outer Project re-aliases cv_count back to Value.
		AggFuncs: []chplan.AggFunc{
			{Fn: chplan.FnCount, Args: []chplan.Expr{}, Alias: countAlias},
		},
		// count_values returns one row per distinct value; empty input
		// produces no rows naturally because there's nothing to group
		// over. The count() guard isn't needed (and would be wrong —
		// it would suppress the zero-distinct-values case).
		DropEmptyOnNoGroup: false,
	}

	attrs := part.attributes(label, valueKeyAlias)

	// Instant mode stamps the single evaluation timestamp; range mode
	// forwards the per-step anchor captured in the group key above.
	tsExpr := chplan.NowNano()
	if rangeMode {
		tsExpr = &chplan.ColumnRef{Name: anchorAlias}
	}

	return &chplan.Project{
		Roles: metricRoles(s),
		Input: agg,
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
			{Expr: attrs, Alias: s.AttributesColumn},
			{Expr: tsExpr, Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: countAlias}, Alias: s.ValueColumn},
		},
	}
}

// countValuesPartition is count_values' partition: the GROUP BY keys
// (before the value key and any anchor), their aliases, and what the
// output label map is rebuilt from.
//
// Prometheus's aggregationCountValues sets `<label>=<value>` on each
// sample BEFORE it computes the grouping key, so the synthetic label
// replaces a stored label of the same name in the partition, not only on
// the output:
//
//   - by(l1, l2, ...) — one Attributes[lbl] MapAccess per named label
//     other than `<label>` (whose grouping value IS the sample value);
//     the output map is rebuilt by string-literal pairs
//     (`map('l1', gkey_0, ..., '<label>', cv_val)`) wrapped in
//     MapWithoutEmptyValues to drop unset-label slots.
//   - without(l1, l2, ...) — one MapWithoutKeys spanning the full
//     Attributes map with `<label>` removed as well; the output appends
//     the synthetic `<label>` binding to that partition map, which no
//     longer carries the key. When `<label>` is itself in the
//     without-list the value is set and then removed again
//     (labelRemoved): the partition is the without-map alone, the value
//     never partitions, and the output carries no `<label>`.
//   - without() — degenerate "remove nothing" — the full Attributes map
//     minus `<label>`, with the same append.
type countValuesPartition struct {
	groupBy      []chplan.Expr
	aliases      []string
	byLabels     []string
	without      bool
	labelRemoved bool
}

func countValuesPartitionOf(a *parser.AggregateExpr, label string, s schema.Metrics) countValuesPartition {
	p := countValuesPartition{without: a.Without}
	if a.Without {
		// Prometheus's without-list always holds the reserved metadata
		// labels too, so a value label spelled `__name__` is removed again.
		p.labelRemoved = slices.Contains(a.Grouping, label) || slices.Contains(countValuesReservedLabels, label)
		removed := append([]string(nil), a.Grouping...)
		if !p.labelRemoved {
			removed = append(removed, label)
		}
		p.groupBy = []chplan.Expr{&chplan.MapWithoutKeys{
			Map:  &chplan.ColumnRef{Name: s.AttributesColumn},
			Keys: removed,
		}}
		p.aliases = []string{countValuesWithoutKeyAlias}
		return p
	}
	for _, lbl := range a.Grouping {
		if lbl != label {
			p.byLabels = append(p.byLabels, lbl)
		}
	}
	for i, lbl := range p.byLabels {
		// Mirror the matcher-side dotted-fallback so
		// `count_values(...) by (cerberus_ql)` partitions over
		// both the underscored and dotted CH key forms.
		p.groupBy = append(p.groupBy, attributeLookup(s.AttributesColumn, lbl))
		p.aliases = append(p.aliases, fmt.Sprintf("gkey_%d", i))
	}
	return p
}

// countValuesReservedLabels are the labels Prometheus adds to every
// without-list (promql/engine.go's AggregateExpr evaluation).
var countValuesReservedLabels = []string{model.MetricNameLabel, model.MetricTypeLabel, model.MetricUnitLabel}

// countValuesWithoutKeyAlias names the without-partition map key.
const countValuesWithoutKeyAlias = "gkey_0"

// attributes rebuilds the output label map from the partition keys and
// the value key aliased valueKeyAlias.
func (p countValuesPartition) attributes(label, valueKeyAlias string) chplan.Expr {
	partition := &chplan.ColumnRef{Name: countValuesWithoutKeyAlias}
	switch {
	case p.labelRemoved:
		return partition
	case p.without:
		// The partition map no longer carries `<label>`, so appending
		// the synthetic binding leaves one value per key (mapConcat keeps
		// duplicate keys rather than letting the later one win).
		return &chplan.FuncCall{
			Fn: chplan.FnMapMerge,
			Args: []chplan.Expr{
				partition,
				&chplan.FuncCall{
					Fn: chplan.FnMap,
					Args: []chplan.Expr{
						&chplan.LitString{V: label},
						&chplan.ColumnRef{Name: valueKeyAlias},
					},
				},
			},
		}
	}
	// `by(g)` / no grouping — series whose grouped-by label was absent in
	// the OTel-CH Attributes Map don't surface as `{g=""}` on the wire.
	mapArgs := make([]chplan.Expr, 0, (len(p.byLabels)+1)*2)
	for i, lbl := range p.byLabels {
		mapArgs = append(mapArgs, &chplan.LitString{V: lbl}, &chplan.ColumnRef{Name: p.aliases[i]})
	}
	mapArgs = append(mapArgs, &chplan.LitString{V: label}, &chplan.ColumnRef{Name: valueKeyAlias})
	return &chplan.MapWithoutEmptyValues{Map: &chplan.FuncCall{Fn: chplan.FnMap, Args: mapArgs}}
}

// tryStringLiteral returns the value of a *parser.StringLiteral, peeling
// off ParenExpr wrappers. Returns ("", false) if e isn't a string
// literal.
func tryStringLiteral(e parser.Expr) (string, bool) {
	switch v := e.(type) {
	case *parser.StringLiteral:
		return v.Val, true
	case *parser.ParenExpr:
		return tryStringLiteral(v.Expr)
	}
	return "", false
}

// topKDomain resolves a LITERAL topk/bottomk/limitk K against reference
// Prometheus's K rules and, when the query survives them, returns the
// int64 K the plan selects with.
//
// The rules themselves are not here: they live in
// [aggregationParamDomain], which the computed-K path runs too (via a
// [ScalarGuard]) on the value series ClickHouse produces. A literal K is
// simply a one-value series, so passing it through the same function is
// what keeps the two paths from ever disagreeing about the domain.
//
// What is left here is the literal path's own remainder: reference
// truncates the surviving K toward zero (`int64(fParam)`), so
// `topk(1.5, v)` selects the top 1 series.
//
// Returns (k, false, nil) for the regular path, (0, true, nil) for the
// empty-result short-circuit, and a non-nil error for the shapes
// reference Prometheus itself rejects.
func topKDomain(kF float64) (k int64, empty bool, err error) {
	empty, err = aggregationParamDomain([]float64{kF})
	if err != nil || empty {
		return 0, empty, err
	}
	return int64(kF), false, nil
}

// lowerLimitRatio lowers `limit_ratio(r, expr) [by(g) | without(g)]`,
// PromQL's experimental ratio-sampling aggregator. Like topk/bottomk it
// SELECTS a subset of input series and preserves every label of the
// survivors; unlike topk it picks the subset deterministically by a hash
// of each series' label set rather than by Value rank, so the `by/
// without` clause never affects which series survive — it only governs
// the (unused) partitioning, exactly as in reference Prometheus where
// aggregationK runs the ratio sampler per series independent of the
// group key.
//
// Reference semantics (prometheus/promql/engine.go, HashRatioSampler):
//
//	offset(series) = float64(labels.Hash()) / float64(math.MaxUint64)
//	keep when r >= 0: offset < r
//	keep when r <  0: offset >= 1 + r        (the complement of |r|)
//	r == 0           : empty result
//	r  > 1 / r < -1  : warning only; the raw comparison still applies,
//	                   so |r| >= 1 keeps every series.
//	r is NaN         : query error.
//
// labels.Hash() (default `stringlabels` build) is
// `xxhash.Sum64(<encoded label set>)`, where the encoding is the labels
// sorted by name, each emitted as len-prefix(name)+name+len-prefix(value)
// +value with a single length byte per field (see [lenPrefixExpr] for
// the >=255-byte escape that real label sets never trigger). ClickHouse's
// `xxHash64` is byte-for-byte XXH64(seed=0), matching cespare/xxhash/v2,
// so reconstructing that exact byte string from MetricName (the
// `__name__` label) + the Attributes map and hashing it reproduces the
// reference offset bit-for-bit. See [ratioOffsetExpr].
//
// SQL shape (r >= 0):
//
//	SELECT MetricName, Attributes, TimeUnix, Value FROM (<inner>)
//	WHERE <offset> < r
//
// No partition/anchor threading is needed: the predicate is per-row and
// stable across evaluation steps, so the same series survive at every
// anchor — matching Prom's per-step-but-deterministic behaviour.
func lowerLimitRatio(a *parser.AggregateExpr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	input, err := lowerLimitKInput(a.Expr, s, ctx)
	if err != nil {
		return nil, err
	}
	// Instant context: the input relation is the canonical Sample shape,
	// so `__name__` reads straight off the MetricName column. A
	// histogram-valued input publishes that same column under the same
	// name (see [chplan.HistogramProjection]'s output-column contract),
	// so the offset expression is unchanged either way.
	offset := func() chplan.Expr {
		return ratioOffsetExpr(s, &chplan.ColumnRef{Name: s.MetricNameColumn})
	}
	pred, err := limitRatioPredicate(a.Param, offset, s, ctx)
	if err != nil {
		return nil, err
	}
	return &chplan.Filter{Input: input, Predicate: pred}, nil
}

// lowerLimitKInput lowers the input vector shared by limitk (both the
// literal-K and computed-K paths) and limit_ratio while preserving its
// physical sample payload.
//
// Reference Prometheus's LIMITK and LIMIT_RATIO arms of aggregationK
// (promql/engine.go) build every Sample — float or histogram — from
// ev.nextValues and push it onto the group heap / ratio sampler
// unconditionally: neither arm ever branches on `s.H`, unlike TOPK/
// BOTTOMK's explicit `s.H != nil` ignore-and-annotate branch just above
// them in the same function (see histogram_native_drop_aggregation.go,
// which handles the topk/bottomk drop case). A histogram-valued input to
// limitk/limit_ratio therefore needs the recognise-and-PRESERVE treatment
// [lowerSortByLabel]'s fix (cerberus issue #2462) established, not the
// recognise-and-drop treatment topk/bottomk use — cerberus issue #2518.
func lowerLimitKInput(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if hist, ok, err := lowerExpHistogramValuedShape(expr, s, ctx); ok {
		if err != nil {
			return nil, err
		}
		return hist, nil
	}
	// A mixed float/histogram `or` operand (cerberus issue #2613) —
	// `limitk(K, <hist> or <float>)` / `limit_ratio(R, <hist> or <float>)`.
	// Reference Prometheus's LIMITK/LIMIT_RATIO arms of aggregationK push
	// every selected sample onto the heap/sampler regardless of type, the
	// identical no-branch-on-shape posture the pure-histogram case above
	// already gets the preserve treatment for — so a mixed operand gets
	// the same treatment via [lowerMixedExpHistogramSetOp] rather than
	// falling through to the generic [lower], which would hit binary.go's
	// mixed-or catch-all.
	if b, ok := mixedExpHistogramSetOp(expr, s, ctx); ok {
		transform, err := executeMixedSelectorPolicy(mixedLimitFamily, mixedOperandAdmission)
		if err != nil {
			return nil, err
		}
		mixed, err := lowerMixedExpHistogramSetOp(b, s, ctx)
		if err != nil {
			return nil, err
		}
		return transform(mixed), nil
	}
	// A nested drop-family shape (cerberus issue #2528) — e.g.
	// `limitk(3, demo_latency_exp_hist + 0)`. The result is already the
	// canonical float-Value row shape [lowerExpHistogramDroppingShape]
	// produces, so it is not histogram-valued for this function's own
	// "was the input histogram-shaped" contract.
	if dropped, ok, err := lowerExpHistogramDroppingShape(expr, s, ctx); ok {
		if err != nil {
			return nil, err
		}
		return dropped, nil
	}
	input, err := lower(expr, s, ctx)
	if err != nil {
		return nil, err
	}
	if mixedRowsNeedPreparation(input) {
		transform, policyErr := executeMixedSelectorPolicy(mixedLimitFamily, mixedPlanAdmission)
		if policyErr != nil {
			return nil, policyErr
		}
		input = transform(input)
	}
	return input, nil
}

// limitKOrRatioOverExpHistogram recognises `limitk(K, <exp-hist shape>)` /
// `limit_ratio(R, <exp-hist shape>)` as a shape whose OWN result is
// histogram-valued — the gap cerberus issue #2575 reports as a panic.
//
// [lowerLimitKInput] (cerberus issue #2518) already preserves a
// histogram-valued operand when limitk/limit_ratio is lowered — reachable
// either as the query root (via [lowerHistogramNativeRoot]'s op-specific
// dispatch) or nested under another wrapper's generic `lower(a.Expr, ...)`
// fallback inside [lowerAggregate]. What it does NOT do is tell the
// PREDICATE side — [isExpHistogramValuedShape] — that `limitk(K, m)` is
// itself one of the shapes a FURTHER wrapper (`abs(limitk(2, m))`,
// `limitk(2, m) + 0`, `label_replace(limitk(2, m), ...)`) needs to route
// through the shared recognizer set instead of the generic dispatcher.
// Without this recognizer, a float-only wrapper's own opt-in
// ([lowerExpHistogramArgAsCanonicalFloat]) sees `isExpHistogramValuedShape`
// answer false for a `limitk`/`limit_ratio` operand, falls through to the
// plain `lower()` path, and receives the SAME histogram-shaped plan
// [lowerLimitKInput] always produced — just without ever being told to
// expect it, tripping [projectSampleRoles]'s panic in
// histogram_shape_guard.go instead of dropping the sample the way
// reference's float-only functions do for every other histogram-valued
// operand.
//
// The recursive [isExpHistogramValuedShape] check on agg.Expr is what
// keeps this narrow to the PRESERVE case: when agg.Expr is instead one of
// the drop family's shapes (`limitk(2, demo_latency_exp_hist + 0)`),
// [lowerLimitKInput] already answers histogram=false — an ordinary
// canonical float-Value plan needing no special routing here — so this
// recognizer correctly reports false and leaves that shape to the
// generic dispatcher, unchanged.
func limitKOrRatioOverExpHistogram(expr parser.Expr, s schema.Metrics, ctx lowerCtx) (*parser.AggregateExpr, bool) {
	agg, ok := unwrapAggregateExpr(expr)
	if !ok || (agg.Op != parser.LIMITK && agg.Op != parser.LIMIT_RATIO) {
		return nil, false
	}
	if !isExpHistogramValuedShape(agg.Expr, s, ctx) {
		return nil, false
	}
	return agg, true
}

// limitRatioPredicate builds the row predicate implementing
// HashRatioSampler's keep rule for ratio expression `param`, given a
// factory that mints a fresh per-series offset expression.
//
// `offset` is a factory rather than a value because the computed-ratio
// arm needs the offset in two sibling positions and chplan Expr trees
// must stay trees (clone / walk invariants assume distinct nodes).
//
// Shared by the instant lowering (`lowerLimitRatio`) and the
// subquery-matrix lowering (`lowerSubqueryOverLimitRatio`); the two
// differ only in where the series' `__name__` comes from, which is
// exactly what the factory closes over.
func limitRatioPredicate(
	param parser.Expr,
	offset func() chplan.Expr,
	s schema.Metrics,
	ctx lowerCtx,
) (chplan.Expr, error) {
	// Literal-ratio fast path (the common case: `limit_ratio(0.5, v)`,
	// any scalar tree TryFoldScalar reduces). The ratio's sign is known
	// at plan time, so a single comparison suffices and `r == 0` folds
	// to a constant-false predicate (Prometheus returns early on all-zero
	// r), mirroring topk's K<1 degenerate arm.
	if r, ok := tryScalarLiteral(param); ok {
		empty, err := limitRatioParamDomain([]float64{r})
		if err != nil {
			return nil, err
		}
		// Past the domain check r is neither zero (empty) nor NaN, so its
		// sign bit alone picks the arm.
		switch {
		case empty:
			return &chplan.LitBool{V: false}, nil
		case math.Signbit(r):
			// keep offset >= 1 + r (r < 0 here, so 1+r in [0,1))
			return &chplan.Binary{Op: chplan.OpGe, Left: offset(), Right: &chplan.LitFloat{V: 1.0 + r}}, nil
		default:
			// keep offset < r
			return &chplan.Binary{Op: chplan.OpLt, Left: offset(), Right: &chplan.LitFloat{V: r}}, nil
		}
	}

	// Computed ratio (`limit_ratio(scalar(x), v)`, `limit_ratio(time()
	// % 2, v)`, …): the sign isn't known at plan time, so emit the full
	// runtime predicate exactly as HashRatioSampler.AddRatioSampleWithOffset
	// spells it —
	//
	//	(r >= 0 AND offset < r) OR (r < 0 AND offset >= 1 + r)
	//
	// which also yields the empty result for r == 0 (neither arm fires).
	// The ratio Expr is bound per step by lowerScalarArg, so the predicate
	// sees the same ratio series reference's newFParams builds.
	//
	// A NaN ratio is the one value the predicate cannot express: both arms
	// compare false, so the query would answer empty where reference raises
	// "Ratio value is NaN". Register the guard that evaluates the ratio on
	// its own and applies the same domain the literal arm above just used.
	if err := registerScalarGuard(ctx, "limit_ratio ratio", param, s, func(values []float64) error {
		_, err := limitRatioParamDomain(values)
		return err
	}); err != nil {
		return nil, err
	}
	zero := &chplan.LitFloat{V: 0}
	one := &chplan.LitFloat{V: 1}
	// Lower the ratio arg once per predicate slot so no chplan Expr
	// pointer is shared between sibling Binary nodes (keeps the IR a
	// tree, not a DAG — clone / walk invariants assume distinct nodes).
	// lowerScalarArg is deterministic, so the four ratio sub-expressions
	// are structurally identical. A single error site covers all four.
	rExprs := make([]chplan.Expr, 4)
	for i := range rExprs {
		e, err := lowerScalarArg(param, s, ctx)
		if err != nil {
			return nil, fmt.Errorf("promql: limit_ratio ratio: %w", err)
		}
		rExprs[i] = e
	}
	posArm := &chplan.Binary{
		Op:    chplan.OpAnd,
		Left:  &chplan.Binary{Op: chplan.OpGe, Left: rExprs[0], Right: zero},
		Right: &chplan.Binary{Op: chplan.OpLt, Left: offset(), Right: rExprs[1]},
	}
	negArm := &chplan.Binary{
		Op:    chplan.OpAnd,
		Left:  &chplan.Binary{Op: chplan.OpLt, Left: rExprs[2], Right: zero},
		Right: &chplan.Binary{Op: chplan.OpGe, Left: offset(), Right: &chplan.Binary{Op: chplan.OpAdd, Left: one, Right: rExprs[3]}},
	}
	return &chplan.Binary{Op: chplan.OpOr, Left: posArm, Right: negArm}, nil
}

// ratioOffsetExpr builds the CH expression reproducing Prometheus's
// HashRatioSampler.SampleOffset for a series: a deterministic value in
// [0, 1) derived from `xxhash.Sum64` over the canonical length-prefixed
// encoding of the series label set, divided by float64(math.MaxUint64).
//
// The label set is reconstructed from the Attributes map with the
// `__name__` label restored from `nameExpr` (any stored `__name__` key is
// stripped first, so `nameExpr` is authoritative). Keys are sorted ascending
// to match Prometheus's sorted-labels invariant, then each (name, value)
// pair is emitted as lenPrefix(name)+name+lenPrefix(value)+value and the
// whole run concatenated before hashing.
//
// `nameExpr` nil means the input relation carries no per-series metric
// name — the label set IS Attributes, with no `__name__` member at all,
// and the overlay is skipped entirely. That is not a fallback but the
// correct encoding: an input whose name was dropped upstream (`rate(…)`,
// `sum by (…) (…)`) has a genuinely name-less label set in the reference
// engine too, and overlaying `__name__=”` would hash a label set no
// Prometheus series ever has.
func ratioOffsetExpr(s schema.Metrics, nameExpr chplan.Expr) chplan.Expr {
	const (
		mapKeysAlias = "k"
		// float64(math.MaxUint64); the divisor Prometheus uses to map a
		// 64-bit hash into [0, 1).
		maxUint64AsFloat = 18446744073709551615.0
	)

	attrs := chplan.Expr(&chplan.ColumnRef{Name: s.AttributesColumn})

	// full = mapConcat(mapFilter((k, v) -> k != '__name__', Attributes),
	//                  map('__name__', <nameExpr>))
	//
	// The `__name__` label is restored from `nameExpr` and appended to the
	// Attributes map. mapConcat keeps duplicate keys rather than letting
	// the later one win, so a `__name__` key already stored in Attributes
	// is stripped first and `nameExpr` is the only value the hash encodes.
	//
	// The overlay is unconditional *within this branch*: whether a name
	// exists at all is a plan-time question the caller has already
	// answered by passing nil or not, so no CH-side conditional is
	// needed. That matters — every CH spelling of a typed empty-map
	// fallback (`CAST(map(), ?)` binds the Map type as a `?`
	// placeholder; `mapFilter(...)` over Attributes left the branch type
	// indeterminate) poisons ClickHouse's `concat`-vs-`arrayConcat`
	// overload resolution downstream (Code 43) once the expression flows
	// up through the inner aggregate's argMax/GROUP-BY aliasing.
	full := attrs
	if nameExpr != nil {
		full = &chplan.FuncCall{
			Fn: chplan.FnMapMerge,
			Args: []chplan.Expr{
				&chplan.MapWithoutKeys{Map: attrs, Keys: []string{model.MetricNameLabel}},
				&chplan.FuncCall{
					Fn: chplan.FnMap,
					// `__name__` MUST be an inline literal, not a `?`-bound
					// LitString: with the key bound as a placeholder CH can't
					// resolve the map literal's key type at analysis time and
					// mis-dispatches the downstream concat to arrayConcat
					// (Code 43). See chplan.InlineString.
					Args: []chplan.Expr{&chplan.InlineString{V: "__name__"}, nameExpr},
				},
			},
		}
	}

	// Sorted key list of the full map.
	sortedKeys := &chplan.FuncCall{
		Fn:   chplan.FnArraySort,
		Args: []chplan.Expr{&chplan.FuncCall{Fn: chplan.FnMapKeys, Args: []chplan.Expr{full}}},
	}

	// Per-key encoding lambda: lenPrefix(k)+k+lenPrefix(full[k])+full[k].
	//
	// Each piece is wrapped in toString(): ClickHouse overloads `concat`
	// to dispatch to `arrayConcat` when it infers any argument as an
	// Array, and the conditional Map subscript
	// `if(..., mapConcat(...), Attributes)[k]` flowing up through the
	// argMax/GROUP-BY aliasing of the inner aggregate trips that
	// inference (Code 43, "Argument 0 for function arrayConcat must be
	// an array but it has type String"). Forcing every operand to String
	// pins the string-concat overload and keeps the byte output
	// identical.
	keyIdent := &chplan.BareIdent{Name: mapKeysAlias}
	valExpr := &chplan.Subscript{Container: full, Key: keyIdent}
	toStr := func(e chplan.Expr) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{e}}
	}
	perKey := &chplan.FuncCall{
		Fn: chplan.FnConcat,
		Args: []chplan.Expr{
			toStr(lenPrefixExpr(keyIdent)),
			toStr(keyIdent),
			toStr(lenPrefixExpr(valExpr)),
			toStr(valExpr),
		},
	}

	encoded := &chplan.FuncCall{
		Fn: chplan.FnArrayStringConcat,
		Args: []chplan.Expr{
			&chplan.FuncCall{
				Fn: chplan.FnArrayMap,
				Args: []chplan.Expr{
					&chplan.Lambda{Params: []string{mapKeysAlias}, Body: perKey},
					sortedKeys,
				},
			},
		},
	}

	hash := &chplan.FuncCall{Fn: chplan.FnXxHash64, Args: []chplan.Expr{encoded}}

	// offset = toFloat64(hash) / float64(math.MaxUint64)
	return &chplan.Binary{
		Op:    chplan.OpDiv,
		Left:  &chplan.FuncCall{Fn: chplan.FnToFloat64, Args: []chplan.Expr{hash}},
		Right: &chplan.LitFloat{V: maxUint64AsFloat},
	}
}

// Prometheus's stringlabels size prefix, transcribed from
// `encodeSize` (in `model/labels/labels_stringlabels.go`):
//
//	if v < 255 { data[offset] = uint8(v); return }
//	data[offset] = 255
//	data[offset+1] = byte(v)
//	data[offset+2] = byte(v >> 8)
//	data[offset+3] = byte(v >> 16)
//
// `labels.Hash()` is `xxhash.Sum64` over exactly those bytes
// (`labels_stringlabels.go`'s `Labels.Hash`), so the boundary and the byte order
// below are load-bearing, not cosmetic.
const (
	// stringLabelsShortSizeMax is the EXCLUSIVE upper bound of the
	// single-byte form: `v < 255` in encodeSize.
	stringLabelsShortSizeMax = 255
	// stringLabelsLongSizeEscape is the marker byte introducing the
	// four-byte form. It is the boundary value by derivation: the short
	// form only ever writes bytes below stringLabelsShortSizeMax, so that
	// value is the first byte the short form can never produce, which is
	// what lets a reader tell the two forms apart from the first byte.
	stringLabelsLongSizeEscape = stringLabelsShortSizeMax
	// stringLabelsSizeAlias binds the encoded string's size once inside
	// the prefix expression — see [lenPrefixExpr].
	stringLabelsSizeAlias = "n"
	// stringLabelsSizeBindingIndex reads the sole element back out of
	// that one-element binding array.
	stringLabelsSizeBindingIndex = 1
)

// stringLabelsLongSizeShifts are encodeSize's little-endian byte shifts
// for the four-byte form, in emission order (`byte(v)`, `byte(v >> 8)`,
// `byte(v >> 16)`).
var stringLabelsLongSizeShifts = []int64{0, 8, 16}

// lenPrefixExpr renders Prometheus's stringlabels size prefix for the
// string `sExpr`, in BOTH of encodeSize's forms:
//
//	if(n < 255, char(n), char(255, n, bitShiftRight(n, 8), bitShiftRight(n, 16)))
//
// The three little-endian bytes carry no explicit mask because `char`
// converts each argument to UInt8 by wrapping, which IS Go's `byte(v)`
// — the same truncation encodeSize relies on. (Pinned end-to-end by
// TestLimitRatio_ChDBParity_LongLabelValues' 1000-byte case, whose low
// byte 232 differs from both the unmasked value and a saturating one.)
//
// The escape branch is not hypothetical. OTel attribute values are not
// bounded by Prometheus's label-name grammar — `http.url`,
// `db.statement` and `exception.message` routinely exceed 255 bytes —
// and emitting only the single-byte form hashed those series to a
// different offset than `labels.Hash()` does, so `limit_ratio` kept a
// different subset of them than the reference engine.
//
// `n` is bound ONCE, through a one-element `arrayMap` acting as a
// let-binding, rather than re-rendering `length(sExpr)` in all five
// positions the two branches need. `sExpr` is a Map subscript over a
// `mapConcat`; re-rendering it five times per label per row is a real
// cost the single-byte form never had, and the binding keeps the emitted
// expression the size it was.
func lenPrefixExpr(sExpr chplan.Expr) chplan.Expr {
	size := func() chplan.Expr { return &chplan.BareIdent{Name: stringLabelsSizeAlias} }

	longBytes := []chplan.Expr{&chplan.LitInt{V: stringLabelsLongSizeEscape}}
	for _, shift := range stringLabelsLongSizeShifts {
		shifted := size()
		if shift != 0 {
			shifted = &chplan.FuncCall{
				Fn:   chplan.FnBitShiftRight,
				Args: []chplan.Expr{shifted, &chplan.LitInt{V: shift}},
			}
		}
		longBytes = append(longBytes, shifted)
	}

	prefix := &chplan.FuncCall{
		Fn: chplan.FnIf,
		Args: []chplan.Expr{
			&chplan.Binary{Op: chplan.OpLt, Left: size(), Right: &chplan.LitInt{V: stringLabelsShortSizeMax}},
			&chplan.FuncCall{Fn: chplan.FnChar, Args: []chplan.Expr{size()}},
			&chplan.FuncCall{Fn: chplan.FnChar, Args: longBytes},
		},
	}

	return &chplan.FuncCall{
		Fn: chplan.FnArrayElement,
		Args: []chplan.Expr{
			&chplan.FuncCall{
				Fn: chplan.FnArrayMap,
				Args: []chplan.Expr{
					&chplan.Lambda{Params: []string{stringLabelsSizeAlias}, Body: prefix},
					&chplan.FuncCall{
						Fn:   chplan.FnArray,
						Args: []chplan.Expr{&chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{sExpr}}},
					},
				},
			},
			&chplan.LitInt{V: stringLabelsSizeBindingIndex},
		},
	}
}

// lowerTopK lowers `topk(K, expr) [by(g) | without(g)] (...)` and
// `bottomk(K, expr) ...` into a chplan.TopK over the lowered inner
// expression. Unlike a regular aggregation, topk/bottomk preserve
// every input label — `by(...)` only partitions; the result vector
// keeps all the original labels of the surviving series.
//
// Per partition the K series of largest (topk) or smallest (bottomk) Value
// survive; series of equal value are taken in label-set order
// ([topKTieKeys]). chplan.TopK documents the SQL forms the emitter
// renders.
//
// K follows reference Prometheus's parameter domain (see topKDomain):
// K < 1 — including 0, negatives and sub-1 fractions — short-circuits
// to an empty result (a constant-false Filter over the lowered input,
// keeping the canonical column shape); fractional K >= 1 truncates
// toward zero; NaN / int64-overflow K are rejected exactly where the
// reference engine rejects them.
//
// `without (l1, l2, ...)` partitions by "every label except <these>".
// We emit a single `MapWithoutKeys` Expr into the `By` slot — it lowers
// to CH's `mapFilter((k, v) -> NOT (k IN (?,...)), Attributes)`, which
// is exactly the per-series partition key we want for LIMIT K BY. The
// degenerate `without ()` case (empty Grouping) means "remove nothing",
// equivalent to partitioning by the full Attributes map; emit a bare
// ColumnRef so we don't render an empty IN-list (CH rejects that).
//
// Range mode (ctx.step > 0): PromQL's topk/bottomk selects K series
// **per evaluation step**, not K across the whole time range. The inner
// plan (`wrapRangeLatestPerSeries`) re-aliases the per-step anchor onto
// `TimeUnix`, so by appending TimeUnix to the partition list the
// emitter's `LIMIT K BY (<user-partition>, TimeUnix)` selects K rows
// per anchor — matching Prom's per-step semantics. Without this thread,
// `LIMIT K BY <user-partition>` collapses every (series, step) pair
// into a single K-row global window and the matrix pivot loses every
// step beyond the K-th overall.
func lowerTopK(a *parser.AggregateExpr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	// Literal-K fast path (the common case: `topk(5, v)`, `topk(2+3, v)`,
	// any scalar tree TryFoldScalar can reduce). Falls through to the
	// computed-K path when the K argument is a `scalar(<vector>)` call.
	kF, ok := tryScalarLiteral(a.Param)
	if !ok {
		return lowerTopKComputed(a, s, ctx)
	}
	k, empty, err := topKDomain(kF)
	if err != nil {
		return nil, err
	}

	transform, err := executeMixedSelectorPolicy(mixedTopKFamily, mixedPlanAdmission)
	if err != nil {
		return nil, err
	}
	input, err := lower(a.Expr, s, ctx)
	if err != nil {
		return nil, err
	}
	input = transform(input)
	return buildTopKLiteral(a, s, ctx, input, k, empty), nil
}

// buildTopKLiteral builds the literal-K topk/bottomk node over an
// ALREADY-LOWERED input, given the K domain [topKDomain] already
// resolved for it. Split out of [lowerTopK] so cerberus issue #2600's
// mixed-or composition (histogram_native_mixed_or_aggregate_topk.go)
// can reuse the identical K-domain / partition / column-shape rules over
// the mixed `or`'s shadow-resolved float arm instead of a freshly
// lowered `a.Expr` — the only difference between the two callers is
// which chplan.Node `input` names.
func buildTopKLiteral(a *parser.AggregateExpr, s schema.Metrics, ctx lowerCtx, input chplan.Node, k int64, empty bool) chplan.Node {
	if empty {
		// K < 1 → empty result per reference semantics (see
		// topKDomain). Filter the lowered input to zero rows so the
		// plan keeps the canonical column shape — same posture as
		// clamp's degenerate-bounds fold in instant_fns.go.
		return &chplan.Filter{
			Input:     input,
			Predicate: &chplan.LitBool{V: false},
		}
	}

	by, keptMaxK := topKPartition(a, s, ctx)

	return &chplan.TopK{
		Input:    input,
		K:        k,
		By:       by,
		SortExpr: &chplan.ColumnRef{Name: s.ValueColumn},
		Desc:     a.Op == parser.TOPK,
		TieKeys:  topKTieKeys(input, s),
		KeptMaxK: keptMaxK,
		Columns:  topKOutputColumns(input, s),
	}
}

// topKTieKeys is the order topk, bottomk and limitk pick among series the
// value ranking leaves tied — for limitk, among all of a group's series:
// ascending by label set, so the earliest label sets survive.
//
// Reference Prometheus (promql/engine.go, evaluator.aggregationK, lines
// 4756-4791 of the v3.16.0 engine go.mod pins) walks the input series in
// storage order and keeps a k-sized heap. A series enters while the heap
// has room, and afterwards only when its value is strictly better than
// the heap's root (`group.heap[0].F < s.F` for topk, `>` for bottomk), so
// a series that ties the root never displaces it: among tied series the
// ones reached first survive. limitk keeps the first k series it reaches
// outright. Storage order is label-set order wherever Prometheus reads
// persisted blocks or merges more than one querier (the merge querier
// selects sorted series from each); the in-memory head alone yields
// series in the order they were first ingested, which a ClickHouse table
// does not record. Label-set order is therefore the order cerberus can
// reproduce.
//
// That reproduces the heap exactly when the tied series are never evicted
// after entering it: k = 1, a tie among the k best values (no better
// series follows a tied one into a full heap), and limitk. When a
// strictly better series arrives after tied ones have filled the heap,
// the heap evicts whichever tied series sits at its root, which depends
// on the heap's internal layout rather than on label order; there the
// two can keep different members of the tie (#4876).
//
// Over an aggregation the reference reads the groups in the order of
// their first input series, which the Aggregate does not carry; the
// output labels order tied groups instead, and the two orders part when
// the grouping drops a label the input's label order leads with (#4877).
//
// The keys are the input's own columns — its metric name when it carries
// one, then its attribute Map — rather than a computed label-set key such
// as [labelSetOrderKey], which would be materialised for every row the
// ranking reads. On a range TopK with K up to [topKKeptMaxK] the emitter
// keeps K rows per partition in a bounded aggregate instead of sorting
// every input row (chsql's emitTopKKept), so the keys are held for those K
// rows only. A Map compares as its
// sequence of (name, value) pairs, and the selector projection stores the
// label names in their served spelling sorted by name, so the two keys
// order series the way labels.Compare does whenever the compared series
// share their metric name (or every label name sorts after `__name__`)
// and any label a lowering appends after the sorted ones — the
// classic-bucket fan-out's `le` — has the same value in both, as it does
// within a `by (le)` group. Outside those cases the order is still one
// fixed order of the label sets, so every evaluation keeps the same
// series.
func topKTieKeys(input chplan.Node, s schema.Metrics) []chplan.Expr {
	attrs := &chplan.ColumnRef{Name: s.AttributesColumn}
	if rows := input.RowType(); !rows.Open {
		if _, ok := rows.ByName(s.MetricNameColumn); ok {
			return []chplan.Expr{&chplan.ColumnRef{Name: s.MetricNameColumn}, attrs}
		}
	}
	return []chplan.Expr{attrs}
}

// lowerLimitK lowers PromQL's experimental `limitk(K, expr) [by(g) |
// without(g)] (...)` aggregator. Unlike topk/bottomk, limitk does NOT
// rank by value: per aggregation group it returns up to K series — the
// label-set-earliest ones, [topKTieKeys] — with their samples unchanged.
// The result vector keeps every original label of the surviving series —
// `by(...)` only partitions, it does not drop labels (same shape contract
// as topk).
//
// The TopK carries no SortExpr, only the label-set TieKeys, so the
// emitter keeps the K label-set-earliest rows per partition — the K series
// reference reaches first in its label-sorted storage order. The partition shape and the K-domain
// rules are shared verbatim with topk/bottomk (topKPartition /
// topKDomain): K < 1 short-circuits to an empty result, fractional
// K >= 1 truncates toward zero, NaN / int64-overflow K are rejected.
//
// Computed K (`limitk(scalar(<vector>), v)`) falls through to
// lowerTopKComputed, which swaps CH's constant-only LIMIT for a
// `row_number() OVER (PARTITION BY <by> ORDER BY <label set>) <= K` rank
// filter, keeping the same K series the literal path keeps.
//
// Range mode (ctx.step > 0): like topk, limitk selects K series per
// evaluation step. topKPartition appends the per-step TimeUnix anchor
// so `LIMIT K BY (<user-partition>, TimeUnix)` fires per anchor.
func lowerLimitK(a *parser.AggregateExpr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	kF, ok := tryScalarLiteral(a.Param)
	if !ok {
		return lowerTopKComputed(a, s, ctx)
	}
	k, empty, err := topKDomain(kF)
	if err != nil {
		return nil, err
	}

	input, err := lowerLimitKInput(a.Expr, s, ctx)
	if err != nil {
		return nil, err
	}
	if empty {
		// K < 1 → empty result per reference semantics (see
		// topKDomain). Filter the lowered input to zero rows so the
		// plan keeps the canonical column shape — same posture as
		// lowerTopK's K-too-small fold.
		return &chplan.Filter{
			Input:     input,
			Predicate: &chplan.LitBool{V: false},
		}, nil
	}

	by, keptMaxK := topKPartition(a, s, ctx)

	return &chplan.TopK{
		Input:     input,
		K:         k,
		By:        by,
		Unordered: true,
		TieKeys:   topKTieKeys(input, s),
		KeptMaxK:  keptMaxK,
		Columns:   limitKOutputColumns(input, s),
	}, nil
}

// topKPartition derives the partition expressions for `topk`/`bottomk`
// from the aggregation's grouping shape. Shared between the literal-K
// and computed-K lowering paths because the partition semantics are
// identical — only the K binding differs.
//
// `without (...)` partitions by Attributes minus the listed labels;
// `without ()` partitions by the full Attributes map (so each series
// is its own partition); `by (l1, ...)` partitions by the listed
// label values. Range mode (ctx.step > 0) appends the TimeUnix anchor
// so the topk fires per evaluation step rather than globally — the
// PromQL semantics for `topk(K, v)` over a range.
//
// The second result is the TopK's KeptMaxK: [topKKeptMaxK] for a range
// partition, whose input rows come from a grid fan-out, and 0 for an
// instant one.
func topKPartition(a *parser.AggregateExpr, s schema.Metrics, ctx lowerCtx) ([]chplan.Expr, int64) {
	var by []chplan.Expr
	switch {
	case a.Without && len(a.Grouping) == 0:
		// `topk(K, v) without ()` — partition by the full Attributes map.
		by = []chplan.Expr{&chplan.ColumnRef{Name: s.AttributesColumn}}
	case a.Without:
		// `topk(K, v) without (l1, l2)` — partition by `Attributes` with
		// the listed labels stripped via mapFilter. Single MapWithoutKeys
		// Expr keeps the per-series partition shape symmetric with the
		// non-shape-changing aggregation path (`aggregateGroupBy`).
		by = []chplan.Expr{&chplan.MapWithoutKeys{
			Map:  &chplan.ColumnRef{Name: s.AttributesColumn},
			Keys: append([]string(nil), a.Grouping...),
		}}
	default:
		by = make([]chplan.Expr, 0, len(a.Grouping))
		for _, label := range a.Grouping {
			// Dotted-fallback parity with the matcher / non-topk
			// aggregation path: `topk(K, v) by (cerberus_ql)` partitions
			// across both the underscored and dotted CH-keyed rows.
			by = append(by, attributeLookup(s.AttributesColumn, label))
		}
	}

	// Range mode: thread the per-step anchor (TimeUnix re-aliased from
	// anchor_ts by the inner wrapRangeLatestPerSeries) into the partition
	// list so the per-partition top-K fires per anchor. The instant path
	// (ctx.step == 0) keeps the original partition shape so the existing
	// instant-mode fixtures stay byte-stable.
	if ctx.step > 0 {
		return append(by, &chplan.ColumnRef{Name: s.TimestampColumn}), topKKeptMaxK
	}
	return by, 0
}

// topKKeptMaxK is the largest literal K a TopK over per-step partitions
// selects with the kept-rows form ([chplan.TopK] KeptMaxK); a larger K
// sorts. It is the crossover measured on a range `bottomk(K, <selector>)`
// over 20,000 series and 31 steps, peak memory in MB of the ORDER BY form
// without tie keys / the ORDER BY form with them / the kept form:
//
//	K      ClickHouse 26.3      ClickHouse 26.8
//	100    53 / 131 / 53        95 / 197 / 101
//	1000   53 / 139 / 63        95 / 209 / 170
//	5000   87 / 201 / 192       95 / 242 / 495
//
// Up to 1000 the kept form stays near the untied sort on both versions;
// by 5000 it costs as much as the tied sort on 26.3 and twice as much on
// 26.8, because each kept tuple is held as a generic value (#4880).
const topKKeptMaxK = 1000

// canonicalSampleColumns adapts the schema's configurable column naming
// into the [chplan.SampleColumns] shape every chplan classifier takes.
// The names are configuration — a schema override can rename any of the
// four — so the classifiers are handed the live naming rather than the
// OTel-CH defaults.
func canonicalSampleColumns(s schema.Metrics) chplan.SampleColumns {
	return chplan.SampleColumns{
		MetricName: s.MetricNameColumn,
		Attributes: s.AttributesColumn,
		Timestamp:  s.TimestampColumn,
		Value:      s.ValueColumn,
	}
}

// topKOutputColumns derives the outer SELECT list a [chplan.TopK] projects
// over `input` from what `input` ACTUALLY exposes, rather than declaring
// the canonical quadruple and hoping the input agrees.
//
// topk / bottomk / limitk re-project their input's rows without re-keying
// them, so their output column set IS their input's column set. A
// canonical input (a selector, a binop, a name-preserving Project) carries
// (MetricName, Attributes, Timestamp, Value), and naming them pins a
// fixed-arity list for the chDB round-trip runner and the handler
// projection. A DERIVED input — an instant-mode [chplan.RangeWindow], the
// shape `topk(2, sum_over_time(m[5m]))` lowers to — exposes only
// (group keys…, Value): no MetricName and no timestamp exist in that
// scope, so naming them emits a reference ClickHouse rejects with code 47,
// `Unknown expression identifier 'MetricName'`. The empty list renders
// `SELECT *`, which forwards whatever the input produces verbatim — the
// derivation, not a second declaration of it.
//
// [chplan.IsDerivedShape] is the one classifier for that question, shared
// with the HTTP layer's canonical-sample projection and the emitter's
// VectorSetOp arm canonicalisation, so the three cannot disagree about one
// node's column set.
func topKOutputColumns(input chplan.Node, s schema.Metrics) []string {
	if chplan.IsDerivedShape(input, canonicalSampleColumns(s)) {
		return nil
	}
	return []string{
		s.MetricNameColumn,
		s.AttributesColumn,
		s.TimestampColumn,
		s.ValueColumn,
	}
}

// limitKOutputColumns preserves every public payload column selected by
// limitk. Ordinary float inputs retain the established explicit quartet;
// histogram and mixed schemas use SELECT * so their payload and discriminator
// pass through unchanged. The decision comes from the input's declared
// physical roles rather than a duplicate flag on TopK.
func limitKOutputColumns(input chplan.Node, s schema.Metrics) []string {
	row := input.RowType()
	if row.Has(chplan.RoleHistogramField) || row.Has(chplan.RoleDiscriminator) {
		return nil
	}
	return topKOutputColumns(input, s)
}

// lowerTopKComputed lowers `topk`/`bottomk`/`limitk` with a K that is
// any scalar-valued PromQL expression rather than a foldable literal —
// `topk(scalar(<vector>), v)`, `topk(scalar(x) * 2, v)`,
// `topk(ceil(scalar(x) / 3) + 1, v)`, `topk(time() % 5, v)`. CH's LIMIT
// clause requires a constant, so the lowering routes K through
// chplan.TopK's KExpr slot and the emitter renders a `row_number()
// OVER (...) <= K` rank filter (see emitTopKComputed).
//
// K binds through [lowerScalarArg], the single owner of "scalar-typed
// PromQL expression → chplan.Expr": the parser's type checker closes
// that space over literals, arithmetic, `scalar(<vector>)`, `time()` and
// `pi()`, so every shape the grammar admits in K position is covered by
// construction — there is no residual shape for a guard to reject. The
// resulting Expr is materialised as a one-row relation because KExpr is
// a Node slot (the emitter resolves its configured [chplan.RoleValue] column).
//
// [topKDomainExpr] applies the runtime half of the K-domain rules the
// literal path resolves in [topKDomain].
func lowerTopKComputed(a *parser.AggregateExpr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	// Only limitk ever preserves a histogram-valued input (see
	// [lowerLimitKInput]'s doc comment) — topk/bottomk's histogram-only
	// case is always intercepted upstream, at the top of lowerAggregate
	// (root OR nested, cerberus issue #2562) or, when this aggregation is
	// itself the query's root, even earlier by lowerHistogramNativeRoot,
	// by droppingAggregationOverExpHistogram (histogram_native_drop_
	// aggregation.go), so `input` here is never histogram-valued for
	// them and the plain [lower] dispatch is unchanged for that path.
	var input chplan.Node
	var transform mixedPlanTransform
	var err error
	if a.Op == parser.LIMITK {
		input, err = lowerLimitKInput(a.Expr, s, ctx)
	} else {
		transform, err = executeMixedSelectorPolicy(mixedTopKFamily, mixedPlanAdmission)
		if err == nil {
			input, err = lower(a.Expr, s, ctx)
		}
	}
	if err != nil {
		return nil, err
	}
	if a.Op != parser.LIMITK {
		input = transform(input)
	}
	return buildTopKComputed(a, s, ctx, input)
}

// buildTopKComputed builds the computed-K topk/bottomk/limitk node over
// an ALREADY-LOWERED input. Split out of [lowerTopKComputed] so cerberus
// issue #2600's mixed-or composition
// (histogram_native_mixed_or_aggregate_topk.go) can reuse the identical
// K-domain / partition / column-shape rules over the mixed `or`'s
// shadow-resolved float arm instead of a freshly lowered `a.Expr` — the
// only difference between the two callers is which chplan.Node `input`
// names.
func buildTopKComputed(a *parser.AggregateExpr, s schema.Metrics, ctx lowerCtx, input chplan.Node) (chplan.Node, error) {
	// The K domain is reference Prometheus's, and reference applies it to
	// the parameter's whole per-step value series before it aggregates
	// anything. A computed K has no value until the query runs, and the
	// rejection messages quote the offending value, so the check rides
	// beside the plan as its own statement — see [ScalarGuard].
	if err := registerScalarGuard(ctx, a.Op.String()+" K", a.Param, s, func(values []float64) error {
		_, err := aggregationParamDomain(values)
		return err
	}); err != nil {
		return nil, err
	}

	// Lower the K argument in instant context (step=0). chplan.TopK's
	// KExpr is a one-row relation the emitter reads with an UNCORRELATED
	// `(SELECT … LIMIT 1)`, so there is no per-row anchor in scope for a
	// per-step K to key off and K binds once per statement. Reusing the
	// surrounding ctx (with step > 0) would also drag a StepGrid CROSS
	// JOIN into the K subtree — the result vector's shape comes from
	// `a.Expr`, not the K subtree.
	kCtx := ctx.withPinnedScalars()
	kCtx.step = 0
	kValue, err := lowerScalarArg(a.Param, s, kCtx)
	if err != nil {
		return nil, err
	}
	kExpr := &chplan.Project{
		Roles: metricRoles(s),
		Input: &chplan.OneRow{},
		Projections: []chplan.Projection{
			{Expr: topKDomainExpr(kValue), Alias: s.ValueColumn},
		},
	}

	columns := topKOutputColumns(input, s)
	if a.Op == parser.LIMITK {
		columns = limitKOutputColumns(input, s)
	}

	// A computed K has no literal to bound, so KeptMaxK stays unused: the
	// rank window always orders by the tie keys.
	by, _ := topKPartition(a, s, ctx)
	t := &chplan.TopK{
		Input:   input,
		KExpr:   kExpr,
		By:      by,
		TieKeys: topKTieKeys(input, s),
		Columns: columns,
	}
	if a.Op == parser.LIMITK {
		// limitk has no value ranking: the rank window orders by the
		// tie key alone.
		t.Unordered = true
	} else {
		t.SortExpr = &chplan.ColumnRef{Name: s.ValueColumn}
		t.Desc = a.Op == parser.TOPK
	}
	return t, nil
}

// topKDomainExpr is the runtime sibling of [topKDomain]: it folds a
// computed K into the rank threshold `row_number() <= K` compares
// against, so the two paths agree on the K domain.
//
// Ranks start at 1, so a threshold below 1 selects nothing and a
// fractional threshold truncates for free (`_rn <= 2.7` ⇔ `_rn <= 2`) —
// which is reference's `params.Max() < 1 → empty result` and its
// `int64(fParam)` truncation, with no cast needed. The one shape that
// does need folding is NaN: an unfolded NaN threshold would compare
// false and read as "empty" only by accident, and CH's integer casts
// turn it into 0 or a saturated maximum depending on version. Fold it to
// [topKEmptyThreshold] explicitly so the empty result is the plan's
// intent rather than a coincidence of comparison semantics.
func topKDomainExpr(k chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{
		Fn: chplan.FnIf,
		Args: []chplan.Expr{
			isNaNExpr(k),
			&chplan.LitFloat{V: topKEmptyThreshold},
			k,
		},
	}
}

// topKEmptyThreshold is the rank threshold that selects no series:
// row_number() is 1-based, so any value below 1 is empty and 0 is the
// canonical spelling.
const topKEmptyThreshold = 0

// groupKeyAliases returns ["gkey_0", "gkey_1", ...] of length n. Empty
// slice for n=0 so unaggregated aggregates (`count(up)` with no `by/
// without`) still skip the aliasing path.
func groupKeyAliases(n int) []string {
	if n == 0 {
		return nil
	}
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("gkey_%d", i)
	}
	return out
}

// wrapAggregateForSample produces the Sample-shape Project on top of an
// Aggregate (or, since cerberus issue #2763, a
// chplan.RangeWindowGridNativeVectorAgg — the ForEach-combinator narrowing
// that elides an ordinary Aggregate for an eligible native-grid vector
// aggregation) so downstream `chclient.Sample` decoding works for any
// PromQL aggregation.
//
//	MetricName  = ''                          (aggregations drop __name__)
//	Attributes  = map('lbl0', gkey_0, ...)    for `by (lbl0, lbl1, ...)`
//	            | gkey_0                       for `without (...)` (mapFilter output)
//	            | empty Map(String,String)     for unaggregated forms
//	TimeUnix    = now64(9)                    (instant mode — eval time)
//	            | <bucketAlias>                (range mode — per-step anchor)
//	Value       = <aggFunc alias>             (sum / avg / quantile / ...)
//
// agg is typed as the generic chplan.Node (not *chplan.Aggregate) purely so
// both callers can share this one wrap: its body only ever threads agg
// through as the wrapping Project's Input, never inspects it further, so
// both node kinds — which publish the IDENTICAL (group-key columns, a
// TimeUnix-bearing column under bucketAlias, Value) row shape — resolve
// through the exact same projection.
//
// rangeBucketed reflects whether agg carries an extra TimeUnix group key
// (range mode); when true the projection's TimeUnix slot references the
// bucket alias agg exposed so per-step aggregation rows propagate onto the
// canonical column shape.
func wrapAggregateForSample(agg chplan.Node, a *parser.AggregateExpr, s schema.Metrics, aliases []string, rangeBucketed bool, bucketAlias string) chplan.Node {
	tsExpr := chplan.NowNano()
	if rangeBucketed {
		tsExpr = &chplan.ColumnRef{Name: bucketAlias}
	}

	return &chplan.Project{
		Roles: metricRoles(s),
		Input: agg,
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: s.MetricNameColumn},
			{Expr: promAggregateAttributesExpr(a, aliases), Alias: s.AttributesColumn},
			{Expr: tsExpr, Alias: s.TimestampColumn},
			{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
		},
	}
}

// promAggregateAttributesExpr rebuilds the Attributes map a PromQL
// aggregation's `by`/`without` clause implies, from the group-key
// aliases the underlying [chplan.Aggregate] projected them under. Split
// out of [wrapAggregateForSample] so
// histogram_native_mixed_or_aggregate.go's plain (float-side) branch of
// a `sum`/`avg`-wrapped mixed `or` (cerberus issue #2346) rebuilds
// Attributes identically to every other plain PromQL aggregation,
// instead of drifting with its own copy.
func promAggregateAttributesExpr(a *parser.AggregateExpr, aliases []string) chplan.Expr {
	switch {
	case len(aliases) == 0:
		// No grouping — emit an empty Map(String, String).
		return emptyAttrsMap()
	case a.Without:
		// Single mapFilter-derived attribute column; the gkey IS the map.
		return &chplan.ColumnRef{Name: aliases[0]}
	default:
		// `sum by (job, instance) (...)` over series whose `job` label is
		// absent produces a gkey with the CH-Map default empty string
		// (`Attributes['job']` returns `''` when the key is missing).
		// PromQL's canonical Labels representation drops empty-valued
		// labels, so wrap the map() literal with MapWithoutEmptyValues
		// to strip empty-valued entries before the wire layer renders
		// them. Series with an explicit `""` label value canonicalise
		// the same way upstream, so this is lossless for real-world
		// inputs.
		args := make([]chplan.Expr, 0, len(a.Grouping)*2)
		for i, label := range a.Grouping {
			args = append(args, &chplan.LitString{V: label}, &chplan.ColumnRef{Name: aliases[i]})
		}
		return &chplan.MapWithoutEmptyValues{
			Map: &chplan.FuncCall{Fn: chplan.FnMap, Args: args},
		}
	}
}

// emptyAttrsMap returns a CH expression for an empty Map(String,String),
// used when an aggregation drops all labels (e.g. `count(up)` with no
// `by/without` clause).
func emptyAttrsMap() chplan.Expr {
	return &chplan.FuncCall{
		Fn: chplan.FnCast,
		Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnMap, Args: nil},
			&chplan.LitString{V: "Map(String,String)"},
		},
	}
}

// aggregateGroupBy builds the group-key list for an aggregation. For
// `by (...)` it returns one MapAccess per named label; for `without (...)`
// it returns a single MapWithoutKeys spanning the full Attributes map with
// the named labels stripped.
//
// `without ()` (empty Grouping list) is the degenerate "remove nothing"
// shape — equivalent to grouping by the full Attributes map. Emitting a
// MapWithoutKeys{Keys: []} would lower to `mapFilter((k, v) -> NOT (k
// IN ()), Attributes)`, which CH rejects as a syntax error (empty IN
// list). Short-circuit to a bare ColumnRef so the GroupBy slot
// references `Attributes` directly. Semantics match Prometheus's
// `aggregators.test` "Empty without" case: one output row per unique
// input label set, with all labels preserved (aggregation drops only
// `__name__`, which the OTel-CH Attributes map never contains).
func aggregateGroupBy(a *parser.AggregateExpr, s schema.Metrics) ([]chplan.Expr, error) {
	if a.Without {
		if len(a.Grouping) == 0 {
			return []chplan.Expr{
				&chplan.ColumnRef{Name: s.AttributesColumn},
			}, nil
		}
		return []chplan.Expr{
			&chplan.MapWithoutKeys{
				Map:  &chplan.ColumnRef{Name: s.AttributesColumn},
				Keys: append([]string(nil), a.Grouping...),
			},
		}, nil
	}
	out := make([]chplan.Expr, 0, len(a.Grouping))
	for _, label := range a.Grouping {
		// Re-use the matcher-side dotted-fallback helper so a
		// `sum by (cerberus_ql)` clause hits both the underscored AND
		// dotted row keys, matching the resolution `cerberus_ql{...}`
		// gets from buildPredicate. Without parity here the grouping
		// would collapse every dotted-keyed row into a single "" bucket
		// while the matcher path saw them as distinct series.
		out = append(out, attributeLookup(s.AttributesColumn, label))
	}
	return out, nil
}

// buildAggFunc produces the single AggFunc for an aggregation. The output-
// shape-changing aggregates `topk`/`bottomk` and `count_values` are handled
// out-of-band via lowerTopK / lowerCountValues before this function is
// called. Anything else that reaches the default arm here is rejected.
//
// ctx is consumed only by the computed-phi quantile path (lowerScalarArg
// needs the eval anchor for `scalar()` / `time()` shapes).
func buildAggFunc(a *parser.AggregateExpr, s schema.Metrics, ctx lowerCtx) (chplan.AggFunc, error) {
	valueArg := &chplan.ColumnRef{Name: s.ValueColumn}

	switch a.Op {
	case parser.SUM, parser.COUNT, parser.AVG, parser.MIN, parser.MAX, parser.STDDEV, parser.STDVAR:
		if a.Param != nil {
			return chplan.AggFunc{}, fmt.Errorf("promql: aggregation %s does not take a parameter", a.Op.String())
		}
		fn, err := plainAggCH(a.Op)
		if err != nil {
			return chplan.AggFunc{}, err
		}
		return chplan.AggFunc{
			Fn:    fn,
			Args:  []chplan.Expr{valueArg},
			Alias: s.ValueColumn,
		}, nil

	case parser.GROUP:
		// PromQL `group(...)` returns 1 for every label combination; emit
		// `any(toFloat64(1))` which yields a constant 1.0 per CH group.
		//
		// The `1` literal is wrapped in `toFloat64(...)` because the
		// clickhouse-go/v2 driver renders Go `int64(1)` as the SQL
		// literal `1` and CH narrows that to `UInt8`. `any(UInt8)`
		// returns UInt8, and the downstream cursor scans Value as
		// `*float64`. The driver refuses to convert UInt8 → *float64
		// at Scan time (`converting UInt8 to *float64 is unsupported`)
		// and the prom handler surfaces it as a 502. Wrapping in
		// `toFloat64(?)` forces CH to project Float64 on the wire
		// regardless of the bound literal's inferred type. Mirrors the
		// same wrap in [lowerAbsent] and [syntheticScalarVector]'s
		// callers. Cannot piggy-back on
		// `chsql/emit_node.go::intReturningAggregates` because `any`
		// over a Float64 / Array(Float64) column (e.g.
		// `any(ExplicitBounds)` in histogram_quantile) must NOT be
		// wrapped, so the fix has to be at the literal — not the
		// aggregate-name dispatch.
		if a.Param != nil {
			return chplan.AggFunc{}, fmt.Errorf("promql: group() does not take a parameter")
		}
		return chplan.AggFunc{
			Fn: chplan.FnAny,
			Args: []chplan.Expr{
				&chplan.FuncCall{
					Fn:   chplan.FnToFloat64,
					Args: []chplan.Expr{&chplan.LitInt{V: 1}},
				},
			},
			Alias: s.ValueColumn,
		}, nil

	case parser.QUANTILE:
		if phi, ok := tryScalarLiteral(a.Param); ok {
			// CH's `quantile(phi)` aggregate errors on phi outside
			// [0, 1]; clamp the emitted phi to a safe sentinel (0.5)
			// for those cases. lowerAggregate post-Projects the Value
			// column to ±Inf (matching Prom's funcQuantile semantics)
			// so the clamped value is never observed.
			emitPhi := phi
			if _, outOfRange := outOfRangePhiInf(phi); outOfRange {
				emitPhi = 0.5
			}
			return chplan.AggFunc{
				Fn:     chplan.FnQuantile,
				Params: []chplan.Expr{&chplan.LitFloat{V: emitPhi}},
				Args:   []chplan.Expr{valueArg},
				Alias:  s.ValueColumn,
			}, nil
		}
		// Computed phi (`quantile(scalar(x), v)`, `quantile(time(), v)`).
		// In a single-step lowering it binds once as a scalar-subquery
		// parameter ([quantileConstantPhi]): CH accepts a scalar subquery in the
		// aggregate-parameter position, but errors at runtime on a phi
		// outside [0, 1], so sanitizedPhiParamExpr clamps it to a 0.5
		// sentinel and wrapQuantilePhiGuard maps the out-of-domain cases
		// to NaN / -Inf / +Inf (outOfRangePhiGuardExpr) — the literal
		// path's split, resolved at runtime. Otherwise the group collects
		// its values and wrapQuantilePhiGuard applies the quantile at each
		// step's level ([perStepQuantileAggFunc]).
		phiE, constant, err := quantileConstantPhi(a, s, ctx)
		if err != nil {
			return chplan.AggFunc{}, err
		}
		if !constant {
			return perStepQuantileAggFunc(valueArg, s.ValueColumn), nil
		}
		return chplan.AggFunc{
			Fn:     chplan.FnQuantile,
			Params: []chplan.Expr{sanitizedPhiParamExpr(phiE)},
			Args:   []chplan.Expr{valueArg},
			Alias:  s.ValueColumn,
		}, nil

	case parser.COUNT_VALUES:
		// Unreachable from the wire: count_values changes the output shape
		// (a synthetic label per distinct value), so lowerAggregate and
		// lowerSubqueryOverAggregate intercept it before buildAggFunc is
		// consulted. Arriving here is a routing bug, not a missing feature.
		return chplan.AggFunc{}, fmt.Errorf("promql: %s must be lowered by lowerCountValues, not the generic aggregate path", a.Op.String())
	}

	return chplan.AggFunc{}, fmt.Errorf("promql: aggregation op %s is not yet supported", a.Op.String())
}

// plainAggCH maps a non-parameterised PromQL aggregator to its CH Fn.
func plainAggCH(op parser.ItemType) (chplan.Fn, error) {
	switch op {
	case parser.SUM:
		return chplan.FnSum, nil
	case parser.COUNT:
		return chplan.FnCount, nil
	case parser.AVG:
		return chplan.FnAvg, nil
	case parser.MIN:
		return chplan.FnMinSkipNaN, nil
	case parser.MAX:
		return chplan.FnMaxSkipNaN, nil
	case parser.STDDEV:
		return chplan.FnStddevPop, nil
	case parser.STDVAR:
		return chplan.FnVarPop, nil
	}
	return "", fmt.Errorf("promql: aggregation op %s is not yet supported", op.String())
}
