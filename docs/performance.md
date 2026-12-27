# Performance & optimization

How cerberus keeps queries fast, and how that speed is held in place so
it cannot silently regress.

This is the detailed companion to the one-line claim in the README ("queries
are translated into optimised ClickHouse SQL"). It describes the *strategy*;
for the mechanical reference — the optimizer rule table and the CH-native
emitter features — see [`engine.md`](engine.md).

## The thing we optimize for: compute fan-out

Every real performance bug cerberus has shipped had the same shape, and it is
**not** the one a "rows read" lens catches. The leaf table scan was a normal
size and the storage layer pruned it perfectly; the cost was an **intermediate
row set that exploded** — a CROSS JOIN of an N-anchor step grid against raw
scan rows, a set-op chain re-executing an arm per level, a recursive closure
without a depth cap. Read-side cost (granules pruned, round-trips) and
**compute fan-out** (peak intermediate cardinality, wall-time vs a scaling
parameter) are *orthogonal* axes. A query can prune to one granule and still
re-evaluate those rows N times.

So the single number cerberus watches is the **fan factor**: peak intermediate
rows ÷ leaf scan rows. A bounded shape keeps it a small constant; a fan-out
makes it track a query parameter (step count, chain depth, recursion depth).
Everything below is in service of keeping that number flat.

Two architectural invariants frame the whole approach:

- **Route A is the default: one optimized plan → one CH statement.** The
  overwhelming majority of traffic is solved by lowering, optimizing, and
  emitting a *single* parameterised ClickHouse statement, with all reduction
  pushed into ClickHouse — the leaf scan, the windowing, the aggregation all
  happen server-side, where CH parallelises a single MergeTree scan across
  cores. Route A bounds memory with `max_memory_usage`, the sample budget, an
  11k-point resolution cap, and a streaming cursor.
- **The sharded-pushdown solver is the exception — ON by default (`auto`),
  narrow by construction.** Route A holds one CH statement per request for the
  overwhelming majority of traffic; the solver handles the single class route A
  cannot solve bounded: high **anchor fan-out** (`F = Range/Step`, e.g.
  `sum(rate(m[5m]))` at a fine step over a wide range), where one statement's
  peak intermediate cardinality exceeds the CH memory cap. For *that class
  only*, the `internal/solver` orchestrator ([`solver.md`](solver.md))
  re-anchors `K` copy-on-write views of the **same already-optimized plan** onto
  disjoint slices of the anchor grid -- each shard shares the immutable off-spine
  subtree and clones only the `O(spine-depth)` re-gridded spine path --
  emits each via the existing `chsql.Emit`,
  and concatenates the result streams behind the existing cursor. There is **no
  new evaluator and no new SQL template** — every shard runs the same
  compat-gated route-A SQL, restricted to its anchor sub-grid. The solver routes
  by default (`CERBERUS_EVAL_ROUTE=auto`), gated on the
  `compatibility/prometheus-forced-route` CI job, which forces every eligible
  plan onto route B (`CERBERUS_EVAL_ROUTE=sharded`) over the WHOLE upstream
  PromQL corpus and fails on any diff vs reference Prometheus — the corpus-wide
  proof that route B is byte-identical to route A. Routing is fail-toward-A:
  only ELIGIBLE, above-threshold plans take route B; ineligible queries
  (instant / `now64` / un-sliceable / grid-mismatch) always stay on route A.
  Operators pin `CERBERUS_EVAL_ROUTE=single` to disable routing entirely. The
  additive `X-Cerberus-Route-Decision` response header reports the per-request
  classification in every mode (`routed` / `below-threshold` / `instant` /
  `not-sliceable` / …). See [`solver.md`](solver.md) for the eligibility
  signals, slicing geometry, execution/cursor model, and failure contract, and
  [operations.md](operations.md#sharded-pushdown-solver) for the runtime knobs.
- **All-or-nothing wire contract.** Whether a request is solved by route A or
  fanned out across `K` shards, the client sees a single response: a shard
  failure surfaces as one typed error (first-error-wins, cause-threaded), never
  as a partial body. Sharding is an internal execution strategy, invisible at
  the wire format.
- **No caching in cerberus.** Cerberus is a stateless query gateway: it never
  memoises a previous result, and the solver re-emits and re-executes per
  request. The one place a previously computed answer can be served is
  ClickHouse's own server-side result cache (`result_cache`,
  `use_query_cache=1`), which the engine stamps only on a query whose every
  evaluated window ends strictly before `now − CERBERUS_RESULT_CACHE_INGEST_LAG`
  and whose plan carries no `now()` — a closed window no later ingest can
  change, so the cached answer is output-safe by construction (invariant 12
  in `CLAUDE.md`; [clickhouse-optimizations.md](clickhouse-optimizations.md)
  § "Feature registry", the `result_cache` entry). Everything else is speed
  from emitting a better query (and, for the unbounded class, from dividing
  it), never from caching a previous one.

## Where the speed comes from, layer by layer

The pipeline is `parse → lower → optimize → emit → execute`. Each stage has a
performance job.

### Lowering (`internal/{promql,logql,traceql}`)

The lowering is where the largest wins live, because it decides the *shape* of
the plan before any rule runs.

- **Single-pass range queries (RangeLWR).** A PromQL `query_range` over a bare
  selector needs the latest sample per series at each step anchor. The naive
  shape cross-joins an N-anchor step grid against the raw scan —
  `O(rows × anchors)`. Cerberus lowers it to a single windowed pass
  (`RangeLWR`): collapse to latest-per-series once, then broadcast across the
  grid. At 241 anchors this is the difference between materialising millions
  of sample×anchor pairs and a single scan.
- **Single-pass set-op chains.** `a or b or c …` lowers so each binary set-op
  scans both arms exactly once (a tagged `UNION ALL` + a window-partition
  anti-join) instead of re-materialising the left arm per level. The optimizer's
  `FlattenVectorSetOp` rule then collapses the left-associative *nesting* of N
  arms into one N-ary `NaryVectorSetOp`, which the emitter renders as a single
  `UNION ALL` over all K arms under one window pass — so a K-arm chain is one
  scan, not K nested window passes. (`unless` is not associative, so an `unless`
  chain keeps its binary nesting.)
- **Bounded recursion.** TraceQL structural operators (`>>`, `<<`) and
  nested-set traversals lower to `WITH RECURSIVE` carrying an explicit
  `_depth` column and a hard cap, so a cyclic trace terminates instead of
  running away.
- **Tall chains.** A chain of spanset operations (`>>`, `~`, `||`, …) over
  spanset filters whose relational SQL would pass the emitted-statement bound
  is computed in one statement instead: each trace's spans read once into
  arrays, one flag per distinct filter, and the chain's steps one `arrayFold`
  over an array literal of its runs of one step, where a run whose spans
  settle within 256 steps skips the rest of it. A chain of more than 8
  operations other than `&&` alone takes this form too. Over more than 16
  distinct operands, each operand's filter is written once, as one element
  of an array of marks each span carries, in a `WITH` relation the chain's
  reads share: conjuncts several filters share are written once for all of
  them, and those the trace window the fold reads already holds not at all.
  While the statement keeps within the bound, the operands' rows also hold
  the disjunction of the filters, which ClickHouse prunes them by. Filters
  over a nested-set position read it through one numbering: of every span of
  the trace window the fold reads for a chain with a structural relation, of
  the spans the filters' shared stages admit for a chain of set operations.
  A numbering above such a chain reads the traces of one scan of the
  operands' spans, as one above a folded chain of other filters does once
  the union of its operands' scans is past the bound. A float
  arithmetic
  chain longer than
  4,096 operations is computed in `arrayFold`s over its operands; a shorter one
  keeps its nested operations. An integer `/`, `%` or `^` chain over attributes and
  integer literals longer than 4,096 operations (2,048 with a `^`) is
  computed in `arrayFold`s: over one attribute, its integer value and its
  float value each in folds of their own, of which ClickHouse computes the
  one a span takes; over more, a fold carrying both. A run that repeats a
  short period of operations nests a group of periods in each fold step,
  with its operands written in place, over an array of one byte per group.
- **Float modulo.** A float `%` is Go's `math.Mod`, computed as the integer
  remainder of its operands' significands in a `UInt128`, with further
  `UInt256` steps only where the quotient passes 2^75.

### Optimizer (`internal/optimizer`)

A Catalyst-/DataFusion-style rule engine (two must-run Analyzer batches,
then three FixedPoint batches — the table in `engine.md` lists each) over
the shared IR. The performance-relevant rules push filters and
projections toward the scan so ClickHouse does less work:

- **Predicate pushdown** moves filters below aggregates / range windows so the
  emitter can promote them into `PREWHERE` / skip-index territory.
- **Projection pushdown** narrows a Scan's column list to what the enclosing
  Project / Filter / Aggregate / RangeWindow actually reads, so wide columns
  the plan never touches are never fetched.
- **Constant folding** collapses pure-literal subtrees so downstream rules and
  the emitter see simplified predicates.

Server-side **lazy materialisation** (the `lazy_materialization` chopt
feature) is a separate, ClickHouse-native mechanism that defers wide-column
IO past an `ORDER BY … LIMIT N` on Tempo's search shapes — see
[`clickhouse-optimizations.md`](clickhouse-optimizations.md).

The optimizer carries **no cost model** — it is a deterministic rewrite engine,
and every rule must earn its place: each either fires on the real corpus or
is retained as named correctness insurance (`engine.md` says which).
The exhaustive, current rule table lives in
[`engine.md`](engine.md#a-real-rule-based-optimiser--internaloptimizer); it is
the source of truth and is not duplicated here precisely so it cannot drift.

### Emission (`internal/chsql`)

The typed emitter is CH-native, not ANSI-ish:

- **`PREWHERE` promotion** fuses `Filter(Scan)` and partitions conjuncts into a
  sort-prefix bucket / skip-index bucket / rest, promoting cheap predicates
  that touch no wide column so CH evaluates them before reading wide columns.
  On the servers `move_to_prewhere` auto-selects, the emitter writes no
  `PREWHERE` and the server's `optimize_move_to_prewhere` places the split.
- **Single-pass spanset intersect** — TraceQL `&&` is a trace-level
  conjunction over a span-level union, and the portable spelling of it names
  each arm as a `WITH` CTE referenced three times. A non-recursive CTE is a
  textual substitution, so ClickHouse re-reads the spans table per use site:
  four leaf passes for two arms, seven for three. Where every arm is a filter
  chain over one shared scan with a pure row predicate, the emitter collapses
  the whole chain to one pass, gating traces with
  `QUALIFY max(<p>) OVER (PARTITION BY TraceId)`. `QUALIFY` filters on the
  window value without projecting it, so the statement keeps its bare
  `SELECT *` column set. Shared conjuncts are factored out of the arms'
  disjunction first — otherwise a windowed query's request bounds would
  vanish into one opaque `OR` and lose partition pruning, making the single
  pass a full-retention scan. Arms whose membership is decided by a subplan
  rather than by the row — a parenthesised sub-pipeline ending in a spanset
  aggregate — keep the CTE shape, because no per-row predicate reproduces a
  per-trace aggregate.
- **Logical chains** — a chain of more than 32 `AND` (or `OR`) operands,
  such as a TraceQL filter of hundreds of `&&` comparisons, renders as one
  `and(…)` (or `or(…)`) call, so its SQL nests no deeper however long the
  chain is, within ClickHouse's `max_parser_depth`; a shorter one keeps its
  nested `(a AND b) AND c` form. A `WHERE` or `PREWHERE` list of more than 32
  conjuncts stays a flat `a AND b AND …`. Either way each distinct operand is
  written once, where the chain first reads it, so a comparison the chain
  repeats costs the statement once; an operand holding a node other than the
  attribute, column, literal, function and comparison nodes a filter lowers
  to is written as it is.
- **Statements past the bound** — a statement whose SQL, its arguments
  written in, is past the emitted-statement bound renders again in a compact
  form, kept when it is within the bound; a statement within the bound keeps
  its full form. In a logical chain or a conjunct list of more than 32
  operands, the comparisons of one value with one operator and literals of
  one kind become one `arrayAll` (for `AND`) or `arrayExists` (for `OR`) over
  their literals, the value bound once per row; an event or link
  comparison's elements are read once into an array of values; a regex
  test with a literal pattern compares as its literal, and any other
  matches each pattern of the list. A long `IN` list of literals of one kind
  tests membership in that list. A tall
  chain's fold writes a run of operands of one such comparison as one
  `arrayMap` over their literals. Each list of literals is a `WITH` alias of
  the statement, written once however many places read it. When the compact
  form is past the bound too, its folds leave out the disjunction of their
  operands' filters.
- **Condition groups written once** — a tag-discovery `q` whose OR branches
  expand into condition groups narrows by its AND conditions written once,
  beside the disjunction of each group's own conditions.
- **Streaming `clickhouse-go/v2` cursor** — bounded RSS, no full row buffer on
  the hot path.

See [`engine.md`](engine.md#typed-sql--internalchsql) for the full emitter
surface.

### Schema (`internal/schema`)

Cerberus defaults to the OpenTelemetry ClickHouse Exporter layout, but the
metrics tables are sorted **`MetricName`-first** (via the
`tsouza/opentelemetry-collector-contrib:cerberus-ddl` fork) rather than
`ServiceName`-first. A metric-only query (no service matcher) then binary-
searches the primary key instead of scanning most of the part — measured at
**17× fewer granules read** on the representative query in `benchmarks.md`, while a
service-pinned query costs only a couple of extra granules. See
[`operations.md`](operations.md) for the runtime memory/scaling contract.

## How "fast" is kept fast — the assurance framework

A one-time optimization is worthless if the next refactor quietly undoes it.
A human manually sweeping Grafana for the bugs above is not a control. Cerberus
holds the speed in place with six automated layers, spanning *static* (cheap,
every PR) to *broad* (corpus-wide, nightly).

1. **Static fan-out lint** — `internal/perf/fanout`, always-on in the
   regression suite. Flags the structurally-unbounded shapes — a `CrossJoin`
   with neither side bounded, an `arrayJoin` feeding a `JOIN`, an uncapped
   `WITH RECURSIVE`, a correlated subquery — on the lowered plan *and* emitted
   SQL of **every** corpus fixture. Cheap, pre-execution, no chDB needed.
2. **Per-construct scaling harness** — `test/perf/scaling`, in the
   release-gate `perf-guards` chDB job (a green no-op on an ordinary PR; runs
   for real on push-to-main / nightly / dispatch / a `release/*` PR). For a known-hot
   construct it sweeps a parameter (step count, chain depth, recursion depth)
   and asserts wall-time stays **sub-linear** in it *and* peak intermediate
   cardinality stays **bounded**. This is the compute-fan-out axis the original
   read-side harness was blind to.
3. **Corpus-wide fan-out profiler** — `test/perf/profile`, the release-gate
   `profile` job: it posts a green no-op check on every ordinary PR, and does the
   real profiling on push-to-main / nightly / dispatch / release PRs. Profiles every
   executable `test/spec` fixture via in-process chDB `EXPLAIN` + per-subquery `count()`, ranks them
   by fan factor, and surfaces the worst as a job step-summary. The wide net
   for a fan-out in a construct nobody thought to write a guard for.
4. **Cardinality ratchet** — `test/perf/cardinality_ratchet_test.go`, in the
   release-gate `perf-guards` chDB job (a green no-op on an ordinary PR; runs
   for real on push-to-main / nightly / dispatch / a `release/*` PR). Pins every
   fixture's fan factor + structural flags + recursion depth in
   `test/perf/cardinality-baseline/<head>/<name>.json` — one shard per
   fixture — and fails the run on an **upward**
   fan-factor regression, a new CROSS JOIN / `WITH RECURSIVE` where the baseline
   had none, a deeper recursion, or any change at all to `scan_rows` /
   `has_array_join` (structural identity, no better direction). A new fixture
   must add a baseline shard, so a new construct's absolute fan factor lands in
   the diff as a built-in cost review.
5. **Real-ClickHouse memory sentinels** — `test/perf/smoke`, in the required
   `strict-scan` job (real per PR, not a chDB no-op). The four layers above
   all profile *structural* proxies for cost — fan factor, cardinality,
   scaling exponents — measured against chDB or in-process. None of them runs
   a real ClickHouse server and reads back real per-query memory, which is
   exactly the blind spot this layer closes — see
   [`performance.background.md`](performance.background.md) for the incident
   that produced it. This layer drives the mounted production
   `prom` + `tempo` handlers over real HTTP against a real ClickHouse
   (testcontainers-go), seeded at the scale each of #2364's own root-cause
   mechanisms (the native-histogram analyzer fix, the unconditional spill
   settings, the TraceQL `compare()` memory bound) needs to actually engage,
   and reads peak per-query memory back from `system.query_log` via
   `optcorpus.CHQueryLogSource` — the same reader the async query_log corpus
   reconciler uses. Two independent bounds per sentinel: an absolute,
   cap-relative ceiling, and a committed per-sentinel ceiling
   (`test/perf/perf-smoke-baseline.json`, max-of-N repeats with headroom,
   `just update-perf-smoke-baseline` to regenerate). The committed ceiling is
   clamped to the absolute one, in this corpus and in `test/perf/nightly`
   alike: a per-sentinel ceiling above the absolute ceiling can never fire,
   because the absolute prong rejects any measurement that would have reached
   it, so an unclamped "tighter" bound is a gate that silently never gates.
   `test/perf/smoke`'s own unit lane asserts that invariant over the committed
   file on every PR, so a ceiling that gates nothing fails without needing
   Docker. A sentinel whose
   mechanism is a per-query ClickHouse SETTING carries a third bound, and it
   is the load-bearing one: `Sentinel.RequiredQuerySettings` names the
   settings that must appear in `system.query_log`'s `Settings` map on every
   repeat. Those stamps are result-equivalent and threshold-gated by
   construction, so peak memory and HTTP status are identical whether the rule
   fired or was never wired at all — without the settings assertion such a
   sentinel would pass just as green with the mechanism deleted.

   The corpus is TIERED by ClickHouse capability (`smoke.ServerFloor`): the
   harness boots one container per floor and runs each sentinel on the lowest
   server that can actually exercise it. `chopt` gates several settings rules
   behind a version floor above the repo-wide pinned image —
   `join_spill`'s is 26.4 — and the tiers coexist rather than one replacing
   the other, so sub-floor behaviour stays measured on the older server and no
   existing sentinel's calibrated baseline moves when a newer-floor mechanism
   gains coverage. Both this corpus and `test/perf/nightly`'s build their
   handlers with the SAME boot-resolved `engine.SettingsRules` a real
   deployment carries (`choptwire.SettingsRules` from a live
   probe-and-resolve), because `prom.New` / `tempo.New` leave `Engine.Settings`
   at its zero value, which applies nothing at all. The nightly corpus also
   wires the `SchemaStrategies` the requirements check resolves from each
   deployment's tables, with the server facts the resolved set decides
   (`choptwire.SetServerStrategies`), and runs some sentinels against the
   exporter's own sorting key and against renamed tables. A nightly sentinel
   whose peak depends on a per-query
   setting names it (`Sentinel.WantSettings`): the statement it dispatched
   must carry it on every repeat, on every server at or past the setting's
   line. A nightly sentinel whose mechanism is leaving the `PREWHERE` split to
   the server names the release lines where `move_to_prewhere` resolves in
   (`Sentinel.ServerPrewhereOn`): on those, the statement it dispatched must
   carry no explicit `PREWHERE`, on every repeat. A nightly sentinel whose
   mechanism is planning cost names
   a planning peer (`Sentinel.PlanningPeer`): a query over the same data whose
   statement plans in a comparable time. `EXPLAIN PIPELINE` of the sentinel's
   dispatched statement, minimum of three samples interleaved with the
   peer's, must take at most `maxPlanningPeerRatio` (4x) the peer's minimum.

   **Planning ceilings.** `TestNativeDashboardRealCH` (`test/perf/nightly`,
   the same `strict-scan` shard) also bounds what ClickHouse spends planning
   the dense native-histogram dashboard. On a server at or past 26.7 it reads
   four ProfileEvents from `system.query_log` for each of the dashboard's
   panels (six series and 96, instant and range):
   `QueryParseMicroseconds`, `QueryAnalysisMicroseconds`,
   `QueryPlanBuildMicroseconds` and `QueryPipelineBuildMicroseconds`. The
   lowest of `nightlyPlanningSamples` requests' times fails the test when it
   is over the phase's ceiling in `test/perf/planning-baseline.json`, when
   the server recorded no time for the phase, or when the ceilings are of
   another release line. The recipe's leg on the 24.8 server checks answers
   and memory only: ClickHouse has these events from 26.7 on, so no planning
   ceiling holds on the supported floor, 26.3. Every `strict-scan` run uploads
   its measurements as `native-dashboard-planning-<run>-<attempt>`, and `just
   update-planning-baseline <rounds.json>...` derives the ceilings from those
   of `nightlyCalibrationRunners` distinct runs: each phase's highest time,
   times `planningHeadroom`.

   The nightly corpus mounts the boot wiring's range-lowerer table
   (`choptwire.RangeLowerers`), as `cmd/cerberus` does, so each sentinel
   measures the plan production dispatches. A `perf-nightly.yml` dispatch
   with `measure_ref` measures another ref's code with the dispatched
   branch's harness, sentinels and bound file
   (`perf-nightly-measure-ref.mjs`): that is how a bound is calibrated on the
   previous release, and how a sentinel is shown to fail on the build it
   exists to catch.

   A gating run makes one pass over the nightly corpus and asserts one
   max-of-5 round per sentinel. A calibration is a `perf-nightly.yml` dispatch
   with `calibrate` (and, to recalibrate only some sentinels,
   `calibrate_sentinels`). In place of the gating legs it runs
   `perf-nightly-calibrate`, `nightlyCalibrationRunners` (4) legs per server,
   each on its own runner; each leg makes `nightlyCalibrationRounds`
   (5) such passes over one sample load (`just calibrate-nightly-perf-rounds
   <image> <rounds.json> [sentinel...]`) and uploads the round maxima of
   every sentinel it calibrates as `nightly-rounds-<clickhouse>-<runner>`.
   The `perf-nightly` job combines every leg's rounds and uploads the result
   as `nightly-baseline`, failing on any leg whose rounds are missing: each
   listed sentinel commits the highest round of any runner of its server as
   `max_of_n_bytes`, with the ceiling derived from it. `just
   update-nightly-perf-baseline <rounds.json>...` runs the same combine over
   local rounds files; each file names its runner, and the combine refuses
   one runner named twice, but rounds measured one after another on one host
   are not the independent runners the runner count assumes. Every pass still runs the whole corpus. A sentinel whose rounds, across
   all of its runners, span more bytes than the margin its ceiling leaves
   above that highest round, or that fewer than four runners measured in five
   full passes each, is refused: it keeps its committed bound, the
   calibration fails naming it, and every other sentinel's new bound is still
   written and uploaded. A refused sentinel with no committed bound to keep
   fails the calibration without writing anything. A spread refusal means
   the sentinel's headroom (`Sentinel.BaselineHeadroom`) does not cover its
   run-to-run noise; it is resolved in the headroom, not by calibrating
   again.

6. **Pre-merge latency gate** — `test/perf/latencygate`, the `latency-gate`
   workflow, on every pull request except a merge-queue draft and on every
   push to `main`. One job builds three binaries: the previous release (the
   highest `vMAJOR.MINOR.PATCH` tag), the merge base (the head's first
   parent: on a pull request, the tip of its target branch; on a push, the
   commit `main` held before) and the head. Per ClickHouse line — the
   supported floor (`versions.yaml` `min_clickhouse`) and the deployment line
   (`quickstart_clickhouse`), each from the image `just/common.just` pins for
   it — `latency-gate-plan.mjs`'s `SHARDS` legs each boot one server, start
   the three builds against it, and measure one slice of the corpus. The corpus
   is every executable `test/spec` fixture (a seed, expected rows and SQL)
   and every perf-nightly and perf-smoke sentinel. The dataset is every
   fixture's seed, each copied into the gate's tables under its own
   `gate_fixture` label that the fixture's query is rewritten to select
   (`isolate.go`), and the sentinels' data at the gate's scale: perf-nightly's
   synthetic stand-in for its sample (`nightly.SeedStandIn`) and each
   perf-smoke sentinel's own seed (`dataset.go`). Each build connects as its
   own ClickHouse user, which neither reads from nor writes to the query
   cache, and a leg fails when `system.query_log` shows any statement of
   any of them served from it (`query_cache_usage = 'Read'`).

   Every shape is requested from the three builds in `gateWarmup +
   gatePairs` adjacent rounds, the builds in one order and then in the
   reverse one, with the query condition cache dropped before each request,
   and the warm-up round is discarded. The head is compared with each base
   from the pairs the rounds make. After a `SYSTEM FLUSH LOGS`, each
   request's statements are read back from `system.query_log`: their text and
   settings, ClickHouse CPU (the sum of `UserTimeMicroseconds` and
   `SystemTimeMicroseconds`), peak memory, and rows and bytes read. CPU and peak memory are each judged
   from the timed pairs' ratios: the change is their median, and the
   threshold is the `bootstrapQuantile` quantile of the median over
   `bootstrapResamples` resamples of the ratios with the change taken out.
   A metric whose threshold is within `GateRule.UnstableCutoff` is quiet,
   and its change counts when it passes both the threshold and
   `GateRule.Floor`. A metric whose threshold passes the cut-off is noisy,
   and its change counts only when it passes its noisy bar, the largest of
   `GateRule.NoisyThresholdScale` times its threshold (on the log scale),
   the floor, and the shape's own noise bar for that line and metric
   (`noise_bars.json`); short of it the metric is unstable, and the shape is
   listed when its change passes the threshold and the floor all the same.
   A metric the head charges where the base charges nothing is new work.
   From the HTTP statuses, a shape the head refuses where the base answers
   is a new refusal, and one both refuse with different statuses a changed
   refusal. Wall time is reported and not judged. So is each
   side's time per ClickHouse planning phase (`planning_us`, the same four
   ProfileEvents), on the servers that record them: a changed shape's row
   shows them on the deployment line, and a dash on the 26.3 floor. A base that refuses or
   times out is not asked again, and its comparison is that refusal; a
   shape stops after the first round in which the head refuses or times
   out, or once no base answers. Each build caps a statement at
   `buildQueryTimeout` (`CERBERUS_QUERY_TIMEOUT`), and the harness waits
   `requestTimeoutMargin` past it, so a timeout is the build's own refusal.
   No round starts within `reportReserve` of the leg's test deadline: the
   shape it belongs to, and every later one, is named unmeasured.
   Each leg writes its slice's report to its job summary; the
   `latency-gate` job joins them per server, uploads them as the
   `latency-gate-reports` artifact, and posts one comment on the pull
   request, edited in place on every later run, which names every leg that
   wrote no report, every report it could not read, every shape left
   unmeasured, and every fixture the gate could not request or seed
   (`Corpus`'s unmeasurable, measured around rather than failing the leg).
   The comment has two parts: the verdicts against the merge base, with
   every shape that fails the gate and every shape whose failing verdict is
   noise over the merge base's own work, and the verdicts against the previous
   release, with every shape that changed. Every report artifact is kept
   `ReportRetentionDays` (90 days).

   **The gate's verdict** (`latency-gate-verdict.mjs`, the `latency-gate`
   check). A shape fails when its verdict against the merge base is
   regressed, new work, a new refusal or a changed refusal (`Failing`), unless
   the head had ClickHouse do the merge base's own work (`sameWork`). Such a
   shape is reported and does not fail. Every run the verdict reads must meet
   both conditions:

   - Both builds logged the same statement texts, each under the same
     settings, in any order. A setting that differs, a statement that is
     missing or a run with none logged leaves the shape judged.
   - The build answered and every statement finished. The one exception is a
     request the head refused after ClickHouse stopped one of those statements
     at its memory or time limit (`resourceLimitCodes`: 241 and 159).

   So a new refusal still fails when the head raises it over finished
   statements, by giving up on a statement, or through a `throwIf` guard in
   the SQL, and a changed refusal always fails. On a
   pull request, the gate fails when any shape fails, or when the run did
   not measure every planned shape: a leg with no report, a report that
   cannot be read, a shape left unmeasured. The verdicts against the
   previous release are reported and never fail the run. On a push to
   `main` the verdicts are recorded and nothing fails the run.

   **An accepted cost.** A failing shape passes when the pull request
   carries the `perf-accepted` label and its body names the shape by its ID
   (`promql/…`), as a whole token. The body's Accepted cost section and the
   `CHANGELOG.md` Known costs of the release carry the measured figures of
   every accepted shape. Nothing in the repository lists an accepted shape.
   The maintainer applies the label once they have accepted the measured
   cost; automated agents never apply it on their own. Adding the label
   triggers `latency-gate-accept.yml`, which re-runs the failed jobs of the
   head's latest gate run (`latency-gate-rerun.mjs`), so the verdict is read
   again with the label in place. A body edit after the label is read on
   the next gate run: re-add the label to judge it at once.

   **Slow drift on `main`** (`latency-gate-drift.mjs`, the
   `latency-gate-drift` job on a push to `main`). Each `main` run adds a
   point to the `latency-gate-series` artifact the previous `main` run
   left: per ClickHouse line, shape and metric, the log of the head's change
   against the previous release. The points measured against the newest
   point's release, at most `MAX_POINTS`, are screened per line, shape and
   metric by E-Divisive means with Welch's t-test (`lib/change-point.mjs`),
   as Apache Otava does: a split counts when its p-value is at most
   `FALSE_ALARM` divided by the number of series screened, each side holds
   at least `MIN_SEGMENT` points, and the step between the sides' means is
   at least `MIN_STEP`. Each upward step opens one issue per commit range
   (`perf: main's cost stepped up between …`), naming the commits on each
   side and every shape metric that stepped there; a step an earlier issue
   already names, at a commit within `MIN_SEGMENT` points, is not reported
   again.

   The builds read one dataset, laid out by the DDL of the tree the harness
   runs from (`internal/schema/ddl`: the pull request's head, or on a
   dispatch the dispatched branch). **Blind spot: a schema change.** A change
   to the tables themselves — a sorting key, a skip index, a projection, a
   column type, a materialized view — is in place for every build at once,
   so its cost or saving does not show as a change, and a head that relies
   on a layout a base's DDL does not create is measured on a layout that
   base never had.

   A `latency-gate.yml` dispatch measures any `head` against any `base` and
   `merge_base` (a tag, branch or full commit SHA; an empty `base` is the
   previous release, an empty `merge_base` the head's first parent) with the
   dispatched branch's harness and corpus. Locally, `just
   latency-gate <image> <report.json>` measures three built binaries named by
   `LATENCY_GATE_BASE_BIN`, `LATENCY_GATE_MERGE_BASE_BIN` and
   `LATENCY_GATE_HEAD_BIN`; `LATENCY_GATE_SHAPES`
   (a regular expression over shape IDs) narrows the corpus.

   **Calibration.** `GateRule` and the noise bars are read off at least 20
   calibration runs: dispatches whose `base` and `head` are the same commit
   of `main`, so every change they report is the measurement's own noise.
   `go run ./test/perf/latencygate/calibrate -target <change> [-bars
   test/perf/latencygate/noise_bars.json] [-power
   docs/latency-gate-power.md] <latency-gate-reports directory>...` reads
   them: at each cut-off, the floor no quiet shape's change passes, and the
   highest cut-off whose floor stays below `target`, the regression size the
   gate's bar is held under; the noisy threshold scale, the largest ratio of
   a noisy observation's change to its threshold; and the noise bars, each
   shape's largest change times the smallest margin under which every run,
   judged by the scale and the bars the other runs alone give, shows no
   shape regressed or improved (`DeriveMargin`). It prints how often
   `GateRule` would report a regression of `target` and of sizes past it,
   per metric, and writes the noise bars (`-bars`) and the per-shape
   detection power (`-power`): [`latency-gate-power.md`](latency-gate-power.md)
   names, per line, shape and metric, the smallest regression caught in nine
   of ten calibration runs, and every shape metric that does not catch
   +50%. `GateRule`'s doc comment records the runs and the numbers.

The static fan-out lint is the per-PR gate (in the required `check` job); the
scaling harness and cardinality ratchet are release-gate checks that no-op on
an ordinary PR and run for real through the `perf-guards` chDB lane on
push-to-main / nightly / dispatch / a `release/*` PR; the profiler is the same
release-gate posture through the `profile` job, with the nightly run as its
wide net for the unknown shapes; the real-ClickHouse memory sentinels run for
real on every PR through the required `strict-scan` job, since they measure
against a real server rather than chDB; the latency gate runs on every PR,
fails one that regresses a shape against its merge base, and screens `main`
for slow drift.

**Blind spot: this whole assurance framework is EXPLAIN-blind under a
ClickHouse DATA-shard topology.** Layers 1-4 profile via chDB `EXPLAIN`
(single-node, no cluster concept at all); layer 5's real-ClickHouse
sentinels and layer 6's latency gate boot a single testcontainers-go
instance, not a `Distributed` table. None of the six observes real per-shard
execution once
`clickhouse.bundled.dataShards.count > 1` (epic
[#3074](https://github.com/tsouza/cerberus/issues/3074)'s ClickHouse
cluster data-PARTITION sense — a different "shard" than the sharded-pushdown
solver this document's own [fan-out section](#the-thing-we-optimize-for-compute-fan-out)
describes; see `internal/chopt/topology.go`'s terminology table for the full
three-way disambiguation). This is permanent and structural, not something
a later change is expected to close — `EXPLAIN` against a `Distributed`
table shows only the initiator's own dispatch, never a remote shard's
actual execution plan. The one place this repository collects real
per-DATA-shard evidence is
`system.query_log`, read directly by the `datashard` e2e leg described in
[`operations.md`'s DATA-shard topology section](operations.md#clickhouse-cluster-data-shard-topology-distributed-engine-tables) —
a runtime correctness/admission-control check, not a perf-harness one; a
shard-aware EXPLAIN/perf-introspection path remains unbuilt.

**The ratchet is sharded across runner processes.** It profiles every executable
fixture one at a time, so its runtime is a straight line in corpus size — and
the corpus is meant to grow. It cannot be parallelised inside the process:
`profile.NewProfiler` calls chdb-go's package-level `chdb.NewSession`, which
caches one session for the whole process regardless of DSN and is not safe for
concurrent in-process use. So `perf-guards-shard` in `chdb.yml` fans out to 8
legs, each owning a disjoint slice of the corpus chosen by
`test/perf/profile/shard.go` from `PERF_SHARD_INDEX` / `PERF_SHARD_COUNT`. The
partition hashes the fixture id rather than slicing the sorted corpus, so
enrolling new fixtures leaves every existing one on the shard it was already on
and a leg's wall-clock stays comparable run to run. Sharding a ratchet is not
just sharding a loop: the added/removed check is a statement about a SET, so
each leg narrows BOTH the corpus and the committed baseline through the same
partition — union over the legs is exactly the unsharded assertion. With the
variables unset (a local `just perf-chdb`, the nightly profiler) the shard is the
whole corpus.

**The regeneration is sharded too.** Writing the baseline prunes the rows the
profile no longer produced, so a leg holding 1/8 of the corpus would delete the
other 7/8 as removed fixtures and leave a tree that still parses.
`baselineShards.writeShard` scopes the prune to the leg's own slice — a leg
deletes a stale file only when the file's key hashes to the leg's index — so leg
`i` can only touch paths leg `i` is also the only writer of, and N legs at count
N reproduce the serial pass byte for byte, modulo the empty directories a leg
deliberately leaves behind (git tracks files, so those never reach the artefact).
`just update-cardinality-baseline` therefore fans the profile pass out across the
same 8 legs, through `.github/scripts/cardinality-baseline-update.mjs`, and
closes with a step that re-derives the corpus roster from a TXTAR walk and
asserts the tree holds exactly one row per profilable fixture
(`TestCardinalityBaselineCoversTheCorpus`). That closing step is what states the
fact no individual leg can: a leg that was never dispatched leaves its slice
stale without corrupting anything, so "every leg exited 0" is not the same
claim as "the tree matches the corpus".
Improvements are always allowed (a fan-factor *decrease* never blocks); the
ceiling only tightens when a maintainer re-runs
`just update-cardinality-baseline`.

**fan_factor is nullable, and null is never a free pass.** The profiler's
per-subquery `count()` decomposition only descends the leftmost `FROM`
source; it stops on a `WITH`-prefixed subquery (a CTE reference or a
pre-rendered subquery splice — the union-gated `&&` `SetIntersect` fallback
in `internal/chsql/set_op.go` is the current example, reached only by the
arm shapes the single-pass window gate cannot fuse) and, structurally via
`EXPLAIN`, on any `RECURSIVE` CTE step. `profile.Record.FanFactor` is
a `*float64`: nil (JSON `null`) whenever `UncountableLevels` is
nonzero. The ratchet is null-aware: a fixture whose current run is `null`
must match what the committed baseline already says — `null` on both sides
passes, a fixture that regresses from measured to `null` fails, and a
fixture that becomes measurable is always allowed. The "fan_factor can be
unmeasured" section of `test/perf/cardinality_ratchet_test.go`'s file doc
holds the full truth table.

A separate structural win holds the slicer's copy-on-write off-spine sharing in
place. `chplan.ReanchorRange` shares the immutable off-spine subtree across the
`K` shards instead of `CloneNode`-ing it K+1 times; the wall-clock measurement
lives in the weekly informational `perf-benchmark` lane
(`internal/solver.BenchmarkSlice`, which never gates), so the gating guard is a
deterministic allocation pin -- `TestSliceAllocs_ChDB` in the release-gate
`perf-guards` chDB job (a no-op on an ordinary PR). It asserts `slice()`'s allocs/op stays under a pinned
ceiling at K=4 and K=16, so a revert of the COW sharing back to a per-shard `CloneNode` re-inflates
the allocation count past the bound and turns the `perf-guards` lane red rather
than silently regressing.

### Set-op chains: N-ary linearisation

An associative set-op chain (`a or b or c …`, `and`) is fully flat on both
axes. Each binary operator already scans both arms exactly once, and the
`FlattenVectorSetOp` optimizer rule collapses the left-associative nesting of N
arms into one N-ary `NaryVectorSetOp` — a single `UNION ALL` over all K arms
under one window pass — so wall-time is sub-linear in chain depth and the peak
intermediate stays a small bounded constant. The `setop_chain` scaling harness
hard-gates **both** axes on this shape. `unless` is not associative
(`a unless (b unless c) ≠ (a unless b) unless c`), so an `unless` chain keeps
its binary nesting by construction — the one set-op shape that does not
linearise, because flattening it would change results.

## Rate-range windowing: the fan-out

`sum(rate(metric[5m]))` as a `query_range` (e.g. 1h @ 15s = **240 anchors**)
over the OTel-CH counter table is the one metrics shape route A cannot fold
flat — `rate` needs the per-window sample pairs, so the RangeLWR collapse
doesn't apply (see the
[`range query (240 steps)` note in benchmarks.md](benchmarks.md#end-to-end-the-query_range-path)).
The emit fans each sample into the `~Range/Step` overlapping windows it belongs
to (`arrayJoin`), groups + sorts per `(series, anchor)`, then applies
Prometheus's `extrapolatedRate`. Its peak memory therefore grows with
`series × anchors`, while its wall time is dominated by the per-anchor
extrapolation arithmetic rather than by the scan.

The fan-out is the path for servers below the native floor and for
deployments that pin the native path off.

## Native rate: exactness vs. scale (should I enable it?)

The rate-range story has two implementations — the `arrayJoin` fan-out and the
native `timeSeriesRateToGrid` aggregate (`ts_grid_range`). Under
`CERBERUS_CH_OPTIMIZATIONS=auto` (the default) the auto-picker enables the
native path on any server `>= 25.9`, alongside the result-equivalent stable
wins `aggregation_in_order` and `condition_cache`. It carries
the registry's **experimental** maturity label because it rides ClickHouse's
own `allow_experimental_time_series_aggregate_functions` setting. To go back
to the fan-out, pin an explicit list that omits it (or set
`CERBERUS_EXPERIMENTAL_TS_GRID_RANGE=false`). See
[`clickhouse-optimizations.md`](clickhouse-optimizations.md) for the
auto-picker.

### The fan-out path (servers below 25.9, or pinned off): exact, Prometheus-identical, sub-second at realistic scale

On a server below 25.9 — or when the native path is pinned off — cerberus
computes the rate with the `arrayJoin` fan-out described above, applying
Prometheus's own `extrapolatedRate` to each `(series, anchor)` window. This
is the path the differential compatibility suite proves against a *reference
Prometheus engine* on the same seeded data — the `compatibility/prometheus`
lane, a release gate. **The fan-out path is the one that lane signs off on,
so its results match Prometheus exactly.**

It is also fast at the scale real dashboards run. A normal 1h panel
(~1000 series × 15s ≈ 200–500k samples) is comfortably **sub-second** on the
shipped fan-out (the scale curve in
[`performance.background.md`](performance.background.md) tops out at 0.79s for
500k samples). The one place it strains is memory: the fan-out materializes one
intermediate row per `(sample, anchor)` pair, so its peak memory grows with
**series × anchors**. Push that high enough — millions of samples over a wide,
fine-grained grid — and a single statement's peak crosses the per-query memory
cap (`CERBERUS_CH_QUERY_MAX_MEMORY`, **1 GiB** by default), and the query is
rejected rather than served. That is exactly the wall this flag exists to move.

> The [sharded-pushdown solver](solver.md) is cerberus's *other* answer to that
> wall, and it is on by default (`auto`): it slices the same fan-out across `K`
> statements so no single one exceeds the cap. Sharding makes the fan-out
> *fit*; the native path below makes it *vanish*. They are two *alternative*
> remedies, not independent dials — native rate removes the fan-out, so there is
> nothing left for the solver to slice. See the
> [three rate-range strategies in benchmarks.md](benchmarks.md#the-expensive-shape-rate-range-query--three-strategies)
> for the measured trade-off.

### The durable answer

The native path — the default on a 25.9+ server — moves the arithmetic floor
*down* instead of
working around it: ClickHouse ≥ 25.9 ships a Prometheus-correct
**`timeSeriesRateToGrid`** (the aggregate landed at 25.6, but its membership
window only became left-open — matching PromQL — at 25.9, the auto floor), which
ClickHouse ported from Prometheus's rate code essentially verbatim, so it
computes the *same* `extrapolatedRate`, but *inside the engine* in a single
pass. There is no
`(sample, anchor)` matrix to build, so the intermediate row set — and therefore
the memory — stays **flat** instead of growing with the grid. On the canonical
500k-row rate-range query the difference is stark:

| path                       | how the rate is computed         | wall     | modeled peak memory |
| -------------------------- | -------------------------------- | -------- | ------------------- |
| fan-out (pinned / < 25.9)  | `arrayJoin` fan-out (Prom-exact) | 1.12 s   | 216 MiB             |
| native (default on 25.9+)  | native `timeSeriesRateToGrid`    | 156.2 ms | 11 MiB              |

(The figures are `benchmarks.md`'s, measured on the 500k-row seed; timings are
machine-dependent and the ratio is what carries. Full methodology and the
three rate-range strategies are in
[benchmarks.md](benchmarks.md#the-expensive-shape-rate-range-query--three-strategies).)
The fan-out's memory scales with the data; the native path's stays roughly flat
no matter how many series or anchors you ask for — which is precisely what lets
it serve the million-row queries that would otherwise hit the cap.

**What you give up** is exact bit-for-bit agreement with Prometheus — but only
just barely. The native path is the *same algorithm*; the only difference is the
order the floating-point arithmetic happens in inside C++ vs. SQL. A dual-emit
parity test (`internal/chsql/range_window_grid_native_chdb_test.go`) runs both paths
on the same data and compares the decoded `float64` grids: the overwhelming
majority of grid cells are **bit-identical**, and the few that differ do so by
**exactly one ULP** — one unit in the last place, the next representable double
(e.g. `0.12000000000000001` vs `0.12`). This is *not* a correctness defect: it
is the inherent last-bit difference between two correct evaluation orders of the
identical calculation, far below anything Prometheus can observe — the wire
format and Grafana both render `0.12` either way. The test pins this exactly
(every cell within 1 ULP, no more than the documented two cells diverging, none
by more than 1 ULP) rather than papering over it with a tolerance.

The native path's **experimental** maturity label is ClickHouse's
confidence signal, not cerberus's: the aggregate is gated by ClickHouse's
`allow_experimental_time_series_aggregate_functions` setting, and the label
mirrors that. The same native family covers the sibling range functions —
`increase`, `delta`, `deriv`, `predict_linear`, `irate`, `idelta`, `resets`
and the stale-resample and histogram shapes each lower to their own
`timeSeries*ToGrid` aggregate under their own registry feature
(`ts_grid_increase`, `ts_grid_delta`, …), auto-selected on the same
`>= 25.9` floor; `changes`, the vector-aggregate fold and the instant arm
are opt-in. The generated feature table in
[`clickhouse-optimizations.md`](clickhouse-optimizations.md) is the source
of truth for which is auto-selected.

### The decision rule

| Your situation                                                             | Use                                                                |
| -------------------------------------------------------------------------- | ------------------------------------------------------------------ |
| ClickHouse `>= 25.9`, default `auto`                                       | **Native** (auto-selected for you)                                 |
| Your ClickHouse is older than 25.9                                         | **Fan-out** (the only path)                                        |
| You need bit-for-bit-stable parity for a specific panel and want to pin it | **Pin fan-out** (omit `ts_grid_range` / set the legacy flag false) |

The native path is the default on a capable server; you only need to act to opt
*out* of it. To pin the fan-out, set `CERBERUS_CH_OPTIMIZATIONS` to an explicit
list that omits `ts_grid_range` (or set `CERBERUS_EXPERIMENTAL_TS_GRID_RANGE=false`).

Under `auto`, an eligible `rate(<counter>[<range>])` query_range
lowers to a `chplan.RangeWindowGridNative` node that emits the native aggregate; the
wrapping outer aggregate (`sum by (...)`) is byte-identical, so only the
windowed-rate subquery changes, and pinning the fan-out restores the
established, Prometheus-exact path. The full env-var contract and CH-version
constraint live in
[`operations.md`](operations.md#native-rate-timeseriesratetogrid--auto-enabled-on-259).

## Native histogram dashboard regression

`just native-histogram-dashboard-integration` executes the complete native
`histogram_quantile(sum by (...)(rate(...[5m])))` dashboard expression on real
ClickHouse. `just native-histogram-dashboard-floor-integration` runs the same
contract on the oldest supported server. Both run inside the required
`strict-scan` check on code-changing pull requests and release branches.

The fixture has 96 series, scales 3–20, 100–159 populated positive buckets per
sample, and 131 samples per series. Tests check instant results and all 121
anchors of a one-hour range at 30-second resolution against independently merged
bucket masses, including labels and timestamps. Each query must stay below
512 MiB of recorded peak memory under a separate 1 GiB server query cap.

A six-series selection uses default admission limits. The full fixture uses an
explicit test-only fold-work budget; it does not change production defaults or
the physical memory cap. Query duration is recorded but is not a latency gate.

## Query nesting depth

Native-histogram plans run under ClickHouse's older query analyzer
(`enable_analyzer=0`, stamped by the engine's native-histogram analyzer rule,
whatever `chOptimizations` selects) unless the new analyzer is faster on them
on every reachable node, or any reachable node runs 26.9 or newer, where the
new analyzer is mandatory. The new analyzer counts as faster on these builds
(`chopt.NativeHistogramAnalyzerFaster`):

| Release line   | Builds that run native-histogram plans under the new analyzer |
| -------------- | ------------------------------------------------------------- |
| 26.3           | 26.3.17.56 and later                                          |
| 26.4           | 26.4.5.143 and later                                          |
| 26.5           | 26.5.7.64 and later                                           |
| 26.6           | 26.6.8.7 and later                                            |
| 26.7           | 26.7.38.18 and later                                          |
| 26.8 and later | every build                                                   |

An earlier build of those lines, any build of another line below 26.8, and a
vendor build below 26.8 keep the stamp, so one node on such a build keeps it
for the whole fleet. The decision is taken from the fleet probe: a probe pass
that reaches every node on a faster build withholds the stamp, one reached
node on a slower build restores it, and a pass that misses a node leaves the
decision in force; from boot until the first pass that reads every node, the
plans keep the stamp. An engine whose settings rules are not wired, the chDB
test substrate among them, keeps the stamp.
The older analyzer re-walks a derived query's whole subtree for every derived-query
level above it, so a request's planning time grows with its nesting depth times
the size of the expressions beneath each level. Emitters keep nesting shallow:

- The native `histogram_quantile` and `histogram_quantiles` walk helpers
  (histogram fields, bucket walk, running counts, stop and value indexes,
  populated bounds) are bound once each as SELECT-scope aliases inside the
  SELECT that reads them — `tupleElement(tuple(<value> AS x, …, <body>), n)` —
  not projected by their own `SELECT *, <value> AS x FROM (…)` stages and not
  bound as lambda parameters over one-element arrays.
- In the native-histogram lowerings, a subexpression that one expression
  reads more than once is bound once. A binding is a lambda parameter in a
  lambda that already exists wherever one fits, and a new one-element
  `arrayMap((x, …) -> <body>, [<value>], …)[1]` binding only where its body
  reads no array column:
  - a merged bucket range binds its start and end together, and its length
    reads both bindings;
  - the counter-reset mask's per-pair lambda takes the pair's reconciled scale
    as an argument;
  - the merge budget guard binds each ladder's clamped width before squaring it.
- A native histogram's `rate` / `increase` window derives each per-series value
  in one SELECT and every later one reads it as a column: the
  boundary-extrapolation factor (`_hq_window_factor`), which Count, Sum,
  ZeroCount and both bucket ladders are multiplied by, and the kept rows with
  their coefficients (`_hq_win_kept_rows`), which every narrowed array comes
  from.
- A native-histogram trim (`</`, `>/`) computes the surviving zero count and
  bucket ladders in a SELECT below the recomputed Count and Sum, which read
  them as columns.
- The native `histogram_quantile` and `histogram_quantiles` read their input's
  histogram fields straight off the ARRAY JOIN materialization boundary's
  tuple when their output keys are input columns; otherwise an unpacking
  SELECT sits between the boundary and the quantile. `histogram_quantiles`
  computes every level in that same SELECT and expands the levels into rows
  through its own `ARRAY JOIN`.
- `histogram_quantiles` binds the phi-independent walk helpers once for all
  levels, and each level's stop index, running count and value index once per
  level under level-suffixed names, exactly as `histogram_quantile` binds its
  own.
- The PromQL sample projection returns a Project that already publishes
  `MetricName`, `Attributes`, `TimeUnix`, `Value` in order as is, instead of
  re-projecting it.

`TestEmit_HistogramQuantileNative_SingleSelectOverBoundary` and
`TestEmitHistogramQuantilesNative_SingleSelectOverBoundary` pin the native
quantiles' depth over their input,
`TestEmitHistogramQuantilesNative_BindsEachLevelsStopOnce` pins one binding of
each level's stop index, running count and value index, and
`TestEmit_HistogramQuantileNative_BindsWithoutLambdaCopies` pins that its
helpers are not lambda bindings. `TestExpHistogramRepeatedSubexpressionsRenderOnce`
and `TestNativeHistogramDashboardBindsRepeatedSubexpressions` pin one render of
each bound subexpression per binding scope.

## See also

- [`benchmarks.md`](benchmarks.md) — live before/after wins, scaling curves,
  micro-benchmarks, and end-to-end query latency, regenerated by
  `just bench-report`.
- [`engine.md`](engine.md) — the pipeline stages in depth: the IR algebra, the
  optimizer rule table, and the typed CH-native emitter.
- [`solver.md`](solver.md) — the sharded-pushdown solver reference: the
  eligibility signals (which queries route B), the slicing geometry, the
  execution/cursor model, and the failure/cancellation contract.
- [`test-strategy.md`](test-strategy.md) — the full test-layer map the perf
  lanes sit inside.
- [`operations.md`](operations.md) — runtime memory, admission control, and
  scaling contract; its
  [DATA-shard topology section](operations.md#clickhouse-cluster-data-shard-topology-distributed-engine-tables)
  covers the ClickHouse cluster data-PARTITION sense of "shard" (epic
  [#3074](https://github.com/tsouza/cerberus/issues/3074)) this document's
  fan-out "shard" is unrelated to, and this framework's own blind spot
  under it (see above).

---

For the rationale behind these choices — alternatives considered, incidents,
measurements — see [performance.background.md](performance.background.md).
