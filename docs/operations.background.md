# Operations — background

This document collects the design rationale, rejected alternatives, incident
history, and measurements behind [`operations.md`](operations.md). It answers
"why is it built this way" rather than "what does it do" — nothing here is
required to run or operate cerberus correctly; `operations.md` is
self-sufficient for that.

## Why the composed cursor carries its own longer teardown budget

Because the cancel `CloseCursor` holds is an ANCESTOR of
every per-shard query context, a composed cursor reports its own longer budget
through `chclient.ComposedCursor`: nesting its teardown inside a single
connection's drain budget would fire the ancestor cancel at exactly the moment
the K shard sockets were being released cleanly, destroying all of them. It is
also why the composed teardown itself is not counted — its children each count
their own.

## Why the failure-driven route memo defaults on

It is on by default because it only ever turns a
FAILURE into a slower answer and can never change a result — it is what makes
`auto` mean "start on route A and escalate on real evidence" rather than
"guess up front and never learn".

## How the native-rate path's parity was validated

**Parity.** Validated on the chDB substrate (26.5) by a dual-emit test
(`internal/chsql/range_window_grid_native_chdb_test.go`) that runs the fan-out and
the native path on the same seed and compares decoded float64 grids. The 26.5
substrate is above the 25.9 auto floor, so it already carries the left-open
window fix and the native path exercised here uses the same half-open membership
as PromQL — there is no closed-vs-left-open boundary difference to work around.
The seed keeps samples away from the window edges as belt-and-suspenders; the
test pins the emit shape and the extrapolation arithmetic, while the 25.9 floor
is what guarantees the boundary correctness in production. On the pinned
12-sample ramp 8 of 9 grid cells are bit-identical and
1 diverges by exactly 1 ULP (the native value is the next double up from the
correctly-rounded fan-out value — a sub-observable float-order difference, both
render `0.12`).
The test enforces a tight bound rather than the raw fixture count: **at most two
cells may diverge, each by no more than 1 ULP** (`maxDualEmitUlpDivergentCells
= 2`); any cell off by more than 1 ULP, or a third divergent cell, fails the
test as an arithmetic regression. The maturity label stays experimental because
the path rides ClickHouse's experimental setting, but it has since been
validated against a real (non-chDB) server with that setting enforced — found
result-correct at flat memory — which is why `auto` now selects it on ≥ 25.9
rather than leaving it opt-in.

## The native time-series state-format boundary

ClickHouse #106724 (first shipped in 26.7.1.1315) re-aligned the
`timeSeries*ToGrid` buckets to step and window and bumped the state format
from 2 to 3 with no migration code, on the grounds that the functions are
experimental. ClickHouse #115920 (first shipped in 26.8.1.2041, in no 26.7
release, never backported) moved the format version into the per-function
traits and wrote format 4. Both were established on pinned builds by reading
the leading byte of a `timeSeriesRateToGridState` and by deserializing each
build's state on every other build — 25.9.7.56 and 26.6.8.7 write `02`,
26.7.1.1315 and 26.7.13.12 write `03`, 26.8.1.2041 writes `04`, and every
cross-format read fails with `Cannot deserialize data with different format
version`. The two 26.7 builds order their serialized samples differently and
still read each other's states, which is why the boundary is a minor, not a
patch. Which release tags contain each merge commit was read from the
upstream repository's compare API rather than from the changelog headings,
which list #115920 under 26.8 without saying which build.

The same byte fails a real `Distributed` query only when the aggregate sits at
the same query level as the `Distributed` table — the one shape where
ClickHouse pushes the aggregation to the shards and merges their states on
the initiator. A two-node rig on a private Docker network confirmed both
halves: `SELECT timeSeriesRateToGrid(...)(...) FROM dist GROUP BY ...` fails
with code 117 from either initiator of a 26.6/26.7, 26.7/26.8 or 26.6/26.8
pair, while the same aggregate over `(SELECT * FROM dist WHERE ...)` answers
correctly from both. The shards' `system.query_log` shows why: a shard
receives only the innermost `SELECT` over its local table, with the outer
predicates pushed into it, and returns rows. That held under every
`Distributed` setting a profile can change and that decides what a shard
is sent — `distributed_product_mode`, `prefer_localhost_replica`,
`optimize_distributed_group_by_sharding_key` with
`optimize_skip_unused_shards`, `distributed_group_by_no_merge` 1 and 2,
`distributed_push_down_limit`, `distributed_aggregation_memory_efficient`,
`prefer_global_in_and_join`. With the old analyzer (`enable_analyzer = 0`)
the native SQL does not run at all (`Duplicate alias in ARRAY JOIN`), so it
cannot ship states either.

Parallel replicas is the exception. With it on, each replica runs the
query's aggregation — through the subquery — and the initiator merges their
states; on a 26.6/26.7 replica pair with it on in the server profile,
cerberus's native `rate` (with and without recollapse) and resample SQL
fails with code 117. Measured on a small table, one pass over three shapes
and two initiators shipped a state in between 1 and 6 of the 6 queries,
depending on which replica the coordinator handed each granule to; the
suite therefore runs four passes. Pinning
`allow_experimental_parallel_reading_from_replicas = 0` on the native
queries removes it, and the same queries then answer the fan-out.

That is why the upgrade contract is "no action" rather than a capability
gate: a gate that switched the native family off whenever the participants
disagreed on a minor was built and then removed, because it would have cost
the native path for the length of every rollout to guard against a state
exchange cerberus does not make. The emitter refuses the table-level shape
for every emission path (`errNativeTSAggregateOverTable`), and the
mixed-version suite's control queries prove each rig really straddles the
boundary and really ships states under parallel replicas, so neither guard
can pass by not looking.

The persisted `timeSeriesLastTwoSamples` state is not part of the versioned
family format: its bytes are identical on every build from 25.9 through
26.8.1.2041, and each build finalizes every other build's state to the same
answer. The downsample tier is single-data-shard only, so its exposure to a
rollout is replica part exchange and in-place upgrades, both of which read
the same bytes.

## Why the ClickHouse 26.5 defect is not worked around in emitted SQL

Cerberus does not work around this in emitted SQL: the shapes that avoid it do
so incidentally, so pinning a golden to one would encode an upstream bug as a
cerberus invariant.

## Why client authentication is optional

Existing deployments use an authenticating ingress for all three APIs.
The default listener keeps that deployment model. Direct connections can
use a dedicated client CA without adding a proxy. The shared listener
requests a certificate and checks the chain at dispatch so kubelet can
probe the service and API clients can receive protocol-specific errors.
Authorization and tenant separation remain deployment responsibilities.

## Why the tail budget is sized separately from the Loki request budget

Sizing them separately is what keeps the two from interfering. Were
`/tail` drawn from the Loki request budget, `CERBERUS_ADMIT_LOKI`
concurrent Live-tail sessions would occupy every Loki slot indefinitely
and every subsequent `/query`, `/query_range`, `/labels`, `/series`,
`/patterns` and Drilldown probe on that replica would 503 until a tail
client disconnected. Occupancy would only ratchet one way, and the
symptom — "the Loki datasource is down", on a healthy pod with no
elevated CPU — points nowhere near the cause.

## Why a tail refused by the tail cap closes with a `1013` frame

A tail refused by the tail cap is closed with a `1013` (`Try Again Later`)
close frame, the same shape
reference Loki answers its own `querier.max-concurrent-tail-requests`
with — every other admitted route refuses at the HTTP upgrade instead
(`503` + `Retry-After: 1`), but a WebSocket client has no way to read an
HTTP header once the handshake has already gone through, so `/tail`'s
rejection has to live at the WebSocket layer to be actionable
(issue [#2048](https://github.com/tsouza/cerberus/issues/2048)).

## Workload scheduling: the direct verification against ClickHouse 26.6

**Verified directly against a real ClickHouse 26.6** (not merely cited from
docs — this repo's session found more than one ClickHouse doc claim not hold
up against the actually-deployed version): `CREATE RESOURCE cpu (MASTER
THREAD, WORKER THREAD)`, `CREATE RESOURCE io_default (READ DISK default,
WRITE DISK default)`, and a `CREATE WORKLOAD` hierarchy with per-child
`weight` all worked exactly as documented, and `system.scheduler` showed the
resulting weighted fair-share nodes live and active for both resources. This
is production-quality, GA machinery on the deployed version, not an
experimental flag.

## Workload scheduling: measurements, ownership, and the S3-backed disk

**Measured under combined load** (real measurement against the local
`clickhouse/clickhouse-server:26.6` compose service, not an estimate): a
synthetic OTel-collector-style ingest loop — continuous small (500-row)
batched `INSERT`s into a MergeTree table seeded to 3M rows / dozens of active
parts — ran for 60s concurrently with 16 parallel heavy `GROUP BY` +
`quantiles()` read queries (`max_threads=8` each), with and without the
recipe above (`max_concurrent_threads=8` on `all`, `default` weight 6 vs
`cerberus_queries` weight 1). With isolation configured, ingest p95/p99
latency improved (~135ms → ~124ms p95, ~160ms → ~149ms p99) and insert
throughput rose slightly (~9.7/s → ~10.1/s), at the cost of ~26% fewer
completed read queries in the same window (476 → 352) — the intended
tradeoff, reads yielding CPU/IO share to protect ingest. The effect size was
modest on this single 8-core dev box with local disk: stock ClickHouse's
separate merge thread pool (above) already absorbs a fair amount of
contention before any scheduling is configured, so the gap only widens under
genuinely saturated CPU/IO — the production case this feature targets (a
shared node under real dashboard-storm + ingest-spike load, or S3-backed
merge IO competing with query S3 reads) is harder to reproduce on a
lightly-loaded local box and is where the isolation is expected to matter
most.

**Ownership: this is a documented operator recipe, not cerberus-provisioned
DDL.** `WORKLOAD` / `RESOURCE` are server objects, and in cerberus's common
deployment shape it is a stateless gateway pointed at a
bring-your-own ClickHouse cluster the operator owns and may already run
other, non-cerberus workloads against — auto-issuing `CREATE
WORKLOAD`/`CREATE RESOURCE` DDL, or `ALTER USER`/`CREATE SETTINGS PROFILE`
against that cluster, from inside cerberus would be a real ownership and
blast-radius overreach (and `merge_workload`/`mutation_workload` affect
EVERY table on the cluster, not just cerberus's own). Note also that a
ClickHouse user provisioned via `CLICKHOUSE_USER`/`CLICKHOUSE_PASSWORD`
env-var (XML `users.xml`) config — as the demo compose stack's `clickhouse`
service is — lives in a read-only access storage from SQL's own
perspective: `ALTER USER ... SETTINGS PROFILE ...` fails with
`ACCESS_STORAGE_READONLY` against it, so a settings-profile-based wiring is
NOT reliable in general. `CERBERUS_CH_QUERY_WORKLOAD` sidesteps this
entirely: it rides the SAME per-query settings-stamping path cerberus
already uses for `ts_grid_range` and the query result cache, needing no
ClickHouse RBAC privilege at all on the connection cerberus uses.

**S3-backed disk contention (cerberus issue #2847).** The measurement above
ran against ClickHouse's local (`default`) disk on a single 8-core dev box.
The recipe's `READ DISK` / `WRITE DISK` clause is disk-agnostic by
construction, so the DDL itself needs no changes for an S3 disk — `CREATE
RESOURCE io_s3 (READ DISK s3, WRITE DISK s3)` against an S3 (or
S3-compatible) disk named `s3` is accepted exactly like `io_default` was.
What was not yet exercised is the *behavioral* question: does the
weight-based fair share still deliver the same protection when the disk
underneath is an S3 bucket with a materially different latency/throughput/
queueing profile than local disk?

**Verified directly against a real ClickHouse 26.6 backed by MinIO**
(`minio/minio`, S3-compatible, run locally in Docker — no cloud AWS S3
needed): same table shape (MergeTree, 3M rows seeded, same synthetic
500-row batched `INSERT` loop and 16 parallel heavy `GROUP BY` +
`quantiles()` reads at `max_threads=8`), same recipe
(`max_concurrent_threads=8` on `all`, `default` weight 6 vs
`cerberus_queries` weight 1), disk name swapped for an S3 disk pointed at
MinIO. `system.scheduler` showed the same weighted fair-share nodes live
for both the `cpu` and `io_s3` resources — the DDL and the scheduler wiring
transfer unchanged.

The measured *effect size* does not transfer unchanged, and is
substantially larger on the S3-backed disk than on local disk. Averaged
over two repeated 60s runs each (individual runs agreed within ~5%):

| Metric (60s combined load)         | Local disk (#2785)    | S3/MinIO (#2847)    |
| ---------------------------------- | --------------------- | ------------------- |
| Ingest p95 latency, no split       | ~135ms                | ~703ms              |
| Ingest p95 latency, with split     | ~124ms (-8%)          | ~602ms (-14.5%)     |
| Ingest p99 latency, no split       | ~160ms                | ~1485ms             |
| Ingest p99 latency, with split     | ~149ms (-7%)          | ~1039ms (-30%)      |
| Ingest throughput, no split        | ~9.7/s                | ~3.1/s              |
| Ingest throughput, with split      | ~10.1/s (+4%)         | ~5.5/s (+80%)       |
| Completed heavy reads, no split    | 476                   | 229                 |
| Completed heavy reads, with split  | 352 (-26%)            | 177 (-23%)          |

The read-side cost of the split (roughly a quarter of heavy-read throughput
given up to protect ingest) transfers cleanly: -26% on local disk, -23% on
S3/MinIO, the same order of magnitude. The ingest-side *protection*, on the
other hand, is far more pronounced on S3: p99 latency improves ~30% (vs
~7% on local disk) and ingest throughput nearly doubles (vs a ~4% bump on
local disk). This is consistent with the mechanism #2785 already
identified: stock ClickHouse's separate merge thread pool absorbs a fair
amount of query/merge contention for free on fast local disk, so scheduling
has modest headroom to add on top of it. S3 PUT/GET latency is an order of
magnitude higher and far more variable than local disk, so the SAME 16
concurrent heavy readers starve ingest's S3 merge/flush traffic much harder
when nothing arbitrates between them — which is exactly the headroom the
`default`-weight-6-vs-`cerberus_queries`-weight-1 split recovers. In short:
**do not assume the local-disk percentages in the table above as a
conservative estimate for an S3-backed deployment** — on S3, workload
scheduling both matters more (bigger ingest win) and costs about the same
(similar read-throughput give-up) as it does on local disk.

## Why the database create needs a bootstrap connection

> **Why the database create needs a bootstrap connection.** ClickHouse rejects
> *every* statement (even `CREATE DATABASE`) on a session whose default database
> doesn't exist — and the configured database (`CERBERUS_CH_DATABASE`) is the
> session default, which is exactly the one that may be missing on a cold
> cluster. So when cerberus creates the database it does so over a one-time
> connection bound to ClickHouse's always-present `default` database; the
> fully-qualified `<db>.<table>` table creates run from there too.

## Why `perShardMemoryBytes` divides by `DataShardCount`

The formula divides by `DataShardCount` because the setting name forwards to
every shard UNCHANGED (per the two source-level facts `operations.md`'s
Distributed-settings section anchors on), but its enforcement is **per shard,
independently**
— each of the `DataShardCount` shards a fan-out touches gets its OWN,
separate `max_memory_usage` budget at the SAME value, not one budget shared
across them. Sending the un-apportioned `cap` value would let a `K`-way
`kEff` fan-out against `N` data shards use up to `K × N × cap` bytes of
aggregate ClickHouse-side memory before any single query hits its own limit —
exactly the amplification `perShardMemoryBytes` exists to divide back out.
Live-load confirmation that the formula holds under real concurrent
multi-shard traffic is issue #3079's job, not this one's.

The formula's `kEff` term only covers a genuine solver K-shard fan-out.
"Route A" — every data-plane query the solver never splits, `kEff == 1` in
the vocabulary above — still reaches the SAME `Distributed` table and fans
out across the SAME `DataShardCount` nodes; ClickHouse decides that fan-out
inside the `Distributed` engine, not cerberus's own solver, so it happens
regardless of whether anything upstream decided to shard. Cerberus issue #3122
(found live on dispatch run 34020019580: every route-A statement's
`system.query_log` row recorded the RAW, unapportioned cap) closed this gap
by apportioning route A's own base cap by `DataShardCount` ALONE, in
`chclient.Client.querySettings` — the exact `kEff=1` case of the same
formula, sharing its divide-and-floor arithmetic with `executor.go` via
`chclient.ApportionMemoryBytes` so the two sites cannot independently drift.

## Why the classic-histogram bucket merge has no ceiling

The cross-series bucket merge of an aggregated classic-histogram quantile once
carried a query-wide ceiling on the bucket entries it read,
`CERBERUS_PROMQL_CLASSIC_BUCKET_MERGE_MAX_ENTRIES` (earlier
`CERBERUS_PROMQL_CLASSIC_BUCKET_MERGE_MAX_COST_UNITS`), derived as 75% of the
per-query cap at 270 bytes per entry: 2,982,616 entries at 1 GiB. It was sized
from the peak memory of one merge group, and the entry count it checked does
not tell a merge that fits from one that does not. Measured through the
production handler on 26.8.36.3 and 26.6.1.1193 under the 1 GiB cap with the
ceiling lifted:

- one merge group always runs out of memory at about 4.6M entries;
- the same series split into sixty merge groups answer at 15.3M entries,
  peaking at 623-770 MiB;
- the 2.98M ceiling refused every one of those answerable grouped shapes.

Fewer, larger groups sit between the two: six groups of 40,000 disjoint
series (12.24M entries) answered 2 of 3 runs on 26.8 at 1,000-1,012 MiB and
ran out of memory on the third, and answered 3 of 3 on 26.6 at 602-746 MiB.
Through the disjoint-layout merge probe of `test/chserver` at two threads,
three runs each: one group of 60,000 series (3,060,000 entries) answers at
654 MiB on 26.8 and 555 MiB on 26.6; 300,000 series in sixty groups
(15,300,000 entries) answer at 665-702 and 551-579 MiB; one group of 100,000
series through the sumMap merge (5,100,000 entries) fails at the cap on both.

Within one group the merge's peak follows the entry count alone. With the
ceiling lifted and a 6 GiB query cap, one sample per series, W bounds per
series, the groupArray merge peaked at:

| Layout   | Series x W    | Entries    | Peak 26.8  | Peak 26.6  |
| -------- | ------------- | ---------- | ---------- | ---------- |
| disjoint | 25,000 x 50   | 1,275,000  | 448.4 MiB  | 379.8 MiB  |
| disjoint | 50,000 x 50   | 2,550,000  | 624.4 MiB  | 517.5 MiB  |
| disjoint | 75,000 x 50   | 3,825,000  | 733.3 MiB  | 603.0 MiB  |
| disjoint | 100,000 x 50  | 5,100,000  | 1246.9 MiB | 1028.8 MiB |
| disjoint | 150,000 x 50  | 7,650,000  | 1463.1 MiB | 1201.0 MiB |
| shared   | 50,000 x 50   | 2,550,000  | 624.5 MiB  | 515.8 MiB  |
| shared   | 100,000 x 50  | 5,100,000  | 1246.9 MiB | 1028.7 MiB |
| shared   | 200,000 x 50  | 10,200,000 | 2620.9 MiB | 2178.0 MiB |
| disjoint | 10,000 x 250  | 2,510,000  | 648.8 MiB  | 539.7 MiB  |
| disjoint | 20,000 x 250  | 5,020,000  | 1291.6 MiB | 1076.1 MiB |

The ratio of peak to entries settled near 270 bytes per entry on 26.8 at the
largest shapes, the figure the ceiling was derived from. Split over groups,
the same entries peak far lower (58,000 x 50 in six groups at 283.9 MiB on
26.8 against 703.9 MiB in one), so a query-wide count overstates a grouped
merge by the number of groups it spreads over.

A ceiling low enough to refuse every one-group merge that runs out of memory
refuses grouped merges five times its size that answer, and one high enough to
admit those refuses nothing that would not fail anyway. Without it, a merge too
large for the cap fails when ClickHouse reaches `max_memory_usage` (code 241),
which costs the server no more than the cap, and the Prometheus head answers
that failure as the classic-histogram quantile's own HTTP 422. No pre-check
replaces the ceiling: a pre-count that reads the window a second time doubles
the read cost of every such query to refuse a few that fail at the cap anyway.

Both settings of the removed ceiling stay recognised and do nothing. v1.24.0
shipped them, and its release notes promised that a deployment still setting
the older name starts and logs a warning. Rejecting either one would stop a
deployment whose `cerberus.yaml` carries it on upgrade, and ignoring it with no
word would leave an operator believing it still bounds the merge, so each one
set is accepted and logs one startup warning.

## Why the classic-histogram per-series window ceiling sits where it does

The per-series window ceiling refuses a series of many samples only when that
series runs out of memory on every run without the check. Its earlier derivation sized the
fold of one series as if each of two threads folded one at a time against a
share of the cap, which put it at 152,520 entries at 1 GiB and refused series
that answer.

The fold of one series runs on one thread, so its peak does not depend on the
server's `max_threads`. One 50-bucket series gives the same outcome at 2 and at
16 threads on 26.8 and on 26.6, with peaks within 1% of each other, whether it
sits in one data part or is spread over sixteen that ClickHouse reads on
several threads. The measurements, with run counts, are recorded next to
`classicBucketWindowSeriesCapBytesPerEntry` in
`internal/promql/classic_bucket_window_bound.go`. In outline: 30,000 samples
answers everywhere; from 45,000, 26.8 runs out of memory on every run while
26.6 answers up to 60,000; 74,900 and 75,000 run out of memory on every run on
both builds.

Between 30,000 and 75,000 samples the outcome depends on the build and, near
60,000, on the run and on how the series is laid out in parts. A ceiling inside
that band would refuse a series that answers on some build or run, so the
ceiling sits at its top: the cap over 281 bytes per entry, which refuses 75,000
samples (3,825,000 entries) and admits 74,924. Every shape inside the band
reaches the server, which answers it or refuses it at the cap with code 241,
as it did before the check existed.

The ceiling counts entries and is calibrated at 51 per sample. A series of one
sample with millions of bounds folds in less memory per entry on 26.6, which
answers one such row of 3,825,000 entries at 969 MiB; the ceiling refuses it.
That exception was accepted: 26.8 runs out of memory on every such row, and
the 2.98M bucket-merge ceiling refused all of them before.

Many series at once are bounded by the cap alone, and their peak does grow
with the thread count, because each thread folds its own series. No per-query
thread bound is stamped: bounding the statements to two threads made the
largest classic-histogram queries up to about 30% slower (20,000 x 20 on a
six-CPU 26.8 server: 6.5-6.8 s on six threads, 8.3-9.0 s on two), and the
cap's 422 already answers the shapes that do not fit.

## The Distributed error taxonomy's third named code

**A note on the issue's own third named code.** The issue's Problem
statement named `SHARD_HAS_NO_REPLICAS` as the third error to cover. A
`search/code` sweep of `github.com/ClickHouse/ClickHouse` found **zero**
matches for that identifier anywhere in the codebase — it does not exist.
The nearest same-shaped name, `SHARD_HAS_NO_CONNECTIONS` (code 297,
`src/Interpreters/Cluster.cpp`), is a cluster-CONFIG parse-time error ("No
cluster elements (shard, node) specified in config"), never raised by a
running query, so using it here would misrepresent a config-loading bug as a
query-time failure. `ALL_CONNECTION_TRIES_FAILED` (already named correctly
elsewhere in the same issue sentence) is the real runtime "a shard has no
usable replica" code, and `ALL_REPLICAS_ARE_STALE` is the real "replica
staleness path" the issue also asked for — both are covered above.
`TOO_MANY_UNAVAILABLE_SHARDS` (code 904) exists too, but is unreachable under
cerberus's own `skip_unavailable_shards=0` pin (it only fires when skipping
is ENABLED and too many shards get skipped), so it is not wired into the
taxonomy.

## The multi-shard subquery execution plan behind ClickHouse#29332

**Concrete subquery/derived-table shapes in `internal/chsql`/`internal/chplan`
issue #3079 should execute against a real multi-shard cluster**, expected
results in parentheses (every shape below must match its single-shard/chDB
answer exactly — that equality, not a specific number, is the pass
criterion):

1. **Priority 1 — native-histogram `histogram_quantile()` over a
   `Distributed` table** (with a literal phi, the statement nests the merge
   and window fold in derived tables, `FROM (SELECT …)`, over one read of the
   `Distributed` table, so the outer `TimeUnix` predicate is pushed down
   through those levels into each shard's query, with `enable_analyzer=0`
   forced by `applyNativeHistogramAnalyzerFix` on a build that keeps the
   stamp): `histogram_quantile(0.9, sum(rate(demo_exp_hist[5m])))` and the plain
   `histogram_quantile(0.9, demo_exp_hist)` selector form, both against a
   `dataShards.count: 2+` cluster with series distributed across shards by
   the sharding key. (Expected: identical quantile to the same query against
   a single-shard/chDB copy of the same data — this is the shape most
   directly analogous to `#29332`'s own reproduction, a predicate pushed
   through derived-table levels over a `Distributed` table under the legacy
   analyzer.) The `datashard` e2e lane runs ClickHouse 26.8, where the stamp
   is withheld, so it executes this shape under the new analyzer. The
   legacy-analyzer form runs in `test/chserver`'s
   `TestNativeHistogram_LegacyAnalyzerOverDistributed` on 25.12.11.4 over a
   two-shard `Distributed` table, together with `histogram_count` over the
   same merged `rate()`; it requires `enable_analyzer=0` in `system.query_log`, a fan-out
   to both shards, and the unsharded table's answer.
2. **`scalar(<vector>)` PromQL queries in general**
   (`internal/promql`'s lowering into `chplan.ScalarSubquery`, e.g.
   `internal/chplan/range_window.go:210`'s range-window scalar argument) —
   under the DEFAULT analyzer (`enable_analyzer=1`), as a baseline-regression
   control proving the new-analyzer fix genuinely holds on a real multi-shard
   cluster and not just on ClickHouse's own single-node test suite. (Expected:
   identical to single-shard.)
3. **TraceQL `/api/search` root-lookup `InSubquery`**
   (`internal/chsql/metrics_compare.go`'s `cohortPred`/`bindRootLookupTraceIDTsEnvelope`,
   `TraceId IN (<subquery>)`) against a `Distributed` spans table, both a
   plain search and a `compare()` query (which nests the InSubquery inside
   an additional bounded root leg). (Expected: identical trace set to
   single-shard.)
4. **`BoundedTraceScope`'s structure-tab top-N gate**
   (`internal/chplan/bounded_trace_scope_bind.go`, another `TraceId IN
   (<subquery>)` shape with an additional row-count bound) against a
   `Distributed` spans table. (Expected: identical bounded trace set.)
5. **TraceQL structural join's recursive CTE**
   (`internal/chsql/structural_join.go`'s `WITH RECURSIVE`, reached by every
   `>`/`<`/`>>`/`<<` structural query) against a `Distributed` spans table —
   not the same predicate-pushdown mechanism `#29332` names, but the other
   large recursive/derived-table shape in the emitter, worth a pass since
   recursive CTEs interacting with `Distributed` fan-out have no ClickHouse
   documentation either way. (Expected: identical structural match set to
   single-shard; see also [Recursive-CTE parallelism
   in operations.md](operations.md#recursive-cte-parallelism--recommend-clickhouse--266-for-trace-structure)
   for an unrelated, already-tracked recursive-CTE caveat.)
6. **`NotInSubquery` gap-detection** (`internal/chsql/absent_over_time.go:129`,
   `absent_over_time()`'s covered-anchor exclusion) against a `Distributed`
   metrics table. (Expected: identical gap set to single-shard.)

Live execution of this plan against a real `dataShards.count: 2` (and,
matching the epic's own `N=4` over-subscription case, `count: 4`) cluster is
issue #3079's job; this sub-issue's scope is limited to writing the plan
down with concrete, emitter-grounded shapes.

Issue #3079 executes shapes 1, 2, 4, and 6 as permanent, unconditional Go
`test/e2e` tests (`test/e2e/e2e_datashard_subquery_test.go`) that run in
**every** `just e2e-run` invocation — the standard single-shard lane, the
`bwc-minio` lane, and the new `datashard` lane below — so the SAME pinned
assertions running byte-identically across lanes is itself the "matches a
single-shard reference run" proof, rather than a separate diff step. Shapes 3
and 5 already had dedicated coverage before this issue
(`TestTempoSearch`/`TestTempoSearch_StructuralChild`,
`test/e2e/e2e_tempo_test.go` / `e2e_tempo_extra_test.go`), which also now run
against the `Distributed` target via the same lane; they were not duplicated.

## Why the compat and migration lanes stay single-shard

The three differential harnesses (`docs/compatibility.md`) each diff
cerberus's translation of a query language against a REAL reference
implementation — Prometheus, Loki, Tempo — none of which has any concept of
a ClickHouse data shard at all. What they exist to catch is query-LANGUAGE
fidelity: does cerberus's PromQL/LogQL/TraceQL lowering produce the same
answer the reference engine would. A `Distributed` table is, by design,
architecturally transparent to a correct query against it — same logical
dataset, same query surface, same expected answer — so a second, N-shard
copy of each harness's reference-comparable ClickHouse target would exercise
no code path these harnesses were built to catch; it would only roughly
double each lane's already-heaviest runtime for a dimension none of the
three reference backends can even express an opinion about.

What multi-shard ACTUALLY puts at risk is ClickHouse's own distributed-query
execution — the `#29332` legacy-analyzer/subquery interaction, the
admission-control fan-out ceiling, the per-shard memory apportionment — and
that risk is real but has nothing to do with any of the three query
languages' own semantics. Issue #3079's `datashard` e2e leg (previous
section) targets it directly, with real `system.query_log` evidence a
three-way reference diff has no way to produce (none of Prometheus, Loki, or
Tempo runs on ClickHouse, so none can observe ClickHouse's own shard
fan-out).

`cerberus migrate`'s own verify step (`docs/migration.md`'s Step 10) replays
real queries against a live cerberus + ClickHouse pair and diffs the
answers against the source Prometheus — a migration-time correctness tool,
not a ClickHouse-topology-aware one. Its code
(`internal/migrate`/`cmd/cerberus`'s migrate command surface) carries zero
`DataShardCount`/`dataShards` awareness anywhere: it issues the same queries
through the same cerberus query engine this issue's `datashard` lane
already validates against a real `Distributed` target, so `cerberus
migrate`'s own correctness is inherited from that validation rather than
needing a parallel one. The topology a migrating operator's ClickHouse
happens to run — single-shard today, or a `dataShards.count > 1` deployment
following this epic's own manual-migration runbook
(`docs/helm-clickhouse.md`) — is the operator's own choice and orthogonal to
what Step 10 checks.

## Why the catalog tables are deleted from with `ALTER TABLE ... DELETE`

The MergeTree setting `lightweight_mutation_projection_mode` (from 24.10;
24.8 has it only per query) lets a lightweight `DELETE FROM` run on a table
with projections, under either of two modes, and each leaves parts that no
longer merge. Measured on 26.3.17.56 and 26.8.48.11:

- `drop` removes the projections from every part a lightweight delete
  touches. Such a part does not merge with parts that keep the projections
  ("Parts have different projection sets", code 388), and `MATERIALIZE
  PROJECTION` reports the mutation done without restoring them while the
  mode is `drop`. On 24.8 the per-query `drop` drops the projections from
  the table definition itself.
- `rebuild` recomputes the projections of each touched part in full.
  Deleting 1,000 rows of a 2-million-row exponential histogram part on one
  CPU of 26.8 took 5.5 s and 511 MiB, against 9.1 s for `ALTER TABLE ...
  DELETE` of the same rows and 43 ms for a lightweight delete on the part
  without projections. A delete that removes every row of a part leaves a
  one-row part without projections, which does not merge with its
  neighbours either.

`ALTER TABLE ... DELETE` works on every version and keeps every part's
projections, so the catalog tables keep the default `throw`, and the
operations guide points operators at the mutation. No cerberus code path
deletes from a metrics table: retention and the downsample tier are TTL
clauses.

## Why the AggregationTemporality skip index exists

**Why it exists (issue #2458).** A range-mode `rate()`/`increase()` window
over a temporality-bearing counter can split into a native
`timeSeriesRateToGrid` arm (fed only non-DELTA rows) and a fan-out arm (fed
only DELTA rows) — see `NativeRateLowerer.LowerRate` in
`internal/promql/lower_strategy.go`. Both arms scan the SAME base table with
the SAME `MetricName`/`Attributes` predicate, differing only in a trailing
`AggregationTemporality` conjunct. That column is not part of the table's
`ORDER BY` (`MetricName, Attributes, ServiceName, TimeUnix`), so without a
skip index ClickHouse cannot prune a single granule on it and reads every
matching row from BOTH arms — a confirmed, reproducible 2.00x `read_rows`
ratio against table size, measured on real production-shaped data. Real OTel
deployments set `AggregationTemporality` once per exporter configuration, so
a given series' samples land in temporality-homogeneous runs almost always;
the minmax index lets ClickHouse recognize a homogeneous granule and skip it
entirely for whichever arm's predicate does not match, without requiring any
change to the plan shape or the table's `ORDER BY`. The same index also
prunes the ordinary single-arm case: any plain scan carrying an
`AggregationTemporality` predicate (the fan-out emitter's own per-row branch,
or a future consumer) benefits identically.

## Why the stored-`le` index exists

Prometheus's `histogram_quantile` groups the float samples of its argument
by every label but `le` and reads the bucket bound from `le`
(`funcHistogramQuantile` in the promql package's `functions.go`, and
`EvalNodeHelper.resetHistograms` in its `engine.go`, in the pinned
fork). Any series carrying `le` feeds it, whatever its name. Cerberus's
lowering knows a series carries `le` only from its name (a `_bucket` name)
or a matcher; for a plain name it assumed none, and v1.24.0 answered every
such query with the empty vector, reading nothing. That answer is wrong for a
gauge stored under a plain name with `le` labels, and the only way to know is
to look at the stored rows.

Looking costs reads. The index turns the look into a skip-index lookup: the
probe asks for one row of the queried names whose `le`-carrying expression
equals the name, and ClickHouse drops every granule whose index set lacks
the name. For a name with no `le` row, the probe and the gated scan read
nothing, so the answer that was free in v1.24.0 stays free.

Choices behind the probe's shape:

- The probe compares with `IN (<names>)`, not `!= ''`. A `!=` cannot drop a
  granule whose set holds another name's `le` rows, and the sort key puts
  rows of neighbouring names in one granule, so `!= ''` read the boundary
  granules (16,384 rows in the measurement).
- The probe reads each physical table in its own `UNION ALL` arm,
  projecting `MetricName`, not through the `merge()` table function the
  scan uses. On ClickHouse 26.8, `merge()` read every granule of the queried
  name (2,028,192 rows for a name stored as 2,000,000 rows over 2,000 series) where the same
  predicate on the table read none; 26.3 skipped them either way.
- The gate waits for the back-fill. Before it, the parts written earlier
  carry no index and the probe reads their granules of the name: a
  `histogram_quantile(0.9, up * 2)` would read every `up` row in the lookback
  where v1.24.0 read none.
- The probe runs as a statement of its own before the query, not only as a
  scalar subquery inside it. Inline, it read no row either, but ClickHouse
  still planned the whole quantile statement over the gated argument:
  `histogram_quantile(0.9, up * 2)` over 2,000 `up` series took 130-160 ms
  of server time on 26.3 and 26.8 where the v1.24.0 fold took 4-7 ms. The
  probe alone takes about 7 ms, and when it finds no row the query runs the
  fold. The gated plan keeps the inline probe, which answers each
  `histogram_quantile` of a query by its own names when the statement-level
  probe found a row for some.
- A probe that fails answers by the naming rule rather than refusing the
  query: that is the answer every version before the index gave, and a
  refusal would be a new failure for a query that answered before.

The back-fill is queued at boot rather than left to an operator runbook, as
the `AggregationTemporality` index's is, because the answer depends on it:
without it the index never serves the table and a stored `le` stays unread.

## Why the curated column-statistics set is what it is

**Why these columns, and why two ALTERs per table.** ServiceName / MetricName
/ SpanName / TraceId are all `String` or `LowCardinality(String)` in the
upstream OTel-CH schema, and ClickHouse rejects `minmax` and `tdigest`
outright on a string-typed column (`Code: 708, ILLEGAL_STATISTICS` —
verified against a live ClickHouse 26.5 server, not merely read off the
docs), so they carry `uniq` only. That is also the semantically right choice
for an equality-filtered identity column: `minmax` exists for RANGE
predicates a string equality never issues. AggregationTemporality (`Int32`)
and SeverityNumber (`UInt8`) are numeric, so they carry `minmax, uniq` in
their OWN ALTER — ClickHouse applies one TYPE list to every column in a
single ADD STATISTICS statement, so a string column and a numeric column
sharing supported types can never share one statement. Duration (`UInt64`)
additionally carries `tdigest`, since it is filtered by RANGE (a latency
threshold) far more than by equality, and only `tdigest` lets the planner
estimate a range predicate's selectivity rather than just its `[min, max]`
bounds. AggregationTemporality is scoped to the SAME sum/histogram pair the
`idx_agg_temporality` skip index above already targets — gauge never carries
the column, and exp_histogram carries it but sits outside every
temporality-aware routing path (see `renderAddTemporalityIndex`'s doc
comment), so statistics there would only tax writes for a column no read
path filters.

## Why the per-trace lookback is bounded, and why it defaults to one hour

A per-trace value — the root span's name and service, the trace's duration —
is a property of the whole trace, and reference Tempo computes it from the
whole trace: vparquet4's fetch layer selects every trace whose stored time
range overlaps the request window (`createTraceIterator`, the trace-level
`StartTimeUnixNano <= end` and `EndTimeUnixNano >= start` predicate) and reads
the stored `RootSpanName`, `RootServiceName` and duration of that trace, which
the compactor assembled from every part of it. Cerberus stores spans, not
assembled traces, so it reproduces a per-trace value by reading the trace's
spans.

Reading them across full retention would make every per-trace lookup an
unbounded scan, which the spans-scan bound forbids. Reading them inside the
query window alone clips every trace that crosses a window edge, which is the
common case for a short window: a request trace whose root started a minute
before the window reads an empty `rootName`. A bounded lookback keeps the scan
bounded and answers every trace no longer than the bound exactly as Tempo
answers it; only a trace longer than the bound is clipped.

The window is widened on both sides because a trace can cross either edge: a
root before `start` decides `rootName`, and a span after `end` decides
`traceDuration`. Widening only the lower edge would still clip every trace
still running at `end`.

The default, one hour, is Tempo's own `compaction_window` default
(`tempodb/config.go`, "Maximum time window across which to compact blocks").
The compactor groups blocks by that window and only combines the parts of one
trace that fall inside it, so one hour is the span over which Tempo itself
assembles a trace whole by default — the stored root identity and duration of
a longer trace already depend on how its parts were compacted. The other
duration settings Tempo carries were rejected as the analog: the live-store
`max_trace_live` (30s) and `max_trace_idle` (5s) bound how long a trace is held
in memory before it is flushed, not how long a trace may be, and the WAL's
`ingestion_time_range_slack` (2m) bounds clock skew on ingest. Each would clip
ordinary request traces that Tempo answers whole.

## Why a windowed search chooses its traces in the window and complements them by overlap

Reference `/api/search` returns, for each trace whose stored time range
overlaps the request window, every span of that trace that matches, wherever
in the trace the span lies (`tempodb/encoding/vparquet4/block_traceql.go`
`createTraceIterator` keeps a trace whose start is at or before the window's
end and whose end is at or after its start; `pkg/traceql/engine.go`
`ExecuteSearch` runs the pipeline over every span of it). Reproducing that by
reading the window widened by the maximum trace duration on both sides,
building the per-trace overlap set and ranking over it made every windowed
search 3.5 to 15 times slower than reading the window alone on 10M spans with
a last-hour window and limit 20 on ClickHouse 26.8 (594 ms to 3,094 ms for
`{ span.http.status_code = 500 }`, 69 ms to 1,013 ms for a rare route and span
name), with up to about 3.5 times the peak memory.

The ranking therefore stays on the request window: a trace with a matching
span there overlaps the window by construction, and reading the window alone
costs what v1.25.0 cost. The overlap set is needed only for the traces whose
matches all lie outside the window, and only while the window leaves places
free, so it is built then and only for those traces' ids: the newest of the
search's traces over the widened window, outside the ones already chosen,
whose extent overlaps the window. When reference Tempo has more matching
traces than `limit`, which ones it returns depends on the order its querier
and frontend jobs reach blocks in, so taking the traces with a match inside
the window first is as faithful a choice as any, and the one that costs
nothing in the common case.

A trace's extent is read from its spans over the widened window, the
earliest start and the latest start plus duration, not from `trace_id_ts`:
that table's `End` is the trace's latest span start, so a trace whose spans
all start before the window but one of which ends inside it would be missed,
and a `TraceId IN (...)` read of it spans every partition of the lookup table
for more than a few hundred ids (#4668).

In one statement — the structure tab's root scope and the spec lanes — the
complement is computed in the same statement as the ranking, behind a
condition on the ranking's scalar
(`length(_cerberus_chosen_first) < limit`). ClickHouse substitutes the scalar
before it plans the rest, so a false condition folds the complement's read
away. That alone left the right side of a join evaluated (0.67M rather than
0.82M rows for `{ rootName = "GET /api/7" }` over 8M spans on ClickHouse 26.8),
so the condition is also pushed into every leaf of a complement with no
recursive closure, which then reads nothing. Inside a recursive closure the
leaf condition is tested at every step, and made a structure-tab spec fixture
twenty times slower, so a complement holding one is gated by the outer
condition alone. The handler's two-phase shapes run the complement as a
statement of their own, only when the ranking leaves places free, which needs
no such gate.

The plain shape, and a by() or coalesce() stage over it, run their complement
as a statement of its own too. In one statement the ranking, the complement
and the complement's overlap test each repeated the search's filter, so a
query at the expression-size cap rendered past ClickHouse's `max_query_size`:
a 128 KiB chain of `||` comparisons rendered 347 KB with its arguments bound,
against 208 KB for the ranking and drain alone and the 262,144-byte limit.
Sent apart, a plain search whose window fills the limit sends the same
statement as a search with no complement.

The statement that chooses from the complement writes it once. A complement
that walks traces, through a `>>` or `<<` relation or a nested-set numbering,
is read where the choice is made: ClickHouse evaluates a scalar holding a
recursive CTE again at each reference. Its walks start only in the traces that
overlap the window and hold a span its answer operand matches, a set read from
the spans table alone, and the choice applies the same test. Every other
complement is a scalar of its ranked traces (`_cerberus_candidates`), whose
ids the overlap test and the final choice both read. That includes a direct
relation: it climbs from the spans it pairs, so finding every overlapping
trace its answer operand matches first would cost more than a selective one
does. Reading the complement for its rows and
again as the overlap test's candidates wrote it twice, which put a tall `~`
chain's complement statement at the size cap past the statement-size bound
(324 KB), and a relation ClickHouse inlines at each reference evaluates it
twice, which doubled that statement's cost. A declaration on the outermost
statement, where the shared-subplan pass puts the bodies it hoists, could not
see the ranking's scalar a choice nested inside it reads.

A spanset aggregate answers with its value over the whole trace, so a search
ending in one reads its rows over the widened window for the traces with an
aggregated span inside the request window, ranked first, its groups those
traces' rather than every trace of the widened window; a stage a later
stage reads already read the whole trace through its per-trace cohort, and the
two now agree. That aggregate read is the fix's own cost: a trace's count
cannot be known without reading the trace.

A `throwIf` raise in a read wider than the request window — a partner side, a
per-trace subquery, or answer rows read over the widened window — fires only
for a row of a trace that overlaps the window: its condition is extended to
the rows inside the window or of a trace the overlap test keeps, the test
reading the extents of the traces whose rows outside the window raise: none
when no row does, though finding those rows reads the raising operand again
over the widened window. A raise in a spanset aggregate's argument is scoped
the same way. A partner side widened past the window reads
traces the search does not evaluate, and raising for every row would fail a
search on them.

Tag discovery's literals and condition-group cap answer when reference
Tempo has a block to search, one whose time range overlaps the window.
Cerberus stores no blocks, and asks whether a trace overlaps the window, the
nearest question its spans answer: a block's range spans the traces it holds,
so a window inside the extent of a trace one block holds whole lies inside
that block's range. A window between two traces of one block, and one inside
a trace split across blocks, are the residual difference; which blocks a
window overlaps depends on how Tempo cut and compacted them, which no span
records.

The plain shape drains inside its own plan: `SearchTraceLimit` ranks over its
`Rank` child and returns the rows of its `Input`, the same row source lowered
over the widened window. A spanset operation or a structural relation drains
in the search handler's second phase instead, with the chosen trace ids as a
literal `IN` list pushed into every span leaf. Restricting the leaves with a
subquery was measured first and rejected: a nested plan is not gate-safe, so
it broke the fused `QUALIFY` form of `&&`, and it repeated the ranking subquery
once per `||` arm (3,185 ms against 1,254 ms on v1.24.0). The literal list
keeps each shape's single-query form, and the two phases together cost less
than v1.24.0's single query on both operations (654 ms against 981 ms for
`&&`, 589 ms against 1,254 ms for `||`).

The list is spliced into every leaf span scan, the per-trace subqueries and
lookups included, so each one reads only the chosen traces' granules; leaving
it off those measured up to 1.5 times the rows read. Each splice costs about 35
bytes per trace id, so at the largest search limit a shape with several arms
would push the statement past ClickHouse's `max_query_size`. Phase B therefore reads the
chosen traces in batches whose lists fit the same literal budget the structural
split uses. Every trace's spans depend on that trace's rows alone, so the
batches' rows together are the single statement's.

A negated structural relation drains like the positive ones because its
partner side is read over the widened window in the ranking as in the drain:
the partner span that would remove a match outside the window is already read
when the traces are chosen, so widening the read of the returned side only adds
matching spans. Before the partner side read the widened window, a negated
relation was not monotone in the window — reading more of a chosen trace could
add the partner span that removes a match — and it kept the request window's
answer. A nested-set annotation drains for the same reason: its numbering walk
reads the widened window in both phases, so a span numbered in the ranking
keeps its numbers in the drain. A search ending in `by()` or `coalesce()` drains its spansets too: the
stages keep every matching span and only regroup it, so the traces chosen
over the window keep their spansets there and gain those of their spans
outside it. A top-level spanset aggregate reads the whole trace in its own
statement, so the traces it ranks keep their rows in the drain.

## Why a structural relation and the nested-set numbering read the widened window

Reference Tempo evaluates a structural relation and numbers a trace over all
of the trace's spans: metrics time-check only the spans the metric counts,
letting a relation's partner occur any time
(`pkg/traceql/engine_metrics.go:1099-1112` of `tempo@v0.0.5-cerberus-accessors`),
and search runs its pipeline over every span of each fetched trace. Reading a
relation's partner spans, its root walk, its closure and the numbering walk
over the statement window alone missed an ancestor or a root that starts
before the window, so a positive relation lost matches, a negated one gained
them, and a metric dropped a span whose parent preceded its window. Reading
them over the window widened by the maximum trace duration evaluates every
trace no longer than that duration whole, and stays bounded.

Only the reads a trace is evaluated against are widened. The spans a search
answers with keep the request window, so it still chooses its traces from
their matching spans inside it. A metric counts the spans whose start lies in
its window, which the RangeWindow already enforces around the metric's input,
so the operand a relation returns reads that window too. Its partner side, and
both operands of a `&&`, read the widened one: narrowing an operand of `&&` to
the window would drop a span whose partner precedes it. A metric that raises
evaluation errors reads the widened window throughout, since a span outside its
window raises too. A union relation (`&>>`) returns
the spans of both sides, and each side is the other's partner, so it reads both
sides widened and keeps the spans of its output inside the window: rendering
each side twice, once per role, would double the relation's statement for the
same rows. A `throwIf` raise on a partner side fires only for the rows of the
traces the search evaluates (see the section above).

The Drilldown structure tab's numbering is bounded by a `BoundedTraceScope`
gate that keeps the newest roots inside the window, complemented by the
overlapping traces whose roots lie outside it, and every trace in its
result carries its root, so the gate chooses the same traces whichever window
its rows read. It therefore reads its rows over the widened window inside its
one statement instead of draining in a second phase, which would run the whole
union and both closures twice.

Measured on ClickHouse 26.8 over 8M spans in seven day-partitions with a
one-hour window and limit 20, the widened reads cost a search up to 1.9 times
the rows read and up to 2.8 times the peak memory of v1.25.0 (the structure tab
4.2 times the rows, within 2 MiB of its memory). A metrics statement over a
structural relation, the numbering or a spanset operation reads less: its
partner side or its operands used to read full retention, which no partition
bound reached, and now read the widened window — 34.4M to 5.2M rows for
`{ } > { } | rate()` and 98.5M to 7.1M for `{ nestedSetLeft > 0 } | rate()`.

The rootedness gate of a direct relation (`>`, `<`, `~` and their negated and
union forms) climbs from the L spans the relation pairs with an R span to
their root instead of walking every trace the L side touches down from its
roots. The walk down read the widened window once for the roots and once per
level of the deepest trace; the climb reads it once for the rows carrying the
paired span's own id and once per level above it, and not at all when the
relation pairs no span. Over the same 8M spans and one-hour window on
ClickHouse 26.8, the search statement of `{ name = "op-1" } !< { name = "op-2" }`
went from 634.8 ms of CPU, 2.24M rows and 67.3 MiB (v1.25.0: 234.4 ms, 1.37M
rows, 28.8 MiB) to 54.0 ms, 0.29M rows and 14.7 MiB. A relation whose paired
spans sit deep in their traces reads the widened window once per level and
stays above v1.25.0, which read the plain window as often: with the paired
spans three levels below the root, `{ name = "op-6" } > { name = "op-7" }`
costs 351.8 ms and 1.46M rows against v1.25.0's 277.2 ms and 1.37M (#4960).

A positive `>` or `<` keeps its R spans by set membership in the admitted L
spans rather than by `R LEFT SEMI JOIN L`. ClickHouse runs a join whose right
side is a subquery, so carries no row estimate, as a parallel hash join, which
sets up a hash table per thread before it reads a row: on the latency gate's
`{ } > { } | count_over_time()` fixtures that cost 14.2 MiB on 26.8 for an L
side of a few spans, against 1.6 MiB on v1.25.0 and 1.9 MiB as a set. When
the L side is a plain span filter and the relation pairs on its span id (`>`),
the climb's admitted origins are the L spans' ids already, so the membership
reads them without reading L again. Over the 8M spans and one-hour window
above, the search statement of `{ } > { }` went from 471.8 ms, 2.13M rows and
32.4 MB to 411.4 ms, 1.86M rows and 22.0 MB (v1.25.0: 251.1 ms, 1.57M rows,
40.8 MB).

## Why the TraceId lookup projection covers logs as well as traces

**Both tables carry it, not traces alone.** The issue's own motivation names
logs<->traces correlation as well as trace-by-id, and
`trace_id_index_probe_chdb_test.go`'s own bar already requires both sides
index-served for `Consistent() == true` — `otel_logs` has no more `TraceId`
locality than `otel_traces` does, so scoping the projection to traces alone
would leave the logs side of every correlation hop on the bloom filter.

## Why materialized attribute columns are `DEFAULT`, not `MATERIALIZED`

**`DEFAULT`, not `MATERIALIZED` — this is the load-bearing design choice.**
A `MATERIALIZED` column is computed once at insert time and frozen; a
`DEFAULT` column's value for a row in a part that PREDATES the ALTER is
instead computed LAZILY, at read time, from that row's own already-stored
`SpanAttributes`. Verified directly against a real ClickHouse 26.6 server
(cerberus issue #2776):

- A fresh `ADD COLUMN ... DEFAULT` reads byte-identical to the map on
  every pre-existing row IMMEDIATELY, with ZERO mutation queued in
  `system.mutations` — `ADD COLUMN` is metadata-only.
- Concurrent `INSERT`s against the table while a later `MATERIALIZE
  COLUMN` mutation is in flight complete without error (reproduced on a
  150M-row table with the mutation genuinely overlapping 11 concurrent
  inserts).
- Across 150,000,012 rows spanning before/during/after a `MATERIALIZE
  COLUMN` backfill, ZERO divergence between the map value and the
  materialized column's value was observed.
- Reading through the materialized column + a `set(0)` skip index costs
  ~143 MiB of `read_bytes` versus ~858 MiB reading the map directly on the
  same query and table (~6x less I/O) — the "MB-not-GB" win the proposing
  issue cites (ClickHouse's own
  [map-performance doc](https://clickhouse.com/docs/knowledgebase/improve-map-performance)
  measures 2.9x cold / 11x warm for the general pattern).

## Why `http.status_code` uses `toInt32OrNull`

`toInt32OrNull`, not the bare `toInt32` cast, for the same DEFAULT-safety
reason `internal/traceql/lower.go`'s `toFloat64OrNull` coercion exists on
the map-read path: `SpanAttributes['http.status_code']` returns `''` for
a span that never carries the key and arbitrary text for a malformed
value, and a bare cast would abort the row's DEFAULT evaluation
("Cannot parse string") the instant one such row exists. `toInt32OrNull`
resolves both cases to `NULL` instead — verified against a real
ClickHouse server (`internal/schema/ddl/trace_materialized_attrs_integration_test.go`'s
`TestApply_NumericMaterializedAttrColumn_LazyDefaultAndGracefulNull`) and
against chDB
(`internal/api/tempo/search_tag_values_numeric_materialized_chdb_test.go`).

## Why `/detected_fields` is out of scope for the Loki catalog

**`/detected_fields` is intentionally out of scope for this feature.**
Unlike `/detected_labels`' label-set shape, `/detected_fields` derives
fields by re-running the query path's own `| logfmt` / `| json` parser-stage
extractions over a row peek — replicating that inside a materialized view
would mean embedding the parser cascade in SQL and maintaining a second
declaration of it, a substantially larger and riskier change than the
label-key catalog in `operations.md`. A dedicated design pass on a
refresh-scheduled `/detected_fields` catalog was considered and declined
(cerberus issue [#2844](https://github.com/tsouza/cerberus/issues/2844),
closed not planned): the endpoint stays on the live path.

## The Loki label-cardinality catalog's measured cost

**Measured before/after cost** (2M synthetic `otel_logs` rows spread across
a 24h window, `service.name`/`k8s.pod.name`/`deployment.environment.name`/
`k8s.namespace.name`/region attributes, ClickHouse 25.9 in Docker): the
existing per-request path over the full 24h window reads all 2,000,000 rows
(171 MiB) in 325ms; the SAME window's catalog read reads 5 rows (555 B, one
row per label key) in 2–3ms — roughly 400,000x fewer rows and ~130x less
wall-clock time. Even against a cheaper 1-hour window (1.6M rows, 50ms), the
catalog read is still ~17x faster.

## The Tempo tag catalog: verification, scope decisions, and measured cost

**Verified, not assumed:**
`internal/api/tempo/search_tags_filter.go`'s `tagQueryFilter` only resolves a
non-nil filter when `q` is present AND lowers to a real span-row predicate,
so a filtered tag-values lookup provably never reaches the catalog — see
`TestSearchTagValues_WithQFilter_StaysOnLivePath`.

**Event/link scopes (cerberus issue #2850).** Issue #2771 originally scoped
these out: `Events.Attributes`/`Links.Attributes` are
`Array(Map(String, String))` — one map PER EVENT/PER LINK on a span row,
not one map per row — so cataloging them costs an extra
`arrayFlatten(arrayMap(...))` fan-out on top of the explosion the
resource/span arms already pay twice, and issue #2771 was not written to
assume that stayed "cheap". Issue #2850 measured it instead of guessing
(see below) and found the extra cost small enough to include: the honest
scope-down from issue #2771 is superseded here, not kept out of inertia.
Instrumentation scope (`ScopeAttributes`) remains excluded — the upstream
schema carries no such column by default, so a stock deployment has
nothing to catalog there; a custom schema that populates it stays on the
live path for that bucket, and `?scope=none` steps off the catalog fast
path entirely on such a schema (`operations.md`'s catalog section) rather
than silently omit it.
Service-name keying (a third `(Scope, ServiceName, TagKey)` catalog
dimension) was considered and not pursued: neither `/search/tags` nor
`/search/tag/{name}/values` accepts a service-scoped narrowing parameter
in any request shape this codebase or upstream Tempo's own API defines,
so a service-keyed catalog would pay service-cardinality× more
rows for zero present read-side consumer — a decision the request shape
itself, not this repository's schedule, would prompt reopening. A
separate, narrower bug this investigation found — `resolveTagName`
silently routing an explicit `instrumentation.x` tag-values lookup to the
auto-scope (resource/span) union instead of the configured
`ScopeAttributesColumn`, on schemas that configure one — was fixed
separately as cerberus issue #3010; the catalog never served that bucket
either way.

**Measured before/after cost** (2,000,000 synthetic `otel_traces` rows
spread across a trailing 1h window, 5 resource-attribute keys + 10
span-attribute keys including two deliberately higher-cardinality tails
[`http.route`, `db.statement`], ClickHouse 25.9 in Docker via
testcontainers): the existing live scan
(`SELECT DISTINCT arrayJoin(mapKeys(ResourceAttributes))` over the same
window) reads 1,991,808 rows (294,022,617 bytes) in 302ms; the catalog read
(`SELECT TagKey FROM tempo_tag_catalog WHERE Scope = 'resource' GROUP BY
TagKey`) reads 15 rows (515 bytes) in 4.6ms — roughly 132,800x fewer rows
and ~65.6x less wall-clock time, verified via `system.query_log`
(`read_rows`/`read_bytes`), not client-side row counting. See
`internal/schema/ddl.TestTempoTagCatalog_MeasuredCost`.

**Event/link refresh cost** (same corpus and methodology, extended with
Events/Links populated on the SAME 2,000,000 rows — 10% of spans carry >=1
exception-shaped event, 3% carry a messaging link; see
`TestTempoTagCatalog_EventsLinks_MeasuredCost` for the exact assumptions):
adding the event+link arms to the refreshable view's own body cost only
~1.08x the existing resource+span refresh's wall-clock time (923ms vs
857ms), despite reading ~2x the rows — both Nested columns are empty for
the large majority of rows, so the extra arms decode far fewer bytes (66MB +
36MB) than the flat-Map arms do (799MB) even though ClickHouse's
`read_rows` accounting counts a full base-table scan for each arm. A
stress-test rerun with an unrealistically dense corpus (every span carries
1-3 events AND 1-2 links) still stayed at 2.01x baseline (1.78s) — a small
fraction of the 5-minute refresh period either way.

## Which compression codecs survived measurement

**Only two of the issue's proposed candidates survived measurement.** Every
candidate was benchmarked — not just reasoned about — against real
production-shaped sample data (`test/perf/nightly/testdata/samples/`,
PR #2411) or, where no real sample exists (span Duration — traces are
outside that sample set's scope), representative synthetic data, via a real
MergeTree engine (chDB), comparing whole-table compressed bytes before/after
the codec swap:

- **Adopted — Logs Body:** `ZSTD(3)` measured ~1.3%-1.8% smaller than the
  upstream `ZSTD(1)` default on a representative leveled-log-line corpus,
  consistently across repeated runs. ZSTD's decode cost is level-independent,
  so this costs write-side CPU only — no read-side query latency impact.
- **Adopted — Span Duration:** `GCD, ZSTD(1)` (no Delta stage) measured a
  real ~3.5% win when real precision is coarser than the column's declared
  nanosecond resolution (the issue's own stated GCD rationale), and was a
  statistical no-op (+0.02%, measurement noise) when precision is genuinely
  fine-grained — GCD finds no common divisor when there isn't one, so it
  costs nothing on a deployment whose real Duration values don't carry the
  coarse-precision pattern this codec targets. Chaining a `Delta` stage
  ahead of ZSTD — either `Delta, ZSTD(1)` alone or the issue's own proposed
  `GCD, Delta, ZSTD(1)` pairing — measured 3%-10% LARGER instead: Duration
  values are independent per-span measurements, not a running sequence, so
  delta-encoding them adds entropy rather than removing it.
- **NOT adopted — metrics TimeUnix / span Timestamp (`DateTime64(9)`):** the
  issue proposed `DoubleDelta, ZSTD(1)`, reasoning that a near-constant
  scrape interval leaves second-order regularity DoubleDelta captures and
  Delta alone misses. Measured against three real metrics tables
  (gauge/sum/histogram) it was 43%-166% LARGER than the current
  `Delta, ZSTD(1)` — a regression: a near-constant Delta stream is already
  maximally redundant (the same interval repeated for most of a series'
  run), which `ZSTD(1)` alone already exploits about as well as physically
  possible (232x-443x compression measured); DoubleDelta's own per-value
  framing bytes break up that redundancy more than they remove. `GCD, Delta,
  ZSTD(1)` measured a small, INCONSISTENT effect across the three tables
  (-3.5% to -6.9% on sum/histogram, +9.2% on gauge) — not a safe blanket win
  across every metrics table sharing one codec declaration. Bare `GCD,
  ZSTD(1)` measured catastrophically worse (+650% to +3515%). TimeUnix and
  Timestamp keep their current `Delta, ZSTD(1)`, unchanged by this issue.
- **NOT adopted — Value (gauge/sum) / Sum (histogram/summary/exp_histogram)
  Float64:** the issue gated Gorilla/FPC adoption on beating `ZSTD(1)` on
  real gauge-shaped data. Measured against the same three tables, BOTH
  regressed — Gorilla 27%-2182% larger, FPC 84%-2662% larger — so neither is
  adopted; Value / Sum keep `ZSTD(1)`, unchanged.

See the codec-tuning PR (cerberus issue #2768) for the full benchmark
transcript and measured numbers.

**NOT adopted — Value / Sum Float64, ALP codec (cerberus issue #2822):**
this third Value/Sum candidate was originally deferred rather than
benchmarked, on the premise that it needed a `>= 26.8` version-floor bump
to resolve a Float32 arithmetic decode-compat risk in ALP's 26.8 release.
That premise was corrected when #2822 closed: no floor bump was needed
(chopt already ships per-feature floors — e.g. `full_text_index` at 26.2 —
well above the 24.8 global `min_clickhouse`), and the cited Float32
decode-compat risk never applied, since every targeted column (Value, Sum)
is Float64, not Float32. Benchmarked directly against the same real
production-shaped samples on live ClickHouse 26.6/26.7/26.8 servers, ALP
measured dramatically worse than even Gorilla/FPC above — the histogram
Sum column compressed to ~99.9% of its uncompressed size (essentially no
compression) versus ZSTD(1)'s ~11x, and the counter Value column to ~19%
of uncompressed versus ZSTD(1)'s ~2.7%, consistently across all three
versions. ALP is not adopted; Value / Sum keep `ZSTD(1)`, unchanged.

## The two column-TTL design questions, resolved against a real server

**Two design questions the proposing issue explicitly left open, both
resolved against a real ClickHouse 25.9 server before implementation:**

- **TTL on an indexed column.** `Body` carries `idx_lower_body`
  (`tokenbf_v1` over `lower(Body)`, and optionally `idx_body_text` — see
  the text-index section below). A `MODIFY COLUMN ... TTL` ALTER on `Body`
  is accepted with the index left completely unchanged in `SHOW CREATE
  TABLE`, and a query filtering through the index after the TTL has fired
  returns the correct (now-empty) result — no drop/recreate of the index
  is needed or performed.
- **TTL on a Nested subcolumn.** ClickHouse's own TTL docs carry only a
  scalar-column example; `Events.Attributes` / `Links.Attributes` are
  Nested members, materialized as ordinary `Array(Map(...))` columns.
  Verified directly: the ALTER is accepted, and after materialization the
  expired row's array is cleared to `[]` independently of a fresh row
  sharing the same part — the other Nested subcolumns (`Events.Timestamp`,
  `Events.Name`, `Links.TraceId`, `Links.SpanId`, `Links.TraceState`) carry
  no TTL and are left at the row's own full retention, since they are small
  bounded-width identifiers a real deployment gets negligible storage
  benefit from expiring early.

  That verification ran on Compact parts, and only there did the expired
  array read back as `[]` with its siblings intact. The subcolumns of a
  Nested block share one array-sizes stream (`Events.size0`) in a Wide part,
  the format of any production-sized part: a pre-fix server wrote the empty
  array's sizes into that shared stream, so the expired span's
  `Events.Name` / `Events.Timestamp` / `Links.*` were wiped too, and spans
  after it in the part read elements shifted in from it. ClickHouse fixed
  this in ClickHouse#129438 (backported to 26.3, 26.8, 26.9, 26.10 and
  26.11): an expired subcolumn now keeps its length and holds its type's
  default, `[{}, {}]` for the Map element. Two alternatives that would have
  kept the old `[]` result were rejected. `share_nested_offsets = 0` gives
  each array its own sizes stream, but the setting does not exist on 24.8 or
  25.9, cannot be changed on an existing table, and drops the Nested
  equal-length contract every `Events.*` reader relies on. A same-length
  `DEFAULT` keyed on a sibling (`arrayMap(x -> map(), Events.Name)`) makes
  `MATERIALIZE TTL` fail with `NOT_FOUND_COLUMN_IN_BLOCK` on every line,
  because the TTL step reads only the TTL'd column and its key. So the knob
  follows the fixed semantics, and the apply refuses it on a server without
  the fix rather than letting it corrupt trace data there. A refusal alone
  protects nothing on a table that already carries the TTL: it lives in the
  table's metadata, and a pre-fix server applies it without cerberus running:
  on `MATERIALIZE TTL` mutations, which rewrite the TTL'd subcolumn and the
  shared sizes stream alone, on background merges once rows have expired, and
  on inserts of rows already expired on arrival. The merge and insert paths
  were verified on 26.8.40.7 with `materialize_ttl_after_modify = 0`, and on
  25.9.7.56 an `OPTIMIZE ... FINAL` alone, with `system.mutations` empty,
  left an `otel_traces` part that cannot be read: `Cannot read all array
  values: read just 4 of 7 (while reading column Events.Attributes)`, code 33.
  A damaged part therefore does not always read back as wiped or shifted
  siblings; it can fail every query that reads the column, and a later
  mutation on it aborts with `CANNOT_READ_ALL_DATA`. That is why the apply
  also removes the TTL there whatever the knob says, before it refuses, and
  why the operator docs say removal neither recovers the emptied spans nor
  repairs an unreadable part. The integration tests force Wide parts for the
  same reason; the fixed-semantics test fails on a pre-fix server with the
  refusal bypassed, and the removal test, with the removal disabled, ends on
  the `Cannot read all array values` error from its `MATERIALIZE TTL`.

  The verdict is the fleet's, not the connected server's. A cluster can mix
  builds during a rolling upgrade, and the fix is not monotone in the version
  (26.3.72.6 carries it, 26.4–26.7 never do), so every build is judged rather
  than the lowest. The boot requirements check, the schema apply and query
  feature resolution all read the one fleet probe — every configured address
  and every replica of the configured cluster. A check that read only the
  connected server could pass at boot while the apply refused against another
  replica, leaving cerberus not ready with nothing said at startup.

  A Replicated database with no cluster set runs its DDL on hosts the fleet
  probe does not enumerate, so the verdict alone reads them too, through
  `clusterAllReplicas` on the database's name, and only when the knob is set
  or the table carries the TTL. Widening the fleet probe itself to that read
  was rejected. It is the Helm chart's own HA shape, where most deployments
  never set the knob, and the read fails there in ordinary conditions: without
  the `REMOTE` grant, or on 26.3 and later without `SHOW COLUMNS` on
  `system.one` (code 497), before the database exists or when it is not
  Replicated (`CLUSTER_DOESNT_EXIST`), and whenever one replica is down. Each
  failure makes the probe pass incomplete, which turns every shape-defect gate
  on, forces the condition cache off and drops the re-probe to its floor
  interval. That would change query plans and performance for users who never
  touched the knob. A failed read inside the verdict costs only users who set
  the knob or carry the TTL, and it lands on the side the verdict already
  takes for an unread fleet. A fleet the probe has not read in full counts as unknown:
  the apply removes the TTL and refuses a non-zero knob, because removal is
  the data-safe direction and the traces DDL puts a configured TTL back once a
  probe reads every server and all carry the fix. The boot check only warns
  on an unread fleet, because that state clears on a later probe; it fails on
  a build without the fix, which does not.

  Removing the TTL on a fleet the probe did not read in full has a cost when
  the fleet turns out to carry the fix: the next apply puts the TTL back, and
  re-adding a column TTL schedules a `MATERIALIZE TTL` mutation over the
  whole table under `materialize_ttl_after_modify`. This is a cost of the
  removal path only. On 26.8.47.5 a `MODIFY COLUMN ... TTL` that restates the
  TTL a column already carries schedules no mutation, and neither does
  `REMOVE TTL`, so an ordinary apply has never paid it; only the add after a
  removal scheduled one (`system.mutations`, one `MATERIALIZE TTL` entry).
  The cost is documented rather than avoided. Skipping the materialization
  only for a re-add needs the apply to tell a re-add from a first enable, and
  nothing in the table's definition records that a guard removed the TTL.
  Stamping `materialize_ttl_after_modify = 0` on every TTL ALTER would change
  first-enable semantics: existing parts would keep their payload until a
  merge happened to rewrite them.

  The ranges reuse the `BuildRange` table and the vendor-build wording a
  `Feature`'s `UnsafeBuilds` use, so a vendor build is judged by its release
  line and named as such. The TTL is not a `Feature` entry itself: the
  registry is the `CERBERUS_CH_OPTIMIZATIONS` vocabulary of per-query
  optimizations an operator selects, and a schema column TTL is neither.

## Why the text index takes a second name instead of an in-place type swap

A second name, not an in-place type swap of `idx_lower_body`: ClickHouse
matches `ADD INDEX IF NOT EXISTS` on NAME, not type, so re-running it against
a table that already carries `idx_lower_body` as `tokenbf_v1` is a silent
no-op — it could never install the text index on an upgraded deployment.
Swapping the type in place needs `DROP INDEX` + `ADD INDEX`, which is
destructive (existing `MATERIALIZE`'d granules are discarded, forcing a full
re-backfill) and, since this render-time DDL layer has no live
`system.data_skipping_indexes` read, cannot tell whether `idx_lower_body` is
ALREADY the text type — repeating that drop+add on every boot would be
pure, repeated, backfill-losing churn. Installing a second, non-colliding
name is the only additive, idempotent, crash-safe option available here, the
same reasoning `ADD PROJECTION` / `ADD STATISTICS` / `ADD INDEX` above all
already follow. `GRANULARITY 100000000` reproduces ClickHouse's OWN implicit
default for a `text` index type when no `GRANULARITY` clause is given
(confirmed live via `EXPLAIN indexes=1`, and re-confirmed byte-identical when
stamped explicitly) — `chsql.AlterTableAddIndex` has no omit-GRANULARITY
mode, so this reproduces the default rather than widening that builder's
contract for one index type.

## The measurement that retires `idx_lower_body`

`idx_lower_body`'s pre-#2773 `tokenbf_v1(32768, 3, 0)` shape indexes
`lower(Body)` — the exact column expression the `text_index_line_filter`
prefilter above conjuncts against with `LIKE '%tok%'`. That similarity is
worth stating plainly because it is the one honest reason this repo did not
simply take the "`tokenbf_v1` provides zero benefit" claim on faith: a
bloom-filter index over the SAME expression a new predicate shape targets is
exactly the situation where "no predicate cerberus emits matches this index
type" claims deserve a live check rather than a re-statement.

Live-measured against a real ClickHouse 26.6 server (not chDB — index
pruning is genuine server-planner behavior chDB does not reliably model): a
2,002,000-row logs-shaped table (`idx_lower_body` tokenbf_v1(32768, 3, 0)
GRANULARITY 8, `idx_body_text` text(tokenizer = 'splitByNonAlpha')
GRANULARITY 100000000, 2,000 rows containing the word "peer" clustered into
one narrow time window, matching a realistic incident-log shape) against
`lower(Body) LIKE '%peer%'` — the exact conjunct shape
`text_index_line_filter`'s prefilter emits:

| Indexes present                      | `EXPLAIN indexes=1` Parts/Granules pruned  | rows read | query time |
| ------------------------------------ | ------------------------------------------ | --------- | ---------- |
| neither                              | 24/24, 255/255 (no pruning)                | 2,002,000 | 191 ms     |
| `idx_lower_body` alone               | 24/24, 255/255 (no pruning)                | 2,002,000 | 254 ms     |
| `idx_body_text` alone                | 1/24, 1/255                                | 8,192     | 142 ms     |
| both (the post-#2773 upgraded shape) | 1/24, 1/255 (identical to text-only)       | 8,192     | 182 ms     |

`idx_lower_body` alone is byte-for-byte identical to no index at all for
this predicate — confirmed not to be a broken or misconfigured index by the
same probe: `hasToken(lower(Body), 'peer')` and `lower(Body) = 'peer'`
against the SAME `idx_lower_body`-only table both DO prune (5/24 parts,
35/255 granules) — `tokenbf_v1` works exactly as documented for
token-equality-shaped predicates, it is specifically the `LIKE '%needle%'`
substring shape cerberus's line-filter prefilter emits that it cannot
answer. `idx_body_text` alone already accounts for the FULL pruning benefit
in the "both" row; `idx_lower_body` contributes nothing incremental once
`idx_body_text` exists. This confirms both #2839's own "zero query-time
benefit" claim and `operations.md`'s "harmless (if pointless) no-op"
sentence hold up under a real-server check, not just as a re-stated assumption
— `idx_lower_body` is confirmed dead weight on an upgraded deployment: real
write-path bloom-filter-maintenance cost on every insert/merge, for zero
read-path benefit on the one predicate shape it was built to accelerate.

## Refuted ClickHouse 26.6-26.8 text-index claims

**Re-verified ClickHouse 26.6-26.8 claims (cerberus issue #2838) — both
REFUTED / no realized win, confirmed across three live server versions.**
`multiSearchAny` inside the skip-index analyzer and a dedicated posting-list
segment cache were both raised as possible 26.6 extras and originally only
probed on one 26.6.3.62 build. Re-verified against real ClickHouse
26.6.4.55, 26.7.6.57, and 26.8.2.7 servers (Docker `clickhouse/clickhouse-
server`), each seeded with 20M realistic log rows and an `idx_lower_body`
text index:

- **`multiSearchAny` stays out of the skip index on every probed build,
  including 26.8.** `EXPLAIN indexes=1` on `multiSearchAny(lower(Body),
  [...])` produced no `Skip` entry and a full granule scan (`Granules:
  612/612` and `2442/2442` across two differently-sized test tables) on all
  three versions, while `hasAnyTokens` on the identical predicate correctly
  pruned to the matching granules only (and even resolved to a trivial
  index-only count on 26.8). This is the real production consumer LogQL's
  own or-filter chains would hit: chained `|=`/`or` alternates
  (`internal/logql/lower.go`'s `lowerLineFilterChain`) lower to an `OpOr`
  tree of per-alternate `position(Body, ?) > 0` predicates — the exact shape
  a working `multiSearchAny` skip-index collapse would target — and it does
  not fire at any tested version. The original refutation was not a
  26.6.3-specific gap; it holds through 26.8.
- **`use_text_index_postings_cache=1` measured no win** on a chained
  multi-stage AND predicate matching cerberus's own emitted
  `text_index_line_filter` shape (`lower(Body) LIKE '%tok%' AND
  position(Body, ?) > 0`, ANDed across 2-3 stages) run repeatedly against
  the identical predicate — the cache's best case. The difference between
  cache-on and cache-off was small and within run-to-run noise across
  repeated `clickhouse-benchmark` trials on ClickHouse 26.8 (e.g. ~26-27 QPS
  on a 3-stage chain, ~12.4-12.7 QPS on a 2-stage chain, in both directions
  across trials) — no realized throughput or latency win large enough to
  justify stamping it either way.

Neither is relied on by `text_index_line_filter`, and neither warrants a new
`chopt` feature: #2838 closed both findings negative with this evidence.

**`text_index_posting_list_apply_mode=lazy` (cerberus issue #2837) —
measured no win, closed negative.** `lazy` is default-off (`materialize`) on
26.6/26.7 and becomes the server default at 26.8. Benchmarked explicitly
stamping `text_index_posting_list_apply_mode=lazy` (plus
`allow_experimental_text_index_lazy_apply=1` where required) against the
unchanged `materialize` default, on the same 3-stage chained-AND workload,
across repeated trials on both 26.6 and 26.7: `lazy` measured slightly
WORSE than `materialize` on both (26.6: ~22.4 vs ~23.1 QPS averaged across 3
trials; 26.7: ~25.4 vs ~25.8 QPS), never a consistent win. On 26.8, where
`lazy` is already the default, explicitly stamping it is a no-op by
definition — "no chopt feature ships whose stamp merely duplicates what the
server already defaults to." `text_index_density_threshold` (the lever
`lazy` mode uses internally to pick leapfrog-intersection vs brute-force
bitmap) was also swept from `0.01` to `0.9` on 26.8 against the same
workload and moved throughput by less than the run-to-run noise floor
already established by the trials above (~2-4%) — no version default-flip
backs it either, so there is no floor at which to gate a feature even if a
real effect existed. Neither setting warrants a `chopt` feature.

## The measured PK-pruning cost of the DELTA-prefix read path

**PK-pruning cost, re-measured against real production-shaped data.** An
earlier estimate (design discussion for this feature, not previously
committed to this document) against a *synthetic* 200-series/90-day probe
(18,000 rows) found a `MetricName`-only read scanning 71% of the table,
dropping to 34% once `BucketStart` moved to position 2 in `ORDER BY` — the
ordering this table already uses above — and flagged re-measuring against a
real high-cardinality metric as still open before this document claimed a
specific number. That re-measurement:
`test/perf/smoke/testdata/samples/svc_http_requests_total.parquet` — a real,
scrubbed 14-day Sum-metric capture, 18,591,129 raw samples across 31,073
distinct series — loaded into a chDB session and aggregated into this
table's exact shape (`GROUP BY MetricName, Attributes, ResourceAttributes,
ServiceName, toStartOfDay(TimeUnix)`), yielding 53,252 aggregate rows (most
series are active on only 1–2 of the 14 days — this sample's two-window daily
capture pattern, not a data-loading artefact). Against that table, `EXPLAIN
ESTIMATE` for a single-metric, half-window read (`WHERE MetricName = ... AND
BucketStart < <day 8 of 14>`) reads **26,624 of the table's 53,252 rows
(50.0%)** — essentially every series' rows for the included days — to answer
a query whose TRUE per-series contribution is typically 1–2 rows. This
confirms the synthetic finding at real production scale and sharpens it: even
with a real metric's genuine (non-synthetic) cardinality and day-distribution,
**no PK-level pruning exists below `MetricName`** — the series-identity
predicate is a `GROUP BY` key computed from the scan output, never a
`WHERE`-testable column, so cost scales with `date-range × metric-cardinality`
regardless of dataset size. This is still enormously cheaper than the removed
unbounded-retention scan (bounded by day-count regardless of series
cardinality, vs. literally the whole base table's history), but is a real,
named cost for a single-series `rate()`/`increase()` query against a
high-cardinality DELTA metric — not `date-range × 1` — and belongs in
capacity planning for any deployment enabling
`CERBERUS_DELTA_PREFIX_READ_ENABLED` against such a metric.

## Why the metrics timestamp type is detected rather than configured

The collector-contrib ClickHouse exporter changed its metrics schema at
v0.157 (open-telemetry/opentelemetry-collector-contrib#49438): `TimeUnix`,
`StartTimeUnix` and `Exemplars.TimeUnix` went from `DateTime64(9)` to
`DateTime`. ClickHouse's `toUnixTimestamp64Nano` / `toUnixTimestamp64Milli`
accept only a DateTime64 argument, so a gateway that rendered for the older
schema passed the boot shape check against the newer one, reported ready, and
then failed every metrics query with `ILLEGAL_TYPE_OF_ARGUMENT`.

- **Detected, not configured.** The physical type is a fact of the deployed
  tables, already readable from `system.columns` by the same probe that
  validates their shape. A configuration knob would be a second statement of
  that fact that can disagree with it, and a disagreement fails exactly the
  way the undetected schema did. The JSON attribute-map detection of the logs
  and traces heads follows the same rule. With the requirements check off
  there is nothing to detect from, and the provisioning precision is the
  best remaining statement of the type: it is what cerberus creates the
  tables with.
- **One rendering for every coarser type.** Under the coarser precision the
  timestamp functions read `toDateTime64(<x>, 9)`. That conversion is an
  exact widening of a `DateTime` or of a `DateTime64` at any scale below 9,
  and the identity on a `DateTime64(9)`, so the emitter never needs to know
  whether a given argument is a column or an already-DateTime64 expression
  (an anchor, a literal, a `fromUnixTimestamp64Nano` result), nor which
  coarser scale the column has. Every statement keeps its result types and
  values. A time zone on the column type changes how ClickHouse displays and
  parses a value, never the instant it holds, which is all a metrics query
  reads, so a zoned type classifies with its unzoned form. A corpus-wide
  differential — each TXTAR fixture's seed copied into a `DateTime64(9)`
  world and a `DateTime` world holding the same whole-second samples, each
  statement emitted under both precisions — agreed on every fixture (where
  truncating to the second made two samples collide, both worlds raised the
  same error). `TestLower` keeps running it on every fixture whose two
  emissions differ, and on every fixture whose statement calls a native
  `timeSeries*` aggregate even when the two emissions are identical; the
  remaining fixtures are left out because two extra seeded databases per
  fixture do not fit the chDB lane's timeout.
- **The native `timeSeries*` aggregates are widened too.** They accept a
  `DateTime` timestamp but compute in its scale, which moved a
  `timeSeriesRateToGrid` answer by one unit in the last place against the
  `DateTime64(9)` emission over the same samples. Widening their timestamp
  argument makes the two emissions agree exactly.
- **Mixed precisions fail boot.** One statement reads several metric tables
  (a `merge()` over gauge and sum, a union across the histogram tables), so
  no single rendering serves tables that disagree. The likeliest way to get
  there is a deployment where cerberus created some metric tables at its
  default precision and a v0.157+ collector created the others, so the
  message names the provisioning setting alongside the columns of each
  precision. Types that are not timestamps at all fail for the plainer
  reason that no rendering reads them.
- **Resolved again when the tables appear.** Every schema strategy — the
  metrics timestamp precision and the logs and traces attribute-map
  strategies alike — lives in one cell the heads read per request, and the
  schema re-probe stores everything it resolves there before reporting
  ready. A collector that creates the tables after cerberus boots is the
  ordinary startup order, and keeping the boot answer there would reproduce
  the failure detection exists to remove until the next restart. The
  attribute-map strategies were once resolved at boot only, on the grounds
  that a mutable strategy meant per-query branching under concurrent
  requests; a JSON-typed schema created during the startup race then
  rendered as `Map` for the life of the process. The cost of resolving them
  again is an atomic load per request, and each statement still renders
  under one set of strategies, read from the cell before it is emitted and
  threaded through the emit as a value.

## Why every statement of a request renders under one strategies snapshot

The schema re-probe stores newly resolved strategies while requests are in
flight. A request that read the cell once per statement could render its
matrix statement for a `Map` column and its exemplars statement for a `JSON`
one, or page one `/series` batch under each, and return a response no single
schema state produces. Each head therefore takes one snapshot when a request
enters it — the HTTP routes at `Mount`, the Tempo gRPC calls in their
query context — and every builder reads the snapshot. A request that reads
the cell with no snapshot in its context falls back to a fresh load, which
keeps a statement built outside a request (a test, a CLI preview) rendering
under the current strategies rather than none.

The JSON attribute-map fixes for the Tempo search, metrics and discovery
endpoints, and for the Loki metadata endpoints, each closed a path that
rendered with `AttrStrategyMap` regardless of the resolved strategy:
`/api/search`'s baseline `mapConcat` (fixed in `chsql`'s generic full-map
handling, with no Tempo change), the metrics pipeline's `metricsLang`,
which never reported the strategies `traceqlLang` already did, and the
`chsql.NewQuery()` builders of the discovery endpoints, which never reached
`chsql.Emit`'s threading at all. The `/tail` poll and the Tempo metrics
exemplars statement were the last builders of that kind to render without
the request's strategies.

## Why the in-order aggregation check reads the deployed sort key

Cerberus's DDL is `CREATE TABLE IF NOT EXISTS`, so a table a stock exporter
created keeps its own key: `(ServiceName, MetricName, Attributes, …)` before
v0.157, `(ServiceName, MetricName, toStartOfHour(TimeUnix),
cityHash64(Attributes), TimeUnix)` from v0.157. Matching a `GROUP BY` against
the provisioned key stamped `optimize_aggregation_in_order` where ClickHouse
then found no matching key, and withheld it where the deployed key would
have served it. Results never changed — the setting changes only how
ClickHouse aggregates — so the cost was a missed optimization on stock
deployments.

- **Read from `system.tables` in the boot probe.** The probe already reads
  `system.columns` for the same tables, and the re-probe already re-resolves
  every schema strategy, so the key joins the strategies rather than adding
  a second probe with its own cadence.
- **An unreadable key fails closed.** A role without `SELECT` on
  `system.tables` gets an empty prefix — no stamp — rather than the
  provisioned key, which is exactly the guess that was wrong on stock
  tables. The warning names the table so the operator can grant the read.
- **A `Distributed` table keeps the provisioned key.** It has no key of its
  own; the shards' local tables are the ones cerberus provisioned, and the
  setting forwards to each shard's local `GROUP BY`.

## Why the DELTA-prefix read splits days in the column's time zone

The DELTA-prefix view writes `toStartOfDay(TimeUnix)`, which ClickHouse
evaluates in the time zone the column type names, or the server's when it
names none. The read side computed its first partial day and its same-day
test with `toStartOfDay` of a range-start literal, which carries no column
zone and so evaluated in the server's. On a column zoned away from the
server, the two disagreed on where a day starts: a range starting between
the zone's midnight and the server's read the whole bucket of the day the
range started in and the raw rows of that day again, counting the rows
before the range start twice. A measured instance, a São Paulo column on a
UTC server, returned 0.0614583 where the raw-table answer was 0.0572917.

The boot probe resolves the sum table's `TimeUnix` zone with the timestamp
type (`SumTimestampTimezone`) and the read renders `toStartOfDay(x, '<zone>')`
on both sides of the comparison. Forcing `'UTC'` instead would have matched
neither existing view on a non-UTC server nor a zoned column's view, and
would have rewritten every non-zoned statement; rendering the column's own
zone leaves the statement over an unzoned column byte-identical.

## Why provisioning defaults to nanosecond metrics timestamps

`CERBERUS_SCHEMA_METRICS_TIMESTAMP_PRECISION` exists because the exporter
moved its metrics schema to `DateTime` at v0.157, and an operator whose
collector writes into tables cerberus created may want the two to agree. It
defaults to `nanos` all the same.

- **`seconds` loses data.** A `DateTime` column cannot hold a sub-second
  offset, so two samples of one series inside a second collapse into
  duplicates, and every answer that reads a timestamp (`timestamp()`,
  `ts_of_*`, rates over short windows, exemplar timestamps) moves to the
  second. Cerberus answers exactly over whatever the table holds, but it
  cannot restore what the insert dropped. A default that silently discards
  precision is the wrong default.
- **The compatibility harness stays on `nanos`.** The reference backends keep
  millisecond-or-better timestamps, so a `seconds` schema would differ from
  them by construction, and those differences are not cerberus bugs. The
  harness keeps diffing the lossless schema. `seconds` is covered instead by
  the read-side differential and the upstream-DDL chDB tests, which compare
  answers over whole-second data.
- **The seconds sort key is `toUnixTimestamp(TimeUnix)`.** It mirrors the
  nanos key one-for-one: the same bare `(MetricName, Attributes, ServiceName)`
  prefix the `optimize_aggregation_in_order` eligibility check reads
  (`schema.Metrics.SortingKeyPrefix`), and a function of `TimeUnix` that is
  monotonic, so range predicates on `TimeUnix` still prune the primary key.
  The stock v0.157 key, `(ServiceName, MetricName, toStartOfHour(TimeUnix),
  cityHash64(Attributes), TimeUnix)`, would give up the MetricName-first
  pruning the fork exists for. The fork's earlier rebase moved `MetricName`
  to the front of that key, which left a `(MetricName, ServiceName)` prefix
  that matches no cerberus `GROUP BY`.
- **The fork's exported templates are the seconds rendering.** The exporter
  inside the fork keeps creating the schema upstream creates, so the fork's
  own build and tests stay those of upstream. Cerberus picks a rendering
  explicitly through `MetricsCreateTables`.
- **The downsample tier always widens its sample timestamp.** Its
  `timeSeriesLastTwoSamples` state is typed `DateTime64(9)`, and ClickHouse
  will not convert a `DateTime` state into it (`CANNOT_CONVERT_TYPE`). The
  source table can be either type whatever this knob says: a collector may
  have created it, and `CREATE TABLE IF NOT EXISTS` keeps an existing table.
  So the views and the backfill read `toDateTime64(TimeUnix, 9)`, the
  identity on `DateTime64(9)`, instead of branching on the knob.

## Why the two-tier fence is a fixed split, not a per-diff prediction

An earlier, more elaborate
design attempted to route each PR through a *predicted* lane subset based on
its diff's blast radius; a backtest against real PRs found the predictor fell
back to the full lane set on the large majority of them anyway, so it bought
none of its intended savings while adding real selection-logic risk. The
two-tier split replaces that attempt.

## Why the Homebrew tap ships a cask, and why it installs under Linuxbrew

This is wired via the goreleaser `homebrew_casks:` block. A *cask* is the right
vehicle for a pre-built binary — a formula describes something Homebrew builds
from source — and it is not a macOS-only choice, though not for the reason casks
are usually assumed to be Mac-bound. The entire Linux gate is Homebrew's
`check_stanza_os_requirements`, which proceeds only when a cask declares no
top-level `depends_on macos:` **and** every one of its artifacts is supported off
a Mac, and otherwise raises `<cask>: cask requires macOS.`. Both conjuncts
matter: `depends_on macos:` *is* consulted on Linux, contrary to folklore — what
makes it harmless here is that `requires_macos?` is set only by a *top-level*
`depends_on macos:`, so neither the implicit `MacOSRequirement` Homebrew attaches
to every cask nor goreleaser's output (which declares no `depends_on` at all)
trips it. The unsupported artifacts are the sixteen classes in
`MACOS_ONLY_ARTIFACTS` (`app`, `pkg`, `service`, …) plus an `installer` in its
`manual:` form — a scripted `installer` is portable. `supports_linux?` is not the
install-time predicate at all; its only caller is homebrew-cask's own CI matrix
generator, and it reports `false` for this cask even though `brew install` works.
What makes cerberus installable under Linuxbrew is that
its sole artifact is a plain `binary`, and that goreleaser emits `on_linux`
url/sha256 pairs for `linux_amd64` and `linux_arm64` from the same `builds:`
matrix that feeds the darwin ones. Because the release binaries are
neither Apple-signed nor notarised, the cask carries a post-install hook that
strips the `com.apple.quarantine` xattr, without which the first run on macOS
dies with "cerberus is damaged and can't be opened".

## Why these lanes are advisory on the publish path

`release.yml`'s preflight de-gates a lane from its registry `release_posture`
alone (`docs/operations.md` § "De-gated lanes on the publish path"). Before that
derivation the workflow carried a hand-maintained `RELEASE_INFORMATIONAL_CHECKS`
list, and a lane the registry already called advisory still blocked a publish
until someone added its name — `datashard-replica-affinity` did exactly that to
v1.20.0 (#3155), and `chaos`, `datashard (N=…)`, `startup-bench`, both compat
probes and a dozen others were in the same state when the list was retired. The
reasons recorded for the lanes that WERE listed are kept here, because each is
the argument for its registry posture:

- `mutation` — The diff-scoped aggregate runs on every PR and merge-group entry for early author-time signal, but it is not a required status check on `main` or the publish path (it is required on a `release/*.x` maintenance-line PR — see [maintenance lines](operations.md#maintenance-lines-hotfix-backports)), and it is not re-run by the publish preflight. Full mutation runs after landing on `main`, nightly, or by manual dispatch rather than on a release PR. The individual `gremlins …` legs remain implementation details of the aggregate.
- `drought` — `chaos-not-applicable-rate.yml`'s Wednesday-cron detector for the chaos lane's silent not-applicable outcomes. It mines chaos-job run HISTORY, not the commit it happens to post against, so a red run says nothing about the commit being released — its own header comment already excludes it from PR gating for the identical reason. Left required, an unlucky coincidence between the cron and a release push would hold a release hostage to accumulated chaos-lane drift the release itself did not cause.
- `update-golden-guard` — Structural, not a cost trade. It guards a PULL REQUEST against merging while an `update-golden.yml` dispatch is still regenerating its head branch (#2350). A publish commit has no head branch to strand and no pull request to hold back, and `update-golden-guard.yml` triggers on `pull_request` / `merge_group` / `workflow_run` only — with no push trigger on `main` or a maintenance line, a release commit can never carry that check-run, so requiring it would make the preflight wait out its window and abort every publish. It is not currently a required status check anywhere: absent from `main`'s seventeen-check ruleset (`docs/test-strategy.md`'s "CI gates" section) and from the separate `release/*.x` maintenance-line ruleset alike, so today a pending or red run does not by itself block a merge or a queue entry — it still runs and reports on every PR and merge-group entry, and stays out of `RELEASE_REQUIRED_CHECKS` for the structural reason above regardless of that.
- `datashard-replica-affinity` — Sharding is EXPERIMENTAL and off by default; `.github/ci-lanes.json`'s `e2e.datashard-replica-affinity` entry already declares `release_posture: advisory`, and `notify-nightly-failure.mjs`'s `EXPERIMENTAL_LANES` lists it alongside `datashard` for the same reason. It was not in this set until it blocked v1.20.0's publish (#3155): unlisted in both `RELEASE_REQUIRED_CHECKS` and `RELEASE_INFORMATIONAL_CHECKS`, it fell into the preflight's own documented "gates by default" fallback despite its declared posture saying it should not gate.
- `brew-verify` — Verifies the ALREADY-PUBLISHED Homebrew cask (`.github/ci-lanes.json`'s `release.brew-verify` entry: `main_posture: never`, `release_posture: post_publish`) — there is nothing meaningful to check pre-publish. `brew-verify.yml` runs on a `schedule`, independent of any push to main, so its check-run attaches to whatever main HEAD happens to be when the cron fires — the same "unlucky coincidence" `drought` above is de-gated against. v1.20.0's own publish was blocked this way: a nightly `brew-migration` run (that job has since been removed — see #3156) landed on the release merge commit by pure timing and reported a bug unrelated to the commit being released.

## Why the minimum supported ClickHouse version is the oldest upstream-supported LTS line

The minimum used to be 24.8, the oldest line the emitted SQL had been shown
correct on. That definition never expired: upstream stopped fixing 24.8 long
ago, so a wrong answer or a crash on it had no upstream fix to wait for, and
every version-gated fallback cerberus kept for it (the below-25.1 map-type
casts, the below-24.11 `query_plan_merge_filters` stamp, the in-range
`move_to_prewhere` split) was code that only ran on servers nobody patched.
Several v1.25.0 regressions surfaced only on 24.8 — shapes the 26.x servers
never take — and fixing each on an unpatched line costs more than it returns.

Tying the minimum to upstream's own LTS support makes it a rule rather than a
judgement call: the oldest LTS line upstream still supports is the oldest line
whose defects can still be fixed, and it moves on upstream's schedule instead
of when someone remembers to move it.

v1.25.0 warns rather than refuses so an operator still on an older server gets
one release of notice — a WARN, a gauge to alert on, and an `/info` field —
before v1.26.0 refuses to start. Behaviour below the minimum is otherwise
unchanged in v1.25.0: the boot check still accepts down to 24.8 and the SQL
still resolves against the server's own version, so the upgrade notice is the
only thing an operator on an older server sees change.

## Why the `MetricName` check retypes so little

A cold start where cerberus and the stock collector both create the metrics
tables leaves them mixed: each table takes the `MetricName` type of whichever
writer created it. `StorageMerge` keeps a column eligible for `PREWHERE` only
while its type and default kind match across every member table, so the
`merge()` union over gauge and sum refuses the read path's
`PREWHERE MetricName = …` with code 182. The schema apply could fix every mixed
set; it fixes only the cheap and safe case, and reports the rest.

**Only gauge, sum and histogram vote.** They are the tables the read path
unions (`schema.Metrics.ConfiguredMetricTables`). The exponential-histogram
and summary tables are never read through that union, so their type cannot
cause the error, and counting them could outvote the unioned tables: with sum
from the collector and the other four from cerberus that is harmless, but a
collector that won the exponential-histogram and summary tables would have
made `String` the majority and retyped gauge and histogram for no reason.

**A projection or a skip index over `MetricName` stops the retype.**
ClickHouse refuses `MODIFY COLUMN` on a column a projection reads (code 524).
24.8 refuses it on a column a skip index reads as well; 26.8 accepts it and
rebuilds the index inside the mutation. One rule for every supported version
keeps the boot path's behaviour the same everywhere, and keeps an operator's
index rebuild an operator's decision. Dropping cerberus's catalog projections,
retyping, and re-adding them was rejected. Measured on 24.8 and 26.8, a
re-added projection covers only parts written afterwards:
`OPTIMIZE … FINAL` cannot rebuild it on the old parts (code 388), and
`force_optimize_projection=1` queries over them fail (code 584) until a
`MATERIALIZE PROJECTION` rewrites every part. Doing that from the boot path
means rewriting a whole table's projection data without an operator's say,
and an operator's own projection or index is not cerberus's to drop at all.
A table that has carried a projection has also been in use long enough that
the operator should choose when to pay for the rewrite, so the apply warns
and points at the runbook instead.

**The check never fails the apply.** A failing check that failed the metrics
signal would fail `ApplyWithConfig`, which keeps `/readyz` at
"schema pending" for every head and stops the logs and traces DDL behind it.
A mixed `MetricName` breaks only PromQL reads that union the mismatched
tables; it is not a reason to keep LogQL and TraceQL down.

**`alter_sync=0`, not `mutations_sync=0`.** A `MODIFY COLUMN` that changes the
type starts a mutation that rewrites the column in every part. With merges
stopped on a plain `MergeTree` table, on 24.8.14, 26.3.72 and 26.8.54, the
statement with the default settings was still waiting after the 25 s client
timeout; `mutations_sync` already defaults to 0 and setting it explicitly
changed nothing; `alter_sync=0` returned at once with the new type in
`system.columns`. Queries during the mutation read the old parts converted to
the new type, and the follow-up `ADD PROJECTION IF NOT EXISTS`, `ADD INDEX`
and `ADD STATISTICS` statements of the same apply returned at once with the
mutation still pending.

**On `ReplicatedMergeTree` the retype runs last and the table's own `ALTER`s
wait for a follow-up.** `alter_sync=0` frees only the `MODIFY COLUMN` itself.
On `ReplicatedMergeTree`, on 24.8.14 and 26.8.54 with a Keeper, the next
`ALTER` on the same table waits for the retype's mutation:

- under `ON CLUSTER` with merges stopped, the apply's `ADD PROJECTION` held it
  for 3 minutes until it failed with code 159 (`distributed_ddl_task_timeout`),
  with the host's distributed-DDL queue blocked behind it: a later
  `CREATE TABLE IF NOT EXISTS … ON CLUSTER` of an unrelated table timed out
  with code 159 too, until merges ran again;
- in a `Replicated` database, the apply ran into its context deadline on the
  same `ADD PROJECTION`, while `CREATE`s of other tables in the database
  still returned at once;
- with merges running over 80 M rows, the `ADD PROJECTION` took 26 s and
  returned the second the mutation finished;
- a plain-SQL `ALTER` sent right after an `alter_sync=0` retype failed with
  code 517 ("Metadata on replica is not up to date").

The order cannot simply be swapped: the catalog projections read
`MetricName`, so a retype after them fails with code 524. So the apply
leaves the retyped table without its own `ALTER`s and retypes it after
every other metrics statement, and a follow-up adds the `ALTER`s once
`system.mutations` shows the mutation done on every host. It must wait for
every host, not this one: an `ON CLUSTER` `ALTER` that reaches a host still
mutating blocks that host's distributed-DDL queue, and with it the next
apply's `CREATE`s. With the retype held to the end, the apply and `/readyz`
never wait on the mutation; queries answer as soon as the new type is
committed, and only the minority table's catalog projections arrive late.
A projection only speeds reads, so that is the cost.

The follow-up runs in the serving process rather than in the apply because
the apply's own connection closes when it returns, and because readiness
must not depend on how long the rewrite takes. A restart loses nothing: the
next apply sees the mutation still running (`system.mutations`, not done),
does not start a second one, and defers the table's `ALTER`s again; once the
mutation is done, the next apply adds them itself. A second retype was never
issued in the tests even when the apply reran mid-mutation. `system.mutations`
reports the retype's command as
``MODIFY COLUMN IF EXISTS `MetricName` LowCardinality(String)`` on 24.8 and
the same in parentheses on 26.8.

The engine decides, not the layout. A `MergeTree` table keeps the
single-node order even under `ON CLUSTER`: its `ALTER`s do not wait on the
mutation. A table that a `Replicated` database created with
`ENGINE = MergeTree` stays a plain `MergeTree`, and its `ADD PROJECTION`
returned at once with the retype's mutation stalled. Any other engine,
`SharedMergeTree` among them, is reported, since its waiting behaviour was
not measured.

**A clustered probe reads every host.** One host's `system` tables show only
its own tables, so a retype sent `ON CLUSTER` on their evidence could change
a host whose tables already agreed and leave it mixed. With a cluster
configured, the probe reads `clusterAllReplicas`. A table whose hosts
disagree on its type or engine is reported rather than retyped: one `ON
CLUSTER` statement cannot give two hosts two different answers.

**Only `String` and `LowCardinality(String)` are converted.** Every value of
one converts to the other, so the mutation cannot fail. Other types can: on
24.8, retyping a `LowCardinality(Nullable(String))` column holding a `NULL` to
`LowCardinality(String)` committed the metadata change, then the mutation
failed on every attempt (code 349). `SELECT *` on the table failed, and later
mutations queued behind the failed one. With `alter_sync=0` the apply would
not even see that failure.

**Projections are read from `system.tables`.** `system.projections` does not
exist on 24.8, the support floor, so the check extracts projection names from
each table's `create_table_query`; skip indexes come from
`system.data_skipping_indices`, which every supported version has. The
extraction walks the statement's column list and skips quoted text: a
pattern match over the whole statement found a projection named `fake` in a
table `COMMENT 'xx PROJECTION fake ('`, and returned quoted names with their
backticks.

**The data-sharded layout retypes the `_local` tables, then the wrappers.**
`merge()` there reads the `Distributed` wrappers, and each wrapper copied
its column types from its `<table>_local` table when it was created. So the
vote and the retype run on the `_local` tables, read on every host through
`clusterAllReplicas`, and each wrapper is retyped afterwards to the type the
three `_local` tables now share. A wrapper `ALTER` changes metadata only: on
24.8 and 26.8 it returned in under half a second with the `_local` table's
merges stopped, and the wrapper read the retyped `_local` table at once. A
wrapper is left alone while any `_local` union table keeps another type, so a
wrapper never claims a type its table lacks. On 24.8, `merge()` over
`Distributed` tables refuses `PREWHERE` outright, mixed types or not.

**The runbook was run as printed.** Plain database, `ON CLUSTER`, and a
`Replicated` database, on 24.8.14 and 26.8.54: the `merge()` query failed with
code 182 before and returned every row after; the re-added projection served
`force_optimize_projection=1` queries after `MATERIALIZE PROJECTION`. The
`clusterAllReplicas` type read was run on both versions as well.
