// mutation-phases.mjs — the single source of truth for the `mutation` lane's
// phase partition (mutation.yml's `mutate` strategy.matrix).
//
// Each entry is one gremlins run: a `scope` package (walked recursively), an
// optional scope-relative RE2 alternation carving that scope into sibling legs,
// a `workers` cap, and the `--threshold-efficacy` bar the leg must clear. The
// keys are the matrix keys mutation.yml interpolates as `matrix.scope` /
// `matrix.workers` / `matrix.exclude_files` / `matrix.efficacy` /
// `matrix.phase`, so this table renders straight into `strategy.matrix.include`.
//
// It lives in JS rather than inline YAML because mutation-matrix.mjs has to
// REASON about it — selecting the legs an ordinary PR's diff actually touches,
// and asserting the file regexes stay RE2-safe — and a workflow `include:`
// block is data the workflow cannot read back.
//
// include_files vs exclude_files (cerberus issue #2814)
// ----------------------------------------------------
// A leg names its file set one way or the other, never both, and which one it
// picks is decided by its ROLE in the scope, not by taste:
//
//   - A CURATED leg — one of several siblings sharing a scope, owning a small
//     hand-balanced set — uses `include_files`, an allowlist. Expressing the
//     same ownership as a denylist means naming every OTHER file in the
//     package, including files that do not exist yet, and that is precisely
//     what broke: a brand-new file matched none of its siblings' hand-written
//     denylists, so EVERY curated leg claimed it at once, a hard
//     `ownershipViolations` failure that surfaced only once CI ran and needed
//     N separate regexes hand-patched to clear. It happened twice in one
//     evening on two different new internal/chsql emitters. An allowlist
//     cannot make that mistake: a new file simply is not in it.
//
//   - The scope's CATCH-ALL leg — exactly one per scope — uses `exclude_files`,
//     naming its siblings' files and claiming everything else. That is what
//     makes a new file land somewhere by default instead of nowhere, and why
//     the catch-all is the one leg that must keep no positive file list to
//     fall out of sync.
//
// gremlins itself only understands `--exclude-files`, so resolvePhases
// (mutation-matrix.mjs) translates every allowlist into the equivalent denylist
// at emit/dump time by walking the scope's real files. That walk is where a new
// file gets classified for free: it matches no allowlist, lands in every
// curated leg's DERIVED denylist, and falls through to the catch-all. No hand
// edit anywhere.
//
// The cost of an allowlist is that it goes stale silently — a name left behind
// by a deleted or renamed file shrinks the leg without tripping the
// exactly-one-owner invariant. `tableViolations` therefore re-derives each
// allowlist from the tree and fails when the two disagree, so the staleness is
// a PR-time error rather than a drifting efficacy denominator.
//
// node: builtins only — no npm deps, no setup-node needed.

import { laneHarnessClosure } from './lib/lane-harness.mjs';

// Every leg clears the same bar, and this is the only place a bar is declared.
// `.gremlins.yaml` carries none: its former top-level `threshold-efficacy` was
// a key gremlins never read, so the whole-repo floor it advertised for `just
// mutate` never existed. The bar is per-leg so one weak package cannot hide
// behind a strong one in a repo-wide average.
const EFFICACY = 95;

// gremlins' default fan-out is runtime.NumCPU(). DEFAULT_WORKERS keeps it;
// SERIAL_WORKERS caps a leg at one concurrent `go test` cycle, which is what
// the heavy parser/lowering legs need to stay under the ubuntu-latest memory
// ceiling (see the phase4 rationale blocks below).
const DEFAULT_WORKERS = 0;
const SERIAL_WORKERS = 1;

// Canonical production ownership is deliberately independent of both the
// registry lane and the phase partition. A synchronized deletion from those
// two mutable declarations must still fail validation against this anchor.
export const MUTATION_PRODUCTION_GLOBS = Object.freeze([
  'internal/chplan/**',
  'internal/chsql/**',
  'internal/logql/**',
  'internal/optimizer/**',
  'internal/promql/**',
  'internal/qlcommon/**',
  'internal/spansscan/**',
  'internal/traceql/**',
]);

export const PHASES = [
  { phase: 'phase1', scope: './internal/chplan', efficacy: EFFICACY, workers: DEFAULT_WORKERS },

  // ---------------------------------------------------------------------------
  // phase2 — eight sibling legs over ./internal/chsql (rebalanced from four by
  // cerberus issue #4861; from three before that by #2636).
  //
  // Unsharded, phase2 was originally the mutation lane's sole critical path:
  // 936 executed mutants at ~2.4s each put it at 38 minutes while the
  // next-slowest leg (phase4-promql) finished in 13. A three-way split, then a
  // four-way one balanced at 356/355/353/354 (main run 34654726682), followed.
  //
  // The package then grew past the four-way split. spanset_chain_fold.go alone
  // brought 193 executed mutants, and every new file lands in the catch-all, so
  // phase2-other reached 1,139 and was cancelled at the 90-minute job timeout
  // on every run that reached it (main runs 49242159857, 49260701530,
  // 49289974960, 49349849482). The three curated legs had grown to 410-450
  // executed mutants each, and ran 48-76 minutes on those same main runs
  // (6.1-9.0 executed mutants a minute) — close enough to the cap that one slow
  // runner would cancel them too.
  //
  // Re-measured at main bc3b29078 by counting, per file, the mutants gremlins'
  // token table generates on the lines the package's own untagged
  // `go test -cover` profile reaches — the population a real run executes, the
  // RUNNABLE set of `gremlins unleash --dry-run`. The package carries 2,342.
  // The count reads 6.6% under the executed totals main run 49349849482 logged
  // for the same files, uniformly enough to balance by. Greedy
  // largest-file-first assignment to the smallest running total (stable ties
  // in table order) over eight legs lands at 292-294 each: about 51 minutes at
  // the slowest measured rate, half the job timeout. The leg names are
  // anchors only: builder.go and range_window.go are the two largest files
  // and seed the two legs named after them; the other names carry no theme.
  //
  // Unlike the phase4-logql split, this one is NOT a memory-ceiling workaround
  // — chsql's test binary links no heavy parser graph and no leg has ever
  // OOM'd. It is a pure wall-clock split, so the legs keep gremlins' default
  // fan-out.
  //
  // Rebalance by re-measuring, never by moving a file to keep a shard above the
  // bar. Shard boundaries chosen to hide a weak file are the same evasion as
  // relaxing `efficacy` — both leave the tests that failed to kill a mutant
  // exactly as weak, and only change which number reports it.
  {
    phase: 'phase2-builder',
    scope: './internal/chsql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // builder(254) + lwr_fanout_bound(19) + range_bucket_grid_native_bound(10) +
    // child_schema_columns(6) + rate_window_fanout_bound(4) = 293.
    include_files:
      '^(builder|child_schema_columns|lwr_fanout_bound|range_bucket_grid_native_bound|rate_window_fanout_bound)\\.go$',
  },
  {
    phase: 'phase2-range',
    scope: './internal/chsql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // range_window(231) + range_window_downsample_tier(23) + histogram_quantile(18) +
    // trace_lookup_filter(12) + emit_shared_subplan(6) + schema_strategies(2) +
    // distinct_attr_keys(1) = 293.
    include_files:
      '^(distinct_attr_keys|emit_shared_subplan|histogram_quantile|range_window|range_window_downsample_tier|schema_strategies|trace_lookup_filter)\\.go$',
  },
  {
    phase: 'phase2-compare',
    scope: './internal/chsql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // spanset_chain_fold(193) + aggregate_range_lwr_fusion(33) + anchor_grid(23) +
    // range_window_fixed_accumulator(20) + range_window_grid_native_instant(12) +
    // histogram_vector_join(7) + range_window_stale_resample(6) = 294.
    include_files:
      '^(aggregate_range_lwr_fusion|anchor_grid|histogram_vector_join|range_window_fixed_accumulator|range_window_grid_native_instant|range_window_stale_resample|spanset_chain_fold)\\.go$',
  },
  {
    phase: 'phase2-a',
    scope: './internal/chsql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // emit_node(113) + nested_set_annotate(46) + range_window_fused(35) +
    // histogram_projection(29) + search_trace_limit(25) + query_exemplars(20) +
    // absent_over_time(12) + histogram_quantile_rankwalk_native(8) +
    // histogram_float_vector_join(4) + histogram_materialize(1) = 293.
    include_files:
      '^(absent_over_time|emit_node|histogram_float_vector_join|histogram_materialize|histogram_projection|histogram_quantile_rankwalk_native|nested_set_annotate|query_exemplars|range_window_fused|search_trace_limit)\\.go$',
  },
  {
    phase: 'phase2-b',
    scope: './internal/chsql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // regex_invalid_utf8(101) + emit_row_chain(49) + structural_join(36) + vector_set_op(34) +
    // range_lwr(26) + histogram_quantiles(20) + chosen_traces(15) + metrics_second_stage(7) +
    // range_window_input_schema(4) = 292.
    include_files:
      '^(chosen_traces|emit_row_chain|histogram_quantiles|metrics_second_stage|range_lwr|range_window_input_schema|regex_invalid_utf8|structural_join|vector_set_op)\\.go$',
  },
  {
    phase: 'phase2-c',
    scope: './internal/chsql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // ddl(82) + metrics_compare(57) + emit(41) + range_window_grid_native(35) +
    // range_window_variants(29) + scan_resource_bound(22) + attr_strategy_fullmap(13) +
    // emit_size_bound(8) + fnresolution(6) = 293.
    include_files:
      '^(attr_strategy_fullmap|ddl|emit|emit_size_bound|fnresolution|metrics_compare|range_window_grid_native|range_window_variants|scan_resource_bound)\\.go$',
  },
  {
    phase: 'phase2-d',
    scope: './internal/chsql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // vector_join(79) + regex_pattern(59) + prewhere(44) + precedence_guard(34) + exemplars(28) +
    // logical_chain(21) + histogram_over_time(17) + metrics_timestamp(7) +
    // range_window_grid_native_input_schema(3) = 292.
    include_files:
      '^(exemplars|histogram_over_time|logical_chain|metrics_timestamp|precedence_guard|prewhere|range_window_grid_native_input_schema|regex_pattern|vector_join)\\.go$',
  },
  {
    phase: 'phase2-other',
    scope: './internal/chsql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // The scope's CATCH-ALL leg: every internal/chsql file the seven curated
    // legs above do not name, including every file added since this table was
    // last edited. At the re-measure above it holds
    // literal_tables(71) + set_op(66) + regex_literal_set(46) + range_bucket_fanout(34) +
    // histogram_quantile_native(27) + canonical_map(20) + range_bucket_grid_native(18) +
    // nary_vector_set_op(7) + tableshape(3) = 292.
    // The rest of its files carry only mutants the untagged build never
    // reaches (info_join, mixed_vector_join, range_window_grid_native_vector_agg,
    // range_window_lag_adjacency, range_window_sorted_slab,
    // downsample_tier_source) or none at all. A file newly added to
    // internal/chsql needs no edit here — it is picked up automatically, which
    // is why this leg keeps no positive file list to fall out of sync, and see
    // the include_files-vs-exclude_files note at the top of this file for why
    // exactly one leg per scope may work that way.
    //
    // WHY THIS LEG KEPT FAILING, AND WHY THE ANSWER IS NOT THE PARTITION
    // (cerberus issue #3221). It fell below the 95% floor three times —
    // #2338 (18 survivors), #2741 (13), #3221 (27) — while its three siblings
    // over the same package never did. The first two closed the instance.
    // #3221 adjudicated all 27 and found ONE cause behind every real gap, and
    // it is neither this leg's size nor its composition:
    //
    //   An emitter lands here by default, and an emitter's real tests are
    //   routinely BUILD-TAGGED (`//go:build chdb`, `//go:build integration`)
    //   because emitted SQL is proven against an engine. The mutation lane
    //   compiles the UNTAGGED build, so for it those tests do not exist. What
    //   is left untagged is often only a DISCRIMINATION test —
    //   chplan_ir_discriminates_test.go asserts that two plans emit DIFFERENT
    //   SQL, never what either one emits — which makes the emitter's lines
    //   COVERED while pinning no token in them. Covered-and-unpinned is
    //   exactly the state that reports LIVED, and a coverage floor cannot see
    //   it.
    //
    // That is why the survivors clustered: 21 of the 27 sat in the three files
    // whose only untagged defence was that discrimination test
    // (range_window_downsample_tier.go,
    // histogram_quantile_rankwalk_native.go) or nothing at all
    // (search_trace_limit.go). Carving those three into curated legs of their
    // own — the phase4-traceql-lower shape #3221 asked about — was considered
    // and REJECTED: they execute 12, 8 and 7 mutants, so each would be a leg
    // measuring a single file, and a one-file leg over an undefended emitter
    // reports its own catastrophic efficacy instead of dragging a 386-mutant
    // leg to 93%. Splitting relocates the number and kills no mutant. #3221
    // fixed the files instead — three new UNTAGGED `_mutation_test.go` files
    // that pin the SQL those emitters render.
    //
    // GRADUATION RULE. A file leaves this leg for a curated sibling on ONE
    // criterion, WALL CLOCK, measured: when a re-count puts this leg
    // materially past the ~293-executed-mutant band the eight-way split
    // targets, re-measure every file and re-balance greedily, exactly as that
    // split was derived. Never move a file because it hosts survivors. The
    // survivors move with it and the receiving leg inherits the failure, so
    // the only thing that changes is which number reports it — the same
    // evasion as lowering `efficacy`, and the sibling of what "Rebalance by
    // re-measuring" above already forbids.
    //
    // Documented-equivalent tally (docs/test-strategy.md's "Surviving-mutant
    // policy" #1 — proven, permanent, and NOT absorbed by lowering `efficacy`
    // below `MUTATION_MIN_EFFICACY`; see that section for why). Across the
    // package there are seven, each adjudicated in its own file's "NOT
    // KILLABLE" footer, and no leg carries more than two (under 1% of a
    // ~293-mutant leg, comfortably inside the ~5-point margin `efficacy`
    // leaves): set_op.go's `i < j` in-place reversal and its `break` in the
    // shared-conjunct scan (this leg); exemplars.go's `maxPerSeries > 0` and
    // its `len(groupAliases)*2+6` capacity hint (phase2-d); emit_node.go's
    // `len(p.Replacements) > 0` (phase2-a); builder.go's writeCTEs `break`
    // (phase2-builder); and histogram_vector_join.go's `outerProjs` capacity
    // hint (phase2-compare). Re-count this tally the next time a mutant here
    // gets a new "NOT KILLABLE" note.
    //
    // #2741's report that one of its thirteen was a #2730-class CI-timing
    // flake on prewhere.go's `columnOK && literalOK` is RETRACTED by #3221.
    // A mutant is an AST edit re-printed by go/printer, so the real one is
    // `(columnOK || literalOK) && …`, not the `columnOK || (literalOK && …)`
    // that retyping the operator in the source produces (#3215's class). The
    // test claiming the kill was written against the retyped form: applied by
    // hand, the real mutant leaves it PASSING, so the LIVED report was right
    // and the flake diagnosis was wrong. That test now feeds an input that
    // discriminates.
    exclude_files:
      '^(absent_over_time|aggregate_range_lwr_fusion|anchor_grid|attr_strategy_fullmap|builder|child_schema_columns|chosen_traces|ddl|distinct_attr_keys|emit|emit_node|emit_row_chain|emit_shared_subplan|emit_size_bound|exemplars|fnresolution|histogram_float_vector_join|histogram_materialize|histogram_over_time|histogram_projection|histogram_quantile|histogram_quantile_rankwalk_native|histogram_quantiles|histogram_vector_join|logical_chain|lwr_fanout_bound|metrics_compare|metrics_second_stage|metrics_timestamp|nested_set_annotate|precedence_guard|prewhere|query_exemplars|range_bucket_grid_native_bound|range_lwr|range_window|range_window_downsample_tier|range_window_fixed_accumulator|range_window_fused|range_window_grid_native|range_window_grid_native_input_schema|range_window_grid_native_instant|range_window_input_schema|range_window_stale_resample|range_window_variants|rate_window_fanout_bound|regex_invalid_utf8|regex_pattern|scan_resource_bound|schema_strategies|search_trace_limit|spanset_chain_fold|structural_join|trace_lookup_filter|vector_join|vector_set_op)\\.go$',
  },
  {
    phase: 'phase3-optimizer',
    scope: './internal/optimizer',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
  },

  // ---------------------------------------------------------------------------
  // phase4-promql — fifteen sibling legs over ./internal/promql (split from one
  // by cerberus issue #2636; the catch-all split four ways by #4861).
  //
  // Unsplit, phase4-promql was the FAST leg when phase2 was first split ("the
  // next-slowest leg... finished in 13" minutes — see phase2's own history
  // above). internal/promql has since grown far past that: the same real
  // push-to-main (run 32900297867) showed it still `in_progress` past 40
  // minutes while every phase4-logql-* and phase4-traceql-* leg (already split
  // multiple ways each) finished under 15. A later push failed the phase
  // outright at 94.26% efficacy (216 lived mutants) — a real test-quality gap
  // tracked separately from this split; splitting only stops phase4-promql
  // from being the lane's sole critical path and lets the 216 lived mutants be
  // worked leg by leg instead of as one 40+-minute monolith.
  //
  // Re-measured via `gremlins unleash --dry-run ./internal/promql`: 3765
  // executed (RUNNABLE) mutants, roughly 3x internal/chsql's 1266. This total
  // is independently confirmed by the real CI failure above: 216 lived at
  // 94.26% efficacy backs out to 216 / (1 - 0.9426) ≈ 3763 total executed
  // mutants — a two-mutant difference from the dry-run count, well inside
  // normal noise between two separate `go test` runs.
  //
  // Two files are individually larger than the ~315-mutant per-leg band phase2
  // above rebalanced to, and neither can be subdivided further (gremlins
  // partitions by whole file, not by line): lower.go (485 mutants) and
  // histogram_quantile.go (359). Each gets its own dedicated leg, the same way
  // phase4-traceql-lower and phase4-logql-lower each get a dedicated leg for
  // their own oversized file. The remaining 3765 - 485 - 359 = 2921 mutants
  // across the other 84 files greedily balance across ten legs at 291-293
  // mutants each — the same ~315-mutant target band phase2 above rebalanced
  // to, kept consistent across this whole file rather than re-derived per
  // package.
  //
  // The catch-all then outgrew that band the same way phase2-other did: every
  // new file lands in it, and it reached 1,148 executed mutants and was
  // cancelled at the 90-minute job timeout on every main run that reached it
  // (49242159857, 49260701530, 49289974960, 49349849482). Re-measured at main
  // bc3b29078 the way phase2's own re-measure describes, the package carries
  // 3,020 executed mutants. The curated legs a-i and the two dedicated legs
  // all sit at or under the band (97-235, and lower.go's 332, which ran 33-46
  // minutes), so they keep their files; the catch-all's own files greedily
  // balance into three new curated legs (j, k, l) and the catch-all at
  // 287-288 each, about 30 minutes at the 10 executed mutants a minute this
  // package's legs measure.
  //
  // Deliberately not thematic, same as phase2: the histogram_native_mixed_or_*
  // family (added in the #2624 audit-fix batch) is scattered across almost
  // every leg below rather than kept together, because keeping ~30
  // similarly-named files in one leg would just rebuild a new single dominant
  // leg out of a family instead of out of a file.
  {
    phase: 'phase4-promql-lower',
    scope: './internal/promql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // lower.go only (485 mutants, the package's single largest file,
    // same reason phase4-traceql-lower and phase4-logql-lower each get a
    // dedicated leg for their own oversized file).
    include_files:
      '^(lower)\\.go$',
  },
  {
    phase: 'phase4-promql-quantile',
    scope: './internal/promql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // histogram_quantile.go only (359 mutants, the second largest — also
    // too big to fold into a balanced filler leg without recreating the
    // imbalance this split exists to fix).
    include_files:
      '^(histogram_quantile)\\.go$',
  },
  {
    phase: 'phase4-promql-a',
    scope: './internal/promql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // subquery(268) + histogram_native_mixed_or_arithmetic(12) +
    // histogram_native_drop_aggregation(9) + histogram_native_mixed_or_datefn(3).
    include_files:
      '^(histogram_native_drop_aggregation|histogram_native_mixed_or_arithmetic|histogram_native_mixed_or_datefn|subquery)\\.go$',
  },
  {
    phase: 'phase4-promql-b',
    scope: './internal/promql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // histogram_quantile_window(181) + metadata_catalog(35) +
    // histogram_native_last_first_over_time(29) + schema_lookup(19) +
    // histogram_native_float_vector_scaling_binop(16) + histogram_synthetic_names(8) +
    // histogram_native_mixed_or_aggregate_float_only(4).
    include_files:
      '^(histogram_native_float_vector_scaling_binop|histogram_native_last_first_over_time|histogram_native_mixed_or_aggregate_float_only|histogram_quantile_window|histogram_synthetic_names|metadata_catalog|schema_lookup)\\.go$',
  },
  {
    phase: 'phase4-promql-c',
    scope: './internal/promql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // histogram_native_range_fn(96) + histogram_value_fns(52) +
    // histogram_native_binop_card(39) + histogram_native_reset(33) + scalar(27) +
    // histogram_native_dropping_shape(19) +
    // histogram_native_mixed_or_vector_plain_comparison(11) + scalar_guard(3).
    // histogram_native_mixed_or_subquery_range_fn(13) left this list with the
    // file: cerberus issue #3227 deleted its distribute-then-recombine rewrite
    // as unsound, so it has no mutants left to adjudicate.
    include_files:
      '^(histogram_native_binop_card|histogram_native_dropping_shape|histogram_native_mixed_or_vector_plain_comparison|histogram_native_range_fn|histogram_native_reset|histogram_value_fns|scalar|scalar_guard)\\.go$',
  },
  {
    phase: 'phase4-promql-d',
    scope: './internal/promql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // scalar_args(77) + resource_attributes(55) + date_fns(40) + regex_histogram_lower(37) +
    // histogram_native_over_time(31) + histogram_native_timestamp(23) +
    // histogram_native_mixed_or_comparison(18) + histogram_native_mixed_or_info(7) + unary(4).
    include_files:
      '^(date_fns|histogram_native_mixed_or_comparison|histogram_native_mixed_or_info|histogram_native_over_time|histogram_native_timestamp|regex_histogram_lower|resource_attributes|scalar_args|unary)\\.go$',
  },
  {
    phase: 'phase4-promql-e',
    scope: './internal/promql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // histogram_native_mixed_or_vector_arithmetic(71) + instant_fns(56) + absent(49) +
    // duplicate_labelset_guard(36) + histogram_bucket(29) +
    // histogram_native_mixed_or_vector_plain_arithmetic(22) + histogram_merge_bound(18) +
    // histogram_native_mixed_or_aggregate_presence(6) + histogram_native_unary(6).
    include_files:
      '^(absent|duplicate_labelset_guard|histogram_bucket|histogram_merge_bound|histogram_native_mixed_or_aggregate_presence|histogram_native_mixed_or_vector_arithmetic|histogram_native_mixed_or_vector_plain_arithmetic|histogram_native_unary|instant_fns)\\.go$',
  },
  {
    phase: 'phase4-promql-f',
    scope: './internal/promql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // histogram_quantile_native_window(70) + histogram_native_resets(59) + label_fns(43) +
    // synthetic(37) + modifiers(31) + histogram_native_mixed_or_scale(17) +
    // scalar_domain(8) + histogram_native_avg(3) + histogram_native_mixed_or_sort(1).
    include_files:
      '^(histogram_native_avg|histogram_native_mixed_or_scale|histogram_native_mixed_or_sort|histogram_native_resets|histogram_quantile_native_window|label_fns|modifiers|scalar_domain|synthetic)\\.go$',
  },
  {
    phase: 'phase4-promql-g',
    scope: './internal/promql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // binary(70) + info_fn(59) + lower_strategy(42) + histogram_native_mixed_or_math_fn(38) +
    // histogram_native_count_present_over_time(31) + histogram_quantile_classic_native(23) +
    // histogram_native_float_fn(10) + histogram_wire_arms(3).
    include_files:
      '^(binary|classic_bucket_merge_summap|histogram_native_count_present_over_time|histogram_native_float_fn|histogram_native_mixed_or_math_fn|histogram_quantile_classic_native|histogram_wire_arms|info_fn|lower_strategy)\\.go$',
  },
  {
    phase: 'phase4-promql-h',
    scope: './internal/promql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // histogram_quantile_float(68) + histogram_native_binop(60) + range_fns(45) + sort(36) +
    // histogram_native_mixed_or_subquery_aggregate_range_fn(30) +
    // histogram_native_mixed_or_subquery_resets_changes(26, cerberus issue #2615) +
    // histogram_native_mixed_or_subquery_last_first (cerberus issue #2714 — joins
    // its resets_changes sibling here, same shape and scale) +
    // histogram_native_mixed_or_subquery_further_setop_range_fn (cerberus issue
    // #2724 — same family, joins this leg too) +
    // histogram_native_mixed_or_aggregate(27) + histogram_native_mixed_or(12) +
    // histogram_shape_guard(12) + histogram_native_mixed_or_aggregate_count_values(2).
    include_files:
      '^(histogram_native_binop|histogram_native_mixed_or|histogram_native_mixed_or_aggregate|histogram_native_mixed_or_aggregate_count_values|histogram_native_mixed_or_subquery_aggregate_range_fn|histogram_native_mixed_or_subquery_further_setop_range_fn|histogram_native_mixed_or_subquery_last_first|histogram_native_mixed_or_subquery_resets_changes|histogram_quantile_float|histogram_shape_guard|range_fns|sort)\\.go$',
  },
  {
    phase: 'phase4-promql-i',
    scope: './internal/promql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // histogram_native_count_values(67) + histogram_native_binop_eq(61) +
    // histogram_native_count(43) + histogram_native_mixed_or_vector_comparison(38) +
    // histogram_native_subquery_select(29) + histogram_native_bare(27) +
    // histogram_native_mixed_or_value_fn(15) + histogram_native_value_producing_call(7) +
    // histogram_native_mixed_or_label(5) + histogram_native_subquery_call_subquery(18,
    // cerberus issue #2726 — folded in here rather than kept in its own
    // dedicated leg: a lone-mutant CI-timing flip in an 18-mutant leg
    // tanks its efficacy outright (8 killed / 1 lived / 1 not-covered / 8
    // timed out = 88.9%), while the identical flip is statistical noise
    // once diluted into this leg's own ~292 mutants) +
    // histogram_native_subquery_call_subquery_outer_fn (cerberus issue
    // #2728 — the SAME composition one nesting level out, joining its own
    // sibling here for the same dilution reason. Its name gate and its
    // three-branch grid arithmetic each get a DEDICATED default-lane test
    // rather than incidental coverage from a sweep, which is what cerberus
    // issue #2730 showed a shared leg needs to stay honest on a
    // CPU-constrained runner).
    include_files:
      '^(histogram_native_bare|histogram_native_binop_eq|histogram_native_count|histogram_native_count_values|histogram_native_mixed_or_label|histogram_native_mixed_or_value_fn|histogram_native_mixed_or_vector_comparison|histogram_native_subquery_call_subquery|histogram_native_subquery_call_subquery_outer_fn|histogram_native_subquery_select|histogram_native_value_producing_call)\\.go$',
  },
  {
    phase: 'phase4-promql-j',
    scope: './internal/promql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // instant_domain(211) + promparse/durations(18) + histogram_native_sum(14) +
    // resource_bounds_env(12) + preprocess(10) + histogram_quantile_range(8) +
    // histogram_native_label_replace(6) + scalar_arithmetic(4) + start_timestamp(3) +
    // histogram_native_mixed_or_timestamp(1) + served_labels(1) = 288.
    include_files:
      '^(histogram_native_label_replace|histogram_native_mixed_or_timestamp|histogram_native_sum|histogram_quantile_range|instant_domain|preprocess|promparse/durations|resource_bounds_env|scalar_arithmetic|served_labels|start_timestamp)\\.go$',
  },
  {
    phase: 'phase4-promql-k',
    scope: './internal/promql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // frame_shift(92) + regex_exp_histogram_split(40) + histogram_native_scalar_binop(25) +
    // histogram_native_mixed_or_subquery_outer_aggregate_fold(22) +
    // histogram_exponential_bounds(21) + histogram_native_trim_info(18) + absent_tables(17) +
    // scalar_comparison(13) + exp_histogram_merge_summap(11) + paren_chain(9) + scalar_min_max(7) +
    // replacement_char_name(4) + sum_avg_mixed_input(4) + histogram_native_availability(2) +
    // scalar_operand(2) + time_shift(1) = 288.
    include_files:
      '^(absent_tables|exp_histogram_merge_summap|frame_shift|histogram_exponential_bounds|histogram_native_availability|histogram_native_mixed_or_subquery_outer_aggregate_fold|histogram_native_scalar_binop|histogram_native_trim_info|paren_chain|regex_exp_histogram_split|replacement_char_name|scalar_comparison|scalar_min_max|scalar_operand|sum_avg_mixed_input|time_shift)\\.go$',
  },
  {
    phase: 'phase4-promql-l',
    scope: './internal/promql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // sample_forward(72) + vector_match_names(47) + promparse/admit(36) + stale_marker(24) +
    // histogram_native_set_op(20) + schema(19) + promparse/mapexpr(16) +
    // plain_aggregate_kernel(14) + isolated_subquery(10) + exp_histogram_window_sample_bound(9) +
    // histogram_native_mixed_or_aggregate_topk(7) + histogram_native_window_closed_form(6) +
    // quantile_per_step(3) + histogram_native_mixed_or_vector_join(2) +
    // classic_bucket_bound_runs(1) + histogram_quantile_le(1) = 287.
    include_files:
      '^(classic_bucket_bound_runs|exp_histogram_window_sample_bound|histogram_native_mixed_or_aggregate_topk|histogram_native_mixed_or_vector_join|histogram_native_set_op|histogram_native_window_closed_form|histogram_quantile_le|isolated_subquery|plain_aggregate_kernel|promparse/admit|promparse/mapexpr|quantile_per_step|sample_forward|schema|stale_marker|vector_match_names)\\.go$',
  },
  {
    phase: 'phase4-promql-other',
    scope: './internal/promql',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
    // catch-all leg:
    // annotations(68) + prom_at_offset(56) + histogram_native_trim(31) +
    // projected_label_names(23) + storage_clip(22) + mixed_operand_policy(18) +
    // histogram_native_ts_of_first_last_over_time(15) + metadata_name_resolution(14) +
    // stored_spellings(12) + histogram_native_mixed_or_shape(8) +
    // histogram_quantile_bucket_rates(7) + histogram_native_float_vector_binop(5) +
    // classic_bucket_window_bound(3) + selector_mixed(3) + distinct_sample_rows(1) +
    // label_validation(1) = 287.
    // plus every file no other leg claims (the files carrying no mutant the
    // untagged build reaches: doc, evaluation_error,
    // exp_histogram_merge_summap_bound, fn_names, go_civil,
    // histogram_shortest_g, parser_shape, prom_fixed_float_string,
    // range_window_schema, promparse/promparse). A file newly added to
    // internal/promql needs no edit here — it is picked up automatically, which
    // is why this leg keeps no positive file list to fall out of sync.
    exclude_files:
      '^(absent|absent_tables|binary|classic_bucket_bound_runs|classic_bucket_merge_summap|date_fns|duplicate_labelset_guard|exp_histogram_merge_summap|exp_histogram_window_sample_bound|frame_shift|histogram_bucket|histogram_exponential_bounds|histogram_merge_bound|histogram_native_availability|histogram_native_avg|histogram_native_bare|histogram_native_binop|histogram_native_binop_card|histogram_native_binop_eq|histogram_native_count|histogram_native_count_present_over_time|histogram_native_count_values|histogram_native_drop_aggregation|histogram_native_dropping_shape|histogram_native_float_fn|histogram_native_float_vector_scaling_binop|histogram_native_label_replace|histogram_native_last_first_over_time|histogram_native_mixed_or|histogram_native_mixed_or_aggregate|histogram_native_mixed_or_aggregate_count_values|histogram_native_mixed_or_aggregate_float_only|histogram_native_mixed_or_aggregate_presence|histogram_native_mixed_or_aggregate_topk|histogram_native_mixed_or_arithmetic|histogram_native_mixed_or_comparison|histogram_native_mixed_or_datefn|histogram_native_mixed_or_info|histogram_native_mixed_or_label|histogram_native_mixed_or_math_fn|histogram_native_mixed_or_scale|histogram_native_mixed_or_sort|histogram_native_mixed_or_subquery_aggregate_range_fn|histogram_native_mixed_or_subquery_further_setop_range_fn|histogram_native_mixed_or_subquery_last_first|histogram_native_mixed_or_subquery_outer_aggregate_fold|histogram_native_mixed_or_subquery_resets_changes|histogram_native_mixed_or_timestamp|histogram_native_mixed_or_value_fn|histogram_native_mixed_or_vector_arithmetic|histogram_native_mixed_or_vector_comparison|histogram_native_mixed_or_vector_join|histogram_native_mixed_or_vector_plain_arithmetic|histogram_native_mixed_or_vector_plain_comparison|histogram_native_over_time|histogram_native_range_fn|histogram_native_reset|histogram_native_resets|histogram_native_scalar_binop|histogram_native_set_op|histogram_native_subquery_call_subquery|histogram_native_subquery_call_subquery_outer_fn|histogram_native_subquery_select|histogram_native_sum|histogram_native_timestamp|histogram_native_trim_info|histogram_native_unary|histogram_native_value_producing_call|histogram_native_window_closed_form|histogram_quantile|histogram_quantile_classic_native|histogram_quantile_float|histogram_quantile_le|histogram_quantile_native_window|histogram_quantile_range|histogram_quantile_window|histogram_shape_guard|histogram_synthetic_names|histogram_value_fns|histogram_wire_arms|info_fn|instant_domain|instant_fns|isolated_subquery|label_fns|lower|lower_strategy|metadata_catalog|modifiers|paren_chain|plain_aggregate_kernel|preprocess|promparse/admit|promparse/durations|promparse/mapexpr|quantile_per_step|range_fns|regex_exp_histogram_split|regex_histogram_lower|replacement_char_name|resource_attributes|resource_bounds_env|sample_forward|scalar|scalar_args|scalar_arithmetic|scalar_comparison|scalar_domain|scalar_guard|scalar_min_max|scalar_operand|schema|schema_lookup|served_labels|sort|stale_marker|start_timestamp|subquery|sum_avg_mixed_input|synthetic|time_shift|unary|vector_match_names)\\.go$',
  },

  // ---------------------------------------------------------------------------
  // phase4-logql — four sibling legs over ./internal/logql, plus two over the
  // lsyntax subpackage.
  //
  // phase4-logql historically OOM-killed the ubuntu-latest runner (~7 GB RAM) at
  // the 3-minute mark. Rounds 1-3 tried gremlins' default runtime.NumCPU()
  // workers and the runner died ~3 min in. Round 4 capped workers at 2, round 5
  // dropped to workers=1, and round 6's job log (77180086677,
  // 2026-05-21T13:13:26Z) confirmed `--workers "1"` engaged, every emitted
  // mutant was KILLED (no LIVED), gremlins.json never written, and the runner
  // received a shutdown signal at the same ~3m37s mark. The bottleneck is
  // therefore NOT parallel `go test` fan-out but cumulative runner RSS growth
  // from gremlins' long-lived process state + each mutant's full
  // `go test ./internal/logql` cycle dragging the heavy LogQL parser dep graph
  // (loki + prometheus + dskit + memberlist) through the linker. Workers=1 alone
  // cannot land below the ceiling because the wall-clock budget before OOM
  // admits ~80 of ~300+ mutants in the package.
  //
  // Round 7 split phase4-logql into three sibling entries (lower / aggregation /
  // other), each scoped to ./internal/logql but with file regexes carving the
  // source set into roughly equal slices. Round 8 split `other` into
  // `other-a` + `other-b`. Round 9 peeled dotted_labels.go into its own slice,
  // and round 10 (job 77211633492) proved even a single-file slice of that
  // surface SIGTERM'd at ~3 min — the runner-budget ceiling sat below it. That
  // was the runaway-mutant class, now bounded absolutely by --timeout-max, so
  // dotted_labels.go is mutated again in other-a rather than left uncovered.
  //
  // phase4-logql-aggregation was historically relaxed to 93 (94.83%, 18 LIVED)
  // citing equivalent mutants. The KILLABLE survivors are now pinned by
  // range_aggregation_mutation_test.go + vector_aggregation_mutation_test.go
  // (10 killed: absent-window Interval+Offset arithmetic, the absent synth-label
  // conjunction, the post-filter error-mark return gate, the topk/quantile outer-by
  // threading + ungrouped-partition guards — each verified by hand-applying the
  // mutation). Of the remaining survivors:
  //   - `make([]Expr, 0, len(Groups)*2 (+1))` slice-CAPACITY hints
  //     (range_aggregation.go, vector_aggregation.go, duration.go) are NOT
  //     equivalent, though this block long claimed they were. A cap literal does
  //     change only allocator behaviour and not output, but observability is not
  //     confined to output: all three build a slice that becomes a returned
  //     `chplan.FuncCall`'s exported `Args` and fill the hint exactly, so `cap`
  //     reads the arithmetic back. All three are killed that way now, in
  //     capacity_hint_mutation_test.go alongside detected_level.go's two, and
  //     cerberus issue #2984 swept the same check across the whole matrix: of
  //     the 21 surviving capacity hints it found, 17 escaped to a readable
  //     surface and are killed, and the 4 that do not are adjudicated where
  //     they live (internal/chsql/exemplars_misc_mutation_test.go,
  //     detected_level_test.go, internal/promql/gremlins_kill_window_bounds_test.go).
  //   - empty-group CONDITIONALS_BOUNDARY guards (`len(...) > 0` vs `>= 0`) whose
  //     only distinguishing input (`by ()`) threads a len-0 label slice the
  //     lowering collapses to nil — a byte-identical no-op.
  // With the killable set covered the bar is back at 95; the survivors sit
  // comfortably under it (~97.7%).
  //
  // Round 13 (2026-07-25): all four ./internal/logql legs started dying with the
  // same OOM signature ~20-25 min into every push-to-main run, 100% reproducible,
  // starting exactly at the commit that moved internal/logql/dotted_labels.go's
  // implementation AND its large table-driven test suite into
  // internal/logql/lsyntax. `scope: ./internal/logql` recurses into every
  // subdirectory, so lsyntax/*.go was ALREADY being swept into these four legs —
  // none of the exclude regexes covered lsyntax's own files (ast.go, lexer.go,
  // parser.go, …), only dotted_labels.go itself (matched by filename regardless
  // of directory). Once dotted_labels_test.go relocated into package lsyntax,
  // every covered mutant anywhere in lsyntax forced
  // `go test .../internal/logql/lsyntax` to link and run that heavier test
  // binary, on every one of the four legs. Fix: keep the whole lsyntax subtree
  // out of all four legs, and give lsyntax its own dedicated legs so the
  // package keeps its mutation coverage instead of losing it. The three curated
  // legs do that by construction now — an `include_files` allowlist of bare
  // filenames can never match a `lsyntax/…` scope-relative path — and the
  // catch-all still names the subtree explicitly ('^lsyntax/', mirroring
  // phase4-traceql-other's '^ast/' precedent), which is what an
  // everything-else leg has to do to keep the subtree out.
  // ---------------------------------------------------------------------------
  {
    phase: 'phase4-logql-lower',
    scope: './internal/logql',
    efficacy: EFFICACY,
    workers: SERIAL_WORKERS,
    // Mutate only lower.go (~50 KB, the package's largest source file).
    include_files:
      '^(lower)\\.go$',
  },
  {
    phase: 'phase4-logql-aggregation',
    scope: './internal/logql',
    efficacy: EFFICACY,
    workers: SERIAL_WORKERS,
    // Mutate range_aggregation.go + vector_aggregation.go + lang.go (~54 KB).
    include_files:
      '^(lang|range_aggregation|vector_aggregation)\\.go$',
  },
  {
    phase: 'phase4-logql-other-a',
    scope: './internal/logql',
    efficacy: EFFICACY,
    workers: SERIAL_WORKERS,
    // Mutate binary.go + detected_level.go + dotted_labels.go (~21 KB).
    include_files:
      '^(binary|detected_level|dotted_labels)\\.go$',
  },
  {
    phase: 'phase4-logql-other-b',
    scope: './internal/logql',
    efficacy: EFFICACY,
    workers: SERIAL_WORKERS,
    // The catch-all leg: drop_keep.go + literal.go + label_fns.go +
    // top_level_columns.go, plus every file no other leg claims (doc.go,
    // duration.go, ip.go, jsonpath.go, numbytes.go, pattern_filter.go,
    // variants.go, logpattern/). A file newly added to internal/logql needs no
    // edit here — it is picked up automatically, which is why this leg keeps no
    // positive file list to fall out of sync.
    exclude_files:
      '^lsyntax/|^(lower|range_aggregation|vector_aggregation|lang|binary|detected_level|dotted_labels)\\.go$',
  },
  {
    phase: 'phase4-logql-parser',
    scope: './internal/logql/lsyntax',
    efficacy: EFFICACY,
    workers: SERIAL_WORKERS,
    // Mutate parser.go only (~27 KB, the recursive-descent LogQL parser — the
    // densest control-flow surface in the package, same shape as
    // phase4-traceql-parser). dotted_labels.go belongs to the lsyntax leg.
    include_files:
      '^(parser)\\.go$',
  },
  {
    phase: 'phase4-logql-lsyntax',
    scope: './internal/logql/lsyntax',
    efficacy: EFFICACY,
    workers: SERIAL_WORKERS,
    // The rest of the lsyntax package (AST node defs, lexer, label-filter
    // matching, operators, dotted-label normalisation); parser.go runs above.
    exclude_files: '^parser\\.go$',
  },

  // ---------------------------------------------------------------------------
  // phase4-traceql — seven legs, split by PACKAGE, then by wall clock.
  //
  // The original monolithic phase OOM-killed the runner after ~3 minutes: it
  // contained ~109 timeout-inducing mutants in the recursive-descent parser plus
  // tens of thousands more in lower.go. Round 11's first split OOM-killed
  // `-other` (it kept most of the ast package) and the `-parser`/`-lower` legs
  // errored before running: their exclude regexes used negative lookahead
  // `(?!…)`, which Go's RE2 engine rejects — pinned now by mutation-matrix.mjs's
  // RE2-safety assertion, so that mistake fails at PR time instead of mid-run.
  // Round 12 splits into four legs, each an RE2-safe alternation naming the
  // files it owns (the two curated legs) or the files its siblings own (the two
  // catch-alls).
  //
  // Efficacy is preserved by scoping rather than lost: gremlins runs the mutated
  // file's own package tests per mutant, so scoping the ast legs to
  // ./internal/traceql/ast still runs parser_test.go / *_mutation_test.go.
  //
  // The two catch-alls then outgrew the 90-minute job timeout. Every leg here
  // runs one mutant at a time (SERIAL_WORKERS), and on main runs 49242159857,
  // 49260701530, 49289974960 and 49349849482 phase4-traceql-ast (554 executed
  // mutants) took 68-77 minutes or was cancelled at 90, and
  // phase4-traceql-other (903) took 81-90 minutes or was cancelled (cerberus
  // issue #4861). Re-measured at main bc3b29078 the way phase2's re-measure
  // describes, each catch-all's own files greedily balance into curated legs
  // plus the catch-all: the ast package's 488 into two legs of 243-245 (about
  // 38 minutes at the 7.3 executed mutants a minute phase4-traceql-ast
  // measured), and the top-level package's 863 into three legs of 286-290
  // (about 30 minutes at phase4-traceql-other's 10.3 a minute). parser.go
  // (183) and lower.go (250) keep their dedicated legs, which ran 22-41
  // minutes.
  // ---------------------------------------------------------------------------
  {
    phase: 'phase4-traceql-parser',
    scope: './internal/traceql/ast',
    efficacy: EFFICACY,
    workers: SERIAL_WORKERS,
    // ast/parser.go only — where the ~109 timeout-inducing loop-control mutants
    // live. Both file patterns match SCOPE-RELATIVE paths (here, relative to
    // ./internal/traceql/ast), so entries are bare filenames.
    include_files:
      '^(parser)\\.go$',
  },
  {
    phase: 'phase4-traceql-ast-a',
    scope: './internal/traceql/ast',
    efficacy: EFFICACY,
    workers: SERIAL_WORKERS,
    // validate(86) + regroup_metadata(59) + lexer(48) + attribute(22) + enum(15) + pipeline(9) +
    // metrics(6) = 245.
    include_files:
      '^(attribute|enum|lexer|metrics|pipeline|regroup_metadata|validate)\\.go$',
  },
  {
    phase: 'phase4-traceql-ast',
    scope: './internal/traceql/ast',
    efficacy: EFFICACY,
    workers: SERIAL_WORKERS,
    // The rest of the ast package; parser.go and the curated leg above run
    // elsewhere. At the re-measure above it holds
    // condition_groups(78) + lenient_clean(78) + static(33) + lexer_probe(23) + parse(17) +
    // rewrite(12) + expr(2) = 243.
    // A file newly added to the ast package lands here.
    exclude_files: '^(attribute|enum|lexer|metrics|parser|pipeline|regroup_metadata|validate)\\.go$',
  },
  {
    phase: 'phase4-traceql-lower',
    scope: './internal/traceql',
    efficacy: EFFICACY,
    workers: SERIAL_WORKERS,
    // lower.go only (~84 KB). scope ./internal/traceql recurses into ast/; the
    // allowlist keeps that subtree out by construction, since a bare-filename
    // pattern can never match an `ast/…` scope-relative path.
    include_files:
      '^(lower)\\.go$',
  },
  {
    phase: 'phase4-traceql-other-a',
    scope: './internal/traceql',
    efficacy: EFFICACY,
    workers: SERIAL_WORKERS,
    // arithmetic_chain(125) + search_envelope_nested(77) + search_envelope_kind(26) +
    // trace_scoped_rootless(24) + metrics_compare(21) + spanset_operand(13) = 286.
    include_files:
      '^(arithmetic_chain|metrics_compare|search_envelope_kind|search_envelope_nested|spanset_operand|trace_scoped_rootless)\\.go$',
  },
  {
    phase: 'phase4-traceql-other-b',
    scope: './internal/traceql',
    efficacy: EFFICACY,
    workers: SERIAL_WORKERS,
    // arithmetic_integer(120) + search_envelope(78) + group_coalesce(39) + evaluation(22) +
    // spanset_multiple_guard(18) + arithmetic_integer_chain(8) + aggregate(5) = 290.
    include_files:
      '^(aggregate|arithmetic_integer|arithmetic_integer_chain|evaluation|group_coalesce|search_envelope|spanset_multiple_guard)\\.go$',
  },
  {
    phase: 'phase4-traceql-other',
    scope: './internal/traceql',
    efficacy: EFFICACY,
    workers: SERIAL_WORKERS,
    // The remaining top-level files; the ast/ subtree, lower.go and the two
    // curated legs above run elsewhere. At the re-measure above it holds
    // search_limit(94) + fetch_layer(87) + search_envelope_pool(74) + metrics_pipeline(21) +
    // select(11) = 287.
    // A file newly added to the top-level package lands here.
    exclude_files:
      '^ast/|^(aggregate|arithmetic_chain|arithmetic_integer|arithmetic_integer_chain|evaluation|group_coalesce|lower|metrics_compare|search_envelope|search_envelope_kind|search_envelope_nested|spanset_multiple_guard|spanset_operand|trace_scoped_rootless)\\.go$',
  },

  {
    phase: 'phase5-qlcommon',
    scope: './internal/qlcommon',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
  },
  // phase6-spansscan covers the shared spans-scan partition-pruning matcher —
  // the predicate functions behind the universal emit-chokepoint guard and the
  // perf/fanout corpus lint. A tiny stdlib-only leaf package, so the run is fast.
  {
    phase: 'phase6-spansscan',
    scope: './internal/spansscan',
    efficacy: EFFICACY,
    workers: DEFAULT_WORKERS,
  },
];

// The workflow this lane IS. Everything the lane executes is reachable from it,
// so it is the one entry point the derivation below needs.
export const MUTATION_LANE_WORKFLOW = '.github/workflows/mutation.yml';

// Inputs the lane READS rather than executes, and which therefore appear in no
// source graph: gremlins' own configuration, and the module graph every leg's
// `go test` links and mutates. Declared, because nothing can derive them — and
// short enough to review, which is the property the old hand-written harness
// list lost the moment it grew past what a reader could hold.
//
// `.github/ci-lanes.json` is deliberately NOT here: registry changes go through
// the semantic projection in mutation-matrix.mjs, so unrelated metadata does not
// spend a full matrix while mutation-relevant edits still do. Just recipes are
// local entry points and do not select CI mutation work.
export const MUTATION_DATA_PATHS = ['.gremlins.yaml', 'go.mod', 'go.sum'];

// Paths that change the LANE ITSELF rather than a single scope. A change to
// one of them selects NO phase on a pull request: mutation-matrix.mjs consults
// this set only to keep harness files out of its "unclaimed path" gap report
// (MUTATION_NON_PHASE_PATHS), and the harness's own Node regression tests run
// in `check` instead, with the complete matrix sweeping after the change lands
// on `main` (mutation.yml's own header states the same split). It does not
// promote a pull request to a full sweep, and a harness edit therefore runs
// zero mutants before merge; test/regression/gremlins_mutators_enabled_test.go
// pins the one configuration axis (.gremlins.yaml's mutator set) that could
// otherwise shrink every leg's population through this gap unnoticed.
//
// DERIVED, not listed. The executed half comes from lane-harness.mjs walking
// mutation.yml's own `node` steps and composite actions into the module graph
// reachable from them; only the read-only data inputs above are declared. A
// hand-written array is the shape that rots: `mutant-memory-guard.mjs` sat in
// front of every leg's test binary, deciding each mutant's fate, and was absent
// from the array for its whole life (cerberus #2948) — as were `lib/gh.mjs`,
// `go-module-fetch.mjs`, `lib/registry.mjs` and the `setup-go` action. Deriving
// makes "the runner gained a file" and "the harness set gained a path" the same
// event instead of two, the second of which nobody performs.
export const HARNESS_PATHS = [
  ...laneHarnessClosure({ workflow: MUTATION_LANE_WORKFLOW }),
  ...MUTATION_DATA_PATHS,
];
