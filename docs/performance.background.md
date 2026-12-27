# Performance & optimization — background

This document collects the design rationale, rejected alternatives, incident
history, and measurements behind [`performance.md`](performance.md). It answers
"why is it built this way" rather than "what does it do" — nothing here is
required to operate cerberus or to extend its performance lanes correctly;
`performance.md` is self-sufficient for that.

Every wall-clock and memory figure below is a point-in-time measurement from a
benchmark run, recorded to explain a decision. The values a gate actually
enforces — the pinned thresholds and the committed baselines — live in
`performance.md` and in the baseline files it names; a threshold moves only on
a legitimate re-cut, never because a number here was re-measured.

## Why route A is not a scatter-gather frontend

Loki's query-frontend exists because object storage has no parallel scan — that
constraint doesn't transfer to CH, so route A stays the default rather than a
scatter-gather frontend.

## Why the real-ClickHouse memory sentinels (assurance layer 5) exist

Assurance layers 1-4 all profile structural proxies for cost — fan factor,
cardinality, scaling exponents — measured against chDB or in-process. None of
them runs a real ClickHouse server and reads back real per-query memory, which
is exactly the blind spot that let issue #2358 ship: a fix validated only by a
manual timing comparison on CI-fixture-scale data silently removed a CSE fold
the emitter relied on, and 6h8m later prod hit `MEMORY_LIMIT_EXCEEDED`
(issue #2364) — invisible to every layer above because the failure mode was
memory, not fan-out shape, and only appeared at real cardinality on a real
server. That is why layer 5 seeds each sentinel at the scale #2364's own
root-cause mechanisms need in order to engage, and reads peak per-query memory
back from a real server's `system.query_log`.

## Why the latency gate (assurance layer 6) exists, and measures what it does

Layers 1-4 measure structure, and layer 5 and the nightly sentinels bound peak
memory against committed ceilings. None compared a shape's CPU or memory with
the previous release before merge, and two slowdowns passed every pre-merge
lane: the range `topk by (le)` kept-rows form (#4885, about 3.6x the previous
release's ClickHouse CPU) and the bare-selector range `histogram_quantile`
(#4887, 7-14% more CPU). Both were found by a hand measurement.

- **ClickHouse CPU is the primary metric.** Shared CI runners move wall time
  by more than the changes the gate exists for; the user and system time
  ClickHouse charges a statement depends on the SQL and the data, not on the
  cerberus binary's layout or the runner's other tenants, and peak memory
  is what the per-query cap and the OOMs in this file act on. Wall time is
  reported for context only.
- **The baseline is built in the same job.** A committed latency number
  would be a number from another machine; building the previous release
  next to the head and running both against one server makes every
  comparison a same-host, same-data, same-moment one, and the baseline moves
  at each release cut without anyone regenerating it.
- **Interleaved, order-alternating pairs** follow ClickHouse's own CI and the
  measurement-bias result that setup order alone can produce effects larger
  than the change measured (Mytkowicz et al., ASPLOS 2009): each pair is
  adjacent in time, and each build goes first in as many pairs as the other.
- **Per-shape bootstrap thresholds with a floor and an unstable cut-off** are
  ClickHouse CI's decision rule: each shape carries its own noise in its own
  run, and a shape too noisy to judge is said to be so rather than judged.
  The floor is there for multiplicity: each threshold is a 99% bound, and in
  the calibration runs 0.62% of the judged observations passed their own,
  but a run judges thousands of metrics, so that rate alone would report
  dozens of unchanged shapes in every run.
- **Calibration runs compare main with itself.** A run against the previous
  release mixes noise with every real change since the release, and a floor
  set to cover those would hide the next real change of the same size. With
  the same build on both sides, every reported change is noise. Over such
  runs the floor that keeps every judged shape unchanged grows with the
  cut-off — a higher cut-off judges noisier shapes — so neither number can be
  read off on its own: judging nothing needs no floor, and judging everything
  needs the widest. The gate's own purpose fixes the trade: the cut-off is as
  high as it can go while the floor it needs stays below the smallest
  regression the gate is meant to catch. A regression of exactly that size
  is then caught about as often as the run's noise does not pull it back
  under the floor; larger ones are caught nearly always.
- **The query cache is off for the measured users, and the condition cache
  is emptied before every request.** The `result_cache` feature stamps
  `use_query_cache=1` on a fully closed window, and every fixture and
  sentinel window is closed: the timed requests would read the previous
  request's result and measure the cache. The condition cache would let a
  request skip the granules an earlier one ruled out, so a filter whose cost
  changed would be measured warm.
- **Sentinels run on stand-ins at the gate's scale.** The perf-nightly sample
  is an LFS object the pull-request checkout does not fetch, and the smoke
  scale is sized to engage memory mechanisms, not to fit a corpus of more
  than a thousand shapes into a merge lane's budget. The stand-ins keep each
  sentinel's selectors, labels and window, at a size where its request costs
  at most a few seconds of ClickHouse CPU. They live in the gate's one schema:
  a sentinel the nightly runs against the exporter's sorting key or renamed
  tables, or with a per-request setting, runs here as a plain request on the
  default tables, and the nightly keeps measuring the layout it exists for.
- **Fixtures are isolated by label, not by database.** Every fixture's seed
  lands in the one dataset under its own `gate_fixture` value, and its query
  selects that value, so each fixture reads its own seed as its round trip
  does, against the full schema and its indexes, with one server start per
  leg.

- **The gate fails against the merge base, and reports against the release.**
  Measured against v1.25.0, `main` itself was judged regressed on about 420
  to 470 shapes per ClickHouse line (runs 50469761382 and 50553680964,
  median CPU change +111% to +211%), many of them costs accepted for answer
  fixes. A gate failing on the release comparison would have failed every
  pull request until the next release cut. Against the merge base a pull
  request answers only for what it changes; the release comparison keeps
  the accumulated cost in view, and the drift screen catches a run of
  pull requests each under the bar. A third build costs about half again a
  leg's time, which the legs' 35-minute budget holds.
- **A shape whose work the head leaves alone does not fail the gate.**
  The gate counts only what ClickHouse spends, so the same statements under
  the same settings, on one server and one dataset, differ only by noise,
  and no bar over thousands of metrics keeps every noise out: #4968 failed on
  `logql/pipeline_keep_on_aggregation`, +11.5% CPU on 26.8 against a bar of
  9.8%, with SQL identical to its merge base's. The settings are compared
  with the text because a setting changes the cost of an unchanged text, and
  how each statement ended because one cut short costs what it had read by
  then, which its text does not say.
- **A refusal is noise only at ClickHouse's memory or time limit.** One
  statement can reach either on one run and not on the next. Any other error
  can be the head's own doing under an unchanged text: cerberus's SQL raises
  395 itself (`throwIf`), and a build that gives up on a statement is logged
  as 394, 735, 236 or 210 depending on how its connection closed, so the
  codes that pass are listed rather than the ones that fail. A refusal that
  changes its status always fails, because the status is cerberus's own
  answer. That holds even when noise is behind it, such as a shape out of
  memory on one build and out of time on the other.
- **A noisy shape is judged against its own noise bar.** Its bootstrap
  threshold understates how far its change moves from run to run: judged
  against the threshold and the floor alone, 75 of the calibration runs'
  shapes would be regressed or improved, in almost every report, so a
  required gate would fail most pull requests on noise. Reporting every
  noisy shape unstable instead would let a real regression on 50.7% of the
  CPU observations through at any size. The noisy bar takes the largest of
  the run's threshold scaled by the largest ratio the calibration saw (2.0),
  and the shape's largest calibration change scaled by a margin. Neither
  part is enough alone: the shape's largest change times any margin up to
  2.5 still leaves 26 false positives when each run is judged by bars the
  other 19 runs give, because a run whose own threshold flags the shape as
  noisy can swing past everything that shape did before; the scaled
  threshold alone leaves a shape whose noise the run underestimates. With
  both, each run held out of the bars and the scale shows one false
  positive at margins 1 to 1.5 and none from 2. Holding the run out is the
  check that matters: in-sample, a shape's bar is never below its own
  largest change, so any margin of at least 1 trivially shows no false
  positive, and only a run the bars never saw shows what a pull request
  will see. The price is the 822 CPU shape metrics that do not catch +50%
  in nine of ten runs, which `latency-gate-power.md` names.
- **An accepted cost is a label, not a second account's review.** The
  repository has one maintainer account, and agents act through its token,
  so no GitHub identity separates the maintainer's decision from an agent's.
  A second account was considered and dropped: it would exist only to sign
  these approvals, and GitHub refuses a pull request author's own review, so
  the one account cannot approve its own pull requests either. The
  `perf-accepted` label plus the body naming each shape keeps the decision
  explicit and per shape, and the rule that agents never apply the label on
  their own keeps it the maintainer's. Storing nothing in the tree keeps
  invariant 7: the acceptance lives in the label, the pull request body and
  the release's Known costs, and the next release cut makes the
  accepted cost the new baseline.
- **Drift is screened as Apache Otava screens it.** MongoDB's move from
  threshold alerts to E-Divisive change-point detection over the commit
  history raised useful notifications from 1% to 67% (Daly et al., ICPE
  2020), and Otava (formerly DataStax Hunter) replaced E-Divisive's
  permutation test with Welch's t-test, which is deterministic and fast
  enough for thousands of series per run. The series value is each shape's
  change against the previous release, a paired measure that a slower or
  faster runner moves for both builds alike, which an absolute CPU time is
  not; a release cut changes that base, so the screen starts again from it.
  The p-value a split needs is divided by the number of series, because one
  screen tests thousands of them. The 20 calibration runs, read as a series,
  show no step at all; a 12% step injected into one of their CPU series is
  reported at the commit it was injected at.

## Why planning is bounded per phase, and only on 26.7 and later

The latency gate judges a statement's total CPU, so it says that a shape got
dearer and not that ClickHouse now spends the difference planning it. #4927
was such a change: the dashboard's instant statement grew to 73.7 KB, and
analysis alone was about three quarters of its 640 ms.

- **What the events cover.** ClickHouse 26.7.1 is the first release that has
  the four events; 26.3 and 26.6 have none of them. Those two carry only
  `QueryPlanOptimizeMicroseconds`, which is left out: it also counts building
  the sets of `IN` subqueries, and it does not move with the size of the
  analysed tree (21 ms before #4938 and 23 ms after). So analysis, the phase
  that regressed, cannot be seen on the 26.3 floor from the query log.
- **The events are wall time, and analysis runs scalar subqueries.** A range
  panel's fan-out guards execute inside `QueryAnalysisMicroseconds`, which is
  why the 96-series range panel shows about 480 ms where the six-series one,
  with the same tree, shows about 190 ms. The instant panels carry no such
  share, and they catch an analysis regression best.
- **The analyzer has to be on.** Under `enable_analyzer = 0` only the parse
  event is recorded. A phase with no time therefore fails the check instead of
  passing under its ceiling, so a statement that starts to be stamped with
  the older analyzer is noticed.
- **The lowest of three requests.** The first request is cold, and the third
  or fourth compiles its expressions, which adds 200 ms or more to plan and
  pipeline building. Contention only adds time as well, so the lowest is the
  statement's own cost.
- **The first ceilings come from `main`, not from the previous release.**
  v1.25.0 spends about 280 ms analysing the instant panel, `main` before
  #4938 about 480 ms and after it about 75 ms. A ceiling of twice v1.25.0's
  time would let the #4927 cost back in.
- **Real requests, not `EXPLAIN PIPELINE`.** Under `EXPLAIN` the pipeline
  event stays at zero.

## Why a nightly calibration takes several rounds on several runners

A nightly ceiling used to be the max-of-5 of a single calibration run times the
sentinel's headroom. On ClickHouse 26.9, `label_values_matcher_stock_key_renamed`
calibrated at 24,632,333 bytes (ceiling 29,558,799), and the next two gating
runs measured 30,693,646 and 30,301,384. A second calibration landed at
26,550,752 (ceiling 31,860,902), and a later gating run measured 32,643,773.
Across fifteen gating runs of unchanged code its max-of-5 spanned 25.9M-32.6M
bytes, a 1.26x range; the 1.20x headroom it then had covers rounds whose
highest is at most 1/(2-1.20) = 1.25x their lowest. Its twin
`label_values_matcher_stock_key`, measured seconds apart on the same server
over the same data, did not move with it. Over 81 gating runs (4dd9a1701 to
be7f7bb58, commits that left these statements' peak in place) the renamed
sentinel's max-of-5 spanned up to 1.343x on 26.8 (24.55M-32.97M) and 1.331x
on 26.9, so its headroom is now 1.40x: that clears the widest spread with
about 4% to spare, and a calibration's spread check accepts rounds whose
highest is up to 1/(2-1.40) = 1.67x their lowest. The twin's spread, at most
1.172x, would fit inside 1.20x; it carries 1.40x too because both sentinels
share `labelValuesBaselineHeadroom`. The PREWHERE split these sentinels exist
for measured 35.8M-45.3M against 25.85M-25.98M unsplit on the same local
server, at least 1.38x, so a 1.40x headroom reaches past the low end of that
step and the memory ceiling is a backstop for other growth. What catches the
split is the statement check: the dispatched statement must carry no
explicit `PREWHERE` on a line where `move_to_prewhere` resolves in. A gating
run above 1.40x is a finding to investigate, not noise to absorb.

Locally the spread is per query. On a local 26.9 server limited to four CPUs, five
fresh containers gave round maxima of 22.4M-26.2M, and the five repeats inside
one container ranged as widely as 22.5M-26.2M over the same part. The statement
runs on five threads (`peak_threads_usage`), and its peak `memory_usage` is the
sum of whichever per-stream buffers are live at the same moment, so it depends
on how the threads interleave. Under `max_threads=1` the same statement
measured 10.7M-10.9M on most repeats and 12.2M-13.0M on the rest. The part
layout of the freshly loaded tables — the first candidate, since a background
merge racing the measurement would differ between runs — was the same in every
container and every copy measured: one active part, 112-113 selected marks, no
merge in flight. Precise memory accounting (`max_untracked_memory=1`) raised
the readings by about 4M and left the spread in place, so the per-thread
tracking granularity is not the source either. The single-thread outliers
were not traced further.

On CI the spread is wider than locally (1.26x across gating runs against about
1.17x across local containers), and both calibration runs that set this
sentinel's bounds sat at the bottom of the gating distribution — one of them
calibrated every sentinel, so it ran the same corpus order a gating run does.
Part of the CI spread comes with the runner or the run rather than the query:
five passes on one local 26.9 server over the whole corpus measured this
sentinel at 28.1M-29.5M, a 1.05x range, where separate CI runs spread 1.26x.
Rounds taken inside one run do not sample that part, so a calibration takes
its rounds on several runners. The rounds still sample the per-query part,
the 22.5M-26.2M a sentinel's repeats spread over on one server, so a runner's
highest round is less likely to sit low than a single max-of-5. Each round
is a whole pass over the corpus, so a sentinel's rounds run in the corpus
order its gating runs do; passes after the first run on a server the earlier
passes have warmed, which a gating run never measures.

The runner count, `nightlyCalibrationRunners`, is four. A runner is in the low
tail when a ceiling anchored on its highest round is one an ordinary run of
the same code crosses: for this sentinel, a max-of-5 below the highest
measured run (32,643,773) divided by the 1.20 headroom it had when this was
measured, about 27.2M. Five of the seventeen 26.9 runs measured — the two calibrations and three of the
fifteen gating runs — landed there, a rate of 5/17, about 0.29. Under 1.40
the same line sits at about 23.3M, below every 26.9 run measured, so the
figures that follow are the ones the runner count was chosen against. The committed
max-of-N is the highest round of any runner, so it is set by the low tail only
when every runner lands there: on independent runners that is 0.29 for one,
0.087 for two, 0.025 for three and 0.0075 for four, the first count under one
calibration in a hundred. The rate is an upper estimate for a runner's
highest round, which is the highest of five passes rather than one, and a
rough one from seventeen draws. A fifth runner would take that to 0.002 for
a quarter more legs on every server of the matrix, each about an hour of
runner time.

The arithmetic assumes the runners land independently, and the legs of one
dispatch are not fully independent: they run the same commit within the same
minutes, on the same runner image and under the same time-of-day load. Both
single-run calibrations landed low while three of fifteen gating runs did,
which a factor shared by one dispatch would explain as well as chance (0.087).
Whatever part of the low tail is shared by a dispatch, its legs do not
sample, and four runners guard against it less than the figures above say.
The spread check is what limits the damage in that case: a dispatch whose
legs all land low commits a ceiling the next ordinary run can cross, but it
does so only when the rounds' own spread fits inside the margin. More runners
also widen the measured spread, which raises the chance the check refuses;
for `label_values_matcher_stock_key_renamed` on 26.9 the spread measured
across gating runs exceeded the margin of the 1.20x headroom it then had, so
a calibration was more likely to refuse it than to commit a low ceiling, and
its headroom was raised to 1.40x, whose margin covers that spread (#4151).

A max-of-5 is one draw from that distribution, and a ceiling anchored on one
draw is anchored on wherever that draw landed. The highest of several rounds
cannot be set by a low-tail round, the highest across several runners cannot
be set by a low-tail runner, and the spread between all of the rounds is a
measurement of the noise the headroom has to cover — including the run-to-run
part no single runner sees. Measuring with one thread
would narrow the spread without removing it, measure a pipeline no deployment
runs, and move every committed bound at once.

The spread check refuses rather than widens. Widening a ceiling to absorb the
measured noise would keep the calibration green while the sentinel loses the
regression its headroom was chosen to catch; refusing puts that choice back on
the headroom constant, where the regression size it guards is recorded. The
check is a rule, not a statistical bound: twenty rounds do not bound how far
the next run lands above the highest of them. Near the boundary its outcome is
itself random, which is why a refusal is resolved in the headroom: dispatching
calibrations until one passes would select the rounds that understate the
noise. A refusal leaves the sentinel's committed bound in place and still
writes every other sentinel's new bound, so it does not cost the rest of the
server's calibration.

## Why `fan_factor` is nullable

Before issue #1519, the stages the profiler's per-subquery `count()`
decomposition cannot descend into silently flattened to `fan_factor = 1.00` —
the profiler reported "no fan-out" on exactly the constructs it exists to
catch. Making `profile.Record.FanFactor` a `*float64` that is nil whenever
`UncountableLevels` is nonzero replaces that fabricated `1.00` with an honest
"unmeasured", which the ratchet can then treat as a state to hold rather than
as a passing measurement.

## Why `auto` selects the native rate path despite its experimental label

The native `timeSeriesRateToGrid` path was validated on production data
against a real (non-chDB) server with
`allow_experimental_time_series_aggregate_functions` enforced and found
result-correct at flat memory — for `rate` it is in fact *more* correct than
the fan-out, which carries a known extrapolation bug. That is why the
auto-picker selects it on `>= 25.9` rather than leaving it opt-in, and why the
maturity label stays: the setting is ClickHouse's confidence signal, not a
statement about cerberus's own verification.

## Why the rate-range fan-out ships as the default

The `arrayJoin` fan-out that [`performance.md`](performance.md) describes for
`sum(rate(metric[5m]))` as a `query_range` (e.g. 1h @ 15s = **240 anchors**)
over the OTel-CH counter table is the one metrics shape route A cannot fold
flat — `rate` needs the per-window sample pairs, so the RangeLWR collapse
doesn't apply (see the
[`range query (240 steps)` note in benchmarks.md](benchmarks.md#end-to-end-the-query_range-path)).
That fan-out *looks* like the expensive part, and every instinct says to
attack the data movement. The alternatives don't win at realistic scale; this
section is the rationale for why the fan-out is the right default.

The numbers below come from real ClickHouse 24.8, 8-core (a bench host at the
supported deployment floor of CH 24.8) — not chDB; the benchmarks.md curves run
in-process chDB, these are prod CH.

### The bottleneck is the extrapolation arithmetic, not the scan

The single load-bearing fact: the bare table scan is **14 ms**, fully
page-cached. The wall is **~98% per-anchor Prometheus-extrapolation
arithmetic** — `extrapolatedRate` evaluated once per `(series, anchor)` window.
It is compute, not data movement. The route-A fan-out scale curve:

| samples | wall  | peak mem |
| ------- | ----- | -------- |
| 100k    | 0.45s | —        |
| 300k    | 0.57s | 0.76 GiB |
| 500k    | 0.79s | —        |
| 1M      | 1.5s  | —        |
| 5M      | 7.6s  | 5.47 GiB |

The realistic-scale reading is the decision: **a normal 1h panel
(~1000 series × 15s ≈ 200–500k samples) is already sub-second on what we
ship.** 5M samples is **5000 fully-sampled series** — a high-cardinality stress
case, not a panel anyone draws. At realistic scale the fan-out is already
Prometheus-class, and the extrapolation-arithmetic floor (~1.7–2s at high
cardinality) — *not* the data movement — is what every alternative has to beat.
None do.

### Why the alternatives don't win on wall time

Each row is an alternative to the fan-out, with the numbers that decide it. The
common thread: every one of them optimizes data movement (memory or
cardinality), while the irreducible cost at realistic scale is the per-anchor
extrapolation arithmetic — so none of them moves the wall-time floor.

| alternative                            | what it does                                                        | result                                                                             | why it doesn't win on wall                                                                                                                                                                                                                                                                                      |
| -------------------------------------- | ------------------------------------------------------------------- | ---------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Anchor-grid **sharding** (route B)     | K parallel shards over disjoint anchor sub-grids                    | **+8% slower** AND **8× scan amplification** (40M vs 5M `read_rows`)               | the 5m lookback straddles shards, so every shard re-scans the whole table. Sharding is a MEMORY mechanism — it divides the per-statement peak so the unbounded class clears the cap; it is not a wall-time optimization, which is exactly why route B is reserved for that class and route A stays the default. |
| **ASOF JOIN** boundary lookup          | window-function enrichment instead of `arrayJoin`                   | cardinality down (fan_factor **5.83 → 1.0**) but wall **6.31s → 36.90s** worse     | ASOF + window enrichment is far slower than `arrayJoin` + `GROUP BY`, and the cardinality ratchet is blind to wall so it wouldn't catch the regression.                                                                                                                                                         |
| **MV substitution / downsampling**     | rollup the 14 ms scan                                               | attacks the wrong axis; also lossy                                                 | breaks exact parity; the default schema ships no rollups, so a `MVSubstitution` rule would be a guaranteed no-op (the optimizer carries no such rule).                                                                                                                                                          |
| **Naive single-pass array**            | per-anchor `arrayCount` / `arrayFirstIndex` over a per-series array | **6.9s**                                                                           | per-anchor LINEAR rescans — same `O(n × windows)` class as the fan-out; cuts memory ~5× but not wall.                                                                                                                                                                                                           |
| **`arrayReduceInRanges`** segment-tree | range-aggregate the per-series sample array                         | dominated                                                                          | cannot produce the reset-adjusted increase — counter resets are a global per-series property needing the cumulative prefix-sum, which a segment-tree doesn't carry.                                                                                                                                             |
| **B2 prefix-sum / two-pointer**        | the asymptotically-optimal single pass, byte-exact parity           | loses at realistic scale, wins only past ~1M (crossover **~1M**)                   | the optimal algorithm is the wrong *default* because the extrapolation arithmetic is the floor, not the data movement it optimizes. See below.                                                                                                                                                                  |

The B2 prefix-sum / two-pointer deserves the detail, because it is the
*asymptotically optimal* answer and it still loses as a default:

| samples | B2 (optimal single-pass) | fan-out (shipped) | verdict                         |
| ------- | ------------------------ | ----------------- | ------------------------------- |
| 300k    | 1.69s / 2.2 GiB          | 0.57s / 0.76 GiB  | fan-out **3× faster**           |
| 5M      | 3.75s / 1.23 GiB         | 7.58s / 5.47 GiB  | B2 **2× faster, 4.4× less mem** |

The crossover sits near **1M samples** — above realistic panel scale. B2 wins
only in the high-cardinality stress regime, and it wins on *memory* and *wall*
there because it stops materializing the pair set. But at the scale real panels
run, the extrapolation-arithmetic floor dominates the data movement B2
optimizes, so the optimal algorithm is **3× slower** than the fan-out it was
meant to replace.

### Why the fan-out is the default

At realistic scale it is already Prometheus-class, and every alternative
**loses at realistic scale** because they all optimize data movement while the
irreducible cost is the per-anchor extrapolation arithmetic. Sharding and ASOF
and single-pass each cut memory or cardinality — the axes the cardinality
ratchet watches — but pay for it in wall, and wall is the axis the user feels.
(Sharding's memory win is still the right tool for the unbounded class, which is
why route B exists for it — but it is a memory mechanism, not a wall-time one,
so it is not the default for the bounded majority.) The fan-out is the right
default until the arithmetic floor itself moves.

> Every wall/memory number in this section is **prose** — a real benchmark
> run, hand-transcribed into this file, with no CI gate keeping it honest.
> That gap is exactly what let #2358 ship unnoticed: a real-CH fix validated
> only by a manual timing comparison at CI-fixture scale, with nothing
> re-measuring memory at realistic cardinality, silently regressed peak
> memory 6h8m later (#2364). `test/perf/smoke` (the assurance framework's
> [layer 5](performance.md#how-fast-is-kept-fast--the-assurance-framework),
> in the required `strict-scan` job) closes that specific gap for the
> incident's own three
> mechanisms: it is a live, per-PR ClickHouse memory measurement, not a
> point-in-time table like the ones above.

## The lesson: confirm which axis dominates before building the alternative

The bottleneck for rate-range is the **per-anchor extrapolation arithmetic
(irreducible)**, not data movement. So data-movement optimizations
(sharding / ASOF / MV / single-pass) don't help at realistic scale — and
realistic scale is already fast. When an optimization targets memory or
cardinality but the user-felt cost is wall, confirm which axis actually
dominates *before* building the alternative: here, four of them were built
before the 14 ms scan vs ~98%-arithmetic split was measured.

## Why the native quantile keeps its nesting shallow

The dense native-histogram dashboard (`histogram_quantile(0.50, sum by
(cerberus_ql)(rate(cerberus_queries_duration_exp_hist[5m])))` over the
96-series, scales 3–20 fixture of the dashboard regression) spent almost all of
an instant request in ClickHouse planning: `EXPLAIN PLAN` alone took about as
long as the full request, and `EXPLAIN AST` (parsing only) took tens of
milliseconds, so the cost sat in analysis. A CPU profile of `EXPLAIN PLAN` on
24.8 and 26.6 was dominated by nested `InterpreterSelectQuery` construction,
`JoinedTables::resolveTables` → `getSampleBlock` of each derived query, AST
cloning and `ExpressionAnalyzer` actions building — the older analyzer
re-analyzing inner derived queries once per level above them.

Wrapping the quantile's input in trivial `SELECT * FROM (…)` levels made this
visible: each wrapper added roughly a quarter of the wrapped subtree's own
planning time, independent of what the wrapper computed. Shrinking a
mid-tree expression by about 1 KB (binding one squared width once) moved
planning by 5–8%, so the cost scales with expression size times the number of
levels above it. The emitted statement was 22 derived-query levels deep for the
instant query; six of them were single-column `SELECT *, <helper> AS x`
stages of the quantile walk, sitting above the whole folded-histogram subtree.

Binding those helpers as lambda parameters inside one SELECT, reading the
fields off the materialization boundary's tuple, and not re-projecting an
identity sample Project removed eight levels over that subtree. Median / min
over seven interleaved rounds, the same SQL and the settings cerberus stamps,
on memory-capped `clickhouse-server:24.8-alpine` (24.8.14.39) and
`26.6-alpine` (26.6.8.7) containers under a loaded host:

| Build   | Query     | Planning before (ms)   | Planning after (ms)   | Total before (ms)   | Total after (ms)   |
| ------- | --------- | ---------------------- | --------------------- | ------------------- | ------------------ |
| 24.8    | instant   | 5480 / 4084            | 2193 / 1910           | 6099 / 3849         | 2486 / 1966        |
| 24.8    | range     | 9543 / 6944            | 4887 / 3649           | 14737 / 11526       | 10201 / 7601       |
| 26.6    | instant   | 5443 / 4292            | 2192 / 1857           | 5618 / 4826         | 2351 / 2180        |
| 26.6    | range     | 9655 / 7476            | 4924 / 3397           | 15966 / 12065       | 12520 / 9157       |

Range "planning" includes the fan-out and fold budget guards' scalar
subqueries, which the older analyzer executes during analysis. Peak memory did
not rise (24.8 range 403 → 379 MiB, 26.6 range 350 → 340 MiB), and every
group, anchor and value was byte-identical before and after on both builds,
including a computed-`scalar()` phi and a three-level `histogram_quantiles`.

Two levers were rejected. More materialization boundaries add levels and
raised planning cost. The newer analyzer planned the let-bound statement
faster on 26.6 (about 2.1 s against 3.2 s) but took over 40 s on 24.8, and
the engine's native-histogram analyzer rule records why its execution cost
on this shape is worse even on 26.x at production cardinality — so the
analyzer choice stays as it is and the fix is in the emitted structure.

## Why repeated native-histogram subexpressions are bound where they are

A subexpression one expression reads more than once is bound because the
emitter prints the plan's expression DAG as a tree: every extra read is another
printed copy for the older analyzer to walk, once per derived-query level above
it. A new one-element binding goes only where its body reads no array column,
because a ClickHouse lambda copies every array column its body reads once per
element of the array it maps over.

After the quantile's own levels were removed, the same dashboard's SQL still
repeated large subexpressions inside single expressions: the merged bucket
range's end (an `arrayMax` over a per-row `arrayMap`) sixteen times, the reset
pair's reconciled scale `least(_hq_scales[ra], _hq_scales[rb])` eighteen times,
and the budget guard's clamped width twice per ladder. Each copy sits under up
to ten derived-query levels, and the older analyzer walks it at every one.

The first attempt bound each repeat, and the row scale ratio
`bitShiftLeft(toInt64(1), …)` too, with its own one-element `arrayMap`. That
cut the SQL by about 8% but raised the range query's execution CPU by 3–7% on
both builds. A lambda copies every array column its body reads once per
element, so each new binding whose body read a bucket ladder or a per-series
`Array(Array)` column added one more copy of it per row or per pair. The worst
case was the across-series merge's per-target slice picker, where a binding
around `arraySlice(arr, …)` copied the row's bucket array once per row and
target. Removing the array-reading bindings one at a time moved the CPU part
of the way back for each of them.

The shipped shape adds no copy of a bucket ladder or of an `Array(Array)`
column:

- the merged end joins the start in the binding that already existed, as a
  second lambda parameter;
- the pair scale is one more argument of the pair lambda, computed by a small
  lambda whose only array read is the flat `_hq_scales` list, copied once per
  pair;
- the guard's width binding reads only the width.

The row scale ratio stays inline. Binding it per dense row contribution, around
a per-target lambda whose body reads no array column, still measured about 2%
more range execution CPU on 26.6 than leaving it inline. That comparison ran on
one build, on a loaded host, over seven interleaved rounds. Binding it in the per-target
picker would copy the bucket array per target. With the pair scale bound, each
reset-mask ratio is a short `bitShiftLeft(toInt64(1), _hq_scales[rb] - rps)`.

Measured on the #3641 dense fixture with the same SQL and settings cerberus
stamps, seven interleaved rounds on memory-capped (4 GiB, 2 CPU)
`clickhouse-server:24.8.14.39-alpine` and `26.6.8.7-alpine` containers. The
host load average was 35–50, so the table reports ClickHouse's own
`UserTimeMicroseconds` (median / min, ms), which is steadier under contention
than wall time. The instant statement shrank from 36,047 to 34,040 bytes and
the range statement from 40,406 to 38,399.

| Build | Query   | Planning CPU before | Planning CPU after | Total CPU before | Total CPU after |
| ----- | ------- | ------------------- | ------------------ | ---------------- | --------------- |
| 24.8  | instant | 3533 / 3474         | 3351 / 3292        | 3726 / 3678      | 3516 / 3476     |
| 24.8  | range   | 7110 / 6925         | 6766 / 6658        | 20025 / 19750    | 19414 / 19255   |
| 26.6  | instant | 3648 / 3577         | 3423 / 3366        | 3779 / 3572      | 3572 / 3512     |
| 26.6  | range   | 6977 / 6849         | 6830 / 6555        | 19768 / 19280    | 19426 / 18623   |

Peak memory did not rise: 24.8 instant 60 → 56 MiB and range 379 → 379 MiB,
26.6 instant 41 → 39 MiB and range 340 → 339 MiB.

Every group, anchor and value of the instant and 121-anchor range answers was
byte-identical before and after on both builds.

## Why the native quantile binds its helpers as aliases, not lambdas

The single SELECT that holds the native quantile walk first bound its helpers
as lambda parameters over one-element arrays,
`arrayMap((x, …) -> <body>, [<value>], …)[1]`, five lambdas deep. That cut
planning depth but raised peak execution memory. ClickHouse copies each bound
value into the one-element array it maps over, and it copies every column a
lambda body captures once per element of that array. Each level's body read the
histogram's bucket arrays and the walk arrays bound above it, so every row's
bucket ladder was copied again at every level. The nightly
`classic_native_histogram_derived` sentinel's max-of-5 peak `memory_usage` rose
from about 596 MB to 714–753 MB on ClickHouse 25.9, 94–99.6% of its committed
ceiling. The other nightly sentinels did not move.

Binding the same helpers as SELECT-scope aliases evaluates each value once per
row with no copy. A tuple carries the declarations, and `tupleElement` returns
the body. The depth over the folded-histogram input stays the same.

`WITH <value> AS <name>` is not an option here. Under the older analyzer a
`WITH` alias is propagated into every subquery of its SELECT, where field
aliases such as `Count` shadow the input's own columns and break the inner
scans. Publishing the helpers as ordinary select-list columns would change the
quantile's output columns.

The sentinel's exact statement, measured on held containers with the nightly
data and the settings cerberus stamps (`use_query_condition_cache=0` where the
build has it). Seven interleaved rounds give max / min peak `memory_usage` and
median / min `EXPLAIN PLAN` wall time:

| Build | Shape                      | Peak memory (MB) | Planning (ms) |
| ----- | -------------------------- | ---------------- | ------------- |
| 25.9  | derived-query stages       | 578 / 555        | 504 / 470     |
| 25.9  | lambda bindings            | 744 / 723        | 233 / 211     |
| 25.9  | alias bindings             | 606 / 586        | 300 / 285     |
| 24.8  | lambda bindings            | 763 / 734        | 223 / 199     |
| 24.8  | alias bindings             | 623 / 595        | 316 / 271     |

The aliases cost the sentinel tens of milliseconds of planning, because the
older analyzer substitutes an alias's expression at each read. On the dense
native-histogram dashboard that the depth work was measured on, the difference
stays within run-to-run noise. Median / min ms, seven interleaved rounds,
memory-capped (4 GiB, 2 CPU) containers:

| Build | Query   | Planning, lambdas | Planning, aliases | Total, lambdas | Total, aliases |
| ----- | ------- | ----------------- | ----------------- | -------------- | -------------- |
| 24.8  | instant | 2966 / 2778       | 2933 / 2764       | 2996 / 2911    | 3065 / 2952    |
| 24.8  | range   | 5720 / 5316       | 5866 / 5797       | 12401 / 11919  | 12313 / 11734  |
| 26.6  | instant | 2673 / 2467       | 2643 / 2268       | 2861 / 2424    | 2815 / 2685    |
| 26.6  | range   | 4338 / 3469       | 4272 / 3861       | 10679 / 9596   | 10690 / 9186   |

The dashboard's peak memory did not move, since its folded-state boundary
dominates it. Every answer stayed the same: the sentinel's row hash on both
builds, and the dashboard's instant, range, computed-`scalar()`-phi and
three-level `histogram_quantiles` responses on both builds.

Flattening the nested tuples into one tuple measured the same, so each binding
scope keeps its own tuple.

The classic quantile's computed-phi target keeps its one-element lambda
binding. That binding exists to evaluate a correlated scalar lookup outside the
rank-search lambda. An alias would put the lookup back inside the lambda body,
because the older analyzer substitutes alias expressions where they are read.

## Why the plural native quantile is a native-histogram analyzer plan

`histogram_quantiles` over a native histogram once planned for half a minute or
more on the older builds, against under two seconds for the single-phi
`histogram_quantile` over the same input. The plural statement was longer, since
it rendered each level's rank walk inline at every use. Length was not the cause.
The plural plan reached ClickHouse under the new analyzer.

The plan-shape walk identified a native-histogram plan by its
`HistogramQuantileNative` node, and `HistogramQuantilesNative.Children()` is the
folded input, not the singular node it carries. Over a scale-carrying fan-out the
plan was marked anyway. Over an aggregate of `rate()` it was not, so the statement
ran with the server's default analyzer and without the exp-histogram two-level
threshold. The new analyzer resolves the nested lambda and array expressions of a
native quantile walk at a cost that grows sharply with their nesting. The older
analyzer plans the same text in seconds. Replaying the unchanged plural text with
the older analyzer on 24.8 planned in 3.6 s instead of 70 s.

The plural quantile is therefore recognised as a native-histogram node in its
own right. Its SQL also takes the singular quantile's shape. Each level binds its
stop index, running count and value index once as SELECT-scope aliases. When the
output keys are input columns, one SELECT over the folded-input boundary reads
the histogram fields and expands the levels through its own `ARRAY JOIN`. That
takes the dashboard statement from 51,749 to 41,779 bytes; the single-phi one is
34,303.

The dashboard's exact dispatched statements, replayed on memory-capped (4 GiB,
2 CPU) containers with the settings cerberus stamps (`use_query_condition_cache=0`
where the build has it), seven interleaved rounds. Planning is `EXPLAIN PLAN`
wall time. "Before" is the old plural as dispatched. "Settings only" is the old
plural text under the corrected settings. "After" is the current plural.
Median / min ms, and max peak `memory_usage` in MB:

| Build | Query   | Statement     | Planning      | Total         | Peak memory |
| ----- | ------- | ------------- | ------------- | ------------- | ----------- |
| 24.8  | instant | single-phi    | 1574 / 1454   | 1419 / 1329   | 59          |
| 24.8  | instant | before        | 38613 / 29148 | 33090 / 29362 | 42          |
| 24.8  | instant | settings only | 1852 / 1730   | 1791 / 1743   | 84          |
| 24.8  | instant | after         | 1641 / 1512   | 1686 / 1486   | 71          |
| 24.8  | range   | single-phi    | 3024 / 2814   | 6625 / 6196   | 397         |
| 24.8  | range   | before        | 39465 / 35577 | 50406 / 45139 | 364         |
| 24.8  | range   | settings only | 3705 / 3288   | 13974 / 13439 | 410         |
| 24.8  | range   | after         | 3385 / 3099   | 7030 / 6712   | 406         |
| 25.9  | instant | single-phi    | 1830 / 1442   | 1822 / 1516   | 62          |
| 25.9  | instant | before        | 63699 / 48391 | 54099 / 47718 | 49          |
| 25.9  | instant | settings only | 1848 / 1779   | 1952 / 1838   | 85          |
| 25.9  | instant | after         | 1892 / 1606   | 1757 / 1617   | 71          |
| 25.9  | range   | single-phi    | 3000 / 2793   | 6449 / 5736   | 399         |
| 25.9  | range   | before        | 68756 / 54423 | 87794 / 68080 | 375         |
| 25.9  | range   | settings only | 3974 / 3506   | 17845 / 14210 | 411         |
| 25.9  | range   | after         | 4688 / 3591   | 8141 / 6128   | 406         |
| 26.6  | instant | single-phi    | 1594 / 1290   | 1957 / 1634   | 44          |
| 26.6  | instant | before        | 2548 / 1623   | 2568 / 1711   | 43          |
| 26.6  | instant | settings only | 2029 / 1606   | 2114 / 1700   | 43          |
| 26.6  | instant | after         | 1817 / 1419   | 2073 / 1491   | 45          |
| 26.6  | range   | single-phi    | 3587 / 2870   | 9094 / 6734   | 356         |
| 26.6  | range   | before        | 2912 / 2245   | 16158 / 13298 | 350         |
| 26.6  | range   | settings only | 3839 / 3229   | 17705 / 14757 | 361         |
| 26.6  | range   | after         | 3505 / 3104   | 9496 / 7568   | 361         |

The settings alone remove the planning cost. The shared-boundary SQL halves the
range query's total time, and it brings peak memory back from the settings-only
level to the single-phi statement's level. On 26.6 the range plan moves from the
new analyzer to the older one and plans about 0.6 s longer, still level with the
single-phi statement, while its total time drops by 40%. The sorted-row hash of
the plural answer is the same before and after on all three builds, for both
the instant and the range query.

On the nightly data the `native_histogram_quantiles_rate` sentinel's statement
planned for about 110 s before and about 3.4 s after on 25.9, against about
2.5 s for its single-phi peer. Its peak memory stayed in the peer's range.
Planning time, not memory, is what regressed, so the sentinel bounds planning
against the peer. Wall time on a shared runner varies by several times between
runs, while the ratio of two statements planned back to back on the same server
does not. The 4x bound leaves room for the plural statement's extra levels and
for noise, and it sits an order of magnitude below the regressed plan.

The planning prong times `EXPLAIN PIPELINE`, not `EXPLAIN PLAN`. Under the
analyzer, `EXPLAIN PLAN` of the plural statement spends its time rendering the
plan, not building it. On the nightly data with the stamp withheld,
`EXPLAIN PLAN` of the plural statement took 20–27 s on 26.8 and 25–26 s on
26.9, and failed with `MEMORY_LIMIT_EXCEEDED` (it asked for 8 GiB against the
1 GiB cap) on 26.8, 26.9 and 26.10, while the statement itself executed in
about 5 s. `EXPLAIN PIPELINE` analyses the statement and builds both the plan
and the pipeline without rendering the plan's steps; it took 0.7–1.8 s for the
plural statement and 0.5–1.4 s for its peer on 26.8. Minimum-of-three ratios
on the nightly data:

| Server  | Stamp    | Plural  | Peer    | Ratio |
| ------- | -------- | ------- | ------- | ----- |
| 24.8    | applied  | 1.58 s  | 1.38 s  | 1.15x |
| 25.9    | applied  | 1.50 s  | 1.35 s  | 1.11x |
| 26.8    | withheld | 1.36 s  | 1.23 s  | 1.11x |
| 26.8    | withheld | 0.68 s  | 0.46 s  | 1.46x |
| 26.8    | applied  | 1.57 s  | 1.22 s  | 1.29x |
| 26.9    | withheld | 1.70 s  | 1.25 s  | 1.35x |
| 26.10   | withheld | 0.66 s  | 0.40 s  | 1.66x |

With the analyzer hazard blind to the plural node on 25.9 (the self-check's
`plural-native-quantile-analyzer-hazard-lost` mutation), `EXPLAIN PIPELINE` of
the plural statement took 93.3 s against 1.48 s for the peer, 63x. The 4x bound
still sits between the two by a wide margin under `EXPLAIN PIPELINE`.

## Why the native-histogram legacy-analyzer stamp follows the server build

The engine stamps `enable_analyzer=0` on native-histogram plans because the new
analyzer once planned their nested lambda and array expressions far more slowly
than the older one: about 8.4 s against 1.4 s on 24.8.14 for
`histogram_quantile(0.9, sum(rate(demo_shifting_latency_exp_hist[1m])))`.
Whether that still holds depends on the server build, not on the release line:
26.5.1.882 and 26.5.7.64 run the same statements in opposite directions. The
stamp is therefore withheld on the 26.8 line, where 26.8.48.11 and the earlier
measurement below found the analyzer faster, and below 26.8 from the first
build of each line measured faster without it
(`chopt.NativeHistogramAnalyzerFaster`); it is kept everywhere else. Two
assumptions carry the measurements past the builds measured: a later upstream
build of a listed line, and every 26.8 build, are taken to stay faster, which
26.3.72.6 confirms for its line; and an unmeasured earlier build of a listed
line keeps the stamp, so measuring those builds could only lengthen the list.
A vendor build below 26.8 keeps the stamp, because its patch and build numbers
are not upstream's.

### Method

The SQL was captured through the Prometheus handler (`prom.New`, without the
chopt wiring the production checks below add) for 14 PromQL shapes, each at
a range of an hour with a one-minute step and at an instant, 28 requests, over
300 native series per histogram name and 200 to 300 float series per name, with
100 filler names of 20 series in each of the gauge, sum and exponential
histogram tables. It was replayed byte for byte with `enable_analyzer` 0
(stamped) and 1 (unstamped), every other captured setting identical,
alternating the arm order every round, one warm-up and five measured rounds per
arm (three for the later checks below), one server at a time, capped at 3 CPUs
and 8 GiB, on a host whose one-minute load average ranged from 1.3 to 38
during the runs. A request's duration is the sum of `query_duration_ms` over
its statements, its peak memory the largest `memory_usage` among them. The
shapes fall in three classes:

- pinned native histograms: P1 `histogram_quantile(0.9, sum(rate(lat_exp_hist[1m])))`,
  P2 `histogram_quantile(0.9, sum by (job) (rate(…[5m])))`,
  P3 `histogram_count(rate(…[5m]))`, P4 `sum by (job) (rate(…[5m]))`, and,
  in the later checks, the plural P5
  `histogram_quantiles(rate(lat_exp_hist[5m]), "quantile", 0.5, 0.9)`;
- a user-written float/histogram `or`: M1
  `histogram_quantile(0.5, (rate(fq_depth_exp_hist[5m]) or rate(fq_drops_total[5m])))`,
  M2 `sum by (job) (increase(…) or increase(…))`, M3 `fq_depth_exp_hist or fq_queue`,
  M4 `count by (job) (rate(…) or rate(…))`;
- the split regex `__name__` selectors: R1 bare, R2 `rate`, R3
  `sum by (job) (rate)`, R4 `count by (job)`, R5 `histogram_count(rate)`, and R6
  `rate` over a regex no native histogram matches.

A request is counted faster under one arm when the two medians differ by more
than 10% and the measured ranges do not overlap, leaning that way when the
medians differ by more than 10% but the ranges overlap, and within noise when
the medians are within 10%.

### Results

Per build, the geometric mean of unstamped over stamped median duration per
class (below 1: the analyzer is faster), the count of requests by verdict, and
the requests on which each arm does best. The regex requests here are the SQL
of 2d5109df1; the split's SQL as the change ships it is measured under "Checks
on the listed builds". 26.5.1.882 ran the pinned requests with five measured
rounds and the mixed ones with three.

| Build      | pinned | mixed `or` | regex split | faster unstamped / leaning unstamped / faster stamped | Stamp's best request (U/S) | Analyzer's best request (S/U) |
| ---------- | ------ | ---------- | ----------- | ----------------------------------------------------- | -------------------------- | ----------------------------- |
| 26.3.17.56 | 0.45   | 0.29       | 0.24        | 27 / 1 / 0                                            | P2 range, 0.83             | M2 instant, 13.3              |
| 26.3.72.6  | 0.42   | 0.29       | 0.23        | 28 / 0 / 0                                            | P2 range, 0.65             | M2 instant, 12.9              |
| 26.4.5.143 | 0.47   | 0.31       | 0.27        | 26 / 2 / 0                                            | P2 range, 0.74             | M2 instant, 12.3              |
| 26.5.7.64  | 0.48   | 0.29       | 0.26        | 27 / 1 / 0                                            | P2 range, 0.75             | M2 instant, 14.0              |
| 26.6.8.7   | 0.47   | 0.32       | 0.26        | 26 / 2 / 0                                            | P2 range, 0.76             | M2 instant, 13.0              |
| 26.7.38.18 | 0.47   | 0.31       | 0.27        | 24 / 4 / 0                                            | P3 range, 0.74             | M2 instant, 12.1              |
| 26.8.48.11 | 0.40   | 0.27       | 0.24        | 28 / 0 / 0                                            | P2 range, 0.65             | M2 instant, 15.6              |
| 26.5.1.882 | 8.23   | 2.57       | –           | 0 / 2 / 14 of 16                                      | P2 instant, 26.2           | M3 instant, 1.5               |
| chDB 26.5  | 7.35   | 2.49       | 1.99        | 4 / 1 / 22, 1 within noise                            | P2 instant, 22.8           | R4 range, 1.7                 |

The range medians of four requests, stamped against unstamped, in ms (R2 and
R6 as 2d5109df1 emitted them):

| Build      | P1 quantile  | M2 `sum(increase or increase)` | R2 regex `rate` | R6 regex `rate`, no native |
| ---------- | ------------ | ------------------------------ | --------------- | -------------------------- |
| 26.3.17.56 | 6265 / 3358  | 23484 / 5313                   | 11486 / 3737    | 8639 / 1201                |
| 26.3.72.6  | 3144 / 1631  | 17933 / 4634                   | 9041 / 2361     | 7204 / 1064                |
| 26.4.5.143 | 4818 / 3024  | 48785 / 13364                  | 13745 / 4918    | 8804 / 1813                |
| 26.5.7.64  | 5554 / 3502  | 21109 / 5542                   | 11443 / 4124    | 8305 / 1323                |
| 26.6.8.7   | 8673 / 5504  | 31057 / 7736                   | 14826 / 4874    | 14874 / 2279               |
| 26.7.38.18 | 6185 / 3457  | 41393 / 8032                   | 16322 / 5582    | 14129 / 1972               |
| 26.8.48.11 | 4619 / 2210  | 23418 / 4792                   | 10959 / 3613    | 8305 / 1136                |
| 26.5.1.882 | 5479 / 50536 | 37959 / 60723                  | –               | –                          |
| chDB 26.5  | 7424 / 55969 | 28153 / 41379                  | 12052 / 24484   | 7743 / 17086               |

On the seven server builds no request runs faster stamped: the unstamped median
is the lower on all 28 requests of each build, 1.2 to 15.6 times lower, and the
ranges overlap on 1 to 4 requests of five of the builds, never on 26.3.72.6 or
26.8.48.11. Peak memory unstamped is at most 1 MiB above stamped on any request,
and up to 106 MiB below it (M2 range on 26.7.38.18, 631 against 526 MiB).

On 26.5.1.882, an early build of the 26.5 line, the stamp is faster on 14 of the
16 pinned and mixed requests, by 1.6 to 26.2 times, and leans slower only on
M3, an `or` with no rate or quantile. chDB's embedded 26.5.1.1 engine behaves
the same way: the stamp is faster on 22 of 28 requests, by up to 22.8 times (P2
instant, 1974 against 44935 ms), and faster unstamped on the M3 instant, the
R1 range and R4 (range and instant), leaning unstamped on the M3 range and
within noise on the R1 instant. Per-query peak memory is not available on chDB, which keeps no
`system.query_log`. The chDB substrate every chdb-tagged lane runs on is an
unwired harness, whose zero-valued settings rules keep the stamp, so those
lanes keep running native-histogram plans under the older analyzer.

### Checks on the listed builds

Three later checks replayed what the measurements above did not cover, with
three measured rounds per arm.

- **The plural quantile P5**, range and instant. Medians stamped / unstamped,
  in ms:

| Build      | P5 range     | P5 instant  |
| ---------- | ------------ | ----------- |
| 26.3.17.56 | 9291 / 8056  | 3417 / 3072 |
| 26.4.5.143 | 6053 / 4097  | 1501 / 1735 |
| 26.5.7.64  | 8631 / 7542  | 3206 / 3147 |
| 26.6.8.7   | 11854 / 9729 | 3084 / 2121 |
| 26.7.38.18 | 5948 / 3525  | 1729 / 1023 |

  Every listed build runs P5 faster or leaning faster unstamped, except the
  instant on 26.5.7.64, within noise, and the instant on 26.4.5.143 in the
  three-round run above, which leaned stamped with wide ranges (1402–3617
  against 1361–2348 ms). A five-round re-run on 26.4.5.143 at a load of 1.5
  measured 1359 against 1182 ms at the instant, leaning unstamped, and 5178
  against 3779 ms over the range, faster unstamped.

- **Production wiring.** P1 (range and instant), P4 (instant), M2 (range and
  instant), R2 (range) and P5 were captured through the handler with the
  optimization set resolved against 26.3.17.56 and 26.5.7.64 (`choptwire`
  lowerers and settings rules) and replayed on the build they were captured on.
  The wired SQL is the unwired SQL except for M2 range, whose float `increase()`
  becomes a `timeSeriesRateToGrid` grid read (75,223 against 73,289 bytes), and
  R2 range (4 bytes), and its range statements carry
  `group_by_two_level_threshold_bytes=1`. No
  request runs faster stamped: on 26.3.17.56, 5 are faster unstamped and 2 lean
  that way (P5); on 26.5.7.64, 4 are faster unstamped, 1 leans that way and 2
  are within noise (P1 range, 8133 / 7697 ms, and P5 range, 9010 / 8554 ms).
  Wired M2 range does not run stamped at all: its grid read fails under the
  legacy analyzer with code 179, `Duplicate alias in ARRAY JOIN: anchor_ts`, on
  these builds. Through the handler, the M1, M2 and M4 range requests answer
  502 with that error on 26.5.1.882, which keeps the stamp, and on origin/main
  on 26.5.7.64, since main stamps every build below 26.8 (#4776).
- **The split as the head of the change emits it**: a probe statement before
  the main statement, the bare and counted split as a disjoint `UNION ALL`, and
  R6, whose probe reads no row, as the unsplit plan. On every listed build all
  12 regex requests run faster unstamped, 1.6 to 7.7 times, with peak memory
  unstamped at most 3 MiB above stamped and up to 35 MiB below. Range medians
  stamped / unstamped, in ms:

| Build      | R1 bare     | R2 `rate`    | R4 `count by (job)` | R6 `rate`, no native |
| ---------- | ----------- | ------------ | ------------------- | -------------------- |
| 26.3.17.56 | 2392 / 836  | 8664 / 2272  | 2836 / 639          | 2804 / 480           |
| 26.4.5.143 | 3020 / 884  | 11824 / 4080 | 3062 / 669          | 3531 / 636           |
| 26.5.7.64  | 2399 / 736  | 8709 / 3392  | 2865 / 660          | 2850 / 443           |
| 26.6.8.7   | 2478 / 688  | 9078 / 2898  | 2728 / 684          | 2898 / 463           |
| 26.7.38.18 | 2654 / 1034 | 15653 / 4747 | 3514 / 955          | 3540 / 613           |

  On 26.5.1.882, which keeps the stamp, the same SQL runs the rate-family
  splits (R2, R3, R5) 2.0 to 10.0 times faster stamped and the bare and counted
  splits (R1, R4) 1.2 to 1.8 times faster unstamped, so on that build those two
  pay for the stamp the others gain from. R6, whose plan holds no native
  histogram, is never stamped.

No check measures a listed build faster stamped beyond run-to-run noise, so the
list stands as measured.

### The chDB measurement at 500 series

The stamp's cost model was set by a measurement on chDB's embedded ClickHouse
26.x engine, the substrate every chdb-tagged lane runs on, at 500 distinct
series under a one-label `GROUP BY`: the `cerb:project;agg=1;rbf` plan shape,
`histogram_quantile` over `rate()` of a native histogram in a range query over
an hour at a 15-second step. Three alternating rounds measured 12.2–14.5 s
under the new analyzer against 2.3–2.6 s with it disabled, about five times, in
the same direction as the 24.8 measurement. Peak memory moved the same way:
bisecting `max_memory_usage`, both settings complete at 512 MiB and exceed
256 MiB, but at that failure the new analyzer had reached 317 MiB against
286 MiB for the old one. `EXPLAIN PLAN` showed why: the new analyzer emits more
`arrayMap` nodes on this shape (391 against 357), so its common-subexpression
elimination does not collapse the merge and window fold's repeated array walks;
the emitter's own bindings (promql's `hqLet`) do. A single-series spot check on
26.5 (0.57 s under the new analyzer against 1.2 s under the old) was taken at a
cardinality where the analyzer's per-call-site planning cost dominated its
per-row work, so it is no evidence about this shape; the figures that move the
line are several-hundred-series measurements. The perf-smoke native-histogram
sentinel runs at this scale (`test/perf/smoke/sentinels.go`).

### Earlier measurement

An earlier measurement, with the production lowerer wiring and settings rules
at 100 series and one round per arm for most shapes, kept the stamp below 26.8:
on 26.6 it measured the plural quantile over `rate()` faster stamped. The
replays above, at 300 series with alternating rounds, measure the single
quantiles faster or leaning faster unstamped on 26.6.8.7, by 1.3 to 1.8 times
(P1 and P2, range and instant; the P2 range ranges overlap), and the plural P5
leaning unstamped there (11854 against 9729 ms
over the range, 3084 against 2121 ms at the instant); they are the
measurements the build list rests on. The earlier figures:

| Shape                                     | Server | Stamped (legacy analyzer)     | Unstamped (analyzer)          |
| ----------------------------------------- | ------ | ----------------------------- | ----------------------------- |
| plural native quantile over `rate()`      | 26.8   | 3208 / 2973 ms, 172 / 164 MiB | 2255 / 2145 ms, 186 / 166 MiB |
| single native quantile over `rate()`      | 26.8   | 3606 / 4863 ms, 212 / 177 MiB | 3024 / 2697 ms, 182 / 159 MiB |
| 10-series exp `rate()` window, 21 anchors | 26.8   | 4384 / 4231 ms, 96 / 95 MiB   | 1136 ms, 35 MiB               |
| classic + native derived sentinel         | 26.8   | 3286 ms, 668 MiB              | 3022 ms, 667 MiB              |
| plural native quantile over `rate()`      | 26.6   | 4888 ms, 197 MiB              | 6811 ms, 249 MiB              |
| classic + native derived sentinel         | 26.6   | 2967 ms, 585 MiB              | 2100 ms, 598 MiB              |

## Why only a statement past the bound has a compact form

A TraceQL query of thousands of distinct comparisons, such as a filter
`{ name > "a0" && name > "a1" && … }` or a chain
`{ .a = 0 } >> { .a = 1 } >> …`, fits the 128 KiB query size cap at about 18
to 23 bytes of query for each comparison. Its search statement wrote each
comparison at every place it read it: in the `PREWHERE` of the span read, in
the `PREWHERE` of the trace-limit subquery and in the column of each field
whose matched value the response carries. An unscoped attribute's lookup alone
is about 100 bytes of SQL, and an attribute's matched-value column writes its
conditions twice for each scope. A filter of about 3,500 `name > "aN"`
comparisons outgrew ClickHouse's 256 KiB `max_query_size` and a chain of a few
thousand unscoped-attribute filters about four times over, so such queries
answered 500 or 502 where reference Tempo answers.

The compact form writes each comparison's literal once, in a list the
statement declares as a `WITH` alias, and reads it with a lambda: per
comparison it costs about the literal and a comma. Measured at the size cap's
tallest query of each class, a `name > "aN"` filter renders in about 66 KB, 9
bytes per comparison, where the full form needed about 80; in the compact form
`>>` chains of unscoped-attribute, resource-attribute, name, nested-set and
event filters grow by 18 to 23 bytes per operand, where the full form needed
about 125, 55, 49 and 76 for all but the nested-set filters, and a whole
numbering, about 20 KB, for each nested-set one.

A lambda predicate is opaque to ClickHouse's key and skip-index analysis, so the
compact form gives up the granule pruning the full form's comparisons get from
the sorting key (the span name) and from the `Duration` minmax index. That is
the reason it renders only a statement whose full form ClickHouse would refuse
to parse: every statement ClickHouse could run keeps its full form and reads
what it read. The fold's disjunction of its operands' filters is the one
part of the compact form still written in full, because it is what prunes the
fold's reads, and it is left out only when the statement is past the bound with
it.

Binding the compared value once per row, rather than writing it in the lambda,
matters for cost, not size: ClickHouse evaluates a lambda body for each
element of the array it maps, with the columns the body reads replicated for
each element, so an attribute's map would be copied and looked up once per
literal.

A nested-set position is the trace's alone: every numbering whose input holds
a span of the trace numbers it the same. So a chain of nested-set filters,
which wrote a whole numbering per operand and outgrew the bound at a dozen
operands, folds over one numbering. A structural relation walks every span of
a trace's tree, so that numbering holds every span of the trace window, in the
traces the filters' shared stages admit; a stage that rules out spans of a
trace, such as `{ span.n != 5 } | { nestedSetLeft > 0 }`, would otherwise cut
the walk at the span it rules out. A numbering above the chain scopes its walk
by one scan of the operands' spans rather than a union of one per operand: the
tallest such `>>` chain written relationally read 14,166,340 rows in 44.3 s on
ClickHouse 26.8 over the fold-cost seed, and folded reads 979,307 in 4.7 s. A
folded chain of other filters keeps its union while it fits the bound: one scan
of all the operands' spans reads more rows than the union when the operands
prune well apart, as a `||` chain of ten span-name filters measured at 2.8%
more rows. Past the bound only the scan fits.

A long `IN` list's literals sit in a list of the statement for the same reason
as a comparison's, and a list of floats is their decimal texts cast to
`Array(Float64)` once: clickhouse-go writes each bound float in a cast of its
own, about 20 bytes, which at the cap is most of a float comparison's cost.
