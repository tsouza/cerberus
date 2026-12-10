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

## Why the native-histogram legacy-analyzer stamp stops at 26.8

The engine stamps `enable_analyzer=0` on native-histogram plans because the new
analyzer once planned their nested lambda and array expressions far more slowly
than the older one. On 26.8 that is no longer true, so the stamp is withheld once
every reachable node runs 26.8 or newer
(`chopt.NativeHistogramAnalyzerFasterSince`).

Measured on 26.6.8.7 and 26.8.36.3 with the production lowerer wiring and
settings rules. On 26.8 the adaptive-aggregator stamp
(`histogram_adaptive_aggregator_off`) was applied where it fires. Median wall ms
and median peak MiB over 9 warm runs; where two figures are given, they are two
rounds:

| Shape                                     | Server | Stamped (legacy analyzer)     | Unstamped (analyzer)          |
| ----------------------------------------- | ------ | ----------------------------- | ----------------------------- |
| plural native quantile over `rate()`      | 26.8   | 3208 / 2973 ms, 172 / 164 MiB | 2255 / 2145 ms, 186 / 166 MiB |
| single native quantile over `rate()`      | 26.8   | 3606 / 4863 ms, 212 / 177 MiB | 3024 / 2697 ms, 182 / 159 MiB |
| 10-series exp `rate()` window, 21 anchors | 26.8   | 4384 / 4231 ms, 96 / 95 MiB   | 1136 ms, 35 MiB               |
| classic + native derived sentinel         | 26.8   | 3286 ms, 668 MiB              | 3022 ms, 667 MiB              |
| plural native quantile over `rate()`      | 26.6   | 4888 ms, 197 MiB              | 6811 ms, 249 MiB              |
| classic + native derived sentinel         | 26.6   | 2967 ms, 585 MiB              | 2100 ms, 598 MiB              |

On 26.8 the analyzer is faster on every shape. Memory has no consistent winner.
The stamp's best case is 14 MiB lower on one round of the plural quantile. Its
worst case is 61 MiB higher on the exponential `rate()` window. An earlier
26.8.10.6 run agrees: 2895 ms stamped against 1218 ms under the analyzer at 100
series.

On 26.6 the result is mixed. The stamp costs about 40% on the derived sentinel.
On the plural quantile over `rate()`, the shape the stamp exists for, it still
saves about 28% wall time and 21% peak memory. The stamp therefore stays below
26.8. A fleet with a node below 26.8 keeps it, because there it still pays off,
and a 26.8 node only runs slower under it, never refuses it.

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
