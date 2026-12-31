# ClickHouse optimizations — background

This document collects the design rationale, rejected alternatives, upstream
history, and the measurements behind
[`clickhouse-optimizations.md`](clickhouse-optimizations.md). It answers "why
is it built this way" rather than "what does it do" — nothing here is needed to
configure or operate the optimization suite; `clickhouse-optimizations.md` is
self-sufficient for that.

## Why a feature is `autoSelect: no`

Two representative reasons a feature lands there: `columnar_result_decode` (a
perf tradeoff), and `ts_grid_changes` (a correctness gap — the native builtin
diverges from reference Prometheus on NaN-adjacent windows; the divergence and
its reproduction are recorded in
[#1721](https://github.com/tsouza/cerberus/issues/1721), and the posture lifts
when a ClickHouse release fixes the builtin, not on a cerberus-side change).

## Why `aggregation_in_order` is a registry entry

The `aggregation_in_order` entry is the migration of the dark
`optimize_aggregation_in_order` rule into the registry. The eligibility check
itself is unchanged; only its enablement now flows from the resolved set.

## Why `condition_cache` is withheld on most builds before the 26.x backports

The query condition cache is meant to be result-equivalent, which is why the
feature ships under `auto`. Two upstream defects break that on builds cerberus
supports, and both were reproduced with cerberus's own DDL and emitted queries
rather than taken from the changelog:

- **Skip-index attribution (ClickHouse#105686).** With
  `use_skip_indexes_on_data_read` on (the default from 26.1), the bloom index on
  `mapValues(ResourceAttributes)` drops whole marks ahead of `PREWHERE`, and the
  empty read was recorded as "the `PREWHERE` predicate matches nothing here".
  TraceQL lowers `{ resource.service.name = "s7" && duration > 100ms }` to
  `PREWHERE (Duration > ?) WHERE (ResourceAttributes[?] = ?)`, so it poisoned the
  entry every later `PREWHERE (Duration > ?)` read — a broad
  `{ duration > 100ms && resource.service.name != "none" }` count over 600,000
  spans came back as 100,288. The reproduction needs enough rows that a whole
  read batch falls outside the narrow predicate; at 200,000 spans it did not
  trigger. PromQL label matchers are not exposed to this defect: they lower to
  `coalesce(nullIf(Attributes[?], ''), nullIf(ResourceAttributes[?], ''), '') = ?`,
  which no skip index can serve.
- **Row-policy attribution (ClickHouse#107145).** A row policy is applied ahead
  of `PREWHERE`, so granules a restricted user cannot see were recorded as
  non-matching for the predicate itself. A restricted user reading
  `otel_metrics_gauge` directly with `PREWHERE (MetricName = 'x')` poisons
  cerberus's PromQL read of the same metric, which goes through
  `merge(currentDatabase(), '^(otel_metrics_gauge|otel_metrics_sum)$')` with the
  identical predicate: an instant `max_over_time` over 50 series returned 19.
  Two narrower shapes did not reproduce: a restricted read *through* `merge()`
  wrote nothing harmful, and a metric name with OTel-to-Prometheus spelling
  alternatives lowers to `WHERE MetricName IN (...)`, which ClickHouse moves to
  `PREWHERE` itself without attributing it.

Every boundary was located on released images, with the cerberus-shaped
reproductions run against each. The third column is the conversion-setting
defect, which is gated per query shape rather than per build (below):

| Build         | Skip-index defect | Row-policy defect | Conversion-setting defect |
| ------------- | ----------------- | ----------------- | ------------------------- |
| `25.3.14.14`  | clean             | reproduces        | reproduces                |
| `25.4.13.22`  | clean             | not probed        | not probed                |
| `25.6.13.41`  | clean             | not probed        | not probed                |
| `25.8.33.6`   | clean             | reproduces        | not probed                |
| `25.10.7.6`   | clean             | not probed        | not probed                |
| `25.11.9.34`  | clean             | reproduces        | reproduces                |
| `25.12.11.4`  | clean             | reproduces        | not probed                |
| `26.1.12.23`  | reproduces        | reproduces        | not probed                |
| `26.2.19.43`  | reproduces        | reproduces        | reproduces                |
| `26.3.12.3`   | reproduces        | reproduces        | reproduces                |
| `26.3.13.31`  | clean             | reproduces        | reproduces                |
| `26.3.16.16`  | clean             | reproduces        | not probed                |
| `26.3.17.4`   | clean             | reproduces        | reproduces                |
| `26.3.17.56`  | clean             | clean             | reproduces                |
| `26.3.33.24`  | clean             | clean             | not probed                |
| `26.3.62.3`   | clean             | clean             | reproduces                |
| `26.4.3.37`   | reproduces        | reproduces        | reproduces                |
| `26.4.4.38`   | clean             | reproduces        | reproduces                |
| `26.4.5.143`  | clean             | clean             | reproduces                |
| `26.5.1.882`  | reproduces        | reproduces        | reproduces                |
| `26.5.2.39`   | clean             | reproduces        | reproduces                |
| `26.5.5.8`    | clean             | reproduces        | reproduces                |
| `26.5.6.64`   | clean             | clean             | reproduces                |
| `26.5.7.64`   | clean             | not probed        | not probed                |
| `26.6.1.1193` | clean             | clean             | reproduces                |
| `26.6.8.7`    | clean             | clean             | not probed                |
| `26.7.13.12`  | clean             | not probed        | not probed                |
| `26.7.38.18`  | clean             | clean             | reproduces                |
| `26.8.10.6`   | clean             | clean             | not probed                |
| `26.8.36.3`   | clean             | clean             | reproduces                |
| `26.9.1.1629` | clean             | clean             | clean                     |
| `26.9.27.3`   | clean             | clean             | clean                     |

Each range's upper bound is the first released build the reproduction came
back clean on, not the upstream backport build number (`26.3.17.50`,
`26.4.5.134`, …): the backport build is a CI build of the release branch, and
the recorded bound is the published tag an operator can actually run. No
released tag sits between the two. `26.3.17.4` and `26.3.17.56` share a patch
number and differ in the fix, which is why the version model carries the build
component and not only the patch.

The real-server test pins the last affected and first fixed release of every
backported line for each defect, plus the latest 26.8 release and 26.9's first
for the conversion-setting defect — fifteen builds — and runs them three at a
time; the reproductions are correctness checks, so sharing CPUs cannot change a
verdict, and one after another they would add six minutes to the lane.

The override is decided across every node cerberus can reach rather than the
one node the resolution probes, because the poisoning is per server: a mixed
fleet with one affected replica returns wrong results for every query that
lands there, however healthy the rest is. A failed resolution must not decide
it either: under `enforcing`, a rollback into an affected build makes the
explicit selection unresolvable, and keeping the previous set would otherwise
keep both the engine's `use_query_condition_cache=1` and a lifted override —
silent wrong results on exactly the build the gate exists for.

Vendor builds are judged by line because their build numbers are not
upstream's: an Altinity build such as `26.3.17.10034.altinitystable` compares
above `26.3.17.56` numerically whether or not it carries the backport. Treating
the whole line as affected costs a vendor build that has the fix its condition
cache; crediting it with a fix it may lack would cost wrong results.

An explicit `condition_cache` under `enforcing` now refuses to boot on every
25.x build, where it used to enable the cache. That is deliberate: the
operator asked for a mechanism that returns wrong results there, and
`enforcing` exists to make "I require this" fail loudly rather than degrade.

Raising the global floor or dropping the feature would have been the blunt
alternatives. Neither was needed: the defects are confined to known builds,
and on every other build the cache stays a result-equivalent win. The row-policy
defect is also why the gate cannot key on whether cerberus's own user has a
row policy — the poisoning query can come from any user of the server, and a
restricted user often cannot see `system.row_policies` to find out.

## Why String-to-float filters skip the condition cache on 25.3 through 26.8

A conversion function captures the conversion settings of the session that
built it, but the query condition cache keyed its filter by the function alone
(ClickHouse#119168), so a session that parses a value differently shares the
verdict. A LogQL numeric label filter lowers to
`toFloat64OrZero(<label>) <op> toFloat64(<literal>)`; another client replaying
cerberus's SQL from `system.query_log` with the opposite
`precise_float_parsing` poisons cerberus's next read. Over 1.2 million logs,
half carrying `1.1e-300`, `| v != 1.1e-300` counted 601,984 (610,176 on 25.x)
instead of 1,200,000 where fast parsing is the default (26.3 and earlier), and
`| v = 1.1e-300` counted 0 instead of 600,000 where precise parsing is (26.7
and later). The defect is as old as the cache: it reproduces on every line from
25.3 through 26.8, including the latest 26.3 and 26.8 LTS releases, and on no
26.9 release probed (the survey table above). The upstream fix landed in 26.10
and was not backported to 26.3 or 26.8.

The trigger is a filter that parses a String to a float, and nothing else, so
the gate is that shape rather than the build. Withholding the feature on every
build the defect reaches would switch the cache off for every query on both
LTS lines, the 26.8 build the Helm chart bundles included, to protect a minority
of LogQL and TraceQL queries. The shape is read off the plan's `Filter`
predicates, the `WHERE` / `PREWHERE` the cache keys on; a parse that sits in a
projection or an aggregate argument is never a granule filter. The lowerings
that put one in a filter are the LogQL numeric and bytes label filters
(`toFloat64OrZero`, `toFloat64OrNull`), the TraceQL numeric attribute coercion
(`toFloat64OrNull` over each attribute arm) and PromQL's `le` read over float
bucket series (`isNotNull(toFloat64OrNull(le))`). Plain `toFloat64` is left out
because every lowering that emits it passes a number (a sample value, a count,
a duration, a numeric tuple element), and a number-to-float cast reads no
conversion setting; the plan carries no static types, so the function name is
the signal. `internal/engine`'s lowering test runs each head's emitting query
through the gate, so a lowering that moves its parse out of a filter fails
there.

The `0` is stamped whatever the selection resolved, `off` included, because
the server turns the cache on by default from 25.9; the `1` the
`condition_cache` rule would stamp is withheld on the same plan. That a
per-query `use_query_condition_cache=0` switches the cache off for that query
in both directions was checked on every pinned build rather than assumed: after
an opposite-parsing session primes the cache, cerberus's SQL with the setting
`0` returns the cache-off answer (it does not read the entry), and after
cerberus's SQL runs with the setting `0`, an opposite-parsing session reading
through the cache gets its own cache-off answer (it wrote none), where the same
SQL with the setting `1` poisons that session on every affected build.

## Why joins over `merge()` skip the condition cache on 26.1 through 26.6

A join runtime filter, built from one side of an `INNER JOIN`, can empty
granules of the other side's read before that read's own predicate is
evaluated. When that read goes through `merge()`, the condition cache records
the emptied granules as "no row matches" under the read's predicate, and every
later read of `merge()` with the same predicate skips them, a join or not. Two
joins over `rf2(k, j)` = `('l','x'), ('r1','y'), ('r2','x')` whose left reads
share `WHERE k = 'l'` show it: the first, joining `k = 'r1'`, matches nothing
and its runtime filter empties the left granule; the second, joining
`k = 'r2'`, then counts 0 instead of 1, and so does a plain
`SELECT count() FROM merge(...) WHERE k = 'l'` run after the first join. The
same pair read from the plain table, the pair as a `LEFT JOIN`, and an `ON`
clause with a disjunction all count 1.

Every PromQL vector-vector binary operation over float samples reads both
operands from `merge(currentDatabase(), '^(otel_metrics_gauge|otel_metrics_sum)$')`
and joins them, so two queries sharing an operand poison each other:
`dup_b + dup_a` (no match) followed by `dup_b + dup_b` answered an empty vector
on the affected builds. The guarded joins of `on(...)` and `group_x`, whose
`ON` clause carries the duplicate-series disjunct, did not reproduce it with
the probe's data; the default-matching join does.

The survey ran the plain-SQL pair on every release below, with join runtime
filters at the server default unless noted:

| Line          | Releases probed                                                                                                 | Poisoned                                                                                               |
| ------------- | --------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------ |
| 25.3 – 25.9   | 25.3.14.14, 25.4.13.22, 25.5.11.15, 25.6.13.41, 25.7.8.71, 25.8.33.6, 25.9.7.56                                 | no (no join runtime filters)                                                                           |
| 25.10 – 25.12 | 25.10.7.6, 25.11.1.558, 25.11.9.34, 25.12.11.4                                                                  | no (filters off by default; turned on, the join over `merge()` fails with `NOT_FOUND_COLUMN_IN_BLOCK`) |
| 26.1          | 26.1.12.23                                                                                                      | no at the default; yes with the filters turned on                                                      |
| 26.2          | 26.2.1.1139, 26.2.19.43                                                                                         | yes                                                                                                    |
| 26.3          | 26.3.12.3, 26.3.13.31, 26.3.17.4, 26.3.17.56, 26.3.62.3, 26.3.67.30, 26.3.71.3, 26.3.72.6, 26.3.73.9, 26.3.77.6 | yes                                                                                                    |
| 26.4          | 26.4.3.37, 26.4.4.38, 26.4.5.143                                                                                | yes                                                                                                    |
| 26.5          | 26.5.1.882, 26.5.2.39, 26.5.5.8, 26.5.6.64, 26.5.7.64 (and chDB 26.5.1.1)                                       | yes                                                                                                    |
| 26.6          | 26.6.1.1193, 26.6.8.7                                                                                           | yes                                                                                                    |
| 26.7          | 26.7.1.1315, 26.7.13.12, 26.7.38.18                                                                             | no                                                                                                     |
| 26.8 – 26.11  | 26.8.10.6 through 26.11.2.4                                                                                     | no                                                                                                     |

No release of 26.2 through 26.6 carries a fix, so the range runs from 26.1,
where an operator profile can turn the filters on, to the first 26.7 release.
`test/chserver`'s join runtime-filter test pins the latest release of each
affected line and 26.7.1.1315.

The gate is the shape, not the build, for the reason the conversion gate is:
withholding `condition_cache` on 26.1 through 26.6 would switch the cache off
for every query on the 26.3 LTS line to protect the vector-vector joins. The
shape is an `INNER JOIN` node whose side reads a `chplan.Scan` with
`UnionTables`; the counter windows' prefix joins (LEFT or CROSS) and the trace
joins (plain tables) keep the cache. Holding `enable_join_runtime_filters=0`
on those joins instead was the alternative; it needs a gate setting accepted
only from 25.10 and gives the cache back to the joins at the cost of their
runtime filters, where `use_query_condition_cache=0` is accepted by every
build the defect reaches and stops the join from both reading and writing an
entry.

The cost on 26.3.72.6, over 5.28 million gauge samples (22 metrics × 2,000
series × 120 samples), median of 10 warm runs, with and without the gate:

| Query                                                  | Gated (`=0`)        | Ungated (`=1`)      | Rows read | Peak memory    |
| ------------------------------------------------------ | ------------------- | ------------------- | --------- | -------------- |
| `ccp_m0 / ccp_m1`                                      | 112 – 135 ms        | 113 – 153 ms        | 491,520   | 4.94 MB, both  |
| `ccp_m0 * on(job, instance) group_left ccp_m1`         | 128 – 164 ms        | 131 – 139 ms        | 491,520   | 4.95 MB, both  |
| `max_over_time(ccp_m0[5m]) > on(job, instance) ccp_m1` | 144 ms              | 134 ms              | 491,520   | 5.3 MB, 5.2 MB |

The ranges are the spread across repeated probes on a shared host; the reads
are pruned by the primary key on `MetricName`, so the cache had no granule to
skip and the gate reads the same rows.

## Why `TraceId` reads skip the projection index on a negated conjunction from 25.11 to 26.10

From 25.11 (ClickHouse#81021) the server can filter a part's rows through a
normal projection that was not selected to serve the read, which is how
`proj_trace_id` turns a `TraceId` predicate into a row bitmap. ClickHouse#120286
fixed that analysis for a negated `AND` over the projection key: the negation
was dropped, so the projection index removed exactly the rows the predicate
keeps. TraceQL's `!( … )` over a compound reaches it.
`{ trace:id = "X" && !(trace:id = "X" && span.foo = "nope") }` lowers to
`PREWHERE (TraceId = ?) WHERE … AND not((TraceId = ?) AND (SpanAttributes[?] = ?))`,
and with the projection installed `/api/search` matched none of the trace's 60
spans, every one of which the predicate keeps; the same request with
`optimize_use_projection_filtering=0` matched all of them. The seed is 20,000
traces of 60 interleaved spans, 1.2 million rows. Its parts are each smaller
than the server's default `min_table_rows_to_use_projection_index`, so the
reproduction lowers that threshold to 0 the way `trace_id_bitmap_filter` does;
a production-sized part clears the default on its own.

| Build         | Negated `AND` through `proj_trace_id` |
| ------------- | ------------------------------------- |
| `25.9.7.56`   | clean                                 |
| `25.10.7.6`   | clean                                 |
| `25.11.1.558` | drops every span                      |
| `25.11.9.34`  | drops every span                      |
| `25.12.11.4`  | drops every span                      |
| `26.1.12.23`  | drops every span                      |
| `26.2.19.43`  | drops every span                      |
| `26.3.17.56`  | drops every span                      |
| `26.3.62.3`   | drops every span                      |
| `26.8.36.3`   | drops every span                      |
| `26.9.25.15`  | drops every span                      |
| `26.9.27.3`   | drops every span                      |
| `26.10.2.103` | clean                                 |
| `26.10.3.7`   | clean                                 |

The fix was not backported, so the range spans whole lines.

### The trigger, and why the gate is that shape

The weakening replaces a conjunct the projection cannot compute by `true`, and
under a negation that makes the prefilter stricter than the predicate:
`NOT (TraceId = X AND b)` becomes `NOT (TraceId = X)`, or `NOT true` when no
conjunct is computable. Each variant below was run on `26.3.17.56` as
`{ trace:id = "X" && <e> }`, with the projection threshold at 0, projection
filtering on and the condition cache off, against the 60 spans of trace `X`:

| `<e>`                                      | Matched |
| ------------------------------------------ | ------- |
| `!(trace:id = "X" && span.foo = "nope")`   | 0       |
| `!(span.foo = "nope" && span.bar = "x")`   | 0       |
| `!(duration > 1h && trace:id = "X")`       | 0       |
| `!(trace:id = "Y" && name = "nope")`       | 60      |
| `!(trace:id = "Y" \|\| span.foo = "nope")` | 60      |
| `!(span.foo = "nope" \|\| span.bar = "x")` | 60      |
| `!(trace:id = "Y" \|\| trace:id = "Z")`    | 60      |

A negated disjunction is left intact, and a negated conjunction loses rows
whether or not `TraceId` sits inside it. `!(trace:id = "Y" && name = "nope")`
answered correctly only because the weakened `NOT (TraceId = Y)` happens to
keep every span of `X`. The gate is therefore a `TraceId`-keyed read whose
filter holds a `not(…)` over an `AND` that reads any column other than
`TraceId`: it covers the lucky case too, since its correctness depends on the
literals rather than the shape, and leaves out the negated disjunctions and an
`AND` of `TraceId` tests, which the projection computes in full. A read that is
not `TraceId`-keyed never filters through `proj_trace_id`, so it is out of
scope whatever its filter negates.

Gating the shape rather than the build keeps the projection index on every
other `TraceId` read — the trace-by-id lookup, the search root lookup, the
structure tab and every structural join — on every release from 25.11 through
26.9, both LTS lines included, and keeps an explicit `trace_id_projection`
bootable under `enforcing` there.

### The 25.11 plain lookup

On 25.11 a plain `{ trace:id = "X" }` lost spans through the same read as well
(10 of 60 on `25.11.1.558` and `25.11.9.34`), which `25.12.11.4` no longer
does. Raw SQL on `25.11.1.558` narrows the trigger: `SELECT count() … WHERE
TraceId = X` counts all 60, and any query that also reads a column the
projection does not store (`Timestamp >= …`, `max(SpanName)`) sees 18. It is
the same with `max_threads = 1`, so it is not the parallel-replica race
ClickHouse#89762 fixed, and with the table merged into one part (4 of 60). No
upstream change was identified as its fix.

The exact trigger is therefore a `TraceId`-keyed read through the projection
index that reads any column outside `(TraceId, _part_offset)`. Every
`TraceId`-keyed read cerberus emits reads such a column — no head asks for a
bare count of a trace's rows — so the per-query gate is every `TraceId`-keyed
read, scoped to the 25.11 line by its own range (`[25.11, 25.12.11.4)`). That
is the narrowest gate the shape allows; on 25.11 it amounts to the projection
index being off for cerberus's reads, which is why the operator guidance is to
upgrade.

### Why the stamp does not depend on `trace_id_bitmap_filter`

The server enables projection filtering by default, and a projection, once
added, stays on the table whatever a later selection says: a deployment that
installed `proj_trace_id` and then rolled ClickHouse forward into the range
filters through it whenever a part clears the server's
`min_table_rows_to_use_projection_index` default. So
`optimize_use_projection_filtering=0` rides the affected shape whether or not
`trace_id_bitmap_filter` resolved, and under `off` too. The setting only
governs filtering through a projection the read did not select; the
aggregating metric-catalog projections are chosen to serve a read, a separate
mechanism it does not switch.

The real-server test checks the projection index is really used on the shapes
left ungated, not only that the setting keeps its default: the plain lookup's
ProfileEvents count an `IndexBinarySearchAlgorithm` analysis, which only
`proj_trace_id`'s `TraceId`-first key admits for that predicate (the table's
own key leads with `ServiceName`), and the same lookup with projection
filtering off counts none.

## Why defect gates are per query shape where the trigger allows it

A build-wide range withholds a feature on every query of every deployment on
that build. For the three defects above that cost was out of proportion to the
trigger: it would have switched the condition cache off on every build before
26.9 — both LTS lines, the 26.8 the Helm chart bundles included — withheld the
auto-selected `trace_id_bitmap_filter` from 25.11 through 26.9, and failed boot
on an explicit `trace_id_projection` under `enforcing` on those releases, to
protect a handful of query shapes. Each of these defects has a trigger the
lowered plan shows, so each is gated on the queries of that shape with the
setting that switches the mechanism off for one query, and the operator-facing
change is none on every other shape.

The build-wide ranges stay where the trigger is not in the plan:
ClickHouse#105686 and #107145 poison the cache through what another query or
another user does (a skip index dropping marks before `PREWHERE`, a row
policy), so no property of cerberus's own query predicts which entry is
poisoned.

A shape defect is decided across the fleet the same way as the analyzer
posture, and for the same reason: a query of the defective shape can land on
any reached node, so one node on an affected build is enough to put the defect
in force, and only a complete pass with every node outside the range lifts it.
It is a fact about the server, not a selection, which is why `off` carries it
like `auto`.

## Why a gate's setting is stamped on a mixed fleet

cerberus refuses at startup a server older than 26.3, but a fleet can still mix
a node too old to know a gate's setting with a node inside a defect's range: an
older address can appear after startup, and `CERBERUS_REQUIREMENTS_CHECK=false`
turns the refusal into a warning. Cerberus sends every
per-query setting through clickhouse-go's settings path over the native
protocol, and clickhouse-go v2 marks each such setting important; a server
that does not know an important setting rejects the whole query. Sent that way
through `chclient`, against real servers:

| Build        | `use_query_condition_cache=0` | `optimize_use_projection_filtering=0` |
| ------------ | ----------------------------- | ------------------------------------- |
| `24.8.14.39` | code 115, `Unknown setting`   | code 115, `Unknown setting`           |
| `25.3.14.14` | accepted                      | code 115, `Unknown setting`           |
| `25.4.13.22` | accepted                      | code 115, `Unknown setting`           |
| `25.5.11.15` | accepted                      | code 115, `Unknown setting`           |
| `25.6.13.41` | accepted                      | accepted                              |
| `25.10.7.6`  | accepted                      | accepted                              |

`test/chserver`'s `TestShapeDefectGates_SettingFloors` pins the 24.8, 25.3
and 25.10 rows; the 25.4 to 25.6 rows were run once to place the projection
setting's floor at 25.6.

What makes stamping safe is that every affected range starts at or above its
gate's first accepting release (`TestShapeDefects_RangesStartAtOrAboveTheirSetting`):
a defect cannot predate the mechanism the setting switches off. A node too old
for the setting therefore never answers the gated shape wrong; it rejects it.
Every other node answers it correctly, so a mixed fleet keeps answering the
shape on every node but the old one, and no node ever returns wrong rows.
`TestShapeDefectGates_MixedFleetNeverAnswersWrong` runs that fleet — 24.8
beside an affected 26.3 build — through the production handlers.

The raw rejection would reach the caller as an opaque `ClickHouse rejected
the query` that names neither the defect nor the remedy, so chclient
recognises `UNKNOWN_SETTING` for a gate setting and reports the setting, the
defects it avoids and the release to upgrade the node to. It stays a 502, the
status of every ClickHouse rejection: the failure is on the server side, and
the node that raised it is the one to act on.

Rejected alternatives:

- **Refuse the shape on such a fleet.** Cerberus would fail every query of the
  gated shape before dispatch, with one deterministic error, whenever an
  affected node and an old one were both reached; under the condition-cache
  override, every query. That gains no correctness — the old node never
  answers wrong, and the affected node answers right with the setting — and
  cuts the shape's availability on the fleet to zero, or the whole gateway's
  under the override.
- **Decide per node.** The setting would go only to the nodes that know it.
  Cerberus cannot route that way: one driver pool picks the node per
  connection, and replicas behind `clusterAllReplicas`, a `Distributed` table
  or a load balancer are reached through whichever node the connection landed
  on.
- **Skip the gate when a node is too old.** The affected node answers the
  defect's shape wrong, with no error — the outcome the gates exist to
  prevent.

## ClickHouse 26.10 wrong-result fixes no cerberus query reaches

The 26.10 release fixed several other wrong-result defects in mechanisms
cerberus enables. Each was checked against cerberus's emitted SQL and DDL, and
where a shape came close it was run against an affected build:

- **ClickHouse#119823, a join runtime filter's condition-cache verdict.** The
  defect writes a cache entry for a `PREWHERE` that carries a join runtime
  filter, on 26.9 before `26.9.23.15`. Cerberus's TraceQL structural joins do
  plant `__applyFilter` in the left read's `PREWHERE`, but the residual filter
  there holds a `globalIn(tuple(TraceId, SpanId), …)` set membership the cache
  writer refuses, so no entry is written: every structural operator on
  `26.9.22.3` left the cache empty except `<<` and `>>`, whose one entry is
  benign, and a live-ingest rerun that inserted the roots after priming matched
  the cache-off answer. PromQL binary operators keep the runtime filter in a
  filter step above the read, a shape the cache already declines.
- **ClickHouse#122538 / #122617, top-K cache entries.** Both need `SAMPLE` or
  mutations applied on the fly; cerberus emits no `SAMPLE`, issues no
  mutation or lightweight update, and never sets `apply_mutations_on_fly` or
  `apply_patch_parts`. Top-K recording (ClickHouse#114659) is not in any
  released line before 26.10.
- **ClickHouse#124442, a sparse column expanded under lazy materialisation of
  a JOIN.** Lazy materialisation across a JOIN arrived with ClickHouse#122682,
  backported only to 26.10, which already carries the fix; no released build
  has the one without the other.
- **ClickHouse#124022, a partial projection with
  `query_plan_remove_unused_columns=0`.** The defect is in reading through a
  normal projection that serves the read. `proj_trace_id` stores only
  `(TraceId, _part_offset)` and no cerberus read selects only those columns;
  the metric-catalog projections are aggregating, a different path; cerberus
  never sets `query_plan_remove_unused_columns`, whose default is 1. The
  upstream reproduction does not reproduce on `26.3.62.3`, `26.8.10.6` or
  `26.8.36.3` either.
- **ClickHouse#124303, minmax and set index verdicts across `AND` / `OR`.**
  The shift needs an atom the index cannot convert — a non-monotonic function
  chain or an unconvertible constant — over a minmax- or set-indexed column.
  Cerberus's indexed columns (`Duration`, `TimeUnix`,
  `AggregationTemporality`) are only ever compared directly against constants.
  Thirteen TraceQL `||` shapes over `duration` and `status` returned the same
  answer with `use_skip_indexes` on and off on `26.3.62.3`, where the upstream
  reproduction does reproduce (0 rows against 667).

## Why every cancelled dispatch kills its own statement

The cancellation probes drive a `double_exponential_smoothing` over one series
whose samples all fall in the window (one `arrayFold` call) and a PromQL
selector over a label name tens of millions of characters long that all need
`replaceRegexpAll` normalization. In the exploratory runs, under a 1 s
`max_execution_time`, `26.6.8.7` ran the fold for 9.7 s and `26.7.13.12`
stopped it at 1.05 s; a 20 MB label name ran 2.3 s on `26.6.1.1193` and
2.6 s on `26.7.13.12` against a 1 s limit, and stopped at 1.01 s on
`26.8.1.2041`.

The probes also showed that a client disconnect was not bounded even on the
fixed builds. A cancelled clickhouse-go dispatch sends `ClientCancel`, which
ClickHouse notices only between pipeline blocks, not inside a long function
call, while the in-function checks the upstream fixes added honour `KILL QUERY`
and `max_execution_time` only. Before cerberus killed every cancelled dispatch,
the single-shard path — the default deployment — freed the request's admission
slot and its connection while the fold or replacement ran to completion, on
every build; only the data-shard fan-out gate already issued `KILL QUERY`. The
cost of the kill is one extra statement per cancelled dispatch, and a wait
bounded by the kill timeout before the release proceeds when the server cannot
interrupt the call or the kill itself queues for a pooled connection — the
honest account of a slot whose work is still running.

A dispatch cancelled before the driver got the server's answer — still waiting
for a pooled connection, a dial, or the send — issues no kill. Under pool
saturation the kill would queue for the same pool the dispatch was waiting on,
holding the admission slot for the full timeout to kill a statement that never
existed.

The probes size their own workload. The same seed ran in 5.7 s on one build
and 10.9 s on another, and about twice as fast on a CI runner as on a
developer host, so a fixed seed that suits one substrate starves another: on
CI a fixed fold left 1.9–3.5 s of work at the cancellation, too little to tell
the outcomes apart. Each shape is therefore calibrated per build: seeded at a
base size, run uncancelled, and re-seeded in proportion until the run takes
about 10 s, within a size bound. The server runs at half a CPU during these
probes. The functions are single-threaded, so the throttle stretches one call
without growing it, and growing the fold instead costs about 4 KiB of memory
per sample — two concurrent siblings at the size a fast runner needs would not
fit — while its own teardown after an interrupt grows with it: unthrottled at
700,000 samples, interrupted siblings took 2.5 s to end.

The verdict is relative to the work that was left at the cancellation: an
interrupted call must end within a quarter of it, an uninterrupted one no
sooner than half of it. Observed: interrupted calls ended within 0.14 of the
remainder, uninterrupted ones after 0.7 or more. A fixed threshold would have
to be retuned per substrate; a relative one scales with the calibrated work.

`KILL QUERY` on one's own query is allowed under `readonly = 1` and
`readonly = 2`, so a read-only cerberus user can issue it.

## Why `ts_grid_range` is auto-enabled, and the scan-order gate that was not shipped

A prod-data validation proved the native path result-correct (more correct than
the buggy fan-out for `rate`) at flat memory, so `auto` picks it by version.

An order-independent scan-side gate exists and is sound, but
[#2924](https://github.com/tsouza/cerberus/issues/2924) measured it at a
~2.1-2.4x wall-clock tax on this exact path even under the best-case ORDER BY
alignment, for no memory benefit, and closed without shipping it (see
`chsql.nativeTSGridFn`'s own "Verdict on the scan-order gate" doc for the full
measurement). The only remaining path is an upstream ClickHouse report, which
needs authorization this repo has not given.

## Why `ts_grid_changes` is permanently opt-in, and why its floor is 25.9

Tracked as [#1721](https://github.com/tsouza/cerberus/issues/1721), closed by
making the feature permanently opt-in (`autoSelect: no`) rather than waiting on
an upstream fix: the divergence lives inside the ClickHouse builtin, which
cerberus cannot patch, so `CERBERUS_CH_OPTIMIZATIONS=ts_grid_changes` must be
listed explicitly and `auto` never selects it.

A 25.6 floor would mis-advertise support on 25.6-25.8 servers and 502 with
ClickHouse error code 46, `Function with name timeSeriesChangesToGrid does not
exist` — an absent `timeSeries*ToGrid` member is reported as an unknown
FUNCTION, not as `UNKNOWN_AGGREGATE_FUNCTION` (verified against 25.7 and 25.8
servers).

## Why `ts_grid_deriv` / `ts_grid_predict_linear` pin the family's 25.9 floor

Their aggregates (`timeSeriesDerivToGrid` / `timeSeriesPredictLinearToGrid`)
shipped in ClickHouse **25.8** (PR #84328) — a quarter EARLIER than
changes/resets — but the registry pins them to the family's shared **25.9**
floor (the left-open-window fix, PR #86588) so one probed capability verdict
governs every member.

The native == fan-out numeric differential (a Float64 fit, so ULP-close rather
than bit-identical) is proven on a `>= 25.9` server in the prod/e2e lane, not
on the sub-25.9 chDB CI substrate, where the version gate keeps both on the
fan-out; the always-on SQL-shape goldens (`native_deriv_range_step.txtar`,
`native_predict_linear_range_step.txtar`) pin the native emit unconditionally.

## Why `ts_grid_recollapse` splits the grid into `-State` / `-Merge`

On a reference deployment's heaviest APM range query — 35,094 raw series over a
300s window — this is **-28.5% CPU time (1.40x)**: 310.3 CPU-seconds down to
221.9. Wall time on the same paired runs moved 28.0s to 19.8s, but wall and CPU
diverge with concurrency and shard count, so the resource saving is the claim
rather than the latency.

The `-State`/`-Merge` pair is load-bearing rather than incidental. Key
sanitisation is **non-injective**: those 35,094 raw series shape onto 33,557
output series, and the colliding groups are frequently time-disjoint with a
splice gap smaller than the range window, so grid anchors near a splice have
windows straddling both halves. Prometheus `rate()` is defined over the POOLED
sample set at each anchor, which is what merging partial states computes;
combining two FINISHED grids arithmetically is a different number, wrong at 481
of 93,757 points on that query and NULL where one half holds fewer than two
samples.

### Where the 25.9 floor comes from, and the merge-exactness probe

The **25.9** floor is INHERITED from `ts_grid_range` rather than independently
derived: with `ts_grid_range` off there is no native node to defer anything
past, so that feature's floor is the effective one and nothing about the
re-collapse raises it. Merge exactness is not the binding constraint. The
exactness probe compares one pooled pass against a merge of two per-group
partial states, over samples split into two time-disjoint halves whose splice
gap is smaller than the range window, so the grid anchors near the splice
straddle both halves:

```sql
-- pooled
SELECT timeSeriesRateToGrid(start, end, 60, 300)(ts, val) FROM src
-- merged
SELECT timeSeriesRateToGridMerge(start, end, 60, 300)(st) FROM (
  SELECT timeSeriesRateToGridState(start, end, 60, 300)(ts, val) AS st
  FROM src GROUP BY raw)
```

Executed against 25.8.28.1, 25.9.7.56, 26.1.12.23, 26.2.19.43, 26.3.17.56,
26.4.5.143 and 26.5.6.64 (no 26.0 image is pullable, so that version is
bracketed by its neighbours) in each of three data regimes — time-disjoint,
interleaved, and counter-reset-straddling — the merged grid equals the pooled
grid in all 21 cells. The reset-straddling regime yields a grid that DIFFERS
from the other two, which is what shows the reset correction is applied through
the merge rather than skipped. The floor is therefore the same one every other
family member pins, so one probed capability verdict still governs the whole
set.

## What `ts_grid_histogram` measured, and where its floor comes from

Measured against a real ClickHouse 26.6 at realistic scale, same rows read
(~88-89k), 121 anchors, 5m window: the array fold takes 4,123 ms / 3.411 GB
peak / 51.5 CPU-s, the native aggregate 148 ms / 0.130 GB peak / 0.4 CPU-s —
**28x faster, 26x less memory, 129x less CPU**.

The **25.9** floor is INHERITED from the family rather than independently
derived: the shape rides the same `timeSeriesRateToGrid` `ts_grid_range` pins,
so it inherits that feature's binding constraint (the left-open / right-closed
membership window, upstream PR #86588). The presence aggregate is a
`ts_grid_resets` sibling from PR #86010, released in the same 25.9, so the
floor is unchanged either way.

## Why `quantile_prom_histogram` is opt-in, and where its cardinality ceiling comes from

A real-CH differential (`internal/chsql`'s
`TestHistogramQuantile_RankWalkNative_DifferentialRealCH`) confirmed exact
agreement with the legacy walk across representative bucket layouts (a normal
crossing, a duplicate-bound layout, the equal-length/no-overflow-rung shape, an
empty histogram, a first-bucket non-positive upper bound, and an all-zero-count
histogram) and the full phi domain (below range, the two saturating edges,
interior crossings, above range, and a runtime NaN phi).

`AutoSelect` is `false`: correctness parity is proven, but a real-scale
measurement (25.10.7.6, a real OTel classic-histogram export) found a genuine
performance TRADEOFF, not just an unproven new floor — the ORIGINAL emission's
`ARRAY JOIN` multiplied row count by the bucket-ladder length before `GROUP BY`
collapsed it back down, which the legacy walk never does. At real-world
dashboard scale (3,677 series) the native path was ~2x faster at equal memory;
at high series cardinality (73,540 series, ~880k post-unnest rows) wall time
stayed roughly even but memory grew ~3.3x. A follow-up real-ClickHouse 25.10
measurement at four additional cardinality points between those two (the same
real sample, synthetically fanned out) found memory crossed above the classic
walk's between roughly 18,000 and 22,000 series (~215k-265k post-unnest rows at
this sample's 12-bucket layout) and kept growing roughly linearly with series
count past that point ([#2790](https://github.com/tsouza/cerberus/issues/2790)
PR 1).

A second real-ClickHouse 25.10 measurement, run after rewriting the emission to
the BOUNDED-window shape above (#2790 PR 2), found the native path's OWN peak
memory drops ~1.5x-2x at every one of five cardinality points re-tested (3,677
through 73,540 series) relative to the original unbounded emission, because the
`ARRAY JOIN` now unnests a small constant number of rungs per row instead of
the whole ladder. The tradeoff shrinks rather than disappears — a per-row rank
search plus a narrower `ARRAY JOIN` still costs more than the classic walk's
pure array-expression form once cardinality is high enough — so `AutoSelect`
stays `false`.

The operator-facing ceiling is 1.5x PR 1's original ~15,000-series guidance,
taking the CONSERVATIVE (1.5x) end of the measured ~1.5x-2x memory-reduction
range so an operator whose workload sits at the low end of that range still has
real headroom; up to ~30,000 series is achievable in the best-measured (2x)
case, but is not the safe default to design around. See
[#2790](https://github.com/tsouza/cerberus/issues/2790) for the full numbers
and methodology from both PRs.

## Why a bounded search's drain tests a scalar, and when

A bounded Tempo search ranks the matching spans' traces in a subquery and
drains the chosen ones from the same scan. Four drains were measured: an outer
filter over the scan statement (`SELECT s.* FROM (<scan>) AS s WHERE TraceId
GLOBAL IN (<top-N>)`, the v1.24.0 shape), the scan statement with `TraceId
GLOBAL IN (<top-N>)` appended to its `PREWHERE`, the scan statement with the
chosen traces bound once as a scalar and `has(<scalar>, TraceId)` in its
`PREWHERE` (`search_drain_scalar_traces`), and that scalar carrying the chosen
traces' earliest and latest timestamp as well, with `PREWHERE` bounding
`Timestamp` by them before the trace id (`search_drain_trace_bounds`).

### The outer filter and the `PREWHERE` set

Which of the first two reads less depends on the data, not only on the server.
On 26.2 and 26.3 the server does not skip granules by the TraceId skip index
for a `PREWHERE` set, so the `PREWHERE` placement reads the trace id of every
granule the span filter keeps. The outer filter's set does skip them, but the
outer filter reads every column of each granule it keeps. On the
`test/chserver` probe's data, where a chosen trace's spans sit in few
granules, the outer filter read less; on spans whose error rows are scattered
through every granule, the skip index keeps every granule and the outer filter
read the most. A main branch that picked the outer filter on 26.2 and 26.3
read 156.8 MB for `{ status = error } | by(resource.service.name)` on
26.3.17.56, against 124.2 MB for the `PREWHERE` set and 120.9 MB for v1.24.0
([#4513](https://github.com/tsouza/cerberus/issues/4513)). In the
`test/chserver` scattered seed the outer filter read 104,086,706 bytes for that
search against 71,351,022 for the set, and 116,324,378 against 73,346,116 for
`{ status = error }`.

### The scalar ids

The scalar is a constant by the time the scan runs, and 26.2 and 26.3 skip
granules by the skip index for a constant in `PREWHERE`. It reads what a second
statement with the chosen ids as a literal list reads, in one statement and one
round trip: on the probe's data, with the condition cache off, `{ kind = server
} | by(name)` read 18,816,903 bytes, against 21,988,586 for the outer filter
and 23,722,059 for the `PREWHERE` set. From 26.4 the server skips granules
for the set as well, and the scalar ids read the same bytes as the set. So
`search_drain_scalar_traces` is auto on 26.2 and 26.3 only.

### How a row is tested against the scalar

The first scalar drains tested each row with `has(<scalar>, TraceId)`. `has()`
over a constant array compares the row's trace id with every chosen id in
turn, so its cost per row grows with the limit, and at Tempo's largest limit
(1,000) it dominated the search. On 26.3.17.56, over the probe-shaped seed of
200,000 traces of 5 spans in 30 minutes, `{ kind = client }` at limit 1,000
spent 15.4 s of CPU against 0.87 s for the `GLOBAL IN` set, and 2.6 s against
0.75 s at limit 200; at limit 20 the two were close (0.83 s against 0.70 s).
The bounds drain tests fewer rows, since the timestamp bounds run first, and
`{ kind = client } | by(name)` stayed within 6% of the set at every limit
([#4531](https://github.com/tsouza/cerberus/issues/4531)).

Both drains now test a row with `TraceId IN (SELECT arrayJoin(<scalar ids>))`:
a set the server builds once from the scalar, which it looks each row up in,
followed by `indexHint(has(<scalar ids>, TraceId))`. `indexHint` hands its
argument to the index analysis, which keeps skipping granules by the trace id
skip index for the constant ids, and evaluates to 1 for every row, so `has()`
never runs per row. Without the `indexHint` the set alone reads what the
`PREWHERE` set reads on 26.3 (84.2 MB against 77.9 MB for `{ kind = client }`
at limit 1,000). The set reads its ids from the scalar, not from the ranking,
so the ranking still runs once; a `GLOBAL IN (<top-N>)` beside the scalar runs
it twice and read 115.1 MB on the same search.

On 26.3.17.56, whole search (both statements), median of 5 alternated runs, ms
of wall time / ms of CPU / MB read; "per-row has()" is the drain before the
fix for #4531, "set from scalar" the drain above:

| search, limit                         | `GLOBAL IN` set   | per-row `has()`      | set from scalar   |
| ------------------------------------- | ----------------- | -------------------- | ----------------- |
| `{ kind = client }`, 20               | 363 / 697 / 114.4 | 406 / 826 / 96.9     | 385 / 636 / 96.9  |
| `{ kind = client }`, 200              | 461 / 745 / 123.3 | 997 / 2614 / 109.4   | 326 / 685 / 109.4 |
| `{ kind = client }`, 1000             | 535 / 867 / 144.0 | 6305 / 15388 / 137.7 | 416 / 819 / 137.7 |
| `{ kind = client } \| by(name)`, 20   | 450 / 647 / 110.8 | 346 / 602 / 89.0     | 248 / 592 / 89.0  |
| `{ kind = client } \| by(name)`, 200  | 621 / 724 / 119.7 | 560 / 686 / 97.8     | 442 / 678 / 97.8  |
| `{ kind = client } \| by(name)`, 1000 | 305 / 754 / 140.4 | 545 / 795 / 118.5    | 425 / 757 / 118.5 |

Every drain answered the same traces on each line. The set from the scalar
reads the bytes the per-row `has()` read on 26.3, and on every server it reads
one byte more than before, the `system.one` row its `SELECT arrayJoin(...)`
reads. On 24.8 it reads the `GLOBAL IN` set's bytes plus that byte, where the
per-row `has()` read more than the set (28,468,699 against 22,826,263 bytes for
`{ kind = server }` on the probe's data). Explicitly listed on 26.8.36.3, the
set from the scalar ran `{ kind = client }` at limit 1,000 in 226 ms and 607 ms
of CPU, against 3,483 ms and 13,902 ms under the per-row `has()` and 191 ms and
581 ms under the auto `GLOBAL IN` set. `test/chserver`'s
`TestSearchTraceLimitScalarDrainCPUAtMaxLimit` holds the scalar drains on
26.3.17.56 to at most twice the set's CPU at limit 1,000; the per-row `has()`
spent 29 times it there.

`TraceId IN <scalar>`, the scalar itself as the `IN` operand, is not that set.
24.8 rejects it (`Function 'in' is supported only if second argument is
constant or table expression`), and with 1,000 chosen ids over 4M rows on 26.3
it took 62-79 s against 21-29 s for `has()` and 0.17-0.3 s for a `GLOBAL IN`
subquery.

### The timestamp bounds

When the search ranks over the spans it drains (a search with a `by()` or
`coalesce()` stage, whose `SearchTraceLimit` has no `Rank`), every span the
drain keeps is a span the ranking read of a chosen trace, so it lies between
the earliest and latest timestamp of those spans. The ranking picks the traces
that start last, so a `PREWHERE` step on `Timestamp` drops the rows of the
traces that started earlier before the trace id is read. It needs both bounds:
over a window that ends before the table does, a lower bound alone keeps the
rows after the chosen traces end, because the request window sits in the
scan's `WHERE`. On the scattered seed over a 10-minute window in the middle of
the data, `{ status = error } | by(resource.service.name)` read 67,296,899
bytes with the lower bound only, against 63,057,259 with the scalar ids alone
and 48,755,928 with both bounds.

The bounds read fewer bytes than the set and the scalar ids on every line
measured, 24.8 to 26.8. The latest timestamp costs one more `max` per ranked
trace: over 100,000 traces, `{ kind = server } | by(name)` over 1 h peaked at
35.8 MiB on 26.8 against 31.6 MiB for the set drain, and 60.9 MiB against
58.9 MiB on 26.3; with the lower bound only it peaked at the set's 31.8 MiB. A
plain span search ranks over a narrower window than it drains, so a chosen
trace can have matching spans outside the ranked ones and no bound applies.

### Why both are auto on 26.2 and 26.3 only

Only on 26.2 and 26.3 does the `GLOBAL IN` set read more bytes than v1.24.0's
drain, which is the regression the scalar drains exist to remove. From 26.4 the
set reads fewer bytes than v1.24.0 on every search measured but one, `{ status
= error } | by(resource.service.name)` over 10 minutes on 26.8 (116,122,991
against 115,682,673), and the bounds' further byte saving comes with the
ranking's extra peak memory above, so auto keeps the set drain there:
26.4 and later run the statement they ran before the scalar drains existed,
with the same bytes and memory. 24.8 is below the minimum supported release
and keeps the set drain too. An operator who wants the bytes on another line
lists either feature explicitly.

### Measurements

Limited-search bytes of `TestSearchTraceLimitDrainPlacementAutoReadsNoMore`'s
searches, condition cache on and warm, with each row tested against the scalar
through the set built from it: `PREWHERE` set / scalar ids / scalar with the
timestamp bounds. A and B run on the probe's seed: A is `{ kind =
server } | by(name)`, B `{ kind = server }`, a plain span search the bounds do
not apply to (set / scalar ids). C, D and E run on the scattered seed: C is `{
status = error } | by(resource.service.name)` over every trace, D the same over
a 10-minute window a sixth of the way in, and E `{ status = error }` (set /
scalar ids):

| server     | A                                    | B                       | C                                    | D                                    | E                       |
| ---------- | ------------------------------------ | ----------------------- | ------------------------------------ | ------------------------------------ | ----------------------- |
| 24.8.14.39 | 21,530,625 / 21,530,626 / 19,768,996 | 22,826,263 / 22,826,264 | 75,292,906 / 75,292,907 / 57,508,153 | 72,187,433 / 72,187,434 / 54,706,811 | 77,921,532 / 77,921,533 |
| 26.3.17.56 | 23,064,645 / 18,159,490 / 16,712,356 | 24,048,667 / 19,143,512 | 71,351,022 / 65,750,139 / 51,200,362 | 69,837,339 / 63,057,260 / 48,755,929 | 73,346,116 / 67,745,233 |
| 26.4.5.143 | 18,159,489 / 18,159,490 / 16,712,356 | 19,143,511 / 19,143,512 | 65,750,138 / 65,750,139 / 51,200,362 | 63,057,259 / 63,057,260 / 48,755,929 | 67,745,232 / 67,745,233 |
| 26.8.36.3  | 17,851,517 / 17,689,316 / 16,242,182 | 18,673,337 / 18,673,338 | 65,750,138 / 65,750,139 / 51,200,362 | 63,057,259 / 63,057,260 / 48,755,929 | 67,745,232 / 67,745,233 |

Every drain answers the same rows on every line.

The outer filter against the `PREWHERE` set, on the probe's data, before the
scalar was measured. Each cell is the median of 7 alternated runs:

| server      | `{ kind = server } \| by(name)` | `{ kind = server }`     |
| ----------- | ------------------------------- | ----------------------- |
| 24.8.14.39  | 24,687,572 / 21,136,043         | 27,293,196 / 22,431,681 |
| 24.10.4.191 | 24,687,572 / 21,136,043         | 27,293,196 / 22,431,681 |
| 25.3.14.14  | 24,687,572 / 21,136,043         | 27,293,196 / 22,431,681 |
| 25.8.33.6   | 23,091,717 / 19,946,465         | 25,593,085 / 21,190,263 |
| 25.12.11.4  | 21,287,877 / 18,142,625         | 23,267,389 / 19,126,647 |
| 26.1.12.23  | 21,287,877 / 18,142,625         | 23,267,389 / 19,126,647 |
| 26.2.19.43  | 20,989,162 / 23,001,163         | 22,968,674 / 23,985,185 |
| 26.3.12.3   | 20,989,162 / 23,001,163         | 22,968,674 / 23,985,185 |
| 26.3.17.56  | 20,158,646 / 22,170,647         | 22,138,158 / 23,154,669 |
| 26.3.67.30  | 20,989,162 / 23,001,163         | 22,968,674 / 23,985,185 |
| 26.4.5.143  | 20,989,162 / 18,096,007         | 22,968,674 / 19,080,029 |
| 26.5.7.64   | 20,989,162 / 18,096,007         | 22,968,674 / 19,080,029 |
| 26.6.8.7    | 20,518,988 / 17,625,833         | 22,498,500 / 18,609,855 |
| 26.8.36.3   | 20,602,231 / 17,689,315         | 22,581,743 / 18,673,337 |

`{ kind = server } | by(kind) | coalesce()` reads what `{ kind = server }`
reads on every line. A spans table with `map_serialization_version =
'with_buckets'` reads the same bytes as the flat one on 26.4, 26.5, 26.6 and
26.8. Both placements answer the same rows on every line.

## Why `map_bucketed_serialization`'s floor is 26.4 rather than 26.3

**Version floor is 26.4, not the 26.3 the upstream backport (v26.3.2.3-lts)
technically landed in**: this registry compares `(major, minor)` only, and
26.3.0/26.3.1 lack the feature, so a "26.3" floor would wrongly claim they have
it.

## Why `column_statistics` is opt-in

**PREWHERE reordering IS verified, not merely claimed**: the issue itself
flagged as unverified "whether statistics-based condition reordering hooks into
cerberus's explicitly written PREWHERE clause (vs only the WHERE→PREWHERE move
optimizer)"; upstream RFC
[ClickHouse#53240](https://github.com/ClickHouse/ClickHouse/pull/53240) ("use
statistic to order prewhere conditions better") confirms
`allow_statistics_optimize` reorders an ALREADY-multi-condition PREWHERE
clause's own conjuncts by statistics-derived selectivity — exactly cerberus's
own emission shape, not only the promotion decision. `AutoSelect` is still
`false`, though: the Cloud gap remains, the real-world MAGNITUDE of a PREWHERE
reorder or a join-side pick on cerberus's own production query shapes is not
yet measured, and a plan-shape change from better join-side selection could
interact with the solver's calibrated fanout-guard constants the way spill
settings did in [#2665](https://github.com/tsouza/cerberus/issues/2665) —
real-world calibration questions this feature alone cannot answer, so enabling
it is a deliberate operator choice pending that evidence.

## Why `join_spill` exists, and why it stamps an explicit byte bound

`join_spill` closes the last gap in the "spill settings only protect GROUP
BY/sort" pain point: join memory was previously backstopped only by throwIf
cardinality guards (`VectorJoin`'s own `ManyToManyMatchMessage`) and structural
shape restrictions, neither of which bounds memory, so a big hash build could
hit a destructive `MEMORY_LIMIT_EXCEEDED` (code 241) abort.

**Version floor is 26.4**: `max_bytes_before_external_join` carries an
EXPERIMENTAL marker at introduction and is treated as production-grade from
26.5, where its ratio- default sibling
(`max_bytes_ratio_before_external_join=0.5`) ships — this registry entry pins
the floor to 26.4, where the setting first exists to stamp, and separately
marks `Stability` as `experimental` to keep that honestly reflected here.

**Explicit stamp, not the ratio default**: a ratio setting is silently ignored
when no server/user memory limit is configured — the same failure mode
[ClickHouse#76740](https://github.com/ClickHouse/ClickHouse/issues/76740)
documents for the analogous group_by ratio — so cerberus cannot rely on it
regardless of an operator's ClickHouse profile.

## Why `distinct_spill` is ungated, explicit, and opt-in

Before ClickHouse 26.9 a `DISTINCT` had no spill path. It held every distinct
key in an in-memory hash set, and neither the group_by nor the sort threshold
reached it, though an earlier `spill.go` comment claimed they covered TraceQL
structural `DISTINCT`.

**Floor 26.9, from the upstream history.**
[ClickHouse#116569](https://github.com/ClickHouse/ClickHouse/pull/116569)
merged to master on 2026-09-17. Its 26.9 backport, #120572, merged the same
day, and the compare API reports `v26.9.1.1629-stable`, the line's first
release, as ahead of the backport's merge commit. No 26.8 backport exists:
26.8.36.3, the newest 26.8 LTS checked, rejects the setting with code 115.
`test/chserver` pins 26.8.10.6, 26.9.1.1629 and 26.9.25.15.

**No plan-shape gate.** `join_spill` gates on `chplan.HasJoin`, because a join
is a plan node. A `DISTINCT` is a modifier the emitter adds inside several
lowerings: the structural closures, the set-operation subqueries, and the
lag-adjacency dedup. No `planShapeFacts` predicate names all of them, and a
predicate that missed one would leave that shape's hash set unbounded.
Without a gate the stamp costs nothing elsewhere, because only a `DISTINCT`
transform reads it.

**Explicit byte value, not the native ratio.** 26.9 also ships
`max_bytes_ratio_before_external_distinct=0.5`, enabled by default. The ratio
is taken of the memory left under the strictest server or user limit when
the pipeline is built. `max_memory_usage` does not take part, and the ratio
has no effect when neither limit is set. Cerberus aborts a query at its own
per-query cap, so the threshold is sized from that cap.

**Opt-in until the quickstart reaches 26.9.** The stamp turns an abort near
the cap into a disk-backed completion, which is the posture `join_spill`
auto-selects on. Check (d) of `clickhouse-version-sync.mjs` requires the
quickstart's ClickHouse to meet every `AutoSelect` floor. The quickstart is
the 26.8 LTS. Flipping `AutoSelect` is tracked in
[#4014](https://github.com/tsouza/cerberus/issues/4014).

**Measurements on 26.9.25.15** (container capped at 2 CPUs and 8 GiB):

- A plain `SELECT DISTINCT` of 30M two-string keys under a 256 MiB cap
  aborts with code 241 in `ExternalDistinctTransform`. With a 128 MiB
  threshold it completes.
- A recursive CTE whose anchor is that `DISTINCT` (30M rows, `count()`
  outside) still aborts with the threshold stamped, but in
  `RecursiveCTESource`. `system.query_log` records 14
  `ExternalDistinctWritePart`, so the anchor's `DISTINCT` did spill. At
  5M–10M rows under a 512 MiB cap it aborts without the threshold and
  completes with it. At 15M rows it aborts either way.
- A recursive step that produces 5M distinct rows from a one-row anchor
  aborts under a 512 MiB cap without the threshold. With a 256 MiB threshold
  it completes, peaking at 311 MiB with 4 spilled parts.
- The `test/chserver` probe runs 1.5M root/child trace pairs through
  `{ resource.service.name = "frontend" } > { resource.service.name = "api" }`
  under a 1 GiB cap. Without the stamp it aborts with code 241 in
  `CreatingSetsTransform` (would use 1.08–1.09 GiB). With it, it completes
  at a peak of about 976–979 MB with 7 spilled parts. Run to run the peaks
  varied by under 0.5%. The probe fails without the stamp at every size from
  1.25M to 2M pairs. At 2M pairs it aborts with the stamp too. Its
  `DISTINCT` feeds a `GLOBAL IN` set of the same rows, which the threshold
  does not bound.

**Why seven measured Tempo tag-discovery shapes go without the threshold.** The set is
the statements a spill was measured to harm, not a shape rule.
`test/chserver`'s `TestDistinctSpill_WithheldShapesAnswer` drives each
through the handler over 1M spans carrying unique 256-byte values on
26.9.25.15. It measures on one thread. The unspilled peak P is the largest of
three runs under a 4 GiB cap. For each cap in 1.11, 1.2, 1.4 and 1.6 × P,
in order, the test first measures the request's own peak under that cap's
settings (the largest of three runs, memory limit lifted) and passes over
the cap unless it clears that peak by 1.10. It then forces the threshold to
half the cap, on one thread, on the server's default thread count (two in
the test container) and on 16 threads, and passes over the cap unless all
three abort with code 241. The first cap that passes both is the one the
request as dispatched must answer under. Three runs of the test measured:

| Statement                                         | Unspilled peak P | Cap chosen      | Threshold forced at the cap | As dispatched: cap / its peak |
| ------------------------------------------------- | ---------------- | --------------- | --------------------------- | ----------------------------- |
| intrinsic `name` values                           | 89.7–93.2 MiB    | 1.11 × P        | code 241                    | 1.13–1.18, every value        |
| intrinsic `kind` values                           | 89.7–90.9 MiB    | 1.11 or 1.2 × P | code 241                    | 1.11–1.23, every value        |
| intrinsic `status` values                         | 89.7–90.9 MiB    | 1.11 × P        | code 241                    | 1.10–1.15, every value        |
| materialized span `rpc.method` values             | 91.0 MiB         | 1.11 × P        | code 241                    | 1.11–1.15, every value        |
| materialized resource `k8s.namespace.name` values | 87.5–91.0 MiB    | 1.11 or 1.2 × P | code 241                    | 1.11–1.17, every value        |
| span tag names                                    | 153.5 MiB        | 1.11 × P        | code 241                    | 1.12–1.14, every value        |
| resource tag names                                | 152.2–153.5 MiB  | 1.11 × P        | code 241                    | 1.10–1.12, every value        |

Before the test measured on one thread, it ran every statement on the
container's default two threads, and two runs measured the same harm there:

| Statement                                         | Unspilled peak P | Threshold forced at 1.11 × P | As dispatched at 1.11 × P |
| ------------------------------------------------- | ---------------- | ---------------------------- | ------------------------- |
| intrinsic `name` values                           | 94.7–106.4 MiB   | code 241                     | answers every value       |
| intrinsic `kind` values                           | 98.1–100.9 MiB   | code 241                     | answers every value       |
| intrinsic `status` values                         | 94.5–102.9 MiB   | code 241                     | answers every value       |
| materialized span `rpc.method` values             | 98.0–106.5 MiB   | code 241                     | answers every value       |
| materialized resource `k8s.namespace.name` values | 99.9–107.7 MiB   | code 241                     | answers every value       |
| span tag names                                    | 123.8–168.3 MiB  | code 241                     | answers every value       |
| resource tag names                                | 123.8–125.3 MiB  | code 241                     | answers every value       |

The peaks are measured on one thread because a parallel `DISTINCT`'s peak
depends on how its per-thread sets happen to merge. Of forty runs of the
resource tag names on two threads, thirty-nine peaked between 119.5 and
130.3 MiB and one at 170.5 MiB. Over five green `main` runs of the
two-thread test, the largest of three calibration runs of the tag names
ranged from 122.9 to 165.5 MiB. A cap 1.11 × the largest of three runs sat
inside that spread, and one strict-scan run aborted the resource tag names as
dispatched under a 138.7 MiB cap.

On one thread a statement's peak falls on a few discrete values. Under the
calibration settings, forty runs each spread by 7.9% for the intrinsic
`name` values (87.5–94.4 MiB), 4.0% for the intrinsic `kind` values
(87.5–90.9 MiB) and the materialized resource values (87.5–91.0 MiB), and
2.2% for the span tag names (150.2–153.5 MiB). Under a 1.11 × P cap's
settings, thirty runs of each of the seven statements spread by at most
4.0% for the five value statements and 2.3% for the two tag-name
statements. The 1.10 headroom lies above all of these. With it, the
tag-name statements' peak under a 1.2 × P cap's settings always clears the
headroom, so their search stops at 1.2 × P at the latest.

The harm the withholding rests on does not depend on the thread count. With
the threshold forced at 1.11 × the one-thread P and the memory limit lifted:

| Statement                              | One thread       | Two threads      |
| -------------------------------------- | ---------------- | ---------------- |
| intrinsic `name` values                | 5.34–5.51 × cap  | 4.33–4.66 × cap  |
| materialized resource values           | 5.34–5.51 × cap  | 4.28–4.78 × cap  |
| span tag names                         | 1.18–1.29 × cap  | 2.61–2.70 × cap  |

Capped, the forced statement aborted with code 241 in every run on 1, 2, 4,
8 and 16 threads, at both 1.11 and 1.2 × the one-thread P (the intrinsic
`name` values and both tag-name statements, four runs each). At 1.4 × P the
two-thread tag-name statements aborted only in some runs, which is why the
search ending at 1.2 × P for them matters.

An earlier replay of the captured handler SQL found the intrinsic `name`
values, the materialized values and the span tag names harmed across a band
from just above P to about twice it.

All seven read one `LowCardinality(String)` column. Held in memory, that
set keeps a fixed-size entry per value whatever the value's length; spilled,
it writes the whole values out and reads them back to merge. That explains
how a spill can need more memory than no spill, not which statements it
harms: the Prom label-name and `__name__`-value statements and the Loki
label statement also read `LowCardinality(String)` columns, and they
measured the same with and without the threshold at every cap from 0.6 to
1.9 times their unspilled peaks.

**Why every other statement keeps it.** Spilling is not harmful as such.
`TestMetadataSpill_TagValuesUnderCappedMemory` drives plain-map span tag
values, 3M unique 96-byte `String` values, under a 512 MiB cap: without the
threshold the statement aborts with code 241, needing about 742 MiB; with it,
it spills five parts and completes at a peak under 405 MB. A rule that
withheld the threshold from every discovery statement would lose that.

The event and link tag names read their keys out of the nested
`Events.Attributes` / `Links.Attributes` arrays. Over the same 1M unique
256-byte keys (P about 397 and 392 MiB), each completed with the threshold
forced at every cap tried, 1.05, 1.08, 1.11, 1.15, 1.2, 1.4 and 1.6 × P: 7
of 7 for each. An earlier replay had seen the event tag names abort once
with the threshold at a 496 MiB cap over a 451 MiB peak while completing at
587, 722 and 857 MiB, and earlier runs went both ways at a single cap; that
abort did not reproduce, so neither shape is withheld.

The auto-scope tag values keep the threshold too. Through the handler on
26.9.25.15, over 1M spans whose materialized `rpc.method` span attribute
carries a unique 256-byte value, the statement was run once with the
threshold at half the cap and once without it, under each of nine to
eleven caps from 360 to 700 MiB:

- Seeds: `leftPad` values with and without `OPTIMIZE FINAL`, random values,
  `rightPad` values, and the same values in `ResourceAttributes` as well, so
  both arms of the `UNION ALL` carry them.
- Unspilled peaks measured 400–449 MiB.
- With the threshold the statement answered under every cap at or above its
  unspilled peak, peaking at 281–466 MiB.
- Of the 13 caps below the unspilled peak, it answered under 12 with the
  threshold and under 2 without it; every other run aborted with code 241.
  The one cap it failed under with the threshold was 400 MiB for a
  `rightPad` seed whose unspilled peak was 401–403 MiB.
- At the server's default thread count and at 16 threads, with unspilled
  peaks of 386–415 MiB, it answered with the threshold under 1.11, 1.2, 1.4,
  1.6 and 1.9 × the peak.

An earlier replay of the captured statement outside the handler measured the
opposite, an abort with the threshold under 470 and 493 MiB caps over a
440 MiB peak, with peaks of 498–525 MiB. Through the handler it did not
reproduce, and what differed between the two was not isolated.

`test/chserver`'s `TestDistinctSpill_StampedShapesAnswer` pins the auto-scope
tag values and the event tag names, each over 1M unique 256-byte values on
one thread. Under 1.11, 1.2, 1.4, 1.6 and 1.9 × the unspilled peak P, each
answers every value from one run that carries the cap and the threshold at
half of it and whose `DISTINCT` spilled.
One local run measured P at 389 MiB for the auto-scope tag values and
391 MiB for the event tag names, the three calibration runs of each within
0.5% of one another; every capped run spilled nine parts and peaked at
346 MiB.

The instrumentation-scope tag names take the same Map-key `DISTINCT` as the
span and resource tag names, but the default traces DDL carries no
instrumentation-scope attribute column, so that statement has not been
measured. It goes without the threshold, as it did before the measured set
replaced the Map-key rule, because stamping it would change an unmeasured
statement's behaviour in a direction the measured shapes show can abort a
request that completed
([#4376](https://github.com/tsouza/cerberus/issues/4376) measures it).

A data-plane `DISTINCT` keeps it too: the Prom `unless on(__name__)` set
operation, instant and range, measured the same with and without it, and
the structural closures and set-operation subqueries above are what it
exists to bound.

## Why `lazy_materialization` replaced the hand-rolled `late_mat.go` rewrite

This replaces cerberus's own hand-rolled late-materialisation rewrite (formerly
`late_mat.go`, deleted alongside this feature): that structural
`Project(Limit(Filter?(Scan)))` matcher never fired on any production query
path, because at the time all three production `Limit` constructions wrapped an
`OrderBy` directly under `Limit` (the matcher's switch only accepted
`Filter`/`Scan` there) and the Loki line path built no SQL `Limit` at all,
applying the request limit Go-side in `buildRangeData` — the gap since closed
by `logLineLimit`, described in
[`clickhouse-optimizations.md`](clickhouse-optimizations.md).

Sizing the knob to the request's own LIMIT rather than to a fixed ceiling was
verified on a live chDB 26.5 probe that a max-limit knob BELOW the query's
actual LIMIT silently falls back to eager reads (no `LazilyReadFromMergeTree`
step in `EXPLAIN PLAN`), so a fixed constant would silently stop helping the
instant a caller's limit grew past it.

`AutoSelect` is `true`: the same chDB probe confirmed the stamp is
RESULT-EQUIVALENT (identical row count and column set with and without it —
only the read order changes) and that ClickHouse's own top-N PREWHERE promotion
(`__topKFilter` on the sort column) fires independently of this setting, so
there is no negative PREWHERE interaction. Forcing `enable_analyzer=0` on the
same probe made the `LazilyReadFromMergeTree` step disappear entirely, which is
why cerberus co-stamps `enable_analyzer=1` alongside the setting.

## Why window-slide anchor injection is gated on a Lookback/Step ratio of 10

The measured speedup **tracks that ratio directly and is not a flat
multiplier**: a 5-minute window at a 1-minute step (ratio 5, the modal Grafana
panel shape) measured only 1.12x — explicitly below the eligibility threshold,
so that shape stays on the fan-out — while a 5-minute window at a 30-second
step (ratio 10, the threshold) measured 1.70x, a 5-minute window at a 15-second
step (ratio 20) measured 2.65x, and a 30-minute window at a 15-second step
(ratio 120) measured 10-14x.

## Why `ts_grid_delta` / `ts_grid_irate` / `ts_grid_idelta` are auto-enabled

Each shipped after a chDB differential sweep against its aggregate
([#2745](https://github.com/tsouza/cerberus/issues/2745) for delta,
[#2746](https://github.com/tsouza/cerberus/issues/2746) for irate and idelta)
that isolated every rule the ClickHouse documentation leaves underspecified —
the counter-reset posture, the trailing-pair selection, the two-sample NULL
rule, the left-open window edge, the extrapolation clamp branch — and matched
reference Prometheus on each. The one gap those sweeps found is the family-wide
duplicate-timestamp NaN survivor (originally
[#2798](https://github.com/tsouza/cerberus/issues/2798)), which the already
auto-selected rate / increase / resets / deriv / predict_linear members carry
identically, so it is not a reason to treat any one member differently.
ClickHouse #115920 made that survivor order-independent from 26.8.1.2041 on
(the finite sample wins), which removes the nondeterminism but not the
disagreement with the fan-out, whose rule elects the NaN;
[#3648](https://github.com/tsouza/cerberus/issues/3648) aligns the fan-out's
rule. The two
family members that ARE opt-in carry divergences ordinary data reaches:
`ts_grid_changes` on any NaN-adjacent window with no duplicate at all, and
`ts_grid_group_array` because it would import the nondeterminism into paths
that do not have it today.

## Why `ts_grid_vector_agg` is opt-in

It is a new code path with no fielded validation yet — the same posture
`ts_grid_instant` took on its own new floor — whereas `ts_grid_recollapse`, the
other narrowing of the native grid, had its merge exactness checked across
time-disjoint, interleaved and reset-straddling regimes before shipping
auto-on. The five outer functions are the set proven element-wise over a
finished per-series grid; `stddev` / `stdvar` / `quantile` / `group` are not
element-wise and stay on the exploded Aggregate permanently.

## Why `laginframe_adjacency` is auto-enabled and `fixed_accumulator_extrapolated` is not

The annotation pass carries the same kernels as the fan-out (`curr < prev` for
resets; `curr != prev AND NOT both-NaN` for changes; the DELTA / CUMULATIVE
pair delta for irate) and was proven bit-identical by dual-emit parity, so
there was nothing to weigh. The fixed-accumulator shape was also proven
bit-identical, but [#2894](https://github.com/tsouza/cerberus/issues/2894)'s
real ClickHouse 26.6.4.55 A/B (query_range `rate()` / `increase()`, 2,200
series, 1h span, 60 anchors, 5m window) measured half the source rows and ~20%
fewer bytes at neutral wall-clock (within ~10%) against ~1.8-2x the array-fold's
peak memory — six concurrent per-group accumulators against one `groupArrayIf`.
A memory increase for no consistent wall-clock win is an OOM-risk uplift on
every default `rate()` request, so it stays opt-in.
[#3556](https://github.com/tsouza/cerberus/issues/3556) re-ran the A/B for the
multi-name, high-fan-out selector shape that times out on the 24.8-pinned
compatibility floor lane and reproduced the same trade (~1.6x memory), so no
narrower auto rule changes the verdict. That investigation also found and
fixed a real bug in the shape: the counter-delta term rendered unparenthesised
on a scan with no temporality column, silently dropping the extrapolation
factor; the parity corpus had only ever covered the temporality-bearing
fixture.

## Why `sorted_slab_over_time` is opt-in

[#2894](https://github.com/tsouza/cerberus/issues/2894)'s A/B found the shape's
own "O(samples per series), independent of anchor count" memory claim did not
hold as shipped: at 60-240 anchors it used 6-9x the array-fold's peak memory
for no wall-clock win, and at 500 series / 480 anchors / 5m it OOMed a 6 GiB
cap where the array-fold finished at 535 MiB.
[#3046](https://github.com/tsouza/cerberus/issues/3046) traced that to
ClickHouse's block execution retaining the per-anchor `arrayFilter` /
`arrayMap` intermediates across a whole block of series rows, and fixed it
with the mandatory `max_block_size=1` stamp; every re-measured case then beat
the array-fold, including the one that OOMed. The negative measurement was
taken under the unfixed shape, so it is stale rather than a verdict on the
fixed one — but promotion to auto needs a fresh A/B against the fixed shape,
including mixed-shape queries, since the block-size stamp applies to the whole
statement.

## Why the two `*_merge_summap` features are opt-in

`classic_bucket_merge_summap` first shipped with a correctness gap on
heterogeneous groups, closed by
[#2817](https://github.com/tsouza/cerberus/issues/2817) (each row now
cumulates over its own buckets before the key-wise `sumMap`). The per-row
`arraySort` / `arrayCumSum` that fix added erased the speedup the feature
existed for: [#2923](https://github.com/tsouza/cerberus/issues/2923)'s
real-ClickHouse re-measurement found its cost within ~1% of the fold's. The
fold has since become a linear groupArray merge. Against it the sumMap path is
within 0.1% at 25,000 x 50 disjoint series on both builds, costs 3-7% less per
entry on 26.8 and 11-16% more on 26.6 on the larger disjoint layouts, and costs
far less on a shared one, and whether that earns AutoSelect is
[#4079](https://github.com/tsouza/cerberus/issues/4079). No ceiling bounds
either merge construction: a merge too large for the per-query cap fails at
ClickHouse's memory limit and is answered with the classic-histogram
memory-limit 422 ([`operations.background.md`](operations.background.md)).

`exp_histogram_merge_summap`'s reconstruction step is width-squared in the
worst case, independent of row count.
[#2757](https://github.com/tsouza/cerberus/issues/2757)'s real ClickHouse 26.6
measurements found 13-43x less memory at the ~160-bucket OTel-SDK default
width once rows reach the hundreds-to-thousands range, roughly parity at a
single series, and MORE memory than the fold for a single series with a wide
individual layout (1,280 buckets and up). The budget guards are per shape
(single-group, multi-group instant, multi-group range), but the single-series
wide-layout regression is a property of the design, not a calibration gap.

## Why `arg_and_max_fusion` and `ts_throw_duplicate_series_if` are auto-enabled

Both are tie-invariant substitutions with no operator tradeoff: ClickHouse
keeps one hash-table entry per GROUP BY key regardless of aggregate count and
per-group memory is dominated by the Attributes `Map` key, so `argAndMax`
saves one aggregate state and one per-row comparison — roughly a third of the
two states' payload, not a halving; `timeSeriesThrowDuplicateSeriesIf` changes
only the message of a query that aborts either way. Both are `experimental` in
maturity purely because the underlying functions are new (25.11 and 26.2) with
no fielded history. `argAndMax`'s floor is 25.11 from upstream PR
[#89884](https://github.com/ClickHouse/ClickHouse/pull/89884) and the 25.11
release notes, not the "v1.1.0" badge on its docs page, which is a
docs-tooling artefact.

## Why `ts_tag_groups` is permanently opt-in

The mechanism is sound — order-independent group ids, lossless rehydration,
a verified 26.2 floor with no experimental setting — but it loses on every
site tried. [#2750](https://github.com/tsouza/cerberus/issues/2750)'s real
ClickHouse 26.2 A/B (2M rows, `FORMAT Null`) on the name-drop guard measured
the UInt64-group-id path 2-3x slower at 100 distinct label sets (666-1083ms vs
265-305ms) and ~50% slower at 200,000 (1358-1506ms vs 881-957ms), with peak
memory ~1.8x higher at low cardinality and only 10-20% lower at high.
[#2880](https://github.com/tsouza/cerberus/issues/2880) re-ran the same
methodology on the strongest multi-stage candidate — the one-to-one
vector-vector JOIN — and it lost by a wider margin (~2.2x slower, 3-4x more
memory at low cardinality; ~1.9x slower, 25-30% more memory at high): the
per-query tag collector's bookkeeping is paid per input ROW on each side
before any reduction, while the cheaper UInt64 equality applies only to the
already-reduced comparison, so more downstream reuse cannot amortise it. The
label ops the tag-group family also offers (`by` / `without` /
`label_replace` / `group_left`) are excluded for a second reason: a group id
is per-query state, every label op reaches range mode, and route B
concatenates per-shard cursors without re-aggregating, so an id cannot cross
a shard.

## Why `trace_id_external_table` is opt-in

The external-table form was EXPLAIN-verified
([#2783](https://github.com/tsouza/cerberus/issues/2783)) to prune
`idx_trace_id` identically to the literal splice at every closure size tested,
so it fixes only the SQL-text-size axis, and its production win at the
`MaxSearchLimit=1000` phase-A width is unmeasured beyond that issue's synthetic
corpus — the same posture `trace_id_projection` took on a fresh mechanism that
only a real server exercises.

## Why native regular-expression compilation has no `chopt` entry

ClickHouse #108004 (merged into 26.7.1.459) turns compilation on by default
and falls back to RE2 outside its subset, so the choice a cerberus knob could
make — on or off — is one the server already makes well. A `chopt` feature
exists to stamp a setting that is off by default, or to gate one that is
wrong on some builds. Neither holds: the evidence below found no divergence on
valid UTF-8 between compiled and interpreted evaluation for any emitted shape,
and on invalid UTF-8 the compiled engine is the one that agrees with the
reference engines. A knob that could only restate the server default, or
switch the more reference-faithful engine off, would be machinery without a
decision behind it.

What cerberus controls is the spelling of the patterns it binds, and that is
where the change landed.

### Why `label_replace` is anchored as `(?s)^(?:re)$`

Prometheus's `^(?s:re)$` was bound verbatim, and the compiler's parser
rejects a scoped flag group, so no `label_replace` regex ever compiled. The
two spellings differ only in where `s` is set: `(?s)` sets it for the whole
pattern, `(?s:...)` for the group. The group spans all of `re` whenever `re`
parses on its own, and outside it there are only `^` and `$`, which read no
flag `s` changes, so the programs are identical — `internal/chsql/regex_pattern_test.go`
checks it by program equality and by submatch indexes. `(?s)` rather than
dropping the flag, because `replaceRegexpOne` / `replaceRegexpAll` do not set
`.`-matches-newline on 24.8 (measured: `replaceRegexpOne('a\nb', '^(?:a(.)b)$',
'[\1]')` returns `a\nb` there and `[\n]` on 26.7), so the flag must travel
in the pattern. A regex whose `)` closes the reference group early (`a)|(b`)
would put text outside the group under `(?s)`, so it keeps the reference
spelling — that shape has a separate, pre-existing defect,
[#3663](https://github.com/tsouza/cerberus/issues/3663).

### Why a line filter's `.` is spelled `[^\n]` and not prefixed with `(?-s)`

The semantic corpus found that `{...} |~ "a.b"` kept a line `a\nb` that Loki
drops: Loki compiles a line filter with Go's default flags, ClickHouse's
`match()` with `.` matching a newline. Both `(?-s)<re>` and the `[^\n]`
respelling restore Go's meaning; only the second stays compilable — on 26.7
and 26.8 `(?-s)api.*`, `(?-s).+` and `(?-s)host-(.*)` fall back to RE2 while
`api[^\n]*`, `[^\n]+` and `host-([^\n]*)` compile. The respelling is done
by a small scanner, and is used only when the result parses to the program
the input has under Go's defaults, so a scanner mistake costs compilability,
never meaning; `(?-s)` is the fallback. A pattern that sets or clears `s`
itself is left to the fallback, since there a `.`'s meaning depends on its
position.

### Shapes that stay on RE2

- **Alternation** — `job=~"api|web"`, the shape a Grafana multi-value
  variable produces, and `|~ "error|timeout"`. The subset has no alternation.
- **The label-name sanitizer** `replaceRegexpAll(k, '[^a-zA-Z0-9_]', '_')`,
  the most frequent emitted regex (every Loki label key). A negated class can
  match a non-ASCII byte, so with a count of one it falls back; it has to, since
  RE2 replaces a whole multi-byte code point with one `_`, which is Loki's
  behaviour. Measured over 20M keys on 26.7.13.12, single thread: 6.1 s with
  compilation off and 6.0 s on. A two-pass spelling that sends the ASCII class
  through the compiler (``[\x00-/:-@\[-^`{-\x7f]``, then `[^\x00-\x7f]`)
  measured 8.0 s off and 10.1 s on, so it was not adopted.
- **Named groups**, **anchors or flags inside the user's own pattern**
  (`^api` becomes `^(?:^api)$`), **a fixed count on `.`** (`status=5..`),
  **pure literals and the empty pattern** in a line filter (RE2's substring
  search already handles those), and **`extractAllGroupsHorizontal`**.

### Why the tests switch the query condition cache off

26.x's query condition cache (`use_query_condition_cache`, on by default)
remembers which granules a filter rejected. The corpus runs each query several
times in different modes; with the cache on, a later request skips the
granules an earlier one proved empty and never evaluates its regex there — the
first version of the test read "not compiled" for exactly the stream selectors
that matched no seeded row. The cache is orthogonal to regex evaluation, so
the tests and the benchmark turn it off to measure the mode under test.

### What the benchmark measured

`just regex-jit-bench` (`BenchmarkRegexJIT`) on ClickHouse 26.7.13.12 (official
build), in a container limited to 2 CPUs and 6 GiB, with the server's default
`compile_regular_expressions=1` / `min_count_to_compile_regular_expression=3`
against `compile_regular_expressions=0`, and `use_query_condition_cache=0`.
Seed: one hour of gauge samples every 10 s for 20,000 pods (7.2M rows) and
10M logfmt log lines. Every request is a 1-hour range query at a 1-minute
step through the production handler; each cell is the mean over three
iterations of server CPU time (user + system, from `system.query_log`) per
request — per batch of eight simultaneous requests for "concurrent". Warm
repeats one query; cold drops the compiled-code cache before each request;
churn sends a pattern the server has not seen on every request. The host was
shared with other work, so differences under about 5% are noise.

| Emitted shape (bound pattern)                                            | Warm off → on         | Cold off → on        | Churn off → on       | Concurrent ×8 off → on |
| ------------------------------------------------------------------------ | --------------------- | -------------------- | -------------------- | ---------------------- |
| PromQL matcher `pod=~"api-.*"` (`^(?:api-.*)$`)                          | 6616 → 4979 (−25%)    | 8371 → 7836 (−6%)    | 8117 → 6602 (−19%)   | 56724 → 48304 (−15%)   |
| PromQL matcher with alternation `api-.*` or `none-.*` (RE2 either way)   | 5695 → 5356 (−6%)     | 5622 → 5438 (−3%)    | —                    | 56060 → 56163 (0%)     |
| `label_replace` with `(.*)-[0-9]+-.*` (RE2) over the matcher above       | 5645 → 4966 (−12%)    | 5736 → 5440 (−5%)    | 5895 → 5263 (−11%)   | 60418 → 61051 (+1%)    |
| Line filter `timeout after [0-9]+ms`, unguarded                          | 4936 → 5862 (+19%)    | 4370 → 5198 (+19%)   | 4329 → 5315 (+23%)   | 46160 → 55462 (+20%)   |
| Line filter `timeout after [0-9]+ms`, `position()`-guarded               | 4865 → 3950 (−19%)    | 4558 → 4148 (−9%)    | 4068 → 3891 (−4%)    | 44996 → 43777 (−3%)    |
| Line filter `user=.*admin` (`user=[^\n]*admin`, guarded)                 | 6535 → 6371 (−3%)     | 6975 → 6580 (−6%)    | —                    | 73431 → 74370 (+1%)    |
| `unwrap duration(latency)` after a `timeout` substring filter            | 34156 → 34386 (+1%)   | 34391 → 35639 (+4%)  | —                    | 420826 → 397778 (−5%)  |

In a whole emitted query the regex is one cost among the scan, map access and
range-window work, so the gains are partial: the anchored matcher, the most
common PromQL shape, saves about a quarter of the request's CPU when warm.

**The unguarded line filter row is a regression the defaults cause.**
ClickHouse's RE2 path searches a pattern's required literal with a vectorised
substring search before it runs the regex; the compiled path runs its matcher
on every line instead. Measured directly over the same 10M lines, single
thread: `match(b, 'timeout after [0-9]+ms')` 0.9–1.1 s interpreted against
1.8–2.2 s compiled, and `match(b, 'latency=[0-9]+ms')` — a literal on every
line, so RE2 gets no help — 2.2 s interpreted against 1.1–1.6 s compiled.
`position(b, 'timeout after ') > 0 AND match(...)` measured 0.8 s compiled and
1.0–1.2 s interpreted, so the emitter guards every line filter whose matches
share a literal prefix. On a server without the compiler the guard repeats a
search RE2 does anyway, at the cost of one substring scan.

**Compilation is cheap and paid once per pattern per server.** A 4-row
`match()` right after `SYSTEM DROP COMPILED EXPRESSION CACHE`, with the
threshold at 0, took 10.4 ms against 3.7 ms interpreted for `^(?:api-.*)$`,
15.5 ms against 2.9 ms for `(?s)^(?:host-(.*))$` and 20.6 ms against 5.3 ms
for `timeout after [0-9]+ms`; the churn column shows a pattern compiled on
first sight still pays for itself inside one request over this volume. At the
default threshold of 3 a single request over many blocks crosses it within
the request.

**Microbenchmarks behind the subset analysis** (26.7.13.12, single thread):
upstream's own URL shape `match(URL, '^https?://(?:www\.)?([^/]+)/.*$')` over
20M rows ran 4.9–6.9 s interpreted and 0.9–1.2 s compiled. A `label_replace`
regex such as `(.*)-[0-9]+-.*` — a greedy group followed by a literal the
group can also consume — is not compiled in either spelling, which is why the
`label_replace` row's saving is the matcher's; `host-(.*)` and
`(\w+)(-(\d+))?` are compiled.

## Why `query_log_union` is opt-in and never fatal

The packet path already observes every query the dispatching process armed
for capture, on every shard and across every log rotation, so the union adds
rows only outside that coverage: stamped queries dispatched without capture,
and other processes' queries. Which of those an operator wants a pod to learn
from is a deployment decision, and the server half (the union section and
the grant) is the operator's to provision — so `auto` never selects it. A
blocked probe degrades rather than failing an explicit request under
`enforcing` because the local log is a complete fallback for every row it can
hold, and ClickHouse documents `system.all_query_log` as safe to drop at any
time and recreated automatically, so a boot-time refusal says nothing
permanent about the deployment. The measurements behind this are in
[`solver.background.md`](solver.background.md#query-log-source-what-the-local-log-misses-measured).

## Why a native kernel is opt-in, checked by its answers, and never fatal

An operator has to turn on an experimental server setting and install code on
every replica, so `auto` never selects a kernel. Detection asks for one
function by its versioned name, not whether the server is a particular build
or distribution: a server that registers some kernels and not others runs the
ones it has, and a pod mid-upgrade never calls the other version's function.

The registration read comes first because it succeeds on a server without the
function, so an absence is an answer that names the server rather than an
error a load balancer leaves unattributed. The digest is read from
`system.functions.create_query`, which any user can read; the module's own row
in `system.webassembly_modules` needs a grant the query user should not have.
ClickHouse checks the digest itself when it creates the function and again when
it starts (a server whose stored module was altered refuses to boot), so a
matching definition means a matching module.

The known answers are compared as bits, in Go, against constants a test holds
to the pinned Prometheus. A comparison in SQL would call two NaNs different and
two zeros equal.

A block degrades instead of failing an explicit request under `enforcing`
because the generated SQL is a complete fallback, and because a replica added
before its module was installed must not stop cerberus from starting.

## Why a kernel's failure re-runs the query, and where its bounds come from

The verdict is as old as the last probe, and no probe can vouch for every row a
query will read. So the generated SQL is the answer to every failure that is
the kernel's, and to nothing else: a memory-limit or timeout error is raised
for the query's own size and repeating it would double the damage.

The kernel and the generated SQL differ on two kinds of ladder. Past 2,000
rungs the generated SQL repairs a ladder without Prometheus's 1e-12 tolerance
and the kernel keeps it. On a ladder whose counts and bounds do not pair up, the
generated SQL interpolates and the kernel answers NaN. A `throwIf` over the
kernel's input refuses both, because a per-row choice between the two inside one
statement would make ClickHouse evaluate the generated SQL's arrays beside the
kernel's.

The fallback is the generated rank walk even where `quantile_prom_histogram` is
also selected. ClickHouse's aggregate rounds differently: on 26.8, 1,670 of 50,000
answers over random ladders of 12 buckets were not the rank walk's (2.2e-16
relative at worst), and a query's answer would then change with whether the
kernel gave it.

The two bounds are not droppable settings. Without them a call can take 65,536
rows and trap, so a server that refuses one is a server without the kernel: the
self-check carries both settings and fails there.

Fuel is charged per call, about 0.16 units a rung plus 0.6 to 0.8 a row and 0.25
to 0.5 a level and row. At ClickHouse's default of 100,000 a block of 65,536
histograms of 12 buckets runs out. Calls of 1,024 rows bound both the fuel and
the memory: the largest admitted, 1,024 histograms of 2,000 buckets at the ten
levels `histogram_quantiles` takes, runs on half of the 1,000,000 stamped, and
needs between 32 and 48 MiB of the 128 MiB of WebAssembly memory ClickHouse
allows by default. Larger blocks cost less CPU per row and leave those bounds at
the longest ladders.

## Why `classic_bucket_layout_two_level` exists, and why auto picks it only from 26.3 up to 26.8

A classic `_bucket` selection read through the stale-marker layout groups the
histogram rows per series: one aggregate takes the series' union of bounds
(`groupUniqArrayArray(ExplicitBounds)`) and carries the series' rows through
itself as one `groupArray` of tuples, which the stages above expand again with
`arrayJoin` and fan out into one sample per bucket. Before #4398 the union
came from a window function over the same partition. ClickHouse sorts every
input row with all its columns to evaluate a window, and that sort is what
took a 6h range over 200 series of 15 buckets past the 1 GiB cap, so #4398
moved the union into the aggregate. The same change stopped stamping
`optimize_aggregation_in_order` on that aggregate, whose `Attributes` key is
rebuilt with `mapConcat` and so is not a prefix of the sorting key.

A single-level aggregate hands its whole merged result up as one block. The
expansion and the fan-out above it (the `le` strings, the cumulative counts)
then run on one thread for every series. In statement replays on 26.3 that
made the instant `sum by (le)` and `count` over the selection 83% and 63%
slower than v1.24.0 (961 against 525 ms, 938 against 577 ms) and the range
selection 10% slower (2486 against 2260 ms), whereas v1.24.0's window ran in
parallel across the partitions; the instant selection itself ran as fast as
v1.24.0 (369 against 364 ms). A two-level aggregate emits its result in 256
buckets spread over the streams, so the fan-out runs in parallel again.

Whether the unstamped aggregate stays single-level depends on how the scan
feeds it. The server converts on its own once the state passes the default
`group_by_two_level_threshold_bytes` (50 MB), which it checks block by block.
With an hour of samples ahead of the lookback, the scan hands the aggregate
many filtered blocks and it converts: on 26.3.17.56 the instant merge over
3000 series of 15 bounds peaked at 84-97 MiB with or without the stamp. With
the table holding only the lookback, the same merge peaked at 309 MiB
unstamped and 67-75 MiB stamped. The stamp makes the outcome independent of
the table's layout, which is also why the perf-smoke sentinel seeds only one
lookback.

### The threshold

The feature stamps `group_by_two_level_threshold_bytes` at 8 MiB. It first
stamped 1 byte, which converts the table to two-level at once, as
`exp_histogram_two_level` does for the windowed exponential-histogram
grouping. Converting has a fixed cost however few series the aggregate holds,
and small classic metrics paid it
([#4532](https://github.com/tsouza/cerberus/issues/4532)). On 26.3.17.56,
served over a 9-series metric of 36 rows, median of 7 alternated runs, peak
MiB / ms of CPU:

| query                             | v1.24.0  | 1 byte     | 8 MiB     |
| --------------------------------- | -------- | ---------- | --------- |
| instant `sum by (le) (<bucket>)`  | 2.2 / 77 | 39.4 / 150 | 5.4 / 100 |
| instant `count(<bucket>)`         | 2.3 / 73 | 13.5 / 110 | 5.5 / 92  |
| instant `<bucket>`                | 2.0 / 71 | 14.1 / 110 | 5.3 / 86  |

At 8 MiB the small aggregate stays single-level and peaks as it does with the
setting unset. The rest of the gap to v1.24.0, about 3 MiB, is #4398's
layout: the per-series aggregate that replaced v1.24.0's window function
peaked at 4.1 MiB on those 36 rows by itself, of which the `groupArray` of
tuples took about 2.4 MiB and `groupUniqArrayArray` about 1.1 MiB.

8 MiB keeps the large-metric gains. Replaying the served statements on
26.3.17.56 over 3000 series of 15 bounds, peak MiB at 1 byte / 8 MiB / unset:
the instant `sum by (le) (<bucket>)` 66.0 / 65.8 / 308, the instant
`<bucket>{method="POST"}` 31.1 / 30.9 / 155.1, the range selection 110.6 /
113.1 / 155.2. The selection's knee lies between 16 and 32 MiB, where it
peaked at 28.6 and 155.1 MiB, so 8 MiB sits a factor of two to four below it.
The statements ran as fast at 8 MiB as at 1 byte.

### Measurements

Statement replays of main's statement on the audit metrics seed (720,000
histogram rows, 15 bounds), unstamped and stamped, against v1.24.0's own
statement; ms and MiB, median of 9 on 26.3, of 5 on 26.4 to 26.7 and of 7 on
26.8:

| server     | query                             | v1.24.0    | unstamped  | stamped    |
| ---------- | --------------------------------- | ---------- | ---------- | ---------- |
| 26.3.17.56 | instant `<bucket>{method="POST"}` | 364 / 63   | 369 / 68   | 307 / 27   |
| 26.3.17.56 | range `<bucket>{method="POST"}`   | 2260 / 780 | 2486 / 844 | 1460 / 273 |
| 26.3.17.56 | instant `sum by (le) (<bucket>)`  | 525 / 286  | 961 / 280  | 449 / 54   |
| 26.3.17.56 | instant `count(<bucket>)`         | 577 / 283  | 938 / 280  | 437 / 51   |
| 26.4.5.143 | instant `sum by (le) (<bucket>)`  | 778 / 283  | 1225 / 280 | 725 / 50   |
| 26.5.7.64  | instant `sum by (le) (<bucket>)`  | 850 / 293  | 1112 / 280 | 727 / 50   |
| 26.6.8.7   | instant `sum by (le) (<bucket>)`  | 795 / 287  | 1114 / 280 | 866 / 46   |
| 26.7.38.18 | instant `sum by (le) (<bucket>)`  | 803 / 275  | 1110 / 295 | 712 / 51   |
| 26.8.36.3  | instant `<bucket>{method="POST"}` | not run    | 264 / 76   | 317 / 18   |
| 26.8.36.3  | instant `sum by (le) (<bucket>)`  | not run    | 510 / 239  | 485 / 133  |
| 26.8.36.3  | instant `count(<bucket>)`         | not run    | 491 / 243  | 437 / 137  |

On 26.3 every shape replayed ran faster stamped and used less memory. On 26.4
to 26.7 the replays covered the instant `sum by (le)` alone, which ran faster
stamped on each line. On 26.8.36.3 the stamp still cuts memory, but the
instant selection ran 20% slower than unstamped, so the auto range ends at
26.8: its bar is main's own figures there, which #4398 measured. Below 26.3,
the unstamped layout measured no slower than before on 24.8 (#4398), so the
range starts at 26.3.

The three instant shapes served on 26.4 to 26.8 over the same seed at the
8 MiB threshold, unstamped against stamped, ms of ClickHouse time / peak MiB,
median of 5 alternated runs at a host load of 8 to 12:

| server     | `<bucket>{method="POST"}` | `sum by (le) (<bucket>)` | `count(<bucket>)`       |
| ---------- | ------------------------- | ------------------------ | ----------------------- |
| 26.4.5.143 | 693 / 171 -> 807 / 30     | 1170 / 340 -> 1177 / 59  | 1143 / 340 -> 1045 / 59 |
| 26.5.7.64  | 616 / 171 -> 639 / 29     | 1232 / 340 -> 1346 / 59  | 1270 / 340 -> 1320 / 59 |
| 26.6.8.7   | 1302 / 171 -> 1190 / 27   | 1776 / 339 -> 1691 / 59  | 1628 / 339 -> 1547 / 59 |
| 26.7.38.18 | 1168 / 184 -> 794 / 31    | 1271 / 366 -> 1915 / 62  | 1588 / 366 -> 1760 / 62 |
| 26.8.36.3  | 951 / 158 -> 1251 / 30    | 1770 / 314 -> 1629 / 60  | 1716 / 314 -> 1849 / 62 |

The stamp cut the peak five- to six-fold on every line. The time moved from
32% faster to 51% slower with no direction common to the lines.

### What was not done

- Restoring `optimize_aggregation_in_order`: the aggregate's `Attributes` key
  is computed, so ClickHouse reads in order by the `MetricName` prefix alone.
  #4398 measured that at 220 -> 326 MiB on 200 series of 15 buckets over 1h.
  On 26.3.17.56, stamping it on main's statement measured the instant
  `sum by (le) (<bucket>)` 698 -> 718 ms and 280 -> 298 MiB, so it does not
  recover the time either.
- Restoring the window function: it is the sort #4398 removed to keep the
  range selection under the memory cap.
- Stamping the setting on every aggregation: forcing two-level costs a fixed
  ~18 MiB on a scalar-state aggregation (#3247), so the stamp is gated on the
  plan carrying the layout.

## Why `move_to_prewhere` is auto only on servers from 24.11 to before 26.2

The emitter's own `PREWHERE` split (promote the cheap, narrow conjuncts of a
filtered scan whose projection reads a wide column) came from the
pre-release hardening pass, whose stated aim was to discard granules before
the fat payload columns are read; it carried no measurement. An explicit
`PREWHERE` switches the server's `optimize_move_to_prewhere` off for that
scan, so whatever the emitter left in `WHERE` — the label matcher on the
`Attributes` map, and the time bounds an outer range-window layer pushes
down — is evaluated only after every row of the surviving granules is read
with all its columns. On the exporter's own `ServiceName`-first sorting key
the metric name does not prune well, which is how the split lost to the
server's (cerberus issue #3955).

Two fixes were measured against today's split ("current"): no explicit
`PREWHERE` at all, leaving the split to the server ("none"), and an explicit
`PREWHERE` holding every conjunct the server would move ("all"). The data is
the nightly lane's counter sample (`svc_http_requests_total`, one method
matched), on cerberus's provisioned tables ("cerberus key"), the exporter's
DDL ("stock key") and the same tables renamed, plus synthetic logs and spans
for the Loki and Tempo heads; `use_query_condition_cache=0` where the server
has the setting; peak memory as the range over 6 repeats, MB.

| ClickHouse   | query (table)                            | current       | none          | all           |
| ------------ | ---------------------------------------- | ------------- | ------------- | ------------- |
| 24.8         | label values, matcher (stock key)        | 41.3–46.6     | 26.0          | 26.0          |
| 24.8         | rate by route 5m (stock key)             | 54.0–58.1     | 61.3–66.6     | 679.2–747.9   |
| 24.8         | rate by route 5m (renamed)               | 56.4–58.4     | 59.9–63.7     | 656.7–783.0   |
| 24.10        | rate by route 5m (stock key)             | 53.8–58.4     | 58.3–63.1     | —             |
| 24.11        | rate by route 5m (stock key)             | 56.7–57.4     | 43.2–45.7     | —             |
| 24.11        | instant selector, matcher (cerberus)     | 47.7–53.3     | 31.2          | —             |
| 24.11        | Tempo `&&` intersect                     | 77.7–87.7     | 81.8–94.9     | —             |
| 25.9         | label values, matcher (stock key)        | 35.8–40.1     | 25.9          | 25.8          |
| 25.9         | label values, matcher (renamed)          | 36.8–45.3     | 26.0          | 26.0          |
| 25.9         | rate by route 5m (stock key)             | 55.4–60.6     | 38.7–47.9     | 590.7–700.9   |
| 25.9         | rate by route 5m (cerberus key)          | 56.4–57.9     | 45.9–52.3     | 301.5–445.9   |
| 25.9         | Tempo span attribute + name              | 37.4–37.6     | 17.1          | 25.3–29.6     |
| 25.9         | Loki line filter 1h                      | 28.5–28.7     | 24.5–28.7     | 28.5–28.7     |
| 26.1         | rate by route 5m (stock key)             | 56.8–60.4     | 44.4–48.4     | —             |
| 26.2         | rate by route 5m (stock key)             | 57.0–59.0     | 372.9–459.9   | —             |
| 26.6         | rate by route 5m (stock key)             | 41.0–45.2     | 231.2–321.1   | —             |
| 26.6         | label values, matcher (cerberus key)     | 35.6–36.1     | 51.8–56.7     | —             |

"all" is several times worse than both on every rate query on every
version: the time bounds and the map matcher in `PREWHERE` are evaluated on
every row of the metric's granules before the range window narrows it, so
it was rejected outright. Between the other two neither dominates, and the
version decides which wins:

- Below 24.11 the server's move is mixed — it wins label values but loses
  the rate queries by 5–10 MB on the stock key and the renamed tables.
- From 24.11 to 26.1 (every minor between was bisected: 24.11, 24.12, 25.1,
  25.3, 25.9, 25.11, 26.1) "none" wins or ties every query on every table,
  both log and trace shapes included. On 25.9 the stock-key rate query reads
  846 MB instead of 2.08 GB.
- From 26.2 (26.2, 26.3 and 26.6 measured) the server's move turns the rate
  queries several times worse. `EXPLAIN actions=1` shows why: the server
  moves the same conjuncts on 25.9 and 26.6, but from 26.2 it orders the
  `Attributes` map-subcolumn matcher first, so the map is decoded for every
  row before the metric name and the time bounds discard any.

The emitter's split stays the default, then, and `move_to_prewhere` is
auto-selected only where the server's split measured not worse anywhere:
`>= 24.11` and `< 26.2`. An explicit listing still selects it on any server,
since the feature is result-equivalent and needs no capability. Loki's
filtered scans project no wide column, so neither choice changes a Loki
statement.

The perf-nightly corpus measures both sides of the decision: it runs on
24.8, 25.9, 26.8 and 26.9, so the server places PREWHERE on one of its servers
and the emitter does on the other three. Its label-values sentinels on the stock
key and the renamed tables and its rate-by-route sentinel on the stock key
run with the query condition cache off, where the server has it, so a repeat
cannot read what an earlier one cached. Its self-check breaks the decision on
each side: forcing the emitter's split on 25.9 (label values 39 MB against a
31 MB ceiling, caught on the dispatched statement, which must carry no
explicit `PREWHERE` there, because the runners' spread of the label-values
peaks leaves no memory ceiling that separates the split), bypassing the emitter's partition so its PREWHERE holds the
attribute matcher on 24.8, 26.6 and 26.9 (rate by route 696 MB, 416 MB and
389 MB against 58 MB, 40 MB and 34 MB unmutated), and widening the auto range past 26.6 (rate by
route 296 MB against 40 MB). The
in-order aggregation stamp is a neighbouring decision. The instant
selector's lookback groups by `MetricName` and by the `Attributes` the
label-normalisation Project rebuilds with `mapConcat` (resource attributes
merged in, keys sanitised, `service_name` added), which is not the stored
`Attributes` the sorting key orders by. Stamped, ClickHouse aggregated it in
order by the `MetricName` prefix alone (`Order: MetricName ASC` in
`EXPLAIN PLAN`). On 100,000 counter series × 120 samples that peaked at
159 MiB on 26.8 and 167–179 MiB on 24.8, against 66–68 MiB and 68–73 MiB
hash-aggregated, for the same answer and the same bytes read. The engine
therefore matches a GROUP BY key by the stored column it reads and does not
stamp the selector, and its nightly sentinel gates peak memory only. An
`AggregatingInOrderTransform` requirement on it would assert a plan the
selector never had in sorting-key order. On the exporter's key the stamp, right or
wrong, changes nothing: `EXPLAIN PIPELINE` is identical stamped and
unstamped (no `AggregatingInOrderTransform` either way, since `ServiceName`
leads the key) and peak memory overlaps (131.8–138.9 MB against
134.8–142.8 MB), so that decision is pinned by the chDB test
`TestDeployedMetricsSortingKeyDecidesAggregationInOrder` rather than by a
sentinel.

## Why a probe that missed a node starts the defect gates on

The defect gates follow the builds a probe reached. A node the probe missed —
a configured address that did not answer, a replica the cluster read could not
list — may run any build, including one inside a wrong-result range no
reached node carries. A probe that keeps the gates already in force relies on
an earlier probe having seen that node. At boot no probe has, and a floor
fallback records that none answered, so the gates in force say nothing about
the missed node. Resolving from the reached nodes alone there left the
condition-cache override and every shape gate off while the missed node,
inside `25.3`–`26.9` (ClickHouse#119168) or `25.11`–`26.10`
(ClickHouse#120286), answered those shapes with wrong rows and no error.

Starting every gate costs speed, not correctness: each gate's setting returns
the same rows on a node outside the defect's range. A gate whose setting the
lowest reached build does not know stays off, because every reached node on
that build would then reject every query the gate stamps — a known outage on
the nodes that answered, traded for a possible defect on one that did not.

The analyzer decision is not started the same way. A node whose analyzer is
mandatory refuses `enable_analyzer=0` with an error, never a wrong answer, and
that refusal requests the early re-probe. Withholding the stamp on every
reached node instead would give up the native-histogram speed-up it buys on
the builds that keep it (`docs/performance.background.md`) on the nodes that
answered.

A probe that reaches only part of the fleet re-runs every 10 seconds rather
than every 5 minutes because the posture it leaves is one the process wants to
leave, exactly like a floor fallback: the gates stay on, and the version stays
held down, until a probe sees every node.

The refusal that requests the early re-probe was captured from
`26.9.1.1629` and `26.9.25.15`, over the native protocol and over HTTP, with
the same text for `enable_analyzer` and its alias
`allow_experimental_analyzer`: code 452, `Setting 'enable_analyzer' cannot be
disabled: the analyzer is mandatory since v26.9 and the old query analysis is
no longer supported.` A hardened profile's constraint answers code 452 too,
with a different message, so the message decides.

## Why a node older than the set in force is answered the way it is

A ClickHouse server never ignores a setting or function it does not know: it
rejects the whole query. The set in force is resolved against the oldest node a
probe reached, so the only way a node rejects a name cerberus sends is a fleet
that moved below that build since — the documented 26.8 → 26.6 rolling
rollback, or an older replica joining. Before the early re-probe, that window
lasted until the next 5-minute probe, and on 26.8 it covered every query whose
samples are reduced by per-series windows, which carries
`enable_adaptive_aggregator=0`, or on LogQL
`adaptive_aggregator_freeze_threshold_bytes=0`.

**Why only some settings are retried.** A retry is safe only when the query
returns the same rows without the name. The droppable settings select an
execution strategy or a memory bound: an aggregator, a spill threshold, an
index-selection threshold, a read order. A defect gate is stamped *against*
wrong rows, so dropping it on a node that has the defect would return them; it
keeps its own typed error. A function is part of the statement, and answering
without it would need the head to lower the query again against a different
set, which belongs to the re-probe, not the client. The 26.6 ↔ 26.8 path emits
no 26.8-only function, so the supported rollback is fully served by the retry.

**Why the retry drops by release, not everything.** Dropping every droppable
setting the query carries on any droppable rejection would over-drop: a 26.6
node still knows `max_bytes_before_external_join` (26.4), and losing that
threshold turns a join that would have spilled into `MEMORY_LIMIT_EXCEEDED`. A
node that does not know a setting is older than its first release, so it knows
nothing released at or after it, and nothing more can be inferred. Dropping
exactly that range, and repeating on the next rejection, converges on the
droppable settings the node knows. The number of attempts is bounded by the
number of distinct first releases in the table, because each attempt removes
the rejected setting and a rejection of a setting the attempt no longer carries
ends the loop.

**Why `use_query_condition_cache` is droppable only at `1`.** The setting is
both a gate and a feature stamp. At `1`, `condition_cache` switches the cache on,
and a node older than 25.3 has no cache, so the query returns the same rows
without it. At `0`, it is the gate against the cache's wrong-result builds, and
the client-wide override that stamps it is judged by the value actually sent.

**Why every rejection is counted, a rejected retry included.** The counter is
the operator's evidence of how many queries a mixed fleet touched. A retry that
a node rejects again is a second rejection, and leaving it out would
under-count exactly the fleets the counter exists for.

**Why the capability canaries are neither retried nor reported.** The workload,
result-cache, ts-grid and query-log-union probes send a setting or read a table
in order to learn whether the server accepts it. Their rejection is the answer
they ask for, and reporting it would make the re-probe keep requesting itself.

**Why the columnar fallback inherits the narrowed settings.** The columnar
matrix decode falls back to the row path after a shape mismatch, and that
fallback reads the caller's context. Without the narrowed settings it would
send the names the node already rejected, be rejected again, and report and
retry a second time for one query.

**Why the early re-probe is spaced 10 seconds apart.** A rejection can recur on
every query while the probe cannot see the node behind it, such as a replica
reached only through a load balancer. A probe per rejection would then run
back to back. Ten seconds keeps that worst case at the floor fallback's own
retry rate, and puts the first early probe within one dashboard refresh of the
rollback.

## Why replicas behind a load balancer are remembered by identity

ClickHouse replicas can sit behind one load-balanced address with no cluster
named to enumerate them. Each probe opens a new connection, the balancer picks
the replica, and the probe reports every configured address reached. Before
cerberus remembered servers, the fleet was whichever replica the last probe
landed on. During a rolling rollback the version therefore followed the
probes: a probe that landed on the rolled-back replica withdrew the
version-gated functions (`argAndMax`, `timeSeriesThrowDuplicateSeriesIf`, the
`timeSeries*ToGrid` family), and the next probe that landed on a newer replica
brought them back. Every function rejection requested an early probe, so the
resolution flapped every few probes, and the rolled-back replica answered
HTTP 502 to every such query in between for as long as the fleet stayed mixed.
A droppable setting never showed this, because the client retries without it.

Three other designs were rejected:

- **Read the replica list from `system.clusters`.** A `remote_servers` entry
  describes the topology an operator configured for distributed queries, not
  the set of servers a load balancer fronts. Replicas behind a balancer are
  often in no cluster at all, and when they are, naming that cluster in
  `CERBERUS_SCHEMA_CLUSTER` already enumerates them.
- **Treat a pass through one address as incomplete, able to lower the version
  but never raise it.** Cerberus cannot tell a balancer from a single server by
  its address. Every single-address deployment would then stay on the oldest
  build it ever saw, and a rolling upgrade would never be picked up without a
  restart.
- **Hold the lower build for a while after a function rejection.** Once the
  set no longer carries the function, the replica stops rejecting, so a timer
  has no evidence that the replica still serves. It either expires while the
  replica serves on the old build, and the 502s return, or outlives the
  rollback and holds the version down for nothing. Without an identity it
  also cannot see the replica roll forward.

Remembering each server by identity gives positive evidence both ways. A
replica that rolls forward reports the newer build under the same identity, so
the fleet rises on the first probe that lands on it, with no wait. A replica
that serves keeps being reached, so its entry keeps being refreshed.

**Why `serverUUID()` rather than `hostName()`.** The server generates the UUID
on first start and keeps it in its data directory, so it names one server
across restarts and builds. A host name can be shared: two servers on one host,
reached through one balancer on different ports, would collapse into one entry
that flips between their builds, which is the flapping memory exists to stop.
A server whose data directory does not survive a restart gets a new UUID, and
its old entry is forgotten like a server that left. Servers cloned from one
data directory share a UUID too. Within one probe the older build of a shared
UUID is kept, so the cluster read stays as exact as the version-only read it
replaced; behind a balancer, clones still overwrite each other's entry from
probe to probe, which brings the flapping back for them alone.

**Why the retention counts probes, and scales with the fleet.** The chance
that a serving replica goes unreached depends on how many probes landed
elsewhere, not on how long they took. Under uniform random routing across N
replicas, a fixed count of probes leaks as N grows: with 360, a run of misses
on one replica has probability ((N-1)/N)^360, about 1e-5 for 32 replicas, and
across a day of 10-second probes a rolled-back replica among 50 would be
forgotten about one day in eight. Scaling the count to 40 per remembered
server makes the chance of one run (1-1/N)^(40·N), below e^-40 (about 4e-18)
for every N, so a year of probes leaves it negligible however large the
fleet. The remembered count includes servers that have left, which only makes
the bound more conservative. The cost of the retention falls only on a server
that left the fleet: its build keeps counting until it is forgotten, which is
slower, never wrong.

**Why a held fleet probes every 10 seconds.** While cerberus remembers a build
no server the last probe reached runs, the probes are what refresh that
server's entry, see it roll forward, or forget it once it leaves. Its build can
hold the version down, and a newer one can keep a defect gate, the
condition-cache override or the analyzer decision in force. At the steady
5-minute cadence a departed server would keep counting for over three hours
per remembered server. At 10 seconds that is under seven minutes, at the rate
the loop already runs while a probe misses a node or sits on the floor. A
fleet whose remembered servers all run builds the last probe reached gains
nothing from probing faster, and stays at the steady cadence.

**Why an incomplete probe counts no miss.** The server it missed may sit behind
the address that failed, so the miss says nothing about that server.

**Why a complete probe that read the cluster's replica list replaces the
memory.** That probe enumerated the fleet, so a server it did not list has
left. Keeping it for its full retention would delay, for no evidence, the
raise a scale-down of an old replica allows. This takes the configured
addresses to front the cluster's replicas; a load balancer over servers the
named cluster does not list would have them forgotten on every such probe.

**Why a probe that reached no server ignores the memory.** A floor fallback
holds the pod out of its Service until a probe answers. Resolving against
remembered builds while no server answers would report a fleet nobody
reached and lift that hold.

**Why an unchanged pass still records its flags.** A pass whose set, version
and workload match the resolution in force swaps nothing, and used to store
nothing either. Its flags were then lost: a floor fallback whose next probe
answered on the floor's own build kept `/readyz` failing, and a resolution from
an incomplete or held probe kept that mark after a probe that reached every
node and every remembered build.

## Why capability canaries run inside the version probe

Each capability canary used to open its own short-lived connection to the
configured address and read the verdict of whichever server that connection
reached. The version probe remembered every server it had read, but the
canaries did not. Behind a load balancer whose replicas disagreed on a canary,
the verdict in force followed the last canary's replica. A `CREATE WORKLOAD`
defined on one replica only made the effective workload flip between the
configured name and `""`, and while it was set, a query that landed on a
replica without the definition was rejected. A profile that forbade the
experimental time-series setting on one replica only made the native
`ts_grid_*` features flip on and off. While the remembered fleet held a build
the last probe did not reach, the re-probe ran every 10 seconds, so a flip
repeated at that rate during a mixed-build period.

A verdict needs the identity of the server that gave it before the memory can
hold it. Running each canary inside the version probe, on a client whose
server was just identified, gives it one, and the fleet memory that already
keys builds by identity keeps verdicts the same way. A second store keyed some
other way would have had its own retention and forgetting rules to keep in
step with the first. The one verdict that has no identity — one read over
HTTP, below — is held in such a store, and it takes its retention from the
same per-server count rather than a rule of its own.

**Why a settings canary reads the identity in its own statement.** A canary
the server accepts returns a row, and a row that holds `serverUUID()` names
the server that accepted the settings however the statement was routed:
through a connection the balancer re-dialled, or through an HTTP balancer
that routes requests one by one. A refusal
is an exception and returns no row, and the query-log union canary's
statement is the reader's own record selection, so neither can name its
server that way. Over the native protocol both fall back to the identity read
on the same client; over HTTP neither is attributed (below).

**Why the native-protocol probe holds one connection instead of using the
driver's pool.** The driver ends a statement's rows before it returns their
connection to the pool, so the next statement can find the pool empty and dial
a second connection, and a pooled connection past its lifetime is replaced
between two statements. Behind a load balancer the second connection can reach
another server: a refusal was then recorded against a server that accepts the
canary, and the server that refused held no verdict. Waiting for the pool to
take the connection back would leave the lifetime case, and a retry could not
tell which server had answered, so the probe dials a connection of its own,
through a `database/sql` handle apart from the pool, and holds it until a
statement fails.

**Why an identity read after every refusal, over the native protocol.** The
probe closes its connection when a statement fails, as the driver's pool does,
so the statement after a canary the server refused dials a new connection, and
behind a load balancer that connection can reach a different server. Reading
the identity again before the next canary ties the next refusal to the server
the new connection reached, at the cost of one trivial statement per canary
that was not accepted, per address. An accepted canary keeps the connection,
and its own row is the latest identity.

**Why a verdict over HTTP is held unattributed rather than attributed.**
Attributing a refusal, or a query-log union verdict, to the server the identity
read named needs the canary and that read to reach the same server. Over the
native protocol they share one connection. Over HTTP each statement is its own
request, and a balancer that routes requests one by one (chproxy, an nginx
`http` upstream, a cloud L7 balancer) can send them to different servers. A
refusal filed under the wrong server was then cleared by that server's next
accepted canary, while the server that refused never held the refusal, so a
disagreeing replica's refusal came and went with the routing. Holding the
verdict as an unnamed server's keeps it in force while the replica that gives
it keeps answering the canary, under the same retention as a remembered
server, and a server's own accepted canaries cannot clear it. The cost is that
an unattributed refusal outlives a replica's fix: it clears only once 40
complete probes per remembered server have not read it, rather than on the
first probe that lands on the fixed replica. A server error that is not a
refusal never pays that cost, because it is not a refusal verdict (below).

An unreachable verdict read over HTTP is not held, and over the native
protocol it is not stored on the server that gave it. An unattributed
unreachable verdict has no server to wait on: held for the full retention, it
would mark the canary unreachable for minutes after one failed request to any
replica, and an unreachable verdict says nothing about whether any server
accepts the canary.

Tying each statement to one server with an HTTP session (`session_id` on the
identity read, `session_check=1` on the canary, which a server without the
session refuses with `SESSION_NOT_FOUND`) was rejected for two reasons. The
driver redials after every error, and the hello request a redial sends carries
the statement's parameters, so a session-creating statement can create the
session on two servers, and a canary on the second would be attributed to the
first. And a balancer that alternates requests sends the request after the
session-creating one to another server every time, so no canary would ever
land on its session's server.

**Why each server runs the canary it ran longest ago first, over the native
protocol.** After a
refusal, the remaining canaries run on whichever server the next connection
reaches. With a fixed canary order, a balancer that hands out connections in
a fixed rotation can give the refusing replica the first connection of every
probe that reaches it, so it runs only the first canary, a refusal of any
later canary is never read, and nothing marks the fleet held. Starting each
probe one canary further along fixes that only when the probes that reach
the replica fall on different starting canaries: with three replicas, two
canaries and two connections per probe that reaches the refusing replica, the
probes that reach it are every other probe, so they all start on the same
canary. Ordering by the server's own history needs no such alignment: every
probe that reaches the replica runs a canary it has not run there, or the one
run there longest ago, first, so its refusals of every canary are read within
as many of its probes as there are canaries.

**Why a canary is not retried on a broken connection.** The driver's
transport retry dials a new connection, which behind a load balancer can
reach a server other than the one the identity read named, and the retry's
refusal would be attributed to the wrong server. An unretried failure is an
unreachable verdict. On a server with a remembered verdict it changes nothing
(see below); on a server with none — every server at boot, since the memory
starts empty — it keeps the feature off until a later probe reads a verdict,
as a failed retry would have. The connection is the probe's own, dialled for
it moments earlier, so the stale pooled connection the transport retry exists
for is not the case it gives up.

**Why an unreachable verdict keeps the remembered one.** A canary that got no
verdict carries no evidence about the server: the failure belongs to the
connection. Letting it replace a remembered refusal would turn the feature
back on until the next probe that reads the refusal again; letting it replace
a remembered permit would demote the fleet to unreachable on a transient
failure. On a server with nothing remembered, the unreachable verdict counts
toward the probe that read it only. Stored on the server, it would outrank
every other replica's permit, and mark the fleet held, until a probe landed
on that server again, which behind a native balancer can take longer than
the one re-probe interval a failed canary cost when nothing was remembered.

**Why a canary error is classified three ways.** A canary error is a
**forbidden** verdict held like any other when its code is a refusal, an
**unreachable** one when it reports a condition of the moment, and a
**forbidden** verdict for the probe that read it only otherwise.

Reading every server exception as a refusal would turn a timeout, a memory
limit or a burst of concurrent queries into a refusal; held the way a refusal
is held — over HTTP, for 40 complete probes per remembered server at the
10-second cadence, after the 5-minute probe that read it — a single such
error would keep the capability off for over eleven minutes against one
server, where a probe that forgets each verdict at the next one keeps it off
for one 5-minute interval. As unreachable, it is not held over HTTP and
leaves a server's remembered verdict in place over the native protocol, so a
capability already read available stays on, and one with no verdict yet
stays off only until the next probe.

Reading every server exception that is not a known refusal as unreachable
fails the other way. A refusal whose code is missing from the list would
leave a remembered permit in force: a server upgraded in place, or a profile
changed under a running process, would keep the capability on while every
query that uses it fails. So the conditions of the moment are the
enumerated side — the per-query limits, cancellation and quota, and the
server and cluster conditions the circuit breaker already counts as a
backend unable to serve — and any other server error turns the capability
off. It is attributed to no server and counts for the probe that read it
only, on either protocol, so it costs at most what it cost when every
exception was a refusal and nothing was remembered: off until the next
probe. Attributed to the server that gave it, it would stay in force behind
a native balancer until a probe landed on that server again.

The refusal codes were read off real servers from 24.8 to 26.10 by provoking
the conditions that refuse a canary: a readonly profile (`READONLY`),
`CONST` and `MAX` constraints on the setting a canary turns on and on the
settings it pins beside it (`SETTING_CONSTRAINT_VIOLATION`), a build that
predates the setting (`UNKNOWN_SETTING`), a workload name the server cannot
resolve under `throw_on_unknown_workload` (`RESOURCE_ACCESS_DENIED`), a
profile whose overflow mode is not `throw`, under which the query cache
refuses every statement on 25.3 and later
(`QUERY_CACHE_USED_WITH_NON_THROW_OVERFLOW_MODE`), and, for the query-log
union read, a server without the union table (`UNKNOWN_TABLE`) and a user
without the `SELECT` grant on it, or with a grant on some columns only
(`ACCESS_DENIED`). The union read also keeps the reader's own refusals of a
member that lacks a selected column (`UNKNOWN_IDENTIFIER`,
`NO_SUCH_COLUMN_IN_TABLE`). A readonly profile also refuses the identity
read, which carries settings, so a fleet probe runs a readonly server's
canaries only when a per-request HTTP balancer sends the identity read to
another server. `TestFleetProbe_EveryRefusalIsForbidden` provokes each of
these but the missing-column refusal and the grant on some columns only, on
a 26.8 and a 24.8 server, over both protocols; for every refusal but the
readonly one, which no fleet probe can run against a single server, it also
requires the fleet memory to hold the refusal on the next probe.

The query-log union canary reads a condition of the moment differently from
the settings canaries. A settings canary runs a trivial statement, so a
timeout or a memory limit on it says nothing about the statements the
feature would run; the union canary runs the reconciler's own read, so a
lasting condition fails that read too. Read as unreachable, it would leave a
permit in force over either protocol — the server's remembered verdict over
the native protocol, the held unattributed one over HTTP — and the
reconciler would keep reading the union, logging a failed poll each time,
for as long as the condition lasted. As a forbidden verdict for the probe
that read it only, it switches the reconciler to the local query log at that
probe and back at the first probe that reads the union cleanly. A momentary
condition on the canary costs the same one probe interval of the local log,
which is what any server exception cost when every one was a refusal and
nothing was remembered.

A refusal that occurs only for a moment is held like a lasting one, over HTTP
only. A freshly initialised server answers `UNKNOWN_TABLE` on
`system.all_query_log` for a few seconds after it starts accepting
connections. A probe over HTTP in that window holds the query-log union canary
forbidden for the full retention: the 5-minute interval after the probe that
reads it, then 40·N − 1 more probes at the 10-second cadence for N remembered
servers, about 11.5 minutes against one server, where a probe that forgets
each verdict at the next one keeps it off for one 5-minute interval. Over the
native protocol the next probe that reaches the server replaces its verdict.
The settings canaries' refusals come from the server's configuration and the
user's profile, not from start-up, so they are not brief; a 26.8 server
restarted with a workload already defined resolves it from its first answer,
so the workload canary's refusal is not brief across a restart either. Telling
a brief refusal from a lasting one would need a second reading before holding
it, and a refusal not yet held would let a disagreeing replica's refusal come
and go with the routing, which is what holding it prevents. A refusal never
makes `query_log_union` fatal: cerberus falls back to the local query log.

**Why the order is forbidden, then unreachable, then available.** A query can
land on any remembered server, so the fleet permits a setting only when every
server that answered permits it. A refusal is definitive evidence and the
failure to read a verdict is not, so a refusal wins: under `enforcing`, an
explicitly listed feature stays a fatal configuration fault at boot when any
reached server refuses it, rather than being softened by another server's
transport failure.

**Why a cluster replica adds no verdict.** The cluster arm reads every
replica's build in one `clusterAllReplicas` statement on one address. A canary
run that way fails as one statement, and the exception names no replica, so
the refusal could not be tied to a server. Treating the missing verdict as a
refusal would turn every capability feature off for any deployment that names
a cluster.

**Why a remembered verdict in force holds the fast cadence.** A server's
verdict can keep a feature off as long as the memory holds it, exactly like
its build can hold the version down. When the verdict in force on a canary is
one no server the last probe ran a canary on holds — read by that probe or
remembered for it — the fleet is held, so the re-probe
runs every 10 seconds and the memory sees the replica's verdict change, or
forgets a replica that left, within the time its retention is priced at. Only
the verdict in force counts, unlike builds, where every remembered build
counts: a build decides the version, the defect gates and the analyzer
decision, each in its own direction, while a canary's verdicts decide only
through their most conservative value. A probe that lands on the refusing
replica reaches the server holding the refusal in force and leaves the fleet
unheld, so a replica that disagrees for good holds the fast cadence only on
the probes that miss it. The remembered verdicts of a reached server count
because a replica that refuses several canaries gives only one refusal per
probe — the refusal closes the connection — so a probe that lands on it reads
one of its refusals and remembers the others; counting only the verdicts read
would hold the fleet on every probe, including the ones that reach it. A server the probe read without running a canary on it — through the
cluster replica list, or after a failed identity read — does not count, since
that probe could not have seen its verdict change: counting it would keep a
deployment that names a cluster on the steady cadence while a replica's
refusal it cannot re-read stays in force.

## Audited, not adopted

Not every settings family the audit epic (#2778) reviews earns a registry
entry. Recording an audit that found nothing to stamp is itself the useful
artifact — the alternative is the same family getting silently re-reviewed by a
future pass with no memory of this one.

### S3/remote-filesystem read tuning (prefetch + concurrent-read thresholds)

Production is a single node with S3-backed storage, so the working hypothesis
was that cerberus's cold dashboard scans need explicit tuning of ClickHouse's
prefetch and remote-filesystem concurrent-read settings. Probed live via chDB
(ClickHouse 26.5.1.1) rather than assumed from the settings' documented
defaults — `system.settings` reports:

| Setting                                                             | Live value | Live default |
| ------------------------------------------------------------------- | ---------- | ------------ |
| `remote_filesystem_read_prefetch`                                   | `1`        | `1`          |
| `allow_prefetched_read_pool_for_remote_filesystem`                  | `1`        | `1`          |
| `merge_tree_min_rows_for_concurrent_read_for_remote_filesystem`     | `0`        | `0`          |
| `merge_tree_min_bytes_for_concurrent_read_for_remote_filesystem`    | `0`        | `0`          |

Prefetch is already on. The remote-filesystem concurrent-read thresholds are
already at `0` — the most aggressive setting available, meaning ClickHouse
already runs EVERY remote-filesystem part read concurrently regardless of size,
unlike the local-disk counterparts (`merge_tree_min_rows_for_concurrent_read` /
`..._bytes_...`, which default to 163840 rows / 240 MiB — a real threshold,
because a local read is cheap enough that a small part isn't worth
parallelizing). ClickHouse's own defaults, on the exact deployment shape this
issue targets, are already tuned past what a `chopt` stamp forcing
`remote_filesystem_read_prefetch=1` or lowering an already-zero threshold could
add — the entire premise "stamp only where the default is off or measurably
wrong" resolves to neither being true. Per the audit-epic mandate (#2778) to
verify a proposal against the live server rather than assume it from
documentation alone, no `chopt` feature is registered for either family: it
would be machinery duplicating what the server already does unconditionally.

**The follow-up question this audit surfaced — settled negative (cerberus
issue #2827).** The issue's own "fan-out-heavy wide scans vs point lookups"
framing implied the OPPOSITE tuning direction might pay off: deliberately RAISING the
remote-filesystem concurrent-read thresholds (toward the local-disk defaults,
163840 rows / 240 MiB) on a detected narrow, highly-selective point-lookup
shape, to avoid the coordination overhead of spinning up concurrent S3 fetches
for a read that only touches a handful of granules. Benchmarked directly
against a real ClickHouse 26.8 server backed by a live MinIO (S3-compatible)
disk — 20M rows, a single `id = <literal>` point-lookup shape,
`clickhouse-benchmark` over 2,000 distinct random-id queries per configuration
with the mark cache dropped between runs: the default (`0`/`0`, max
concurrency) and the raised local-disk-matching thresholds measured
statistically indistinguishable throughput (83.577 vs 83.655 QPS, a ~0.1% gap,
well inside run-to-run noise). Smaller repeated trials (500 queries x 3) leaned
the OPPOSITE direction from the hypothesis — raised thresholds ~2-3% SLOWER,
not faster. A single-key point lookup only ever touches on the order of one
granule regardless of the concurrent-read threshold, so there is no
coordination overhead this setting family removes for that shape on real
S3-backed storage: the threshold governs whether a read gets SPLIT into
concurrent sub-ranges, and a read this narrow has nothing left to split either
way. No `chopt` feature is adopted; #2827 is closed with this evidence rather
than left open.

**Local filesystem cache** (`enable_filesystem_cache` + the server-side cache
disk) IS adopted by this issue, but as documented operator guidance plus
`/info` reporting rather than a `chopt` stamp — it is a server-config /
disk-sizing concern, not a per-query setting. See
[`docs/operations.md`](operations.md)'s "Local filesystem cache" section.
