# ClickHouse optimizations

This document is the canonical spec for cerberus's ClickHouse-optimization
suite: the configuration surface, the feature registry and version gating,
the runtime version probe, the per-feature behaviour, the legacy alias
migration, and the asynchronous `system.query_log` performance-corpus
reconciler that closes the loop between an emitted plan shape and its
observed server-side cost.

The suite is one cohesive capability. Every feature is version-safe by
construction: a feature whose minimum version sits above the connected
server is simply not enabled, so the binary keeps emitting the SQL that
server runs. There is no behaviour an operator must "turn off" to stay safe
on an older server — the default posture (`auto`) only ever enables features
the connected server actually supports. The minimum supported ClickHouse
version is 26.3 ([Startup requirements preflight](operations.md#supported-clickhouse-versions));
features whose floor sits below it are on for every supported server.

Auto-eligibility is a separate axis from maturity. A feature carries a
`stability` class (operator-facing maturity) **and** an `autoSelect` flag
(whether `auto` picks it by version). The two are decoupled: the native
`timeSeries*ToGrid` aggregates are `experimental` in maturity yet
auto-enabled on capable servers, because they are validated result-correct
and run at flat memory — auto picks them once the server meets their floor
**and** the server permits the experimental setting they need (see
[Capability probe](#capability-probe-experimental-ts_grid-setting)).
26 of the registry's 55 features are `autoSelect: no` and are reachable only by
explicit listing — `columnar_result_decode` (a perf tradeoff) and
`ts_grid_changes` (a correctness gap) among them. The generated table below is
the authoritative per-feature answer; the `autoSelect` column carries it, and
the `doc-counts` gate holds the two integers here to the registry.

## The two configuration knobs

Two environment variables drive the whole suite. Both follow the standard
cerberus config idiom (per-key viper `BindEnv`, fail-fast parse, env > file
> default).

| Env var                            | Type     | Default       | Meaning                                                                            |
| ---------------------------------- | -------- | ------------- | ---------------------------------------------------------------------------------- |
| `CERBERUS_CH_OPTIMIZATIONS`        | string   | `auto`        | `auto`, `off`, or a comma-separated list of feature ids (`auto` may appear in it). |
| `CERBERUS_CH_OPTIMIZATIONS_MODE`   | string   | `enforcing`   | `enforcing` or `permissive`. Governs how an unsupported requested id is handled.   |

### `CERBERUS_CH_OPTIMIZATIONS`

The value is a comma-separated list of tokens; each is `auto`, `off`, or a
feature id, and they **compose**:

- **`auto`** (default) — enable every **auto-select** feature (`autoSelect:
  yes`) whose minimum version is `<=` the connected server's version.
  Auto-eligibility is independent of maturity, so this includes the
  `experimental` native `timeSeries*ToGrid` aggregates on a capable server —
  provided that server also **permits the experimental setting** they require;
  a server that forbids it silently keeps the native family on the fan-out path
  (see [Capability probe](#capability-probe-experimental-ts_grid-setting)).
  The features `auto` never picks are the ones carrying `autoSelect: no` in
  the generated table below, which is the authoritative list; each requires
  explicit listing. `auto` may appear **alongside** explicit ids, so
  `auto,columnar_result_decode` means "the auto-selected set **plus**
  `columnar_result_decode`" — the way to add an opt-in feature without giving
  up version-aware auto-selection of the rest.
- **`off`** — enable nothing. The empty set. Every optimization stays dark.
  `off` is **absolute** and may not be combined with any other token.
- **a feature id** — e.g. `aggregation_in_order,condition_cache`. Enable
  exactly the listed feature ids (subject to version gating, see mode below).
  An explicit id keeps its "I require this" semantics even next to `auto`. An
  **unknown** id is **always** a fatal startup error (a typo guard),
  regardless of mode.

### `CERBERUS_CH_OPTIMIZATIONS_MODE`

The mode only matters for an **explicit list** that names a feature the
connected server is too old to support. It is **ignored** under `auto` and
`off` (under `auto` an unsupported feature is silently skipped because auto
is "best available"; under `off` nothing is selected at all).

- **`enforcing`** (default) — an explicitly-requested but unsupported feature
  is a **FATAL startup error** naming the feature, the required version, and
  the server version. The process exits non-zero. This is the default because
  `auto`/`off` already cover the graceful paths, so an operator who names an
  explicit feature list is asserting "I require these".
- **`permissive`** — an explicitly-requested but unsupported feature is
  **skipped with a `WARN`**:
  `ch_opt "<id>" disabled: needs ClickHouse >=X.Y, server is A.B`.
  Startup continues.

An **unknown** feature id is fatal in **both** modes.

## Resolution

Resolution runs after a runtime version probe and produces an immutable
`EnabledSet`. It is the single source of truth every consumer reads from;
nothing downstream re-reads the raw env.

It runs at startup, and again every `5m` while the process serves (see
[Re-probe](#re-probe)), so the set in force always describes the servers
cerberus is actually connected to — the oldest of them, when their builds
differ ([Runtime version probe](#runtime-version-probe)).

| `CERBERUS_CH_OPTIMIZATIONS`   | Effect                                                                                                                                                                                                                                                                                                                                                  |
| ----------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `off`                         | Empty set.                                                                                                                                                                                                                                                                                                                                              |
| `auto`                        | Every `autoSelect: yes` feature with `minVersion <= server`, on a server inside the range its `autoSelect` cell names when it names one (includes the experimental native aggregates; excludes `columnar_result_decode`), minus any feature the probed build is [known to answer wrong or crash through](#known-defective-server-builds) (WARN + skip). |
| explicit list                 | Per id: supported -> enable; unsupported or known-defective build -> `enforcing`: FATAL / `permissive`: WARN + skip. Unknown id -> FATAL (both modes).                                                                                                                                                                                                  |

The boot log records the resolved set, the server version it resolved
against, and any skips or the deprecation notice (below).

## Feature registry

Each feature is a registry entry: a stable id, a minimum `major.minor`
version, a stability class (`stable` or `experimental`), and an `apply`
behaviour that acts on the per-query path when the feature is in the resolved
set.

The columns below (`id` / `minVersion` / `stability` / `autoSelect` /
`experimental setting` / `doc`) are **generated** from
`internal/chopt/registry.go` -- the single source of truth -- and live inside
the `BEGIN/END GENERATED` markers. `experimental setting` is read from each
feature's `RequiresExperimentalTSGrid` flag and `doc` is the registry entry's
own one-line description, so every feature has both without hand upkeep. Do not hand-edit them: run
`just gen-opt-docs` (it calls `chopt.Registry()` and rewrites the block), and CI
fails any PR whose block drifts from the registry. Adding a feature to the
registry therefore lands here automatically; it can never go missing from the
table.

<!-- BEGIN GENERATED: chopt-feature-table (do not edit; regenerate with `just gen-opt-docs`) -->
| id                                  | minVersion | stability    | autoSelect           | experimental setting                                 | doc                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| ----------------------------------- | ---------- | ------------ | -------------------- | ---------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `aggregation_in_order`              | 24.8       | stable       | yes                  | (none)                                               | stamp optimize_aggregation_in_order=1 when the Aggregate GROUP BY is a sort-key prefix (result-equivalent)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `condition_cache`                   | 25.3       | stable       | yes                  | (none)                                               | stamp use_query_condition_cache=1 on predicate-stable read paths (result-equivalent cache, server >= 25.3 outside the known wrong-result builds)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `ts_grid_range`                     | 25.9       | experimental | yes                  | `allow_experimental_time_series_aggregate_functions` | opt eligible rate(<counter>[<range>]) shapes onto native timeSeriesRateToGrid (experimental maturity, auto-enabled on server >= 25.9 — the left-open window fix)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `ts_grid_resample`                  | 25.9       | experimental | yes                  | `allow_experimental_time_series_aggregate_functions` | opt the range-mode instant-vector staleness shape onto native timeSeriesResampleToGridWithStaleness (experimental maturity, auto-enabled on server >= 25.9 — the left-open window fix)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `columnar_result_decode`            | none       | experimental | no                   | (none)                                               | decode the query_range matrix shape via ch-go columnar path (client-side, no version floor, opt-in only — never auto)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `ts_grid_changes`                   | 25.9       | experimental | no                   | `allow_experimental_time_series_aggregate_functions` | opt eligible changes(<v>[<range>]) shapes onto native timeSeriesChangesToGrid (experimental maturity, server >= 25.9, opt-in only via CERBERUS_CH_OPTIMIZATIONS — the builtin diverges from reference Prometheus on NaN-adjacent windows, #1721)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `ts_grid_resets`                    | 25.9       | experimental | yes                  | `allow_experimental_time_series_aggregate_functions` | opt eligible resets(<counter>[<range>]) shapes onto native timeSeriesResetsToGrid (experimental maturity, auto-enabled on server >= 25.9)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `ts_grid_deriv`                     | 25.9       | experimental | yes                  | `allow_experimental_time_series_aggregate_functions` | opt eligible deriv(<gauge>[<range>]) shapes onto native timeSeriesDerivToGrid (experimental maturity, auto-enabled on server >= 25.9)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `ts_grid_predict_linear`            | 25.9       | experimental | yes                  | `allow_experimental_time_series_aggregate_functions` | opt eligible predict_linear(<gauge>[<range>], t) shapes (whole-second literal t) onto native timeSeriesPredictLinearToGrid (experimental maturity, auto-enabled on server >= 25.9)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| `ts_grid_recollapse`                | 25.9       | experimental | yes                  | `allow_experimental_time_series_aggregate_functions` | defer the label-shaping tower past an eligible native rate grid via the -State/-Merge combinator pair, so it runs once per raw series instead of once per row (narrows ts_grid_range; experimental maturity, auto-enabled on server >= 25.9)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `ts_grid_vector_agg`                | 25.9       | experimental | no                   | `allow_experimental_time_series_aggregate_functions` | fold an element-wise-correct sum/min/max/avg/count by/without into an eligible native rate grid via -ForEach, exploding only the aggregated per-output-series grid once (narrows ts_grid_range; experimental, server >= 25.9, opt-in — #2763)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `ts_grid_instant`                   | 26.5       | experimental | no                   | `allow_experimental_time_series_aggregate_functions` | extend rate/changes/resets/deriv/predict_linear's native matrix strategy to the instant shape via a one-point grid (narrows ts_grid_range/changes/resets/deriv/predict_linear; server >= 26.5, #103223/#105319; opt-in)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `ts_grid_increase`                  | 25.9       | experimental | yes                  | `allow_experimental_time_series_aggregate_functions` | opt eligible increase(<counter>[<range>]) shapes onto native timeSeriesRateToGrid multiplied back by the window seconds (experimental maturity, auto-enabled on server >= 25.9 — the left-open window fix)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `ts_grid_histogram`                 | 25.9       | experimental | yes                  | `allow_experimental_time_series_aggregate_functions` | opt the classic-histogram rate() window fold behind histogram_quantile onto a native timeSeriesRateToGrid ladder over the unnested le rungs (experimental maturity, auto-enabled on server >= 25.9 — floor inherited from the timeSeries*ToGrid family)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `quantile_prom_histogram`           | 25.10      | experimental | no                   | (none)                                               | opt the classic histogram_quantile rank walk onto the native quantilePrometheusHistogram(phi)(le, cum) aggregate over a BOUNDED ARRAY JOIN window (server >= 25.10, opt-in only via CERBERUS_CH_OPTIMIZATIONS — issue #2790's PR 2 rewrote the emission to ARRAY JOIN at most 3 rungs per row instead of the whole bucket ladder, a real-CH-measured ~1.5x-2x memory cut versus the original emission at every cardinality point tested; the conservative (1.5x) end of that range governs the safe recommendation — operators should keep a single histogram_quantile() call under ~22,500 series when opting in (1.5x PR 1's original ~15,000-series ceiling), with up to ~30,000 achievable in the best-measured case at the range's optimistic (2x) end — see #2790)       |
| `ts_grid_delta`                     | 25.9       | experimental | yes                  | `allow_experimental_time_series_aggregate_functions` | opt eligible delta(<gauge>[<range>]) shapes onto native timeSeriesDeltaToGrid (experimental maturity, auto-enabled on server >= 25.9 — the left-open window fix; a chDB differential sweep proved no counter-reset correction, matching PromQL)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `ts_grid_irate`                     | 25.9       | experimental | yes                  | `allow_experimental_time_series_aggregate_functions` | opt eligible irate(<counter>[<range>]) shapes onto native timeSeriesInstantRateToGrid (experimental maturity, auto-enabled on server >= 25.9 — the left-open window fix; a chDB sweep proved trailing-pair counter-reset correction, matching PromQL)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `ts_grid_idelta`                    | 25.9       | experimental | yes                  | `allow_experimental_time_series_aggregate_functions` | opt eligible idelta(<gauge>[<range>]) shapes onto native timeSeriesInstantDeltaToGrid (experimental maturity, auto-enabled on server >= 25.9 — the left-open window fix; a chDB differential sweep proved no counter-reset correction, matching PromQL)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `laginframe_adjacency`              | none       | experimental | yes                  | (none)                                               | opt eligible query_range changes/resets/irate/idelta shapes onto a lagInFrame/leadInFrame annotation pass with fixed-size accumulators, retiring the array-fold fan-out (client-side, no version floor, auto-enabled, bit-identical to the fan-out)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `fixed_accumulator_extrapolated`    | none       | experimental | no                   | (none)                                               | opt eligible query_range rate/increase/delta shapes onto per-(series, anchor) fixed-size aggregates (count/min/max/argMin/argMax/sumIf), retiring the array-fold fan-out (no version floor, opt-in only via CERBERUS_CH_OPTIMIZATIONS — a real-CH 26.6.4.55 optcorpus A/B measured half the source rows/~20% fewer bytes at roughly neutral wall-clock but ~1.8-2x the incumbent array-fold's peak memory, so auto never picks it; see #2894)                                                                                                                                                                                                                                                                                                                                  |
| `sorted_slab_over_time`             | none       | experimental | no                   | (none)                                               | opt eligible query_range sum/avg/first/stddev/stdvar/mad_over_time shapes onto a per-series sorted-slab groupArray sliced per anchor, retiring the arrayJoin fan-out + per-(series, anchor) regroup (no version floor, opt-in only via CERBERUS_CH_OPTIMIZATIONS — a real-CH 26.6.4.55 optcorpus A/B found its claimed O(samples)-per-series memory bound did not hold as shipped: 6-9x the incumbent's memory at typical anchor density, OOMing a 6GiB cap at 500 series/480 anchors where the array-fold held at 535MiB (#2894); follow-up #3046 fixed the root cause with a mandatory max_block_size=1 companion setting, and every re-measured case now beats the array-fold on memory — but AutoSelect stays false pending a FRESH optcorpus A/B against the fixed shape) |
| `ts_grid_group_array`               | 25.9       | experimental | no                   | `allow_experimental_time_series_aggregate_functions` | swap groupArray+arraySort(+dedup) window assembly for native timeSeriesGroupArray at sites that already dedup (server >= 25.9, opt-in — on a NaN duplicate the native collapse elects another sample than the fan-out dedup, so auto never picks it)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `map_bucketed_serialization`        | 26.4       | experimental | no                   | (none)                                               | stamp map_serialization_version='with_buckets' on new logs/traces tables only, never metrics (server >= 26.4, opt-in only via CERBERUS_CH_OPTIMIZATIONS — read side is transparent, but full-map reads get ~2x slower, so auto never picks it)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `ts_grid_last_over_time`            | 26.6       | experimental | no                   | `allow_experimental_time_series_aggregate_functions` | opt eligible last_over_time(<v>[<range>]) shapes onto the native timeSeriesResampleToGridWithStaleness aggregate (ts_grid_resample's), [range] as staleness (experimental, server >= 26.6 — PRs #106504/#106577, opt-in via CERBERUS_CH_OPTIMIZATIONS)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `downsample_tier`                   | 25.9       | experimental | no                   | `allow_experimental_time_series_aggregate_functions` | route eligible irate()/idelta()/last_over_time() shapes onto the downsampled long-range tier (server >= 25.9, opt-in via CERBERUS_CH_OPTIMIZATIONS — new persisted state, provision + backfill first)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `column_statistics`                 | 26.3       | experimental | no                   | (none)                                               | curated ADD STATISTICS registry on metrics/logs/traces filter+join columns for PREWHERE/join-ordering (server >= 26.3, opt-in via CERBERUS_CH_OPTIMIZATIONS — unsupported on ClickHouse Cloud, tolerated; auto never picks it pending real-world calibration)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `classic_bucket_merge_summap`       | none       | experimental | no                   | (none)                                               | opt the classic-histogram-quantile cross-series merge SUM fold onto a sumMap over per-row cumulative counts (no version floor, opt-in via CERBERUS_CH_OPTIMIZATIONS — real-CH remeasurement found it within ~1% of the fold's cost, not a win, auto stays off, #2923)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `exp_histogram_merge_summap`        | none       | experimental | no                   | (none)                                               | opt the instant, single-group, SUM-fold exponential-histogram cross-series merge onto a two-pass sumMap-keyed reshape (no version floor, opt-in via CERBERUS_CH_OPTIMIZATIONS — regresses a single wide-layout series, #2757)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `join_spill`                        | 26.4       | experimental | yes                  | (none)                                               | stamp max_bytes_before_external_join=cap/2 on join-bearing plans (server >= 26.4, auto-enabled) — mirrors the group_by/sort spill stamps; explicit, not the 26.5+ ratio default, silently ignored with no memory limit configured (cf. ClickHouse#76740)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `distinct_spill`                    | 26.9       | experimental | no                   | (none)                                               | stamp max_bytes_before_external_distinct=cap/2 on every data-plane query (server >= 26.9, ClickHouse#116569, opt-in via CERBERUS_CH_OPTIMIZATIONS until the quickstart reaches 26.9) — lets a high-cardinality DISTINCT spill instead of aborting at the cap; inside a recursive CTE the step's DISTINCT spills but the step's output stays in memory                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `trace_id_projection`               | 25.5       | experimental | no                   | (none)                                               | curated ADD PROJECTION proj_trace_id (TraceId, _part_offset) on otel_traces/otel_logs for exact-row trace lookups (server >= 25.5, opt-in via CERBERUS_CH_OPTIMIZATIONS — backfill/merge cost unmeasured at production volume pending real-world calibration)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `loki_catalog_mv`                   | 24.10      | experimental | no                   | (none)                                               | REFRESH EVERY 5 MINUTE materialized view for /detected_labels' selector-less requests (server >= 24.10, opt-in via CERBERUS_CH_OPTIMIZATIONS — refresh scan cost unmeasured at production volume pending real-world calibration)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `tempo_tag_catalog_mv`              | 24.10      | experimental | no                   | (none)                                               | REFRESH EVERY 5 MINUTE materialized view for /search/tags and /search/tag/{name}/values' unfiltered resource+span lookups (server >= 24.10, opt-in via CERBERUS_CH_OPTIMIZATIONS — refresh scan cost unmeasured at production volume pending real-world calibration)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `trace_id_bitmap_filter`            | 25.11      | experimental | yes                  | (none)                                               | stamp min_table_rows_to_use_projection_index=0 on TraceId-keyed predicates/joins so the projection-index bitmap PREWHERE path (server >= 25.11) is reachable regardless of table size (result-equivalent, auto-enabled)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `arg_and_max_fusion`                | 25.11      | experimental | yes                  | (none)                                               | fuse RangeLWR.SampleTimestamp's and vector_join's non-derived instant-mode argMax(Value, TimeUnix) + max(TimeUnix) pair into one argAndMax(Value, TimeUnix) (server >= 25.11, auto-enabled — tie-invariant, proven-equivalent substitution)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `result_cache`                      | 24.8       | stable       | yes                  | (none)                                               | stamp use_query_cache=1 + query_cache_ttl on cerberus-eligible fully-closed read paths (result cache, boot-probed knob availability, server >= 24.8)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `lazy_materialization`              | 25.11      | experimental | yes                  | (none)                                               | stamp query_plan_optimize_lazy_materialization=1 + query_plan_max_limit_for_lazy_materialization=<request LIMIT> on any Limit(OrderBy(...)) plan shape — Tempo's search paths and Loki's log-line limit pushdown (server >= 25.11, auto-enabled — result-equivalent, chDB-verified)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `explain_estimate`                  | none       | experimental | no                   | (none)                                               | advisory EXPLAIN ESTIMATE pre-flight for solver K clamping and per-rung admission priors (no version floor — available since 21.9 — opt-in via CERBERUS_CH_OPTIMIZATIONS; auto never picks it pending real-world calibration)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `cardinality_probe`                 | none       | experimental | no                   | (none)                                               | advisory bounded count()/uniqUpTo(100)/uniqCombined64 cardinality pre-probe complementing explain_estimate's marks-level estimate with real distinct-series fan-out, across five GridCarrier kinds (no version floor; opt-in via CERBERUS_CH_OPTIMIZATIONS; auto never picks it pending real-world calibration)                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `full_text_index`                   | 26.2       | experimental | no                   | (none)                                               | swap idx_lower_body from tokenbf_v1 to TYPE text on CREATE, plus an additive idx_body_text on existing tables (server >= 26.2 — verified GA floor, opt-in via CERBERUS_CH_OPTIMIZATIONS — backfill/maintenance cost unmeasured at production volume)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `text_index_line_filter`            | 26.4       | experimental | no                   | (none)                                               | prepend an ANDed per-token LIKE strict-superset prefilter ahead of the unchanged row predicate for non-negated LogQL line filters (server >= 26.4 — verified LIKE-via-text-index floor, opt-in via CERBERUS_CH_OPTIMIZATIONS, inert without full_text_index)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `trace_id_external_table`           | none       | experimental | no                   | (none)                                               | push the /api/search two-phase phase-A TraceId set as a native-protocol external table instead of a literal IN list above a byte threshold (no version floor, native-protocol, opt-in via CERBERUS_CH_OPTIMIZATIONS -- EXPLAIN-verified idx_trace_id parity, #2783)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `ts_tag_groups`                     | 26.2       | experimental | no                   | (none)                                               | group the instant-mode duplicate-labelset guard's name-drop collapse on a UInt64 tag-group id (timeSeriesTagsToGroup), not the raw Attributes Map, rehydrating via timeSeriesGroupToTags in the projection (server >= 26.2, no experimental gate, opt-in -- #2750)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| `ts_throw_duplicate_series_if`      | 26.2       | experimental | yes                  | (none)                                               | swap the duplicate-labelset guard's HAVING from throwIf(uniqExact(MetricName) > 1, <static message>) to timeSeriesThrowDuplicateSeriesIf, which names the actual colliding tags (server >= 26.2, no experimental gate, no measured downside -- #3038)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `exp_histogram_two_level`           | none       | stable       | yes                  | (none)                                               | stamp group_by_two_level_threshold_bytes=1 on a windowed exponential-histogram plan so the aggregator converts to its two-level table at once instead of feeding the array stages one whole-state block (result-equivalent, no version floor, measured 157 -> 27 MiB at 21 anchors and 383 -> 53 MiB at 61 -- #3247)                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `histogram_adaptive_aggregator_off` | 26.8       | stable       | yes                  | (none)                                               | stamp enable_adaptive_aggregator=0 on a plan whose sample reductions are all per-series windows or sit above one, so the samples aggregate per thread instead of through the adaptive aggregator's backlogs; a LogQL plan keeps the aggregator and gets adaptive_aggregator_freeze_threshold_bytes=0 instead, and a plan that reduces its windows' output into many groups gets neither (result-equivalent, server >= 26.8, measured 541 -> 210 MiB on the classic by-route quantile over rate() -- #4934)                                                                                                                                                                                                                                                                     |
| `classic_bucket_layout_two_level`   | none       | stable       | yes (>=26.3, <26.8)  | (none)                                               | stamp group_by_two_level_threshold_bytes=8388608 on a plan carrying a classic-bucket selection's stale-marker layout, so once the per-series aggregate passes 8 MiB the stages fanning its rows out into buckets read it in buckets across every stream instead of in one block (result-equivalent; auto picks it on server >=26.3, <26.8, measured 961 -> 449 ms and 280 -> 54 MiB on the instant sum by (le) on 26.3 -- #4519)                                                                                                                                                                                                                                                                                                                                               |
| `query_log_union`                   | none       | experimental | no                   | (none)                                               | read query actuals from system.all_query_log (rotated query_log tables and cluster replicas) instead of the local system.query_log (opt-in, probe-gated on the server's create_union_system_log_tables section and SELECT grant, falls back to the local log when blocked)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `xcerb_histogram_quantile`          | 26.6       | experimental | no                   | (none)                                               | answer a classic histogram_quantile with the xCerbHistogramQuantile WebAssembly UDF once its answers check out on every server (opt-in, needs the experimental WebAssembly server setting and the module installed on every replica, server >= 26.6.4 or >= 26.7.4; result-equivalent, the generated SQL answers whatever the function does not)                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `move_to_prewhere`                  | none       | stable       | yes (>=24.11, <26.2) | (none)                                               | emit no explicit PREWHERE on a filtered scan and leave the split to the server's optimize_move_to_prewhere (result-equivalent; auto picks it on server >= 24.11 and < 26.2, where the server's split measured lower peak memory)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `canonical_map_type_cast`           | none       | stable       | yes (<25.1)          | (none)                                               | cast the mapSort-ordered series key, and every mapConcat, mapApply or mapFilter result an operator that can spill reads, back to its parsed type so a GROUP BY or sort over it that spills reads its blocks back (result-equivalent; auto picks it on server < 25.1, where those functions return a type the spilled read-back rejects)                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `search_drain_scalar_traces`        | none       | stable       | yes (>=26.2, <26.4)  | (none)                                               | drain a bounded search's chosen traces by testing them in the scan's PREWHERE as a scalar bound once, instead of as a GLOBAL IN set (result-equivalent; auto picks it on server >=26.2, <26.4)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `search_drain_trace_bounds`         | none       | stable       | yes (>=26.2, <26.4)  | (none)                                               | drain a bounded search that ranks the spans it drains by keeping, in the scan's PREWHERE, only the rows between its chosen traces' earliest and latest timestamp whose trace is a chosen one, all bound once as a scalar (result-equivalent; auto picks it on server >=26.2, <26.4)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `merge_plan_filters`                | 24.7       | stable       | yes (<24.11)         | (none)                                               | stamp query_plan_merge_filters=1 on a plan whose LogQL per-row stage leaves a filter on a value it computes above the scan's scope, such as an unwrap's, so that filter reaches the table's PREWHERE (result-equivalent; auto picks it on server >= 24.7 and < 24.11, the releases that have the setting off by default)                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `vector_join_analyzer_rewrites_off` | 25.2       | stable       | yes                  | (none)                                               | stamp optimize_and_compare_chain=0 and optimize_extract_common_expressions=0 on a plan carrying a vector-vector join, so the analyzer does not hash both operand subqueries for every comparison and disjunct of the join's ON and WHERE clauses (result-equivalent, server >= 25.2 -- #4925)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
<!-- END GENERATED: chopt-feature-table -->

The hand-authored `effect` column below stays OUTSIDE the generated block: it
carries operator judgement the registry cannot derive, for the features whose
behaviour needs more than the registry's one line. Where a feature needs an
`allow_experimental_*` setting, that setting is co-stamped by the **engine plan
path** (it inspects the post-optimize plan and stamps the setting on exactly the
queries that use the native node) — so the co-stamp fires whether the feature
was reached via `auto` or by explicit listing. The generated table above is the
authoritative list, one row per feature; a feature absent from the table below
is described by its `doc` cell alone. Why a given feature carries its
`autoSelect` flag is recorded in
[`clickhouse-optimizations.background.md`](clickhouse-optimizations.background.md).

| id                                  | experimental setting                                 | effect                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| ----------------------------------- | ---------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `aggregation_in_order`              | (none)                                               | stamps `optimize_aggregation_in_order=1` when the plan's Aggregate GROUP BY is a bare-column prefix of the scanned table's sorting key. Result-equivalent.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `condition_cache`                   | (none)                                               | stamps `use_query_condition_cache=1` (+`enable_analyzer=1`, analyzer-gated) on predicate-stable read paths. Result-equivalent (a cache).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| `ts_grid_range`                     | `allow_experimental_time_series_aggregate_functions` | opts eligible `rate(<counter>[<range>])` query_range shapes onto the native `timeSeriesRateToGrid` aggregate. Auto-enabled on server >= 25.9 (experimental maturity).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `ts_grid_resample`                  | `allow_experimental_time_series_aggregate_functions` | opts the range-mode instant-vector staleness shape onto the native `timeSeriesResampleToGridWithStaleness` aggregate, retiring the argMax fan-out. Auto-enabled on server >= 25.9.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `columnar_result_decode`            | (none)                                               | client-side: decodes the `query_range` matrix shape via the ch-go columnar path (label map built once per run, not per row). No server setting, no version floor. Opt-in only (never auto).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `ts_grid_changes`                   | `allow_experimental_time_series_aggregate_functions` | opts eligible `changes(<v>[<range>])` query_range shapes onto the native `timeSeriesChangesToGrid` aggregate, retiring the `arrayPopBack`/`arrayPopFront` fan-out. Opt-in only (never auto) — the builtin diverges from reference Prometheus on NaN-adjacent windows, [#1721](https://github.com/tsouza/cerberus/issues/1721); server still needs >= 25.9.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `ts_grid_resets`                    | `allow_experimental_time_series_aggregate_functions` | opts eligible `resets(<counter>[<range>])` query_range shapes onto the native `timeSeriesResetsToGrid` aggregate, retiring the `arrayPopBack`/`arrayPopFront` fan-out. Auto-enabled on server >= 25.9.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `ts_grid_deriv`                     | `allow_experimental_time_series_aggregate_functions` | opts eligible `deriv(<gauge>[<range>])` query_range shapes onto the native `timeSeriesDerivToGrid` aggregate (per-window least-squares slope), in place of the linearRegression fan-out. Auto-enabled on server >= 25.9.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| `ts_grid_predict_linear`            | `allow_experimental_time_series_aggregate_functions` | opts eligible `predict_linear(<gauge>[<range>], t)` query_range shapes (whole-second literal `t`) onto the native `timeSeriesPredictLinearToGrid` aggregate (per-window slope\*t + intercept forecast), in place of the linearRegression fan-out. Auto-enabled on server >= 25.9.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `ts_grid_recollapse`                | `allow_experimental_time_series_aggregate_functions` | defers the OTel -> Prometheus label-shaping tower PAST an eligible `ts_grid_range` rate grid, splitting it into `timeSeriesRateToGridState` over the raw keys and `timeSeriesRateToGridMerge` over the shaped ones, so the reshape runs once per raw series instead of once per raw row. Narrows `ts_grid_range`. Auto-enabled on server >= 25.9.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `ts_grid_increase`                  | `allow_experimental_time_series_aggregate_functions` | opts eligible `increase(<counter>[<range>])` query_range shapes onto the SAME native `timeSeriesRateToGrid` aggregate `ts_grid_range` uses, multiplied back by the window seconds at emit time (`increase()` is `extrapolatedRate()` without the final `/range` divide). Retires the `arrayJoin` sample-per-anchor fan-out. Auto-enabled on server >= 25.9.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `quantile_prom_histogram`           | (none)                                               | opts the classic `histogram_quantile(phi, ...)` rank walk onto the native `quantilePrometheusHistogram(phi)(le, cum)` aggregate over a BOUNDED ARRAY JOIN window (at most 3 rungs per row, not the whole bucket ladder), retiring the `arrayCumSum`/`arrayFirstIndex`/interpolation chain. Opt-in only (never auto): faster at real-world series counts, and the bounded window measures ~1.5x-2x less native memory than the original unbounded emission at every cardinality tested — but memory still eventually crosses above the classic walk's, so keep a single call under ~22,500 series (the conservative, 1.5x end of the measured range; up to ~30,000 is achievable in the best-measured case) ([#2790](https://github.com/tsouza/cerberus/issues/2790)).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `map_bucketed_serialization`        | (none)                                               | stamps `map_serialization_version='with_buckets'` on new logs/traces tables' `CREATE TABLE` SETTINGS tail only, never metrics. Fully transparent to reads (no chsql/chplan change — ClickHouse's Map reader already resolves the bucket for a subscript/`mapContains` read). Opt-in only (never auto): a full-map read measures ~2x slower, and only NEW tables get it — an existing table keeps `basic` until re-provisioned.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `ts_grid_last_over_time`            | `allow_experimental_time_series_aggregate_functions` | opts eligible `last_over_time(<v>[<range>])` query_range shapes onto the SAME native `timeSeriesResampleToGridWithStaleness` aggregate `ts_grid_resample` uses, with `[range]` as the staleness parameter in place of the bare-selector shape's fixed 5m lookback. Retires the windowed-array `window_vals[length(window_vals)]` fan-out. Opt-in only (never auto): new 26.6 floor, above the family's usual 25.9, fixing two real correctness bugs ([#106504](https://github.com/ClickHouse/ClickHouse/pull/106504), [#106577](https://github.com/ClickHouse/ClickHouse/pull/106577)) that bite the common window-smaller-than-step shape.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `column_statistics`                 | (none)                                               | installs the curated `ADD STATISTICS IF NOT EXISTS` ALTER registry on the metrics/logs/traces fact tables — `uniq` on the String-family identity columns (ServiceName/MetricName/SpanName/TraceId), `minmax, uniq` on the numeric ones (SeverityNumber/AggregationTemporality), `minmax, uniq, tdigest` on Duration — feeding the query planner real cardinality estimates for PREWHERE-pushdown and join-ordering. Opt-in only (never auto): unsupported on ClickHouse Cloud (tolerated, not fatal), and while a live probe confirms statistics DO reorder cerberus's own explicit PREWHERE conjuncts, the real-world magnitude on production data is still uncalibrated.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `join_spill`                        | (none)                                               | stamps `max_bytes_before_external_join=cap/2` (the SAME cap-relative arithmetic the unconditional `max_bytes_before_external_group_by`/`sort` stamps use) on join-bearing plans: PromQL vector matching (one-to-one, `group_left`/`group_right`, mixed), `info()`, TraceQL structural joins, cross joins, and the delta-prefix LEFT JOIN. Result-equivalent and auto-enabled on server >= 26.4 — an OOM abort is an availability bug, not an optimization opportunity, mirroring the group_by/sort stamps' own posture. Explicit stamp, not the 26.5+ `max_bytes_ratio_before_external_join` default, which is silently ignored with no server/user memory limit configured.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `distinct_spill`                    | (none)                                               | stamps `max_bytes_before_external_distinct=cap/2` (the same `spillThreshold` the group_by/sort/join stamps use) on every data-plane query once listed explicitly on server >= 26.9, so a high-cardinality `DISTINCT` (the TraceQL structural closures, the set-operation match-key subqueries, the lag-adjacency sample dedup) spills to disk instead of aborting at the cap. Result-equivalent except for the float-key caveat below. Inside a recursive CTE the step's `DISTINCT` spills while the step's output stays in memory.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `exp_histogram_two_level`           | (none)                                               | stamps `group_by_two_level_threshold_bytes=1` on a plan carrying a WINDOWED exponential-histogram per-series grouping (an exp-histogram IR node over a `RangeBucketFanout`), so ClickHouse's aggregator converts to its two-level hash table at once instead of handing the array stages above it one block holding every group's whole `groupArray` state. Result-equivalent; no version floor (the setting long predates the 24.8 baseline). Measured on a real ClickHouse 26.6, the same panel query with two-level disabled / at its 50 MB default / stamped: 21 anchors 157.38 / 157.38 / 26.67 MiB, 61 anchors 383.43 / 383.43 / 53.09 MiB, 361 anchors 2451.64 / 249.91 / 249.90 MiB — below the default the aggregator never converts and the fan-out is unbounded, past it the default converts on its own and the stamp is a no-op, which is why the same query used LESS memory at 361 anchors than at 61 before this. Auto-enabled: an unbounded peak is an availability bug, mirroring `join_spill`'s posture. The plan-shape gate is load-bearing rather than cautious — forcing two-level costs a fixed ~18 MiB on a scalar-state aggregation (`sum by (event) (rate(counter[5m]))` over 225 series measured 6.69 -> 25.83 MiB), so it is never stamped globally ([#3247](https://github.com/tsouza/cerberus/issues/3247)).                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `histogram_adaptive_aggregator_off` | 26.8                                                 | stamps `enable_adaptive_aggregator=0` on a statement whose sample reductions are all per-series windows (range functions, a classic histogram's range-query windows, and `rate()`, `increase()` or `irate()` over an exponential histogram) or merges above one, so the samples aggregate per thread instead of waiting, labels included, in the adaptive aggregator's per-bucket backlogs ([ClickHouse#111459](https://github.com/ClickHouse/ClickHouse/pull/111459), on by default from 26.8). The setting covers every subquery, so a statement that also carries a reduction with no window beneath it, such as a bare exponential-histogram selector or an instant classic-histogram window, gets no stamp. Neither does a PromQL or TraceQL range query that keeps a group per step of each series, or of each group another aggregate reads again, above its windows, or that matches aggregates with `on(...)` or `ignoring(...)`, such as `count(count by (pod) (x))`, a `group_left` match or a ratio of two `sum by`: per-thread tables hold several copies of those groups. Nor does a range query that reads latest samples only, whose window the aggregator leaves alone. A LogQL statement keeps the adaptive aggregator and gets `adaptive_aggregator_freeze_threshold_bytes=0` instead: its series are the labels extracted from each line, often one line each, which per-thread tables hold several copies of ([#5062](https://github.com/tsouza/cerberus/issues/5062)). Result-equivalent. Measured on 26.8.36.3 over the perf-nightly sample, on statements the server has not run before: the classic by-route quantile over `rate()` 541 MiB unstamped and 210 MiB stamped, and `avg_over_time` summed by a label 534 and 153 MiB ([#4934](https://github.com/tsouza/cerberus/issues/4934)). |
| `classic_bucket_layout_two_level`   | (none)                                               | stamps `group_by_two_level_threshold_bytes` at 8 MiB on a plan carrying a classic `_bucket` selection's stale-marker layout (the per-series aggregate that takes the series' union of bounds and carries its rows through as one `groupArray` of tuples, which the stages above expand into one sample per bucket), so once that aggregate passes 8 MiB it emits its result in buckets spread over the streams instead of one block a single thread fans out; a small metric's aggregate stays single-level, where converting at once cost it about 35 MiB on 26.3 ([#4532](https://github.com/tsouza/cerberus/issues/4532)). Result-equivalent. Auto-picked from 26.3 up to 26.8: statement replays on 26.3.17.56 measured the instant `sum by (le) (<bucket>)` 961 -> 449 ms and 280 -> 54 MiB, and on 26.4 to 26.7 measured that query faster and smaller stamped; served on 26.4 to 26.7, the stamp cut the three instant shapes' peak five- to six-fold with no consistent change in time; 26.8.36.3 measured the instant selection 264 -> 317 ms slower, so the range ends there ([#4519](https://github.com/tsouza/cerberus/issues/4519)).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `result_cache`                      | (none)                                               | stamps `use_query_cache=1` + `query_cache_ttl` (`CERBERUS_RESULT_CACHE_TTL`, default 5m) + `query_cache_nondeterministic_function_handling=ignore` (so a statement ClickHouse's cache declines for a non-deterministic function costs a cache miss, not the query) on a query whose evaluated window is fully CLOSED — every carrier's DATA window edge (`End - Offset`, so a negative `offset`, which shifts evaluation forward, is caught) strictly before now minus `CERBERUS_RESULT_CACHE_INGEST_LAG` (default 5m), judged for instant-shape carriers too so an `@` pin at the live edge cannot ride alongside a closed request grid, no zero-time "resolve at emit time" sentinel anywhere, and no literal `now()`/`now64()` expression anywhere in the plan (issue [#2781](https://github.com/tsouza/cerberus/issues/2781)). No version floor above the 24.8 baseline — the setting family predates it — but gated on a boot capability probe (`ProbeResultCacheCapability`) since a hardened profile can pin/forbid `use_query_cache` even on a version-capable server.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `lazy_materialization`              | (none)                                               | stamps `query_plan_optimize_lazy_materialization=1` + `query_plan_max_limit_for_lazy_materialization=<request LIMIT>` (+`enable_analyzer=1`, analyzer-gated) on a plan carrying exactly one `Limit(OrderBy(...))` shape — Tempo's `/search/recent`, `boundNewestTraces`, and structural two-phase's phase-A ranking. Result-equivalent (IO order only); the knob is sized to the request's own LIMIT rather than a fixed ceiling because a knob below the actual LIMIT silently falls back to eager reads. Auto-enabled on server >= 25.11. Replaces the hand-rolled `late_mat.go` JOIN-back rewrite, deleted alongside this feature (issue [#2782](https://github.com/tsouza/cerberus/issues/2782)) after confirming it never fired on any production query path.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `explain_estimate`                  | (none)                                               | runs `EXPLAIN ESTIMATE` (no execution) over a ModeAuto-eligible candidate's inner scan as an ADVISORY input to the solver's fan-out factor `K` and the per-rung admission learner's priors — see `docs/solver.md` §"Advisory EXPLAIN ESTIMATE (issue #2787)". Never a correctness gate; the fan-out remains the permanent fallback. Opt-in only (never auto): real-world value against production traffic is still uncalibrated.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `ts_grid_group_array`               | `allow_experimental_time_series_aggregate_functions` | swaps rate/increase/delta's array-fold assembly (`groupArray`+`arraySort`, plus the `arrayReverse`/`arrayCompact`/`arrayReverse` dedup triple at the four sites that already carry it) for the native `timeSeriesGroupArray` aggregate. Scoped to the three plain sites; the split-window `groupArrayIf` sites and the fused multi-arm variant tower stay hand-rolled (see the registry doc for why). Opt-in only (never auto): the native duplicate-timestamp collapse is insertion-order-dependent on a NaN-adjacent duplicate, unlike the fan-out's own deterministic rule — the same class of divergence that keeps `ts_grid_changes` opt-in.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `ts_grid_delta`                     | `allow_experimental_time_series_aggregate_functions` | opts eligible `delta(<gauge>[<range>])` query_range shapes onto the native `timeSeriesDeltaToGrid` aggregate, retiring the `arrayPopBack`/`arrayPopFront` extrapolated-difference fan-out. Same eligibility funnel as `ts_grid_range` (whole-second step / range / offset, plain Scan/Filter input); a window carrying a temporality column never qualifies and there is no UNION split — `delta()` is gauge-only. Auto-enabled on server >= 25.9. Fixture: `test/spec/promql/native_delta_range_step.txtar`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `ts_grid_irate`                     | `allow_experimental_time_series_aggregate_functions` | opts eligible `irate(<counter>[<range>])` query_range shapes onto the native `timeSeriesInstantRateToGrid` aggregate, retiring the trailing-pair `window_pairs[length]` / `window_pairs[length - 1]` fold — or, with `laginframe_adjacency` on, the lagInFrame annotation that fold otherwise yields to. A temporality-bearing window is split into a CUMULATIVE-native arm and a DELTA fan-out arm under one `UNION ALL`. Auto-enabled on server >= 25.9. Fixtures: `test/spec/promql/native_irate_range_step.txtar`, `test/spec/promql/native_irate_temporality_union.txtar`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `ts_grid_idelta`                    | `allow_experimental_time_series_aggregate_functions` | `ts_grid_irate`'s sibling for `idelta(<gauge>[<range>])`: the native `timeSeriesInstantDeltaToGrid` aggregate in place of the same trailing-pair fold (or lagInFrame annotation). No temporality split — `idelta()` is gauge-only, so a window carrying a temporality column falls back. Auto-enabled on server >= 25.9. Fixture: `test/spec/promql/native_idelta_range_step.txtar`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `ts_grid_vector_agg`                | `allow_experimental_time_series_aggregate_functions` | folds an outer `sum` / `min` / `max` / `avg` / `count` `by` / `without` directly into an eligible native grid through the `-ForEach` combinators (`sumForEach`, `minForEach`, …), so only the already-aggregated per-output-series grid is `ARRAY JOIN`ed — once — instead of exploding every per-series grid to (series, anchor) rows and re-grouping. Applies to any bare native grid (rate / increase / changes / resets / delta / deriv / predict_linear) and to rate() / increase()'s temporality `UNION ALL`, where it folds into the CUMULATIVE arm only. `stddev` / `stdvar` / `quantile` / `group` / `topk` / `bottomk` / `count_values` and irate's union never fold. Narrows `ts_grid_range`'s family: inert without a native grid. Opt-in only (never auto). Fixtures: `test/spec/promql/native_rate_vector_agg_temporality_union.txtar`, `test/spec/promql/native_delta_vector_agg_range_step.txtar`, `test/spec/promql/native_changes_vector_agg_by_range_step.txtar`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `laginframe_adjacency`              | (none)                                               | opts eligible query_range `changes` / `resets` / `irate` / `idelta` shapes onto one sorted `lagInFrame(Value)` / `lagInFrame(TimeUnix) OVER (PARTITION BY <series> ORDER BY TimeUnix)` annotation pass plus fixed-size per-anchor accumulators (`countIf` / `sumIf`), retiring the per-(series, anchor) `groupArray` window array. No version floor, no server setting. Sits BENEATH the four native lowerers, so it is reached only for a window the native path declines — the native feature unlisted (`ts_grid_changes` is opt-in), server below 25.9, experimental setting forbidden, or a non-native input shape. Not eligible: a subquery-internal window (no pinned Start/End), a DELTA-prefix side-scan, a fused multi-arm window. Auto-enabled: bit-identical to the fan-out (`internal/chsql/range_window_lag_adjacency_chdb_test.go`). Fixtures: `test/spec/promql/lag_adjacency_{changes_nan_run,resets_range_step,irate_delta_temporality_range,idelta_duplicate_ts}.txtar`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `fixed_accumulator_extrapolated`    | (none)                                               | opts eligible query_range `rate` / `increase` / `delta` shapes onto per-(series, anchor) fixed-size aggregates — `countIf`, `minIf` / `maxIf` (first / last timestamp), `argMinIf` / `argMaxIf` (first / last value) and a `sumIf` counter-reset term over `laginframe_adjacency`'s own `lagInFrame` kernel — retiring the `groupArray` / `arraySort` array-fold. The extrapolation arithmetic runs over those scalars per anchor. Sits BENEATH `ts_grid_range` / `ts_grid_increase` / `ts_grid_delta`, so it is reached only for a window the native path declines — which includes every temporality-bearing counter window (the DELTA / CUMULATIVE branch and the DELTA-prefix reconstruction are decomposed too). Not eligible: a subquery-internal window, a fused multi-arm window. No version floor, no server setting. Opt-in only (never auto): a real ClickHouse 26.6.4.55 A/B read half the source rows and ~20% fewer bytes at neutral wall-clock, but at ~1.8-2x the array-fold's peak memory ([#2894](https://github.com/tsouza/cerberus/issues/2894)). Fixtures: `test/spec/promql/fixed_accumulator_{rate,increase,delta}_range_step.txtar`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `sorted_slab_over_time`             | (none)                                               | opts eligible query_range `sum_over_time` / `avg_over_time` / `first_over_time` / `stddev_over_time` / `stdvar_over_time` / `mad_over_time` shapes onto ONE sorted `groupArray` slab per series, each anchor's window sliced out with `arrayFilter` and reduced in place (`arraySum` / `arrayAvg` / …), retiring the per-sample `arrayJoin` fan-out plus the per-(series, anchor) regroup — the only `arrayJoin` left explodes each series' already-reduced anchor grid. The engine stamps `max_block_size=1` on every dispatch carrying this shape (a mandatory companion, applied to the whole statement). `min` / `max` / `count` / `present_over_time` never reach it (direct aggregates), `last_over_time` has its own lowerer, `quantile_over_time` has no slab reducer. Not eligible: a subquery-internal window, a fused multi-arm window. No version floor. Opt-in only (never auto): measured before the block-size stamp existed at 6-9x the array-fold's peak memory, OOMing a 6 GiB cap at 500 series / 480 anchors where the array-fold held at 535 MiB ([#2894](https://github.com/tsouza/cerberus/issues/2894)); the stamp fixed that cause and every re-measured case then beat the array-fold ([#3046](https://github.com/tsouza/cerberus/issues/3046)), and `auto` waits on a fresh A/B of the fixed shape. Fixtures: `test/spec/promql/sorted_slab_{sum,avg,first,stddev,stdvar,mad}_over_time_range_step.txtar`.                                                                                                                                                                                                                                                                                                                                                                                |
| `classic_bucket_merge_summap`       | (none)                                               | opts the classic-histogram `histogram_quantile(phi, sum by (le) (…))` cross-series merge — the SUM fold only — onto `sumMap(bounds, counts)` over each row's own cumulated ladder, retiring the `groupArray` + per-rung `arrayFilter` rescan fold. Every other fold (`avg` / `min` / `max` / `count` / …) keeps the `groupArray` fold whether or not the feature is on. No version floor, no server setting. Opt-in only (never auto): a real-ClickHouse re-measurement found its cost within ~1% of the fold's at every point tested ([#2923](https://github.com/tsouza/cerberus/issues/2923)). Fixtures: `test/spec/promql/histogram_quantile_sum_by_le_summap.txtar`, `test/spec/promql/histogram_quantile_sum_by_le_summap_heterogeneous.txtar`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `exp_histogram_merge_summap`        | (none)                                               | opts the across-series exponential-histogram merge — `sum()` / `avg()` of native histograms, instant or range mode, with or without `by` / `without` — onto a two-pass `sumMap`-keyed reshape (pass one resolves the group's merged scale, pass two merges each row's buckets keyed by their downscaled index), retiring the `groupArray` + per-bucket `arrayReduce` / `arraySlice` picker fold. Each shape has its own budget guard (`internal/promql/exp_histogram_merge_summap_bound.go`); a plan over its guard keeps the fold. No version floor, no server setting. Opt-in only (never auto): a real ClickHouse 26.6 measurement found 13-43x less memory at the ~160-bucket OTel-SDK default width once row counts reach the hundreds, but parity at a single series and MORE memory than the fold for one series at bucket width 1,280 and up ([#2757](https://github.com/tsouza/cerberus/issues/2757)). Fixtures: `test/spec/promql/exp_histogram_merge_summap.txtar`, `test/spec/promql/exp_histogram_avg_merge_summap.txtar`, `test/spec/promql/exp_histogram_merge_summap_multigroup.txtar`, `test/spec/promql/exp_histogram_merge_summap_range_multigroup.txtar`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `arg_and_max_fusion`                | (none)                                               | fuses the `argMax(Value, TimeUnix)` + `max(TimeUnix)` aggregate pair into one `argAndMax(Value, TimeUnix)` call, destructured with `tupleElement` in the outer SELECT, at two sites: the staleness-lookback selector collapse when `timestamp(<selector>)` asks for the sample's own timestamp (the one selector shape the native resample cannot serve, in instant and range mode alike), and a vector-matching join side's non-derived, non-step-aligned latest-sample aggregation. Every other collapse / join shape is byte-identical. Server >= 25.11, no server setting. Auto-enabled: tie-invariant. Fixture: `test/spec/promql/timestamp_of_metric_range_step_argandmax_fusion.txtar`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `trace_id_external_table`           | (none)                                               | in Tempo `/api/search`'s structural two-phase fetch, pushes phase A's TraceId set to phase B as a native-protocol external table — `TraceId IN (SELECT TraceId FROM <external table>)` — instead of a literal `IN ('…', …)` splice, only when the literal's estimated bytes across the five closure scan sites would exceed 64 KiB (`traceIDLiteralByteBudget`); below that the literal splice stays, and `idx_trace_id` prunes both forms identically ([#2783](https://github.com/tsouza/cerberus/issues/2783)). Requires `CERBERUS_CH_PROTOCOL=native` (the default) — inert under `http`. No version floor. Opt-in only (never auto). Tests: `internal/api/tempo/structural_two_phase_external_table_test.go`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `ts_tag_groups`                     | (none)                                               | on the instant-query duplicate-labelset guard's name-drop collapse, groups on `timeSeriesTagsToGroup(Attributes)` (a UInt64 tag-group id) instead of the raw Attributes `Map`, rehydrating `Attributes` with `timeSeriesGroupToTags` in a wrapping Project (two query levels — ClickHouse rejects the one-level form). Only that guard, only under `/api/v1/query`: a group id is per-query state and cannot cross a route-B shard, so no range-mode grouping site uses it. Server >= 26.2, no server setting. Opt-in only (never auto): a real ClickHouse 26.2 A/B measured it 2-3x slower at 100 distinct label sets and ~50% slower at 200,000, with a mixed memory result ([#2750](https://github.com/tsouza/cerberus/issues/2750), [#2880](https://github.com/tsouza/cerberus/issues/2880)). Test: `internal/api/prom/handler_tag_groups_realch_integration_test.go`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `ts_throw_duplicate_series_if`      | (none)                                               | swaps every duplicate-labelset guard's HAVING abort from `throwIf(uniqExact(MetricName) > 1, '<static message>') = 0` to `timeSeriesThrowDuplicateSeriesIf(count() > 1, timeSeriesTagsToGroup(Attributes)) = 0` (reusing the existing tag-group id column under `ts_tag_groups`), so ClickHouse's error names the colliding tags. Only the message changes; the query aborts either way, and the feature is independent of `ts_tag_groups`. Server >= 26.2, no server setting. Auto-enabled. Test: `internal/api/prom/handler_chdb_throw_duplicate_series_if_test.go`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |

Notes:

- **`aggregation_in_order`** stamps `optimize_aggregation_in_order=1` when
  its eligibility check passes: single Aggregate, all GROUP BY keys bare columns, single
  physical table, GROUP BY an ordered prefix of the table's deployed sorting key
  (see [Schema divergence](operations.md#schema-divergence-metrics-sort-key-and-timestamp-type)).
  Its enablement flows from the resolved set. The emitter's `PREWHERE`
  promotion ranks a filter's conjuncts by the same deployed key, except where
  `move_to_prewhere` leaves the split to the server.
- **`move_to_prewhere`** removes the emitter's explicit `PREWHERE` from every
  filtered table scan of every head and writes all of its conjuncts into
  `WHERE`, so the server's `optimize_move_to_prewhere` (on by default) places
  the split. `auto` picks it on servers `>= 24.11` and `< 26.2` only; outside
  that range the emitter's own split stays. It needs no server feature, so an
  explicit listing enables it on any server. A deployment whose server profile
  sets `optimize_move_to_prewhere=0` reads every filtered scan without a
  `PREWHERE` under this feature, and should leave it out of an explicit list or
  keep the server default.
- **`canonical_map_type_cast`** renders every canonical series key as
  `CAST(mapSort(<m>), toTypeName(<m>))` instead of `mapSort(<m>)`, and every
  `mapConcat` or `mapApply` result `<f>` as `CAST(<f>, toTypeName(<f>))`, in
  every head. A `mapConcat` that is the direct operand of a canonical key is
  left bare, under the key's own cast. So is a Map call whose value reaches no
  operator that can spill: one a filter consumes, or one that only filters,
  limits and projections carry to the result. `auto` picks it on servers `< 25.1`
  only, where an aggregation or sort over the bare Map that spills to disk
  fails reading its blocks back
  (`Cannot convert: Map(String, String) to Map(String, String)`). From 25.1 the
  cast is the identity. An explicit list for a server `< 25.1` must include it,
  or a query whose `GROUP BY` over a label set crosses the spill threshold
  fails.
- **`search_drain_scalar_traces`** renders a bounded Tempo search's drain
  over a filtered scan with the chosen traces bound once as a scalar,
  `WITH (SELECT groupArray(TraceId) FROM (<top-N>)) AS _cerberus_search_traces`,
  and `TraceId IN (SELECT arrayJoin(_cerberus_search_traces)) AND
  indexHint(has(_cerberus_search_traces, TraceId))` appended to the scan's
  `PREWHERE` after the span filter, instead of `TraceId GLOBAL IN (<top-N>)`
  there. The `IN` looks each row's trace id up in a set built once from the
  scalar; `has()` inside `indexHint` skips granules by the trace id skip index
  and is not evaluated per row. `auto`
  picks it on servers `>= 26.2` and `< 26.4`; elsewhere the drain tests the
  chosen traces as a `GLOBAL IN` set. A search `search_drain_trace_bounds`
  drains is drained that way instead.
- **`search_drain_trace_bounds`** renders the drain of a bounded Tempo search
  that ranks the same spans it drains (one with a `by()` or `coalesce()`
  stage) over a filtered scan with the chosen traces and the earliest and
  latest `Timestamp` of their matching spans bound once as a scalar, `WITH
  (SELECT (groupArray(TraceId), min(start), max(end)) FROM (<top-N>)) AS
  _cerberus_search_traces`, and `Timestamp >= _cerberus_search_traces.2 AND
  Timestamp <= _cerberus_search_traces.3` followed by the same set test and
  `indexHint` over `_cerberus_search_traces.1` appended to the scan's
  `PREWHERE` after the span filter. `auto`
  picks it on servers `>= 26.2` and `< 26.4`; elsewhere the drain tests the
  chosen traces as a `GLOBAL IN` set. A plain span search, whose drain reads a
  wider window than its ranking, is drained as `search_drain_scalar_traces`
  says.

  Both features answer the same rows as the `GLOBAL IN` drain on every server,
  and an explicit listing enables either on any server. Under `move_to_prewhere` the
  scan carries no `PREWHERE` of its own and the drain filters the scan's rows
  from outside whatever either asks for.
- **`merge_plan_filters`** stamps `query_plan_merge_filters=1` on a query whose
  LogQL per-row stage leaves a filter on a value it computes above the scan's
  scope (an unwrap source, the labels an unwrap reads) in a `SELECT` above the
  one that reads the table. With the setting the server merges that filter
  into the ones below it and runs it in the table's `PREWHERE`, so the columns
  only later stages read (the detected level's severity columns) are read only
  for the rows it keeps. A query whose filters read only values the scan's
  scope computes (a parser's labels), or the detected level in a stage that
  computes nothing else, whether the scope answers that matcher or, while the
  WHERE-order fact is unset, a `SELECT` above it does, or that has no filter
  above the scan's scope at all, is not
  stamped; neither is a log query, whose filters all run in the scan's scope. `auto` picks it on servers `>= 24.7` and `< 24.11`, the
  releases that ship the setting off; from 24.11 it is the server's default.
  A settings profile that
  refuses the setting gets the query sent again without it, which answers the
  same and reads what it reads without the feature.
- **`condition_cache`** activates only on server `>= 25.3`, outside the builds
  listed under [Known-defective server builds](#known-defective-server-builds),
  and only on a predicate-stable read path, gated conservatively (it needs the
  analyzer); below 25.3 it is a no-op. On a listed build the data-plane client
  instead stamps `use_query_condition_cache=0` on every query, whatever the
  selection. On a build carrying a [shape-scoped defect](#shape-scoped-defects)
  of the cache, the query of that shape runs with it off and every other query
  keeps it.
- **`ts_grid_range`** is `experimental` in maturity but **auto-enabled** on a
  capable server (`>= 25.9`); see
  [`clickhouse-optimizations.background.md`](clickhouse-optimizations.background.md)
  for the validation behind that. It is also reachable by the legacy
  alias (below). Its native aggregate requires the experimental setting to be
  co-stamped on exactly the queries that emit the native node — and the engine
  co-stamps off the post-optimize plan, so the setting fires whether the
  feature was reached via `auto` or explicit listing. It carries one
  divergence from the fan-out: a duplicate `(series, timestamp)` pair where
  one sample is NaN collapses inside the ClickHouse builtin by scan order on
  a server before 26.8.1.2041, and to the finite sample from 26.8.1.2041 on
  (ClickHouse #115920), while cerberus's fan-out fold elects the NaN on every
  server. Every member of the family shares it; the reproduction is recorded
  in [`compatibility.md`](compatibility.md)'s PromQL list, and
  `internal/chsql`'s `TestTSGridFamily_DuplicateSurvivor_RealCH` pins the
  survivor per member and per server build.
- **`ts_grid_resample`** is `experimental` in maturity but **auto-enabled** on
  a capable server (no legacy alias). It shares
  the `timeSeries*ToGrid` family floor (25.9) and the same experimental setting
  as `ts_grid_range`, co-stamped on exactly the queries that emit the native
  resample node. The two features are independent (either can be on without the
  other): the PromQL lowering wires each as a separate boot-decided strategy.
  The native function uses a CLOSED left-edge staleness window
  (`[anchor - lookback, anchor]`) which matches reference Prometheus, vs the
  fan-out's half-open `(anchor - lookback, anchor]`; they diverge only on a
  sample landing exactly on the left boundary.
- **`columnar_result_decode`** is a **client-side** decode optimization with
  **no version floor** (`minVersion` is the always-available zero floor): it
  changes how cerberus reads the result blocks, not what it asks the server to
  do, so it works on any native-protocol server and touches no ClickHouse
  setting. It is **opt-in only** (a perf tradeoff — it owns a second ch-go dial,
  established lazily on the first `query_range` matrix query), so `auto` never
  selects it; list it explicitly
  (`CERBERUS_CH_OPTIMIZATIONS=columnar_result_decode`) to engage it. The decode
  is byte-parity-verified against the row path (`TestColumnarMatrixParity_E2E`).
  It is the registry's example of a non-version-gated opt-in feature.
- **`ts_grid_changes`** is `experimental` in maturity and, unlike the rest of
  the `timeSeries*ToGrid` family, **opt-in only** (`autoSelect: no`): the
  native builtin overcounts by exactly 1 whenever a window's
  chronologically-earliest in-window sample is NaN, and implements no
  NaN-both-sides carve-out at all, so it diverges from reference Prometheus's
  `changes()` on any NaN-adjacent window. It shares the family's **25.9**
  floor and experimental setting, co-stamped on exactly the queries that emit
  the native changes node when explicitly listed.
- **`ts_grid_resets`** is the sibling of `ts_grid_changes` (same PR upstream):
  experimental maturity, auto-enabled on a capable server, same **25.9** floor,
  same experimental setting.
  It opts eligible `resets(<counter>[<range>])` shapes onto the native
  `timeSeriesResetsToGrid` aggregate, retiring the per-window counter-reset
  fan-out.
- **`ts_grid_increase`** reuses `ts_grid_range`'s own `timeSeriesRateToGrid`
  aggregate — there is no dedicated `timeSeriesIncreaseToGrid` upstream — and
  multiplies the per-grid-point result back by the window seconds at emit
  time: Prometheus's `increase()` IS `extrapolatedRate()` without the final
  `/range` divide, so `rate * range` recovers the same undivided extrapolated
  increase the fan-out publishes. Shares `ts_grid_range`'s **25.9** floor and
  experimental setting; `autoSelect: yes` because the divide-then-multiply
  round trip introduces only a 1-ULP float64 rounding divergence from the
  fan-out's direct multiply-then-sum, never a wrong answer the way
  `ts_grid_changes`' NaN-adjacent overcount is. It has no `ts_grid_recollapse`
  counterpart: the label-shaping hoist is wired for `rate()` only.
- **`ts_grid_deriv`** and **`ts_grid_predict_linear`** are the LAST members of
  the `timeSeries*ToGrid` family to adopt the native path: experimental
  maturity, auto-enabled on a capable server, same experimental setting. Both
  pin the family's shared **25.9** floor. `deriv` is the per-window
  least-squares slope; `predict_linear` projects that fit `t` seconds past the anchor. Both replace the
  fan-out's linearRegression; both NULL a window with < 2
  samples (filtered to absent rows), mirroring the fan-out's drop-series
  semantics. `predict_linear` threads its horizon `t` as the aggregate's 5th
  parametric arg, so ONLY a single whole-second literal `t` is native-eligible —
  a computed horizon (`predict_linear(v[r], scalar(x))`) or a fractional `t`
  stays on the exact fan-out arithmetic.
- **`ts_grid_recollapse`** is a **narrowing of `ts_grid_range`**, not an
  independent path: it changes how an already-native rate grid is shaped, so
  with `ts_grid_range` off there is nothing for it to defer and cerberus never
  consults it. On an OTel schema the Attributes map a PromQL series is keyed by
  is not stored — it is COMPUTED, by a `mapSort`/`mapConcat`/`mapUpdate` tower
  that sanitises attribute keys, overlays resource attributes, and folds
  `ServiceName` in. Two-level emit evaluates that tower once per raw SAMPLE ROW,
  beneath the aggregate; this feature evaluates it once per raw SERIES, above the
  aggregate, by splitting the grid into three levels: `…ToGridState` grouped on
  the RAW columns the tower reads, `…ToGridMerge` grouped on the shaped key the
  tower computes, and an outer level that renames the shaped key to its output
  name and ARRAY JOINs the grid against its timestamp axis. No other member of
  the family is eligible today, so the rest pass an empty re-collapse and
  emit the byte-identical two-level shape.
  Its floor is the family's **25.9**, inherited from `ts_grid_range`. See
  [`clickhouse-optimizations.background.md`](clickhouse-optimizations.background.md)
  for the derivation and the merge-exactness probe behind it.
- **`ts_grid_histogram`** moves the classic-histogram `rate()` window fold
  behind `histogram_quantile(phi, <agg> by(le) (rate(<bucket>[range])))` from
  an array expression to an aggregate. The fold it replaces walks the union
  bucket bounds with `arrayMap(u -> …, U)` over a body that READS the group's
  bounds / counts `groupArray`s, and ClickHouse materialises a lambda's
  captured columns once per outer-array element ([ClickHouse
  #54967](https://github.com/ClickHouse/ClickHouse/issues/54967)), so the fold
  builds one copy of the whole per-series bucket matrix per rung. Aggregate
  functions consume rows through `addBatch` and never construct that replica,
  so the same arithmetic expressed as `timeSeriesRateToGrid` over the UNNESTED
  ladder — one row per `(series, le)` carrying that rung's cumulative counter,
  which is exactly what reference Prometheus models `<name>_bucket{le="X"}` as
  — removes the replication.
  Two details carry the semantics the fan-out owns. First, the shape reads
  `timeSeriesResetsToGrid` alongside the rate purely as a per-grid-point
  PRESENCE signal: it is NULL for a window holding zero samples, which is how
  a rung the anchor's window never carried is kept OFF the ladder rather than
  landing on it with a fabricated `0` that the monotonic-envelope repair would
  lift into a moved interpolation bound. Second, the `+Inf` rung is reported by
  every stored row, so its own sample set IS the series' whole in-window sample
  set and its NULL is exactly the per-series two-sample floor the fan-out
  spells as `RangeBucketFanout.MinSamples`.
  DELTA aggregation temporality stays on the fan-out — the native aggregate
  reads a cumulative counter and has no delta branch — so a schema declaring
  the column emits a two-arm `UNION ALL` whose arms read complementary row
  sets, the same split the scalar `ts_grid_range` path already makes.
  Its floor is the family's **25.9**.
- **`quantile_prom_histogram`** replaces the classic-histogram
  `histogram_quantile(phi, <classic-selector>)` rank walk — steps 3-5 of the
  hand-rolled emitter (the observation total, the `arrayFirstIndex` rank-walk
  index, and the linear interpolation with all its edge-case branches) — with
  one `quantilePrometheusHistogram(phi)(le, cum)` call over an `ARRAY JOIN`
  unnest of a BOUNDED window (at most 3 rungs: the rung the target
  cumulative count first reaches, its immediate predecessor, and the
  mandatory `+Inf` terminal — see
  `internal/chsql/histogram_quantile_rankwalk_native.go`'s own header doc)
  of the row's (coalesced ExplicitBounds, coalesced cumulative ladder) pair,
  rather than the whole ladder. It is a DIFFERENT node from
  `ts_grid_histogram` above: that feature
  picks how the range-mode per-series `rate` WINDOW stage is computed (the
  input feeding a `HistogramQuantile` node); this one picks how the quantile
  node ITSELF is computed, uniformly, for every shape that node handles
  (instant bare selector, instant cross-series merge, range-mode bare and
  aggregated, and the float-array variant) — unlike every other feature in
  this registry there is no per-shape fallback, because the native aggregate
  reproduces reference Prometheus's `bucketQuantile` (including its edge
  cases) for any row this node's IR contract accepts.
  Floor **25.10** (the aggregate is absent from ClickHouse's documentation;
  the floor comes from a direct `system.functions` probe) — it is NOT part of
  the `timeSeries*ToGrid` family and shares none of that family's 25.9 floor
  or experimental setting. The emission still has to work around two input-
  contract quirks the probe also surfaced: the aggregate answers `nan`
  whenever no row carries `le = +Inf` (an unconditional terminal pair is
  appended — the genuine overflow rung when the row has one, a synthetic
  tie-cum entry when it does not), and its parametric phi argument must be a
  compile-time-constant value in `[0, 1]` — passing it a NaN or out-of-range
  value throws `PARAMETER_OUT_OF_BOUND` and fails the whole query, since an
  aggregate's parametric argument is evaluated once regardless of which
  branch of an enclosing scalar `if()` would select its result, so the
  argument is clamped unconditionally and reference Prometheus's `-inf` /
  `inf` / `nan` contract is answered in an outer branch that never lets an
  out-of-domain phi reach the aggregate. `AutoSelect` is `false` — see
  [`clickhouse-optimizations.background.md`](clickhouse-optimizations.background.md)
  for the cardinality measurements behind that and behind the ceiling
  below.
  **Operator-facing ceiling: keep any single `histogram_quantile()` call
  under roughly 22,500 series when opting into this feature**. The feature is
  opt-in only (`CERBERUS_CH_OPTIMIZATIONS=quantile_prom_histogram`); this
  cardinality ceiling is the operator guidance for that opt-in. It has no effect
  while `xcerb_histogram_quantile` is in force
  ([`native-kernels.md`](native-kernels.md#what-the-kernels-answer)).
- **`map_bucketed_serialization`** ([#2774](https://github.com/tsouza/cerberus/issues/2774))
  is a SCHEMA feature, not a query-lowering one — it is the only registry
  entry that changes `internal/schema/ddl`'s `CREATE TABLE` output rather
  than the SQL an engine plan emits. It stamps ClickHouse's bucketed Map
  serialization (`map_serialization_version='with_buckets'`) on the logs
  table and the traces spans table only, distributing each Attributes-shaped
  Map column's keys across (by default) 32 hash-selected buckets so a
  single-key read (a PromQL/LogQL label matcher, a TraceQL attribute
  predicate, a tempo `tag_values` scan) decompresses only that key's bucket
  instead of the whole map. **Excludes the five metrics tables**: a metrics
  series' identity IS its whole Attributes map, so every metrics read is
  already a full-map read the family's own ~2x whole-map-read penalty would
  only tax, never benefit. **Read side needs no change at all** — bucket
  selection is internal to ClickHouse's Map column reader; `m['key']` and
  `mapContains(m, 'key')` already emit the identical SQL shape whether or
  not `with_buckets` is active, confirmed against the ClickHouse docs (not
  merely the announcement blog). **Scope is new tables only**: the setting
  lands in the `CREATE TABLE` SETTINGS tail `internal/schema/ddl`'s
  auto-create renders, so an existing deployed table is completely
  unaffected (byte-identical DDL) until it is re-provisioned or an operator
  runs their own `ALTER TABLE ... MODIFY SETTING` — no ALTER-driving
  migration tool ships in this feature. **Version floor is 26.4.** **Key order
  is only preserved from ClickHouse 26.8** (a `bucket_indexes` metadata
  stream); cerberus is safe below that solely because every stream-identity
  read already goes through `mapSort` canonicalization
  (`internal/chplan/canonical_attributes.go`) rather than trusting raw map
  order. `AutoSelect` is `false`: the same source that measures the
  single-key win also measures full-map reads (stream-label rendering, Loki
  `series`/`labels`/`detected_labels`/`index_stats`/`index_volume`, tempo
  `mapConcat`) roughly 2x SLOWER, so enabling it is a deliberate
  single-key-vs-whole-map tradeoff an operator opts into, not a version-gated
  pure win `auto` can assume.
- **`column_statistics`** ([#2766](https://github.com/tsouza/cerberus/issues/2766))
  is the second SCHEMA feature: it adds curated `ALTER TABLE ... ADD
  STATISTICS IF NOT EXISTS` statements (`internal/schema/ddl`'s
  `renderMetricsColumnStatistics` / `renderLogsColumnStatistics` /
  `renderTracesColumnStatistics`) after the existing CREATE / projection /
  skip-index statements for each signal, following the same idempotent
  curated-ALTER pattern as `proj_series`/`proj_metric_metadata` and the
  `idx_agg_temporality` skip index. **Column choice** mirrors cerberus's own
  query patterns rather than a blanket sweep, and the STATISTICS TYPE per
  column is verified against a live ClickHouse 26.5 server rather than
  assumed from the issue's proposal text: ClickHouse rejects `minmax` and
  `tdigest` outright (`Code: 708, ILLEGAL_STATISTICS`) on a `String` /
  `LowCardinality(String)` column, so the String-family identity columns —
  ServiceName + MetricName on every metrics table (all five), ServiceName +
  TraceId on the logs table, ServiceName + SpanName + TraceId on the traces
  spans table — carry `uniq` only, in one shared ALTER per table. The numeric
  columns get their OWN ALTER with `minmax, uniq`: AggregationTemporality
  (`Int32`) on the SAME sum/histogram pair the temporality skip index already
  targets, and SeverityNumber (`UInt8`) on the logs table. Duration
  (`UInt64`) gets a third ALTER carrying an extra `tdigest` type (a range
  predicate — a latency threshold — needs a distribution estimate
  `minmax`/`uniq` alone cannot give). **Version floor is 26.3**, and needs no
  map_bucketed_serialization-style "round up to the next minor": upstream PR
  [#97487](https://github.com/ClickHouse/ClickHouse/pull/97487) ("Make
  statistics GA") merged as `26.3.1.276`, the FIRST 26.3 patch, so every
  26.3 server has it. That PR also renames `allow_experimental_statistics`
  (default off) to `allow_statistics` (default ON) and promotes
  `allow_statistics_optimize` — the setting that actually feeds
  PREWHERE/join-ordering — from beta to GA, still defaulting on, so this
  feature needs no client-side experimental-setting stamp (like
  `map_bucketed_serialization`, unlike the `timeSeries*ToGrid` family).
  **Insert overhead is mitigated upstream, not just asserted**: the same PR
  disables `materialize_statistics_on_insert` by default, so new parts do
  NOT compute statistics synchronously on insert — values populate from the
  existing background merge pool instead. **ClickHouse Cloud refuses ADD
  STATISTICS outright** (statistics are unsupported there); the apply path
  (`internal/schema/ddl.applySignal`, gated by
  `isColumnStatisticsUnsupported`) treats that specific refusal as a
  skip-and-warn, not a fatal error — otherwise a Cloud deployment's
  `setupSchema` retry loop would leave `/readyz` reporting "pending"
  forever. See
  [`clickhouse-optimizations.background.md`](clickhouse-optimizations.background.md)
  for why `AutoSelect` is `false`.
- **`join_spill`** ([#2779](https://github.com/tsouza/cerberus/issues/2779))
  bounds join memory. The plan-shape gate
  (`chplan.HasJoin`, the one join-carrier registry `internal/engine/spill.go`,
  `internal/engine/plan_shape_id.go` and `internal/routememo/key.go` all
  consume) covers every join `chplan.WalkDeep` can observe pre-emission —
  `VectorJoin`, `HistogramVectorJoin`, `HistogramFloatVectorJoin`,
  `MixedVectorJoin`, `InfoJoin`, `StructuralJoin`, `CrossJoin`,
  `NestedSetAnnotate`, a `MetricsCompare` with a non-nil `RootLookup`, and a
  `RangeWindow` with a non-nil `DeltaPrefixAggregateInput` (the delta-prefix
  LEFT JOIN). **Version floor is 26.4**, and `Stability` is marked
  `experimental`. `AutoSelect` is `true`,
  mirroring the group_by/sort stamps it narrows: the setting is
  result-equivalent and threshold-gated (a join whose build stays under
  `spillThreshold(cap)` never spills), so there is no downside to auto-
  enabling a pure availability win on every server that carries it. Every
  spill threshold — `group_by`, `sort`, `join` — is half the statement's own
  memory cap (`spillThreshold`, `internal/engine/spill.go`); with no cap
  configured (`CERBERUS_CH_QUERY_MAX_MEMORY=0`) it is 512 MiB, half the
  1 GiB default cap, so an uncapped deployment spills exactly where a
  default-capped one does rather than never. The statements a head's handler
  dispatches outside the engine — the metadata endpoints of every head and the
  Tempo exemplars statement — carry the same thresholds, sized from the same
  cap and gated on the same resolved features (`Engine.WithSpillThresholds`);
  with no plan to inspect, such a statement carries the `join` threshold
  whenever `join_spill` is in. Known
  cost (verified, from the issue): on 26.4-26.7, configuring join spill loses
  some post-build join optimisations (`tryRerangeRightTableData`,
  `FixedHashMap` conversion, shared runtime filters) — a cost the ratio-
  default path pays too, so it is not specific to the explicit stamp; the fix
  ships in 26.8 (upstream PR #111972), not 26.7.
- **`distinct_spill`** ([#3981](https://github.com/tsouza/cerberus/issues/3981))
  bounds `DISTINCT` memory on ClickHouse 26.9 and newer, the first release
  with an external `DISTINCT`
  ([ClickHouse#116569](https://github.com/ClickHouse/ClickHouse/pull/116569)).
  It stamps `max_bytes_before_external_distinct = spillThreshold(cap)` on
  every data-plane query, on both dispatch routes, and on every statement a
  head's handler dispatches outside the engine, with one exception: a set of
  Tempo tag-discovery statements carries no `DISTINCT` threshold. Those are
  the `name`, `kind` and `status` intrinsic values, the values of a
  `LowCardinality(String)` materialized span or resource attribute column,
  and the span, resource and instrumentation-scope tag names read off a Map
  column's keys, over HTTP and gRPC alike. The handler marks each such
  statement with `engine.StatementShape`. Every other
  statement keeps the threshold: the event and link tag names, the plain-map,
  auto-scope, event, link and numeric-materialized tag values, every other
  intrinsic's values, the JSON-path tag names, every Prom and Loki statement,
  and every data-plane statement.
  ClickHouse compares the threshold with the whole query's tracked memory,
  and only a `DISTINCT` reads it. **Version floor is 26.9**: 26.8 rejects the
  setting name with code 115. `Stability` is `experimental` and `AutoSelect`
  is `false`, so enable it explicitly against a 26.9 or newer server, for
  example `CERBERUS_CH_OPTIMIZATIONS=auto,distinct_spill`. Without it, a
  `DISTINCT` spills only under 26.9's
  `max_bytes_ratio_before_external_distinct` default, which is a fraction of
  the server or user memory limit, not of `max_memory_usage`. What it bounds:
  - A `DISTINCT` whose key set outgrows half the cap spills and completes. The
    query no longer aborts with `MEMORY_LIMIT_EXCEEDED` (code 241).
  - Inside a recursive CTE (the TraceQL structural closures) the anchor's and
    each step's `DISTINCT` spill, but ClickHouse holds each step's output in
    memory. A closure whose distinct rows alone outgrow the cap still aborts
    with code 241, in `RecursiveCTESource`.
  - Once a `DISTINCT` has spilled, float keys that compare equal but differ
    in their bits (`0.` and `-0.`, NaN payloads) collapse to one row. The
    only cerberus `DISTINCT` with a float key is the lag-adjacency sample
    dedup over `(series, timestamp, value)`.
  - A withheld Tempo tag-discovery statement whose unspilled set outgrows the
    cap aborts with code 241.
- **`result_cache`** ([#2781](https://github.com/tsouza/cerberus/issues/2781))
  stamps `use_query_cache=1` on a query the ENGINE proves is safe to cache,
  together with `query_cache_nondeterministic_function_handling=ignore`. The
  two settings ride together because they answer different questions and both
  must hold: cerberus decides which WINDOWS are closed enough that a cached
  answer cannot go stale, while ClickHouse decides which STATEMENTS its cache
  can vouch for, vetoing any that carries a function it classifies as
  non-deterministic — `arrayJoin`, how every non-native range lowering fans
  samples across the step grid, is one of them. That server-side veto defaults
  to `throw`, meaning it FAILS the query rather than leaving it uncached, so
  `ignore` is what turns it back into what a performance optimization must
  always be: a cache miss. Eligibility
  (`internal/engine.eligibleForResultCache`) requires EVERY range-mode
  `chplan.GridCarrier` in the plan to have a concrete (non-zero) window whose
  End sits strictly before `now - CERBERUS_RESULT_CACHE_INGEST_LAG`, so a
  live-edge window (one whose data may still be arriving) is never cached —
  and separately (`planHasNowExpr`) that no literal `now()`/`now64()`
  expression reaches the emitted SQL by any other path (PromQL's `time()`
  lowers to exactly that shape before the range-mode anchor-ref rewrite
  retires it). A plan with no range-mode carrier at all — an instant query, or
  a metadata route (`/api/v1/labels`, `/api/v1/series`, …), which dispatches
  through `chclient.Client.Query`/`QueryStrings` directly and never reaches
  the engine's execute seam this rule lives on — is conservatively NOT
  eligible. `AutoSelect` is `true` and the version floor is the 24.8 registry
  baseline (the setting family shipped in ClickHouse 23.2), but unlike every
  version-only-gated feature above it is ALSO gated on its own boot capability
  probe (`ProbeResultCacheCapability`, `Config.ResultCacheCapability`) rather
  than trusting the version floor alone — a hardened/constrained profile can
  pin or forbid `use_query_cache`, or run with the query cache disabled
  server-side (`query_cache_max_size_in_bytes=0`), on a server that is
  otherwise version-capable. Cache-hit/miss counters (the ClickHouse-reported
  `QueryCacheHits`/`QueryCacheMisses` ProfileEvents, summed across every
  dispatch that carried the setting) are surfaced on `GET /info` under
  `resultCache.{hits,misses}`.
- **`lazy_materialization`** ([#2782](https://github.com/tsouza/cerberus/issues/2782))
  stamps `query_plan_optimize_lazy_materialization=1` +
  `query_plan_max_limit_for_lazy_materialization=<request LIMIT>` on a plan
  carrying exactly one `Limit(OrderBy(...))` shape — the top-N-by-sort
  pattern Tempo's search paths build (`/search/recent`, `boundNewestTraces`,
  structural two-phase's phase-A ranking). ClickHouse defers reading every
  non-sort-key column (`SpanAttributes`, `ResourceAttributes`, `Events`,
  `Links`) until after the `ORDER BY` + `LIMIT` has picked the surviving
  rows. **The knob is sized to the request's own LIMIT**, never a fixed
  ceiling.
  **Version floor is 25.11**
  ([changelog](https://clickhouse.com/docs/whats-new/changelog/2025#2511)).
  `AutoSelect` is `true`. The setting is gated behind the analyzer, so
  cerberus co-stamps `enable_analyzer=1`
  alongside it, mirroring `condition_cache`'s own co-stamp. Loki's log-line path
  benefits too: `internal/logql/lower.go`'s `logLineLimit` places
  `Limit(OrderBy(...))` over the filtered rows — a real SQL `ORDER BY Timestamp {DESC|ASC}
  LIMIT N` carrying the request's own `limit` — for every log-line query,
  every pipeline stage of which runs in the SQL. That is precisely the shape
  `engine.EligibleForLazyMaterialization` matches, so those queries reach the
  stamp on the same head-agnostic path Tempo's do.
- **Window-slide anchor injection** is a second ClickHouse-native lowering of
  the per-series window stage under
  `histogram_quantile(phi, <agg> by(le) (sum_over_time(<bucket>[range])))` in
  range mode, alongside `ts_grid_histogram`'s `rate` ladder. It is **not** a
  `chopt` registry entry and carries no row in the generated table above:
  unlike the rest of this family it needs no version-gated ClickHouse
  function, only plain window functions with a numeric `RANGE` frame that
  every floor cerberus targets already has, so it is
  `chopt.AlwaysAvailable` and wired unconditionally rather than resolved
  against the server version. The mechanism injects one sentinel row per grid
  anchor via `UNION ALL` and folds each series' contributing rows across it
  with `sumForEach(BucketCounts) OVER (RANGE BETWEEN <lookback> PRECEDING AND
  CURRENT ROW)`, so a single windowed aggregate produces the whole grid's
  ladder without materialising a per-anchor row replica the way the
  fan-out's array expression does.
  This path is **not** a blanket replacement for the fan-out: it is eligible
  only for the SUM-fold `sum_over_time` (`rate` keeps its own `rate()`
  extrapolation and reset-repair semantics on `ts_grid_histogram` instead),
  and only once the window's Lookback/Step ratio clears a threshold of 10 —
  below that, the extra `UNION ALL` and window-frame machinery are not worth
  their own correctness surface over the existing fan-out. A query whose
  window shape sits below the ratio-10 threshold, or whose fold is anything
  other than
  `sum_over_time` (`increase`, `delta`, `irate`, `idelta`), continues to lower
  through the existing array-expression fan-out unchanged.
- **`explain_estimate`** carries no version floor (available since ClickHouse
  21.9, well below the minimum supported ClickHouse version) and the registry entry exists
  purely as a rollout / kill switch, not a real capability gate. Unlike every
  other feature in this table it touches no ClickHouse SETTING and rewrites no
  SQL — it runs a SECOND statement (`EXPLAIN ESTIMATE <the same statement
  chsql.Emit already rendered>`) against a ModeAuto-eligible candidate, caches
  the parts/rows/marks result per plan shape, and feeds it to the solver as an
  advisory bias on the fan-out factor `K`. See `docs/solver.md` §"Advisory
  EXPLAIN ESTIMATE: granule-resolution row bounds for K clamping" for the full
  mechanism, the cost bound that
  keeps it off the hot per-rung-admission path, and the calibrated
  thresholds.

- **`ts_grid_delta`**, **`ts_grid_irate`** and **`ts_grid_idelta`** complete the
  `timeSeries*ToGrid` family on the same 25.9 floor and the same
  experimental setting, co-stamped on exactly the queries that emit the
  native node. The three aggregates reproduce reference Prometheus's own
  counter-reset posture: `timeSeriesDeltaToGrid` and
  `timeSeriesInstantDeltaToGrid` apply NO counter-reset correction
  (`delta()` / `idelta()` are gauge functions), while
  `timeSeriesInstantRateToGrid` repairs a decreasing trailing pair exactly as
  `irate()` does; a window with fewer than two samples is NULL and dropped,
  and a sample sitting exactly on the window's trailing edge is excluded, the
  family's left-open membership. Only `irate()` splits a temporality-bearing
  counter window into a CUMULATIVE-native arm and a DELTA fan-out arm (the
  same split `ts_grid_range` makes): `delta()` and `idelta()` are gauge-only,
  so a window carrying a temporality column simply falls back. Beneath all
  three sits `laginframe_adjacency`'s annotation (when on) and then the
  array-fold fan-out, so a shape the native path declines — a sub-second
  step, range or offset; a subquery-internal window; an input that is not a
  plain scan — still lowers. All three share the family's duplicate-timestamp
  NaN divergence described under `ts_grid_range`; for the two instant members
  the survivor is inverted relative to the whole-window members (the finite
  sample survives when the NaN reaches the fold first), and because the
  trailing pair IS the answer, that pair is the whole result rather than one
  term of a summed window.
- **`ts_grid_vector_agg`** is a **narrowing of the native grid family**, not
  an independent path: it changes what happens ABOVE an eligible native grid,
  so with no native grid in the plan cerberus never consults it. The grid's
  per-series `Array(Float64)` result is combined across the group with the
  `-ForEach` combinator of the outer aggregate (`sumForEach` /
  `minForEach` / `maxForEach` / `avgForEach` / `countForEach`), and only the
  combined per-output-series array is `ARRAY JOIN`ed against the timestamp
  axis — the (series x anchors) explode the ordinary Aggregate path pays
  becomes (output series x anchors). Over rate() / increase()'s temporality
  `UNION ALL` the fold applies to the CUMULATIVE arm alone and the two arms
  are recombined by an outer Aggregate: `sum` / `min` / `max` by re-applying
  the same function; `avg` by carrying the native arm's partial (sum, count)
  pair and dividing once; `count` by summing the native arm's pre-counted
  value with a literal 1 per raw DELTA row. It composes with
  `ts_grid_recollapse` (the emitter restores each hoisted key's name before
  evaluating the group key).
- **`laginframe_adjacency`** and **`fixed_accumulator_extrapolated`** are
  the two SQL-shape fallbacks beneath the native family, both
  `AlwaysAvailable` and both reached only for a window the native lowerer
  declined — so on a server at or past 25.9 with the experimental setting
  permitted they fire for exactly the shapes the native path cannot take
  (a temporality-bearing counter, a sub-second step, a non-scan input), and
  below that floor they take every eligible query_range window. The two are
  resolved independently: `laginframe_adjacency` narrows the changes /
  resets / irate / idelta fallback, `fixed_accumulator_extrapolated` the
  rate / increase / delta one, and the latter's counter-reset `sumIf` term
  reuses the former's `lagInFrame` kernel without requiring it to be listed.
  The annotation pass computes each sample's predecessor once per series
  (`lagInFrame(Value)` / `lagInFrame(TimeUnix) OVER (PARTITION BY <series>
  ORDER BY TimeUnix)`), then counts or sums per anchor with `countIf` /
  `sumIf` over the anchor's window — a pair whose predecessor falls outside
  the window is excluded by construction, which is what makes a sharded
  evaluation's seed identical to an unsharded one. The fixed-accumulator
  shape keeps the anchor `arrayJoin` but replaces each anchor's
  `groupArray` window with six scalar accumulators (`countIf`, `minIf` /
  `maxIf` on the timestamp, `argMinIf` / `argMaxIf` on the value, and the
  reset `sumIf`), and the extrapolation runs over those scalars.
- **`sorted_slab_over_time`** replaces the per-(series, anchor) regroup —
  which has no size guard, so its peak memory scales with samples x anchors
  — by one `groupArray` per series (sorted once) that every anchor slices
  with `arrayFilter` and reduces in place. The engine stamps
  `max_block_size=1` on every dispatch carrying this shape
  (`internal/engine`'s `applySortedSlabOverTimeMemoryBound`), unconditionally
  and for the WHOLE statement: without it ClickHouse's block execution keeps
  the per-anchor intermediates for a whole block of series rows at once, an
  O(block width x samples) footprint. A query that pairs a sorted-slab branch
  with an unrelated sibling (a binary operator against a large native rate,
  say) therefore runs the sibling in single-row blocks too — there is no
  ClickHouse setting that scopes `max_block_size` to one subquery.
- **`classic_bucket_merge_summap`** and **`exp_histogram_merge_summap`**
  change the cross-series MERGE stage of a histogram query, not the window
  stage `ts_grid_histogram` picks or the quantile stage
  `quantile_prom_histogram` picks, and compose with either. The classic
  variant cumulates each row over its OWN bucket ladder before the key-wise
  `sumMap`, so a heterogeneous group (rows with different layouts) merges to
  "the sum, over the rows carrying bound u, of that row's cumulative count at
  u" — the fold's own definition — and both ladders then pass through the
  same monotonic repair. The exponential variant needs the group's merged
  scale (`min(Scale)`) BEFORE it can key any row's buckets, and a ClickHouse
  aggregate cannot read a sibling aggregate's result inside the same GROUP
  BY pass, so pass one resolves the scale — a scalar subquery for the
  single-group shape, a `min(Scale) OVER (PARTITION BY <group key>)` window
  for a `by` / `without` or range-mode shape — and pass two keys each row's
  buckets by their downscaled absolute index. The per-shape budget guards
  are calibrated against real ClickHouse and fall back to the fold rather
  than abort.
- **`arg_and_max_fusion`** substitutes one aggregate state for two. Nothing
  downstream reads WHICH row `argMax` picked among ties on `TimeUnix` —
  only the picked Value and `max(TimeUnix)` itself — and `argAndMax` is a
  packaging of the same selection, so the fusion introduces no tie-break
  difference in either component. It touches only the two sites that pair
  the aggregates: a step-aligned join side never pairs them (`TimeUnix` is a
  plain GROUP BY key there) and a derived, range-vector-operand join side has
  no real timestamp column to `argMax` by, so both stay byte-identical.
- **`trace_id_external_table`** is client-side and byte-size-gated, not
  width-gated: the switch exists to keep a wide phase-A closure's TraceId
  list out of the SQL text (chsql's own 256 KiB emitted-statement bound, and
  ClickHouse's `max_query_size`), never to change pruning. The external table
  travels on the native protocol's own external-tables mechanism
  (`internal/chclient`'s `WithExternalTraceIDs`), which is why the boot
  wiring ANDs the feature with `CERBERUS_CH_PROTOCOL=native`; an `http`
  deployment that lists the feature keeps the literal splice.
- **`ts_tag_groups`** and **`ts_throw_duplicate_series_if`** both read the
  26.2 `timeSeriesTagsToGroup` family, which needs no experimental setting,
  but they are separate features: the first changes a GROUP BY key on one
  instant-mode site, the second changes only the error MESSAGE the
  duplicate-labelset guard aborts with, at every site that guard has (the
  instant name-drop collapse, its tag-group variant, the range-vector
  name-drop guard and the subquery-anchor guard). The throw takes a fresh
  `timeSeriesTagsToGroup(Attributes)` as its second argument wherever the
  group key is the raw `Map`, and the existing id column where
  `ts_tag_groups` already groups on it, so it fires whether or not the other
  feature is listed. `ts_tag_groups`'s own grouping keys on the tag SET, not
  the `Map`'s iteration order, which is why that one site can group without
  `mapSort` canonicalisation; every other `Map` comparison in the pipeline
  keeps it.

Settings families that were audited and deliberately NOT registered — with
the measurements that settled each one — are recorded in
[`clickhouse-optimizations.background.md`](clickhouse-optimizations.background.md).

## Runtime version probe

At boot cerberus reads `SELECT toString(serverUUID()), version()` from every
ClickHouse node it can reach — the server's identity and its build — and parses
each build to a comparable `major.minor.patch.build` version
(`26.3.17.56`; a trailing suffix such as `-lts` is dropped, and absent fields
read as zero). The preflight version floor parses the same way.

The reachable nodes are:

- every configured ClickHouse address, each over its own short-lived
  connection; and
- when `CERBERUS_SCHEMA_CLUSTER` is set, every replica of that cluster, read
  through `clusterAllReplicas` on the first address that answers.

Resolution runs against the **lowest** build among them, and among the
servers earlier probes reached that cerberus still remembers
([Replicas behind a load balancer](#replicas-behind-a-load-balancer)), because
a query can land on any of them and a feature the oldest one lacks fails there
(`UNKNOWN_FUNCTION`, `UNKNOWN_SETTING`).

A probe that reaches only some of the nodes resolves against the lowest build
among the servers it reached and the ones remembered, but never above the version already in force: a missed node may
be the one holding the version down. The one exception is a
[floor fallback](#re-probe), which records that no node answered at all and is
lifted by any answer. A probe that reaches no node falls back to the supported
floor. The boot log lists every build the probe read (`fleet_versions`) and
whether it reached every node (`fleet_probe_complete`).

A probe that reaches only some of the nodes keeps every
[defect gate](#known-defective-server-builds) already in force. When nothing
is in force to keep — at boot, or on the first probe after a floor fallback —
it starts every defect gate whose setting the lowest reached build accepts
([Mixed-version fleets](#mixed-version-fleets)), on top of what the reached
builds carry themselves:

| Gate                                                  | Started on when the lowest reached build is |
| ----------------------------------------------------- | ------------------------------------------- |
| The `use_query_condition_cache=0` override            | `25.3` or later                             |
| [ClickHouse#119168](#shape-scoped-defects)'s gate     | `25.3` or later                             |
| The [join runtime-filter](#shape-scoped-defects) gate | `25.3` or later                             |
| The two `optimize_use_projection_filtering` gates     | `25.6` or later                             |

The analyzer decision gets no such start: at boot it follows the reached
builds alone. Boot logs a `WARN`
(`clickhouse fleet probe did not reach every node`) naming the builds it read.
Until a probe reaches every node, the [re-probe](#re-probe) runs every 10
seconds; the first probe that reaches every node decides every gate from the
whole fleet, which lifts each one no node needs.

The PREWHERE order fact (`prewhere_in_where_order` in the boot and re-probe
logs) holds when a probe reached every node and every build is below
`24.10`, which runs a multi-step PREWHERE in the order of the `WHERE`
conjuncts rather than reordering them. While it holds, a LogQL range
aggregation puts a `detected_level` filter ahead of a line filter written
after it in the `SELECT` that reads the logs table, and a filter the
expansion bound leaves above the scan, such as a `detected_level` regex
matcher, ahead of a later filter that moves there and reads a column
nothing ahead of it reads, such as a parsed label's filter. A probe that reads a
build from `24.10` on clears it; a probe that misses a node and reads no
such build leaves it as it was, which at boot is cleared. The fact
concerns the conditions the server moves to PREWHERE itself: an explicit
PREWHERE the emitter writes keeps a conjunct on a wide column, such as a
line filter on `Body`, out of it, so that conjunct runs after the
PREWHERE on every build.

Feature floors are bare `major.minor` values, so every build of a floor's minor
meets it. [Known-defective build](#known-defective-server-builds) ranges are
the one place patch and build decide the answer, because an upstream fix
reaches each maintained release line at its own patch release. The resolved
server version — the lowest build across those servers — is reported at
full precision (`/info`, the boot log).

The probe repeats on the [re-probe](#re-probe) cadence, so a rolling ClickHouse
upgrade that crosses a feature floor is picked up by a running cerberus without
a restart.

### Replicas behind a load balancer

A replica behind a load balancer that neither the configured addresses nor
`CERBERUS_SCHEMA_CLUSTER` name is not enumerated: a probe reads it only when
its connection lands on it, and that probe still reports every node reached.
Cerberus therefore remembers every server a probe has read, by its
`serverUUID()`, and resolves against every server it remembers rather than
only the ones the last probe reached:

- A server a probe reaches takes the build it reports, so a replica that rolls
  forward raises its own entry on the first probe that lands on it.
- A probe that reaches every node it knows of and misses a remembered server
  counts one miss against that server. After 40 such probes in a row per
  remembered server — 80 with two servers remembered, 400 with ten — the
  server is forgotten.
- A probe that could not reach every node counts no miss and clears none.
- A probe that reaches every node and reads the `CERBERUS_SCHEMA_CLUSTER`
  replica list replaces what is remembered with exactly the servers it read.
  The configured addresses are then taken to front that cluster's replicas: a
  server reached through them that the cluster does not list is not kept.
- A probe that reads one `serverUUID()` on two builds — servers cloned from
  one data directory — keeps the older build for it.
- A probe that reaches no server falls back to the supported floor; what is
  remembered is kept for the next probe that answers.

Every [capability canary](#capability-canaries-across-servers) verdict is
remembered the same way, with the server that gave it.

During a rolling rollback behind one load-balanced address, the first probe
that lands on the rolled-back replica lowers the resolution to that replica's
build, and the resolution stays there while the replica serves on it: probes
that land on the other replicas do not raise it. The defect gates, the
condition-cache override, the analyzer decision and the capability canary
verdicts follow the remembered servers the same way. While cerberus remembers
a build no server the last probe reached runs, or a canary verdict in force
that no server the last probe ran a canary on holds, the [re-probe](#re-probe)
runs every 10 seconds. A replica
that leaves the fleet keeps counting for 40 complete probes per remembered
server, under seven minutes per server at that cadence, and one that rolls
forward lifts the version on the first probe that lands on it.

A server whose data directory does not survive a restart (no persistent
volume) comes back under a new `serverUUID()`. Its previous entry keeps its
old build until it is forgotten, so after a rolling upgrade of such servers
the version rises once the old entries expire rather than on the first probe
that reaches each server.

Memory starts empty at boot, and behind a load balancer the fleet is learned
one probe at a time. Naming every address, or the cluster, reads the whole
fleet on every probe. `fleet_versions` in the boot log lists every remembered
build.

### Capability canaries across servers

The capability canaries — the
[experimental ts_grid setting](#capability-probe-experimental-ts_grid-setting),
the `result_cache` settings, the
[query-log union](#capability-probe-query-log-union) table when the selection
lists `query_log_union`, each [native kernel](native-kernels.md) whose feature
the selection lists, and `CERBERUS_CH_QUERY_WORKLOAD` when it is set — run
inside the version probe, on every server it reads through a configured
address, and each verdict is attributed to the server that gave it, or held
without one where the server cannot be named:

- The ts_grid, `result_cache` and workload canaries stamp their settings on
  the identity read itself (`SELECT toString(serverUUID()), version()`), so
  an accepted canary names the server that accepted it.
- Each statement of a native kernel's check reads the identity too, so its
  verdict names the server that gave it over either protocol, unless the
  server refused the statement itself.
- Over the native protocol, one connection per address is held from one
  statement to the next until a statement fails. A refused canary, and the
  query-log union canary, are attributed to the server the identity read before
  it on that connection named. A refusal closes the connection, so the identity
  is read again before the next canary. A canary whose statement fails on a
  broken connection is not retried: its verdict is **unreachable**, and the
  identity is read again before the next canary as after a refusal.
- Over `CERBERUS_CH_PROTOCOL=http`, a refused canary and the query-log union
  canary's verdict are not attributed to a server: each statement is its own
  request, which a balancer may route to a server the identity read did not
  reach. Each distinct verdict a probe reads this way is held as the verdict of
  a server cerberus cannot name, and counts toward the verdict in force until
  40 complete probes per remembered server have not read it again. An
  **unreachable** verdict read this way is not held and does not count toward
  the probe's verdict.
- On either protocol, a **forbidden** verdict from a server error that is
  neither a refusal nor a condition of the moment — or, on the query-log union
  canary, any server error that is not a refusal — is attributed to no server
  and counts toward the verdict in force for the probe that read it only.
  Over the native protocol, an **unreachable** verdict from a server with no
  remembered verdict on that canary counts toward that probe's verdict only.
- On each server, the canaries run in the order of how long ago a probe last
  ran them there: a canary never run on that server first, then the one run
  there longest ago. Over the native protocol, a probe that lands on a
  replica failing its first canary, with a refusal or any other error,
  therefore runs another canary first on that replica the next time one lands
  there. Over HTTP every probe runs every canary.
- A server a probe ran a canary on takes the verdict it gave, except that an
  **unreachable** verdict leaves the verdict remembered for it in place, and
  a server read twice in one probe takes a real verdict over an
  **unreachable** one; a canary the probe did not run on it keeps the verdict
  remembered for it.
- The verdict in force for each canary is the most conservative one across
  the remembered servers and the held unattributed verdicts: **forbidden** if
  any of them refused, else
  **unreachable** if any server's canary failed, else **available**.
- A replica read only through the `CERBERUS_SCHEMA_CLUSTER` replica list runs
  no canary and adds no verdict.
- When neither a remembered server nor a held unattributed verdict gave a
  verdict on a canary, its verdict is **unreachable**.

Behind one load-balanced address whose replicas disagree — a `CREATE WORKLOAD`
defined on one replica only, or a profile that forbids the experimental
setting on one replica only — the first probe whose canary lands on the
refusing replica turns the feature off, and it stays off while that replica serves:
probes that land on the other replicas do not turn it back on. Over the native
protocol, the `forbidden` verdict clears on the first probe that lands on that
replica and gets **available**, or once the replica is forgotten; over HTTP, an
unattributed `forbidden` clears once 40 complete probes per remembered server
have not read it. While no server the last probe ran a canary on holds the
verdict in force on a canary — read by that probe or remembered for it — and
the last probe did not read it unattributed, the [re-probe](#re-probe) runs
every 10 seconds.
A server read only through the cluster replica list, or one whose identity
read failed before any canary, does not count. The boot log reports each
canary's verdict in force (`server_ts_grid_capability`,
`server_result_cache_capability`, `server_query_log_union_capability`,
`server_native_kernel_capabilities`, `server_query_workload_capability`).

## Capability probe (experimental ts_grid setting)

The native `timeSeries*` features — every row whose `experimental setting`
cell in the generated table names it — need the server to run with
`allow_experimental_time_series_aggregate_functions=1`, which cerberus
co-stamps on exactly the queries that emit the native node. A server can be
**new enough** for the version floor yet still **forbid** that setting — a
hardened profile that pins or constrains it, or a readonly user. Auto-selecting
the native node there would only earn a `SETTING_CONSTRAINT_VIOLATION` (or
`READONLY`) rejection at query time, turning a deployment that worked on the
fan-out path into a 5xx.

So auto-selection of the native family is gated on **two** axes, not just the
version floor: alongside `SELECT version()`, cerberus runs a cheap
**capability canary** that stamps the experimental setting on a trivial query
over the always-present `default` database (independent of whether the
configured database exists yet), on every server the version probe reads
([Capability canaries across servers](#capability-canaries-across-servers)).
The verdict is tri-state:

- **available** — the server accepted the setting; the native family resolves
  per its version floor.
- **forbidden** — the server refused the setting, or answered the canary with
  another server error that is not a condition of the moment; a "no",
  *definitive* for a refusal and in force for that probe only for any other
  error. The refusals are `SETTING_CONSTRAINT_VIOLATION` (a constrained
  profile), `READONLY` (a readonly profile), `UNKNOWN_SETTING` (a build
  without the setting), `RESOURCE_ACCESS_DENIED` (a workload the server
  cannot resolve) and `QUERY_CACHE_USED_WITH_NON_THROW_OVERFLOW_MODE` (the
  query cache under an overflow mode other than `throw`). The native family
  is **dropped to the fan-out path**.
- **unreachable** — the canary got no server verdict: a transport failure, or
  a server error reporting a condition of the moment — a timeout, a memory,
  concurrency or quota limit, a cancellation, or the server or cluster
  conditions the [circuit breaker](operations.md#clickhouse-circuit-breaker)
  counts; an *inconclusive* result. On a server with no remembered verdict,
  native stays off for that probe, matching the version probe's connectivity
  fallback; a server with a remembered verdict keeps it
  (see [Capability canaries across
  servers](#capability-canaries-across-servers)).

A verdict is therefore either **definitive** (`available` permits, `forbidden`
refuses) or **inconclusive** (`unreachable`, or `unknown` when the probe never
ran). How a non-`available` verdict is handled depends on both the verdict class
and how the feature was selected:

- under **`auto`** — the native features are **silently dropped** for *any*
  non-`available` verdict and a boot `WARN` is logged (`ch_opt "ts_grid_range"
  disabled: server forbids allow_experimental_time_series_aggregate_functions;
  falling back to fan-out`, or `... probe was inconclusive (unreachable);
  falling back to fan-out`). The deployment serves the fan-out path
  successfully.
- under an **explicit list** (or the legacy alias force-enable) — the handling
  splits on the verdict class:
  - **forbidden** is **FATAL under `enforcing`** (the operator required a
    feature the reachable server definitively will not run) and a `WARN` + skip
    under `permissive` — identical to listing a feature the server is too old
    for.
  - **inconclusive** (`unreachable` / `unknown`) is **never fatal** — under
    `enforcing` *and* `permissive` it degrades to the fan-out path with a
    `WARN`, mirroring the version probe's connectivity fallback. A probe that
    could not reach a verdict must not crash a deployment that may well be
    capable; the operator's "I require this" contract only fails loudly against
    a *definitive* refusal. (The version floor itself stays definitive: an
    explicitly-listed feature on a too-old server is still FATAL under
    `enforcing`.)

The canary rides with the version probe on every [re-probe](#re-probe), so a
profile change that later permits the setting is picked up without a restart.

**Escape hatch.** To run a forbidden server without any boot warnings, pin an
explicit `CERBERUS_CH_OPTIMIZATIONS` list that omits the `ts_grid_*` ids (e.g.
`aggregation_in_order,condition_cache`), or set `CERBERUS_CH_OPTIMIZATIONS=off`.
Conversely, permitting the setting in the ClickHouse profile (or using a
non-readonly user) lets `auto` pick the native family back up on the next
re-probe.

## Capability probe (query-log union)

`query_log_union` points the query-actuals reconciler at
`system.all_query_log` instead of the local `system.query_log` (see
[`solver.md`](solver.md#query-log-source)). It is gated on a probe, never on
the version, and only when the selection lists it: cerberus runs the
reconciler's own record-selection query against `system.all_query_log` for an
empty page, on every server the version probe reads
([Capability canaries across servers](#capability-canaries-across-servers)),
at boot and on every [re-probe](#re-probe).

- **available** — the table exists, every union member has the selected
  columns, and cerberus's user may `SELECT` it: the feature resolves in.
- **forbidden** — the server refused the read: the table is absent
  (`UNKNOWN_TABLE`: ClickHouse older than 26.8, or no
  `<create_union_system_log_tables>` section), the `SELECT` is not granted
  (`ACCESS_DENIED`), a member lacks a selected column (`UNKNOWN_IDENTIFIER`,
  `NO_SUCH_COLUMN_IN_TABLE`), or the server refused a setting the read carries
  (the settings canaries' refusals). Any other server error, a timeout or a
  memory limit included, is **forbidden** for the probe that read it only.
- **unreachable** — no server answer: a transport failure, an open circuit
  breaker, or the client's own cancellation or deadline.

Unlike on the settings canaries, a non-`available` verdict is
**never fatal**, in `enforcing` as in `permissive`: the feature resolves out
with a boot `WARN` (`ch_opt "query_log_union" disabled: ... falling back to
the local system.query_log`) and the reconciler reads the local log. Only
`SELECT` on `system.all_query_log` is required; the union table reaches the
other replicas with the cluster's own configured credentials.

## Capability probe (native kernels)

A feature whose name starts with `xcerb_` calls a native kernel, a WebAssembly
UDF the operator installs. It is gated on a probe of that kernel: every server
must register this build's function, and the function must answer known inputs
bit for bit. A kernel that is not **available**, or a server build that cannot
run it, is **never fatal**, in `enforcing` as in `permissive`: the feature
resolves out with a `WARN` and the generated SQL answers.
[`native-kernels.md`](native-kernels.md) describes the kernels, how to install
them and what the probe checks.

## Re-probe

The resolved set describes a server, and the server changes: a rolling
ClickHouse upgrade crosses a feature floor, a profile is relaxed, or a pod that
booted while ClickHouse was down pinned itself to the supported floor. So the
resolution is re-run every **5 minutes** for the life of the process, and a
changed answer is swapped into the query path in place.

Each pass repeats exactly the boot resolution — probe each node's identity
and `version()`, run the capability canaries, resolve the *same* configured selection against both — so a
running process can never reach a posture boot could not have produced. The
selection itself is fixed for the life of the process, which is what makes the
loop safe to run unattended: a re-resolve cannot introduce an unknown feature id
or an unsupported explicit id, because those are config faults and config does
not change under a running process. Consequently a re-probe never exits the
process; a failed probe or resolve is logged and the set already in force is
kept.

Only a genuine transition is acted on. A pass whose resolved set, server
version and workload verdict all match the current ones swaps nothing and logs
nothing; it only records on the resolution in force whether it fell back to the
floor, reached every node, and rests on a remembered build or canary verdict
it did not reach, which `/readyz` and the re-probe cadence read. The steady state is silent, and
the log carries one line per real capability change:

```text
level=INFO msg="clickhouse optimizations re-resolved" server_version=25.9
  previous_server_version=24.8 enabled=aggregation_in_order,condition_cache,ts_grid_range
  previous_enabled=aggregation_in_order query_workload=<mode> previous_query_workload=<mode>
```

(`query_workload` / `previous_query_workload` carry the `CERBERUS_CH_QUERY_WORKLOAD`
verdict the same pass re-probes.)

What a transition swaps:

| Consumer                      | Effect of a re-resolved set                                                                                                                                                                                                                             |
| ----------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| PromQL range lowering         | The native `timeSeries*ToGrid` strategy table is replaced, so subsequent `query_range` requests lower to the native shape (or back to fan-out).                                                                                                         |
| Engine per-query settings     | The whole `SettingsRules` value is swapped in one pointer store, so subsequent queries stamp the settings the current server supports and the [shape-scoped defect](#shape-scoped-defects) gates the current fleet needs.                               |
| `/info`                       | `clickhouse.serverVersion`, `optimizations.resolvedAgainstVersion`, and `optimizations.enabled` report the set in force, not the one booted with.                                                                                                       |
| Query-actuals reconciler      | Reads `query_log_union` from the set in force on every poll, so it moves between `system.all_query_log` and the local `system.query_log`.                                                                                                               |
| Data-plane client             | Not part of the transition swap: every pass, whether or not its resolution changed or succeeded, re-probes the fleet and engages or lifts the `use_query_condition_cache=0` override ([Known-defective server builds](#known-defective-server-builds)). |

`columnar_result_decode` is deliberately **not** in that list: it is
`AlwaysAvailable` and opt-in only, so no server upgrade can change its verdict
and the decode stays wired at boot.

The swap is per-consumer and lock-free — each consumer publishes its derived
value through one atomic pointer, so an in-flight request always reads a whole
strategy table or rule set, never a half-replaced one. A request that straddles
a swap may lower with one posture and execute with the other; both are valid
postures for the same server, because a dropped capability only ever disables a
native path and a gained one only ever enables it.

### A node older than the set in force

The set in force is resolved against the oldest node the last probe reached.
A node older than that build — a replica rolled back, or an older replica
joining — rejects every query carrying a setting or function its build does
not know: `UNKNOWN_SETTING` (code 115) or `UNKNOWN_FUNCTION` (code 46). Every
such rejection requests an early re-probe, which runs 10 seconds after the
previous probe at the earliest (immediately, when that has already passed)
instead of waiting for the 5-minute cadence; a burst of rejections requests one
probe. Once that probe reaches the node, the set is re-resolved against it and
later queries carry only what it knows. A node behind a load balancer that
neither the configured addresses nor `CERBERUS_SCHEMA_CLUSTER` name keeps
rejecting, and keeps requesting a probe at most every 10 seconds, until a probe
lands on it; from then on cerberus remembers it, and the set stays resolved
against its build
([Replicas behind a load balancer](#replicas-behind-a-load-balancer)).

A node newer than the set in force accounts for can reject a query too: a
node on 26.9 refuses the `enable_analyzer=0` cerberus stamps on
native-histogram plans while no reached node runs 26.9 or later, with
`SETTING_CONSTRAINT_VIOLATION` (code 452) and the message `Setting
'enable_analyzer' cannot be disabled: the analyzer is mandatory`. That
rejection requests the same early re-probe, which withholds the stamp once it
reaches the node. The query is answered with HTTP 502 and is not retried, and
the rejection is not counted on `cerberus_ch_unknown_name_rejections_total`;
its early-probe log line carries `analyzer_mandatory=true`.

What the rejected query itself returns depends on the name:

| Name rejected                                  | The rejected query                                                                                                                                  |
| ---------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------- |
| A droppable setting (below)                    | Sent again without the droppable settings the node cannot know, and answered with the same rows.                                                    |
| A [defect-gate setting](#mixed-version-fleets) | HTTP 502 naming the setting, the defects it avoids and the release to upgrade the node to. `use_query_condition_cache=1` is droppable, `=0` is not. |
| Any other setting, or a function               | HTTP 502 naming the setting or function, and the node's build when the protocol reports one (HTTP does, the native protocol does not).              |

A query rejected over a function — `argAndMax` (`arg_and_max_fusion`),
`timeSeriesThrowDuplicateSeriesIf` (`ts_throw_duplicate_series_if`), the
`timeSeries*ToGrid` family (the `ts_grid_*` features) — fails until the early
re-probe re-resolves the set and later queries lower without it.

The droppable settings are the version-gated stamps that select an execution
strategy or a memory bound, never the rows:

| Setting                                         | Feature                             | First release that knows it | Droppable at |
| ----------------------------------------------- | ----------------------------------- | --------------------------- | ------------ |
| `enable_adaptive_aggregator`                    | `histogram_adaptive_aggregator_off` | `26.8`                      | any value    |
| `adaptive_aggregator_freeze_threshold_bytes`    | `histogram_adaptive_aggregator_off` | `26.8`                      | any value    |
| `max_bytes_before_external_join`                | `join_spill`                        | `26.4`                      | any value    |
| `max_bytes_before_external_distinct`            | `distinct_spill`                    | `26.9`                      | any value    |
| `min_table_rows_to_use_projection_index`        | `trace_id_bitmap_filter`            | `25.11`                     | any value    |
| `query_plan_optimize_lazy_materialization`      | `lazy_materialization`              | `25.4`                      | any value    |
| `query_plan_max_limit_for_lazy_materialization` | `lazy_materialization`              | `25.4`                      | any value    |
| `use_query_condition_cache`                     | `condition_cache`                   | `25.3`                      | `1`          |
| `query_plan_merge_filters`                      | `merge_plan_filters`                | `24.7`                      | any value    |
| `optimize_and_compare_chain`                    | `vector_join_analyzer_rewrites_off` | `25.2`                      | any value    |
| `optimize_extract_common_expressions`           | `vector_join_analyzer_rewrites_off` | `24.12`                     | any value    |

A node rejecting a droppable setting is older than that setting's first
release, so the retry drops every droppable setting the query carries whose
first release is the same or later, and keeps the earlier ones. A node that
also lacks one of those rejects the retry for it, and the query is sent again
without the settings from that release on; each attempt carries fewer, so the
query ends up carrying exactly the droppable settings the node knows. A
rejection of a setting the attempt no longer carries is final. Without a spill
threshold or the adaptive-aggregator switch the query can fail with
`MEMORY_LIMIT_EXCEEDED` where the setting would have spilled or bounded it; it
never returns different rows. A query the columnar matrix decode retried, and
then hands to the row path, is sent there with the settings the node took.

A node that knows a droppable setting can still refuse the value sent, through
a constraint of the user's settings profile: `SETTING_CONSTRAINT_VIOLATION`
(code 452) with `Setting <name> should not be changed` (a `CONST` or
`READONLY` constraint) or `Setting <name> shouldn't be less than` / `greater
than` (a `MIN` or `MAX`). The query is sent again without that setting alone
and answered with the same rows. The node's build is not at fault, so the
refusal requests no re-probe; it counts as `constrained`. A profile's refusal of
any other setting is returned as it is.

Each rejection counts on `cerberus_ch_unknown_name_rejections_total`, a
rejected retry included
([observability](observability.md#clickhouse-unknown-name-rejections)), and
each early probe a rejection moves forward is logged once:

```text
level=WARN msg="clickhouse node rejected a setting cerberus sent; re-probing the fleet early"
  name=enable_adaptive_aggregator node_version="" retried_without_droppable_settings=true analyzer_mandatory=false
  reprobe_in=0s
```

## Known-defective server builds

Some ClickHouse builds meet a feature's version floor yet return wrong results,
or crash, through a server-side mechanism the feature relies on. The registry records
these as `UnsafeBuilds` ranges — half-open `[from, until)` spans of full build
versions, one per affected release line, each naming the upstream fix. A
feature is withheld from the resolved set on a build inside any of its ranges:
`auto` skips it with a `WARN`, and an explicit request is FATAL under
`enforcing` and a `WARN` + skip under `permissive`.

The native kernels' features record the builds from their floor on that abort
the server when a WebAssembly UDF answers an empty block, `26.6` – `26.6.4` and
`26.7` – `26.7.4`
([ClickHouse#112182](https://github.com/ClickHouse/ClickHouse/pull/112182)),
where an explicit request is a `WARN` + skip under either mode.

`condition_cache` records wrong results. Two upstream
defects let one query write a "no granule matches" verdict under a predicate's
cache key when something other than that predicate emptied the granule, and
every later query with the same predicate — from any user — then silently
skips those granules:

| Defect                                                                    | Trigger                                                                                                                                             | Affected builds                                                                                                     |
| ------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------- |
| [ClickHouse#105686](https://github.com/ClickHouse/ClickHouse/pull/105686) | A skip index drops whole marks before `PREWHERE` (TraceQL `PREWHERE (Duration > ?) WHERE (ResourceAttributes[?] = ?)` over the bloom index).        | `26.1` – `26.3.13.31`, `26.4` – `26.4.4.38`, `26.5` – `26.5.2.39`, `26.6` – `26.6.1.1193`                           |
| [ClickHouse#107145](https://github.com/ClickHouse/ClickHouse/pull/107145) | A row policy (or on-the-fly mutation) hides whole granules from a restricted user reading with the same `PREWHERE` predicate cerberus emits.        | `25.3` – `26.3.17.56`, `26.4` – `26.4.5.143`, `26.5` – `26.5.6.64`, `26.6` – `26.6.1.1193`                          |

Each upper bound is exclusive: it is the first published release of the line
verified clean. The `26.6` rows cover only pre-release builds.

ClickHouse enables the query condition cache by default, so withholding the
feature is not enough: while any node cerberus can reach runs a build inside
either table row, the data-plane client stamps `use_query_condition_cache=0` on
every query it dispatches, applied after every per-query setting, under every
selection including `off`. The nodes are every configured ClickHouse address
and, when `CERBERUS_SCHEMA_CLUSTER` is set, every replica of that cluster
(`clusterAllReplicas`). The override is refreshed on every
[re-probe](#re-probe) pass, independently of whether that pass's resolution
succeeded or changed anything. It lifts only once every node answers from a
fixed build; a pass that could not reach every node and saw no affected build
leaves it as it was, or — at boot and after a floor fallback — engages it
([Runtime version probe](#runtime-version-probe)). A change is logged (`query
condition cache override changed`).

A node that predates `use_query_condition_cache` (below `25.3`) rejects every
query the override stamps
([Mixed-version fleets](#mixed-version-fleets)).

A server reporting a non-upstream version string — a vendor suffix
(`.altinitystable`), an extra version field, or a suffix glued to a field — is
parsed with `Vendor` set and judged by its `major.minor` line alone: it is
inside a range whenever its line overlaps the range's lines, and it carries a
cancellation gap until its line is past the fix's line. Cerberus logs a
`WARN` at boot for such a server.

Under `enforcing`, an explicit `condition_cache` is FATAL at boot on an
affected build. A running process never exits on a re-probe: if the server
later moves into an affected build, the refused re-resolution keeps the set in
force and logs a `WARN`, while the override above engages on the same pass.

The index-selection defect fixed by
[ClickHouse#108548](https://github.com/ClickHouse/ClickHouse/pull/108548)
needs a skip index whose verdict can disagree with the row predicate (a text
index with a preprocessor); cerberus provisions no such index, so it carries no
range.

### Shape-scoped defects

Some defects return wrong results only for one recognisable query shape. Those
withhold no feature and refuse no selection: while any node cerberus can reach
runs a build inside a defect's range, the engine stamps the setting that
switches the defective mechanism off on the queries of that shape alone, under
every selection including `off`, and every other query keeps the mechanism.
The shape is read off the lowered plan, not the SQL text. A node too old to
accept that setting rejects the shape's queries
([Mixed-version fleets](#mixed-version-fleets)).

| Defect                                                                    | Query shape                                                                                                                                                                                                               | Stamped on that shape                                                                                           | Affected builds        |
| ------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------- | ---------------------- |
| [ClickHouse#119168](https://github.com/ClickHouse/ClickHouse/pull/119168) | A `WHERE` / `PREWHERE` that parses a String to a float (`toFloat64OrZero`, `toFloat64OrNull`): LogQL numeric and bytes label filters, TraceQL numeric attribute comparisons, PromQL's `le` read over float bucket series. | `use_query_condition_cache=0`                                                                                   | `25.3` – `26.9`        |
| [ClickHouse#120286](https://github.com/ClickHouse/ClickHouse/pull/120286) | A `TraceId`-keyed read whose filter negates a conjunction that reads any column other than `TraceId` (TraceQL `!(… && …)`).                                                                                               | `optimize_use_projection_filtering=0`                                                                           | `25.11` – `26.10`      |
| Join runtime filter                                                       | An `INNER JOIN` with a side that reads through `merge()`: a PromQL vector-vector binary operation over float samples, and `info()` dropping unmatched series.                                                             | `use_query_condition_cache=0`                                                                                   | `26.1` – `26.7`        |
| 25.11 projection-index read                                               | Every `TraceId`-keyed read (a trace-by-id lookup, a `trace:id` predicate, a structural join, the search root lookup).                                                                                                     | `optimize_use_projection_filtering=0`                                                                           | `25.11` – `25.12.11.4` |
| Set subquery over `merge()`                                               | A read filtered by an `IN` or `NOT IN` subquery that reads through `merge()`: PromQL `and` and `unless` over float samples.                                                                                               | `use_query_condition_cache=0`; also `use_index_for_in_with_subqueries=0` where the `unless` set is the only one | `26.5` – `26.12`       |

Each upper bound is exclusive. The join runtime filter, built from one side of
an `INNER JOIN`, empties granules of the other side's `merge()` read, and the
condition cache records that verdict under the read's own predicate, so a later
read of `merge()` with the same predicate, a join or not, skips those granules.
It needs join runtime filters on, the server default from 26.2.
A `TraceId`-keyed read is one with an equality
or membership test on the bare `TraceId` column, or a TraceQL structural join.
The projection stamp is independent of `trace_id_bitmap_filter`: a table that
carries `proj_trace_id` and clears the server's
`min_table_rows_to_use_projection_index` default is filtered through it either
way.

The defects in force are logged with the resolution (`shape_defects` on the
boot line and on a re-probe transition) and decided across the fleet the same
way as the analyzer posture: one reachable node on an affected build puts a
defect in force; it lifts only once a complete pass finds no node inside its
range. A pass that could not reach every node starts it at boot and after a
floor fallback ([Runtime version probe](#runtime-version-probe)). Each
in-force defect also appears in a dispatched query's recorded optimization
posture as `shape_defect.<id>`.

### Mixed-version fleets

A gate's setting is stamped whatever the other nodes run. A server that does
not know a setting rejects the whole query with `UNKNOWN_SETTING` (code 115);
it does not ignore it. Each gate's setting has a first accepting release:

| Setting                             | First accepting release | Stamped against                                                                                                                  |
| ----------------------------------- | ----------------------- | -------------------------------------------------------------------------------------------------------------------------------- |
| `use_query_condition_cache`         | `25.3`                  | ClickHouse#105686, ClickHouse#107145 (the override), ClickHouse#119168, the join runtime filter, the set subquery over `merge()` |
| `optimize_use_projection_filtering` | `25.6`                  | ClickHouse#120286, the 25.11 projection-index read                                                                               |

Every affected range starts at or above its gate's first accepting release, so
a node too old for the setting also predates the defect. On a fleet mixing
such a node with an affected one:

| Node                                      | Query of a gated shape                                                                                |
| ----------------------------------------- | ----------------------------------------------------------------------------------------------------- |
| Affected, at or above the first release   | Answered correctly, with the setting.                                                                 |
| Unaffected, at or above the first release | Answered, with the setting.                                                                           |
| Below the first release                   | Rejected: HTTP 502, naming the setting, the defects it avoids and the release to upgrade the node to. |

Queries of every other shape answer on every node, except under the
condition-cache override, which stamps its setting on every query. No node
answers a gated query with wrong rows. The error lasts until the old node is
upgraded past the setting's first accepting release, or until no reached node
carries the defect.

### Cancellation of CPU-bound expressions

ClickHouse checks a query's cancellation and `max_execution_time` between
pipeline blocks. Before the builds below, a single call of these functions
cerberus emits did not also check inside its own loop, so a query that timed
out or was cancelled while inside the call kept a server thread busy until the
call finished:

| Functions                                                          | Emitted by                                                                        | First fixed build |
| ------------------------------------------------------------------ | --------------------------------------------------------------------------------- | ----------------- |
| `arrayFold`                                                        | range-window folds (`double_exponential_smoothing`), LogQL pattern line filters   | `26.7.1.446`      |
| `replaceAll`, `replaceOne`, `replaceRegexpAll`, `replaceRegexpOne` | PromQL label-name normalization, LogQL `json` key sanitising and unit conversions | `26.8.1.581`      |

Bounded server-side cancellation of cerberus-emitted expressions is supported
on builds carrying every fix in that table. On an older build cerberus still
answers a timed-out or cancelled request, but the server may keep evaluating
the in-flight call; cerberus logs one `WARN` per remaining gap at boot and
whenever a re-probe finds a different server version.

A dispatch that reached the server and ended short of the server's end of
stream — the request deadline passing, ClickHouse's own `max_execution_time`
or another server error aborting the statement, the client disconnecting, a
routed sibling being cancelled, a transport error — issues
`KILL QUERY ... SYNC` for its own `query_id` before its connection and
admission are released. The wait is bounded at 5 seconds: it
ends early once ClickHouse confirms the statement stopped, and runs its full
length when the server cannot interrupt the in-flight call or when the kill
itself waits for a pooled connection. A dispatch cancelled while still waiting
for a pooled connection or a dial issues no kill.

## Legacy alias: `CERBERUS_EXPERIMENTAL_TS_GRID_RANGE`

The legacy boolean `CERBERUS_EXPERIMENTAL_TS_GRID_RANGE` keeps working and
is **re-routed through the resolver** rather than read directly by its
downstream consumers. It maps onto the `ts_grid_range` registry feature:

The legacy alias only takes effect under the **default `auto`** selection;
any explicit `CERBERUS_CH_OPTIMIZATIONS` choice (a feature list **or** the
`off` kill-switch) overrides it.

- **explicitly `true`** (under `auto`) — force-enable `ts_grid_range` (as if
  it were listed), still subject to version gating and mode. On a `>= 25.9`
  server `auto` already enables it, so this is redundant there.
- **explicitly `false`** (under `auto`) — force-disable `ts_grid_range`, even
  though `auto` selects it on a capable server. This is the operator's
  escape hatch back to the fan-out rate path.
- **unset** — no effect. The framework resolves normally; under `auto`,
  `ts_grid_range` is enabled on a `>= 25.9` server (auto-selected by version,
  not by this flag).
- **legacy set AND any explicit `CERBERUS_CH_OPTIMIZATIONS` choice** (a feature
  list **or** `off`) — the new `CERBERUS_CH_OPTIMIZATIONS` **wins**. The legacy
  flag is ignored with a `WARN` (or FATAL under `enforcing`). In particular
  `off` is **absolute**: a stale legacy env var can never resurrect
  `ts_grid_range` under `off`.

When the legacy flag is set, cerberus emits a **one-time startup deprecation
warning** pointing to `CERBERUS_CH_OPTIMIZATIONS`.

The `Config.ExperimentalTSGridRange` bool field is **populated from the
resolved `EnabledSet`** — `ts_grid_range in set` — for its consumers (the
PromQL lowering, the engine native gate, the preflight version floor), so the
set is the single source of truth and the consumers read a derived value, not
the raw env.

> **Deprecated:** `CERBERUS_EXPERIMENTAL_TS_GRID_RANGE` is soft-deprecated.
> Use `CERBERUS_CH_OPTIMIZATIONS` (list `ts_grid_range` to enable the native
> rate path). The legacy flag remains honoured for backward compatibility.

## The `system.query_log` performance-corpus reconciler

A background reconciler closes the loop between a plan shape cerberus
emitted and the cost ClickHouse actually paid for it, building a durable
corpus an operator can mine to decide which optimizations to enable.

It is **disabled by default** and gated behind its own `CERBERUS_*` flag. It
requires `system.query_log` access and is **production-only**: chDB (the
parity test substrate) has no `system.query_log`, so the reconciler is
guarded off there.

### What it does

- Keeps a **bounded** in-memory ring/map of recently-dispatched cerberus
  `query_id`s, each mapped to `{shape-id, enabled-opts, query language}`.
  The `query_id` is the per-dispatch `<trace id>-<span id>-<counter>` stamp
  (unique per CH dispatch, with the trace id as its prefix) and the shape-id is
  the literal-free `cerb:<root>[;<modifier>...]` log_comment shape from the
  instrumentation foundation.
- **Periodically** (configurable interval) issues a single rate-limited
  `SELECT` against `system.query_log` for the recent ids:
  `WHERE query_id IN (recent ids) AND type = 'QueryFinish'`, reading
  `read_rows`, `read_bytes`, `query_duration_ms`, `memory_usage`,
  `ProfileEvents` (notably `QueryConditionCacheHits` and
  `RowsReadByPrewhereReaders`), and `normalized_query_hash`. The scan is
  bounded to a recent event-time window **and** carries conservative
  ClickHouse resource caps (`max_execution_time`, `max_threads=1`, a low
  `priority`, `max_rows_to_read` / `max_bytes_to_read` with `break` overflow)
  plus a client-side context deadline, so it can never starve the data plane
  or pin the reconciler goroutine even on a huge `system.query_log`.
- **Joins** each row back to its shape-id and writes the
  `(shape-id, enabled-opts, timings)` tuple to a durable sink selected by
  `CERBERUS_CH_OPT_CORPUS_SINK_MODE`: `jsonl` (a file at
  `CERBERUS_CH_OPT_CORPUS_SINK_PATH`) or `chtable` (the
  `cerberus_router_corpus` MergeTree the router-rules miner reads).

### Guarantees

- Memory is bounded: a fixed-size circular ring evicts the oldest id in
  O(1) (no per-query reindex).
- **Data-plane isolation**: the dispatch seam does a single non-blocking
  channel send and returns — it never takes the ring lock, never serializes
  the prom/loki/tempo head engines against each other, and never pays any
  per-query ring cost. The `Run` goroutine drains that channel into the ring.
  Under a momentary burst the seam drops the sample (the corpus is a
  best-effort sample, not a system of record) rather than block a query.
- The query is rate-limited to one batch per interval and resource-capped
  (see above) so it cannot compete with data-plane queries unbounded.
- Errors are **logged, never fatal** — a query_log read failure degrades the
  corpus, it never takes the binary down.
- Clean shutdown on context cancel.

### Config flags

| Env var                              | Type       | Default   | Meaning                                                                                                  |
| ------------------------------------ | ---------- | --------- | -------------------------------------------------------------------------------------------------------- |
| `CERBERUS_CH_OPT_CORPUS_ENABLED`     | bool       | `false`   | Enable the reconciler (needs `system.query_log` access).                                                 |
| `CERBERUS_CH_OPT_CORPUS_INTERVAL`    | duration   | `60s`     | How often to reconcile recent query_ids against query_log.                                               |
| `CERBERUS_CH_OPT_CORPUS_SINK_PATH`   | string     | (unset)   | JSONL sink path. Empty disables the file sink.                                                           |
| `CERBERUS_CH_OPT_CORPUS_SINK_MODE`   | string     | `jsonl`   | `jsonl` writes the sink-path file; `chtable` writes the `cerberus_router_corpus` MergeTree instead.      |
| `CERBERUS_CH_OPT_CORPUS_RING`        | int        | `4096`    | Ring capacity for tracked queries (a routed query holds one query_id per shard in one slot).             |

### Mining the corpus

The JSONL corpus (and the `log_comment` shape ids directly in
`system.query_log`) let an operator rank plan shapes by cost. Top shapes by
p99 duration:

```sql
SELECT
  normalized_query_hash,
  any(log_comment)                          AS shape,
  count()                                   AS runs,
  quantile(0.99)(query_duration_ms)         AS p99_ms,
  max(memory_usage)                         AS peak_mem
FROM system.query_log
WHERE type = 'QueryFinish'
  AND log_comment LIKE 'cerb:%'
  AND event_time > now() - INTERVAL 1 DAY
GROUP BY normalized_query_hash
ORDER BY p99_ms DESC
LIMIT 20;
```

Top shapes by peak memory:

```sql
SELECT
  normalized_query_hash,
  any(log_comment)         AS shape,
  count()                  AS runs,
  max(memory_usage)        AS peak_mem,
  avg(read_rows)           AS avg_rows
FROM system.query_log
WHERE type = 'QueryFinish'
  AND log_comment LIKE 'cerb:%'
  AND event_time > now() - INTERVAL 1 DAY
GROUP BY normalized_query_hash
ORDER BY peak_mem DESC
LIMIT 20;
```

Condition-cache effectiveness (once `condition_cache` is enabled):

```sql
SELECT
  any(log_comment)                                           AS shape,
  sum(ProfileEvents['QueryConditionCacheHits'])              AS cache_hits,
  count()                                                    AS runs
FROM system.query_log
WHERE type = 'QueryFinish'
  AND log_comment LIKE 'cerb:%'
  AND event_time > now() - INTERVAL 1 DAY
GROUP BY normalized_query_hash
ORDER BY cache_hits DESC
LIMIT 20;
```

## Native regular-expression compilation

ClickHouse 26.7 and later compile a subset of regular expressions to native
code in `match`, `extract`, `extractAll`, `replaceRegexpOne` and
`replaceRegexpAll`. Two server settings control it:

| Setting                                   | Server default | Meaning                                                                  |
| ----------------------------------------- | -------------- | ------------------------------------------------------------------------ |
| `compile_regular_expressions`             | `1`            | Compile a constant pattern that falls inside the subset.                 |
| `min_count_to_compile_regular_expression` | `3`            | Evaluations of one pattern before it is compiled, counted per process.   |

Cerberus stamps neither setting and registers no `chopt` feature for it: the
server default is the configuration. A pattern outside the subset, and every
pattern on a server older than 26.7, is evaluated by RE2. Answers are the
same either way, so an operator who switches compilation off in the cerberus
user's ClickHouse profile changes cost, never results.

The subset covers `^` / `$` anchors, literals, character classes (`[...]`,
`[^...]`, `\d`, `\w`, `\s`), `.`, the quantifiers `*` `+` `?` `{n,m}`,
capturing and non-capturing groups, and leading `(?i)` / `(?s)` flags. It
excludes alternation, named groups, scoped flag groups such as `(?s:...)`,
and — for a class that can match a non-ASCII byte — any count but `*` or `+`.
`extractAllGroupsHorizontal` is never compiled.

How the emitted shapes fare on 26.7 and 26.8:

| Emitted shape                             | Bound pattern                                   | Compiled when the user pattern is                                          |
| ----------------------------------------- | ----------------------------------------------- | -------------------------------------------------------------------------- |
| PromQL `=~` / `!~`, LogQL stream `=~`     | `^(?:<re>)$`                                    | in the subset, with no `^` / `$` / flags of its own (`api.*`, `\w+-\d+`)   |
| `label_replace`                           | `(?s)^(?:<re>)$`, or `^(?s:<re>)$` (see below)  | in the subset, with no named group (`host-(.*)`, `(\w+)(-(\d+))?`)         |
| LogQL line filter                         | `<re>`, each `.` spelled `[^\n]` (see below)    | in the subset, not empty and not a pure literal (`timeout after \d+ms`)    |
| LogQL `regexp` parser                     | `<re>` in `extractAllGroupsHorizontal`          | never                                                                      |
| LogQL `unwrap duration()` / `bytes()`     | fixed patterns in `internal/logql`              | always: each conversion binds compilable fixed patterns                    |

Within the subset, a greedy run followed by a literal the run can also
consume — `(.*)-[0-9]+` — is still left to RE2.

The emitter spells the patterns it binds so that they stay inside the subset
and cheap without changing meaning (`internal/chsql/regex_pattern.go`):

- **Label matchers over a literal set** bind no pattern at all. A PromQL,
  LogQL or TraceQL `=~` / `!~` whose anchored pattern matches exactly a
  finite set of strings (`api|web`, `a\.b|c`, `api|`) renders as
  `<subject> IN (…)` / `NOT IN (…)`, or `=` / `!=` for one string
  (`internal/chsql/regex_literal_set.go`). The set may hold the empty string,
  which an absent label reads as. A pattern with a case-insensitive flag, a
  `.`, a word boundary, U+FFFD, an anchor of its own or an unbounded
  repetition keeps `match()`, as does one whose set exceeds
  `maxRegexLiteralSet` strings.
- **`label_replace`** anchors a regex that parses on its own as
  `(?s)^(?:<re>)$`, the same program as Prometheus's `^(?s:<re>)$`. A regex
  whose `)` closes the anchor group early keeps the reference spelling.
- **LogQL line filters** spell a `.` read without the `s` flag as `[^\n]`:
  Loki's line filter does not let `.` match a newline and ClickHouse's
  `match()` does. The rewrite is used only when it parses to the program the
  pattern has under Go's defaults; otherwise the pattern is prefixed with
  `(?-s)`. A pattern with no such `.` is bound unchanged.
- **LogQL line filters with a literal prefix** — every match of `<re>`
  starting with the same literal, as `timeout after \d+ms` does — are guarded
  as `(position(Body, '<prefix>') > 0 AND match(Body, '<re>'))`, or
  `(position(Body, '<prefix>') = 0 OR NOT match(Body, '<re>'))` for `!~`, so a
  line without the literal is rejected before a compiled matcher runs on it.

A value that is not valid UTF-8 is evaluated on its U+FFFD form, which the
compiled and interpreted engines read alike; see
[compatibility.md § Invalid UTF-8](compatibility.md#invalid-utf-8).

Evidence: `just regex-jit-integration` (the `regex-jit` job of
`strict-scan.yml`, `test/regexjit`) runs every shape above through the
production handlers on 26.7.13.12, 26.8.10.6 and 24.8 with compilation off,
on, and at the default threshold, and requires identical answers, answers
equal to Go-regexp references on valid and invalid UTF-8, and each shape
compiled exactly when its corpus entry says so. `just regex-jit-bench` measures the same shapes.

## Version safety

Nothing in this suite can break an older server than the one it is gated
on. The list below names each feature's own floor; the minimum supported
ClickHouse version, 26.3, clears every floor in it:

- `aggregation_in_order` and `log_comment` run on every server cerberus
  starts against (long-standing result-equivalent / free-form knobs).
- `condition_cache` activates only on `>= 25.3`, outside its
  [known-defective builds](#known-defective-server-builds); below 25.3 it is a
  no-op.
- `ts_grid_range` and `ts_grid_resample` activate only on `>= 25.9`
  (experimental maturity, auto-enabled there); below 25.9 they are absent from
  the resolved set.
- `ts_grid_resets` activates only on `>= 25.9` (experimental maturity,
  auto-enabled there); below 25.9 it is absent from the resolved set.
- `ts_grid_changes` also needs `>= 25.9`, but unlike its sibling `ts_grid_resets`
  it is opt-in only (`autoSelect: no`, [#1721](https://github.com/tsouza/cerberus/issues/1721)),
  so `auto` never enables it regardless of server version; it is reachable
  only via an explicit `CERBERUS_CH_OPTIMIZATIONS=ts_grid_changes` listing on
  a `>= 25.9` server.
- `columnar_result_decode` is client-side and version-agnostic (no server
  setting); it is opt-in only, so `auto` never engages it.
- Native regular-expression compilation is a server default cerberus does not
  set; the patterns cerberus binds mean the same on a server that leaves
  them to RE2.
- Under `auto`, a feature the server cannot run is simply not enabled, so a
  deployment on an older server keeps the SQL that server runs.

---

For the rationale behind these choices — alternatives considered, incidents, measurements — see [clickhouse-optimizations.background.md](clickhouse-optimizations.background.md).
