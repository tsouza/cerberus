package engine

import (
	"context"
	"slices"
	"time"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/telemetry"
)

// settingOptimizeAggregationInOrder is the ClickHouse setting that lets the
// aggregator consume rows in sort order and emit each group as soon as its
// key block is exhausted, instead of building a full hash table. It is
// RESULT-EQUIVALENT: it changes only the execution strategy, never the rows.
// It has existed since well before cerberus's minimum supported version, so stamping it
// is version-safe.
//
// perf-sentinel: neutral — an execution-strategy choice. Consuming rows in sort
// order REDUCES the aggregator's live state; it can never raise peak memory
// versus the hash-table plan it replaces.
const settingOptimizeAggregationInOrder = "optimize_aggregation_in_order"

// settingUseQueryConditionCache is the ClickHouse setting that turns on the
// query condition cache: the server caches, per data part, which granules a
// WHERE predicate already selected, so a later query with the SAME predicate
// skips re-evaluating it on the cached parts. It lands in ClickHouse 25.3,
// gated behind the analyzer, and is RESULT-EQUIVALENT (a cache, not a result
// rewrite) on every build outside chopt.FeatureConditionCache's UnsafeBuilds.
// cerberus stamps it only when the condition_cache feature resolved in (server
// >= 25.3 and not a known-unsafe build) AND the read path is predicate-stable;
// otherwise ConditionCache is false and this rule stamps nothing. On a
// known-unsafe build the client itself forces the setting to 0 on every query
// (chclient.Client.SetQueryConditionCacheDisabled).
//
// perf-sentinel: neutral — a server-side granule cache. It changes how much of
// a predicate is re-evaluated, never how much state the query builds.
const settingUseQueryConditionCache = chclient.SettingUseQueryConditionCache

// settingEnableAnalyzer turns on ClickHouse's new query analyzer. The query
// condition cache is gated behind the analyzer, so cerberus co-stamps
// enable_analyzer=1 wherever it stamps use_query_condition_cache=1 to ensure
// the cache is honored even if an operator disabled the analyzer at the
// server/profile level. It is RESULT-EQUIVALENT (an execution-planner choice,
// not a result rewrite) and the analyzer is GA on every server the
// condition_cache feature resolves on (>= 25.3), so co-stamping is version-safe.
//
// The same key is stamped 0 by applyNativeHistogramAnalyzerFix on a plan
// carrying the native-histogram hazard, and that stamp takes precedence: the
// co-stamping rules skip such a plan entirely (SettingsRules.applyWithAnalyzerHazard).
//
// perf-sentinel: neutral — selects which query planner runs. Its measured cost
// (applyNativeHistogramAnalyzerFix) is CPU time before execution, not memory.
const settingEnableAnalyzer = "enable_analyzer"

// settingLogComment is ClickHouse's free-form per-query annotation. When set
// it is copied verbatim into system.query_log.log_comment, letting operators
// GROUP BY a cerberus-assigned shape id. Free-form and ignored by execution,
// so stamping it is version-safe and result-neutral.
//
// perf-sentinel: neutral — a free-form annotation ClickHouse copies into
// query_log and never reads during execution.
const settingLogComment = "log_comment"

// settingQueryPlanOptimizeLazyMaterialization is the ClickHouse setting that
// defers reading every non-sort-key column until after an ORDER BY + LIMIT
// has picked the surviving rows, instead of reading them for the whole
// scanned window and discarding most of it. It is RESULT-EQUIVALENT (only
// the read order changes, never the rows) and ships in ClickHouse 25.11.
//
// perf-sentinel: neutral — deferring column reads until after ORDER BY + LIMIT
// strictly REDUCES bytes read and held; it cannot raise peak memory.
const settingQueryPlanOptimizeLazyMaterialization = chopt.SettingQueryPlanOptimizeLazyMaterialization

// settingQueryPlanMaxLimitForLazyMaterialization caps the LIMIT a query may
// carry for settingQueryPlanOptimizeLazyMaterialization to still engage —
// verified on a live chDB 26.5 probe (EXPLAIN PLAN) that a query whose LIMIT
// exceeds this knob silently falls back to eager reads, so
// EligibleForLazyMaterialization sizes it to the query's OWN LIMIT rather
// than a fixed ceiling, guaranteeing it never under-shoots.
//
// perf-sentinel: neutral — an eligibility threshold for the lazy-materialisation
// plan above. It gates which plan is picked, never a memory budget.
const settingQueryPlanMaxLimitForLazyMaterialization = chopt.SettingQueryPlanMaxLimitForLazyMaterialization

// settingQueryPlanMergeFilters is the ClickHouse setting that lets the
// query plan merge a filter with the filters below it, which is how a filter
// in a SELECT above the one that reads the table reaches that table's
// PREWHERE. It is RESULT-EQUIVALENT (the same predicates keep the same rows)
// and ships in ClickHouse 24.7, off by default until 24.11.
//
// perf-sentinel: neutral — a filter that reaches PREWHERE lets the table's
// other columns be read only for the rows it keeps, which reads less, never
// more.
const settingQueryPlanMergeFilters = chopt.SettingQueryPlanMergeFilters

// settingOptimizeAndCompareChain switches the analyzer's AND-chain
// comparison rewrite (LogicalExpressionOptimizerPass) on and off.
//
// perf-sentinel: neutral — a query-analysis rewrite. Switched off, the
// analyzer derives no extra comparison from an AND; no state is bounded.
const settingOptimizeAndCompareChain = chopt.SettingOptimizeAndCompareChain

// settingOptimizeExtractCommonExpressions switches the analyzer's
// extraction of an expression common to every disjunct of an OR on and off.
//
// perf-sentinel: neutral — a query-analysis rewrite. Switched off, the
// analyzer leaves a disjunction as written; no state is bounded.
const settingOptimizeExtractCommonExpressions = chopt.SettingOptimizeExtractCommonExpressions

// settingMinTableRowsToUseProjectionIndex is the ClickHouse setting (>= 25.11,
// upstream PR #81021) that gates whether the optimizer will even CONSIDER a
// lightweight (`_part_offset`-only) projection as a secondary index for
// exact-row PREWHERE bitmap filtering: only once the scanned table's own
// estimated row count clears this threshold. It is RESULT-EQUIVALENT — it
// only widens which physical plan the optimizer is allowed to pick, never
// which rows a query returns.
//
// perf-sentinel: neutral — an index-SELECTION threshold. It only widens which
// physical plan the optimizer may pick, and the plan it unlocks reads strictly
// fewer rows (this is the classification issue #2832 was minted to record).
const settingMinTableRowsToUseProjectionIndex = chopt.SettingMinTableRowsToUseProjectionIndex

// settingOptimizeUseProjectionFiltering is the ClickHouse setting (>= 25.6)
// that lets the planner filter a read through a projection's index. The
// shape-defect rules stamp it 0 on the TraceId-keyed plans that
// ClickHouse#120286, and the 25.11 line's projection-index read, return wrong
// rows for (applyShapeDefects); every other plan keeps the server's default 1.
//
// perf-sentinel: neutral — switching the projection index off makes the read
// select granules by the primary key alone. It can read more granules, never
// build more state per row read.
const settingOptimizeUseProjectionFiltering = chclient.SettingOptimizeUseProjectionFiltering

// settingUseIndexForInWithSubqueries is the ClickHouse setting that lets a read
// prune by the set of an IN subquery, which builds that set while the
// statement is planned. On the builds of
// chopt.ShapeDefectSetSubqueryConditionCache a set built then reads merge()
// without the primary key or a skip index for the subquery's WHERE, so
// applyShapeDefects stamps it 0 where no set of the plan can prune. It keeps
// the condition cache out of reach of that defect on some plans only: a set a
// PREWHERE needs is built while planning whatever the setting says.
//
// perf-sentinel: neutral — it moves the build of a set from planning to
// execution. The set holds the same rows either way.
const settingUseIndexForInWithSubqueries = "use_index_for_in_with_subqueries"

// traceIDBitmapFilterMinTableRows is the value cerberus stamps for
// settingMinTableRowsToUseProjectionIndex. ClickHouse's own default (1,000,000)
// is cleared trivially by any real production otel_traces/otel_logs table, but
// NOT by a small or synthetic one — every chdb-tagged test fixture included —
// which would leave the bitmap-filter path silently unreachable exactly where
// cerberus's own EXPLAIN acceptance test (internal/schema/ddl) needs to prove
// it fires. 0 makes "table rows >= threshold" trivially true regardless of
// table size, so the path is deterministic rather than contingent on
// production scale.
const traceIDBitmapFilterMinTableRows = 0

// SettingsRules holds the flag-gated, plan-shape-gated per-query ClickHouse
// settings rules the engine evaluates at the execute seam. Each feature flag
// is driven by the boot-resolved chopt EnabledSet (internal/choptwire's
// SettingsRules): under the default CERBERUS_CH_OPTIMIZATIONS=auto every
// AutoSelect feature the connected server carries resolves in, so on a
// capable server most rules are ON by default; `off`, or an explicit listing
// without the feature, turns each off. The zero value applies NOTHING — it is
// what an `off` posture, or a server too old for every feature, produces.
// The operator-configured fields (LogCommentShape, QueryWorkload, the
// result-cache horizons) come off config, not off the EnabledSet.
//
// Every rule is RESULT-EQUIVALENT — it changes how ClickHouse executes the
// statement, never which rows it returns — and each is stamped only where its
// feature's version floor (or capability probe) has resolved in, so the set is
// safe on every server from cerberus's minimum supported version upward.
type SettingsRules struct {
	// OptimizeAggregationInOrder, when true, stamps
	// optimize_aggregation_in_order=1 on queries whose post-optimize plan
	// has an Aggregate GROUP BY that is a genuine bare-column PREFIX of the
	// scanned table's sorting key (see eligibleForAggregationInOrder). The
	// setting is result-equivalent and off by default, so this is doubly
	// safe, but the eligibility check is still conservative: when anything
	// about the plan shape is unclear it does NOT stamp.
	OptimizeAggregationInOrder bool

	// ConditionCache, when true, stamps use_query_condition_cache=1 on a
	// predicate-stable read path so ClickHouse's query condition cache can skip
	// re-evaluating an already-seen WHERE predicate on cached parts. It is
	// driven by the condition_cache registry feature, which only resolves in on
	// server >= 25.3 outside the feature's known-unsafe builds; otherwise the
	// feature is absent from the resolved set, so this flag is false and
	// nothing is stamped. The cache is result-equivalent on every build the
	// feature resolves on, so this is safe whenever it fires; the eligibility
	// check (predicateStableForConditionCache) is still conservative. A plan
	// the native-histogram analyzer fix stamps enable_analyzer=0 on (unless
	// AnalyzerMandatory or NativeHistogramAnalyzerFaster withholds it) is never
	// stamped: the cache is analyzer-gated and the fix's 0 must not be
	// overwritten by this rule's co-stamp.
	ConditionCache bool

	// JoinSpill, when true, stamps max_bytes_before_external_join=cap/2 on a
	// join-bearing plan (see chplan.HasJoin) so a large hash build spills to
	// disk instead of aborting with MEMORY_LIMIT_EXCEEDED (code 241). Driven
	// by the join_spill registry feature, which only resolves in on server
	// >= 26.4; below that the feature is absent from the resolved set, so
	// this flag is false and nothing is stamped (a no-op on every server too
	// old to carry the setting). Applied via spill.go's
	// applyJoinSpillSettings rather than inside apply below, because unlike
	// OptimizeAggregationInOrder/ConditionCache it also needs the live
	// per-query memory cap — see engine.go's execContext.
	JoinSpill bool

	// DistinctSpill, when true, stamps max_bytes_before_external_distinct=cap/2
	// on every data-plane query so a high-cardinality DISTINCT spills its key
	// set to disk instead of aborting with MEMORY_LIMIT_EXCEEDED (code 241).
	// Driven by the distinct_spill registry feature, which only resolves in on
	// server >= 26.9, the first release carrying the setting. Applied via
	// spill.go's applyDistinctSpillSettings, beside JoinSpill, because it needs
	// the live per-query memory cap.
	DistinctSpill bool

	// ExpHistogramTwoLevel, when true, stamps
	// group_by_two_level_threshold_bytes=1 on a plan carrying a windowed
	// exponential-histogram per-series grouping (see
	// planHasExpHistogramWindowGrouping), so ClickHouse's aggregator converts
	// to its two-level hash table at once instead of handing the array stages
	// above it one block holding every group's whole groupArray state. Driven
	// by the exp_histogram_two_level registry feature, which carries NO
	// version floor: the setting predates cerberus's minimum supported version by years, so
	// unlike JoinSpill this flag is an operator off-switch rather than a
	// compatibility gate, and it is true on every server under `auto`.
	// Applied via applyExpHistogramTwoLevelBound rather than inside apply
	// below, alongside the other memory bounds it belongs with — it needs no
	// memory cap (the threshold is absolute, not cap-relative; see
	// expHistogramTwoLevelThresholdBytes for why).
	ExpHistogramTwoLevel bool

	// ClassicBucketLayoutTwoLevel, when true, stamps
	// group_by_two_level_threshold_bytes=classicBucketLayoutTwoLevelThresholdBytes
	// on a plan carrying the classic-bucket stale-marker layout's per-series
	// aggregate, so once that aggregate outgrows the threshold the stages that
	// fan its rows out read its output in buckets spread over every stream
	// instead of in one block on one thread. Driven
	// by the classic_bucket_layout_two_level registry feature. Applied via
	// applyClassicBucketLayoutTwoLevelBound, beside ExpHistogramTwoLevel.
	ClassicBucketLayoutTwoLevel bool

	// HistogramAdaptiveAggregatorOff, when true, stamps
	// enable_adaptive_aggregator=0 on a plan whose sample reductions are all
	// sample windows or sit above one (see
	// applyHistogramAdaptiveAggregatorOff), so the windows' samples
	// aggregate per thread instead of through the adaptive aggregator's
	// backlogs; a LogQL plan gets adaptive_aggregator_freeze_threshold_bytes=0
	// instead. Driven by the
	// histogram_adaptive_aggregator_off registry feature, which only resolves
	// in on server >= 26.8, the first release carrying either setting; below that
	// this flag is false and nothing is stamped.
	HistogramAdaptiveAggregatorOff bool

	// TraceIDBitmapFilter, when true, stamps
	// min_table_rows_to_use_projection_index=0 on a plan carrying a
	// TraceId-keyed predicate or join (see eligibleForTraceIDBitmapFilter)
	// so the ClickHouse >= 25.11 projection-index bitmap PREWHERE path stays
	// reachable regardless of the scanned table's row count. Driven by the
	// trace_id_bitmap_filter registry feature, which only resolves in on
	// server >= 25.11; below that the feature is absent from the resolved
	// set, so this flag is false and nothing is stamped (a no-op on every
	// older server). The stamp is harmless even on a table that carries no
	// proj_trace_id projection at all (cerberus issue #2767).
	//
	// No memory-bounding sentinel (test/perf/{smoke,nightly}/sentinels.go)
	// covers this rule: min_table_rows_to_use_projection_index is a
	// query-optimizer index-SELECTION threshold, not a memory cap — it
	// cannot increase peak memory versus not stamping it at all, so it is
	// not the #2364-class regression that sentinel corpus exists to catch.
	// See issue #2832 (PERF-SENTINEL-WAIVER: #2832).
	TraceIDBitmapFilter bool

	// LogCommentShape, when true, stamps log_comment with a compact cerberus
	// shape id (planShapeID) carrying the emit-root node kind plus key
	// modifiers and NEVER any literal values, so operators with query_log
	// enabled can cluster by normalized_query_hash + log_comment.
	LogCommentShape bool

	// QueryWorkload, when non-empty, stamps `workload=<QueryWorkload>` on
	// EVERY query (no plan-shape eligibility check — unlike every other rule
	// in this struct, ClickHouse workload scheduling is a policy about WHICH
	// CPU/IO budget a query's connection draws from, not about the query's
	// shape). It is the deployment's configured CERBERUS_CH_QUERY_WORKLOAD,
	// carried through only when cmd/cerberus's boot capability probe
	// (chclient.ProbeQueryWorkloadCapability) found the connected server
	// accepts the `workload` setting; a Forbidden/Unreachable verdict leaves
	// this empty (permissive/auto fallback — see docs/operations.md
	// #workload-scheduling-server-side-isolation-between-query-and-ingest), so no `workload` setting
	// rides any query whether the knob is simply unset or the probe found
	// it unusable. cerberus never creates the named WORKLOAD itself — see
	// SettingWorkload's own doc.
	//
	// Not memory-bounding: `workload` governs CPU-slot/IO-byte scheduling
	// fairness, never max_memory_usage or any spill threshold, so it cannot
	// move a query's peak memory versus not stamping it — same reasoning
	// TraceIDBitmapFilter's own doc gives for carrying no perf-sentinel
	// coverage (PERF-SENTINEL-WAIVER: #2849).
	QueryWorkload string

	// ResultCache, when true, stamps use_query_cache=1 + query_cache_ttl on a
	// query whose evaluated windows have all fully CLOSED (see
	// eligibleForResultCache) so ClickHouse's query result cache can answer a
	// dashboard's byte-identical re-issue of the same query_range without
	// re-scanning. Driven by the result_cache registry feature, which is
	// AutoSelect but gated on the boot result-cache capability probe (a
	// hardened/constrained profile, or a server-disabled query cache, drops
	// this to false regardless of version — see chopt.FeatureResultCache).
	// The eligibility check is cerberus's own correctness guard, not merely a
	// convenience: it is the ONLY thing standing between "cache a fully-closed
	// historical panel" and "cache a live-edge tail forever" — see the doc on
	// eligibleForResultCache for exactly what it verifies.
	ResultCache bool

	// ResultCacheIngestLag is the deployment's configured
	// CERBERUS_RESULT_CACHE_INGEST_LAG: how far behind wall-clock now the
	// ingest pipeline may still be writing rows for. eligibleForResultCache
	// requires a query's window End to be strictly before now minus this
	// horizon before ResultCache is ever stamped.
	ResultCacheIngestLag time.Duration

	// ResultCacheTTL is the deployment's configured CERBERUS_RESULT_CACHE_TTL,
	// stamped as query_cache_ttl (seconds) alongside use_query_cache=1.
	ResultCacheTTL time.Duration

	// Now returns the current time for eligibleForResultCache's window-closed
	// check. Nil (the production default) uses time.Now(); tests inject a
	// fixed clock so the closed/live-edge boundary can be pinned exactly.
	Now func() time.Time

	// LazyMaterialization, when true, stamps
	// query_plan_optimize_lazy_materialization=1 +
	// query_plan_max_limit_for_lazy_materialization=<the query's own LIMIT>
	// on a plan carrying exactly one Limit(OrderBy(...)) shape (see
	// EligibleForLazyMaterialization) — the head-agnostic check applies to
	// whichever head's plan happens to carry the shape: the Tempo
	// `ORDER BY Timestamp DESC LIMIT N` search shapes (/search/recent,
	// boundNewestTraces, structural two-phase's phase-A ranking), and,
	// since cerberus issue #2829, Loki log-line queries — see
	// internal/logql/lower.go's logLineLimit. Driven by the
	// lazy_materialization registry feature, which only resolves in on
	// server >= 25.11; below that the feature is absent from the resolved
	// set, so this flag is false and nothing is stamped (a no-op on every
	// older server). The setting is result-equivalent (IO order only), so
	// the eligibility check exists purely to size the max-limit knob to
	// the request's own LIMIT rather than to guard correctness — see
	// chopt.FeatureLazyMaterialization. Like ConditionCache it is skipped on
	// a plan the native-histogram analyzer fix stamps enable_analyzer=0 on,
	// whose 0 this rule's co-stamp must not overwrite.
	LazyMaterialization bool

	// MergePlanFilters, when true, stamps query_plan_merge_filters=1 on a
	// plan whose LogQL per-row stage (chplan.Project.OneScopeRows) leaves a
	// filter on a value it computes above the scan's scope, such as the
	// unwrap source, above the SELECT that reads the table
	// (filterReadsAboveRowScope). A filter on a value the scan's scope
	// computes, a filter on the level in a stage that computes nothing else,
	// and the range window's own time bound get no stamp. Driven
	// by the merge_plan_filters registry feature, which auto picks on the
	// releases that have the setting off by default
	// (chopt.FeatureMergePlanFilters).
	MergePlanFilters bool

	// VectorJoinAnalyzerRewritesOff, when true, stamps
	// optimize_and_compare_chain=0 and optimize_extract_common_expressions=0
	// on a plan carrying a vector-vector join (see
	// applyVectorJoinAnalyzerRewritesOff). Driven by the
	// vector_join_analyzer_rewrites_off registry feature, which only resolves
	// in on server >= 25.2, the first release carrying both settings; below
	// that this flag is false and nothing is stamped.
	VectorJoinAnalyzerRewritesOff bool

	// AnalyzerMandatory, when true, withholds the enable_analyzer=0 stamp
	// applyNativeHistogramAnalyzerFix puts on a plan carrying the
	// native-histogram analyzer hazard: a reachable node runs ClickHouse 26.9
	// or newer, where the analyzer is mandatory and enable_analyzer=0 is
	// rejected with code 452. The plan then runs under the analyzer like every
	// other plan — including the condition-cache and lazy-materialisation
	// co-stamps the hazard otherwise suppresses. Driven by the resolved set's
	// chopt.EnabledSet.AnalyzerMandatory, which no optimization selection
	// decides: "off" and an explicit list carry it like "auto". The zero value
	// keeps the stamp, so an engine whose settings were never wired (a bare
	// prom.New harness, the chDB substrate among them) runs these plans under
	// the older analyzer, as a fleet with a node on a build chopt does not
	// list as faster does.
	AnalyzerMandatory bool

	// NativeHistogramAnalyzerFaster, when true, also withholds that stamp:
	// every reachable node runs a build on which
	// chopt.NativeHistogramAnalyzerFaster holds (26.8 or newer, or below 26.8
	// a build at or after its line's entry in chopt's per-build list), which
	// still accepts enable_analyzer=0 but runs native-histogram plans faster
	// under the analyzer. Driven by the resolved set's
	// chopt.EnabledSet.NativeHistogramAnalyzerFaster, which the fleet probe
	// sets only when every reachable node runs such a build, so a fleet with
	// one node on another build keeps the stamp. Like AnalyzerMandatory it is
	// a fleet fact, not an operator switch, and its zero value keeps the
	// stamp.
	NativeHistogramAnalyzerFaster bool

	// ConversionConditionCacheDefect, JoinRuntimeFilterConditionCacheDefect,
	// SetSubqueryConditionCacheDefect, NegatedConjunctionProjectionDefect and
	// TraceIDProjectionReadDefect carry the resolved set's shape defects
	// (chopt.EnabledSet.HasShapeDefect): a reachable node runs a build on
	// which the named defect returns wrong rows for one recognisable query
	// shape. applyShapeDefects switches the defective mechanism off on THAT
	// shape's queries alone, whatever the optimization selection; every other
	// query, and every query on an unaffected fleet, keeps it. They are
	// fleet facts like AnalyzerMandatory, not operator switches.
	//
	//   - ConversionConditionCacheDefect (chopt.ShapeDefectConversionConditionCache,
	//     ClickHouse#119168): use_query_condition_cache=0 on a plan whose
	//     Filter parses a String to a float, instead of the 1 ConditionCache
	//     stamps. The 0 is stamped even with ConditionCache off, because the
	//     server's own default turns the cache on from 25.9.
	//   - JoinRuntimeFilterConditionCacheDefect
	//     (chopt.ShapeDefectJoinRuntimeFilterConditionCache, the 26.1 through
	//     26.6 lines): use_query_condition_cache=0 on a plan with an INNER
	//     JOIN over a merge() read, so the join neither reads nor writes a
	//     cached verdict; a later read of the same predicate, join or not,
	//     then finds no verdict a runtime filter wrote.
	//   - SetSubqueryConditionCacheDefect
	//     (chopt.ShapeDefectSetSubqueryConditionCache, the 26.5 through 26.11
	//     lines): use_query_condition_cache=0 on a plan with an IN whose
	//     subquery reads through merge(), so the subquery's read writes no
	//     verdict a later read of the same metric would find. Where the plan's
	//     only sets are those of `unless`, whose NOT IN prunes nothing, also
	//     use_index_for_in_with_subqueries=0, which gives the subquery's read
	//     back the indexes the same defect takes from it.
	//   - NegatedConjunctionProjectionDefect (chopt.ShapeDefectNegatedConjunctionProjection,
	//     ClickHouse#120286): optimize_use_projection_filtering=0 on a
	//     TraceId-keyed plan whose Filter negates a conjunction reading another
	//     column.
	//   - TraceIDProjectionReadDefect (chopt.ShapeDefectTraceIDProjectionRead,
	//     the 25.11 line): optimize_use_projection_filtering=0 on every
	//     TraceId-keyed plan.
	//
	// The projection stamp is independent of TraceIDBitmapFilter: the server
	// reaches the projection index on its own once a table clears
	// min_table_rows_to_use_projection_index's default.
	ConversionConditionCacheDefect        bool
	JoinRuntimeFilterConditionCacheDefect bool
	SetSubqueryConditionCacheDefect       bool
	NegatedConjunctionProjectionDefect    bool
	TraceIDProjectionReadDefect           bool

	// Metrics / Traces / Logs are the schema instances whose SortingKeyPrefix
	// the aggregation-in-order eligibility check reads to map a scanned table
	// name to its bare-column sort-key prefix when the request's
	// SchemaStrategies carry no deployed key for it. They mirror the same
	// schema the query heads read; a renamed table simply fails to match and
	// the setting is not stamped (fail-safe).
	Metrics schema.Metrics
	Traces  schema.Traces
	Logs    schema.Logs
}

// enabledOpts returns the ids of the optimization rules currently enabled on
// the SettingsRules, sorted, for the corpus reconciler to record alongside a
// dispatched query's shape-id. It reports the rules that COULD fire for a
// query (the resolved EnabledSet membership), not which actually fired on a
// given plan; that keeps the recorded opts stable per cerberus process and
// lets the corpus attribute observed cost to the active optimization posture.
func (r SettingsRules) enabledOpts() []string {
	var opts []string
	if r.OptimizeAggregationInOrder {
		opts = append(opts, "aggregation_in_order")
	}
	if r.ConditionCache {
		opts = append(opts, "condition_cache")
	}
	if r.JoinSpill {
		opts = append(opts, "join_spill")
	}
	if r.DistinctSpill {
		opts = append(opts, "distinct_spill")
	}
	if r.ExpHistogramTwoLevel {
		opts = append(opts, "exp_histogram_two_level")
	}
	if r.ClassicBucketLayoutTwoLevel {
		opts = append(opts, "classic_bucket_layout_two_level")
	}
	if r.HistogramAdaptiveAggregatorOff {
		opts = append(opts, "histogram_adaptive_aggregator_off")
	}
	if r.TraceIDBitmapFilter {
		opts = append(opts, "trace_id_bitmap_filter")
	}
	if r.ResultCache {
		opts = append(opts, "result_cache")
	}
	if r.LazyMaterialization {
		opts = append(opts, "lazy_materialization")
	}
	if r.MergePlanFilters {
		opts = append(opts, "merge_plan_filters")
	}
	if r.VectorJoinAnalyzerRewritesOff {
		opts = append(opts, "vector_join_analyzer_rewrites_off")
	}
	if r.legacyAnalyzerPermitted() {
		opts = append(opts, "native_histogram_legacy_analyzer")
	}
	if r.QueryWorkload != "" {
		opts = append(opts, "query_workload")
	}
	if r.ConversionConditionCacheDefect {
		opts = append(opts, "shape_defect.conversion_condition_cache")
	}
	if r.JoinRuntimeFilterConditionCacheDefect {
		opts = append(opts, "shape_defect.join_runtime_filter_condition_cache")
	}
	if r.SetSubqueryConditionCacheDefect {
		opts = append(opts, "shape_defect.set_subquery_condition_cache")
	}
	if r.NegatedConjunctionProjectionDefect {
		opts = append(opts, "shape_defect.negated_conjunction_projection")
	}
	if r.TraceIDProjectionReadDefect {
		opts = append(opts, "shape_defect.trace_id_projection_read")
	}
	return opts
}

// now returns r.Now() when set, else time.Now() — see the Now field's doc.
func (r SettingsRules) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// applyFacts layers the enabled settings rules onto ctx for the plan f was
// inspected from — the dispatch seam (applySharedQuerySettings) inspects the
// plan once for every rule and hands the facts here. Each rule that fires
// writes through chclient.WithQuerySetting so they accumulate on the one
// per-request settings map. With every flag off, ctx is returned unchanged.
//
// legacyAnalyzerStamped is what keeps enable_analyzer single-valued on the
// settings map. applyNativeHistogramAnalyzerFix stamps enable_analyzer=0 on a
// plan carrying the hazard while the fleet still gains from it (a node below
// 26.3), and the condition-cache and lazy-materialisation rules each co-stamp
// enable_analyzer=1 — chclient.WithQuerySetting is last-write-wins on a key, and these rules run
// after the fix, so before the hazard was read here the co-stamp silently
// overwrote the fix on every native-histogram query that carried a Filter
// (every real one does) on any server where condition_cache resolved in
// (>= 25.3, the default). Both co-stamping rules are inert under
// enable_analyzer=0 anyway (the settings they carry are analyzer-gated), so
// on a hazard plan they stamp nothing and the fix's measured 5x win is what
// reaches ClickHouse. TestSharedQuerySettings_EveryKeyResolvesToOneValue
// enumerates every rule pair for this class of collision.
func (r SettingsRules) applyFacts(ctx context.Context, f planShapeFacts) context.Context {
	analyzerHazard := r.legacyAnalyzerStamped(f)
	// The request's SchemaStrategies (on ctx since the entry point that
	// lowered the plan) carry the sorting keys of the deployed tables.
	strategies, _ := chsql.SchemaStrategiesFromContext(ctx)
	if r.OptimizeAggregationInOrder && r.eligibleForAggregationInOrder(f, strategies) {
		ctx = chclient.WithQuerySetting(ctx, settingOptimizeAggregationInOrder, 1)
	}
	defects := r.shapeDefectFactsOf(f)
	cacheUnsafe := r.conditionCacheUnsafe(defects)
	if r.ConditionCache && !analyzerHazard && !cacheUnsafe && predicateStableForConditionCache(f) {
		ctx = chclient.WithQuerySetting(ctx, settingUseQueryConditionCache, 1)
		// The condition cache is gated behind the analyzer; co-stamp
		// enable_analyzer=1 so the cache is honored even if an operator
		// disabled the analyzer. Result-equivalent and version-safe on the
		// >= 25.3 servers this rule resolves on.
		ctx = chclient.WithQuerySetting(ctx, settingEnableAnalyzer, 1)
	}
	if r.TraceIDBitmapFilter && r.eligibleForTraceIDBitmapFilter(f) {
		ctx = chclient.WithQuerySetting(ctx, settingMinTableRowsToUseProjectionIndex, traceIDBitmapFilterMinTableRows)
	}
	ctx = r.applyShapeDefects(ctx, f, defects, cacheUnsafe)
	if r.LogCommentShape {
		if id := planShapeID(f.plan); id != "" {
			ctx = chclient.WithQuerySetting(ctx, settingLogComment, id)
		}
	}
	if r.ResultCache && eligibleForResultCache(f, r.now(), r.ResultCacheIngestLag) {
		ctx = chclient.WithResultCacheSetting(ctx, int64(r.ResultCacheTTL.Seconds()))
	}
	if r.LazyMaterialization && !analyzerHazard {
		if limit, ok := f.lazyMaterializationLimit(); ok {
			ctx = chclient.WithQuerySetting(ctx, settingQueryPlanOptimizeLazyMaterialization, 1)
			ctx = chclient.WithQuerySetting(ctx, settingQueryPlanMaxLimitForLazyMaterialization, limit)
			// Gated behind the analyzer, exactly like the condition cache above
			// (verified on a live chDB probe: enable_analyzer=0 drops the
			// LazilyReadFromMergeTree step entirely) — co-stamp so the setting
			// is honored even if an operator disabled the analyzer.
			ctx = chclient.WithQuerySetting(ctx, settingEnableAnalyzer, 1)
		}
	}
	if r.MergePlanFilters && f.filterAboveRowScope {
		ctx = chclient.WithQuerySetting(ctx, settingQueryPlanMergeFilters, 1)
	}
	if r.QueryWorkload != "" {
		ctx = chclient.WithWorkloadSetting(ctx, r.QueryWorkload)
	}
	return ctx
}

// settingMaxThreads caps the number of concurrent ClickHouse read threads for a
// query. Each read thread holds its own column read buffer, so on S3-backed
// storage (large buffers) uncapped parallelism multiplies buffer RAM. It is
// RESULT-EQUIVALENT: it changes only how many lanes run concurrently, never the
// rows produced.
//
// perf-sentinel: memory-bounding — every read thread holds its own column read
// buffer, so this caps how many of those buffers can be live at once. Raising
// it multiplies buffer RAM; that is why compare() needs it (see
// applyCompareMemoryBound).
const settingMaxThreads = "max_threads"

// compareMaxThreads bounds the read parallelism of a TraceQL compare() query to
// keep it under the per-query memory budget on wide-attribute / S3-backed scans.
// compare() reads the wide ResourceAttributes / SpanAttributes Map columns; on
// S3-backed parts every read thread allocates its own large read buffer, so the
// concurrent buffers — not the GROUP BY hash table — are what push the query
// over budget once the aggregation already spills. Validated on prod ClickHouse
// 26.6: external-group-by spill at half the cap PLUS this thread cap completes a
// previously-OOMing compare() under a 2 GiB per-query cap (spill@1GiB + threads=4).
const compareMaxThreads = 4

// applyCompareMemoryBound stamps the two memory-bounding settings a TraceQL
// compare() query needs to stay under the per-query memory budget on
// wide-attribute, S3-backed scans. It fires ONLY when the plan contains a
// chplan.MetricsCompare node (f.hasCompare), so plain queries keep full read
// parallelism and are byte-unchanged.
//
// The validated fix couples TWO result-equivalent knobs that must ride together
// for compare():
//
//   - max_bytes_before_external_group_by, sized at half the live per-query
//     memory cap via the same spillThreshold the unconditional spill uses, so
//     the compare() attribute-distribution GROUP BY spills to disk instead of
//     building its hash table unbounded in RAM.
//   - max_threads, capped at compareMaxThreads, so the concurrent S3 read
//     buffers for the wide Map columns can't multiply past the budget.
//
// Spill ALONE was proven insufficient on prod: read parallelism still peaked
// above the cap. Both knobs are RESULT-EQUIVALENT — external aggregation yields
// the same rows, and bounding threads only changes concurrency — so attaching
// them never changes the compare() result, only its peak memory.
func applyCompareMemoryBound(ctx context.Context, f planShapeFacts, maxMemory int64) context.Context {
	if !f.hasCompare {
		return ctx
	}
	ctx = chclient.WithQuerySetting(ctx, settingMaxBytesBeforeExternalGroupBy, spillThreshold(maxMemory))
	ctx = chclient.WithQuerySetting(ctx, settingMaxThreads, compareMaxThreads)
	return ctx
}

// settingMaxBlockSize names the ClickHouse setting that caps the number of
// rows a source/expression stage may batch into one execution block.
// internal/chclient's own settingMaxBlockSize (timeout.go) names the
// identical ClickHouse setting for an unrelated reason (the chaos_sleep
// build's dedicated WithMaxBlockSize carrier); this file declares its OWN
// copy — rather than importing that one — because the required
// perf-sentinel-obligation CI gate (.github/scripts/perf-sentinel-
// obligation.mjs) derives this file's memory-bounding surface from
// `setting<Name>` consts declared LOCALLY in query_settings_rules.go /
// spill.go, and a cross-package reference would be invisible to that scan.
//
// perf-sentinel: memory-bounding — see sortedSlabOverTimeMaxBlockSize's own
// doc for what this setting bounds and how that was measured.
const settingMaxBlockSize = "max_block_size"

// sortedSlabOverTimeMaxBlockSize is the per-request max_block_size cerberus
// stamps on a query carrying a chplan.RangeWindow.SortedSlabOverTime shape
// (cerberus issue #2761's original decomposition, widened by issue #2804 to
// the full sorted-slab-eligible over_time function set —
// chopt.FeatureSortedSlabOverTime's own doc names it —
// internal/chsql/range_window_sorted_slab.go). Forcing single-row blocks
// closes cerberus issue #3046: real ClickHouse 26.6.4.55 profiling (EXPLAIN
// PIPELINE plus a block-size sweep against the issue's own 500-series/
// 480-anchor reproduction) found the sorted-slab emitter's per-series
// `arrayMap(a -> ..., anchors)` — each anchor's lambda re-running
// `arrayFilter` over that row's full samples slab — gets vectorized ACROSS
// every series row ClickHouse happens to batch into one block, not just
// across the anchors within a single row: the exception stack trace on the
// OOM (`FUNCTION arrayFilter(...): while executing 'FUNCTION arrayMap(a ->
// ...)'`) names exactly that expression, and a controlled max_block_size
// sweep at that reproduction (1 / 10 / 50 / 100 / 250 / default≈65505 rows)
// measured peak memory scaling ~linearly with block width — 98 MiB / 436
// MiB / 1.74 GiB / 3.43 GiB / 4.86 GiB / OOM — confirming the block width,
// not the anchor or sample count alone, is what the design's "freed as it
// goes" claim failed to bound. At max_block_size=1 each series row is its
// own block, so ClickHouse frees one row's per-anchor intermediates before
// starting the next — restoring the O(samples-in-range)-per-series bound
// the doc on range_window_sorted_slab.go claims. Re-measured at all four of
// the issue's own data points (real ClickHouse 26.6.4.55): every case now
// uses LESS memory than the array-fold fan-out it replaces (previously
// 1.4-9x MORE, up to a 6 GiB-container OOM), while keeping most or all of
// the sorted-slab shape's wall-clock advantage — see the issue for the full
// before/after table. The value mirrors the chaos_sleep build's OWN
// single-row-block precedent (internal/api/prom/chaos_sleep.go's
// chaosSleepMaxBlockSize), applied here for a correctness/memory reason
// rather than a chaos-determinism one.
const sortedSlabOverTimeMaxBlockSize = 1

// applySortedSlabOverTimeMemoryBound stamps max_block_size=
// sortedSlabOverTimeMaxBlockSize on any plan carrying a
// chplan.RangeWindow.SortedSlabOverTime node (f.sortedSlabOverTime), so the sorted-slab family's
// real per-anchor memory retention (see the const's own doc) never rides an
// unbounded block width. It is unconditional — like
// applyCompareMemoryBound and applyNativeHistogramAnalyzerFix above, NOT
// gated behind a SettingsRules opt-in flag — because it is a mandatory
// companion to an EXISTING opt-in shape (chopt.FeatureSortedSlabOverTime),
// not a new optimization of its own: whenever the sorted-slab shape is
// chosen at all (currently only via an explicit
// CERBERUS_CH_OPTIMIZATIONS=sorted_slab_over_time listing), it must carry
// this bound. The setting is RESULT-EQUIVALENT (rows-per-block execution
// batching only), so stamping it never changes the query's answer.
//
// Known scope tradeoff, deliberately accepted rather than left
// undocumented: max_block_size is a per-QUERY ClickHouse setting, not
// scoped to a subquery, and the inspection matches a sorted-slab RangeWindow
// ANYWHERE in the plan — so a query that combines a
// sorted-slab branch with an unrelated, otherwise-cheap-to-stream sibling
// (e.g. a binary op between a sorted-slab sum_over_time() and a large
// fan-out/native rate() on the other side) pays single-row blocks for the
// WHOLE statement, not just the sorted-slab subtree. There is no
// ClickHouse setting that scopes max_block_size to one subquery. This
// mirrors the tradeoff applySpillSettings and applyCompareMemoryBound
// already accept in this same file (a memory-safety stamp that costs
// throughput on the query as a whole rather than only the shape that needs
// it) — an OOM (total query failure) is strictly worse than a slower
// success, so unconditional is still the right default. The blast radius
// is bounded today by chopt.FeatureSortedSlabOverTime's own AutoSelect:
// false posture (opt-in only), so no production traffic mixes this
// pattern yet; whoever revisits AutoSelect (see the feature's own doc)
// should re-examine this tradeoff against real mixed-shape query traffic
// first.
func applySortedSlabOverTimeMemoryBound(ctx context.Context, f planShapeFacts) context.Context {
	if !f.sortedSlabOverTime {
		return ctx
	}
	return chclient.WithQuerySetting(ctx, settingMaxBlockSize, sortedSlabOverTimeMaxBlockSize)
}

// applyVectorJoinAnalyzerRewritesOff stamps optimize_and_compare_chain=0 and
// optimize_extract_common_expressions=0 on a query whose plan carries a
// vector-vector join (f.vectorJoin), when the
// chopt.FeatureVectorJoinAnalyzerRewritesOff verdict
// (SettingsRules.VectorJoinAnalyzerRewritesOff) is on.
//
// Both analyzer rewrites key the operands they inspect by query-tree hash,
// and the hash of a column read from a subquery hashes that subquery's whole
// tree. A vector join's operands are two large subqueries, and its ON clause
// and the WHERE above it compare their columns: the AND-chain rewrite hashes
// every comparison of an AND (the matched labels and the step's timestamp),
// and the extraction hashes every disjunct of the guarded join's
// `(<match>) OR (<mark> = <dup>)` ON clause. On a vector match over a small
// fixture that hashing is up to a fifth of the statement's ClickHouse CPU
// (#4925). Neither rewrite has anything to add on these plans; see
// chopt.FeatureVectorJoinAnalyzerRewritesOff for why.
//
// It is RESULT-EQUIVALENT: the AND-chain rewrite only adds comparisons an
// AND already implies, and the extraction only factors a disjunction into
// an equivalent conjunction, so a query answers the same rows with either off.
// Both settings are per-query, so they also cover each operand's subquery.
func applyVectorJoinAnalyzerRewritesOff(ctx context.Context, f planShapeFacts, enabled bool) context.Context {
	if !enabled || !f.vectorJoin {
		return ctx
	}
	ctx = chclient.WithQuerySetting(ctx, settingOptimizeAndCompareChain, 0)
	return chclient.WithQuerySetting(ctx, settingOptimizeExtractCommonExpressions, 0)
}

// applyNativeHistogramAnalyzerFix stamps enable_analyzer=0 on a query whose
// plan reaches the native (exponential) histogram merge/window-fold machinery
// — histogram_quantile.go's promHistogramKahanSum and the deeply-nested
// arrayFold/arrayMap/tupleElement trees it builds, shared by every
// histogram_quantile()/sum()/avg()/rate()/increase() lowering over an
// exponential histogram (histogram_quantile_native_window.go,
// histogram_native_sum.go).
//
// It exists because ClickHouse's newer query analyzer (the GA default since
// well before cerberus's minimum supported version) has a cost on that specific shape —
// deeply nested lambda/arrayMap/arrayFold expressions — that is wildly
// superlinear relative to the OLDER analyzer, and almost entirely
// PRE-EXECUTION: `send_logs_level=trace` against CH 24.8 shows
// the gap sits between `executeQuery` and the first `Planner` trace line, not
// in row processing. Measured on CH 24.8.14 with
// `histogram_quantile(0.9, sum(rate(demo_shifting_latency_exp_hist[1m])))`
// (the cerberus issue #2355 regression case), averaged over 8 runs each via
// system.query_log's OSCPUVirtualTimeMicroseconds: ~8.4s with the new
// analyzer (default) vs ~1.4s with it disabled — an 83% reduction, comfortably
// inside the compatibility harness's 10s per-query deadline where the default
// analyzer left only a ~1.5s margin under CI contention. Both setting names
// (`enable_analyzer` / `allow_experimental_analyzer`) alias the same underlying
// flag on every ClickHouse version below 26.9.
//
// The stamp follows the server build. Two fleet facts withhold it, and either
// one is enough:
//
//   - rules.AnalyzerMandatory: from 26.9 the analyzer is mandatory. The server
//     rejects enable_analyzer=0 with code 452 (SETTING_CONSTRAINT_VIOLATION),
//     and 26.10 accepts it again but ignores it. This holds once ANY reachable
//     node runs such a build (chopt.AnalyzerMandatory), because a query can
//     land on that node however old the others are.
//   - rules.NativeHistogramAnalyzerFaster: the analyzer runs native-histogram
//     plans faster on every 26.8 build and later
//     (chopt.NativeHistogramAnalyzerFasterSince) and, below 26.8, from the
//     build of each line chopt lists on (chopt.NativeHistogramAnalyzerFaster).
//     This holds only once EVERY reachable node runs such a build: a node on
//     another build keeps the stamp, because it applies there and on a
//     faster node it is slower, never refused. A faster build can be older
//     than a slower one, so the fleet probe decides it over every node
//     rather than over the oldest.
//
// The payoff depends on the build, not the release line: replaying
// byte-identical SQL, an early build of a line, and chDB's embedded
// 26.5.1.1 (the substrate every chdb-tagged lane runs on), run these plans
// several times faster stamped, while the listed builds run them faster
// unstamped. A chDB harness runs unwired, so it keeps the stamp. The figures
// are in docs/performance.background.md, "Why the native-histogram
// legacy-analyzer stamp follows the server build".
//
// It is an execution-PLANNER choice, not a result rewrite — RESULT-EQUIVALENT
// like every other rule in this file — so it has no CERBERUS_* opt-in and no
// chopt selection: it is stamped whenever the plan shape matches and the
// servers still permit it, mirroring applyCompareMemoryBound's always-on
// treatment of a validated, plan-shape-gated fix rather than SettingsRules'
// operator-opt-in rules.
//
// Two OTHER levers were tried and measured flat before this one: hoisting
// promHistogramKahanSum's shared fold lambda into a query-level
// `WITH (kh_acc, kh_x) -> ... AS name` CTE referenced by all ~11 call sites
// (ClickHouse rejects resolving a LAMBDA-typed WITH alias across a subquery
// scope boundary — "Resolve identifier ... from parent scope only supported
// for constants and CTE"), and the SAME hoist scoped locally to the three
// same-statement call-site clusters (5/2/4 occurrences) that CAN share a
// local WITH — which parses and runs correctly, cuts rendered SQL by ~9%, but
// moved wall-clock/CPU time by less than run-to-run noise (measured via the
// same OSCPUVirtualTimeMicroseconds profile event). Neither reduces the
// ANALYZER's real per-call-site work; disabling the analyzer itself does.
//
// The hazard is read off planShapeFacts.nativeHistogramAnalyzerHazard, which
// the single plan inspection (inspectPlanShape) sets for either of two
// shapes. Two separate full-tree walks for the two shapes, run on every
// query including the common case where NEITHER is present (a bare `up`
// selector has no histogram anywhere), measurably regressed
// TestAllocs_HandleQuery_Small's allocation ceiling (commit 27c3476d9, PR
// #3559); they were first merged into one walk and then folded into the
// inspection every other rule reads.
//
// The two shapes, and why both are needed:
//
//   - *chplan.HistogramQuantileNative or *chplan.HistogramProjection — the
//     two IR nodes exclusive to the exponential (native) histogram lowering
//     (both carry the Scale/ZeroCount/PositiveOffset/NegativeOffset field
//     set no classic-histogram or non-histogram node has), and the only
//     roots internal/promql builds over histogram_quantile.go's shared
//     merge/window-fold machinery. A bare native-histogram selector with no
//     range function or cross-series aggregation still reaches one of
//     these, so this can over-match a cheap query — harmless, since the
//     setting is result-equivalent either way.
//   - *chplan.RangeBucketFanout whose own RowType carries the
//     exponential-only HistogramFieldScale column — cerberus issue #3552:
//     histogram_count/_sum/_avg/_stddev/_stdvar/_fraction's range-mode
//     lowering (internal/promql/histogram_value_fns.go) reaches the
//     identical argMax-over-eight-exp-histogram-column / StepGrid-cross-join
//     fan-out histogram_quantile's native path builds, but the six value
//     functions reduce straight to a scalar Project, never wrapping the
//     fan-out in either node type above — so the first conjunct alone
//     cannot see it even though the fan-out underneath is the SAME scaffold
//     this fix exists to protect. histogramValueLatestAggs collects
//     Scale/ZeroCount/PositiveOffset/NegativeOffset unconditionally for
//     every one of the six functions (not only the ones whose value
//     expression reads them), so this matches uniformly across the family.
//     Scale is the field checked — rather than Count or Sum, which every
//     histogram family (classic and exponential) carries — because it is
//     one of the four fields exclusive to the exponential encoding, and
//     FindHistogramField resolves it structurally (Role + HistogramField),
//     not by column name, so a deployment's own schema.Metrics naming
//     cannot defeat the match. Measured on the same CH 24.8
//     compat stack (2-vCPU-capped, matching the
//     compatibility/prometheus-floor CI runner), five repeated runs of the
//     range-mode histogram_stddev(<exp-hist>) fan-out batch: ~0.33s average
//     with the analyzer disabled against ~0.42s default — the same
//     direction as the original #2355 measurement, at the same low
//     (2-series) cardinality.
//
// The inspection is deep (chplan.WalkDeep's reach): a node nested inside a
// scalar-binding subtree (an Expr slot Walk does not follow) must still be
// found. The same fact gates SettingsRules.applyFacts' analyzer co-stamps, so
// the two never disagree about which plan the fix fired on.
func applyNativeHistogramAnalyzerFix(ctx context.Context, f planShapeFacts, rules SettingsRules) context.Context {
	if !rules.legacyAnalyzerStamped(f) {
		return ctx
	}
	return chclient.WithQuerySetting(ctx, settingEnableAnalyzer, 0)
}

// legacyAnalyzerStamped reports whether applyNativeHistogramAnalyzerFix
// stamps enable_analyzer=0 on the plan f was inspected from: the plan
// carries the hazard and the fleet still gains from the legacy analyzer
// (legacyAnalyzerPermitted). applyFacts reads the same answer, so its
// analyzer co-stamps are suppressed exactly when the fix fires.
func (r SettingsRules) legacyAnalyzerStamped(f planShapeFacts) bool {
	return f.nativeHistogramAnalyzerHazard && r.legacyAnalyzerPermitted()
}

// legacyAnalyzerPermitted reports whether the fleet still runs
// native-histogram plans under the legacy analyzer: no node refuses
// enable_analyzer=0 (AnalyzerMandatory) and at least one node runs a build
// on which the analyzer is not the faster planner
// (NativeHistogramAnalyzerFaster).
func (r SettingsRules) legacyAnalyzerPermitted() bool {
	return !r.AnalyzerMandatory && !r.NativeHistogramAnalyzerFaster
}

// settingGroupByTwoLevelThresholdBytes is the ClickHouse setting naming the
// aggregation-state size, in bytes, at which the aggregator abandons its
// single-level hash table and converts to the two-level one — which then
// emits its result as 256 bucket blocks instead of one. ClickHouse's own
// default is 50000000 (50 MB); a value of 0 DISABLES the byte threshold
// entirely rather than making it fire immediately (see system.settings'
// description: "0 - the threshold is not set"), which is why the stamped
// value below is 1 and not 0.
//
// perf-sentinel: memory-bounding — the block the aggregation emits is the
// block every array stage above it materialises its intermediates for, so
// this threshold is what sets an exp-histogram window query's peak. See
// expHistogramTwoLevelThresholdBytes for the measurement.
const settingGroupByTwoLevelThresholdBytes = "group_by_two_level_threshold_bytes"

// expHistogramTwoLevelThresholdBytes is the group_by_two_level_threshold_bytes
// cerberus stamps on a windowed exponential-histogram plan: 1 byte, the
// smallest value that still ARMS the threshold, so the aggregator converts to
// two-level at its first opportunity.
//
// One byte rather than a tuned size because the measurement says the value is
// insensitive anywhere below the conversion point and there is no honest
// number between "convert at once" and ClickHouse's own default. Real
// ClickHouse 26.6.4.55, the same exp-histogram panel query
// (`histogram_quantile(0.95, sum by (…) (rate(<exp-hist>[5m])))`, 10 series),
// peak memory_usage by threshold at 21 anchors: 1 B 26.50, 1 MB 26.48, 4 MB
// 26.48, 8 MB 26.50, 16 MB 157.38, 32 MB 157.38, 50 MB (default) 157.38 MiB.
// The curve is FLAT below the conversion point and steps straight to the
// unbounded fan-out above it, so any sub-knee value buys the same win; 1 buys
// it for every plan, including one whose per-group state is larger than a
// tuned constant would have anticipated. The knee itself moves with the plan
// -- it sat between 8 and 16 MB here and between 32 and 50 MB at 61 anchors on
// an earlier revision of the same lowering -- which is the other reason not to
// name a number near it.
//
// ClickHouse 26.8.36.3 keeps the same shape (#3986): at 61 anchors the same
// window peaks at 41.2 MiB stamped against 98.3 MiB at the default, as 26.6.8.7
// does at 41.1 against 94.0, so the 26.8 adaptive aggregator does not make the
// stamp redundant.
//
// Stamping it does NOT disable the sibling row threshold
// (group_by_two_level_threshold, default 100000 keys): ClickHouse converts
// when EITHER threshold trips, so leaving the row axis alone can only make
// conversion happen sooner, never later.
const expHistogramTwoLevelThresholdBytes = 1

// applyExpHistogramTwoLevelBound stamps
// group_by_two_level_threshold_bytes=expHistogramTwoLevelThresholdBytes on a
// plan carrying a WINDOWED exponential-histogram per-series grouping, so the
// aggregator hands the array stages above it 256 small blocks rather than one
// block holding every group's whole groupArray state.
//
// It is gated on BOTH:
//
//   - expHistogramTwoLevelEnabled — the boot-resolved
//     chopt.FeatureExpHistogramTwoLevel verdict (SettingsRules.ExpHistogramTwoLevel).
//     The feature carries no version floor (the setting predates cerberus's
//     minimum supported version by years), so this is an operator off-switch rather than a
//     compatibility gate; it exists because the stamp is a real execution-shape
//     change, not because an older server would reject the setting.
//   - f.expHistogramWindowGrouping — the plan shape, BOTH an
//     exponential-histogram node AND a per-anchor window fan-out (the two
//     conjuncts are explained below). This one is
//     load-bearing: two-level aggregation costs a FIXED ~18 MiB (the 256
//     sub-tables' own allocation) on an aggregation whose per-group state is
//     scalar, measured on real ClickHouse 26.6 as `sum by (event)
//     (rate(counter[5m]))` over 225 series going 6.69 -> 25.83 MiB and a bare
//     `sum by (event) (counter)` going 6.34 -> 23.88 MiB. Stamping this
//     globally would trade a 3.8x regression on cerberus's cheapest and most
//     common shapes for the win on its most expensive one.
//
// Like every other rule reachable from applySharedQuerySettings the setting is
// RESULT-EQUIVALENT — two-level aggregation emits the rows the single-level
// table would have emitted, in a different block partitioning — so an
// over-match costs memory, never correctness.
//
// The shape is the conjunction of an exponential-histogram node and a
// per-anchor window fan-out — the two conjuncts, and why neither alone is the
// predicate:
//
//   - *chplan.HistogramQuantileNative or *chplan.HistogramProjection proves
//     EXPONENTIAL. They are the two IR nodes exclusive to the exponential
//     (native) histogram lowering — the same pair
//     planHasNativeHistogramAnalyzerHazard matches, and for the same reason
//     (both carry the Scale / ZeroCount /
//     PositiveOffset / NegativeOffset field set no classic-histogram or
//     non-histogram node has). Alone they over-match a bare selector, which
//     builds no window state at all: measured, a bare exp-histogram selector
//     moved 18.15 -> 18.63 MiB, i.e. it paid the overhead and won nothing.
//   - *chplan.RangeBucketFanout proves WINDOWED — the per-series groupArray
//     stage fanned across an anchor grid, which is where the state that must
//     be split actually lives. Alone it over-matches the CLASSIC bucket-ladder
//     fold, which builds the same node from
//     internal/promql/histogram_quantile_classic_native.go and gains nothing:
//     measured, `histogram_quantile(0.95, sum by (le) (rate(<classic>[5m])))`
//     moved 75.00 -> 76.67 MiB.
//
// The INSTANT (single-anchor) exp-histogram shape is deliberately outside the
// predicate. It groups through a plain *chplan.Aggregate rather than a
// RangeBucketFanout (internal/promql/histogram_quantile_native_window.go's
// expHistogramValuedWindowStageBy), so recognising it would mean sniffing
// column names off a node type every head builds — and it would buy nothing:
// measured on real ClickHouse 26.6, the instant form of the same panel query
// was 22.90 MiB with the default threshold and 22.90 MiB forced. Excluded on
// the measurement, not on effort.
//
// A plan mixing a classic ladder and an exponential histogram satisfies both
// conjuncts through different nodes and is stamped. That is an accepted
// over-match, bounded by the classic ladder's own measured +2%; the
// alternative — proving the RangeBucketFanout found is the one BENEATH the
// exponential node — is machinery for a shape that pays 1.67 MiB to be wrong.
//
// A THIRD way to satisfy both conjuncts through the SAME node: a
// *chplan.RangeBucketFanout whose own RowType carries the exponential-only
// HistogramFieldScale column (histogram_count/_sum/_avg/_stddev/_stdvar/
// _fraction's range-mode lowering, internal/promql/histogram_value_fns.go —
// see applyNativeHistogramAnalyzerFix's own doc for why this family
// never reaches HistogramQuantileNative/HistogramProjection). It is windowed
// by construction (it IS the RangeBucketFanout), and its aggregation carries
// the identical eight-column exp-histogram argMax set as the merge path this
// threshold protects, so it is not an over-match: it is the same shape the
// two conjuncts already describe, discovered through one node instead of two.
//
// The inspection is deep (chplan.WalkDeep's reach): a node nested inside a
// scalar-binding subtree (an Expr slot Walk does not follow) must still be
// found, because the answer gates a memory bound.
func applyExpHistogramTwoLevelBound(ctx context.Context, f planShapeFacts, expHistogramTwoLevelEnabled bool) context.Context {
	if !expHistogramTwoLevelEnabled || !f.expHistogramWindowGrouping {
		return ctx
	}
	return chclient.WithQuerySetting(ctx, settingGroupByTwoLevelThresholdBytes, expHistogramTwoLevelThresholdBytes)
}

// classicBucketLayoutTwoLevelThresholdBytes is the
// group_by_two_level_threshold_bytes applyClassicBucketLayoutTwoLevelBound
// stamps on a plan carrying the classic-bucket stale-marker layout: 8 MiB.
//
// The layout's aggregate converts to two-level once its state passes the
// threshold. Converting costs a fixed amount of memory and CPU however few
// series the aggregate holds, so a small classic metric aggregated two-level
// at once pays for buckets it does not need. Above the threshold the
// aggregate holds enough series that spreading its output over the streams
// pays for itself. Replaying the served statements on ClickHouse 26.3.17.56:
//
//   - instant `sum by (le)` over 9 series of 4 samples (36 rows) peaked at
//     40.8 MiB with a 1-byte threshold and 5.4 MiB at 8 MiB, the same as
//     with the threshold unset;
//   - over 3000 series of 15 bounds and 20 samples, the instant `sum by (le)`
//     peaked at 66.0 MiB with 1 byte, 65.8 MiB at 8 MiB and 308 MiB unset;
//     the instant `{method="POST"}` selection 31.1, 30.9 and 155.1 MiB; the
//     range selection 110.6, 113.1 and 155.2 MiB. That selection's knee lies
//     between 16 and 32 MiB, where it peaked at 28.6 and 155.1 MiB.
//
// The 3000-series statements ran as fast at 8 MiB as at 1 byte. It is a
// constant of its own, not expHistogramTwoLevelThresholdBytes: the
// exponential-histogram window converts at once because its fan-out has no
// small case worth sparing.
const classicBucketLayoutTwoLevelThresholdBytes = 8 << 20

// applyClassicBucketLayoutTwoLevelBound stamps
// group_by_two_level_threshold_bytes=classicBucketLayoutTwoLevelThresholdBytes
// on a plan carrying the classic-bucket stale-marker layout's per-series
// aggregate (f.classicBucketLayout), when the classic_bucket_layout_two_level
// feature resolved in (classicBucketLayoutTwoLevelEnabled).
//
// The layout groups a `_bucket` selection's rows by series and carries every
// row through the aggregate as one groupArray of tuples, which the stages
// above expand again and fan out into one sample per bucket. A single-level
// aggregation hands its whole result up as one block, so on a server whose
// aggregator does not split that block, one thread runs the fan-out of every
// series. Two-level aggregation hands the result up in its buckets, which the
// pipeline spreads over its streams, once the aggregate's state passes
// classicBucketLayoutTwoLevelThresholdBytes. The setting applies to every
// aggregation of the statement; the plan-shape gate keeps it off every
// statement without the layout. It is RESULT-EQUIVALENT, like every rule
// reachable from applySharedQuerySettings.
//
// On a plan that also carries a windowed exponential-histogram grouping
// stamped by applyExpHistogramTwoLevelBound (expHistogramTwoLevelEnabled),
// the rule stamps nothing: the setting is one per statement, and that
// window's 1-byte threshold, which converts every aggregation of the
// statement at once, wins over the layout's.
func applyClassicBucketLayoutTwoLevelBound(
	ctx context.Context, f planShapeFacts, classicBucketLayoutTwoLevelEnabled, expHistogramTwoLevelEnabled bool,
) context.Context {
	if !classicBucketLayoutTwoLevelEnabled || !f.classicBucketLayout {
		return ctx
	}
	if expHistogramTwoLevelEnabled && f.expHistogramWindowGrouping {
		return ctx
	}
	return chclient.WithQuerySetting(ctx, settingGroupByTwoLevelThresholdBytes, classicBucketLayoutTwoLevelThresholdBytes)
}

// settingEnableAdaptiveAggregator is the ClickHouse 26.8+ setting that turns
// on the adaptive GROUP BY aggregator (ClickHouse#111459, on by default from
// 26.8): each thread's local hash table freezes at
// adaptive_aggregator_freeze_threshold keys or
// adaptive_aggregator_freeze_threshold_bytes of state, and every later key is
// routed into a per-bucket backlog the bucket-parallel merge aggregates.
//
// perf-sentinel: memory-bounding — on a sample window the backlogs hold every
// row of a rare key, its series labels included, until the merge, which is
// what raises the window's peak on 26.8. See
// applyHistogramAdaptiveAggregatorOff for the measurement.
const settingEnableAdaptiveAggregator = "enable_adaptive_aggregator"

// histogramAdaptiveAggregatorDisabled is the enable_adaptive_aggregator value
// applyHistogramAdaptiveAggregatorOff stamps: the setting is a boolean, and 0
// turns the adaptive aggregator off, so each thread aggregates into its own
// table without freezing it into backlogs.
const histogramAdaptiveAggregatorDisabled = 0

// settingAdaptiveAggregatorFreezeThresholdBytes is the ClickHouse 26.8+
// setting that freezes a thread's local hash table once its state passes that
// many bytes, 4 MiB by default, however few keys it holds.
//
// perf-sentinel: memory-bounding — a LogQL window's few series reach the byte
// limit through their sample arrays, and every later series' rows are then
// staged with their labels until the merge. See
// applyHistogramAdaptiveAggregatorOff for the measurement.
const settingAdaptiveAggregatorFreezeThresholdBytes = "adaptive_aggregator_freeze_threshold_bytes"

// adaptiveAggregatorNoByteLimit is the value of
// settingAdaptiveAggregatorFreezeThresholdBytes that switches the byte limit
// off: a table then freezes on its key count alone
// (adaptive_aggregator_freeze_threshold, 16384 by default).
const adaptiveAggregatorNoByteLimit = 0

// applyHistogramAdaptiveAggregatorOff bounds what ClickHouse 26.8's adaptive
// aggregator costs a per-series sample window: enable_adaptive_aggregator=0
// on a PromQL or TraceQL plan, and
// adaptive_aggregator_freeze_threshold_bytes=0 on a LogQL one, which keeps
// the aggregator (see below). It stamps a plan whose every sample reduction is
// a sample window or sits above one: the plan carries a sample window
// (planShapeFacts.sampleWindow, the nodes sampleWindowNode matches) and no
// sample reduction without a window beneath it
// (planShapeFacts.foreignSampleReduction). A PromQL or TraceQL plan that
// reduces its windows' output into many groups, or whose windows stage
// nothing, gets neither setting (see below). It applies only when the
// boot-resolved chopt.FeatureHistogramAdaptiveAggregatorOff verdict
// (SettingsRules.HistogramAdaptiveAggregatorOff) is on.
//
// A window reads many rows per series, and the adaptive aggregator stages
// every row whose series a frozen table does not hold with a copy of the
// series' labels. Measured on ClickHouse 26.8.36.3 over the perf-nightly
// sample, query_range, median of 3 runs with no hash-table statistics (a
// statement not run before, as when a panel's window moves), peak
// memory_usage in MiB and CPU in seconds:
//
//	shape                                                 unstamped    stamped
//	classic histogram_quantile by route over rate()       541 / 12.1   210 / 9.2
//	sum by (reason) (avg_over_time(<gauge>[5m]))          534 / 8.7    153 / 6.6
//	sum by (method) (<counter>), instant                  213 / 5.5    119 / 5.2
//	histogram_quantiles over rate(<exp>[5m])              319          185
//
// The instant row reads a synthetic counter of 200,000 series, and the last
// row is the median of 7 warm runs. A shape whose series fit the
// frozen tables stages nothing and costs the same either way.
//
// # LogQL
//
// A LogQL window's series are the labels a parser extracts from each line, so
// a query over request ids or durations has about one sample per series.
// Per-thread tables then hold every series, and the merge builds a second
// copy of each, which the adaptive aggregator avoids. A window with few series
// and many samples freezes only on the byte limit, through its sample arrays,
// so without that limit it stages nothing. Measured on ClickHouse 26.8.48.11
// over 1M lines, `sum(...)` over an instant 5m window, 6 threads, median of 5
// runs with no hash-table statistics and exact accounting
// (max_untracked_memory=0), peak in MiB:
//
//	shape                      samples per series   default   aggregator off   no byte limit
//	sum_over_time, unwrap                       1       388              544             399
//	rate                                        1       308              603             318
//	sum_over_time, unwrap                       4       350              262             361
//	sum_over_time, unwrap                      10       296              180             180
//	sum_over_time, unwrap                    1000       234              102             101
//	rate                                     1000       181               77              68
//
// Between two and about fifteen samples per series, with more series than a
// table freezes at, switching the aggregator off would peak lower still. The
// query language decides, because the plan does not carry the number of
// samples per series and PromQL's scrape interval makes one sample per series
// the exception there.
//
// # Many groups above a window
//
// A range query keeps one group per step of everything it groups by, so the
// groups above a window can outnumber its series many times over. Per-thread
// tables keep up to one copy per thread of each, the adaptive aggregator one
// in all. The setting covers the whole statement, so it is left as the server
// runs it where such groups are expected:
//
//   - where a vector match on(...) or ignoring(...) some labels, or another
//     aggregate, groups the output of a window again
//     (planShapeFacts.wideWindowReduction);
//   - where no window gains from the stamp (planShapeFacts.stagingWindow). The
//     adaptive aggregator takes no LowCardinality key, and a range query's
//     latest-sample grid keys on the metric name, which its lowering casts to
//     one (internal/promql's closedStaleResampleInput): the column is a String
//     in the stock collector exporter's tables. Over a String name the second
//     query below stages its window's rows and peaks at 318 MiB.
//
// Measured on 26.8.48.11, query_range over 1 h at a 60 s step, 20,000 series
// scraped every 60 s into four parts, 8 threads, with no hash-table statistics
// and exact accounting, median of 3 runs, peak in MiB and CPU in seconds:
//
//	query, x a gauge, c a counter                     groups   unstamped   aggregator off
//	max by (instance) (x)                             10,000   170 / 5     299 / 6
//	max(sum by (instance) (x))                        20,000   185 / 5     269 / 5
//	max by (instance) (x) + on(instance)
//	    max by (instance) (x)                         10,000   391 / 24    528 / 38
//	max by (instance) (x) and on(instance)
//	    max by (instance) (x)                         10,000   311 / 20    528 / 25
//	sum by (instance) (rate(c[5m])) / on(instance)
//	    sum by (instance) (rate(c[5m]))               10,000   435 / 21    542 / 33
//	the same match                                       500   288 / 9     260 / 7
//	the same match over increase()                    10,000   406 / 22    529 / 40
//	the same match over increase()                       500   263 / 9     192 / 10
//
// A match on every label and a set operator keep the stamp above a window that
// gains from it, which costs many groups less than it saves few. Unstamped and
// stamped, sum by (instance) (increase(c[5m])) divided by itself peaks at 432
// and 453 MiB over 10,000 groups, 263 and 201 over 500; joined to itself by
// `and`, at 495 and 475, 480 and 344.
//
// The plan does not show the number of groups. No other setting tells the two
// ends apart: adaptive_aggregator_freeze_threshold_bytes=0 leaves the windows
// staging, and a higher key limit keeps more copies of the groups above.
//
// An exponential-histogram window keeps the aggregator off whatever reads it,
// because each row it would stage carries whole bucket arrays.
//
// A classic histogram_quantile keeps the aggregator off: its lowering stacks
// aggregates too, but over the merged buckets, whose groups are few.
//
// A cross-series merge above the window keeps the stamp, and at the guards'
// admitted ceilings it costs nothing. Measured on 26.8.36.3 at the 1 GiB
// default cap, `histogram_quantile(0.9, sum by (route) (rate(<exp>[5m])))`
// with every series in one merge group, a 15 s scrape and 160 buckets,
// unstamped / stamped, median of 5 warm runs:
//
//	query                                      series   width  unstamped  stamped
//	instant                                      1000     160      406.8    409.3
//	instant (maxHistogramMergeCostUnits ceiling)  2300     160      802.2    804.5
//	query_range, 1 h at 60 s                        6     160       54.6     54.5
//	query_range, 1 h at 60 s                       60      40      115.5    115.5
//
// The query_range rows sit at the RangeBucketFanout collapsed-payload bound
// (rangeBucketFanoutFoldCostUnitsPerGiB), which refuses 8 series at width
// 160 and 80 at width 40 before the merge bound is reached.
//
// The setting covers every subquery of the statement, and switching the
// adaptive aggregator off is a loss on two reductions no window sits under:
//
//   - the instant classic histogram_quantile by route: 70 MiB unstamped and
//     82 stamped over the bare selector, 81 and 106 over rate(), whose
//     instant window collects whole bucket arrays;
//   - the instant bare exponential selector merged by `sum by (route)` at
//     2000 series x 160 buckets, the maxHistogramMergeCostUnits calibration
//     shape: 797 MiB unstamped, 1028 stamped, past the 1 GiB default cap.
//
// So a statement that pairs a window with any such reduction, for example a
// binary operation between a rate() and an instant bare-selector quantile, gets no stamp.
//
// Like every rule reachable from applySharedQuerySettings the setting is
// RESULT-EQUIVALENT: both aggregation paths emit the same groups with the same
// states, so an over-match costs memory, never correctness.
func applyHistogramAdaptiveAggregatorOff(ctx context.Context, f planShapeFacts, enabled bool) context.Context {
	if !enabled || !f.sampleWindow || f.foreignSampleReduction {
		return ctx
	}
	if f.planLanguage == telemetry.QLLogQL {
		return chclient.WithQuerySetting(ctx, settingAdaptiveAggregatorFreezeThresholdBytes, adaptiveAggregatorNoByteLimit)
	}
	histogram := f.classicHistogramQuantile || f.histogramWindow
	if !histogram && (f.wideWindowReduction || !f.stagingWindow) {
		return ctx
	}
	return chclient.WithQuerySetting(ctx, settingEnableAdaptiveAggregator, histogramAdaptiveAggregatorDisabled)
}

// EligibleForLazyMaterialization reports whether plan carries exactly one
// Limit node whose Input is a bare *chplan.OrderBy — the top-N-by-sort shape
// ClickHouse's lazy-materialization optimizer targets — with a positive
// Count, returning that Count so the caller can size
// query_plan_max_limit_for_lazy_materialization to the REQUEST's own limit.
//
// Sizing the knob to the request's own limit (rather than a fixed ceiling)
// matters because a knob BELOW the query's actual LIMIT silently falls back
// to eager reads — verified on a live chDB probe (see
// chopt.FeatureLazyMaterialization) — so tracking the exact value is the
// only sizing that never under-shoots as a caller's limit varies (Tempo's
// own maxSearchRecentLimit / SearchTraceLimit callers already cap the
// UPPER bound; this just carries whatever they resolved).
//
// The inspection is deep (chplan.WalkDeep's reach), so a Limit(OrderBy(...))
// nested inside a scalar subquery's Expr slot is still found.
//
// Zero or more than one match returns ok=false: with none there is nothing
// to stamp, and with more than one there is no single Count to size the
// knob to (a plan this rule does not attempt to reason about) — the setting
// is result-equivalent regardless, so under-matching only costs a missed
// win, never correctness.
//
// Exported (rather than the package-local rest of this file's unexported
// eligibleFor* predicates) so a language head's own regression test can
// confirm ITS lowering's plan shape actually qualifies, not merely a
// synthetic analog: internal/engine cannot import internal/logql or
// internal/api/tempo to build that plan itself (both import internal/engine,
// so the reverse edge would cycle), so the check has to run from the
// consuming package's test instead.
func EligibleForLazyMaterialization(plan chplan.Node) (limit int64, ok bool) {
	return inspectPlanShape(plan, "").lazyMaterializationLimit()
}

// eligibleForAggregationInOrder reports whether plan's single Aggregate has a
// GROUP BY that is a genuine bare-column prefix of its scanned table's
// sorting key. The check is deliberately conservative: it returns false on
// ANY shape it can't prove eligible, because a wrong stamp would change
// execution strategy on a query whose GROUP BY is NOT sort-key-aligned (still
// result-correct, but not the intended win, and a false signal to operators
// mining query_log).
//
// Eligibility requires ALL of:
//
//   - exactly one Aggregate node in the plan (the plain metrics/aggregation
//     shape). Zero Aggregates means nothing to order; multiple Aggregates
//     (nested second-stage rollups, compare ops) make "the" group key
//     ambiguous against a single sort key, so it bails.
//   - the Aggregate's GROUP BY is non-empty and every key is a BARE column
//     reference (chplan.ColumnRef with no Qualifier). A function-of-column
//     or a join-qualified key can't be matched against the bare-column sort
//     prefix, so any non-bare key disqualifies.
//   - the plan reads exactly ONE physical table (one Scan, no UnionTables,
//     no second Scan from a join). A union/join has no single sort key to be
//     a prefix of.
//   - the GROUP BY column-name sequence is an ordered prefix of that table's
//     sorting key (sortingKeyPrefixFor): the one the deployed table carries,
//     as the request's SchemaStrategies report it, else the one cerberus
//     provisions.
func (r SettingsRules) eligibleForAggregationInOrder(f planShapeFacts, strategies chsql.SchemaStrategies) bool {
	agg, ok := f.singleAggregate()
	if !ok {
		return false
	}
	groupCols, ok := bareGroupByColumns(agg)
	if !ok || len(groupCols) == 0 {
		return false
	}
	table, ok := f.singleScanTable()
	if !ok {
		return false
	}
	sortKey := r.sortingKeyPrefixFor(table, strategies)
	return isOrderedPrefix(groupCols, sortKey)
}

// predicateStableForConditionCache reports whether plan is a read path the
// query condition cache can help: it must carry an actual WHERE predicate (a
// chplan.Filter node over a Scan) so there is a granule-selection result to
// cache and reuse on a later identical-predicate query. On the builds the
// feature resolves on the cache is result-equivalent, so this gate is purely
// about "is there a predicate worth caching"; it is deliberately conservative — a plan with no
// Filter (a bare full-table scan) gains nothing from the condition cache, so
// the setting is not stamped there. A union/multi-table plan still qualifies
// as long as it filters: the cache is keyed per data part, so it composes
// across the scanned tables without correctness risk.
//
// The whole rule is additionally gated upstream by ConditionCache, which only
// resolves in on ClickHouse >= 25.3 outside the known-unsafe builds, so this
// never fires on an older or known-defective server.
func predicateStableForConditionCache(f planShapeFacts) bool {
	return f.spineHasFilter && f.spineHasScan
}

// eligibleForTraceIDBitmapFilter reports whether plan carries a predicate or
// join keyed on the TraceId column ANYWHERE in its tree — cerberus's real
// emitted shapes (cerberus issue #2767), not merely a synthetic top-level
// equality:
//
//   - a top-level equality (chplan.Binary{Op: OpEq}) against TraceId, the
//     Tempo trace-by-id GET handler's shape (internal/api/tempo/handler.go);
//   - a flat membership test (chplan.InList), the /api/search root-lookup's
//     `TraceId IN (<literal ids>)` shape (internal/api/tempo/root_lookup.go);
//   - a subquery membership test (chplan.InSubquery) or the structure-tab's
//     top-N gate (chplan.BoundedTraceScope), both `TraceId IN (<subquery>)`
//     shapes (internal/chplan/bounded_trace_scope.go);
//   - a chplan.StructuralJoin, whose recursive closure walks the spans table
//     keyed on TraceIDColumn by construction even though (per walk_deep.go's
//     nodeExprs) it carries no Expr-typed field to inspect — every TraceQL
//     structural query (`>`, `<`, `>>`, `<<`) lowers to one, and its emitted
//     SQL is the `WITH RECURSIVE` shape the issue calls out by name.
//
// The inspection composes WalkDeep's reach with every node's own
// expressions, so a predicate buried inside an InSubquery's own Subquery
// plan — invisible to a plain [chplan.Walk] — is still found. The trace-id
// column f was inspected against is r.Traces.TraceIDColumn; an empty name
// matches nothing.
func (r SettingsRules) eligibleForTraceIDBitmapFilter(f planShapeFacts) bool {
	if r.Traces.TraceIDColumn == "" {
		return false
	}
	return f.hasStructuralJoin || f.traceIDPredicate
}

// traceIDPredicateExpr reports whether e itself (not its children — the
// caller's InspectExpr walk already visits those independently) is a
// predicate that tests traceIDColumn for equality or membership.
func traceIDPredicateExpr(e chplan.Expr, traceIDColumn string) bool {
	switch v := e.(type) {
	case *chplan.Binary:
		return v.Op == chplan.OpEq && (isTraceIDColumnRef(v.Left, traceIDColumn) || isTraceIDColumnRef(v.Right, traceIDColumn))
	case *chplan.InList:
		return isTraceIDColumnRef(v.Left, traceIDColumn)
	case *chplan.InSubquery:
		return isTraceIDColumnRef(v.Left, traceIDColumn)
	case *chplan.BoundedTraceScope:
		return v.TraceIDColumn == traceIDColumn
	default:
		return false
	}
}

// isTraceIDColumnRef reports whether e is a bare (unqualified) column
// reference to traceIDColumn. A qualified reference (e.g. `R.TraceId` off a
// join side) is deliberately excluded: it never appears as a raw
// TraceId-only predicate cerberus emits for a lookup or membership test,
// only inside StructuralJoin's own recursive step, which this function's
// caller matches by NODE TYPE instead (see eligibleForTraceIDBitmapFilter).
func isTraceIDColumnRef(e chplan.Expr, traceIDColumn string) bool {
	ref, ok := e.(*chplan.ColumnRef)
	return ok && ref.Qualifier == "" && ref.Name == traceIDColumn
}

// bareGroupByColumns returns the GROUP BY keys of agg as the stored column
// names they read, in order. ok is false (and the slice nil) if ANY key is
// not a bare, unqualified chplan.ColumnRef, or names a column the plan below
// the Aggregate computes rather than passes through from the Scan
// (storedColumnBelow).
func bareGroupByColumns(agg *chplan.Aggregate) (cols []string, ok bool) {
	cols = make([]string, 0, len(agg.GroupBy))
	for _, e := range agg.GroupBy {
		ref, isRef := e.(*chplan.ColumnRef)
		if !isRef || ref.Qualifier != "" {
			return nil, false
		}
		stored, isStored := storedColumnBelow(agg.Input, ref.Name)
		if !isStored {
			return nil, false
		}
		cols = append(cols, stored)
	}
	return cols, true
}

// storedColumnBelow follows the column name down through the Filters and
// Projects under an Aggregate to the Scan, and returns the stored column it
// reads. A Project that renames a bare column is followed through the
// rename. ok is false when a Project computes the column (an
// `Attributes` rebuilt by mapConcat is not the stored `Attributes` the
// sorting key orders by, however it is aliased), replaces it, or does not
// carry it, and for any other node between the Aggregate and the Scan.
func storedColumnBelow(n chplan.Node, name string) (stored string, ok bool) {
	for {
		switch v := n.(type) {
		case *chplan.Scan:
			return name, true
		case *chplan.Filter:
			n = v.Input
		case *chplan.Project:
			if len(v.Projections) == 0 {
				if slices.ContainsFunc(v.Replacements, func(p chplan.Projection) bool { return p.Alias == name }) {
					return "", false
				}
				n = v.Input
				continue
			}
			i := slices.IndexFunc(v.Projections, func(p chplan.Projection) bool { return projectionOutputName(p) == name })
			if i < 0 {
				return "", false
			}
			ref, isRef := v.Projections[i].Expr.(*chplan.ColumnRef)
			if !isRef || ref.Qualifier != "" {
				return "", false
			}
			name, n = ref.Name, v.Input
		default:
			return "", false
		}
	}
}

// projectionOutputName is the column name a projection yields: its alias,
// or, unaliased, the name of the column it selects.
func projectionOutputName(p chplan.Projection) string {
	if p.Alias != "" {
		return p.Alias
	}
	if ref, ok := p.Expr.(*chplan.ColumnRef); ok {
		return ref.Name
	}
	return ""
}

// sortingKeyPrefixFor maps a scanned table name to its bare-column
// sorting-key prefix. The deployed key the boot requirements check read for
// the table (strategies.SortingKeyPrefixes) wins; a table it did not read
// falls back to the key cerberus provisions it with, from the configured
// schema. An unknown table (renamed, or a table cerberus doesn't model the
// sort key for) returns nil, so the prefix check fails closed and the
// setting is not stamped.
func (r SettingsRules) sortingKeyPrefixFor(table string, strategies chsql.SchemaStrategies) []string {
	if deployed, ok := strategies.SortingKeyPrefixes[table]; ok {
		return deployed
	}
	switch table {
	case r.Metrics.GaugeTable, r.Metrics.SumTable, r.Metrics.HistogramTable,
		r.Metrics.ExpHistogramTable, r.Metrics.SummaryTable:
		return r.Metrics.SortingKeyPrefix()
	case r.Traces.SpansTable:
		return r.Traces.SortingKeyPrefix()
	case r.Logs.LogsTable:
		return r.Logs.SortingKeyPrefix()
	default:
		return nil
	}
}

// eligibleForResultCache reports whether plan's evaluated windows have ALL
// fully CLOSED as of now, so ClickHouse's query result cache
// (use_query_cache) can safely serve a cached answer for it without ever
// risking a stale live-edge tail.
//
// This answers ONE of the two questions a result-cache stamp has to answer,
// and only one: is the window closed enough that a cached answer cannot go
// stale? The other — will ClickHouse's cache accept this STATEMENT at all? —
// is not knowable from the plan and is not attempted here. ClickHouse answers
// it itself, vetoing any statement carrying a function its cache classifies as
// non-deterministic (arrayJoin, which every non-native range lowering emits to
// fan samples across the step grid, is one) or reading a system table (the
// `system.one` of an ungrouped TraceQL metrics query), and
// chclient.WithResultCacheSetting co-stamps
// query_cache_nondeterministic_function_handling=ignore and
// query_cache_system_table_handling=ignore so that veto costs a
// cache miss rather than the query. Reading ClickHouse's own handling as
// redundant defense-in-depth behind this gate — rather than as the second,
// load-bearing half of the decision — is what made cerberus issue #2895:
// under the server's `throw` default the veto failed fully-closed-window
// range queries outright, and the error rate tripped the chclient circuit
// breaker into a lane-wide compatibility regression.
//
// Eligibility requires ALL of:
//
//   - at least one range-mode (Step > 0) chplan.GridCarrier anywhere in the
//     plan — the query_range shape the result cache targets. A plan with
//     none (an instant query, or a metadata-only plan with no eval grid at
//     all — internal/api/prom's /api/v1/labels, /api/v1/series, and similar
//     metadata routes dispatch straight through chclient.Client.Query /
//     QueryStrings, never through the engine's execute seam this rule lives
//     on, so they never even reach this function) is conservatively NOT
//     eligible: there is no window to prove closed.
//   - EVERY range-mode carrier's Start and End are concrete, non-zero
//     timestamps. The zero time.Time is the codebase-wide sentinel for
//     "resolve at emit time" (chplan.checkPredictedGrid and siblings in
//     reanchor.go all test Start.IsZero() && End.IsZero() the same way) —
//     nativeGridTimeBoundFrag and timeOrNowFrag
//     (internal/chsql/range_window.go) both render a bare `now()` /
//     `now64(9)` SQL call for a zero Start/End, so a zero-time carrier's
//     window is NOT fixed at all: it resolves to whenever ClickHouse happens
//     to execute the query, which is exactly the live-edge case this gate
//     exists to exclude.
//   - EVERY range-mode carrier's End is strictly before now minus ingestLag:
//     the window has fully closed and the deployment's own ingest pipeline
//     has had time to land every row for it.
//
// Defense in depth, verifying EXHAUSTIVELY rather than assuming: even after
// the above, f.hasNowExpr additionally rejects a plan carrying a literal
// now()/now64() FuncCall ANYWHERE in its Expr tree. PromQL's time() builtin
// lowers to exactly that shape (internal/promql/synthetic.go's lowerTime)
// before the range-mode synthetic-vector rewrite (rewriteAnchorRefs)
// replaces it with an anchor_ts column reference — so this second,
// independent leg catches any residual non-deterministic expression the grid
// check above cannot see, rather than trusting that every lowering path
// already runs that rewrite.
//
// The DATA edge is judged, not the request grid's End. A selector's `offset`
// moves the rows a carrier reads, and PromQL accepts a NEGATIVE offset, which
// shifts evaluation FORWARD — `foo offset -1h` over a request grid ending at
// 11:50 reads up to 12:50. Judging End alone stamped the cache on a window
// that had not closed and could not have, which is the whole property this
// gate exists to prove. An instant-mode carrier's data edge counts too (an
// `@`-pinned window rides an instant-shape carrier beside the request's own
// closed StepGrid and is exactly as able to sit at the live edge), while its
// Start carries no request-grid meaning and does not make the query
// range-mode (chplan.GridCarrier's own doc) — see planShapeFacts'
// result-cache window facts for how the inspection records each half.
//
// f.hasNowExpr covers the two chplan function ids (chplan.FnNow,
// chplan.FnNow64) that ever render a non-deterministic ClickHouse call.
// internal/chplan/fn.go has no other nondeterministic entry point reachable
// from PromQL/LogQL/TraceQL lowering (no rand/uuid/… function id exists in
// the registry at all), so these two exhaust the search — verified by
// inspection of chplan's Fn constant table, not merely assumed. The
// inspection reaches every sub-expression of every node's own Expr-typed
// fields, at every depth including inside an embedded ScalarSubquery, so it
// is exhaustive over every expression anywhere in the plan.
func eligibleForResultCache(f planShapeFacts, now time.Time, ingestLag time.Duration) bool {
	if f.rangeCarriers == 0 || f.zeroDataEnd || f.zeroRangeGrid || f.timeShifted {
		return false
	}
	if !f.latestDataEnd.Before(now.Add(-ingestLag)) {
		return false
	}
	return !f.hasNowExpr
}

// isOrderedPrefix reports whether group is a non-empty ordered prefix of
// sortKey: len(group) <= len(sortKey) and group[i] == sortKey[i] for all i.
// An empty group or an empty sortKey is never a valid prefix here.
func isOrderedPrefix(group, sortKey []string) bool {
	if len(group) == 0 || len(group) > len(sortKey) {
		return false
	}
	for i := range group {
		if group[i] != sortKey[i] {
			return false
		}
	}
	return true
}
