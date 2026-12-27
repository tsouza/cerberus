// Package engine orchestrates the shared cerberus query pipeline:
//
//	parse → lower (inside Lang.Parse) → wrap-projection → optimize →
//	emit → execute
//
// Engine owns this loop so the per-API handlers (prom / loki / tempo)
// stay thin: each handler is just (a) HTTP routing, (b) per-language
// adapter wiring, and (c) the response-shape pivot.
//
// Per-language differences live behind the Lang interface: the parser
// type stays inside the adapter, lowering happens inside Lang.Parse,
// and the sample-row reshaping lives behind Lang.ProjectSamples.
//
// Execution strategy: route A (the default for the overwhelming majority
// of traffic) emits one optimized plan into one ClickHouse statement and
// pushes all reduction into CH. For the narrow memory-unbounded
// anchor-fan-out class, the sharded-pushdown solver (internal/solver,
// docs/solver.md) re-anchors K copies of the same optimized plan onto
// disjoint anchor slices, emits each via chsql.Emit, and concatenates the
// streams — no new evaluator, no new SQL template, and the all-or-nothing
// wire contract preserved. The solver hooks the seam between
// Optimizer.Run and chsql.Emit (see QueryPlan / QueryPlanCursor) and is
// off by default. The invariant set lives in docs/performance.md.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/tsouza/cerberus/internal/actuals"
	"github.com/tsouza/cerberus/internal/cerbtrace"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/routememo"
	"github.com/tsouza/cerberus/internal/solver"
	"github.com/tsouza/cerberus/internal/telemetry"
)

// Canonical X-Cerberus-* response-header names the engine populates on
// every Result / CursorResult.Headers map. Handlers iterate the bag and
// stamp each (k, v) onto w.Header() before WriteHeader fires.
//
//   - HeaderStrategy   — execution-path label. "trace-by-id" for the
//     Tempo /traces/{id} short-circuit, "native" otherwise. Reserved
//     values for future strategies: "mv-substituted" (when the rule
//     fires) and "shadow-fallback" (oracle pivot).
//   - HeaderPlanNodes  — post-optimize plan node count (chplan tree
//     walked depth-first). Useful for debug dashboards + cost-shape
//     telemetry.
//   - HeaderCHMillis   — ClickHouse execute wall-clock in milliseconds.
//     Only stamped on the eager Result (not CursorResult — the cursor
//     keeps the connection open and the wall-clock isn't known until
//     the caller drains).
const (
	HeaderStrategy  = "X-Cerberus-Strategy"
	HeaderPlanNodes = "X-Cerberus-Plan-Nodes"
	HeaderCHMillis  = "X-Cerberus-CH-Millis"

	// HeaderRouteDecision is the ADDITIVE shadow header carrying the
	// sharded-pushdown solver's routing classification. It is stamped only
	// when the Solver is wired AND it classified the plan (PromQL head); it
	// is OMITTED entirely otherwise, so a nil-Solver engine and a non-PromQL
	// head produce a byte-identical response to the pre-solver path.
	//
	// Value grammar: "<strategy>;reason=<reason>". On a non-route the
	// strategy is the route-A label "route-a" and reason is the solver's
	// Reason vocabulary (instant / below-threshold / not-sliceable / ...);
	// on a true route (never under Mode=single) the strategy is the
	// decomposition name (sharded-timeslice) carrying ";k=<K>" before the
	// reason. The header is OBSERVATIONAL — it never changes the X-Cerberus-
	// Strategy value or the response body.
	HeaderRouteDecision = "X-Cerberus-Route-Decision"
)

// routeStrategyA is the shadow-header strategy token for a plan the solver
// classified but did NOT route — execution stays on route A.
const routeStrategyA = "route-a"

// ChsqlEmitter adapts the package-level chsql.Emit function to the
// solver.SQLEmitter interface so the Solver's Executor can lower each
// re-anchored shard plan to SQL without internal/solver importing
// internal/chsql (the import-cycle / dependency-cone rule). It is the thin
// wrapper main.go injects into solver.New: the engine package already
// imports chsql, so the adapter composes here cleanly. Stateless — the zero
// value is ready to use.
type ChsqlEmitter struct{}

// Emit lowers a re-anchored shard plan to parameterised ClickHouse SQL,
// delegating verbatim to chsql.Emit so a shard's SQL is byte-identical to
// what route A would emit for the same (sub-grid) plan.
func (ChsqlEmitter) Emit(ctx context.Context, plan chplan.Node) (string, []any, int, error) {
	return chsql.EmitCounted(ctx, plan)
}

// spansTabler is implemented by a Lang whose plans scan a spans table (the
// Tempo head). The engine threads that table name onto the emit context so
// chsql.Emit's RequireSpansScansBounded chokepoint runs over the whole plan.
type spansTabler interface{ SpansTable() string }

// schemaStrategier is implemented by a Lang whose plans render under the
// chsql.SchemaStrategies the boot requirements check resolved for the
// tables its signal reads: the Prom head's lang (the metrics timestamp
// precision), *logql.Lang and the TraceQL head's langs (the attribute-map
// storage). Each head loads its signal's strategies once per request, so a
// Lang reports the value the request ctx it is asked with renders under.
type schemaStrategier interface {
	EmitSchemaStrategies(ctx context.Context) chsql.SchemaStrategies
}

// withSchemaStrategies threads lang's SchemaStrategies onto ctx for a Lang
// that implements schemaStrategier, and returns ctx unchanged for one that
// does not, which then renders under the zero value. It runs at the top of
// every entry point that lowers a plan to SQL — QueryPlan, QueryPlanCursor
// and DryRunSQL — rather than at each emit, because the request ctx is what
// every emit derives from: route A's (emitForHead), the guards', and every
// route-B dispatch's (routeBExecCtx), whose solver-routed shards emit
// through ChsqlEmitter, which never sees a Lang. Stamping the request ctx
// is what makes a shard render under exactly the strategies route A would
// have for the same (re-anchored) plan. QueryPlanCursor's drain-retry
// closures stamp the value read here again (chsql.SchemaStrategiesFromContext
// on the returned ctx): their ctx is the drain's, not the request's, and the
// retry renders under the same strategies as the attempt it replaces.
func withSchemaStrategies(ctx context.Context, lang Lang) context.Context {
	if s, ok := lang.(schemaStrategier); ok {
		return chsql.WithSchemaStrategies(ctx, s.EmitSchemaStrategies(ctx))
	}
	return ctx
}

// rangeSeriesOrderer is implemented by a Lang whose route-A SQL wants its
// rows sorted before a streaming, per-series pivot downstream reads them
// (the Prom head's matrixFromCursor — see prom.lang.RangeSeriesOrder's doc
// comment for the full argument, including why this has to be an emit-time,
// route-A-only hook rather than part of the shared plan Lang.ProjectSamples
// builds: the solver's slice-invariance registry and chplan.ReanchorRange
// both have to keep seeing the plan's ORIGINAL shape). Applied only inside
// emitForHead — route A's own emit call — so a solver-routed shard's SQL
// (emitted straight from ChsqlEmitter, which never calls emitForHead) never
// sees it.
type rangeSeriesOrderer interface {
	RangeSeriesOrder(plan chplan.Node) chplan.Node
}

// emitForHead lowers plan to SQL, threading the spans-table scope onto the
// emit context for a head that exposes it, and applying a route-A-only
// row-ordering rewrite for a head that wants one (see rangeSeriesOrderer).
// Heads without a spans table (PromQL) emit unchanged — RequireSpansScansBounded
// is a table-scoped no-op for them — and a Lang that doesn't implement
// rangeSeriesOrderer emits plan exactly as it was optimized (pre-#1442
// behaviour, unchanged).
//
// deltaPrefixLookback is always threaded (unlike the two duck-typed hooks
// above, it is not head-specific — every caller passes its Engine's own
// DeltaPrefixLookback field directly). It is a table-scoped no-op for LogQL /
// TraceQL exactly the way spansTable is for PromQL: those heads never lower a
// chplan.RangeWindow with a TemporalityColumn, so chsql's DELTA-temporality
// prefix-reconstruction emitters this bounds are simply never reached for
// them.
//
// bounds is the resolved CERBERUS_CH_*_MAX_ROWS override (issue #2667,
// resource_bound_env.go) — every caller passes its Engine's own
// RangeBucketFanoutMaxRows / RangeLWRFanoutMaxRows / RateWindowFanoutMaxRows
// fields directly, exactly as for deltaPrefixLookback above. See
// applyResourceBoundOverrides for why a zero field threads nothing.
//
// rangeBucketGridNativeMaxRows / rangeBucketGridNativeMaxDensityUnits are
// threaded the same unconditional way, for the same reason: they are a
// no-op for LogQL / TraceQL (chplan.RangeBucketGridNative only ever comes
// from PromQL's classic-histogram_quantile lowering), and every caller
// passes its Engine's own field directly, so an Engine that never wires
// them (e.g. Engine{} in a test, or LogQL's / TraceQL's own engines, which
// cmd/cerberus never sets these two fields on) resolves to the Go zero
// value 0 — which rangeBucketGridNativeMaxRowsFromCtx /
// …MaxDensityUnitsFromCtx (internal/chsql/range_bucket_grid_native_bound.go)
// treat as "no override", falling back to chsql's own real-evidence-
// calibrated default exactly as if this had never been threaded at all.
func emitForHead(
	ctx context.Context, lang Lang, plan chplan.Node,
	deltaPrefixLookback time.Duration, deltaPrefixReadEnabled bool,
	bounds ResourceBoundOverrides,
	rangeBucketGridNativeMaxRows, rangeBucketGridNativeMaxDensityUnits int64,
) (sql string, args []any, physicalScans int, err error) {
	if st, ok := lang.(spansTabler); ok {
		ctx = chsql.WithSpansTable(ctx, st.SpansTable())
	}
	if ro, ok := lang.(rangeSeriesOrderer); ok {
		plan = ro.RangeSeriesOrder(plan)
	}
	ctx = chsql.WithDeltaPrefixLookback(ctx, deltaPrefixLookback)
	// Threaded alongside DeltaPrefixLookback for the identical reason (see
	// Engine.DeltaPrefixReadEnabled's doc): every caller passes its
	// Engine's own field directly, so an Engine built without it wired
	// (e.g. Engine{} in a test) resolves to false — the fail-closed
	// default that keeps the DeltaPrefixLookback-only path.
	ctx = chsql.WithDeltaPrefixReadEnabled(ctx, deltaPrefixReadEnabled)
	ctx = applyResourceBoundOverrides(ctx, bounds)
	ctx = chsql.WithRangeBucketGridNativeMaxRows(ctx, rangeBucketGridNativeMaxRows)
	ctx = chsql.WithRangeBucketGridNativeMaxDensityUnits(ctx, rangeBucketGridNativeMaxDensityUnits)
	return chsql.EmitCounted(ctx, plan)
}

// applyResourceBoundOverrides threads onto ctx only the CERBERUS_CH_*
// overrides bounds actually carries (issue #2667, plus issue #2733's
// MaxEmittedSQLBytes) — a zero field means the operator never set that one
// (see ResourceBoundOverrides' own doc: neither a fanout row bound nor a
// statement-size bound of zero is a legitimate override), so it is left
// unthreaded and chsql's own *FromCtx readers fall back to that bound's
// compiled-in, calibrated default exactly as if this function were never
// called. Shared by emitForHead (route A) and routeBExecCtx (route B) so
// both dispatch the identical resolved bound for the same Engine.
//
// The fold-cost ceiling is the one exception: it is ALWAYS threaded, as the
// RESOLVED value — the operator's override when set, else the ceiling
// chsql.RangeBucketFanoutFoldCostUnitsForMemory derives from
// bounds.CHQueryMaxMemory. Its default is a function of the deployment's
// memory cap, which chsql cannot see (it may not import internal/config
// and reads no Client), so leaving it unthreaded would not select "the
// default" — it would select the 1 GiB calibration regardless of the cap
// the query actually runs under.
func applyResourceBoundOverrides(ctx context.Context, bounds ResourceBoundOverrides) context.Context {
	if bounds.RangeBucketFanoutMaxRows > 0 {
		ctx = chsql.WithRangeBucketFanoutMaxRows(ctx, bounds.RangeBucketFanoutMaxRows)
	}
	if bounds.RangeLWRFanoutMaxRows > 0 {
		ctx = chsql.WithRangeLWRFanoutMaxRows(ctx, bounds.RangeLWRFanoutMaxRows)
	}
	if bounds.RateWindowFanoutMaxRows > 0 {
		ctx = chsql.WithRateWindowFanoutMaxRows(ctx, bounds.RateWindowFanoutMaxRows)
	}
	if bounds.MaxEmittedSQLBytes > 0 {
		ctx = chsql.WithMaxEmittedSQLBytes(ctx, bounds.MaxEmittedSQLBytes)
	}
	ctx = chsql.WithRangeBucketFanoutFoldCostMaxUnits(ctx, chsql.ResolveRangeBucketFanoutFoldCostMaxUnits(
		bounds.RangeBucketFanoutFoldCostMaxUnits, bounds.CHQueryMaxMemory,
	))
	return ctx
}

// apportionFanoutBounds returns bounds with each of the four fan-out
// ceilings — RangeBucketFanoutMaxRows, RangeLWRFanoutMaxRows,
// RateWindowFanoutMaxRows and RangeBucketFanoutFoldCostMaxUnits — resolved
// to its whole-query value (override or default, chsql's Resolve… family)
// and divided by divisor, the factor the statement's memory is smaller than
// the configured cap: D for a route-A statement
// (Engine.statementMemoryDivisor), kEff x D for a route-B shard
// (Engine.shardMemoryDivisor). One seam for both routes, so the rule "guard
// = whole-query ceiling / the statement's memory divisor" cannot be applied
// on one route and not the other. MaxEmittedSQLBytes
// and CHQueryMaxMemory pass through: a statement-size bound is not a
// memory bound, and the cap is the input the fold-cost default was resolved
// from, not a ceiling. Every result is > 0, so applyResourceBoundOverrides
// threads all four; resolving BEFORE dividing is what keeps a zero
// ("unset") field from dividing to a zero chsql reads back as "unset" — the
// same contract apportionRangeBucketGridNativeBounds carries.
func apportionFanoutBounds(bounds ResourceBoundOverrides, divisor int64) ResourceBoundOverrides {
	bounds.RangeBucketFanoutMaxRows = apportionBound(chsql.ResolveRangeBucketFanoutMaxRows(bounds.RangeBucketFanoutMaxRows), divisor)
	bounds.RangeLWRFanoutMaxRows = apportionBound(chsql.ResolveRangeLWRFanoutMaxRows(bounds.RangeLWRFanoutMaxRows), divisor)
	bounds.RateWindowFanoutMaxRows = apportionBound(chsql.ResolveRateWindowFanoutMaxRows(bounds.RateWindowFanoutMaxRows), divisor)
	bounds.RangeBucketFanoutFoldCostMaxUnits = apportionBound(
		chsql.ResolveRangeBucketFanoutFoldCostMaxUnits(bounds.RangeBucketFanoutFoldCostMaxUnits, bounds.CHQueryMaxMemory), divisor,
	)
	return bounds
}

// resourceBoundOverrides packages e's own RangeBucketFanoutMaxRows /
// RangeLWRFanoutMaxRows / RateWindowFanoutMaxRows fields into the
// ResourceBoundOverrides apportionFanoutBounds resolves for both routes
// (routeAResourceBounds, routeBExecCtx) — the single conversion point, so
// an Engine that never wired these fields (Engine{} in a test, or the Tempo
// head) resolves every ceiling to chsql's own calibrated default.
// CHQueryMaxMemory rides along from the Client's configured cap
// (configuredMemoryCap) so the fold-cost ceiling's cap-derived default
// tracks the deployment; an Engine with no Client passes 0, the "no cap"
// input that resolves to the 1 GiB calibration.
func (e *Engine) resourceBoundOverrides() ResourceBoundOverrides {
	return ResourceBoundOverrides{
		RangeBucketFanoutMaxRows:          e.RangeBucketFanoutMaxRows,
		RangeLWRFanoutMaxRows:             e.RangeLWRFanoutMaxRows,
		RateWindowFanoutMaxRows:           e.RateWindowFanoutMaxRows,
		MaxEmittedSQLBytes:                e.MaxEmittedSQLBytes,
		RangeBucketFanoutFoldCostMaxUnits: e.RangeBucketFanoutFoldCostMaxUnits,
		CHQueryMaxMemory:                  e.configuredMemoryCap(),
	}
}

// routeDecisionValue composes the shadow-header value from a solver Decision.
// The grammar is an ordered, semicolon-delimited list so a future composite
// strategy (e.g. "sharded-timeslice;k=4;reason=routed") never loses a signal.
// routed=false yields "route-a;reason=<reason>"; routed=true yields
// "<strategy>;k=<K>;reason=<reason>".
func routeDecisionValue(d *solver.Decision, routed bool) string {
	if d == nil {
		return ""
	}
	if !routed {
		return routeStrategyA + ";reason=" + d.Reason
	}
	strategy := d.Strategy
	if strategy == "" {
		strategy = solver.StrategyShardedTimeslice
	}
	return strategy + ";k=" + strconv.Itoa(d.K) + ";reason=" + d.Reason
}

// strategyFor picks the canonical Strategy label from meta. Centralised
// so Result and CursorResult agree on the value and so future strategies
// (mv-substituted, shadow-fallback) have one place to land.
func strategyFor(meta Meta) string {
	if meta.IsTraceByID {
		return "trace-by-id"
	}
	return "native"
}

// QuerySettingsProbe records the plan-dependent settings and enabled rules for a
// query without executing it. Settings excludes client- and request-level knobs.
type QuerySettingsProbe struct {
	Settings    map[string]any
	EnabledOpts []string
}

// ProbeQuerySettings uses the same rule composition as query execution —
// routeAQuerySettings, the function execContext itself calls — so a stamp
// the route-A seam carries is by construction what the probe (and the spec
// goldens' -- settings -- sections) report. Callers supply the optimized
// plan, the query language it was lowered from (Lang.Name), resolved rules,
// statement memory cap, and the SchemaStrategies the
// plan's signal renders under (the zero value: the tables cerberus
// provisions); a fixed rules.Now makes result-cache eligibility reproducible
// in diagnostics and tests.
func ProbeQuerySettings(plan chplan.Node, language string, rules SettingsRules, memCap int64, strategies chsql.SchemaStrategies) QuerySettingsProbe {
	ctx := routeAQuerySettings(chsql.WithSchemaStrategies(context.Background(), strategies), plan, language, memCap, rules)
	return QuerySettingsProbe{
		Settings:    chclient.QuerySettingsFromContext(ctx),
		EnabledOpts: rules.enabledOpts(),
	}
}

// routeAQuerySettings stamps every per-query ClickHouse setting a route-A
// statement carries: the ts-grid gate, read off the plan itself (route B
// reads it off the decision's shard plans instead — see routeBExecCtx), and
// the shared list applySharedQuerySettings composes. It is the ONE route-A
// composition, called by execContext (the dispatch) and ProbeQuerySettings
// (the diagnostics / spec-golden read-out), so a stamp added to one cannot
// silently drop out of the other.
func routeAQuerySettings(ctx context.Context, plan chplan.Node, language string, memCap int64, rules SettingsRules) context.Context {
	f := inspectPlanShape(plan, rules.Traces.TraceIDColumn)
	f.planLanguage = language
	if f.tsGridNative {
		ctx = chclient.WithTSGridSetting(ctx)
	}
	return applySharedQuerySettings(ctx, f, memCap, rules)
}

// execContext wraps the execute-stage ctx with every per-plan ClickHouse
// setting the emitted plan requires, then fixes the dispatch's query_id and
// feeds the corpus observer. The settings (routeAQuerySettings) come in two
// layers:
//
//   - the ts-grid gate: when the optimized plan contains a node from the
//     experimental timeSeries*ToGrid family (planHasTSGridNative), the ctx is
//     marked with chclient.WithTSGridSetting so the chclient query path adds
//     `allow_experimental_time_series_aggregate_functions=1` to THAT query's
//     settings and never to an unrelated one (a plain unknown setting can
//     itself error on a ClickHouse < 25.6);
//   - applySharedQuerySettings: the always-on bounds (spill, compare(),
//     native-histogram analyzer fix, sorted slab), the feature-gated bounds
//     (join spill, exp-histogram two-level) and the flag-gated
//     SettingsRules from e.settings() — each of those driven by the
//     boot-resolved chopt EnabledSet, so on a capable server under the
//     default `auto` posture most of them are ON; `CERBERUS_CH_OPTIMIZATIONS=off`
//     turns each off. The always-on bounds fire whenever their plan shape
//     matches regardless of posture.
//
// Every rule writes through chclient.WithQuerySetting, so a plan that
// triggers more than one rule carries all of them on the one per-request
// settings map. Applied identically on the eager (QueryPlan) and streaming
// (QueryPlanCursor) execute sites so both are gated the same way.
//
// The data-shard fan-out multiplier (chclient.WithDataShardFanoutMultiplier,
// cerberus issue #3128) is NOT stamped here: it is the physical-table scan
// count of the EMITTED statement (chsql.EmitCounted), which only exists
// once emitForHead has rendered the SQL, so every dispatch site stamps it
// onto the ctx this function returns, right after the emit.
func (e *Engine) execContext(ctx context.Context, plan chplan.Node, language string, decision *solver.Decision) (context.Context, string) {
	// Every per-query setting a route-A statement carries, sized from this
	// statement's own memory cap. The plan-shape-gated part is shared
	// verbatim with route B's seam (routeBExecCtx) so the two can never
	// drift — see applySharedQuerySettings' own doc.
	ctx = routeAQuerySettings(ctx, plan, language, e.queryMemoryCap(), e.settings())
	// Issue #2789: tag this route-A dispatch for actuals capture — see
	// applyActualsCapture's own doc. No-op (ctx unchanged) whenever Actuals
	// is nil or decision carries no ShapeID (either because Actuals was nil
	// back when classify() ran, or classify() never ran at all — the
	// non-classified heads).
	ctx = applyActualsCapture(ctx, e.Actuals, decision)
	// Fix the per-dispatch ClickHouse query_id ONCE here, on the ctx that
	// flows into the chclient dispatch, so the corpus reconciler records the
	// exact same id the chclient query path later stamps via WithQueryID. The
	// id is non-deterministic (a process-global counter keeps it unique per
	// dispatch, avoiding ClickHouse code 216), so it MUST be generated once and
	// shared rather than recomputed by each consumer.
	queryID, ctx := chclient.EnsureQueryID(ctx)
	e.observeQuery(queryID, plan, language, decision)
	// Return the queryID so the caller can later stamp a cerberus-side terminal
	// outcome (e.g. the sample-budget 422 surfacing through this dispatch) onto
	// the same corpus record via observeOutcomeForErr.
	return ctx, queryID
}

// applySharedQuerySettings layers every plan-shape-gated per-query ClickHouse
// setting that BOTH dispatch routes must carry onto ctx. It is the ONE list
// the route-A seam (Engine.execContext) and the route-B seam (routeBExecCtx)
// read, so a bound or rule added here reaches both routes by construction —
// before this existed the two seams kept parallel hand-maintained lists and
// route B silently missed SettingsRules.apply entirely (cerberus issue #3184):
// a routed query carried no workload, no log_comment shape id, no result
// cache, no aggregation-in-order, while observeRoutedQuery went on recording
// enabledOpts() for its corpus row — so calibration compared an optimized
// route A against an un-optimized route B and attributed the difference to a
// posture that never rode the shards.
//
// memCap is the memory cap the STATEMENT will actually run under, which is the
// only thing that legitimately differs between the two callers: route A passes
// the whole-query cap, route B passes that cap apportioned to a single shard
// (apportionShardMemoryCap). Every threshold below is sized from it, so each
// route gets thresholds scaled to its own real allowance.
//
// Every rule reachable from here is RESULT-EQUIVALENT — each one changes only
// how ClickHouse executes the statement, never which rows it returns (see the
// individual settings' own docs) — which is what makes applying the identical
// list on both routes safe rather than a behaviour change per route.
//
// f is the plan's shape, inspected ONCE by the caller (inspectPlanShape) and
// read by every rule below as a lookup: the seam used to run a full-tree walk
// per predicate, and the walk cost was the per-request allocation regression
// commit 27c3476d9 (PR #3559) first measured.
//
// This function computes no bound of its own — it is composition — and the
// perf-sentinel-obligation gate (.github/scripts/perf-sentinel-obligation.mjs)
// reads it as such: a composition that names a memory bound joins the gate's
// surface (so deleting a call here owes a sentinel), while the neutral rules
// it also names do not follow it in. See the gate's own header for the
// closure rule.
//
// The timeSeries*ToGrid setting is deliberately NOT here: route A reads it off
// the plan (routeAQuerySettings, f.tsGridNative) while route B reads it off
// the decision's shard plans (decisionHasTSGridNative), so the two seams
// genuinely need different predicates for it and each stamps it itself.
func applySharedQuerySettings(ctx context.Context, f planShapeFacts, memCap int64, rules SettingsRules) context.Context {
	// The spill thresholds, result-equivalent: let any GROUP BY / sort, a
	// join-bearing plan's hash build once join_spill resolved in (server >=
	// 26.4), and any DISTINCT once distinct_spill resolved in (server >= 26.9)
	// spill to disk rather than blow the per-query memory cap
	// (MEMORY_LIMIT_EXCEEDED / 241). The engine-bypassing statements stamp the
	// same list through Engine.WithSpillThresholds.
	ctx = applySpillThresholds(ctx, f, memCap, rules)
	// Compare()-only: cap read parallelism so the concurrent S3 read buffers
	// for the wide attribute Map columns can't blow the budget even after the
	// aggregation spills.
	ctx = applyCompareMemoryBound(ctx, f, memCap)
	// Native-histogram-only, while some reachable node runs a build on which
	// these plans do not run faster under the analyzer
	// (chopt.NativeHistogramAnalyzerFaster: every build from 26.8, and below
	// 26.8 the builds chopt lists per line) and none runs 26.9 or newer (where
	// the analyzer is mandatory): disable ClickHouse's newer query analyzer,
	// whose cost on the merge/window-fold machinery's deeply nested
	// lambda/arrayMap expressions is superlinear on those builds relative to
	// the older analyzer (cerberus issue #2355). rules.applyFacts below reads the same fact so its
	// analyzer-gated rules never co-stamp enable_analyzer=1 over this fix's 0 —
	// see that method's own doc.
	ctx = applyNativeHistogramAnalyzerFix(ctx, f, rules)
	// Sorted-slab-eligible shapes only: cap max_block_size at 1 so the
	// per-anchor arrayFilter/arrayMap intermediates the emitter builds per
	// series row are freed row-by-row instead of retained across an entire
	// vectorized block (cerberus issue #3046).
	ctx = applySortedSlabOverTimeMemoryBound(ctx, f)
	// Vector-vector joins only, on ClickHouse 25.2+ where both settings
	// exist: switch off the analyzer's AND-chain and common-expression
	// rewrites, which re-hash a whole operand subquery for every comparison
	// and disjunct of the join's ON clause and the WHERE above it, and add
	// nothing on these plans (#4925).
	ctx = applyVectorJoinAnalyzerRewritesOff(ctx, f, rules.VectorJoinAnalyzerRewritesOff)
	// Windowed exponential-histogram plans only, and only when the
	// exp_histogram_two_level feature resolved in: force ClickHouse's
	// aggregator to its two-level table so the array stages above the
	// per-series groupArray see 256 small blocks instead of one whole-state
	// block (cerberus issue #3247).
	ctx = applyExpHistogramTwoLevelBound(ctx, f, rules.ExpHistogramTwoLevel)
	// Classic-bucket stale-marker layout plans only, and only when the
	// classic_bucket_layout_two_level feature resolved in: the same two-level
	// stamp, so the stages fanning the layout's rows out read its aggregate in
	// buckets across every stream rather than in one block on one thread.
	ctx = applyClassicBucketLayoutTwoLevelBound(ctx, f, rules.ClassicBucketLayoutTwoLevel, rules.ExpHistogramTwoLevel)
	// Per-series sample-window plans only (no other sample reduction beside
	// the window), on ClickHouse 26.8+ where the setting exists: keep the
	// window's samples out of the adaptive aggregator's backlogs (cerberus
	// issues #3986 and #4934). A LogQL window keeps the aggregator and loses
	// only its byte limit (#5062).
	ctx = applyHistogramAdaptiveAggregatorOff(ctx, f, rules.HistogramAdaptiveAggregatorOff)
	// Plans that call a native kernel only: the rows and the fuel one call
	// of the kernel gets, which keep it inside its sandbox.
	ctx = applyNativeKernelBounds(ctx, f)
	// The flag-gated rules (workload, log_comment shape id, result cache,
	// aggregation-in-order, condition cache, lazy materialisation, trace-id
	// bitmap filter), driven by the boot-resolved chopt EnabledSet: most
	// auto-select on a server that carries the feature, and
	// `CERBERUS_CH_OPTIMIZATIONS=off` (or a listing without the feature)
	// turns each off.
	return rules.applyFacts(ctx, f)
}

// observeQuery feeds the corpus reconciler (when registered) the dispatch-seam
// tuple for plan: the per-dispatch CH query_id (fixed once in execContext via
// chclient.EnsureQueryID, the SAME id the chclient query path stamps via
// WithQueryID), the literal-free plan shape-id, the resolved enabled-opts, the
// query language, and the routing classifier read-out (decision). It is a no-op
// when no observer is registered (the default) or when there is no valid trace
// id to join on, so the hot path is byte-unchanged unless the corpus is
// enabled.
//
// decision is the route A/B classifier's output for this dispatch (always
// non-nil on the classified head, nil otherwise — see classify). Its RAW
// cost-grid scalars are passed through verbatim so the corpus can join each
// routing DECISION to its OBSERVED cost and replay the classifier offline. A
// nil decision means no classification ran (Solver off / unclassified head):
// routePresent is then false and the routing columns stay zero.
func (e *Engine) observeQuery(queryID string, plan chplan.Node, language string, decision *solver.Decision) {
	if e.QueryObserver == nil || queryID == "" {
		return
	}
	present, route, nAnchors, fanout, cumD, outerRange, step, kShards, reason := routeFeatures(language, decision)
	e.QueryObserver.ObserveQuery(
		queryID, planShapeID(plan), e.settings().enabledOpts(), language,
		present, route, nAnchors, fanout, cumD, outerRange, step, kShards, reason,
	)
}

// observeRoutedQuery is observeQuery's route-B counterpart: it records the
// routed dispatch as ONE corpus observation carrying the K per-shard query_ids
// the Executor minted, so a routed query lands in the corpus with its real
// route ("B"), k_shards and decision reason. Without it the corpus can only
// ever see route A — every routed path returns before reaching the route-A
// dispatch seam — and an empty route-B population reads as "route B never
// fires" when it really means "route B is unobservable".
//
// ONE observation per routed QUERY, not per shard: the corpus row is the unit
// of A/B comparison and carries no request identifier to group shards by after
// the fact, so a per-shard row would compare a fraction of route B against a
// whole route-A query. The observer folds the K query_log rows into that one
// row, and needs the Executor's EFFECTIVE concurrency to do it — the wall-clock
// and memory columns depend on how many of the K shards actually overlapped.
//
// The shape-id is the WHOLE plan's — the same plan route A would have run — so
// an A row and a B row for the same query shape share a shape_id and join
// directly in the calibration analysis.
//
// Like observeQuery it is a no-op without a registered observer and cannot fail
// the query: the seam returns nothing, is non-blocking, and drops under burst.
// A shard whose id is empty (the request carries no trace) has no join key and
// is left out; with none left there is nothing to record.
func (e *Engine) observeRoutedQuery(info *solver.ExecInfo, plan chplan.Node, language string, decision *solver.Decision) {
	if e.QueryObserver == nil || info == nil {
		return
	}
	ids := make([]string, 0, len(info.ShardQueryIDs))
	for _, id := range info.ShardQueryIDs {
		if id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return
	}
	present, route, nAnchors, fanout, cumD, outerRange, step, kShards, reason := routeFeatures(language, decision)
	e.QueryObserver.ObserveRoutedQuery(
		ids, info.Parallelism, planShapeID(plan), e.settings().enabledOpts(), language,
		present, route, nAnchors, fanout, cumD, outerRange, step, kShards, reason,
	)
}

// outcomeTokenForErr classifies a dispatch error into the corpus exit-status
// token for the CERBERUS-side terminal outcome it represents, or "" when the
// error is not a resource rejection the corpus records in-process (CH-side
// timeout is derived from query_log by the reconciler instead). It is the
// single error→outcome mapping shared by the eager and cursor paths and by the
// breaker-vs-drain split, so the classification lives in one place.
//
//   - sample-budget exceedance (chclient.ErrTooManySamples) → "sample_budget":
//     the CH query finished cleanly but cerberus rejected the drain. Stamped
//     onto the dispatched record (cost retained, exit overridden).
//   - drain byte-budget exceedance (chclient.ErrDrainBytesExceeded) →
//     "byte_budget": the byte-axis sibling of the above, with exactly the same
//     shape — the CH query finished cleanly and cerberus rejected the drain
//     afterwards, so the query_log join shows ok with real cost. Without this
//     arm the corpus records the rejected query as a SUCCESSFUL one, which is
//     the observability hole the sample-budget arm exists to close.
//   - circuit-breaker open (chclient.ErrCircuitOpen) → "breaker": no CH query
//     ran. Recorded as a decision-only rejection (no cost).
//   - memory-cap rejection (chclient.ErrMemoryLimitExceeded, CH code 241) →
//     "oom": cerberus's per-query max_memory_usage cap aborted the query ON
//     ClickHouse. A query_log row MAY land, but the corpus records the row
//     terminally at the engine site (zero cost) so it does not depend on the
//     join — without this the memory-cap rejection is invisible to the corpus,
//     which is the observability gap this seam closes.
func outcomeTokenForErr(err error) string {
	switch {
	case errors.Is(err, chclient.ErrTooManySamples):
		return optcorpusExitSampleBudget
	case errors.Is(err, chclient.ErrDrainBytesExceeded):
		return optcorpusExitByteBudget
	case errors.Is(err, chclient.ErrCircuitOpen):
		return optcorpusExitBreaker
	case errors.Is(err, chclient.ErrMemoryLimitExceeded):
		return optcorpusExitOOM
	default:
		return ""
	}
}

// Exit-status tokens the engine stamps through the QueryObserver seam. They
// duplicate optcorpus's ExitToken* constants by value (not by import) on
// purpose: the engine declares the QueryObserver interface in primitive terms
// so it never imports optcorpus (the nil-interface decoupling the rest of the
// seam relies on). The corpus parses these back; a drift between the two sets
// would simply be ignored by the corpus parser rather than mislabel a row.
const (
	optcorpusExitSampleBudget = "sample_budget"
	optcorpusExitByteBudget   = "byte_budget"
	optcorpusExitBreaker      = "breaker"
	optcorpusExitRejected     = "rejected"
	optcorpusExitOOM          = "oom"
)

// observeOutcomeForErr maps a dispatch error to its cerberus-side outcome and
// records it on the corpus. A dispatched query whose drain hit the sample
// budget (queryID known) is stamped via ObserveOutcome so the reconciler keeps
// the joined CH cost but overrides exit_status. A breaker rejection (no CH
// query ran) is recorded as a decision-only rejection carrying the routing
// read-out. A memory-cap rejection (CH code 241) is recorded as a DISPATCHED
// rejection: it carries the dispatch query_id (so the reconciler forgets it and
// the query_log join cannot double-write the same abort) plus the routing
// read-out, with zero cost. Any other error is left to the query_log-derived
// path. No-op when no observer is registered (the default hot path is
// byte-unchanged).
func (e *Engine) observeOutcomeForErr(queryID, language string, plan chplan.Node, decision *solver.Decision, err error) {
	if err == nil {
		return
	}
	if e.QueryObserver == nil {
		return
	}
	switch token := outcomeTokenForErr(err); token {
	case optcorpusExitSampleBudget, optcorpusExitByteBudget:
		if queryID != "" {
			e.QueryObserver.ObserveOutcome(queryID, token)
		}
	case optcorpusExitBreaker:
		e.observeRejection(language, plan, decision, optcorpusExitBreaker)
	case optcorpusExitOOM:
		e.observeDispatchedRejection(queryID, language, plan, decision, optcorpusExitOOM)
	}
}

// Synchronous exit classes logQueryFailure names that outcomeTokenForErr
// cannot: a caller-visible timeout / cancellation, or the honest floor for a
// ClickHouse exception (or any other dispatch error) that matches none of
// outcomeTokenForErr's cerberus-side outcomes. "error" mirrors
// optcorpus.ExitError's own reading — state that the query failed without
// inventing a cause — and "timeout" / "canceled" mirror the wire-shape names
// internal/api/prom's own queryTimeoutAPIError / queryCanceledAPIError use for
// the same two error classes, so an operator correlating the log line against
// the HTTP response sees matching vocabulary. Deliberately NOT combined with
// the optcorpusExit* consts above: those name the corpus's ExitStatus wire
// contract (a Row field with its own DDL), while these two name only this log
// line's own attribute, so a future ExitStatus rename cannot silently rename
// what operators grep for in kubectl logs.
const (
	logExitTimeout  = "timeout"
	logExitCanceled = "canceled"
	logExitError    = "error"
)

// queryFailureClass classifies a dispatch error into the small, stable label
// logQueryFailure attaches to a non-ok-exit log line. It starts from
// outcomeTokenForErr — the exact same predicates the corpus already uses to
// classify a cerberus-side outcome (sample_budget / byte_budget / breaker /
// oom) — so the class a query is logged under can never name a different
// cause than the corpus row the SAME error produces. It then widens the
// vocabulary with the classes only a synchronous caller can see: a wall-clock
// timeout (ClickHouse's own TIMEOUT_EXCEEDED or the handler's context
// deadline), a caller-initiated cancellation, and the honest "error" floor
// for a ClickHouse exception that matches none of the above — never
// invented, exactly the same discipline optcorpus.ExitError documents for
// the query_log-derived path.
func queryFailureClass(err error) string {
	if token := outcomeTokenForErr(err); token != "" {
		return token
	}
	switch {
	case errors.Is(err, chclient.ErrQueryTimeout), errors.Is(err, context.DeadlineExceeded):
		return logExitTimeout
	case errors.Is(err, context.Canceled):
		return logExitCanceled
	default:
		return logExitError
	}
}

// logQueryFailureMsg is the fixed message every non-ok-exit log line carries,
// so `kubectl logs | grep` (or an aggregator query) can find every one of
// them with one literal string regardless of exit class.
const logQueryFailureMsg = "cerberus query failed"

// logQueryFailure emits the WARN-level structured log line for a query that
// did NOT complete cleanly: a timeout, a memory-limit / OOM abort, a
// ClickHouse exception, a caller cancellation, or any other non-ok exit. It
// is the fix for a production gap where two live replicas logged eleven
// INFO-level startup lines across an investigation window that included
// dozens of failing queries — none of them visible via kubectl logs, because
// the only record of a failure lived in the OPTIONAL, interval-driven
// ClickHouse-side corpus (internal/optcorpus, off unless
// CERBERUS_CH_OPT_CORPUS_ENABLED is set) rather than in the log stream every
// deployment already collects.
//
// It hangs off the exact classification the corpus already computes for the
// cerberus-side outcomes (queryFailureClass wraps outcomeTokenForErr) so the
// two can never name a different cause for the same failure, and it fires
// unconditionally — independent of whether the corpus reconciler is even
// registered — so the gap it closes does not silently reopen on a deployment
// that never turned the corpus on.
//
// plan is nil at the one call site with no plan in scope (the handler-side
// cursor-drain seam, see Engine.ObserveDrainOutcome): shapeID is then ""
// rather than fabricated. decision is nil whenever no routing classification
// ran (Solver off, or a non-PromQL head); routeFeatures already reports that
// case as an empty decision_reason rather than guessing.
//
// Deliberately WARN, never ERROR: most non-ok exits here are not cerberus
// defects (a caller cancelling, a query that ran into its own configured
// budget) and docs/observability.md reserves ERROR for handler-level
// failures that are themselves "worth a page." A genuine cerberus defect
// still reaches ERROR via its own existing site (e.g. the recovered-panic
// log in telemetry.QueryMiddleware); this line's job is visibility, not
// alerting.
func (e *Engine) logQueryFailure(language string, plan chplan.Node, decision *solver.Decision, duration time.Duration, queryID string, err error) {
	// A native kernel's failure does not fail the query: its generated SQL
	// answers it (withoutNativeKernels, which logs the failure).
	if err == nil || nativeKernelFailed(err, plan) {
		return
	}
	shapeID := ""
	if plan != nil {
		shapeID = planShapeID(plan)
	}
	_, _, _, _, _, _, _, _, reason := routeFeatures(language, decision)
	slog.Default().Warn(
		logQueryFailureMsg,
		"cerberus_ql", language,
		"shape_id", shapeID,
		"decision_reason", reason,
		"exit_class", queryFailureClass(err),
		"duration_ms", duration.Milliseconds(),
		"query_id", queryID,
		"err", err,
	)
}

// observeRejection records a decision-only corpus row for a request rejected
// before any CH dispatch (the breaker; the handler-side cap rejections call the
// observer directly via the engine's exported seam). It carries the routing
// read-out known at classify time and zero cost.
func (e *Engine) observeRejection(language string, plan chplan.Node, decision *solver.Decision, token string) {
	if e.QueryObserver == nil {
		return
	}
	present, route, nAnchors, fanout, cumD, outerRange, step, kShards, reason := routeFeatures(language, decision)
	e.QueryObserver.ObserveRejection(
		planShapeID(plan), e.settings().enabledOpts(), language, token,
		present, route, nAnchors, fanout, cumD, outerRange, step, kShards, reason,
	)
}

// observeDispatchedRejection records a terminal corpus row for a query that DID
// dispatch a CH query but was aborted by a resource cap the engine recognises at
// the error site — the per-query memory cap (CH code 241, token "oom"). Unlike
// observeRejection (pre-dispatch, no query_id), it passes the dispatch query_id
// so the reconciler drops it from the join index and the query_log reconcile
// cannot ALSO emit a row for the same abort. The cost columns stay zero (the
// rows/bytes/memory CH actually paid before aborting are unknowable here — kept
// unset honestly), and the routing read-out is carried as on the dispatch.
func (e *Engine) observeDispatchedRejection(queryID, language string, plan chplan.Node, decision *solver.Decision, token string) {
	if e.QueryObserver == nil {
		return
	}
	present, route, nAnchors, fanout, cumD, outerRange, step, kShards, reason := routeFeatures(language, decision)
	e.QueryObserver.ObserveDispatchedRejection(
		queryID, planShapeID(plan), e.settings().enabledOpts(), language, token,
		present, route, nAnchors, fanout, cumD, outerRange, step, kShards, reason,
	)
}

// routeSecond is the divisor that converts a time.Duration's nanoseconds to
// the whole seconds the corpus stores its grid columns in.
const routeSecond = int64(time.Second)

// corpusRouteA / corpusRouteB are the two values of the corpus row's `route`
// column: A is the single-query dispatch, B the sharded fan-out. The mining
// rules and the pinned corpus invariants key on these exact tokens.
const (
	corpusRouteA = "A"
	corpusRouteB = "B"

	// CorpusReasonNonPromQL is the corpus decision_reason for a row that has
	// no route decision because its head never enters the solver. It is corpus
	// TAXONOMY, not a solver Reason: LogQL and TraceQL keep an empty route,
	// zero solver geometry, route-A execution and NO shadow header — only the
	// reason column distinguishes them, and only so a mining rule can name the
	// unclassified population instead of inferring it from an absence.
	//
	// Exported because the column's writer-side vocabulary is a closed wire
	// contract that two other packages must agree with, and both derive it from
	// here rather than restating the literal (internal/routerrules'
	// decision_reason enum domain, and the corpus fixture invariants in
	// test/regression). The engine declares it because the engine is where the
	// "no decision, and here is why" call is made.
	CorpusReasonNonPromQL = "non-promql"
)

// routeFeatures unpacks a solver Decision into the primitive routing-feature
// scalars the QueryObserver seam takes. Durations (D / OuterRange / Step) are
// reported in whole seconds to match the UInt32 corpus columns. The Route enum
// is "B" on a true route (Strategy set), "A" otherwise — read from the recorded
// Strategy, never the Reason string, so a Reason added to the solver later
// cannot be misread as a route.
//
// A nil decision always reports present=false with zero geometry: nothing was
// classified, so there is no route and no grid to report. It splits on LANGUAGE
// only to name WHY, and the two arms are not interchangeable:
//
//   - a non-PromQL head can never be classified — solver.Classify is gated on
//     LangPromQL — so the absence is structural and permanent, and the corpus
//     records CorpusReasonNonPromQL to say so;
//   - a PromQL head with a nil decision merely had the Solver switched off, a
//     deployment setting that can change tomorrow. It records NO reason, because
//     claiming "non-promql" for the head that IS PromQL would mislabel the only
//     population that ever carries a route.
//
// Keying on the language rather than on "decision == nil" is therefore the whole
// correctness of the split: the default deployment runs the Solver off, so the
// nil-decision case is dominated by PromQL rows.
func routeFeatures(language string, d *solver.Decision) (present bool, route string, nAnchors, fanout, cumulativeD, outerRange, step uint32, kShards uint8, reason string) {
	if d == nil {
		if language != solver.LangPromQL {
			return false, "", 0, 0, 0, 0, 0, 0, CorpusReasonNonPromQL
		}
		return false, "", 0, 0, 0, 0, 0, 0, ""
	}
	route = corpusRouteA
	if d.Strategy != "" {
		route = corpusRouteB
	}
	return true,
		route,
		clampU32(int64(d.NAnchors)),
		clampU32(d.Fanout),
		clampU32(int64(d.CumulativeD) / routeSecond),
		clampU32(int64(d.OuterRange) / routeSecond),
		clampU32(int64(d.Step) / routeSecond),
		clampU8(int64(d.K)),
		d.Reason
}

// clampU32 narrows a non-negative int64 grid scalar to uint32, clamping a
// negative value to 0 and an over-range value to the uint32 max so the
// conversion is provably overflow-free (gosec G115). The classifier's grid
// scalars are always small non-negative values; the clamp documents that
// invariant rather than trusting it silently.
func clampU32(v int64) uint32 {
	if v < 0 {
		return 0
	}
	if v > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(v)
}

// clampU8 narrows the shard count to uint8 the same way; K is clamped to MaxK
// (<= 255) by the Planner, so this only restates the bound.
func clampU8(v int64) uint8 {
	if v < 0 {
		return 0
	}
	if v > math.MaxUint8 {
		return math.MaxUint8
	}
	return uint8(v)
}

// planHasTSGridNative reports whether plan contains a node from the
// experimental timeSeries*ToGrid family anywhere in the tree — either a
// chplan.RangeWindowGridNative (timeSeriesRateToGrid for Func="rate",
// timeSeriesChangesToGrid for Func="changes", timeSeriesResetsToGrid for
// Func="resets", timeSeriesDerivToGrid for Func="deriv",
// timeSeriesPredictLinearToGrid for Func="predict_linear"), its instant-mode
// sibling chplan.RangeWindowGridNativeInstant (the SAME five aggregates fed a
// degenerate one-point grid, cerberus issue #2748), a
// chplan.RangeWindowStaleResample (timeSeriesResampleToGridWithStaleness), a
// chplan.RangeBucketGridNative (the classic-histogram ladder, which reads
// timeSeriesRateToGrid AND timeSeriesResetsToGrid), or a chplan.RangeWindow
// whose DownsampleTier (cerberus issue #2751) or NativeGroupArray (cerberus
// issue #2749) field is set. All share the
// allow_experimental_time_series_aggregate_functions gate, so the engine
// stamps the experimental setting on a query carrying ANY such node — the
// changes / resets / deriv / predict_linear matrix functions ride the
// RangeWindowGridNative match with no engine change.
//
// RangeWindow is the only member checked by FIELD rather than by bare type:
// every other member's Go type exists ONLY to carry a native ts_grid
// lowering, so a type-level match is precise. RangeWindow is the ordinary,
// ubiquitous windowed-array node — matching it unconditionally would stamp
// the experimental setting on every ordinary rate/increase/delta/
// sum_over_time/… query regardless of DownsampleTier/NativeGroupArray, which
// is wrong both ways: a query with neither field set never reaches an
// experimental aggregate and so never needs the setting, and stamping it
// anyway would mis-declare an ordinary query as depending on one it does not
// use. DownsampleTier's own tier table reads
// AggregateFunction(timeSeriesLastTwoSamples, ...); NativeGroupArray's array
// assembly reads timeSeriesGroupArray — both share the SAME experimental
// gate the four type-checked members above do.
//
// The inspection is deep (chplan.WalkDeep's reach), not chplan.Walk's: a
// per-step scalar parameter binds its vector as a chplan.ScalarSubquery, so a
// query whose ONLY ts-grid node sits inside that scalar interior —
// `vector(scalar(m))`, `topk(scalar(m) * 2, m)` — hangs off an Expr slot that
// Walk does not follow. Missing it leaves the setting unstamped and
// ClickHouse answers code 63 ("aggregate function ... is experimental and
// disabled by default") on every such query.
//
// Route A reads the fact off the inspection it already runs
// (routeAQuerySettings); this standalone form serves route B's per-shard
// check (decisionHasTSGridNative) and the tests.
func planHasTSGridNative(plan chplan.Node) bool {
	return inspectPlanShape(plan, "").tsGridNative
}

// Querier is the subset of *chclient.Client Engine needs. Each handler
// already declares a (broader) Querier in its own package; Engine
// requires only the row-returning Query method since adapters lower to
// a plan that emits chclient.Sample rows. Streaming / strings /
// label-set callers go straight to their handler's Querier — the
// engine's surface is intentionally narrow.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) ([]chclient.Sample, error)
}

// CursorQuerier is the optional streaming sibling of Querier. When the
// engine's Client implements it, Engine.QueryCursor / QueryPlanCursor
// route through it for the prom /query_range matrix path; otherwise
// those entry points return an error. The split keeps the engine's
// minimum surface narrow (one method on Querier) while still allowing
// per-language adapters to opt into streaming on a per-call basis.
type CursorQuerier interface {
	QueryCursor(ctx context.Context, sql string, args ...any) (chclient.Cursor, error)
}

// memoryCapQuerier is the optional surface a Client exposes when it can report
// its per-query memory cap (max_memory_usage, bytes). *chclient.Client
// implements it; test fakes that don't simply report no cap (0). The engine
// reads it so the compare() spill threshold sizes itself relative to the SAME
// cap the data-plane query path stamps, never a hard-coded value that could sit
// at or above a lowered cap and silently disable the spill.
type memoryCapQuerier interface {
	MaxQueryMemoryBytes() int64
}

// effectiveMemoryCapQuerier is the accessor a Client exposes for the cap a
// single data-plane statement ACTUALLY runs under — the configured cap
// apportioned by DataShardCount (chclient.Client.EffectiveMaxQueryMemoryBytes).
// Preferred over memoryCapQuerier: a spill threshold sized from the
// un-apportioned cap sits at or above the real limit once DataShardCount >= 2.
type effectiveMemoryCapQuerier interface {
	EffectiveMaxQueryMemoryBytes() int64
}

// dataShardCounter is the accessor a Client exposes for the D that
// effectiveMemoryCapQuerier's cap is apportioned by
// (chclient.Client.DataShardCount). It is the route-A statement's memory
// divisor (statementMemoryDivisor): the factor every whole-query fan-out
// ceiling is scaled by so the guard matches the cap/D the statement runs
// under.
type dataShardCounter interface {
	DataShardCount() int64
}

// queryMemoryCap returns the per-query memory cap (bytes) the engine Client
// stamps on a data-plane statement, or 0 when the Client doesn't expose one.
// A 0 cap means "no max_memory_usage configured", which spillThreshold treats
// as "use the absolute no-cap spill threshold" rather than taking a fraction
// of a non-positive value. The apportioned accessor wins when present; the
// configured-cap accessor is the fallback for a Client (a test fake) that
// only exposes that one.
func (e *Engine) queryMemoryCap() int64 {
	if mc, ok := e.Client.(effectiveMemoryCapQuerier); ok {
		return mc.EffectiveMaxQueryMemoryBytes()
	}
	if mc, ok := e.Client.(memoryCapQuerier); ok {
		return mc.MaxQueryMemoryBytes()
	}
	return 0
}

// configuredMemoryCap returns CERBERUS_CH_QUERY_MAX_MEMORY as configured —
// the whole-query cap, before any DataShardCount apportionment — or 0 when
// the Client exposes none. It is the cap a cap-derived resource-bound
// ceiling is scaled from (ResourceBoundOverrides.CHQueryMaxMemory: the
// ceilings are calibrated against the configured cap, exactly as
// internal/config derives the RangeBucketGridNative density bound from it),
// as distinct from queryMemoryCap, the per-statement cap the spill
// thresholds are sized from.
func (e *Engine) configuredMemoryCap() int64 {
	if mc, ok := e.Client.(memoryCapQuerier); ok {
		return mc.MaxQueryMemoryBytes()
	}
	return 0
}

// statementMemoryDivisor is the factor a route-A statement's memory is
// smaller than the configured cap: the Client's DataShardCount, D, the same
// divisor EffectiveMaxQueryMemoryBytes applies (a Client that exposes none
// fans out to one shard, D=1). routeAResourceBounds divides every fan-out
// ceiling by it; route B's counterpart is shardMemoryDivisor, which carries
// the same D multiplied by the shard's kEff ceiling.
func (e *Engine) statementMemoryDivisor() int64 {
	if dc, ok := e.Client.(dataShardCounter); ok {
		return dc.DataShardCount()
	}
	return 1
}

// routeAResourceBounds is the ResourceBoundOverrides every route-A emit
// threads (emitForHead): resourceBoundOverrides with the four fan-out
// ceilings apportioned to the statement's memory share,
// apportionFanoutBounds by statementMemoryDivisor. At D=1 the apportioned
// ceilings are the resolved whole-query ones, so a single-data-shard
// deployment emits exactly what it did when the overrides were threaded
// raw.
func (e *Engine) routeAResourceBounds() ResourceBoundOverrides {
	return apportionFanoutBounds(e.resourceBoundOverrides(), e.statementMemoryDivisor())
}

// Engine owns the shared dependencies (optimizer, ClickHouse client)
// and runs the pipeline loop. One Engine instance lives in each
// handler; the per-language differences are supplied by the Lang
// argument to each Query / QueryPlan call.
type Engine struct {
	// Optimizer rewrites the post-projection plan. Required.
	Optimizer *optimizer.Driver
	// Client executes the emitted ClickHouse SQL. Required.
	Client Querier
	// Solver is the OPTIONAL sharded-pushdown query orchestrator
	// (internal/solver, docs/solver.md). When nil the feature
	// is fully off and every existing call path is byte-unchanged — the
	// classification branch, the shadow header, and the Executor are all
	// dead code. When non-nil the engine classifies the optimized plan at
	// the seam between Optimizer.Run and chsql.Emit and stamps the
	// additive X-Cerberus-Route-Decision shadow header; under the default
	// (Mode=single) the Planner never routes, so EXECUTION STAYS ON
	// ROUTE A and the Executor is never invoked. The routed branch is wired
	// (so flipping to routed mode is a config change) but dormant at the
	// default config.
	Solver *solver.Solver

	// Settings carries the flag-gated per-query ClickHouse settings rules the
	// engine evaluates against the post-optimize plan. The zero value is
	// "every rule off" — the `CERBERUS_CH_OPTIMIZATIONS=off` posture; under
	// the default `auto` cmd/cerberus wires it from the boot-resolved chopt
	// EnabledSet (internal/choptwire.SettingsRules), so on a capable server
	// most rules are on. See SettingsRules.
	//
	// It is the value in force until SetSettings installs a replacement, and it
	// is never read directly on the query path — see settings.
	Settings SettingsRules

	// liveSettings holds the replacement rules installed by SetSettings, or nil
	// while the engine is still on the wired Settings value. Two of the rules
	// (OptimizeAggregationInOrder, ConditionCache) are gated on the ClickHouse
	// server's CAPABILITIES, which change under the running process when the
	// cluster is upgraded, so the value the query path reads has to be
	// swappable without a restart. It is a pointer swap rather than a field
	// mutation because the read happens concurrently on every dispatch.
	liveSettings atomic.Pointer[SettingsRules]

	// QueryObserver is the OPTIONAL hook the async query_log performance-corpus
	// reconciler registers to learn, at the dispatch seam, the (query_id,
	// shape-id, enabled-opts, language) tuple of each query cerberus sends. It
	// is nil unless CERBERUS_CH_OPT_CORPUS_ENABLED is set, so the default path
	// is byte-unchanged. The engine calls ObserveQuery exactly where the
	// query_id (trace id on ctx) and shape-id (planShapeID) are already
	// computed; the reconciler later joins those ids back to system.query_log.
	QueryObserver QueryObserver

	// MaxQuerySamples mirrors chclient.Config.MaxQuerySamples (wired from the
	// same CERBERUS_QUERY_MAX_SAMPLES in cmd/cerberus). The chclient enforces it
	// on the Go-side RESULT drain; the engine enforces it on the post-optimize
	// PLAN — rejecting a subquery whose anchor grid alone (RangeWindow.NumAnchors)
	// would exceed the budget, which the result drain never sees (resource-bound
	// audit GAP-2, see requireSubquerySampleBudget). 0 disables the gate.
	MaxQuerySamples int64

	// DeltaPrefixLookback mirrors config.Config.DeltaPrefixLookback (wired
	// from the same CERBERUS_DELTA_PREFIX_LOOKBACK in cmd/cerberus, PromQL
	// head only — TraceQL / LogQL plans never carry a
	// chplan.RoleTemporality range-window input, so this is inert dead
	// configuration for them). emitForHead threads it onto the emit context
	// via chsql.WithDeltaPrefixLookback so internal/chsql's DELTA-temporality
	// prefix-reconstruction emitters (instantDeltaPrefixSource /
	// emitWindowedArrayExtrapolatedMatrix) bound their otherwise-unbounded
	// pre-window scan. The zero Go value stamps 0 onto the context,
	// which chsql treats as the explicit "disabled" value, not "unset" — so
	// an Engine built without this field wired (e.g. by a test that
	// constructs Engine{} directly) gets the exact pre-fix unbounded scan
	// rather than a silently different bound. Production callers always set
	// it from config.Config.DeltaPrefixLookback, which itself resolves to a
	// non-zero default when unset.
	DeltaPrefixLookback time.Duration

	// DeltaPrefixReadEnabled mirrors config.Config.DeltaPrefixReadEnabled
	// (wired from CERBERUS_DELTA_PREFIX_READ_ENABLED in cmd/cerberus,
	// PromQL head only, same inertness reasoning as DeltaPrefixLookback
	// above) — the query-path consumption gate for the exact,
	// retention-independent DELTA-prefix aggregate mechanism (cerberus
	// issue #2389). emitForHead / routeBExecCtx thread it onto the emit
	// context via chsql.WithDeltaPrefixReadEnabled exactly the way they
	// already thread DeltaPrefixLookback, so both route A and route B see
	// the same resolved gate.
	//
	// Deliberately a SEPARATE field from config.SchemaProvisioning.
	// DeltaPrefixEnabled / CERBERUS_SCHEMA_DELTA_PREFIX_ENABLED, not a
	// reuse of it: that flag governs whether cerberus PROVISIONS the
	// DELTA-prefix table's DDL (and, via internal/schema/env.go, whether
	// schema.Metrics.DeltaPrefixTable gets populated at all) — a
	// deployment can flip it on, let CERBERUS_AUTO_CREATE_SCHEMA create the
	// table, and start running the one-time backfill CLI, ALL before a
	// single query is ready to read exact results from it. If query
	// answering consumed the same flag, the read path would go live the
	// INSTANT the table exists — mid-backfill, with the aggregate table
	// still missing most of its history — silently UNDER-counting every
	// long-lived DELTA counter's boundary correction, which is exactly the
	// bug class this whole mechanism exists to fix. This field is the
	// operator's own, separate, later declaration: "the backfill has
	// finished AND I have verified it (docs/operations.md's DELTA-prefix
	// runbook) — start reading from the table." The zero Go value (false)
	// keeps every deployment that hasn't made that declaration on today's
	// DeltaPrefixLookback-bounded approximation, byte-identical to
	// pre-#2389 SQL — including one that only set the schema-provisioning
	// flag.
	DeltaPrefixReadEnabled bool

	// RangeBucketFanoutMaxRows / RangeLWRFanoutMaxRows / RateWindowFanoutMaxRows
	// mirror the operator override for three chsql sample-fanout
	// resource-bound safety ceilings (issue #2667, resource_bound_env.go):
	// CERBERUS_CH_RANGE_BUCKET_FANOUT_MAX_ROWS,
	// CERBERUS_CH_RANGE_LWR_FANOUT_MAX_ROWS, and
	// CERBERUS_CH_RATE_WINDOW_FANOUT_MAX_ROWS, wired from
	// engine.ResourceBoundsFromEnv's own ResourceBoundOverrides in
	// cmd/cerberus. RangeBucketFanoutMaxRows / RangeLWRFanoutMaxRows are
	// PromQL-only (only internal/promql ever lowers a
	// chplan.RangeBucketFanout / chplan.RangeLWR — histogram_quantile
	// range-vector and bare-selector range-vector lowerings respectively),
	// so they are wired only onto the Prom head's Engine; RateWindowFanoutMaxRows
	// guards chplan.RangeWindow's own windowed-array-extrapolated matrix path,
	// which BOTH internal/promql (rate()/increase()/etc.) and internal/logql
	// (its own range aggregations) lower to, so it is wired onto both the
	// Prom and the Loki heads' Engines.
	//
	// The zero Go value (0) for any of the three is the "operator did not
	// override this one" sentinel — emitForHead / routeBExecCtx thread the
	// corresponding chsql ctx value ONLY when the field is > 0, so an Engine
	// built without this wired (e.g. Engine{} in a test, or the Tempo head,
	// which never lowers any of these three node kinds) gets the exact
	// chsql-compiled-in calibrated default it always got before this field
	// existed. Unlike DeltaPrefixLookback's zero-is-meaningful explicit
	// opt-out, a fanout row bound of zero is never a legitimate override (it
	// would reject every query outright), so there is no honoured "disable"
	// value here to conflict with "unset".
	RangeBucketFanoutMaxRows int64
	RangeLWRFanoutMaxRows    int64
	RateWindowFanoutMaxRows  int64

	// RangeBucketFanoutFoldCostMaxUnits mirrors the operator override for
	// RangeBucketFanout's collapse OUTPUT fold-cost bound (issues #3468,
	// #3514, resource_bound_env.go):
	// CERBERUS_CH_RANGE_BUCKET_FANOUT_GROUP_MAX_COST_UNITS — a second,
	// independent axis from RangeBucketFanoutMaxRows above (that one bounds
	// the PRE-collapse sample fanout; this one bounds what the whole collapse
	// output costs the groupArray-accumulating downstream fold — see
	// chsql.rangeBucketFanoutFoldCostUnitsPerGiB's own doc). PromQL-only,
	// for the identical reason RangeBucketFanoutMaxRows is: only
	// internal/promql ever lowers a chplan.RangeBucketFanout. The zero Go
	// value (0) is the same "operator did not override this one" sentinel
	// the other three fields above use — but what an unset value resolves
	// to differs: not a compiled-in constant, but the ceiling
	// chsql.RangeBucketFanoutFoldCostUnitsForMemory derives from the
	// Client's configured CERBERUS_CH_QUERY_MAX_MEMORY (resourceBoundOverrides
	// supplies the cap; applyResourceBoundOverrides resolves and threads it
	// on every emit).
	RangeBucketFanoutFoldCostMaxUnits int64

	// MaxEmittedSQLBytes mirrors the operator override for chsql's
	// emitted-SQL statement-size bound (issue #2733,
	// internal/chsql/emit_size_bound.go): CERBERUS_CH_MAX_EMITTED_SQL_BYTES,
	// wired from the same engine.ResourceBoundsFromEnv ResourceBoundOverrides
	// in cmd/cerberus, threaded through the same applyResourceBoundOverrides
	// seam, and carrying the same "0 means the operator set nothing" sentinel
	// as the three fields above.
	//
	// Unlike those three it is wired onto EVERY head's Engine, because it
	// bounds a property every head has: the bytes of one emitted statement.
	// The default it falls back to is ClickHouse's own max_query_size default,
	// so a deployment that has not touched either setting sees a cerberus
	// rejection exactly where it would otherwise have seen the server's own
	// code 62 — and a deployment that raised max_query_size raises this to
	// match.
	//
	// The Tempo head's two non-Engine emit paths (root_lookup.go and
	// structural_two_phase.go call chsql.Emit directly, off the request context
	// rather than through emitForHead) never see this field and so always run
	// on chsql's compiled-in default. Neither renders a composed metrics plan —
	// they are a trace-by-id lookup and a bounded structural phase A — so
	// neither approaches the ceiling; the override is simply not threaded there.
	MaxEmittedSQLBytes int64

	// RangeBucketGridNativeMaxRows / RangeBucketGridNativeMaxDensityUnits
	// mirror config.Config's own fields of the same name (CERBERUS_RANGE_
	// BUCKET_GRID_NATIVE_MAX_ROWS / …MAX_DENSITY_UNITS) — an operator
	// override for internal/chsql's RangeBucketGridNative resource bound
	// (axis1 / axis2, see range_bucket_grid_native_bound.go's own
	// "Operator override" doc). Threaded onto the emit context via
	// chsql.WithRangeBucketGridNativeMaxRows / …MaxDensityUnits, the same
	// unconditional way DeltaPrefixLookback is above (see emitForHead's own
	// doc for why an Engine that never wires these — LogQL / TraceQL, or a
	// bare Engine{} in a test — resolves harmlessly to chsql's own
	// calibrated default rather than to an accidental zero-row ceiling).
	//
	// PromQL-only, like DeltaPrefixLookback: chplan.RangeBucketGridNative
	// only ever comes from PromQL's classic-histogram_quantile lowering, so
	// this is wired only onto the Prom head's Engine (cmd/cerberus) and is
	// inert (a no-op field) on LogQL's / TraceQL's own.
	RangeBucketGridNativeMaxRows         int64
	RangeBucketGridNativeMaxDensityUnits int64

	// RouteMemo is the OPTIONAL failure-driven route memo (internal/routememo,
	// docs/solver.md §"Failure-driven route memo"). Nil unless wired from
	// cmd/cerberus, so the default path is byte-unchanged. When non-nil AND
	// Solver is non-nil AND the head is PromQL, the engine consults it before
	// dispatching route A (a live PreferB verdict routes B directly) and,
	// symmetrically, when a route-A dispatch fails with a resource-exhaustion
	// error (a retry on route B, at most once, see route_memo_wiring.go).
	RouteMemo *routememo.Memo

	// PerRungAdmission is the OPTIONAL evidence-based refinement of the
	// per-rung predictive bypass (solver.Decision.PerRungPredictive,
	// per_rung_admission.go, issue #2709). Nil unless wired from
	// cmd/cerberus (buildPerRungAdmission, gated the same way RouteMemo is —
	// evalSolver.Cfg.AdaptiveEnabled), so the default path is byte-unchanged.
	// When non-nil, a Decision that routed ONLY because ModeAuto's per-rung
	// anchor-axis bypass fired is re-checked against what past dispatches of
	// the SAME plan shape actually drained, and downgraded to route A once
	// that evidence says the shape does not need K-way sharding — see
	// per_rung_admission.go's own package doc for the full mechanism and
	// why anchor count alone cannot express this.
	PerRungAdmission *PerRungAdmissionLearner

	// ScanEstimateAdvisor is the OPTIONAL advisory EXPLAIN ESTIMATE pre-flight
	// (issue #2787, explain_estimate_wiring.go). Nil unless wired from
	// cmd/cerberus (buildScanEstimateAdvisor, gated on the chopt
	// FeatureExplainEstimate feature AND evalSolver.Cfg.Mode ==
	// solver.ModeAuto), so the default path is byte-unchanged. When non-nil,
	// classify probes a ModeAuto-eligible candidate's inner scan — subject to
	// every narrowing explain_estimate_wiring.go's own doc describes — and
	// threads the result onto solver.RequestMeta.Estimate as an advisory
	// input to the K clamp (internal/solver/planner.go).
	ScanEstimateAdvisor *ScanEstimateAdvisor

	// CardinalityProbeAdvisor is the OPTIONAL advisory bounded cardinality
	// pre-probe (issue #2788, cardinality_probe_wiring.go). Nil unless wired
	// from cmd/cerberus (buildCardinalityProbeAdvisor, gated on the chopt
	// FeatureCardinalityProbe feature AND evalSolver.Cfg.Mode ==
	// solver.ModeAuto), so the default path is byte-unchanged. When non-nil,
	// classify runs it AFTER ScanEstimateAdvisor (if that is also wired) and
	// folds its result on top — see cardinality_probe_wiring.go's own doc
	// for why the two are kept as independent advisors sharing one merge
	// point rather than one combined mechanism.
	CardinalityProbeAdvisor *CardinalityProbeAdvisor

	// Actuals is the OPTIONAL predicted-vs-actual drift tracker (issue
	// #2789, actuals_wiring.go). Nil unless wired from cmd/cerberus
	// (buildActualsTracker, gated on CERBERUS_QUERY_ACTUALS_ENABLED — a
	// plain config knob, NOT a chopt feature: see actuals.Config's own doc
	// for why), so the default path is byte-unchanged: every dispatch that
	// currently reaches ScanEstimateAdvisor / CardinalityProbeAdvisor /
	// RouteMemo / PerRungAdmission stays reachable and correct exactly as
	// before this field existed. When non-nil, classify records every
	// advisory prediction it produces (Hook: drift-detection core) and
	// applies a bounded calibration correction to it (Hook 1:
	// carrier-geometry cost-model calibration, calibrateEstimate), and
	// execContext / routeBExecCtx tag every dispatch's ctx so the
	// native-protocol packet fast path (internal/chclient/progress.go) can
	// record the real (rows, bytes, peak-memory) actual once the query
	// completes.
	Actuals *actuals.Tracker
}

// SetSettings installs rules as the per-query settings the engine evaluates
// from the NEXT dispatch on, superseding the wired [Engine.Settings] value.
// It is how a re-resolved ClickHouse capability set reaches the query path:
// the capability-gated rules (aggregation-in-order, condition cache) answer a
// question about the SERVER, and a cluster upgraded under a running cerberus
// changes that answer without the process restarting.
//
// The swap is a single pointer store, so a dispatch already in flight keeps
// the rules it started with and every later one sees the new value whole —
// there is no window in which half the rules are old and half are new.
func (e *Engine) SetSettings(rules SettingsRules) {
	e.liveSettings.Store(&rules)
}

// settings returns the rules in force right now: the replacement installed by
// [Engine.SetSettings] when there is one, else the wired [Engine.Settings].
// Every query-path read goes through here, so a live swap needs no lock on the
// hot path and no second read site can go on consulting a stale value.
func (e *Engine) settings() SettingsRules {
	if live := e.liveSettings.Load(); live != nil {
		return *live
	}
	return e.Settings
}

// QueryObserver is the narrow seam the corpus reconciler registers on the
// Engine. ObserveQuery is called once per dispatched query with the CH
// query_id (the join key into system.query_log), the literal-free plan
// shape-id, the resolved enabled-opts that rode the query, the query
// language, and the routing classifier read-out for the dispatch. It must be
// non-blocking and cheap (the reconciler ring-buffers).
//
// The routing read-out is passed as primitive scalars rather than a shared
// struct so the engine does not import the corpus package (the concrete
// observer is *optcorpus.Reconciler; an engine→optcorpus import would couple
// the two and invite the nil-interface trap the QueryObserver==nil guard
// guards against). routePresent is false when no routing classification ran
// for the dispatch (Solver off / unclassified head), in which case route is ""
// and the scalar features are 0. This is a pure additive read-out: it joins
// each routing DECISION to its OBSERVED cost for the route A/B calibration
// corpus and changes no routing behavior.
type QueryObserver interface {
	ObserveQuery(
		queryID, shapeID string,
		opts []string,
		language string,
		routePresent bool,
		route string,
		nAnchors, fanout, cumulativeD, outerRange, step uint32,
		kShards uint8,
		decisionReason string,
	)

	// ObserveRoutedQuery is ObserveQuery's route-B sibling: it records ONE
	// dispatched query that fanned out into K physical ClickHouse queries, one
	// per shard, identified by shardQueryIDs (the join keys into
	// system.query_log). The observer folds the K query_log rows into a SINGLE
	// corpus row, because the corpus exists to compare route A against route B
	// per REQUEST — a row per shard would compare one shard against a whole
	// route-A query and make B look K times cheaper than it is.
	//
	// parallelism is the EFFECTIVE shard concurrency the Executor ran the
	// fan-out at, which is routinely below K (the configured P, further clamped
	// by the admission top-up and the shard gate). The observer needs it to fold
	// the wall-clock and memory columns: at concurrency P the K shards' peaks do
	// not all coexist and their durations do not all overlap, so a fold that
	// assumed full parallelism would understate route B's latency and overstate
	// its memory by roughly K/P.
	//
	// It is a distinct method rather than a widened ObserveQuery so route A's
	// seam — the overwhelmingly hot one — stays byte-identical. The remaining
	// parameters carry the same meaning as ObserveQuery's; route is "B" and
	// kShards is K on every call that reaches here. It must be non-blocking and
	// cheap.
	ObserveRoutedQuery(
		shardQueryIDs []string,
		parallelism int,
		shapeID string,
		opts []string,
		language string,
		routePresent bool,
		route string,
		nAnchors, fanout, cumulativeD, outerRange, step uint32,
		kShards uint8,
		decisionReason string,
	)

	// ObserveOutcome stamps a CERBERUS-side terminal outcome onto an
	// already-observed DISPATCHED query (matched by queryID) — currently the
	// query.maxSamples 422, which fires during the Go-side result drain AFTER
	// the CH query finished cleanly. statusToken is a stable exit-status token
	// (e.g. "sample_budget"); the observer ignores a token that is not a
	// cerberus-side outcome. It must be non-blocking and cheap.
	ObserveOutcome(queryID, statusToken string)

	// ObserveRejection records a decision-only corpus row for a request
	// cerberus rejected BEFORE any CH dispatch (breaker 503 / cap 400): there
	// is no query_id and no CH cost, but the routing read-out is known. The
	// scalars mirror ObserveQuery; statusToken is the cerberus-side outcome
	// ("breaker" / "rejected"). It must be non-blocking and cheap.
	ObserveRejection(
		shapeID string,
		opts []string,
		language string,
		statusToken string,
		routePresent bool,
		route string,
		nAnchors, fanout, cumulativeD, outerRange, step uint32,
		kShards uint8,
		decisionReason string,
	)

	// ObserveDispatchedRejection records a terminal corpus row for a query that
	// DID dispatch a CH query but was aborted by a resource cap recognised at the
	// engine error site — currently the per-query memory cap (CH code 241,
	// statusToken "oom"). It carries the dispatch queryID so the observer drops it
	// from the query_log join index (no double-count with the CH-derived row) and
	// records the row TERMINALLY with the routing read-out and zero cost (the cost
	// CH paid before aborting is unknowable here). The scalars mirror ObserveQuery.
	// It must be non-blocking and cheap.
	ObserveDispatchedRejection(
		queryID, shapeID string,
		opts []string,
		language string,
		statusToken string,
		routePresent bool,
		route string,
		nAnchors, fanout, cumulativeD, outerRange, step uint32,
		kShards uint8,
		decisionReason string,
	)
}

// Lang adapts a query-language head (PromQL / LogQL / TraceQL) to
// Engine. The parser type and the lowering call stay inside the
// adapter — Engine sees only a plan plus a Meta carrying the
// per-language flags downstream rendering needs.
type Lang interface {
	// Name identifies the QL for spans, progress-context keying, and
	// logs. Stable strings: "promql", "logql", "traceql".
	Name() string

	// Parse runs the upstream parser, lowers the AST into a chplan
	// tree, and returns the plan plus any per-language semantic flags
	// the engine cannot infer from the plan alone. Parse SHOULD open
	// the cerbtrace.SpanParse / SpanLower spans itself so trace
	// shapes match what the per-handler pipelines emit today.
	Parse(ctx context.Context, query string) (chplan.Node, Meta, error)

	// ProjectSamples wraps plan with whatever projection the adapter
	// needs so that the executed SQL emits rows in the canonical
	// chclient.Sample shape — (MetricName, Attributes, TimeUnix,
	// Value). Each existing handler hand-rolls this; the adapter
	// owns it after the port.
	ProjectSamples(plan chplan.Node, meta Meta) (chplan.Node, error)
}

// Meta carries per-query semantic flags the engine needs but cannot
// infer from the plan. Adapters populate it during Parse / when
// building a plan directly for QueryPlan.
type Meta struct {
	// IsMetric distinguishes matrix-shaped responses (PromQL always;
	// LogQL when the query is a metric query rather than a log
	// stream). The handler-side response pivot reads it.
	IsMetric bool
	// IsTraceByID flags the Tempo /traces/{id} short-circuit: the
	// plan is built without a parser and the optimizer is skipped
	// because the row-by-id fetch has no rewrites worth running.
	IsTraceByID bool
	// ResponseShape is the handler-side pivot key — one of
	// "prom-vector" / "prom-matrix" / "loki-streams" / "tempo-traces"
	// etc. The engine doesn't read it; it's threaded through Result
	// so the handler can switch on it without re-deriving.
	ResponseShape string
	// Guards are the value-domain checks the adapter's lowering could not
	// settle on its own — see [Guard]. The engine runs every one of them,
	// in order, BEFORE the main statement and fails the request with the
	// first violation. Nil for every language and query shape with
	// nothing to check, which is the overwhelming majority.
	Guards []Guard
	// Narrowing is a cheaper plan that answers the query exactly when its
	// probe reads no row — see [Narrowing]. The engine runs the probe
	// BEFORE the guards and the main statement and, when it reads no row,
	// runs the narrowing's plan and guards in place of the main ones. Nil
	// for every query with no such plan.
	Narrowing *Narrowing
	// Annotations are the warnings and infos the adapter's lowering found
	// the reference attaches to the query's answer — see [Annotation]. The
	// engine runs AnnotationConditions before the main statement, and the
	// Meta a successful Result or CursorResult carries holds only the
	// annotations that hold, in order, none with a condition. Nil for a
	// query the reference raises none for.
	Annotations []Annotation
	// AnnotationConditions answers the conditions of Annotations in one
	// statement: one canonical Sample per condition the data holds, whose
	// metric name is the condition's name. Nil when no annotation depends
	// on the data.
	AnnotationConditions chplan.Node
	// Extra is an adapter-specific bag so per-language knobs can ride
	// through Meta without bloating the type. Engine doesn't read it.
	Extra map[string]any
}

// Annotation is one warning or info a language's reference attaches to a
// successful answer, beside the data rather than in it.
//
// Some hold from the query's text and parameters alone, and the adapter
// knows them while it lowers. Others depend on the data: reference
// Prometheus raises an incompatible-sample-types info only when its
// evaluation meets a pair of samples the operator drops. The data's
// question is ClickHouse's to answer, so such an annotation names a
// condition of [Meta.AnnotationConditions], and holds exactly when that
// statement reads a row of that name.
type Annotation struct {
	// Err is the annotation, in the language's own type and wording.
	Err error
	// Condition, when set, is the name of the row of
	// [Meta.AnnotationConditions] whose presence raises Err. Empty for an
	// annotation that holds unconditionally.
	Condition string
}

// Guard is one value-domain check a language could not settle while
// lowering, because the value it judges only exists once ClickHouse has
// produced it.
//
// PromQL's evaluation-time parameter domains are the motivating case: a
// `topk(scalar(x), v)` K that turns out to be NaN, a
// `double_exponential_smoothing(v[5m], scalar(x), 0.3)` smoothing factor
// that turns out to be 1.5. Reference Prometheus evaluates the parameter
// expression first, inspects the resulting value series, and aborts the
// query with a message quoting the offending value. Neither half of that
// survives being folded into the main statement: ClickHouse's `throwIf`
// requires a constant message, so the value cannot be interpolated into
// it, and a predicate that silently substitutes a sentinel answers a
// query the reference rejects — a wrong answer, not a lenient one.
//
// So the check rides beside the plan as its own query. The engine runs
// Plan, hands the values it produced to Check in the order they came
// back, and fails the request with a [GuardError] wrapping Check's error
// — never reaching the main statement, exactly as reference never
// reaches its aggregation.
type Guard struct {
	// Name identifies the guarded quantity in the wrapped error and in
	// traces, e.g. "topk K".
	Name string
	// Plan projects the guarded quantity's value series as canonical
	// Samples: one row per evaluation step for a range query, one row for
	// an instant query.
	Plan chplan.Node
	// Check applies the domain to the values Plan produced and returns
	// the reference-shaped error for a violation, or nil to proceed. The
	// values come in timestamp order and, within one timestamp, in the
	// order of their rows' metric names, so a plan that projects several
	// quantities per step names each quantity's rows to fix the order
	// Check reads them in.
	Check func(values []float64) error
	// Confirm, when set, projects the guarded quantity's values at only
	// the steps the domain applies to. Plan is then a cheaper superset:
	// when Check rejects Plan's values, the engine runs Confirm and fails
	// the request only if Check rejects Confirm's values too. A query
	// whose Plan values are in domain never pays for Confirm.
	Confirm chplan.Node
}

// Narrowing is a plan that answers a query exactly when Probe reads no
// row, and costs less than the plan the adapter lowered for it.
//
// PromQL's unpinned `__name__` selectors are the motivating case: the
// lowering reads such a selector's native histograms beside its float
// series, and ClickHouse plans that native-histogram half whether or not
// the exponential histogram table holds a name the selector accepts. The
// question is the data's, so ClickHouse answers it for every request:
// Probe reads at most one native histogram the selector accepts, and when
// there is none the query runs over its float series alone.
type Narrowing struct {
	// Name identifies the narrowing in errors and traces.
	Name string
	// Probe reads the rows whose presence keeps the main plan, as
	// canonical Samples; the engine needs only whether it reads one.
	Probe chplan.Node
	// Plan answers the query when Probe reads no row.
	Plan chplan.Node
	// Guards are Plan's guards, run in place of the main plan's.
	Guards []Guard
	// ProbeTimeout bounds the probe's statement; zero leaves it to the
	// request's own deadline.
	ProbeTimeout time.Duration
	// FailureNarrows runs Plan when the probe fails, or outlives
	// ProbeTimeout, while the request itself is still live; otherwise a
	// failed probe fails the request.
	FailureNarrows bool
}

// GuardError reports a [Guard] whose Check rejected the values its plan
// produced. It carries the guard's own message verbatim, because that
// message is the user-visible contract — it is what reference Prometheus
// would have answered — and handlers map it to the reference's
// evaluation-error status rather than to an upstream-failure 5xx.
type GuardError struct {
	// Guard is the failing guard's Name.
	Guard string
	// Err is the domain violation, in reference Prometheus's own wording.
	Err error
}

func (e *GuardError) Error() string { return e.Err.Error() }

func (e *GuardError) Unwrap() error { return e.Err }

// runGuards evaluates meta's guards, in order, and returns the first
// violation as a [GuardError].
//
// Each guard is a full query in its own right, so it goes through the
// same optimize → resource-bound → execContext → emit → execute pipeline
// the main statement does. That is not bookkeeping. A guard plan is
// lowered with the caller's own lowerers, so it can carry a
// RangeWindowGridNative that only runs with the experimental ts-grid setting
// execContext attaches; it scans the parameter's whole series, so it
// wants the same spill settings and the same subquery sample budget; and
// it is a real ClickHouse dispatch, so it belongs in the corpus the same
// way the main statement does.
//
// A guard plan that could not be emitted or executed is an internal
// failure, not a domain violation, and keeps its own error shape.
//
// The values are handed to Check sorted by timestamp, then by metric
// name, so a domain whose message names the first offending step
// (double_exponential_smoothing's does) names the earliest offending step
// of the guarded quantity, and a guard that projects several quantities
// per step reads them in the order it named them.
//
// A guard carrying a Confirm plan is judged on Confirm's values once
// Plan's are rejected; see [Guard.Confirm].
func (e *Engine) runGuards(ctx context.Context, lang Lang, meta Meta) error {
	for _, g := range meta.Guards {
		err := e.runGuardPlan(ctx, lang, g, g.Plan)
		if err != nil && g.Confirm != nil {
			var ge *GuardError
			if errors.As(err, &ge) {
				err = e.runGuardPlan(ctx, lang, g, g.Confirm)
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// runGuardPlan runs one of g's plans and applies g's Check to the values
// it produced, in timestamp order. A rejection is a [GuardError]; a plan
// that could not run keeps its own error.
func (e *Engine) runGuardPlan(ctx context.Context, lang Lang, g Guard, plan chplan.Node) error {
	samples, err := e.runSidePlan(ctx, lang, "guard "+g.Name, plan)
	if err != nil {
		return err
	}
	sort.SliceStable(samples, func(i, j int) bool {
		if !samples[i].Timestamp.Equal(samples[j].Timestamp) {
			return samples[i].Timestamp.Before(samples[j].Timestamp)
		}
		return samples[i].MetricName < samples[j].MetricName
	})
	values := make([]float64, len(samples))
	for i, s := range samples {
		values[i] = s.Value
	}
	if err := g.Check(values); err != nil {
		return &GuardError{Guard: g.Name, Err: err}
	}
	return nil
}

// runSidePlan runs plan, a statement the request needs before its main
// one (a [Guard]'s or a [Narrowing]'s probe), and returns the samples it
// produced. It goes through the same optimize → resource-bound →
// execContext → emit → execute pipeline the main statement does: the plan
// is lowered with the caller's own lowerers, so it can need the settings
// execContext attaches, and it is a real ClickHouse dispatch. The wrapped
// errors name the statement by what.
func (e *Engine) runSidePlan(ctx context.Context, lang Lang, what string, plan chplan.Node) ([]chclient.Sample, error) {
	plan = e.Optimizer.Run(ctx, plan)
	if err := requireSubquerySampleBudget(plan, e.MaxQuerySamples); err != nil {
		return nil, err
	}
	samples, err := e.dispatchSidePlan(ctx, lang, what, plan)
	if err != nil && nativeKernelFailed(err, plan) {
		return e.dispatchSidePlan(ctx, lang, what, withoutNativeKernels(lang.Name(), plan, err))
	}
	return samples, err
}

// dispatchSidePlan emits and runs an optimized side plan.
func (e *Engine) dispatchSidePlan(ctx context.Context, lang Lang, what string, plan chplan.Node) ([]chclient.Sample, error) {
	sideCtx, _ := e.execContext(ctx, plan, lang.Name(), nil)
	sql, args, physicalScans, err := emitForHead(sideCtx, lang, plan, e.DeltaPrefixLookback, e.DeltaPrefixReadEnabled, e.routeAResourceBounds(), e.RangeBucketGridNativeMaxRows, e.RangeBucketGridNativeMaxDensityUnits)
	if err != nil {
		return nil, stageError(StageEmit, fmt.Errorf("%s: %w", what, err))
	}
	sideCtx = chclient.WithDataShardFanoutMultiplier(sideCtx, physicalScans)
	samples, err := e.Client.Query(chclient.WithProgressFor(sideCtx, lang.Name()), sql, args...)
	if err != nil {
		return nil, stageError(StageExecute, fmt.Errorf("%s: %w", what, err))
	}
	return samples, nil
}

// narrow returns the plan and meta the request runs: meta's [Narrowing]
// plan and guards when its probe reads no row, or fails under
// [Narrowing.FailureNarrows], and plan and meta otherwise.
func (e *Engine) narrow(ctx context.Context, lang Lang, plan chplan.Node, meta Meta) (chplan.Node, Meta, error) {
	n := meta.Narrowing
	if n == nil {
		return plan, meta, nil
	}
	probeCtx, cancel := ctx, context.CancelFunc(func() {})
	if n.ProbeTimeout > 0 {
		probeCtx, cancel = context.WithTimeout(ctx, n.ProbeTimeout)
	}
	rows, err := e.runSidePlan(probeCtx, lang, "narrowing "+n.Name, n.Probe)
	cancel()
	if err != nil {
		if !n.FailureNarrows || ctx.Err() != nil {
			return nil, meta, err
		}
		slog.Default().Warn("engine: a narrowing probe failed; the request runs the narrowed plan",
			"narrowing", n.Name, "err", err)
		rows = nil
	}
	meta.Narrowing = nil
	if len(rows) > 0 {
		return plan, meta, nil
	}
	meta.Guards = n.Guards
	return n.Plan, meta, nil
}

// resolveAnnotations returns meta with its annotations narrowed to the
// ones that hold, in order and without their conditions: each one without
// a condition, and each one whose condition [Meta.AnnotationConditions]
// reads a row of. That statement runs through [Engine.runSidePlan], like a
// guard, and one that cannot run fails the request with its own error.
func (e *Engine) resolveAnnotations(ctx context.Context, lang Lang, meta Meta) (Meta, error) {
	met := map[string]bool{}
	if meta.AnnotationConditions != nil {
		rows, err := e.runSidePlan(ctx, lang, "annotation conditions", meta.AnnotationConditions)
		if err != nil {
			return meta, err
		}
		for _, r := range rows {
			met[r.MetricName] = true
		}
	}
	var held []Annotation
	for _, a := range meta.Annotations {
		if a.Condition == "" || met[a.Condition] {
			held = append(held, Annotation{Err: a.Err})
		}
	}
	meta.Annotations = held
	meta.AnnotationConditions = nil
	return meta, nil
}

// Result is what Engine.Query / Engine.QueryPlan return on success.
type Result struct {
	// Samples is the row stream from ClickHouse decoded as
	// chclient.Sample. Handlers pivot it into the upstream wire
	// shape (Prom vector / matrix, Loki streams, Tempo trace
	// summaries).
	Samples []chclient.Sample
	// SQL is the parameterised ClickHouse SQL the engine emitted.
	// Surfaced for debug logging and the future
	// X-Cerberus-SQL-Length header.
	SQL string
	// Args is the positional argument list bound to SQL's `?`
	// placeholders.
	Args []any
	// Strategy is a free-form label for the execution path taken.
	// Empty today; reserved for future fallback-evaluator wiring.
	Strategy string
	// CHMillis is the wall-clock time spent in Client.Query, in
	// milliseconds. Replaces the per-handler chMillisCounter for
	// loki / tempo (prom keeps its middleware until the port).
	CHMillis int64
	// PlanNodeCount is the optimised plan's node count, surfaced
	// for the X-Cerberus-Plan-Nodes header.
	PlanNodeCount int
	// Headers is a bag of HTTP response headers the engine wants
	// the handler to stamp on the response — keeps the engine free
	// of http.ResponseWriter. Empty today; populated as the
	// per-head ports move the X-Cerberus-* headers off the
	// handlers.
	Headers map[string]string
	// Meta is the per-language Meta the adapter returned from
	// Parse (or that QueryPlan was called with), threaded through
	// so the handler-side response pivot can switch on it.
	Meta Meta
	// Inspected is the number of rows the engine pulled from ClickHouse
	// for this request — the size of the buffer a result-buffering
	// handler accumulates before it truncates / reshapes in Go. On the
	// eager path it equals len(Samples) (Client.Query drains the whole
	// result into the slice), the same quantity Tempo already reports as
	// SearchMetrics.InspectedTraces. It is the uniform per-response drain
	// counter the boundsdrain harness asserts stays O(output) as the
	// input axis scales; the streaming sibling lives on the cursor as
	// chclient.Cursor.Inspected (CursorResult carries the cursor, so the
	// caller reads the count off it after the drain).
	Inspected int64
}

// Query runs the full pipeline for an upstream query string: it asks
// the Lang adapter to parse + lower, then delegates to QueryPlan.
//
// Returns a wrapped error from each pipeline stage so callers can
// errors.Is / errors.As to classify (parse → bad-data, emit →
// internal, execute → bad-gateway, etc.).
func (e *Engine) Query(ctx context.Context, lang Lang, query string) (Result, error) {
	if lang == nil {
		return Result{}, stageError(StageSetup, errNilLang)
	}
	plan, meta, err := lang.Parse(ctx, query)
	if err != nil {
		return Result{}, stageError(StageParse, err)
	}
	return e.QueryPlan(ctx, lang, plan, meta)
}

// DryRun is the offline result of DryRunSQL: the parameterised ClickHouse SQL
// the pipeline would execute for a query, plus the optimized plan and Meta,
// WITHOUT running it.
type DryRun struct {
	// SQL is the parameterised ClickHouse SQL that Query would execute. It is
	// empty when emit failed (see the error DryRunSQL returned alongside it).
	SQL string
	// Args is the positional bind list for SQL's `?` placeholders.
	Args []any
	// Plan is the optimized plan the SQL was emitted from. It is populated even
	// when emit fails, so a caller can still inspect WHY (e.g. an unbounded
	// scan that the emit-time chokepoint rejected).
	Plan chplan.Node
	// Meta is the per-language semantic flags the adapter returned from Parse.
	Meta Meta
}

// DryRunSQL runs the read-side of the pipeline — parse, project, optimize,
// emit — and returns the ClickHouse SQL WITHOUT executing it. It reuses the
// exact stages QueryPlan runs before Execute, so the SQL is byte-identical to
// the main statement Query would send to ClickHouse. It runs no statement, so
// it shows neither a [Guard]'s statement nor a [Narrowing]'s probe, and it
// shows the main plan even where Query, its probe reading no row, would run
// the narrowing's plan instead. The optimizer pass, the subquery
// sample-budget gate, and the emit-time chokepoints all fire here just as they
// do on a live run, so an unbounded query returns their error rather than a
// misleadingly-clean preview.
//
// It exists so offline tooling (the migration preview) can show operators the
// SQL cerberus will run for a query without a ClickHouse connection — the
// Engine's Client is never touched. Solver routing is intentionally skipped:
// the dry run reports the standard emit, which is what executes under the
// default single-route mode.
func (e *Engine) DryRunSQL(ctx context.Context, lang Lang, query string) (DryRun, error) {
	if lang == nil {
		return DryRun{}, stageError(StageSetup, errNilLang)
	}
	ctx = withSchemaStrategies(ctx, lang)
	plan, meta, err := lang.Parse(ctx, query)
	if err != nil {
		return DryRun{}, stageError(StageParse, err)
	}
	dr := DryRun{Meta: meta}

	plan, err = lang.ProjectSamples(plan, meta)
	if err != nil {
		return dr, stageError(StageProjectSamples, err)
	}
	if !meta.IsTraceByID {
		plan = e.Optimizer.Run(ctx, plan)
	}
	// Record the optimized plan before the gate + emit, which may return early:
	// the plan is useful for offline inspection even when emit rejects it.
	dr.Plan = plan

	if err := requireSubquerySampleBudget(plan, e.MaxQuerySamples); err != nil {
		return dr, err
	}

	sql, args, _, err := emitForHead(ctx, lang, plan, e.DeltaPrefixLookback, e.DeltaPrefixReadEnabled, e.routeAResourceBounds(), e.RangeBucketGridNativeMaxRows, e.RangeBucketGridNativeMaxDensityUnits)
	if err != nil {
		return dr, stageError(StageEmit, err)
	}
	dr.SQL, dr.Args = sql, args
	return dr, nil
}

// QueryPlan runs the post-parse half of the pipeline for a plan the
// adapter built directly. The Tempo /traces/{id} path is the canonical
// caller: it hand-rolls a plan instead of running a TraceQL parser, so
// Engine.Query is skipped and QueryPlan is entered with
// Meta.IsTraceByID = true.
//
// IsTraceByID also short-circuits the optimizer pass — the row-by-id
// fetch has no rewrites worth running and skipping the pass keeps the
// trace flat (no `optimize` span on a probe that ought to be one
// SELECT against the spans table).
func (e *Engine) QueryPlan(ctx context.Context, lang Lang, plan chplan.Node, meta Meta) (Result, error) {
	if lang == nil {
		return Result{}, stageError(StageSetup, errNilLang)
	}
	if plan == nil {
		return Result{}, stageError(StageSetup, errNilPlan)
	}
	ctx = withSchemaStrategies(ctx, lang)

	// Inflight bookkeeping. Deferred decrement balances the counter
	// across panics, early returns, and context cancellations. Sibling
	// instrumentation lives on QueryPlanCursor so the streaming path
	// gets the same gauge bump.
	defer telemetry.ObserveQueryInflight(ctx, lang.Name())()

	// The cheaper plan, when the data lets it answer: before the guards,
	// which belong to whichever plan runs.
	plan, meta, err := e.narrow(ctx, lang, plan, meta)
	if err != nil {
		return Result{}, err
	}

	// Scalar-parameter value domains, before anything else touches the
	// main statement: a guard violation rejects the whole query, so
	// running the query first and discarding it would be wasted work and
	// would report the wrong thing on the way out.
	if err := e.runGuards(ctx, lang, meta); err != nil {
		return Result{}, err
	}
	meta, err = e.resolveAnnotations(ctx, lang, meta)
	if err != nil {
		return Result{}, err
	}

	// Wrap-projection. The adapter owns the per-language switch
	// (canonical vs. derived vs. structural-join shape); the engine
	// applies it unconditionally.
	plan, err = lang.ProjectSamples(plan, meta)
	if err != nil {
		return Result{}, stageError(StageProjectSamples, err)
	}

	// Optimize — unless the adapter signalled a fetch-by-id where
	// rewriting buys nothing. Each branch keeps the rest of the
	// pipeline identical.
	if !meta.IsTraceByID {
		optT := telemetry.ObserveStage(telemetry.StageOptimize, lang.Name())
		plan = e.Optimizer.Run(ctx, plan)
		optT.Done(ctx)
	}

	// Resource-bound gate: reject a subquery whose anchor grid alone busts the
	// per-query sample budget before any SQL is sent (GAP-2). Honest 422, never
	// an OOM.
	if err := requireSubquerySampleBudget(plan, e.MaxQuerySamples); err != nil {
		return Result{}, err
	}

	result, err := e.dispatchPlan(ctx, lang, meta, plan)
	if err != nil && nativeKernelFailed(err, plan) {
		return e.dispatchPlan(chclient.RenewDrainByteBudget(ctx, ctx), lang, meta, withoutNativeKernels(lang.Name(), plan, err))
	}
	return result, err
}

// dispatchPlan routes, emits and runs an optimized plan, and drains its result.
func (e *Engine) dispatchPlan(ctx context.Context, lang Lang, meta Meta, plan chplan.Node) (Result, error) {
	// Solver classification (DARK). When the Solver is wired it classifies
	// the optimized plan into a routing Decision between Optimizer.Run and
	// chsql.Emit. Under Mode=single routed is always false: the Decision is
	// read ONLY for the additive shadow header and EXECUTION CONTINUES ON
	// ROUTE A below, byte-unchanged. The routed branch (Mode=sharded /
	// test-only force) drains the Executor's composed cursor instead — it is
	// wired but dormant at the default config.
	decision, routed := e.classify(ctx, plan, lang)
	// See QueryPlanCursor's own call site for what this does (DARK when
	// PerRungAdmission is nil).
	decision, routed = e.refinePerRungAdmission(plan, decision, routed)
	if routed {
		return e.executeRouted(ctx, lang, meta, plan, decision)
	}

	// Emit.
	emitT := telemetry.ObserveStage(telemetry.StageEmit, lang.Name())
	sql, args, physicalScans, err := emitForHead(ctx, lang, plan, e.DeltaPrefixLookback, e.DeltaPrefixReadEnabled, e.routeAResourceBounds(), e.RangeBucketGridNativeMaxRows, e.RangeBucketGridNativeMaxDensityUnits)
	emitT.Done(ctx)
	if err != nil {
		return Result{}, stageError(StageEmit, err)
	}

	// Execute. The progress-context key matches the upstream QL so
	// the cerberus.clickhouse.{rows,bytes}_read histograms keep
	// their per-head labels.
	execT := telemetry.ObserveStage(telemetry.StageExecute, lang.Name())
	start := time.Now()
	execCtx, queryID := e.execContext(chclient.WithProgressFor(ctx, lang.Name()), plan, lang.Name(), decision)
	execCtx = chclient.WithDataShardFanoutMultiplier(execCtx, physicalScans)
	samples, err := e.Client.Query(execCtx, sql, args...)
	chMillis := time.Since(start).Milliseconds()
	execT.Done(ctx)
	if err != nil {
		err = wrapClassicHistogramMemoryLimit(err, plan)
		// The eager path drains the whole result inside Client.Query, so a
		// sample-budget 422 (or a breaker fast-fail) surfaces here. Stamp the
		// cerberus-side outcome onto the corpus before wrapping the error.
		e.observeOutcomeForErr(queryID, lang.Name(), plan, decision, err)
		e.logQueryFailure(lang.Name(), plan, decision, time.Since(start), queryID, err)
		return Result{}, stageError(StageExecute, err)
	}

	nodes := cerbtrace.CountNodes(plan)
	strategy := strategyFor(meta)
	headers := map[string]string{
		HeaderStrategy:  strategy,
		HeaderPlanNodes: strconv.Itoa(nodes),
		HeaderCHMillis:  strconv.FormatInt(chMillis, 10),
	}
	if v := routeDecisionValue(decision, false); v != "" {
		headers[HeaderRouteDecision] = v
	}
	return Result{
		Samples:       samples,
		SQL:           sql,
		Args:          args,
		Strategy:      strategy,
		CHMillis:      chMillis,
		PlanNodeCount: nodes,
		Headers:       headers,
		Meta:          meta,
		// Eager path: Client.Query drained the whole result into samples,
		// so the slice length IS the rows-from-CH drain count.
		Inspected: int64(len(samples)),
	}, nil
}

// classify runs the Solver over the optimized plan, gated on a non-nil
// Solver. It derives the solver.RequestMeta from the plan's OUTER grid
// carrier (solver.GridOf) plus the language name, then asks the Planner to
// classify. The returned Decision is nil (and routed false) when the Solver
// is off OR the head is not PromQL — both cases make the engine omit the
// shadow header and stay byte-identical to the pre-solver path.
//
// When e.ScanEstimateAdvisor and/or e.CardinalityProbeAdvisor are wired, OR
// e.PerRungAdmission and e.Actuals are BOTH wired (issue #2789's Hook 3,
// independent of either advisor — see perRungActualsHook below), AND the
// deployment routes in solver.ModeAuto, classify runs a first, no-estimate
// classification pass (pure, no I/O — see the Advise call sites' own
// comments on why redoing it is free) purely to hand each advisor (and Hook
// 3) a baseline Decision. Both advisors are threaded through the SAME
// rm.Estimate value — CardinalityProbeAdvisor.Advise folds
// its own result on top of whatever ScanEstimateAdvisor.Advise already
// produced (nil when that one is unwired or itself skipped) — so a shape
// needing both signals gets one merged solver.ScanEstimate, never two
// competing ones. Neither wired (the default) or a non-auto Mode skips this
// entirely — the single Classify call below is byte-identical to the
// pre-#2787 path.
func (e *Engine) classify(ctx context.Context, plan chplan.Node, lang Lang) (*solver.Decision, bool) {
	if e.Solver == nil {
		return nil, false
	}
	start, end, step := solver.GridOf(plan)
	rm := solver.RequestMeta{
		Lang:  lang.Name(),
		Start: start,
		End:   end,
		Step:  step,
	}
	// Issue #2789: the shape id is threaded onto RequestMeta unconditionally
	// whenever Actuals is wired (a pure, no-I/O plan walk — see
	// planShapeID's own doc), independent of Mode, so withGrid (planner.go)
	// carries it onto EVERY Decision this classify() call produces,
	// including a non-ModeAuto one. Nil Actuals (the default) leaves
	// rm.ShapeID at its zero value, exactly as before this field existed.
	if e.Actuals != nil {
		rm.ShapeID = planShapeID(plan)
	}
	// Hook 3 (below) needs a baseline classification pass exactly like the
	// two advisors do, so it is folded into the SAME gate — widened here to
	// admit "PerRungAdmission + Actuals wired, neither advisor is" as a
	// legitimate independent configuration (the two mechanisms are gated on
	// different knobs: ScanEstimateAdvisor/CardinalityProbeAdvisor on the
	// chopt feature set, PerRungAdmission/Actuals on
	// solver.Cfg.AdaptiveEnabled / CERBERUS_QUERY_ACTUALS_ENABLED).
	perRungActualsHook := e.PerRungAdmission != nil && e.Actuals != nil
	if (e.ScanEstimateAdvisor != nil || e.CardinalityProbeAdvisor != nil || perRungActualsHook) && e.Solver.Cfg.Mode == solver.ModeAuto {
		baseline, _ := e.Solver.Classify(plan, rm)
		if e.ScanEstimateAdvisor != nil {
			emit := func(ctx context.Context, lang Lang, plan chplan.Node) (string, []any, error) {
				sql, args, _, err := emitForHead(
					ctx, lang, plan,
					e.DeltaPrefixLookback, e.DeltaPrefixReadEnabled,
					e.routeAResourceBounds(),
					e.RangeBucketGridNativeMaxRows, e.RangeBucketGridNativeMaxDensityUnits,
				)
				return sql, args, err
			}
			rm.Estimate = e.ScanEstimateAdvisor.Advise(ctx, e.RouteMemo, plan, lang, baseline, emit)
		}
		if e.CardinalityProbeAdvisor != nil {
			rm.Estimate = e.CardinalityProbeAdvisor.Advise(ctx, e.RouteMemo, plan, baseline, rm.Estimate)
		}
		// Hook 1 (issue #2789): calibrate the advisory estimate against this
		// shape's OWN measured drift history before it ever reaches the K
		// clamp — a bounded correction (actuals.CalibrationFactor's own
		// [0.5, 2.0] clamp), never a new fitting loop. No-op (rm.Estimate
		// unchanged) whenever Actuals is nil, rm.Estimate is nil, or the
		// shape has not yet accumulated enough evidence.
		rm.Estimate = e.calibrateEstimate(rm.ShapeID, rm.Estimate)
		// Hook 3 (issue #2789): seed the per-rung admission learner from
		// this shape's OWN tracked actuals history — see
		// maybeSeedPerRungAdmissionFromActuals's own doc. No-op unless both
		// PerRungAdmission and Actuals are wired.
		e.maybeSeedPerRungAdmissionFromActuals(plan, rm.ShapeID, baseline)
	}
	return e.Solver.Classify(plan, rm)
}

// routeBExecCtx builds the ctx EVERY route-B dispatch hands to
// solver.Executor.Execute — the four of them: executeRouted, its streaming
// sibling executeRoutedCursor, the route-memo hit and the A->B retry. Two
// values ride it, and both are per-dispatch facts rather than ctx lineage, so
// this is derived from the arguments at the dispatch site rather than assumed
// to be already present on the caller's ctx (the retry paths run on a ctx the
// HANDLER supplies at drain time, which carries neither):
//
//   - the head's progress recorder, as route A's dispatch does; and
//   - the adapter's declared response shape, so the shard cursors the Executor
//     opens through internal/solver's own CursorQuerier get the SAME
//     defense-in-depth AND-gate dispatchRouteACursor gives route A (#1429):
//     chclient's columnar matrix decode confirms the caller INTENDS the matrix
//     shape on top of its structural name/type test (#1753).
//
// The Executor takes no ResponseShape parameter — ctx is the only channel —
// and stamping it here rather than inside internal/solver is what keeps the
// declaration a property of the adapter's Meta, exactly as on route A. It
// survives to each shard's QueryCursor by ordinary ctx nesting; internal/
// solver's response_shape_wiring_test.go pins that arrival.
//
// It also carries route A's per-plan ts-grid rule across to route B: a shard
// whose plan contains a node from the experimental timeSeries*ToGrid family
// needs `allow_experimental_time_series_aggregate_functions=1` exactly as a
// route-A statement does, and ClickHouse answers code 63 ("aggregate function
// ... is experimental and disabled by default") on every shard without it. The
// rule reads the DECISION's own shard plans rather than the pre-slice plan
// because those are the trees the Executor emits; they are re-anchored copies
// of the same spine, so the two agree, and reading what is emitted is what
// keeps them agreeing.
//
// This became reachable when RangeWindowGridNative entered the routable spine
// family (issue #2117). Before that every ts-grid-carrying plan was refused as
// not-sliceable — by the slice-invariance registry on the main spine and by the
// same registry inside walkScalarInterior for an Expr-embedded one — so no
// route-B dispatch could carry the family at all.
//
// It also carries the DELTA-temporality prefix-reconstruction lookback bound
// across to route B for the same byte-identical-to-route-A reason:
// solver.Executor's shards emit through engine.ChsqlEmitter, a stateless
// adapter with no Engine field to read e.DeltaPrefixLookback from (internal/
// solver cannot import internal/chsql — see ChsqlEmitter's doc), so without
// this the ctx a shard's chsql.Emit sees would carry no explicit value and
// silently fall back to chsql's own defaultDeltaPrefixLookback instead of
// the operator's configured CERBERUS_DELTA_PREFIX_LOOKBACK — still bounded,
// but not necessarily the SAME bound route A used for the un-sliced plan.
//
// The identical reasoning carries bounds — the CERBERUS_CH_*_MAX_ROWS
// overrides (issue #2667) — across to route B too: RangeWindow, RangeLWR
// and RangeBucketFanout are ALL registered slice-invariant
// (internal/chplan/sliceinvariant.go), so a routed shard's plan can
// genuinely contain any of the three nodes these bounds guard, and without
// this call a shard's ctx would silently fall back to chsql's own
// compiled-in defaults instead of the operator's configured override.
//
// rangeBucketGridNativeMaxRows / …MaxDensityUnits ride along for exactly the
// same reason, and became load-bearing when chplan.RangeBucketGridNative
// entered the routable spine family (#2677). Before that this function
// deliberately omitted them, because the node was refused at both slicing
// gates and no shard plan could contain it; now that it is registered
// slice-invariant and re-anchorable, a routed shard's plan genuinely does
// carry it, and each shard's guard must measure its own sub-grid against the
// OPERATOR's configured ceilings rather than silently falling back to chsql's
// compiled-in defaults. Threading them is also what makes the per-shard guard
// meaningful: the guard's cost model reads the anchors and raw rows of the
// plan it is emitted for, so on a shard it bounds that shard's real cost —
// which is the per-query-cap question route B exists to answer here.
//
// Every resource-bound ceiling this function threads to a shard is
// APPORTIONED to the shard's memory share, never threaded verbatim. The one
// rule, on both routes: a whole-query ceiling is calibrated against the
// configured cap, a statement runs under cap / its memory divisor, and its
// guard is the ceiling divided by that same divisor — D = DataShardCount for
// a route-A statement (Engine.routeAResourceBounds, the cap
// EffectiveMaxQueryMemoryBytes reports), kEff x D for a route-B shard
// (executor.go's perShardMemoryBytes). A statement that passes its guard
// then fits in the memory it actually runs under, and never dies on
// ClickHouse's code 241 for memory its guard already knew about — the
// "sailed past the guard and died on ClickHouse's own limit" mode
// #2677/#2681 closed for route A at D=1.
//
// kEff itself is not known here — solver.Executor computes it strictly
// AFTER the emit loop this ctx feeds (internal/solver cannot import
// internal/chsql to cross that boundary earlier) — so each guard divides by
// an UPPER bound on kEff x DataShardCount, which can only make it more
// conservative than the shard's real allowance, never less. Two upper
// bounds are in use, and which one a guard gets follows from whether the
// route memo escalates on it:
//
//   - The four FAN-OUT ceilings (apportionFanoutBounds, the same seam route
//     A divides by D through: RangeBucketFanoutMaxRows,
//     RangeLWRFanoutMaxRows, RateWindowFanoutMaxRows,
//     RangeBucketFanoutFoldCostMaxUnits) divide by
//     shardMemoryDivisor = min(K, Parallel, gate/2) x DataShardCount
//     (solver.Executor.ShardMemoryDivisor), the tightest bound the emit seam
//     can know. These guards ARE the A->B escalation
//     (timeSliceableResourceBoundMessages): a route-A rejection at
//     rows in (R/D, K x R/D] splits into shards of rows/K, and the shard
//     guard R/divisor admits exactly the shards whose rows fit their share —
//     rows <= K x R/divisor. That rescue window is non-empty whenever
//     K > kEff (the default Parallel=3 against K=8: rows in (R/D, 2.67R/D]),
//     and it is the window the guard can keep; dividing by K instead
//     (rows/K against R/(K x D), the inequality route A already failed)
//     would empty it and make every escalation a dispatch spent to fail
//     again.
//   - The two RangeBucketGridNative ceilings
//     (apportionRangeBucketGridNativeBounds, issue #2705) divide by
//     decision.K, which is >= kEff and so is also safe. Those guards are
//     deliberately NOT escalated on (timeSliceableResourceBoundMessages'
//     own doc, cerberus issues #3165/#3184): route B is not an escape valve
//     for a `groups`-dominated classic histogram, so the coarser proxy
//     costs nothing there and keeps the verdict K-invariant.
//
// Resolved via chsql's Resolve… family BEFORE dividing, not divided raw: a
// caller's 0 means "no override, use chsql's compiled-in default" (see those
// constants' own doc), not "unlimited" — unlike the memory cap's genuine
// unlimited-at-0 sentinel (executor.go's own comment), so dividing 0 here
// would silently ask the With… setters to fall back to the FULL,
// un-apportioned default instead of an apportioned one.
func routeBExecCtx(
	ctx context.Context, langName, responseShape string, decision *solver.Decision,
	plan chplan.Node, memCap int64, rules SettingsRules,
	deltaPrefixLookback time.Duration, deltaPrefixReadEnabled bool,
	bounds ResourceBoundOverrides, shardMemoryDivisor int64,
	rangeBucketGridNativeMaxRows, rangeBucketGridNativeMaxDensityUnits int64,
	actualsTracker *actuals.Tracker,
) context.Context {
	// The request's chsql.SchemaStrategies are already on ctx: every caller
	// derives it from the ctx an entry point stamped (withSchemaStrategies),
	// so a shard — emitted through ChsqlEmitter, which never sees a Lang —
	// renders under exactly what route A would for the same plan.
	ctx = chclient.WithResponseShape(chclient.WithProgressFor(ctx, langName), responseShape)
	// Issue #2789: tag this route-B dispatch for actuals capture — see
	// applyActualsCapture's own doc. Threaded here (rather than assumed
	// already on ctx) because route B is the SAME funnel every
	// non-baseline dispatch site shares (this function's own doc: "the
	// four of them: executeRouted, ... the route-memo hit and the A->B
	// retry"), so wiring it here covers all four in one place.
	ctx = applyActualsCapture(ctx, actualsTracker, decision)
	// Spill / memory-bound parity with route A's execContext above: every
	// threshold there is sized from the cap the statement runs under, so
	// here they are sized from the PER-SHARD cap — the route-A cap
	// apportioned by decision.K, the same never-looser-than-kEff argument
	// the RangeBucketGridNative bounds at the bottom of this function rest
	// on. A shard's real max_memory_usage is cap/(kEff x DataShardCount) and
	// K >= kEff, so cap/K is at or BELOW it: the threshold can only end up a
	// smaller fraction of the shard's real limit, never at or past it, which
	// is the direction that keeps a spill firing before ClickHouse aborts.
	// Under admission pressure (kEff < K) it fires earlier than route A's
	// would — conservative, and the same trade the RangeBucketGridNative
	// bounds already accept. Without
	// this a shard ran under an apportioned max_memory_usage with NO spill
	// threshold at all, so a heavy GROUP BY / sort / join that route A
	// would have spilled-and-completed aborted the shard with
	// MEMORY_LIMIT_EXCEEDED — the exact availability class spill.go's doc
	// says the thresholds exist to close, reopened for route B.
	shardMemCap := apportionShardMemoryCap(memCap, decisionK(decision))
	// The SAME list route A's execContext applies, sized from the per-shard
	// cap instead of the whole-query one — one shared function, so a bound or
	// rule added for route A reaches route B by construction rather than by a
	// reviewer noticing the second list. This is also what finally gives a
	// routed query SettingsRules.apply (workload, log_comment shape id, result
	// cache, aggregation-in-order): route B carried none of them before
	// cerberus issue #3184, while observeRoutedQuery recorded enabledOpts()
	// for its corpus row regardless.
	f := inspectPlanShape(plan, rules.Traces.TraceIDColumn)
	f.planLanguage = langName
	ctx = applySharedQuerySettings(ctx, f, shardMemCap, rules)
	if decisionHasTSGridNative(decision) {
		ctx = chclient.WithTSGridSetting(ctx)
	}
	ctx = chsql.WithDeltaPrefixLookback(ctx, deltaPrefixLookback)
	// Threaded across to route B for the same byte-identical-to-route-A
	// reason DeltaPrefixLookback is above — see Engine.DeltaPrefixReadEnabled's
	// doc and emitForHead's matching call.
	ctx = chsql.WithDeltaPrefixReadEnabled(ctx, deltaPrefixReadEnabled)
	ctx = applyResourceBoundOverrides(ctx, apportionFanoutBounds(bounds, shardMemoryDivisor))
	apportionedRows, apportionedDensityUnits := apportionRangeBucketGridNativeBounds(
		rangeBucketGridNativeMaxRows, rangeBucketGridNativeMaxDensityUnits, decisionK(decision),
	)
	ctx = chsql.WithRangeBucketGridNativeMaxRows(ctx, apportionedRows)
	ctx = chsql.WithRangeBucketGridNativeMaxDensityUnits(ctx, apportionedDensityUnits)
	return ctx
}

// apportionShardMemoryCap divides the route-A memory cap by k for one
// route-B shard's spill sizing (routeBExecCtx). 0 is the no-cap sentinel
// every spill helper reads as "use the absolute default threshold"
// (spillThreshold's doc), so a no-cap input must stay 0 rather than become
// the 1-byte floor chclient.ApportionMemoryBytes clamps to. A CONFIGURED cap
// never returns 0 (see the floor below), so the sentinel means only what it
// says: nobody configured a cap.
func apportionShardMemoryCap(memCap, k int64) int64 {
	if memCap <= 0 {
		return 0
	}
	// Floored at 1 rather than left to integer division: a configured cap
	// below K bytes would divide to 0, which every spill helper reads back as
	// the NO-CAP sentinel and answers with its absolute default threshold —
	// a bound orders of magnitude above the limit the shard actually runs
	// under, the exact inversion this apportionment exists to prevent. Only
	// reachable from an absurd configuration, and 1 byte is the honest floor
	// for one: it spills immediately rather than pretending there is no cap.
	if v := memCap / k; v > 0 {
		return v
	}
	return 1
}

// decisionK is decision.K, defensively floored to 1 — routeBExecCtx is only
// ever reached on an already-routed Decision (K >= 2 by construction, see
// solver.Planner.classify), but a nil-or-zero-K Decision must not become a
// division by zero here.
func decisionK(decision *solver.Decision) int64 {
	if decision == nil || decision.K < 1 {
		return 1
	}
	return int64(decision.K)
}

// shardMemoryDivisor is the factor every fan-out ceiling threaded to a
// route-B shard is divided by (routeBExecCtx, apportionFanoutBounds): the
// Executor's ShardMemoryDivisor for decision's K — min(K, Parallel, gate/2)
// x DataShardCount, the upper bound on kEff x DataShardCount the emit seam
// can know. Only reached from the four routed dispatch sites, each of which
// hands the ctx straight to e.Solver.Executor.Execute, so the Executor is
// non-nil here by the same construction.
func (e *Engine) shardMemoryDivisor(decision *solver.Decision) int64 {
	return e.Solver.Executor.ShardMemoryDivisor(int(decisionK(decision)))
}

// apportionBound divides a RESOLVED whole-query ceiling by divisor, flooring
// at 1 so a pathological divisor > ceiling configuration stamps a real (if
// tiny) bound rather than 0 — which chsql's ctx readers and emitter
// accessors would read back as "absent, use the un-apportioned default",
// the opposite of what apportioning means. Shared by
// apportionRangeBucketGridNativeBounds and apportionFanoutBounds so the two
// carry one floor.
func apportionBound(resolved, divisor int64) int64 {
	if v := resolved / divisor; v > 0 {
		return v
	}
	return 1
}

// apportionRangeBucketGridNativeBounds divides the resolved (override-or-
// default, see chsql.ResolveRangeBucketGridNativeMaxRows's own doc)
// whole-query RangeBucketGridNative ceilings by k (apportionBound).
func apportionRangeBucketGridNativeBounds(rows, densityUnits, k int64) (int64, int64) {
	return apportionBound(chsql.ResolveRangeBucketGridNativeMaxRows(rows), k),
		apportionBound(chsql.ResolveRangeBucketGridNativeMaxDensityUnits(densityUnits), k)
}

// decisionHasTSGridNative reports whether ANY shard plan of decision carries a
// node from the experimental timeSeries*ToGrid family. One shard is enough: the
// setting rides the shared dispatch ctx, and every shard of a routed plan is a
// re-anchored copy of the same spine, so the family is present in all of them or
// in none.
func decisionHasTSGridNative(decision *solver.Decision) bool {
	if decision == nil {
		return false
	}
	for _, s := range decision.Slices {
		if planHasTSGridNative(s.Plan) {
			return true
		}
	}
	return false
}

// executeRouted runs the dormant route-B path: it dispatches the K shard
// cursors through the Solver's Executor and drains the composed cursor into
// the eager Result slice. It is NEVER reached under Mode=single (classify
// returns routed=false there); it is wired so flipping to routed mode is a
// config change. A nil Executor on a routed Decision is a wiring bug — fail closed
// to an error rather than panic.
func (e *Engine) executeRouted(
	ctx context.Context,
	lang Lang,
	meta Meta,
	plan chplan.Node,
	decision *solver.Decision,
) (Result, error) {
	if e.Solver == nil || e.Solver.Executor == nil {
		return Result{}, stageError(StageSetup, errNoSolverExecutor)
	}
	execT := telemetry.ObserveStage(telemetry.StageExecute, lang.Name())
	start := time.Now()
	cursor, info, err := e.Solver.Executor.Execute(
		routeBExecCtx(
			ctx, lang.Name(), meta.ResponseShape, decision, plan, e.queryMemoryCap(), e.settings(),
			e.DeltaPrefixLookback, e.DeltaPrefixReadEnabled,
			e.resourceBoundOverrides(), e.shardMemoryDivisor(decision),
			e.RangeBucketGridNativeMaxRows, e.RangeBucketGridNativeMaxDensityUnits, e.Actuals,
		), lang.Name(), decision, chclient.SampleBudgetFromContext(ctx),
	)
	if err != nil {
		err = wrapClassicHistogramMemoryLimit(err, plan)
		execT.Done(ctx)
		// Same stamping route A's eager path does at its own dispatch
		// failure (cerberus issue #3184): a breaker rejection or a
		// memory-cap 241 that kills the fan-out before any shard opens is a
		// cerberus-side outcome, and without this the corpus never learns
		// it — the row is left to be joined from query_log, which for a
		// dispatch that never ran has nothing to join. No query id exists
		// yet at this site, which observeOutcomeForErr handles: the
		// decision-only rejection rows it writes carry the routing read-out
		// rather than a join key.
		e.observeOutcomeForErr("", lang.Name(), plan, decision, err)
		e.logQueryFailure(lang.Name(), plan, decision, time.Since(start), "", err)
		return Result{}, stageError(StageSolverExecute, err)
	}
	// Record the fan-out at its dispatch seam, symmetrically with route A's
	// execContext: the shards are running, so the corpus row is registered
	// before the drain rather than after (a drain that never finishes would
	// otherwise lose the observation entirely).
	e.observeRoutedQuery(info, plan, lang.Name(), decision)
	defer func() { _ = cursor.Close() }()

	var samples []chclient.Sample
	for cursor.Next() {
		samples = append(samples, cursor.Sample())
	}
	if cerr := wrapClassicHistogramMemoryLimit(cursor.Err(), plan); cerr != nil {
		execT.Done(ctx)
		// The route-B eager path drains inside this function, so this is the
		// ONLY site that can stamp a drain outcome for it — the streaming
		// sibling gets its stamp from the handler via ObserveDrainOutcome,
		// and route A's eager path from engine.go's own Client.Query branch.
		// Without it a routed drain that hit a sample budget, a byte budget,
		// an OOM or an open breaker was never recorded and the corpus kept
		// it as an "ok"-by-join, biasing every calibration that keys on
		// exit_status by route (cerberus issue #3184).
		e.observeOutcomeForErr(routedQueryID(info), lang.Name(), plan, decision, cerr)
		e.logQueryFailure(lang.Name(), plan, decision, time.Since(start), routedQueryID(info), cerr)
		return Result{}, stageError(StageSolverDrain, cerr)
	}
	// Eager path drains synchronously above, so — unlike the cursor path,
	// which needs perRungObservingCursor — the clean-drain row count is
	// already in hand here. See per_rung_admission.go.
	if e.PerRungAdmission != nil && decision.PerRungPredictive {
		e.PerRungAdmission.Observe(perRungAdmissionKey(plan, decision), int64(len(samples)), int64(decision.NAnchors))
	}
	chMillis := time.Since(start).Milliseconds()
	execT.Done(ctx)

	nodes := cerbtrace.CountNodes(plan)
	strategy := strategyFor(meta)
	sql, args := routedSQLArgs(info)
	headers := map[string]string{
		HeaderStrategy:  strategy,
		HeaderPlanNodes: strconv.Itoa(nodes),
		HeaderCHMillis:  strconv.FormatInt(chMillis, 10),
	}
	if v := routeDecisionValue(decision, true); v != "" {
		headers[HeaderRouteDecision] = v
	}
	return Result{
		Samples:       samples,
		SQL:           sql,
		Args:          args,
		Strategy:      strategy,
		CHMillis:      chMillis,
		PlanNodeCount: nodes,
		Headers:       headers,
		Meta:          meta,
		// Routed eager path drained the composed shard cursor into samples,
		// so the slice length is the rows-from-CH drain count (equal to the
		// cursor's Inspected/emitted).
		Inspected: int64(len(samples)),
	}, nil
}

// routedSQLArgs surfaces the FIRST shard's SQL + args on the Result for
// debug logging parity with route A (which carries the single emitted SQL).
// The full per-shard list lives on the ExecInfo the tracing path reads; the
// eager Result keeps the single-string contract its callers expect.
func routedSQLArgs(info *solver.ExecInfo) (string, []any) {
	if info == nil || len(info.SQLs) == 0 {
		return "", nil
	}
	return info.SQLs[0], info.ShardArgs[0]
}

// CursorResult is what Engine.QueryCursor / QueryPlanCursor return on
// success. Mirrors Result but carries a chclient.Cursor instead of a
// []chclient.Sample slice — the caller drives row consumption and is
// responsible for cursor.Close(). CHMillis is intentionally absent
// because the execute stage's wall-clock isn't known until the caller
// drains the cursor; the chclient.Cursor implementation closes its own
// `execute` span on Close, so timing instrumentation stays consistent.
type CursorResult struct {
	Cursor        chclient.Cursor
	SQL           string
	Args          []any
	Strategy      string
	PlanNodeCount int
	Headers       map[string]string
	Meta          Meta
	// QueryID is this cursor's corpus-record key. It is the dispatch query_id
	// for route A and one shard query_id for route B; the reconciler indexes all
	// of a routed query's shard ids onto its one logical record. The handler
	// passes it to ObserveDrainOutcome so a sample-budget 422 surfacing during
	// the drain is stamped onto that record. Empty when the dispatch carried no
	// trace id (un-instrumented caller) or when the corpus is off.
	QueryID string

	// Retry is the failure-driven route memo's A->B retry hook (docs
	// §"Failure-driven route memo"). Nil unless Engine.RouteMemo is wired AND
	// this CursorResult's dispatch went through route A AND was structurally
	// eligible for route B — a nil Retry is the ordinary "this mechanism does
	// not apply here" case, not an error.
	//
	// The DRAIN happens in the caller (the handler owns cursor.Next() /
	// cursor.Err()), so a resource-exhaustion failure surfacing mid-drain is
	// necessarily discovered outside this package — Retry is how the engine
	// still gets to classify it and decide whether to dispatch route B,
	// without the handler needing to know anything about routes, keys, or
	// the memo itself. On drainErr classifying as a genuine resource
	// failure AND every other gate passing (eligibility, freshness, breaker,
	// corroboration), Retry dispatches route B and returns a FRESH
	// CursorResult for the caller to drain instead; retried=false means "keep
	// using drainErr", the safe default.
	//
	// It is also how a native kernel's failure mid-drain is answered with the
	// generated SQL (withNativeKernelRetry), so a dispatch whose plan calls a
	// kernel always carries one. The caller honours the fresh CursorResult's
	// own Retry too. The chain ends: the memo retries once per plan, and the
	// generated SQL calls no kernel.
	//
	// The caller MUST release ownership of the ORIGINAL cursor (Close it)
	// before calling Retry, and must drop any partial result it accumulated
	// from draining the original cursor before beginning to drain the new
	// one — Retry itself does neither, since both are properties of
	// whatever the caller was accumulating into, not of the cursor.
	Retry func(ctx context.Context, drainErr error) (CursorResult, bool)

	// ObserveDrainOutcome is the failure-driven route memo's UNCONDITIONAL
	// bookkeeping hook — distinct from Retry, which fires ONLY on a drain
	// failure and offers an alternate cursor. This Cursor came from route
	// B's very first probe for its Key (Retry's own A->B retry path): a
	// CLEAN drain is what creates the memo's positive verdict in the first
	// place (there is no pre-existing verdict here to fall back on if the
	// caller skips this), so the caller MUST call this exactly once with the
	// drain error (nil on a clean finish) whenever it is non-nil — silently
	// skipping it leaves the Key permanently unlearned no matter how many
	// times route A goes on failing it. Nil whenever it does not apply
	// (RouteMemo unset, or this Cursor did not come from a first-time
	// probe).
	ObserveDrainOutcome func(drainErr error)
}

// QueryCursor runs the full pipeline through emit, then opens a
// streaming cursor against the emitted SQL instead of draining rows
// into a slice. Caller MUST defer Cursor.Close() on the returned
// CursorResult on the happy path. The handler-side /query_range
// matrix pivot is the canonical consumer.
//
// Errors: returns ErrNoCursorQuerier when Engine.Client doesn't
// implement CursorQuerier (configuration mistake); otherwise the
// per-stage wrapped errors mirror Query.
func (e *Engine) QueryCursor(ctx context.Context, lang Lang, query string) (CursorResult, error) {
	if lang == nil {
		return CursorResult{}, stageError(StageSetup, errNilLang)
	}
	plan, meta, err := lang.Parse(ctx, query)
	if err != nil {
		return CursorResult{}, stageError(StageParse, err)
	}
	return e.QueryPlanCursor(ctx, lang, plan, meta)
}

// QueryPlanCursor is the streaming sibling of QueryPlan. Same wrap +
// optimize + emit pipeline; opens a cursor instead of executing
// eagerly. The IsTraceByID short-circuit (skip optimizer) applies
// identically.
func (e *Engine) QueryPlanCursor(ctx context.Context, lang Lang, plan chplan.Node, meta Meta) (CursorResult, error) {
	if lang == nil {
		return CursorResult{}, stageError(StageSetup, errNilLang)
	}
	if plan == nil {
		return CursorResult{}, stageError(StageSetup, errNilPlan)
	}
	ctx = withSchemaStrategies(ctx, lang)

	// Inflight bookkeeping — symmetrical with QueryPlan so the gauge
	// covers both the eager and streaming pipelines. Cursor consumers
	// hold the gauge for the duration of the engine call only (until
	// QueryPlanCursor returns); the cursor's subsequent drain isn't
	// "in engine" anymore and shouldn't double-count.
	defer telemetry.ObserveQueryInflight(ctx, lang.Name())()

	// The narrowing and the scalar-parameter value domains — symmetrical
	// with QueryPlan, so the streaming path runs and rejects exactly what
	// the eager path does.
	plan, meta, err := e.narrow(ctx, lang, plan, meta)
	if err != nil {
		return CursorResult{}, err
	}
	if err := e.runGuards(ctx, lang, meta); err != nil {
		return CursorResult{}, err
	}
	meta, err = e.resolveAnnotations(ctx, lang, meta)
	if err != nil {
		return CursorResult{}, err
	}

	plan, err = lang.ProjectSamples(plan, meta)
	if err != nil {
		return CursorResult{}, stageError(StageProjectSamples, err)
	}
	if !meta.IsTraceByID {
		optT := telemetry.ObserveStage(telemetry.StageOptimize, lang.Name())
		plan = e.Optimizer.Run(ctx, plan)
		optT.Done(ctx)
	}

	// Resource-bound gate (symmetrical with QueryPlan): reject a subquery whose
	// anchor grid alone busts the per-query sample budget before any SQL is sent.
	if err := requireSubquerySampleBudget(plan, e.MaxQuerySamples); err != nil {
		return CursorResult{}, err
	}

	return e.openPlanCursor(ctx, lang, meta, plan)
}

// dispatchPlanCursor routes and emits an optimized plan and opens the cursor
// over its result: dispatchPlan's streaming sibling.
func (e *Engine) dispatchPlanCursor(ctx context.Context, lang Lang, meta Meta, plan chplan.Node) (CursorResult, error) {
	strategies, _ := chsql.SchemaStrategiesFromContext(ctx)

	// Solver classification (DARK) — symmetrical with QueryPlan. Under
	// Mode=single routed is always false and the streaming path below is
	// byte-unchanged; the Decision is read only for the additive shadow
	// header. The routed branch returns the Executor's composed cursor
	// instead — wired but dormant at the default config.
	decision, routed := e.classify(ctx, plan, lang)
	// Evidence-based refinement of the per-rung predictive bypass (DARK —
	// nil PerRungAdmission is a no-op, byte-unchanged below). Only ever
	// downgrades a PerRungPredictive route to route A; every other route or
	// non-route passes through untouched. See per_rung_admission.go.
	decision, routed = e.refinePerRungAdmission(plan, decision, routed)
	if routed {
		return e.executeRoutedCursor(ctx, lang, meta, plan, decision)
	}

	// Failure-driven route memo (DARK — nil RouteMemo is a no-op, byte-
	// unchanged below). A live PreferB verdict routes B directly, subject
	// to every gate re-checked at THIS call; any route-B failure here falls
	// back to the ordinary route-A dispatch below exactly as if this had
	// never run (Major-2's symmetric fallback).
	budget := chclient.SampleBudgetFromContext(ctx)
	if cur, info, usedDecision, key, ok := e.tryRouteMemoHit(ctx, lang.Name(), meta.ResponseShape, plan, decision, budget); ok {
		result := e.buildRoutedCursorResult(meta, plan, lang.Name(), usedDecision, cur, info, "memo-hit")
		// See routeMemoHitObserveDrainOutcome's own doc: issue #3035's
		// sampling-bias fix, unlike Retry below (which only ever fires on a
		// drain FAILURE) this hook is called UNCONDITIONALLY, so a memo-hit's
		// clean drain is what feeds the magnitude EMA the most of any single
		// route-B call site.
		result.ObserveDrainOutcome = routeMemoHitObserveDrainOutcome(e.RouteMemo, key, cur)
		result.Retry = func(retryCtx context.Context, drainErr error) (CursorResult, bool) {
			// retryCtx is the drain's, not the one this request entered
			// with, so the request's strategies are stamped on it again.
			retryCtx = chsql.WithSchemaStrategies(retryCtx, strategies)
			// The verdict already existed before this dispatch (that is
			// what made it a memo-hit); a clean drain needed no
			// re-confirmation, but this closure only ever runs when the
			// drain FAILED, so report that failure now rather than waiting
			// for the entry to age out on its own TTL clock.
			e.RouteMemo.Observe(key, routememo.RouteB, classifyRouteOutcome(routememo.RouteB, drainErr))
			// The memo chose B on B's own past recommendation, not on
			// evidence about THIS request — fall back to the ordinary,
			// always-safe route-A dispatch, memo bypassed entirely (no
			// further retry chaining: an open failure here just surfaces
			// as "no retry available", not a second retry attempt).
			fallback, ferr := e.dispatchRouteACursor(retryCtx, lang, meta, plan, decision)
			if ferr != nil || fallback.openErr != nil {
				return CursorResult{}, false
			}
			return fallback.CursorResult, true
		}
		return result, nil
	}

	dispatchStart := time.Now()
	result, err := e.dispatchRouteACursor(ctx, lang, meta, plan, decision)
	if err != nil {
		return CursorResult{}, err
	}

	if err := result.openErr; err != nil {
		// Open-time failure (e.g. a breaker fast-fail, or a 241 on the
		// first block) — try the A->B retry before giving up. On success
		// this returns a routed CursorResult from route B instead; on
		// failure (including "retry does not apply here") the original
		// route-A error is what surfaces, unchanged.
		if cur, info, usedDecision, observeFn, retried := e.retryOnRouteAResourceFailure(
			ctx, lang.Name(), meta.ResponseShape, plan, decision, budget, err, time.Since(dispatchStart),
		); retried {
			retryResult := e.buildRoutedCursorResult(meta, plan, lang.Name(), usedDecision, cur, info, "retry")
			retryResult.ObserveDrainOutcome = observeFn
			return retryResult, nil
		}
		// The sample-budget 422 instead surfaces later during the handler's
		// drain via ObserveDrainOutcome. Stamp any cerberus-side open-time
		// outcome here. The A->B retry above declined (or wasn't eligible),
		// so this request will not get a clean answer — log it now rather
		// than at the retry site, where it would double-count a failure the
		// retry went on to recover from.
		e.observeOutcomeForErr(result.queryID, lang.Name(), plan, decision, err)
		e.logQueryFailure(lang.Name(), plan, decision, time.Since(dispatchStart), result.queryID, err)
		return CursorResult{}, stageError(StageExecute, err)
	}

	// Attach the drain-failure retry hook only when the memo mechanism is
	// active AND this dispatch could plausibly need it (a nil seed decision
	// means the head isn't PromQL / Solver is off, in which case
	// retryOnRouteAResourceFailure's own guards would refuse anyway — the
	// nil check here just avoids handing the caller a closure that always
	// declines).
	if e.routeMemoActive() && decision != nil {
		result.Retry = func(retryCtx context.Context, drainErr error) (CursorResult, bool) {
			// retryCtx is the drain's, not the one this request entered
			// with, so the request's strategies are stamped on it again.
			retryCtx = chsql.WithSchemaStrategies(retryCtx, strategies)
			// dispatchStart is captured, so elapsed spans the open AND the
			// drain — the full wall time this route-A attempt cost before the
			// caller saw drainErr, which is what the cancellation floor reads.
			cur, info, usedDecision, observeFn, retried := e.retryOnRouteAResourceFailure(
				retryCtx, lang.Name(), meta.ResponseShape, plan, decision, budget, drainErr, time.Since(dispatchStart),
			)
			if !retried {
				return CursorResult{}, false
			}
			retryResult := e.buildRoutedCursorResult(meta, plan, lang.Name(), usedDecision, cur, info, "retry")
			retryResult.ObserveDrainOutcome = observeFn
			return retryResult, true
		}
	}
	return result.CursorResult, nil
}

// routeACursorAttempt wraps the ordinary (non-memo) route-A cursor dispatch:
// either a genuine CursorResult (openErr nil), or — when the OPEN itself
// failed — the empty CursorResult plus openErr and queryID, so the caller
// can still classify/retry/stamp the open-time failure without
// dispatchRouteACursor needing to know anything about the route memo.
type routeACursorAttempt struct {
	CursorResult
	openErr error
	queryID string
}

// dispatchRouteACursor is the ordinary, always-safe route-A cursor dispatch
// — emit, open. Factored out of QueryPlanCursor so both the normal path AND
// the failure-driven route memo's memo-hit fallback (route B failed mid-
// drain -> fall back to plain route A, memo bypassed) can share it, rather
// than risk the two drifting apart.
func (e *Engine) dispatchRouteACursor(
	ctx context.Context,
	lang Lang,
	meta Meta,
	plan chplan.Node,
	decision *solver.Decision,
) (routeACursorAttempt, error) {
	cq, ok := e.Client.(CursorQuerier)
	if !ok {
		return routeACursorAttempt{}, stageError(StageSetup, errNoCursorQuerier)
	}

	emitT := telemetry.ObserveStage(telemetry.StageEmit, lang.Name())
	sql, args, physicalScans, err := emitForHead(ctx, lang, plan, e.DeltaPrefixLookback, e.DeltaPrefixReadEnabled, e.routeAResourceBounds(), e.RangeBucketGridNativeMaxRows, e.RangeBucketGridNativeMaxDensityUnits)
	emitT.Done(ctx)
	if err != nil {
		return routeACursorAttempt{}, stageError(StageEmit, err)
	}

	execT := telemetry.ObserveStage(telemetry.StageExecute, lang.Name())
	execCtx, queryID := e.execContext(chclient.WithProgressFor(ctx, lang.Name()), plan, lang.Name(), decision)
	execCtx = chclient.WithDataShardFanoutMultiplier(execCtx, physicalScans)
	// Thread the adapter's declared response shape onto the execute ctx so
	// chclient's columnar matrix decode can confirm (defense-in-depth, on top
	// of its own structural name/type check) that this query really is the
	// matrix projection before it engages — see chclient.ResponseShapeMatrix
	// (#1429). meta.ResponseShape is "" for adapters that haven't opted in,
	// which chclient treats as "unknown, defer to the structural check
	// alone" — byte-unchanged behaviour for those callers.
	execCtx = chclient.WithResponseShape(execCtx, meta.ResponseShape)
	cursor, err := cq.QueryCursor(execCtx, sql, args...)
	execT.Done(ctx)
	if err != nil {
		return routeACursorAttempt{openErr: wrapClassicHistogramMemoryLimit(err, plan), queryID: queryID}, nil
	}
	cursor = wrapClassicHistogramCursor(cursor, plan)

	nodes := cerbtrace.CountNodes(plan)
	strategy := strategyFor(meta)
	headers := map[string]string{
		HeaderStrategy:  strategy,
		HeaderPlanNodes: strconv.Itoa(nodes),
		// CH-Millis is omitted on the cursor path — wall-clock for
		// the execute stage isn't known until the caller drains
		// the cursor + Close()s it. Streaming consumers that want
		// per-request CH timing should plug into the
		// cerberus.clickhouse.* histograms instead.
	}
	if v := routeDecisionValue(decision, false); v != "" {
		headers[HeaderRouteDecision] = v
	}
	return routeACursorAttempt{
		CursorResult: CursorResult{
			Cursor:        cursor,
			SQL:           sql,
			Args:          args,
			Strategy:      strategy,
			PlanNodeCount: nodes,
			Headers:       headers,
			Meta:          meta,
			QueryID:       queryID,
		},
	}, nil
}

// buildRoutedCursorResult composes the CursorResult for a cursor obtained
// via the Solver's Executor — shared by the failure-driven route memo's
// memo-hit and its two retry dispatch sites, so header and strategy
// construction cannot drift between the three. via is a short label folded
// into the shadow header's decision-reason position ("memo-hit" / "retry")
// distinguishing a memo-driven route from an ordinary threshold-triggered one;
// it never appears on the ordinary executeRoutedCursor path, which builds its
// own headers from its decision's real Reason (ReasonRouted) via
// routeDecisionValue.
//
// It is also the single corpus dispatch seam for those three route-B sites, so
// none of them can be added or moved without the routed observation coming
// along — and, because executeRoutedCursor observes for itself and never calls
// here, no routed dispatch is ever recorded twice. The corpus records the
// DECISION's own Reason (ReasonRouted: the memo re-derives its decision through
// the Planner), never via — decision_reason carries the classifier's vocabulary
// and "route B iff reason=routed" is a pinned corpus invariant, so via stays a
// response-header detail.
func (e *Engine) buildRoutedCursorResult(
	meta Meta,
	plan chplan.Node,
	language string,
	decision *solver.Decision,
	cursor chclient.Cursor,
	info *solver.ExecInfo,
	via string,
) CursorResult {
	e.observeRoutedQuery(info, plan, language, decision)
	nodes := cerbtrace.CountNodes(plan)
	strategy := strategyFor(meta)
	sql, args := routedSQLArgs(info)
	headers := map[string]string{
		HeaderStrategy:  strategy,
		HeaderPlanNodes: strconv.Itoa(nodes),
	}
	headers[HeaderRouteDecision] = solver.StrategyShardedTimeslice + ";k=" + strconv.Itoa(decision.K) + ";reason=" + via
	return CursorResult{
		Cursor:        wrapClassicHistogramCursor(cursor, plan),
		SQL:           sql,
		Args:          args,
		Strategy:      strategy,
		PlanNodeCount: nodes,
		Headers:       headers,
		Meta:          meta,
		QueryID:       routedQueryID(info),
	}
}

// routedQueryID selects a shard join key for a logical route-B record. The
// reconciler indexes every shard id onto that one record, so one non-empty id
// is sufficient to stamp a terminal drain outcome onto the whole fan-out.
func routedQueryID(info *solver.ExecInfo) string {
	if info == nil {
		return ""
	}
	for _, id := range info.ShardQueryIDs {
		if id != "" {
			return id
		}
	}
	return ""
}

// ObserveDrainOutcome stamps a CERBERUS-side terminal outcome that surfaced
// while the handler drained a cursor onto the corpus record for queryID, and
// — independently of whether the corpus is even enabled — logs the failure
// (see logQueryFailure). It is the cursor-path sibling of the eager path's
// in-engine observeOutcomeForErr: the drain happens in the handler, so the
// handler calls this with the CursorResult.QueryID, how long the drain ran,
// and the drain error. The sample-budget 422 (fires after a clean CH finish)
// is stamped via ObserveOutcome so the reconciler keeps the joined cost and
// overrides exit_status; a memory-cap abort (CH code 241, "oom") surfacing
// mid-drain is recorded as a dispatched rejection so the row lands even if
// the query_log join misses. The corpus stamp is skipped when no observer is
// registered, the queryID is empty, or the error is not a recorded cerberus-
// side outcome — the log line has no such gate, since it is not conditioned
// on the corpus at all. The drain site has no plan/decision, so both the
// dispatched-rejection row and the log line carry the language but no
// routing read-out / shape id — exit_status / exit_class stay the operator
// signal.
func (e *Engine) ObserveDrainOutcome(queryID, language string, duration time.Duration, err error) {
	if err == nil {
		return
	}
	e.logQueryFailure(language, nil, nil, duration, queryID, err)
	if e.QueryObserver == nil || queryID == "" {
		return
	}
	switch token := outcomeTokenForErr(err); token {
	case optcorpusExitSampleBudget, optcorpusExitByteBudget:
		e.QueryObserver.ObserveOutcome(queryID, token)
	case optcorpusExitOOM:
		e.QueryObserver.ObserveDispatchedRejection(
			queryID, "", nil, language, optcorpusExitOOM,
			false, "", 0, 0, 0, 0, 0, 0, "",
		)
	}
}

// ObserveCapRejection records a decision-only "rejected" corpus row for a
// request cerberus rejected with a 400 BEFORE the pipeline ran (the
// resolution-cap / body-limit guards fire pre-parse, so there is no plan and no
// routing classification). The row carries the language and the cerberus-side
// outcome with no cost and no routing features (routePresent=false) — it still
// captures that the request was rejected, which is a misroute signal the
// query_log can never show. No-op when no observer is registered.
func (e *Engine) ObserveCapRejection(language string) {
	if e.QueryObserver == nil {
		return
	}
	// No plan / decision at the pre-parse cap site: empty shape-id, no opts,
	// absent routing read-out. The "rejected" token is the discriminator.
	e.QueryObserver.ObserveRejection(
		"", nil, language, optcorpusExitRejected,
		false, "", 0, 0, 0, 0, 0, 0, "",
	)
}

// executeRoutedCursor is the streaming sibling of executeRouted: it
// dispatches the K shard cursors through the Solver's Executor and returns
// the composed cursor directly (the caller drives the drain + Close, exactly
// as route A's single cursor). NEVER reached under Mode=single; wired so the
// flip to routed mode is a config change.
func (e *Engine) executeRoutedCursor(
	ctx context.Context,
	lang Lang,
	meta Meta,
	plan chplan.Node,
	decision *solver.Decision,
) (CursorResult, error) {
	if e.Solver == nil || e.Solver.Executor == nil {
		return CursorResult{}, stageError(StageSetup, errNoSolverExecutor)
	}
	execT := telemetry.ObserveStage(telemetry.StageExecute, lang.Name())
	start := time.Now()
	cursor, info, err := e.Solver.Executor.Execute(
		routeBExecCtx(
			ctx, lang.Name(), meta.ResponseShape, decision, plan, e.queryMemoryCap(), e.settings(),
			e.DeltaPrefixLookback, e.DeltaPrefixReadEnabled,
			e.resourceBoundOverrides(), e.shardMemoryDivisor(decision),
			e.RangeBucketGridNativeMaxRows, e.RangeBucketGridNativeMaxDensityUnits, e.Actuals,
		), lang.Name(), decision, chclient.SampleBudgetFromContext(ctx),
	)
	execT.Done(ctx)
	if err != nil {
		err = wrapClassicHistogramMemoryLimit(err, plan)
		e.logQueryFailure(lang.Name(), plan, decision, time.Since(start), "", err)
		return CursorResult{}, stageError(StageSolverExecute, err)
	}
	// Dispatch seam for the streaming route-B path (the caller owns the drain,
	// so there is no later engine-side site to record from) — except for the
	// evidence-based per-rung refinement, which supplies its OWN drain-time
	// site by wrapping the cursor below.
	e.observeRoutedQuery(info, plan, lang.Name(), decision)
	cursor = wrapClassicHistogramCursor(wrapPerRungObserver(cursor, e.PerRungAdmission, e.RouteMemo, plan, decision), plan)

	nodes := cerbtrace.CountNodes(plan)
	strategy := strategyFor(meta)
	sql, args := routedSQLArgs(info)
	headers := map[string]string{
		HeaderStrategy:  strategy,
		HeaderPlanNodes: strconv.Itoa(nodes),
	}
	if v := routeDecisionValue(decision, true); v != "" {
		headers[HeaderRouteDecision] = v
	}
	return CursorResult{
		Cursor:        cursor,
		SQL:           sql,
		Args:          args,
		Strategy:      strategy,
		PlanNodeCount: nodes,
		Headers:       headers,
		Meta:          meta,
		QueryID:       routedQueryID(info),
	}, nil
}
