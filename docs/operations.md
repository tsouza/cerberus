# Operations

Cerberus runs as a single stateless HTTP server backed by ClickHouse. This
page describes the runtime contract: configuration, dependencies, process
model, signals, and scaling.

## Configuration

> **Full configuration reference → [`configuration.md`](configuration.md).**
> Every `CERBERUS_*` variable, its type, default, and per-area grouping lives
> there. This page covers how the key knobs interact with the running service.

Every runtime knob is read at startup by `internal/config/config.go` (the solver
knobs by `internal/solver`), from a `cerberus.yaml` or from the matching
`CERBERUS_*` environment variable — a file is exactly equivalent to exporting
the variables it names, and the environment wins where both speak (precedence:
env > file > built-in default). See the
[configuration-file section in `configuration.md`](configuration.md#configuration-file).
The most operationally significant knobs:

- **`CERBERUS_CH_ADDR` / `_DATABASE` / `_USERNAME` / `_PASSWORD`** point cerberus
  at ClickHouse; swapping a local node for a managed cluster is an env flip.
- **`CERBERUS_CH_QUERY_MAX_MEMORY`** bounds per-query ClickHouse memory so a
  single over-broad query gets a deterministic rejection instead of racing the
  server-total cap; **`CERBERUS_QUERY_MAX_SAMPLES`** bounds cerberus-process
  memory the same way.
- **`CERBERUS_CH_BREAKER_*`** tune the ClickHouse-disconnect circuit breaker
  (below); **`CERBERUS_ADMIT_*`** tune the per-handler concurrency caps
  ([Scaling](#per-handler-concurrency-caps-admission-control)).
- **`CERBERUS_EVAL_ROUTE`** + the `CERBERUS_SHARD_*` knobs tune the
  sharded-pushdown solver (below); **`CERBERUS_OTLP_ENDPOINT`** enables
  self-telemetry export.

Misconfigured values fail fast: an unparseable duration, an unknown log level,
or a malformed OTLP header list aborts startup with a clear error rather than
silently downgrading behaviour. Secrets (CH password, OTLP bearer tokens) live
in the same env-var namespace and are sourced from Kubernetes `Secret` / Docker
`secrets:` / a vault-injecting init container — never committed.

### ClickHouse circuit breaker

Every CH-touching call is guarded by a circuit breaker
(`internal/chclient/breaker.go`). After `CERBERUS_CH_BREAKER_THRESHOLD`
consecutive failures inside `CERBERUS_CH_BREAKER_WINDOW` the breaker trips
OPEN and methods return `ErrCircuitOpen` without dialling — the handler
layer maps that into `503` with a `Retry-After` so clients back off
instead of stacking inner-stage retries against a dead upstream. After
`CERBERUS_CH_BREAKER_OPEN_INTERVAL` the breaker admits exactly one
HALF-OPEN probe; a successful probe closes the circuit, a failed one
restarts the backoff. That interval is exactly what `Retry-After`
advertises: the tripped breaker stamps its own recovery interval on the
error it returns, so widening `CERBERUS_CH_BREAKER_OPEN_INTERVAL` to protect
a fragile ClickHouse moves the header with it instead of inviting clients
back while cerberus is still fast-failing. The header is whole seconds
(RFC 9110), rounded up and floored at `1`, so a sub-second interval still
asks for a back-off rather than an immediate retry. Pool-acquire timeouts, `MEMORY_LIMIT_EXCEEDED`
rejections, and client-cancelled requests are treated as breaker-neutral
(they prove CH is alive, or say nothing about its health) and never
advance the failure count.

The defaults (`5` / `10s` / `5s`, enabled) reproduce the pre-tunable
hardcoded values exactly, so out-of-the-box behaviour is unchanged.
Tighten the knobs for a flappier CH, loosen them to tolerate longer
hiccups, or set `CERBERUS_CH_BREAKER_ENABLED=false` to switch the breaker
off entirely — a disabled breaker is always-allow and never trips, so a
saturated or dead CH surfaces as ordinary dial/query errors (useful when
an external proxy or service mesh already owns CH fail-fast).

**Blast radius — per-head breakers over one shared pool, and a dedicated
`/readyz` probe breaker.** The single `chclient.Client` is constructed once at
startup and holds a **registry of breakers, one per head** — `prom` / `loki` /
`tempo` for the data planes plus a dedicated `probe` breaker for `/readyz` —
all fronting the **one** shared ClickHouse connection pool. Each API head is
handed its own breaker via `Client.ForHead(head)`; the readiness pinger gets
the `probe` breaker. So a query storm that trips one head's breaker OPEN
isolates the fast-fail to that head:

- **Only the storming head returns 503.** A Prom query storm that drives 5
  consecutive CH-health failures trips ONLY the `prom` breaker; Prom queries
  short-circuit to `ErrCircuitOpen` → `503` + `Retry-After`, while Loki and
  Tempo keep their own CLOSED breakers and serve normally. One head's CH-path
  problem never 503s the other two.
- **`/readyz` stays green under a single head's storm, and names the tripped
  head.** The readiness probe pings through the dedicated `probe` breaker, which
  is driven ONLY by the low-rate, TTL-coalesced readiness pings — never by
  data-plane traffic. So a Prom-only storm 503s Prom queries while `/readyz`
  stays green and the pod is **not** evicted: it is still happily serving Loki
  and Tempo, and could serve Prom again within
  `CERBERUS_CH_BREAKER_OPEN_INTERVAL` once the HALF-OPEN probe recovers. The
  probe body still reports the tripped head — it carries a `heads` object with
  the live phase of every enabled head — so the fault is visible on the probe
  and not only in the breaker gauge. The pod goes unready when *every* enabled
  head is OPEN, which under the chart's split mode (one head per Deployment) is
  the single head that Deployment serves. A genuine total-CH outage also fails
  the readiness pings themselves, trips the `probe` breaker, and flips `/readyz`
  red → correct eviction. The probe breaker uses a slightly tighter default
  failure budget so a dead CH is reported red well inside the k8s
  `readinessProbe` eviction window even though it only sees the throttled probe
  stream. See [`health.md`](health.md#per-head-readiness).

**Bulkhead boundary (what this does NOT isolate).** Per-head breakers isolate
the **503-cascade + pod-eviction** blast radius, NOT pool or CH-server
saturation. All heads still share ONE connection pool: a fan-out that saturates
ClickHouse's server-side resources can still slow the other heads' queries
(pool-acquire timeouts are breaker-neutral by design and never trip a breaker),
and a `MEMORY_LIMIT_EXCEEDED` (code 241) storm counts as breaker SUCCESS (CH
answering with a typed cap is proof it's alive), so it does not trip the
storming head's breaker at all. The isolation earns its keep where one head's
queries time out (code 159) or hard-error CH-side at a rate tripping that
head's budget. A query whose latency — not CH health — is the problem is bounded
separately by the per-query wall-clock timeout
([`CERBERUS_QUERY_TIMEOUT` in `configuration.md`](configuration.md#query-limits-and-memory)).

Tune `CERBERUS_CH_BREAKER_*` (or disable the breaker) per the failure budget
each head should tolerate; the knobs apply to every head, and the `probe`
breaker's tighter default trip budget keeps readiness honest about a truly dead
backend. The per-head state + trip telemetry
(`cerberus_ch_breaker_state{head=…}` / `cerberus_ch_breaker_trips_total{head=…}`)
shows exactly which head tripped.

### Connection teardown contract

A pooled ClickHouse connection survives a query only when that query reaches
its terminal state with its context still live. clickhouse-go has exactly two
terminal branches: drain to end-of-stream and the connection is released back
to the idle pool; cancel and the driver writes `ClientCancel` and destroys the
socket, because a cancelled query leaves undrained bytes on the wire. There is
no third branch — a clean release requires reading the remainder.

So every cursor cerberus opens is torn down **close first, cancel second**, and
that ordering is structural rather than a property of some caller's defer
order: `chclient.CloseCursor` owns both halves. It closes the cursor on its own
goroutine while the query context is still live, races that drain against a
fixed budget, and on expiry cancels — which unblocks the driver — and joins the
drain before returning. Each cursor's ClickHouse query therefore runs on its
OWN cancellable child of the request context, so teardown can cancel that query
without touching anything else the request still needs.

The budget is the deliberate trade. A caller that walked away must not be able
to pin a pooled connection for the length of a result set nobody will read, so
past the budget cerberus takes the destroyed socket and frees the pool slot
immediately. `cerberus_ch_cursor_teardown_total{outcome="abandoned"}` counts
exactly those, and a sustained non-zero rate is the signal that queries are
returning far more rows than their callers consume — a query-shape problem, not
a pool-sizing one. A teardown that begins on an ALREADY-dead context is a
different event and is counted separately as `outcome="cancelled"`: the socket
was destroyed by the client hanging up or the request deadline expiring, and no
budget cerberus could choose would have saved it. See
[`observability.md`](observability.md) for how the three outcomes decompose
overall connection churn.

A dispatch that reached ClickHouse and ended short of the server's end of
stream — its context cancelled by the request deadline, a client disconnect, a
routed sibling's cancellation or a teardown budget; ClickHouse's own
`max_execution_time` or another server error aborting the statement; or a
transport error — also issues `KILL QUERY WHERE query_id = ? SYNC` for its own
`query_id` before its connection and admission are released, and waits up to
5 seconds for ClickHouse to confirm the statement stopped. A dispatch cancelled while it was
still waiting for a pooled connection or a dial never reached the server and
issues no kill. How promptly the server honours the kill depends on its build:
see
[Cancellation of CPU-bound expressions](clickhouse-optimizations.md#cancellation-of-cpu-bound-expressions).

The routed (multi-shard) path applies the same contract one level up: the
composed cursor signals its producers to STOP STREAMING, each producer tears
down its own cursor on its own live query context, and cancelling the shared
group context is the abort signal and bounded fallback — never the routine
teardown path. A composed cursor reports its own longer budget through
`chclient.ComposedCursor`, and the composed teardown itself is not counted —
its children each count their own. See [`solver.md`](solver.md), and
[`operations.background.md`](operations.background.md) for why that budget
cannot be nested inside a single connection's.

These resilience contracts — the breaker trip + recovery (and the
per-head isolation + dedicated-probe-breaker `/readyz` contract above), the
breaker-neutrality of query timeouts / admit + pool rejections, the
`/healthz`-stays-green-on-CH-outage invariant, and replica resilience
under a single-pod kill — are validated against a *real* k3d deployment
under *real* faults by the **live-stack chaos lane** (the `chaos` job in
`.github/workflows/e2e.yml`, driven by `.github/scripts/chaos-run.mjs`;
locally `just e2e-chaos`). It is informational (push-to-main + nightly +
manual only, never a PR gate) and sits above the deterministic
stubbed-querier unit chaos in the required `check` lane. See
[`test-strategy.md`](test-strategy.md) Layer 13 for the full
scenario + contract map.

### Sharded-pushdown solver

The sharded-pushdown solver (`internal/solver`,
[`solver.md`](solver.md)) handles the one query
class route A cannot bound: high **anchor fan-out** (`F = Range/Step`, e.g.
`sum(rate(m[5m]))` at a fine step over a wide range), where one statement's
peak intermediate cardinality exceeds the CH memory cap. For an eligible plan
it re-anchors `K` deep copies of the **same already-optimized plan** onto
disjoint slices of the anchor grid, emits each via the existing `chsql.Emit`,
and concatenates the result streams behind the existing cursor — no new
evaluator, no new SQL template, the same compat-gated route-A SQL per shard.

**ON by default (`CERBERUS_EVAL_ROUTE=auto`).** The solver routes in
production. `auto` is fail-toward-A: only
ELIGIBLE plans that clear the cost thresholds
(`CERBERUS_SHARD_MIN_FANOUT` / `CERBERUS_SHARD_MIN_ANCHOR_PAIRS`, and
`K >= 2`) take route B; everything else — instant queries, `now64`,
un-sliceable nodes, grid mismatches, below-threshold fan-outs, and every
non-PromQL head — stays byte-identical on route A. The flip is gated on the
`compatibility/prometheus-forced-route` CI job, which forces
`CERBERUS_EVAL_ROUTE=sharded` over the whole upstream PromQL corpus and fails
on any diff vs reference Prometheus.

**Modes:**

- `auto` (default) — route eligible, above-threshold plans; fail toward A
  otherwise.
- `single` — **disable routing.** The Planner still classifies every plan (so
  the shadow header stays populated), but never routes: every request runs
  route A, byte-identical to the pre-solver pipeline. Pin this to opt out.
- `sharded` — drop the cost thresholds to the floor (`K_min = 2`) so every
  ELIGIBLE plan routes; ineligible plans still stay on route A. Used by the
  forced-route compatibility lane as the corpus-wide proof; not a production
  setting.

**Shadow header.** Every response to a PromQL `query_range` carries the
additive `X-Cerberus-Route-Decision` header reporting the per-request
classification regardless of mode: `routed` (took route B),
`below-threshold`, `instant`, `instant-join`, `not-sliceable`, `high-D`,
`now64`, `grid-mismatch`, `incommensurate`, `scalar-heavy`,
`routing-disabled` (the reason recorded under `single`, where no threshold is
consulted at all), or `extraction-failed` (no grid carrier was measurable, so
the reported cost grid is zero for want of data rather than because the plan is
cheap). The header is **omitted**
for non-PromQL heads and when the solver is fully off (nil). It is purely
diagnostic — observe it to see what the solver would do (under `single`) or
did (under `auto`) without changing the wire body.

**All-or-nothing.** Whether a request is solved by route A or fanned out across
`K` shards, the client sees a single response. A shard failure surfaces as one
typed error (first-error-wins, cause-threaded), never a partial body. The
solver re-emits and re-executes per request — it never caches.

The remaining `CERBERUS_SHARD_*` / `CERBERUS_SOLVER_TIMEOUT` knobs — enumerated
with their defaults in
[`configuration.md`](configuration.md#schema-overrides-and-prometheus-resource-labels) —
tune the shard count, concurrency, per-request output cap, and
per-shard memory apportionment; their defaults are deliberately conservative
against over-routing (Grafana's auto-step makes `rate[5m] @ 15s` hit `F=20`,
which must NOT route at the default thresholds unless the total expansion is
spike-class).

**Failure-driven route memo (`CERBERUS_SOLVER_ADAPTIVE_ENABLED`, default
`true`).** The Planner's cost thresholds are static and can misclassify a
plan whose real, data-dependent cost only shows up at execution time.
`internal/routememo` (see
[`solver.md`](solver.md#failure-driven-route-memo)) retries a route-A
dispatch that fails on ClickHouse resource exhaustion once on route B, and
remembers the outcome against a literal-free fingerprint of the plan's cost
shape so a later cost-equivalent request routes directly instead of paying
the same failure again. See
[`operations.background.md`](operations.background.md) for why it defaults on.
Set it `false` to keep dispatch
byte-unchanged. `CERBERUS_SOLVER_ROUTE_MEMO_ENABLED` is the soft-deprecated
spelling: it still applies, the new name wins when both are set, and setting
it logs a deprecation notice at startup. Two more knobs tune it:

- **`CERBERUS_SOLVER_ROUTE_MEMO_ENTRY_TTL`** (duration, default: the
  `internal/routememo` package default of 30 minutes) — how long a recorded
  verdict is trusted before it ages out. Unset or non-positive leaves the
  package default in effect rather than disabling the memo.
- **`CERBERUS_SOLVER_ROUTE_MEMO_REVALIDATION_FRACTION`** (int, default: the
  package default of 2) — the divisor that places re-validation at the TTL
  midpoint. Same unset/non-positive-is-a-no-op contract as the TTL knob.

### Native rate (`timeSeriesRateToGrid`) — auto-enabled on 25.9+

The `ts_grid_range` optimization opts the eligible
`rate(<counter>[<range>])` query_range shape into ClickHouse's compiled
`timeSeriesRateToGrid` aggregate instead of the arrayJoin fan-out. The registry
labels it `Stability: Experimental` (the aggregate sits behind ClickHouse's own
`allow_experimental_time_series_aggregate_functions` setting), but it is
**auto-selected** under the default
`CERBERUS_CH_OPTIMIZATIONS=auto` on any server `>= 25.9`. The deprecated
`CERBERUS_EXPERIMENTAL_TS_GRID_RANGE` boolean (**default `false`**) still works
as an override under `auto` — `true` force-enables, `false` force-disables (the
escape hatch back to the fan-out) — but new deployments should rely on `auto` or
list `ts_grid_range` explicitly in `CERBERUS_CH_OPTIMIZATIONS`. The
native operator computes the same Prometheus `extrapolatedRate` *inside the
engine* — CH ported the calculation verbatim — closing the execution-layer gap
the SQL array machinery leaves at high cardinality. See
[`performance.md`](performance.md#the-durable-answer) for the why.

**Requirements and hard constraints:**

- **ClickHouse ≥ 25.9.** The `timeSeriesRateToGrid` / `…ResampleToGrid…`
  aggregates first shipped in CH v25.6.0, but they used a **closed**
  `[anchor-window, anchor]` membership window until **v25.9** (PR #86588 made it
  left-open / right-closed to match PromQL's half-open range selector). On a
  grid-aligned corpus (scrape interval == range) the closed left edge admits the
  sample sitting exactly on `anchor-window`, so 25.6–25.8 emit a rate at grid
  points where reference Prometheus emits nothing — a systematic divergence, not
  a measure-zero edge. So the auto floor for the whole family is **25.9**. The
  compose / e2e / compatibility deployment runs **26.8** (`versions.yaml`
  `quickstart_clickhouse`) and the chDB test substrate runs **26.5**
  (`versions.yaml` `chdb_substrate`), both ABOVE that floor, so the native
  path is genuinely exercised on every substrate. 26.5 is a line operators
  must not run — see "ClickHouse 26.5 — known-defective line" below; only
  the in-process chDB substrate runs it, and that is not evidence that 26.5
  is safe to deploy.
  The auto-picker gates on this floor automatically — it enables
  `ts_grid_range` only when the probed server is ≥ 25.9, so a connected older
  server keeps the fan-out and never diverges. (Force-enabling via the legacy
  `=true` flag against a < 25.9 server is still rejected at startup per mode.)
  The experimental ClickHouse setting
  `allow_experimental_time_series_aggregate_functions=1` is sent **only on the
  queries that actually use the native node** (cerberus detects a
  `RangeWindowGridNative` in the emitted plan and stamps the setting per-query), so
  enabling the flag never adds an unknown setting to unrelated queries.
- **The server must permit that experimental setting.** Meeting the 25.9 floor
  is necessary but not sufficient: a hardened ClickHouse profile that
  constrains/pins `allow_experimental_time_series_aggregate_functions`, or a
  readonly user, will reject the per-query stamp with
  `SETTING_CONSTRAINT_VIOLATION` / `READONLY`. cerberus **probes this**
  (a capability canary alongside the version probe) and gates the
  native family on the verdict: under `auto` a forbidden server silently falls
  back to the fan-out with a `WARN`; an explicit `ts_grid_*` (or the legacy
  force-enable) on a forbidden server is FATAL under `enforcing` and WARN+skip
  under `permissive` — exactly the version-floor semantics. See
  [`clickhouse-optimizations.md`](clickhouse-optimizations.md#capability-probe-experimental-ts_grid-setting).
- **Scope: `rate` (this section) plus its later query_range siblings.**
  `increase` / `delta` / `changes` / `resets` / `deriv` / `predict_linear` /
  `irate` / `idelta` each gained their own native `ts_grid_*` feature under
  the same 25.9 floor (see `clickhouse-optimizations.md` for the full table);
  every non-PromQL head stays unaffected by any of them. **Instant queries**
  (bare `rate(m[5m])` with no `query_range`) were unaffected by the WHOLE
  family until `ts_grid_instant` (floor 26.5, opt-in — cerberus issue #2748):
  with it enabled, an eligible instant `rate` / `changes` / `resets` / `deriv`
  / `predict_linear` query ALSO rides the native aggregate, fed a degenerate
  one-point grid instead of query_range's materialised one — the same flat
  per-series memory the matrix shape gets, in place of the alerting/
  recording-rule path's unbounded `groupArray` over the lookback window.
  `ts_grid_instant` governs exactly those five functions; an instant
  `increase` / `delta` query takes the fan-out.
- **The fan-out remains byte-for-byte available.** Pinning `ts_grid_range` off
  (an explicit list omitting it, or the legacy `=false`) restores the
  established fan-out exactly; on a < 25.9 server it is the only path. Every
  existing golden, the compat 747/747 corpus, and the compose / e2e lanes are
  structurally the fan-out shape.

See [`operations.background.md`](operations.background.md) for the dual-emit
parity validation behind this path and the divergence bound its test enforces.

### Upgrading ClickHouse under the native time-series aggregates

The native `timeSeries*ToGrid` aggregates behind the `ts_grid_*` features
version their partial-aggregation state, and the version changes between
minor releases:

| ClickHouse builds                                                         | State format |
| ------------------------------------------------------------------------- | ------------ |
| 25.9 through 26.6 (25.9.7.56, 25.10.7.6, 26.3.33.24, 26.5.7.64, 26.6.8.7) | 2            |
| 26.7 (26.7.1.1315 through 26.7.13.12)                                     | 3            |
| 26.8 (26.8.1.2041 through 26.8.10.6)                                      | 4            |

Two servers on different formats refuse each other's state with
`INCORRECT_DATA` (code 117). Patch builds inside one minor read each other's
state.

- **Rolling upgrades need no cerberus change.** Cerberus never ships a
  partial state between servers. The emitter refuses to render a native
  aggregate at a query level that reads a table directly, so a `Distributed`
  table returns rows and the whole aggregation runs on the server cerberus's
  connection lands on. Every native query also pins
  `allow_experimental_parallel_reading_from_replicas = 0`, which overrides a
  server profile that turns parallel replicas on — the one mechanism that
  ships states through a subquery. A multi-shard or replicated deployment can
  upgrade its servers in any order, across either boundary or both at once,
  with the native path on throughout. `just ts-grid-state-format-integration`
  proves this on two-shard clusters for every step of such an upgrade, in both
  initiator directions and under the `Distributed` settings a profile can
  change, and on a mixed-version replica pair with parallel replicas on in
  the server profile.
- **A profile that forbids the parallel-replicas pin disables the native
  path.** The capability probe stamps the same settings as a native query, so
  a constrained or readonly profile that refuses
  `allow_experimental_parallel_reading_from_replicas` keeps every `ts_grid_*`
  feature on the fan-out.
- **The persisted downsample tier crosses every version.** Its
  `timeSeriesLastTwoSamples` state has the same format on 25.9 through
  26.8.1.2041: parts written before an upgrade read and merge after it, and
  replicas on different versions exchange parts.
- **Queries outside cerberus can break mid-rollout.** A hand-written query or
  dashboard that calls a `timeSeries*ToGrid` aggregate directly over a
  `Distributed` table makes the shards ship states, and fails with
  `INCORRECT_DATA` while the participants straddle a format change. Wrap the
  `Distributed` read in a subquery, or finish the rollout.
- **One answer changes at 26.8.1.2041.** A NaN-versus-finite duplicate
  `(series, timestamp)` answers from the finite sample on the native path
  from 26.8.1.2041 on, and by row order before it; while a rollout is mixed,
  the answer follows the version of the server cerberus's connection lands
  on. See [`compatibility.md`](compatibility.md) for the exact shape.

### Recursive-CTE parallelism — recommend ClickHouse ≥ 26.6 for trace structure

The TraceQL structural operators (`>>`, `&>>`, the Explore-Traces structure tab)
lower to a `WITH RECURSIVE` nested-set numbering over the per-trace span forest
(`internal/chsql/nested_set_annotate.go`). Through 26.5, a `GROUP BY` over a
large recursive-CTE result was single-threaded server-side; **ClickHouse 26.6
parallelizes it**. This is automatic — no setting, no cerberus knob, no version
gate — so any server on 26.6+ runs the structural-join arm across cores with no
config change. cerberus's per-query memory bound on this path (the top-N
`BoundedTraceScope` leaf gate that caps how many traces feed the recursion)
holds on every floor; 26.6 only makes the bounded recursion *faster*. There is
no correctness floor here (the SQL runs on every server cerberus starts against), so it stays a **recommendation,
not a requirement**: trace-heavy deployments leaning on the structure tab should
prefer 26.6+, everyone else is unaffected.

### ClickHouse builds with a defective query condition cache

Most builds from 25.3 up to the 26.x backports return wrong results through
ClickHouse's query condition cache; the exact ranges are under
[Known-defective server builds](clickhouse-optimizations.md#known-defective-server-builds).
On those builds cerberus withholds the `condition_cache` optimization and sends
`use_query_condition_cache=0` on every query. Upgrade to a fixed build
(`26.3.17.56`, `26.4.5.143`, `26.5.6.64`, or any 26.6 release or later) to get
the cache back.

**Breaking change:** an explicit `condition_cache` in
`CERBERUS_CH_OPTIMIZATIONS` under the default `enforcing` mode now **fails
boot** on every 25.x build and on the affected 26.x builds, where it used to
enable the cache. Drop `condition_cache` from the list (keep `auto`), switch to
`CERBERUS_CH_OPTIMIZATIONS_MODE=permissive` to have it skipped with a warning,
or upgrade ClickHouse.

The override is decided across every node cerberus can reach: each configured
ClickHouse address and, when `CERBERUS_SCHEMA_CLUSTER` is set, every replica of
that cluster. Any one of them on an affected build keeps the override on for
all queries; it is lifted only once every one of them answers from a fixed
build. The optimization set is resolved against the same nodes, using the
lowest build among them, so a feature the oldest node lacks stays off. A
replica hidden behind a load balancer that neither setting names is read only
when a probe lands on it; cerberus remembers each server a probe read and
decides across all of them
([Replicas behind a load balancer](clickhouse-optimizations.md#replicas-behind-a-load-balancer)).
List every address, or set the cluster, when builds can differ across nodes:
the whole fleet is then read on every probe, including the first one after
cerberus starts.

A server reporting a non-upstream version string (a vendor suffix such as
`.altinitystable`, or an extra version field) is judged by its `major.minor`
line alone, because its build numbers do not follow upstream's: a vendor build
on any line an affected range touches is treated as affected, and cerberus logs
a warning at boot.

Every build from 25.3 through 26.8 — the 26.3 and 26.8 LTS lines included —
also shares the cache's verdict across sessions that parse a String to a float
differently ([ClickHouse#119168](https://github.com/ClickHouse/ClickHouse/pull/119168)).
That one needs no action: while any node it can reach runs such a build,
cerberus sends `use_query_condition_cache=0` on just the queries whose filter
parses a String to a float (a LogQL numeric or bytes label filter, a TraceQL
numeric attribute comparison), and every other query keeps the cache
([Shape-scoped defects](clickhouse-optimizations.md#shape-scoped-defects)).

Every build from 26.1 through 26.6 — the 26.3 LTS line included — likewise lets
a join runtime filter's verdict into the cache under the predicate of a
`merge()` read, where it hides rows from every later read of that predicate.
That one needs no action either: cerberus sends `use_query_condition_cache=0`
on just the queries that `INNER JOIN` a `merge()` read (a PromQL vector-vector
binary operation over float samples)
([Shape-scoped defects](clickhouse-optimizations.md#shape-scoped-defects)).

**Upgrade a fleet still on an unsupported server older than 25.6 past 25.6
before any node enters these ranges.** The settings cerberus sends against these defects do not exist on
older servers, which reject the whole query (`UNKNOWN_SETTING`):
`use_query_condition_cache` below 25.3 and `optimize_use_projection_filtering`
below 25.6. While the fleet mixes an affected build with one too old for the
setting, a query of the gated shape that lands on the old node fails with
HTTP 502 and a message naming the setting, the defects it avoids and the
release to upgrade that node to; the same query answers correctly on the
other nodes, and no node answers it wrong. Under the condition-cache ranges
above, the old node rejects every query this way
([Mixed-version fleets](clickhouse-optimizations.md#mixed-version-fleets)).

### ClickHouse 26.5 — known-defective line

**Do not run cerberus on ClickHouse 26.5.x.** The 26.5 line (reproduced on
26.5.1 through 26.5.6, and on the chDB build of the same line) carries an
upstream query-execution regression in the top-K prefilter that backs
`ORDER BY <sorting-key column> … LIMIT n`: when the same attribute map appears
in both the `WHERE` predicate and the projection, the prefilter is handed the
map column where it expects the sort key and the server aborts the query with

```text
Code: 53. Type mismatch in IN or VALUES section. Expected: DateTime64(9).
Got: Map: while executing 'FUNCTION __topKFilter(Timestamp) …'
```

26.4 and earlier are unaffected (the optimisation does not exist), and
**26.6 fixes it**. The defect is gated on `LIMIT n` with
`n <= query_plan_max_limit_for_top_k_optimization` (default 1000).

For cerberus the blast radius is the Loki **`/loki/api/v1/detected_fields`**
endpoint — its peek projects `Body` + both attribute maps while the stream
selector filters on `ResourceAttributes`, and its default `line_limit` is
exactly 1000 — so Grafana's Logs Drilldown renders "Fields: 0" and the endpoint
returns 502 on every request. Sibling surfaces are clear: `/patterns` projects
the timestamp alongside the body (which sidesteps the prefilter), and the log
query path filters inside a subquery, so both keep working. Nothing is silently
wrong — the defect always aborts the query rather than returning bad rows.

Cerberus does not work around this in emitted SQL (see
[`operations.background.md`](operations.background.md)). The boot-time
requirements check instead **warns** when it
sees a 26.5 server (it does not refuse to start — the rest of the gateway is
healthy), and the k3d e2e substrate is pinned to the bundled 26.8 build.

### Classic-histogram quantile memory

`histogram_quantile` over a classic histogram reduces each series' in-window
samples to one bucket ladder and, under an aggregation (`sum by (le)`,
`avg by (le)`, and the other aggregations), merges the ladders of every
series into one layout. On the instant path — over `rate`, `increase`,
`sum_over_time`, `avg_over_time`, `max_over_time`, `min_over_time` or
`last_over_time` of a bucket selector, or over the bare selector, with or
without an aggregation around it — a per-series window ceiling bounds that
work. It is checked once the window stage has collected each series and
before it folds it. A series whose window holds more bucket entries (every
in-window sample's finite bounds plus its `+Inf` bucket) than the ceiling
refuses the query with HTTP 422 and the message `classic-histogram window
exceeds the bucket-entries-per-series resource bound`. Unset, the ceiling is
derived from `CERBERUS_CH_QUERY_MAX_MEMORY` as the cap over 281 bytes per
entry: `3821145` at the 1 GiB default, which is 74,924 samples of a 50-bucket
layout, linear in the cap (`1910572` at `512Mi`, `7642290` at `2Gi`), and the
1 GiB value when the cap is `0`. It does not depend on `max_threads`. Setting
`CERBERUS_PROMQL_CLASSIC_BUCKET_WINDOW_SERIES_MAX_ENTRIES` to a positive entry
count pins it.

On the range path, the window stage as a whole is bounded by the fan-out's
fold-cost ceiling (`CERBERUS_CH_RANGE_BUCKET_FANOUT_GROUP_MAX_COST_UNITS`, see
[`configuration.md`](configuration.md)). A query over it is refused with HTTP
422 and the message `histogram window fold exceeds the collapsed-payload
resource bound`.

Nothing else bounds the quantile: neither the instant window stage as a whole
nor the cross-series merge, instant or range. A classic-histogram quantile that needs
more memory than the cap runs until ClickHouse aborts it at
`CERBERUS_CH_QUERY_MAX_MEMORY` (code 241). For any query carrying a
classic-histogram quantile, instant or range, the Prometheus head answers that
abort with HTTP 422, errorType `execution`, and
the message `classic-histogram quantile exceeds the ClickHouse memory limit
(per-query cap <bytes> bytes)`, or the same message without the parenthesis
when no per-query cap is configured. Every other query ClickHouse aborts at
the cap answers the generic memory-limit message (`query processing would use
too much memory in query execution (ClickHouse memory limit exceeded; per-query
cap <bytes> bytes)`).

`CERBERUS_PROMQL_CLASSIC_BUCKET_MERGE_MAX_ENTRIES` and
`CERBERUS_PROMQL_CLASSIC_BUCKET_MERGE_MAX_COST_UNITS` are accepted, in
`cerberus.yaml` and in the environment, and ignored: whatever their value, the
quantile runs as it does without them. Each one set logs one startup warning
naming it. Remove them from the deployment's configuration.

The calibration and its measurements are recorded with the constant in
`internal/promql/classic_bucket_window_bound.go`.

### ClickHouse read limits

Cerberus stamps no read limit, but the ClickHouse user it connects as can
carry one among its profile settings: `max_rows_to_read` /
`max_rows_to_read_leaf` (and the row limits of the same family, such as
`max_rows_to_group_by` with `group_by_overflow_mode = 'throw'`) refuse a
query with code 158 `TOO_MANY_ROWS`, and `max_bytes_to_read` /
`max_bytes_to_read_leaf` with code 307 `TOO_MANY_BYTES`. Every head answers
such a refusal as a query that asked for more than the deployment allows,
never as a backend fault:

| Head       | Status                         | Body                                                                                                      |
| ---------- | ------------------------------ | --------------------------------------------------------------------------------------------------------- |
| Prometheus | 422                            | errorType `execution`, `query processing would read too much data: ClickHouse refused the query: <limit>` |
| Loki       | 422                            | errorType `execution`, the same text                                                                      |
| Tempo      | 422 (gRPC `ResourceExhausted`) | `message` naming `<limit>`                                                                                |

`<limit>` is ClickHouse's own sentence naming the limit and its value, for
example `Limit for rows (controlled by 'max_rows_to_read' setting) exceeded,
max rows: 600.00 thousand, current rows: 1.00 million`. The refusal is
breaker-neutral and is labelled `cerberus_error_reason="resource_exhausted"`.

### Prometheus resource-attribute labels

The Prometheus head projects each metric row's OTel `ResourceAttributes` map as
Prometheus labels alongside the per-datapoint `Attributes` map — **on by
default**. Fleet metrics carry their resource-level keys (`k8s.namespace.name`,
`deployment.environment.name`, …) as ordinary labels you can filter and group
on. The projection runs in lock-step across every read surface: the bare
selector, `sum`/`avg by(...)`/`without(...)` aggregations, the matcher `WHERE`,
`/api/v1/series`, `/api/v1/labels`, and `/api/v1/label/<name>/values`.

Keys are sanitized dot→underscore on the wire for Prometheus legality
(`k8s.namespace.name` → `k8s_namespace_name`); a matcher like
`{k8s_namespace_name="prod"}` reverses the sanitized name through the
dot↔underscore candidate chain to filter the stored dotted key. A label name a
query writes outside a matcher — in a `by`, `without`, `on`, `ignoring`,
`group_left` or `group_right` list, as `count_values`' label, or as a label
argument of `label_replace`, `label_join`, `sort_by_label` or
`sort_by_label_desc` — names the label under its sanitized spelling, so
`sum by (k8s.namespace.name)` groups as `sum by (k8s_namespace_name)` does and
answers the label as `k8s_namespace_name`. On a key collision the
per-datapoint `Attributes` value **wins** over the `ResourceAttributes` value
(the Prometheus convention that a datapoint label overrides a resource label).
The dedicated `ServiceName` column answers `service_name` wherever it holds a
value; a row whose column is empty answers the `service.name` (or
`service_name`) its attributes hold. Where the table's sorting key holds
`ServiceName`, a `service_name` matcher that accepts a finite set of values —
an equality, or an alternation such as `service_name=~"api|web"` — reads only
the granules that can hold one of them or an empty column, in PromQL and LogQL
alike.

**Cardinality.** Promote-all is **unbounded by design**: high-churn resource
keys (`k8s.pod.name`, `k8s.pod.uid`, `host.id`) become labels and multiply
active-series cardinality. To bound it, set `CERBERUS_PROM_RESOURCE_LABELS` to a
comma-separated allowlist of resource keys in their **original dotted** form —
opt-IN narrowing, empty/unset promotes every key. List only the resource keys
you actually query on at scale. See
[`configuration.md`](configuration.md#schema-overrides-and-prometheus-resource-labels).

**Memory.** Promoting resource attributes is not free: the merge
(`mapUpdate(sanitize(ResourceAttributes), sanitize(Attributes))`) runs
per-scanned-row at the scan leaf — before the staleness filter and the
range/aggregate reduction — so ClickHouse materialises a merged label map for
every row a query touches, and cerberus decodes the larger map for every result
row it buffers. The per-query heap cost grows roughly proportional to
*(rows scanned × promoted-resource-key count)*. A chDB-backed handler benchmark
(`BenchmarkResourceAttr_Range*` in `internal/api/prom`) measured **~+65% heap
per query** with the merge ON vs OFF on a 7-resource-key dataset — a genuine,
GC-recoverable per-query cost, not a leak (each query's cursor + buffered
matrix is released once the response is written). Size cerberus's memory limit
(and `GOMEMLIMIT`, which Go's GC needs since it does not read cgroup limits)
for the heavier per-query footprint, **or** trim the promoted set with
`CERBERUS_PROM_RESOURCE_LABELS` so only the keys you query on carry the cost.
The e2e manifest (`test/e2e/k3s/cerberus-values.yaml`) sizes the pod at 2560Mi /
`GOMEMLIMIT=2048MiB` for the promote-all default under the full dashboard
sweep; a tighter allowlist lets you run leaner.

### Maximum trace duration

The TraceQL head evaluates each trace from a window wider than the query's
own. `CERBERUS_TEMPO_MAX_TRACE_DURATION` (default `1h`) is the longest trace it
assumes, and everything a trace is evaluated against reads the trace's spans
inside the query window widened by that duration on both sides:

| Endpoint                                         | Traces evaluated                                                   | Window the returned spans come from | Window each per-trace lookup reads |
| ------------------------------------------------ | ------------------------------------------------------------------ | ----------------------------------- | ---------------------------------- |
| `/api/search`                                    | those overlapping `[start, end]`, read over `[start - L, end + L]` | `[start - L, end + L]`              | `[start - L, end + L]`             |
| `/api/metrics/query_range`, `/api/metrics/query` | —                                                                  | `(start - step, end]`               | `(start - step - L, end + L]`      |

`L` is the configured duration. The per-trace lookups are `rootName`,
`rootServiceName` and `traceDuration`, in every form a query uses them — a
comparison with a literal, with a span operand, and inside a spanset operation —
the per-trace cohort behind a spanset aggregate used as an operand of a
spanset operation (`({ … } | count() > 1) && { … }`), the non-root selection of
`compare()`, and what a structural relation or the nested-set numbering reads:

- the partner side of a structural relation — the operand whose spans the
  relation tests the returned spans against: the left operand of a positive or
  negated relation, and both operands of a union relation (`&>>`), which
  returns its spans inside the window the returned spans come from;
- the relation's walk from each trace's root, and the recursive closure of
  `>>` and `<<`;
- the nested-set numbering (`nestedSetLeft`, `nestedSetRight`,
  `nestedSetParent`);
- on a metrics query over any of these or over a spanset operation (`&&`,
  `||`), every read of the metric's input: the metric still counts only the
  spans inside its own window.

A windowed search evaluates the traces that overlap `[start, end]`: a trace
whose earliest span start is at or before `end` and whose latest span end
(start plus duration) is at or after `start`, its spans read over
`[start - L, end + L]`. A trace overlaps the window through any span, matching
or not, so one whose spans all start before `start` overlaps it when one of
them ends inside it, and one with spans on both sides of the window overlaps
it with none inside.

The search returns `limit` of the overlapping traces that match, and every
matching span of each inside `[start - L, end + L]`, the spans outside the
query window included:

1. the traces with a matching span inside `[start, end]`, newest first by
   their earliest matching span;
2. while places remain, the other overlapping traces that match, newest first
   by their earliest matching span.

A search ending in a spanset aggregate (`{ … } | count() > 1`) ranks a trace
under (1) when its aggregate reads a span inside `[start, end]`. Every
spanset aggregate of a search — the one ending it, and one a later stage
reads, such as the first `count()` of `{ } | count() > 0 | count() > 1` — reads
the spans of the whole trace inside `[start - L, end + L]`, so two aggregates
over the same spanset read the same span rows.

An evaluation error — a division or modulo by zero, a `!` over a non-boolean —
fails the search when a span of a trace that overlaps `[start, end]` raises it:
a span the search reads for its matches inside the window or for what they are
evaluated against, a span of a trace it returns, and, while places remain
under (2), a span of any overlapping trace. A span of a trace that does not
overlap `[start, end]` fails nothing. An error raised inside a long arithmetic
expression, which the head computes in regions of lambdas, fails the search
only when a span inside `[start, end]` raises it (#4727).

With `CERBERUS_TEMPO_STRUCTURAL_TWO_PHASE=false`, a recursive structural
relation at the top of the query, alone or under a `select(...)`, chooses its
traces from, and returns, its matching spans inside `[start, end]` alone.

A tag-values request whose `q` names a literal, or whose unscoped tag
expands past the condition-group cap, answers the literal, or the cap's
error, when a trace overlaps its window, by the rule above.

A metrics query counts the spans inside its own window.

A trace no longer than `L` reads the same values reference Tempo reads, which
evaluates the whole stored trace of every trace that overlaps the window: a
root span that starts before the window resolves `rootName` and
`rootServiceName`, a trace that ends after the window is measured to its last
span, a span inside the window keeps an ancestor or a root that starts before
it, and the nested-set numbering counts every span of the trace.

A trace longer than `L` is clipped at the widened edges:

- a root span that starts before `start - L` is not read, so `rootName` and
  `rootServiceName` read `""`, as for a trace with no root span;
- `traceDuration` covers only the trace's spans inside the widened window;
- a structural relation and the nested-set numbering see only the trace's
  spans inside the widened window, so a span whose ancestor or root starts
  before `start - L` has none.

Set `L` at or above the longest trace the instrumented services emit. Every
per-trace scan reads `2 × L` more of the time axis than the query window, so a
15-minute search reads 2 hours 15 minutes for its per-trace lookups, its
structural partner spans and its nested-set numbering at the default; raising
`L` raises that cost in proportion. `0` reads per-trace values
and search spans from the query window alone, which clips every trace that
crosses a window edge.

## Backing services

**ClickHouse** is the only mandatory backing service, reached
exclusively through the `CERBERUS_CH_*` connection inputs. Swapping a
local single-node CH for a managed ClickHouse Cloud cluster is a matter
of flipping the env vars and restarting the process — there is no code
path that knows or cares whether the resource is local, in-cluster, or
remote.

**OTLP collector** (optional) for self-telemetry is treated the same
way: `CERBERUS_OTLP_ENDPOINT` may point at a sidecar, a cluster-local
collector, or a SaaS ingest URL. When unset, cerberus installs no-op
trace, meter, and logger providers and runs as a zero-collector-dependency
binary.

## Process model

Cerberus holds no operational state. There is no query cache, plan
cache, result cache, or session store — every HTTP request goes through
parse → lower → optimize → emit → execute against ClickHouse from a
clean slate. The only in-process memory that survives a request is:

- The ClickHouse driver connection pool (`internal/chclient`), and the
  per-head circuit breakers that front it.
- The schema configuration (`internal/schema`, immutable after startup).
- A short-TTL cache inside the readiness probe handler
  (`internal/api/health`) so probe traffic does not amplify into
  ClickHouse pings.
- The resolved ClickHouse capability set (`internal/chopt`), refreshed on the
  re-probe cadence so the strategies a query dispatches through describe the
  server that is actually connected.

None of these survive a process restart, and none are shared across
replicas. ClickHouse is the durable store; cerberus is a stateless
translation layer in front of it.

## Port binding

Cerberus serves the Prometheus, Loki and Tempo APIs, gRPC, metrics and
probes on `CERBERUS_HTTP_ADDR` (default `:8080`). There is no separate admin port.
The port number is independent of the protocol.

### HTTP/2 (h2c) + gRPC on the same port

By default the listener accepts HTTP/1.1 and cleartext HTTP/2 (h2c) with
prior knowledge; an HTTP/1.1 `Upgrade: h2c` request is served as HTTP/1.1.
A terminating proxy can negotiate
HTTP/2 with Grafana and forward h2c to Cerberus.

With inbound TLS enabled, the same port accepts HTTPS only. ALPN
negotiates HTTP/1.1 or HTTP/2. The server dispatches HTTP/2 requests with
an `application/grpc` content type to the Tempo streaming service when
enabled. Loki WebSocket tail uses HTTP/1.1.

### Client certificates

Use this `cerberus.yaml` configuration to serve HTTPS with client authentication:

```yaml
http:
  addr: ":8443"
  tls:
    enabled: true
    certFile: /tls/server.crt
    keyFile: /tls/server.key
    clientCAFile: /tls/clients.pem
```

Mount the PEM files read-only. Supply the server certificate followed by
intermediates, its matching private key and a dedicated trust bundle for
client certificates. The listener requires TLS 1.3. Restart after rotation.
Missing files, a mismatched key or a trust bundle without certificates
prevent startup. Supplying file settings with TLS disabled is an error.

Configure each Grafana datasource with the HTTPS address, the CA that
issued the server certificate and a client certificate and key. For Tempo
streaming, configure the gRPC client for TLS on the same port. The
`CERBERUS_CH_TLS_*` settings govern the separate ClickHouse connection.
See [configuration](configuration.md) for environment overrides and
[probe settings](health.md#kubernetes-probe-configuration) for Kubernetes.

## Security posture

Authentication is disabled by default. Without it, every route on the
listener answers any caller that can reach the port: restrict network
access to trusted callers or an authenticating proxy, with a
`NetworkPolicy` (or security group) that lets only that proxy dial the
port. The chart's `ingress.enabled=true` publishes the port
unauthenticated unless its annotations configure authentication. With
client authentication enabled, an ingress or proxy that terminates TLS
does not forward the caller's certificate: either pass TLS through to
Cerberus, or have the proxy open its own TLS connection to Cerberus with a
client certificate the client CA trusts, in which case Cerberus
authenticates the proxy rather than the caller. With client
authentication enabled, only GET and HEAD on `/healthz` and `/readyz` are public over HTTPS.
Readiness exposes dependency status. Restrict access to probes at the
network boundary. All other endpoints, including `/info`, `/metrics`,
profiling and WebSocket upgrades, require a trusted client certificate.

Cerberus asks for a certificate during the handshake. On a connection's
first protected request it verifies the presented chain for client
authentication against the client CA bundle; a client that presents more
than four certificates (its leaf and up to three intermediates) is
refused without verification. Every protected request on the connection
then re-checks that each certificate in the verified chain is within its
validity period before dispatch. Missing or untrusted credentials return
HTTP 401 in the requested API's error format or gRPC `UNAUTHENTICATED`. A
TLS handshake failure occurs before an HTTP response can be sent.
Existing streams are checked at admission. The listener does not consult
revocation lists or OCSP.

Each accepted client has access to all enabled query APIs. Cerberus does
not enforce roles or isolate tenants. Use a separate authorization boundary
for per-user access. See [SECURITY.md](../SECURITY.md).

**No tenant header is read.** `X-Scope-OrgID` is ignored on every
serving path, so a multi-tenant Grafana pointed at one cerberus gets one
undivided view of the configured ClickHouse database — every tenant's
metrics, logs, and traces, whichever tenant asked. (The
`CERBERUS_VERIFY_REF_*_ORG_ID` settings are reference-side only: they
tenant the *incumbent* Loki / Tempo that `cerberus migrate verify`
queries, not cerberus.) Per-tenant separation has to come from the
deployment: one cerberus per tenant, each with its own ClickHouse user
and database, or a proxy that enforces the split before the request
arrives.

**Give the gateway a read-only ClickHouse user.** The query path only
ever issues `SELECT`, so the credential in `CERBERUS_CH_PASSWORD` needs
nothing but read access to the telemetry database. Provision DDL rights
separately for the paths that actually create objects —
`CERBERUS_AUTO_CREATE_SCHEMA` / `CERBERUS_AUTO_CREATE_DATABASE` and
`cerberus migrate` — and prefer running those as a one-shot job under a
different user rather than granting the long-lived gateway the ability
to write. Note the interaction with the native `ts_grid_*` family
documented under [Configuration](#configuration): a `readonly` profile
that forbids the per-query experimental setting makes cerberus fall
back to the fan-out shape.

**Error bodies carry no ClickHouse text.** A failed query's
`{status:"error", error:"…"}` envelope carries what cerberus wrote
itself — parse and lowering rejections, budget and timeout messages,
the breaker's vocabulary — plus the stage markers (`engine: execute:`,
`chclient: query:`) that say where the failure happened. A ClickHouse
server exception is substituted in place with the fixed string
`ClickHouse rejected the query`, so no ClickHouse error code, type
name, table, column, or fragment of the emitted SQL reaches the body.
The substitution (`chclient.SafeMessage`, pinned by
`internal/chclient/safemessage_test.go`) is not per-call-site: it sits
inside the single envelope writer of each head and the Tempo gRPC
status encoder, and it covers both dial types — the row dial's
`*clickhouse.Exception` and the columnar dial's `proto.Exception`,
whose rendering carries a `while executing 'FUNCTION …'` trailer naming
the emitted SQL's internal aliases. The full exception text is
unaffected on the logging and tracing side, so the log and span sinks
belong inside the boundary even though the response body no longer
does. The port still belongs behind an authn boundary for the reason
above — with authentication disabled, everything on it answers any
caller — rather than because of what an error body discloses.

**The diagnostic surface is opt-in, except `/info`.**
`/debug/pprof/*` is mounted only under `CERBERUS_DEBUG_PPROF=true` (and
logs a `WARN` for as long as it is on), so enable it transiently and
turn it back off. `/info` has no switch: it answers every request it
serves (with client authentication enabled, every authenticated request)
with `200` and the build identity plus the configured ClickHouse address and database
(never credentials) — see [`health.md`](health.md). Both are internal
surfaces; neither should be routable from outside the boundary.

**CORS and the tail WebSocket.** Cerberus emits no
`Access-Control-Allow-*` headers, so a browser refuses cross-origin XHR
against it. The exception is Loki's tail WebSocket
(`/loki/api/v1/tail`), which accepts every `Origin` — upstream Loki's
posture, and the one cerberus matches, since the endpoint is consumed
same-origin by Grafana or out-of-browser by `logcli`. WebSocket
handshakes are not subject to CORS, so a proxy that authenticates with
cookies should check `Origin` itself; one that authenticates with a
header or mTLS is unaffected.

**The passwords in the repo are fixtures.** `docker-compose.yml`,
`test/e2e/**`, and the integration tests all use `cerberus` (and
Grafana's `admin`) as literal dev credentials for throwaway local
stacks. They are not defaults the shipped binary or the chart carries:
the chart takes `clickhouse.existingSecret` (or synthesises a Secret),
and the process reads the credential from the environment. Copying a
compose fixture into a real deployment is how those strings become a
problem.

## Scaling

Cerberus scales horizontally by adding replicas. Because the process is
stateless, an N-replica deployment behind a round-robin load balancer
(Kubernetes `Service`, an external L4/L7 LB, or HAProxy) distributes
load without any coordination between cerberus instances. ClickHouse
handles the actual heavy lifting — parallel query execution,
distributed table sharding, result merging — so cerberus horizontal
scaling is bounded only by ClickHouse capacity, not by cerberus's own
CPU.

A single cerberus process is itself concurrent: the standard `net/http`
server multiplexes goroutines per request, and the ClickHouse driver
pool serves them from a shared connection set.

### Per-handler concurrency caps (admission control)

Cerberus's `internal/api/admit` package fronts its routes with counted
semaphores. Each accepts an explicit integer cap or a boolean alias
(`true` = the default cap, `false`/`0` = unlimited), so a plain chart
bool and a precise operator cap both work. An occupant above the cap is
rejected with HTTP 503 + `Retry-After: 1` so well-behaved clients back
off and ClickHouse stays out of overload.

There are **four** budgets, and they are not four heads — they are three
request budgets plus one for long-lived streams:

| Knob                   | Default | Bounds                              | A slot is held for                                   |
| ---------------------- | ------- | ----------------------------------- | ---------------------------------------------------- |
| `CERBERUS_ADMIT_PROM`  | 64      | every Prom route                    | the request (milliseconds)                           |
| `CERBERUS_ADMIT_LOKI`  | 64      | every Loki route **except** `/tail` | the request (milliseconds)                           |
| `CERBERUS_ADMIT_TEMPO` | 32      | every Tempo route (HTTP + gRPC)     | the request (milliseconds)                           |
| `CERBERUS_ADMIT_TAIL`  | 16      | `GET /loki/api/v1/tail` only        | **the whole session — until the client disconnects** |

Tempo's cap is half of Prom / Loki because trace queries (search +
tag-value scans + per-trace span fetches) are the heaviest per-call.

The tail budget is separate because it bounds a different quantity. The
three request budgets cap *concurrency*: slots churn in milliseconds, so
a cap of 64 sustains far more than 64 queries per second. The tail
budget caps *concurrent live-tail sessions*: a `/tail` slot is taken at
the WebSocket upgrade and returned only when the client disconnects,
which is minutes or hours later — nothing reclaims it in between, and
`CERBERUS_HTTP_WRITE_TIMEOUT` defaults to unlimited precisely so a tail
can stream indefinitely. Read the tail cap as "how many Grafana Live-tail
panels may point at one replica at once", and size it against the
per-session steady load: each tail re-queries ClickHouse about once a
second, so the cap is also tailing's background query rate per replica.

Exhausting the tail budget costs ordinary Loki queries nothing: the two
semaphores are independent, and a saturated tail budget rejects only new
`/tail` upgrades.

To tell which budget rejected a request, group the rejection counter by
the `budget` label: `sum by (cerberus_ql, budget, reason)
(rate(cerberus_admit_rejected_total[5m]))` splits `budget="request"` from
`budget="tail"`. Sustained `budget="tail"` rejections mean live-tail
demand exceeds `CERBERUS_ADMIT_TAIL`; sustained `budget="request"`
rejections on `cerberus_ql="logql"` are ordinary query saturation,
unaffected by how many tails are open.

The tail budget is independent of `CERBERUS_ADMIT_LOKI` in both
directions, including when that knob is off: a replica running
`CERBERUS_ADMIT_LOKI=0` (unlimited Loki requests) still admits at most
`CERBERUS_ADMIT_TAIL` concurrent tail sessions, because "unlimited
requests" says nothing about how many unbounded-duration streams the
replica should carry. Set `CERBERUS_ADMIT_TAIL=0` to opt out of the tail
cap as well, or `CERBERUS_ADMIT_DISABLED=true` to opt out of both.

A tail refused by the tail cap upgrades to a WebSocket first and is then
closed with a `1013` (`Try Again Later`) close frame, rather than the
`503` + `Retry-After: 1` every other admitted route refuses with — see
[`operations.background.md`](operations.background.md).

`CERBERUS_ADMIT_DISABLED=true` removes admission control entirely, on
every budget at once — useful for local development where artificial caps
mask real concurrency bugs.

### Workload scheduling: server-side isolation between query and ingest

Everything above this line is **client-side** admission: cerberus bounding
its own concurrency, its own per-query memory, its own per-query wall clock.
None of it can stop a heavy read burst from starving ClickHouse's OWN
background merge/mutation threads at the CPU/IO level on a node that also
takes OTel-collector ingest writes — or the reverse, an ingest spike starving
concurrent dashboard queries — because both traffic classes are, by default,
just threads competing for the same cores and the same disk with no
scheduler between them. That is a **server-side** resource-scheduling
problem, and ClickHouse's own answer is `CREATE WORKLOAD` / `CREATE
RESOURCE` (the [workload scheduling](https://clickhouse.com/docs/operations/workload-scheduling)
feature family: weighted fair-share CPU-slot and IO-byte scheduling across
named workload trees).

The recipe below was verified directly against a real ClickHouse 26.6 — see
[`operations.background.md`](operations.background.md) for what that probe
covered.

**The recipe** (run by the ClickHouse operator, against the operator's own
cluster — see [`operations.background.md`](operations.background.md) for why
cerberus does not run this itself):

```sql
-- One resource per scheduled dimension. WORKER THREAD/MASTER THREAD cover
-- CPU slot scheduling; READ/WRITE DISK covers IO-byte scheduling for a
-- named disk (substitute the deployment's real disk name, e.g. an S3 disk).
CREATE RESOURCE cpu (MASTER THREAD, WORKER THREAD);
CREATE RESOURCE io_default (READ DISK default, WRITE DISK default);

-- A root that bounds total CPU slots, then two children under it.
CREATE WORKLOAD all SETTINGS max_concurrent_threads = 16 FOR cpu;

-- Naming this workload literally `default` is deliberate, not cosmetic:
-- ClickHouse's `merge_workload` / `mutation_workload` server settings both
-- default to the literal string "default", so every background merge and
-- mutation is automatically scheduled through a workload named `default`
-- the moment one exists — no config.xml edit, no server restart required.
CREATE WORKLOAD `default` IN `all` SETTINGS weight = 6;

-- cerberus's own read traffic. weight is RELATIVE to its siblings under the
-- same parent (fair-share, not a percentage): 6:1 here means merges/
-- mutations get roughly 6x the CPU slots and IO bytes of cerberus's own
-- queries whenever both are actually contending for capacity.
CREATE WORKLOAD cerberus_queries IN `all` SETTINGS weight = 1;
```

Then tell cerberus to tag its own query traffic with the workload it should
ride: `CERBERUS_CH_QUERY_WORKLOAD=cerberus_queries` (see
[`configuration.md`](configuration.md)). Cerberus stamps the ClickHouse
`workload` per-query setting on every dispatched query when this is set —
boot-probed against every server the version probe reads (a server too old to
know the `workload` setting, or a hardened profile that pins/forbids it,
degrades to FATAL under the default `CERBERUS_CH_OPTIMIZATIONS_MODE=enforcing`,
or a `WARN` + no-op under `permissive`; the knob's mere absence is already a
full, byte-identical-to-before no-op). Behind a load balancer, one replica that
refuses the workload — its `CREATE WORKLOAD` missing there — drops the setting
for every query while cerberus remembers that replica
([Capability canaries across servers](clickhouse-optimizations.md#capability-canaries-across-servers)).
Define the workload on every replica, or replicate the access storage that
holds it.

**The weighting footgun** (the issue's own risk note: "misconfigured shares
can starve merges" — this is the concrete shape of that). Stock ClickHouse,
with NO workload objects defined at all, already runs background merges
through their own dedicated thread pool (`background_pool_size`) entirely
separate from the query-concurrency-control thread pool queries draw from —
so out of the box, merges are not queued behind queries in any scheduler,
they just time-slice at the OS level. The moment an operator creates a
workload literally named `default`, merges are pulled OUT of that separate
pool and INTO the SAME weighted CPU/IO scheduler queries use — which is
a NET REGRESSION for merges if that `default` workload is left at an
unweighted or low-weighted default alongside a heavier query workload.
Standing up workload scheduling for the query side only earns the intended
protection when the merge-side workload is weighted (or bounded) to actually
win contention against the query side — never assume enabling the machinery
alone is protective; a naive or forgotten weight is worse than not enabling
it at all.

The split is measured, not assumed — on local disk and on an S3-backed disk,
which behave differently enough that the local-disk percentages are not a
conservative estimate for an S3 deployment. Cerberus never issues `WORKLOAD` /
`RESOURCE` DDL itself; `CERBERUS_CH_QUERY_WORKLOAD` only stamps the per-query
`workload` setting, needing no ClickHouse RBAC privilege on the connection
cerberus uses. See [`operations.background.md`](operations.background.md) for
both measurement runs and the ownership reasoning.

### Kubernetes HorizontalPodAutoscaler

The chart's `autoscaling` block ships a working HPA: the e2e values
(`test/e2e/k3s/cerberus-values.yaml`) enable it at 2–4 replicas on 70 %
CPU utilisation with a fast scale-up / slow scale-down `behavior`
policy. Because cerberus is stateless, CPU is a faithful proxy for
query load; `autoscaling.extraMetrics` can add a custom in-flight-request
signal where a metrics adapter is available.

### Helm: production HA against Replicated ClickHouse

The chart at `deploy/helm/cerberus` (published to
`oci://ghcr.io/tsouza/cerberus/charts/cerberus`) ships first-class typed
values for a multi-replica deployment. A representative production HA
`values.yaml`:

```yaml
replicaCount: 3
clickhouse:
  addr: ["clickhouse.clickhouse.svc.cluster.local:9000"]
  database: otel
  existingSecret: cerberus-ch-credentials   # password via Secret, never inline
requirementsCheck: true                     # boot-time ClickHouse preflight
schema:
  ttl: "2w"
  replicated:
    enabled: true                           # Replicated DB + ReplicatedMergeTree
    zookeeperPath: "/clickhouse/databases/otel"
prom:
  resourceLabels:                           # bounded allowlist — see below
    - service.name
    - k8s.namespace.name
    - k8s.pod.name
affinityPresets:
  colocateWithClickHouse:
    enabled: true
    mode: preferred
    topologyKey: kubernetes.io/hostname
```

Each typed block lowers to the canonical env:

- `schema.replicated.enabled` → `CERBERUS_SCHEMA_DATABASE_REPLICATED=true`
  and `schema.replicated.zookeeperPath` →
  `CERBERUS_SCHEMA_DATABASE_REPLICATED_PATH`, driving the bare
  `ReplicatedMergeTree` emission documented under
  [Auto-create schema](#auto-create-schema-single-node-vs-clustered). The
  path is the one shared Keeper root every replica registers under and
  must **not** contain `{shard}` / `{replica}`: the `Replicated` engine
  takes those as its own separate arguments and expands macros inside the
  path too, so a path carrying them gives every replica an unrelated root
  and nothing replicates. The chart render refuses such a path.
- `requirementsCheck` → `CERBERUS_REQUIREMENTS_CHECK=true` (see
  [Startup requirements preflight](#startup-requirements-preflight)).
- `prom.resourceLabels` → comma-joined `CERBERUS_PROM_RESOURCE_LABELS`. This
  is a **bounded allowlist**: leave it empty and cerberus promotes *every*
  OTel resource attribute to a Prometheus label — unbounded cardinality (see
  [Prometheus resource-attribute labels](#prometheus-resource-attribute-labels)).
  List only the attributes you actually query or group on.

Any `CERBERUS_SCHEMA_*` knob without a typed key still passes through as
`schema.<KEY>` (e.g. `schema: { CLUSTER: main }` → `CERBERUS_SCHEMA_CLUSTER`);
the typed keys win on conflict.

**Co-location is probabilistic, not node-local routing.**
`affinityPresets.colocateWithClickHouse` only influences *where cerberus pods
schedule* — it appends a podAffinity term (soft `preferred` by default, hard
`required` opt-in) onto whatever `affinity` the operator already set. Query
traffic still targets `clickhouse.addr`, which is the ClickHouse **Service**;
that Service round-robins across all `N` replicas, so a co-located cerberus pod
reaches the node-local replica only ~`1/N` of the time. The preset is worth
enabling to cut cross-AZ hops (set `topologyKey:
topology.kubernetes.io/zone`, or pair it with `Service.spec.trafficDistribution:
PreferClose` / `internalTrafficPolicy: Local` on the ClickHouse Service), but it
does **not** guarantee a node-local query path. Node-local replica preference
is a property of how the ClickHouse Service routes (a headless Service or
per-pod endpoints with client-side locality), which the scheduling preset does
not control; cerberus dials whatever `clickhouse.addr` resolves to.

### Helm: bundled ClickHouse on object storage (bwc data tier)

`clickhouse.bundled.enabled` renders a self-contained ClickHouse StatefulSet
(plus its Services, plus a Keeper ensemble once `replicas > 1`) backed by
local disk, an object store (S3 / GCS / Azure), or both tiered together — the
DEFAULT mode is hot/cold (a local hot disk tiering onto object storage), not
object-storage-only. This is the **data tier** and is orthogonal to `mode`
(monolith / split) — the gateway topology is unchanged. See
[`helm-clickhouse.md`](helm-clickhouse.md) for the full story: the four-cell
storage-mode matrix (object-store / hot-only / hot/cold), the per-backend
support/validation matrix, the `sessionAffinity` multi-replica consistency
mechanism, the initial-install-only mode-toggle caveat, and — **if you are
upgrading an existing bundled deployment** — the
[hot/cold-default upgrade hazard](helm-clickhouse.md#upgrading-into-the-hotcold-default)
that requires pinning `hotVolume.enabled: false` to preserve pre-existing
single-volume behavior.

## Lifecycle

### Startup

`main` parses the environment, opens the ClickHouse connection, builds
the OTel providers (no-op when `CERBERUS_OTLP_ENDPOINT` is empty), and
mounts the three API heads on a single mux wrapped with `otelhttp` so
every request becomes a server span. Optionally, when
`CERBERUS_AUTO_CREATE_SCHEMA=true`, the OTel-CH DDL is applied before
serving begins so the readiness probe doesn't gate on missing tables.

An **unreachable ClickHouse at boot is not fatal**: construction of the
connection pool is lazy (no dial), the startup connectivity ping is a
best-effort WARN, and a failed first DDL apply falls back to a
background retry loop. The replica comes up "started but unready" —
`/healthz` 200, `/readyz` 503 — and flips ready as soon as ClickHouse
answers, which is exactly the contract Kubernetes readiness gating
expects (a scale-up replica booting into a saturated CH must not
crash-loop; see [`health.md`](health.md)). Fail-fast is reserved for
misconfiguration that can never succeed — a bad env value or invalid
connection options abort startup with a clear error.

### Auto-create schema: single-node vs clustered

When `CERBERUS_AUTO_CREATE_SCHEMA=true`, the `CERBERUS_SCHEMA_*` knobs shape
the DDL cerberus emits (all are no-ops when auto-create is off). The DDL is
built through the typed `internal/chsql` builder — cerberus never
hand-concatenates SQL — and the table column bodies still come verbatim from
the upstream OTel ClickHouse exporter templates; only the database engine,
`ON CLUSTER`, table engine and TTL clauses are cerberus-parameterised.

- **Single-node (default).** No cluster, no TTL, an Atomic database, plain
  `MergeTree` tables. Nothing to set.
- **Replicated database (recommended for a cluster).** Set
  `CERBERUS_SCHEMA_DATABASE_REPLICATED=true`,
  `CERBERUS_SCHEMA_DATABASE_REPLICATED_PATH=/clickhouse/databases/otel` and
  `CERBERUS_SCHEMA_CLUSTER=<cluster>` — the `remote_servers` cluster spanning
  every replica. The database is created with
  `CREATE DATABASE ... ON CLUSTER <cluster> ENGINE = Replicated(<path>, {shard}, {replica})`:
  a Replicated database **auto-replicates all table DDL**, but only to the
  hosts that have **attached** it, and the `CREATE DATABASE` is the one
  statement that reaches a host only by running on it — `ON CLUSTER` runs it
  on every replica (each expanding its own macros) before the first table is
  created. It is also the only statement that carries the clause: the table
  DDL replicates through the database, and ClickHouse rejects a table-level
  `ON CLUSTER` inside a Replicated database (code 80), so cerberus never
  emits one there. A Replicated database does **not**, however, auto-convert
  `MergeTree` tables to `ReplicatedMergeTree`: replicated *DDL* gives each
  replica an independent table, but only a `ReplicatedMergeTree` engine
  replicates the *DATA*. So cerberus emits **bare `ReplicatedMergeTree`**
  tables (no engine arguments) by default whenever the database is Replicated,
  and you leave `CERBERUS_SCHEMA_TABLE_ENGINE` unset. The args are omitted on
  purpose: inside a Replicated database the engine's Keeper path and replica
  are supplied automatically (from the database's own `Replicated(...)`
  coordinates plus the server's `default_replica_path` /
  `default_replica_name`), and ClickHouse 24.8+ **rejects** an explicit
  `ReplicatedMergeTree('/path', '{replica}')` there with `code 36`
  (`database_replicated_allow_replicated_engine_arguments` defaults to `0`).
  Verify the data is genuinely replicated after deploy with
  `SELECT count() FROM system.replicas WHERE database = '<db>'` — it must be
  `> 0` on **every** replica, and each row's `total_replicas` must equal the
  replica count: a Keeper path that differs per node (one carrying the
  `{shard}`/`{replica}` macros, which the engine expands) registers every
  replica as its own single-replica database, with `count() > 0` on each,
  and a replica the `CREATE DATABASE` never ran on (no
  `CERBERUS_SCHEMA_CLUSTER`) has no database and no tables at all. For the
  bundled chart's `clickhouse.bundled.replicas > 1` path — which defaults
  all three knobs — this is what the `bwc-replicated` e2e lane
  (`.github/workflows/e2e.yml`,
  `.github/scripts/e2e-bwc-replicated-verify.mjs`) asserts on every replica
  pod, together with a row written through one replica and read back from
  the other — see [helm-clickhouse.md](helm-clickhouse.md#support--validation-matrix).
- **Classic `ON CLUSTER` cluster.** Set `CERBERUS_SCHEMA_CLUSTER=<name>`
  with `CERBERUS_SCHEMA_DATABASE_REPLICATED` left unset and, if the engine
  isn't replicated by the cluster default, an explicit
  `CERBERUS_SCHEMA_TABLE_ENGINE=ReplicatedMergeTree('/clickhouse/tables/{uuid}/{shard}', '{replica}')`.
  Every `CREATE` and `ALTER` then carries the `ON CLUSTER` clause — this is
  the model where the database is Atomic on every node and distributed DDL
  is what keeps the nodes in step. A replicating `CERBERUS_SCHEMA_TABLE_ENGINE` also tells the
  router-calibration corpus table that this deployment replicates, so it is
  created with a bare `ReplicatedMergeTree` of its own — cerberus never reuses
  your engine expression for it, since that expression's Keeper path and engine
  family belong to the signal tables. Same `system.replicas` check as above.
- **Externally-managed database.** When the database is provisioned by your
  cluster tooling (common for a Replicated database, whose Keeper path and
  macros are an infra concern), set `CERBERUS_AUTO_CREATE_DATABASE=false`:
  cerberus then creates only the **tables** inside it and never issues
  `CREATE DATABASE`. Leave it unset and it follows `CERBERUS_AUTO_CREATE_SCHEMA`
  — the hook creates the database too.

> The database create runs over a one-time connection bound to ClickHouse's
> always-present `default` database, and the fully-qualified `<db>.<table>`
> table creates run from there too — see
> [`operations.background.md`](operations.background.md) for why.

**Retention is per signal.** `CERBERUS_SCHEMA_TTL` sets a global default;
`CERBERUS_SCHEMA_TTL_{METRICS,LOGS,TRACES}` override one signal each (a zero
override inherits the global). Retention keys on the signal — the five
metrics tables share one TTL, the spans + `trace_id_ts` lookup share another
— because that is how observability retention is actually managed (logs
short, metrics long). A deployment that needs genuinely per-table retention
runs the DDL itself rather than via the auto-create hook.

Retention is written in the duration grammar every cerberus duration knob
shares — `90d`, `2w`, `1y`, or the equivalent `2160h` form. `d`/`w`/`y` are
fixed (24h / 7d / 365d), so a whole number of weeks renders as
`toIntervalWeek(N)` and everything else as the coarsest exact ClickHouse
interval (`toIntervalDay`/`Hour`/…). Calendar months and calendar-aware
years are intentionally not supported: they are variable-length and a `1y`
TTL is exactly 365 days, not a leap-aware calendar year.

Auto-create also reuses the **same** table names the query heads read
(`CERBERUS_SCHEMA_*_TABLE`), so a renamed table is created and queried
consistently rather than silently diverging onto the upstream defaults.

### ClickHouse cluster DATA-shard topology (`Distributed`-engine tables)

> **EXPERIMENTAL — off by default, not production-supported.** Everything in
> this section and the two that follow describes an experimental path (epic
> [#3074](https://github.com/tsouza/cerberus/issues/3074)). It is gated
> twice, and both gates default off: cerberus refuses to boot with
> `CERBERUS_CH_DATA_SHARDS > 1` unless `CERBERUS_EXPERIMENTAL_DISTRIBUTED_MODE=true`,
> and the bundled chart refuses to render `clickhouse.bundled.dataShards.count > 1`
> unless `clickhouse.bundled.experimentalDistributedMode: true` (which then
> sets the env var for you). When enabled, cerberus logs an `EXPERIMENTAL`
> warning at boot, every time. The data-shard fan-out admission ceiling
> (`DataShardFanoutCap`) is a per-cerberus-*process* semaphore, so the ceiling
> the ClickHouse cluster sees is `replicas x per-process cap`; the bundled
> chart's `clickhouse.bundled.dataShards.fanoutCap` is the cluster-wide budget
> it apportions across the cerberus replica count into each process's
> `CERBERUS_SOLVER_DATA_SHARD_FANOUT_CAP` (see the chart's
> [DATA-shard topology section](helm-clickhouse.md#clickhouse-cluster-data-shard-topology-datashardscount)
> and [`solver.md`](solver.md)). The `datashard` e2e lane below is
> informational: its results are reported as advisory in the nightly health
> roll-up and never gate a PR or release. Plain **replication**
> (`clickhouse.bundled.replicas > 1`, the section above) is a supported path
> and needs none of this.

Everything above is about **replication** — N identical copies of the same
dataset. `CERBERUS_CH_DATA_SHARDS` (`internal/chopt.ClusterTopology.
DataShardCount`, epic [#3074](https://github.com/tsouza/cerberus/issues/3074))
is a genuinely different axis: **partitioning** the dataset across N
independent ClickHouse DATA shards, each too large for one shard's own
storage/compute. `1` (the default) means a single logical dataset —
unreplicated, or replicated N ways onto identical copies — exactly matching
every deployment that predates this field.

`internal/schema/ddl`'s `Config.DataShardCount > 1` additively renders, per
base table (the five metrics tables, Logs, and the Traces spans table + its
`trace_id_ts` lookup — the tables `internal/schema`'s `Metrics`/`Logs`/
`Traces` structs name for the read path), a `<table>_local` table plus a
`Distributed`-engine wrapper table under the table's ORIGINAL configured
name — the name the read path already scans, via the new
`chsql.EngineDistributed(cluster, database, table, shardingKey)` constructor.
**Zero `internal/chplan`/`internal/optimizer`/`internal/chsql` emitter
changes are needed for the read path**: `chplan.Scan`'s table identity is an
opaque string resolved in one function
(`internal/chsql/emit_node.go`'s `scanTableFrag`), so swapping the engine
backing a table name from `MergeTree`/`ReplicatedMergeTree` to `Distributed`
is a DDL-time decision only.

**Write-path routing is the operator's own OTel Collector responsibility —
cerberus does not implement or control it.** Recommend
**direct-to-local-table writes** (the OTel Collector's own ClickHouse
exporter instances, one per data shard, each pointed at that shard's
`<table>_local` name) over inserting through the `Distributed` wrapper: a
`Distributed` `INSERT` buffers asynchronously by default
(`insert_distributed_sync=0`), so a write acknowledged to the collector is
not yet durable on the owning shard, and a crash between acknowledgement and
the background flush loses it. Direct-to-local writes need the collector's
own deployment to shard consistently (the same series always routing to the
same shard, matching whatever hash the Distributed wrapper's
`shardingKey` expression would apply) — cerberus surfaces the
`Distributed`-table DDL primitive and the shard count
(`CERBERUS_CH_DATA_SHARDS`), but building or prescribing the collector-side
routing config is out of scope for this repository.

**`1 -> N` is manual-migration-only.** Bumping `dataShards.count` on an
already-populated deployment is not a supported in-place `helm upgrade` —
renaming shard 0's StatefulSet orphans its existing PVCs, and there is no
automatic repartitioning path. See the bundled chart's own
[`1 -> N` migration runbook](helm-clickhouse.md#1---n-is-a-manual-migration-only-operation)
for the full hazard and the manual, out-of-band procedure a real shard split
requires.

**The perf harness cannot see ClickHouse-side `Distributed` execution.**
[`performance.md`'s assurance framework](performance.md#how-fast-is-kept-fast--the-assurance-framework)
profiles every corpus fixture via chDB `EXPLAIN` (layers 1-4) or a single
testcontainers-go ClickHouse instance (layer 5, `test/perf/smoke`) — neither
substrate has a cluster or a `Distributed` table, so none of those five
layers observes real per-DATA-shard execution. (This is unrelated to that
doc's own sharded-pushdown solver "shard" — the query-time-range slicing
`internal/solver` performs against a single ClickHouse target regardless of
`DataShardCount`.) The only real per-shard signal this repository collects
comes from `system.query_log` in the `datashard` e2e leg below, never from
`EXPLAIN` — a permanent, structural gap in the perf harness, not a
to-be-scheduled follow-up.

**Replica selection across a `Distributed` fan-out is pinned, not left to
chance.** `clickhouse.bundled.service.sessionAffinity` (see
[Multi-replica consistency](helm-clickhouse.md#multi-replica-consistency))
closes cross-replica divergence only for the shard a cerberus connection
actually lands on; for every OTHER shard a `Distributed` fan-out touches,
ClickHouse's own `load_balancing` setting picks the replica. cerberus pins
`load_balancing=first_or_random` + `load_balancing_first_offset=0`, together
with `use_hedged_requests=0`, unconditionally, so every statement against a
remote shard converges on that shard's offset-0 replica while it stays
healthy, however slowly it answers — see those settings' rows in
the [per-query setting table](#per-query-setting--distributed-behavior) below
and the decision record in the bundled chart's own
[sessionAffinity section](helm-clickhouse.md#hotcold-default-compatibility-the-object-disk-path-is-shard-agnostic-sessionaffinitys-new-gap).

**Validation status.** The bundled chart's own
[DATA-shard topology section](helm-clickhouse.md#clickhouse-cluster-data-shard-topology-datashardscount)
records what the manual k3d run in cerberus issue #3077 proved at the
infrastructure layer; the automated `datashard` e2e lane (its own section
below) is the standing proof under real concurrent multi-shard load, and its
current result is stated there. The epic's settings-verification (#3078) and
e2e-hardening (#3079) sub-issues both merged — their analysis is the two
sections below.

### ClickHouse Distributed-query settings, error taxonomy, and known risks

This is the static/docs verification the epic's settings-verification sub-issue
scopes: for every `internal/chopt`-stamped ClickHouse setting, whether it
forwards to a `Distributed` table's data shards as-is, is remapped, or does
not apply — confirmed against ClickHouse's own source and docs for **26.8**,
the line `deploy/helm/cerberus/values.yaml`'s bundled
`clickhouse.bundled.image` pins (`clickhouse/clickhouse-server:26.8.36.3`,
which tracks `versions.yaml`'s `quickstart_clickhouse` deployment-surface
pin), and for 26.6 and 25.8.
Confirming the formulas below hold under real concurrent load against a real
multi-shard cluster is explicitly out of scope here — that is issue #3079's
job (chDB is single-node and cannot exercise `Distributed` fan-out at all).

Two source-level facts anchor every row below, verified directly against
`ClickHouse/ClickHouse` rather than assumed:

- **Per-query settings forward to every shard by default.**
  `Connection::sendQuery` (`src/Client/Connection.cpp`) serialises the
  session's live `Settings` object onto the wire immediately before the query
  text itself ("`/// Per query settings.`"), and this is the SAME `Connection`
  class a `Distributed` table's `ClusterProxy` dispatch opens to each shard —
  so any setting a query carries rides along to every shard's connection
  unless something explicitly strips or overrides it first.
- **A small, named set of settings IS stripped or remapped before that
  forward, and exactly TWO of cerberus's stamped settings are touched by it:
  one is only read, the other is conditionally overridden and provably never
  overridden in practice (cerberus issue #3086).** All of the stripping and
  remapping lives in `src/Interpreters/ClusterProxy/executeQuery.cpp`'s
  `updateSettingsAndClientInfoForCluster`, and the set of cerberus-stamped
  settings it touches is the same at `v25.8.1.5101-lts`,
  `v26.6.4.55-stable` and `v26.8.34.13-lts` (the newest published source tag
  of the bundled line; the function is unchanged on the `26.8` branch the
  bundled 26.8.36.3 build is cut from). It zeroes `offset` and `limit`
  (query-shaping settings that make sense only once, on the initiator's own
  merge) — on 26.8 through `stripInitiatorOnlySettings`, which also clears
  `select`, `order`, `sort`, `filter`, `page`, `additional_result_filter`,
  the result-format and `compression` settings, the HTTP path settings and
  `database`, none of which cerberus stamps — zeroes
  `max_concurrent_queries_for_user` /
  `max_memory_usage_for_user` (a different-user note: "Does not matter on
  remote servers, because queries are sent under different user"), derives
  `queue_max_wait_ms` from `max_execution_time`, appends to
  `additional_table_filters`, force-overrides `load_balancing` to
  `ROUND_ROBIN` ONLY when `context->canUseParallelReplicasCustomKeyForCluster
  (cluster)` is true AND the query left `load_balancing` **unchanged**
  (`!settings[Setting::load_balancing].changed`), and — only when the QUERY
  itself left it unset — substitutes `skip_unavailable_shards` (and, on 26.8,
  `skip_unavailable_shards_mode`) from the `Distributed` table's own DDL-level
  `distributed_settings` default. The two cerberus-stamped settings it touches: `max_execution_time`
  (`CERBERUS_QUERY_TIMEOUT`, stamped on every data-plane query) is only READ,
  to derive `queue_max_wait_ms` — it still forwards to every shard unchanged,
  and the derived setting is an addition, not a strip; and `load_balancing`,
  whose cerberus pin (issue #3086, see the table below) always marks the
  setting `.changed`, so the `!...changed` override guard never passes against
  a cerberus-issued query — reachable in principle, provably not in practice.
  Every other cerberus-stamped setting is absent from this function entirely.

#### Per-query setting → `Distributed` behavior

Column 3 is a fact about `Distributed`-forwarding mechanics, independent of
whether cerberus's own `internal/chopt` registry ever actually stamps the
setting on the pinned image (the rows marked *unconditional* are stamped by
the engine on every matching plan shape with no registry feature behind
them). Column 4 is that second, separate fact,
cross-checked against each feature's `MinVersion` in
`internal/chopt/registry.go` against the pinned 26.8 image. Every feature
row below but `distinct_spill` clears its own floor there, and every feature
but `distinct_spill` and `classic_bucket_layout_two_level` describes a live
protection on the bundled image: `distinct_spill` floors at 26.9 and
activates only against a 26.9 or newer server it is explicitly listed for,
and `classic_bucket_layout_two_level`, which has no floor, is auto-selected
only on 26.3 to 26.7 and runs on 26.8 only when explicitly listed.
Column 4 states every floor, because an operator who points cerberus at
their own ClickHouse instead of the bundled one needs to know which rows
their server reaches; the highest floor the bundled image clears (26.4,
`join_spill`) is what it has to keep clearing for those rows to stay yes.

| Setting(s)                                                                                                                        | `internal/chopt` feature                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       | Behavior under `Distributed`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               | Reachable on pinned 26.8?                                                                                                                                                                                                                                                                                                     | Source/doc citation                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| --------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `optimize_aggregation_in_order`                                                                                                   | `aggregation_in_order`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         | Forwards as-is; each shard applies it to its own local `GROUP BY`, which is exactly the granularity the setting already targets                                                                                                                                                                                                                                                                                                                                                                                                                                                            | Yes — floor 24.8                                                                                                                                                                                                                                                                                                              | [docs: optimize-aggregation-in-order](https://clickhouse.com/docs/reference/settings/session-settings/optimize-aggregation-in-order) — "Enables GROUP BY optimization … for aggregating data in corresponding order in MergeTree tables"; absent from `updateSettingsAndClientInfoForCluster` (verified against `executeQuery.cpp` at tag `v25.8.1.5101-lts`)                                                                                                                                    |
| `use_query_condition_cache` (+ co-stamped `enable_analyzer=1`)                                                                    | `condition_cache`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              | Forwards as-is; the condition cache is a per-part server-side cache, so each shard populates and reads its OWN cache for its OWN local parts — no cross-shard sharing is expected or needed                                                                                                                                                                                                                                                                                                                                                                                                | Yes — floor 25.3                                                                                                                                                                                                                                                                                                              | [docs: use_query_condition_cache](https://clickhouse.com/docs/reference/settings/session-settings/use-query#use_query_condition_cache) — "The cache stores ranges of granules in data parts …"; `allow_experimental_analyzer` (alias `enable_analyzer`) confirmed via `src/Core/Settings.cpp` (`DECLARE_WITH_ALIAS(Bool, allow_experimental_analyzer, true, …, enable_analyzer)`, marked `IMPORTANT`)                                                                                            |
| `max_bytes_before_external_join`                                                                                                  | `join_spill`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   | Forwards as-is BY NAME, but — like `max_memory_usage` below — the threshold is evaluated independently by each shard's own local join build, so a K-way fan-out gets K independent spill decisions at the SAME threshold, not one shared one                                                                                                                                                                                                                                                                                                                                               | Yes — floor 26.4 (`FeatureJoinSpill`), the highest in this table; on a pre-26.4 server the setting is absent from `src/Core/Settings.cpp` entirely, not merely un-stamped                                                                                                                                                     | [docs: max_bytes_before_external_join](https://clickhouse.com/docs/reference/settings/session-settings/max-bytes#max_bytes_before_external_join)                                                                                                                                                                                                                                                                                                                                                 |
| `max_bytes_before_external_distinct`                                                                                              | `distinct_spill`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               | Forwards as-is BY NAME; like the join threshold, each shard compares it with its own query's tracked memory, so a K-way fan-out gets K independent spill decisions at the same threshold                                                                                                                                                                                                                                                                                                                                                                                                   | No — floor 26.9 (`FeatureDistinctSpill`, opt-in), above the bundled 26.8; on a pre-26.9 server the setting does not exist and stamping it fails the query with code 115                                                                                                                                                       | [ClickHouse#116569](https://github.com/ClickHouse/ClickHouse/pull/116569); absent from `src/Interpreters/ClusterProxy/executeQuery.cpp` at tag `v26.9.25.15-stable`                                                                                                                                                                                                                                                                                                                              |
| `max_bytes_before_external_group_by` + `max_bytes_before_external_sort`                                                           | unconditional — `applySpillSettings` (`internal/engine/spill.go`), stamped on every data-plane statement, sized at half the statement's own memory cap                                                                                                                                                                                                                                                                                                                                                                                                                                                                         | Forwards as-is BY NAME; like `max_bytes_before_external_join` above, each shard evaluates the threshold against its OWN local aggregation / sort state, so a K-way fan-out gets K independent spill decisions at the SAME threshold                                                                                                                                                                                                                                                                                                                                                        | Yes — no chopt floor; both settings predate cerberus's 24.8 floor                                                                                                                                                                                                                                                             | [docs: max_bytes_before_external_group_by](https://clickhouse.com/docs/reference/settings/session-settings/max-bytes#max_bytes_before_external_group_by)                                                                                                                                                                                                                                                                                                                                         |
| `max_threads` (`4`)                                                                                                               | unconditional on a TraceQL `compare()` plan — `applyCompareMemoryBound` (`internal/engine/query_settings_rules.go`)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            | Forwards as-is; each shard caps its OWN local read parallelism (and so its own concurrent read buffers, which is what the bound exists for), independently of the initiator's merge                                                                                                                                                                                                                                                                                                                                                                                                        | Yes — no chopt floor                                                                                                                                                                                                                                                                                                          | `compareMaxThreads` in `internal/engine/query_settings_rules.go` records the measurement; ClickHouse `src/Core/Settings.cpp`                                                                                                                                                                                                                                                                                                                                                                     |
| `max_block_size` (`1`)                                                                                                            | unconditional on a sorted-slab `RangeWindow` — `applySortedSlabOverTimeMemoryBound`; the shape itself is opt-in (`sorted_slab_over_time`, `AutoSelect: false`)                                                                                                                                                                                                                                                                                                                                                                                                                                                                 | Forwards as-is; each shard batches its OWN local pipeline one row per block, which is where the per-anchor intermediates the bound frees are built                                                                                                                                                                                                                                                                                                                                                                                                                                         | Yes — no chopt floor for the setting; the shape needs an explicit `CERBERUS_CH_OPTIMIZATIONS` listing                                                                                                                                                                                                                         | `sortedSlabOverTimeMaxBlockSize` in `internal/engine/query_settings_rules.go` records the measurement; ClickHouse `src/Core/Settings.cpp`                                                                                                                                                                                                                                                                                                                                                        |
| `enable_analyzer` (`0`)                                                                                                           | on a native (exponential) histogram plan while every reachable node runs ClickHouse below 26.9 and one runs a build on which the analyzer is not faster on these plans, whatever `chOptimizations` selects (the analyzer is faster on every 26.8 build and, below 26.8, from 26.3.17.56, 26.4.5.143, 26.5.7.64, 26.6.8.7 and 26.7.38.18 on within their lines, so a fleet entirely on such builds stops the stamp; from 26.9 it is mandatory, so one such node stops it) — `applyNativeHistogramAnalyzerFix`; takes precedence over the `condition_cache` / `lazy_materialization` co-stamps, which are skipped on such a plan | Forwards as-is; the initiator and every shard plan their part of the statement with the older analyzer, which is where the merge/window-fold expressions the fix targets are compiled                                                                                                                                                                                                                                                                                                                                                                                                      | No — withheld once every reachable node runs a build on which the analyzer is faster on these plans (`chopt.NativeHistogramAnalyzerFaster`), the bundled 26.8 image among them; stamped on a fleet with a node on another build and none on 26.9 or newer, where both spellings of the setting alias the same flag            | `applyNativeHistogramAnalyzerFix` in `internal/engine/query_settings_rules.go` records the measurements; ClickHouse `src/Core/Settings.cpp`                                                                                                                                                                                                                                                                                                                                                      |
| `group_by_two_level_threshold_bytes`                                                                                              | `exp_histogram_two_level`, `classic_bucket_layout_two_level`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   | Forwards as-is; each shard evaluates the threshold against its OWN local aggregation state and converts its own hash table independently, which is exactly the granularity the setting targets — the per-series `groupArray` state this bounds is built per shard, and the initiator only merges the resulting partial states                                                                                                                                                                                                                                                              | Yes for `exp_histogram_two_level`, explicit-only for `classic_bucket_layout_two_level` — neither has a floor (both are `AlwaysAvailable`; the setting long predates the 24.8 baseline), but `FeatureClassicBucketLayoutTwoLevel` auto-selects only on 26.3 to 26.7                                                            | [docs: group_by_two_level_threshold_bytes](https://clickhouse.com/docs/reference/settings/session-settings/group-by#group_by_two_level_threshold_bytes) — "From what size of the aggregation state in bytes, a two-level aggregation begins to be used. 0 - the threshold is not set"                                                                                                                                                                                                            |
| `enable_adaptive_aggregator` (`0`)                                                                                                | `histogram_adaptive_aggregator_off`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            | Forwards as-is; each shard aggregates its own windows per thread, and the initiator merges the resulting partial states the same way either path produces them                                                                                                                                                                                                                                                                                                                                                                                                                             | Yes — server >= 26.8, the first release carrying the setting (`FeatureHistogramAdaptiveAggregatorOff`'s `MinVersion`)                                                                                                                                                                                                         | [ClickHouse#111459](https://github.com/ClickHouse/ClickHouse/pull/111459) — adaptive `GROUP BY` aggregation, on by default from 26.8                                                                                                                                                                                                                                                                                                                                                             |
| `adaptive_aggregator_freeze_threshold_bytes` (`0`), LogQL                                                                         | `histogram_adaptive_aggregator_off`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            | Forwards as-is; each shard drops the limit in its own reads, and the initiator merges the resulting partial states the same way either path produces them                                                                                                                                                                                                                                                                                                                                                                                                                                  | Yes — server >= 26.8, the first release carrying the setting (`FeatureHistogramAdaptiveAggregatorOff`'s `MinVersion`)                                                                                                                                                                                                         | [ClickHouse#111459](https://github.com/ClickHouse/ClickHouse/pull/111459) — adaptive `GROUP BY` aggregation, on by default from 26.8                                                                                                                                                                                                                                                                                                                                                             |
| `optimize_and_compare_chain` (`0`) + `optimize_extract_common_expressions` (`0`)                                                  | `vector_join_analyzer_rewrites_off`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            | Forwards as-is; each shard's analyzer skips the same rewrites over the operand subqueries it runs                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          | Yes — server >= 25.2, the first release carrying both settings (`FeatureVectorJoinAnalyzerRewritesOff`'s `MinVersion`)                                                                                                                                                                                                        | `FeatureVectorJoinAnalyzerRewritesOff`'s own doc in `internal/chopt/registry.go` records the measurement; ClickHouse `src/Analyzer/Passes/LogicalExpressionOptimizerPass.cpp`                                                                                                                                                                                                                                                                                                                    |
| `min_table_rows_to_use_projection_index`                                                                                          | `trace_id_bitmap_filter`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       | Forwards as-is; each shard evaluates its OWN local table's row count against the threshold, which is correct — a shard's local `_local` table is what actually carries the projection                                                                                                                                                                                                                                                                                                                                                                                                      | Yes — floor 25.11 (`FeatureTraceIDBitmapFilter`); on a pre-25.11 server the setting is absent from `src/Core/Settings.cpp` entirely, not merely un-stamped                                                                                                                                                                    | [docs: min_table_rows_to_use_projection_index](https://clickhouse.com/docs/reference/settings/session-settings/min#min_table_rows_to_use_projection_index)                                                                                                                                                                                                                                                                                                                                       |
| `query_plan_optimize_lazy_materialization` + `query_plan_max_limit_for_lazy_materialization` (+ co-stamped `enable_analyzer=1`)   | `lazy_materialization`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         | Forwards as-is; lazy materialisation is a per-shard read-order optimization over that shard's own local `ORDER BY … LIMIT N`, composing normally with the initiator's own merge-and-re-limit of the per-shard results                                                                                                                                                                                                                                                                                                                                                                      | Yes — floor 25.11 (`FeatureLazyMaterialization`); the ClickHouse setting itself already exists at 25.8 (default `true`/`10`), but cerberus's OWN registry gate withholds the stamp until 25.11                                                                                                                                | [docs: query_plan_optimize_lazy_materialization](https://clickhouse.com/docs/reference/settings/session-settings/query-plan#query_plan_optimize_lazy_materialization)                                                                                                                                                                                                                                                                                                                            |
| `use_query_cache` + `query_cache_ttl` + `query_cache_nondeterministic_function_handling`                                          | `result_cache`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 | Forwards as-is; ClickHouse's query result cache keys and stores the INITIATOR's final merged result (not a per-shard partial), so caching composes with `Distributed` exactly as it does with a plain table                                                                                                                                                                                                                                                                                                                                                                                | Yes — floor 24.8                                                                                                                                                                                                                                                                                                              | [docs: use_query_cache](https://clickhouse.com/docs/reference/settings/session-settings/use-query#use_query_cache), [query_cache_ttl](https://clickhouse.com/docs/reference/settings/session-settings/query-cache#query_cache_ttl)                                                                                                                                                                                                                                                               |
| `allow_experimental_time_series_aggregate_functions`                                                                              | the `ts_grid_*` family (native `timeSeries*ToGrid` aggregates)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 | Forwards as-is; each shard evaluates the aggregate over its own local rows and returns a normal partial aggregate STATE, which the initiator merges exactly as it merges any other `AggregateFunction` state across shards — no `Distributed`-specific interaction                                                                                                                                                                                                                                                                                                                         | Yes — floor 25.9 (`FeatureTSGridRange`, the family's own gate)                                                                                                                                                                                                                                                                | [docs: allow_experimental_time_series_aggregate_functions](https://clickhouse.com/docs/reference/settings/session-settings/allow-experimental#allow_experimental_time_series_aggregate_functions)                                                                                                                                                                                                                                                                                                |
| `skip_unavailable_shards`                                                                                                         | pinned in `internal/chclient` (cerberus issue #3078)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           | Forwards as-is; because cerberus stamps it on EVERY query, ClickHouse's `!settings[skip_unavailable_shards].changed` guard never fires, so cerberus's own `0` always wins over any DDL-level `distributed_settings` default the `Distributed` table itself might carry                                                                                                                                                                                                                                                                                                                     | Yes — unconditional, no chopt floor                                                                                                                                                                                                                                                                                           | [docs: skip_unavailable_shards](https://clickhouse.com/docs/reference/settings/session-settings/skip-unavailable-shards#skip_unavailable_shards); the changed-flag gate is `src/Interpreters/ClusterProxy/executeQuery.cpp`'s `updateSettingsAndClientInfoForCluster`, confirmed at line 170 of the pinned `v25.8.1.5101-lts` tag                                                                                                                                                                |
| `fallback_to_stale_replicas_for_distributed_queries`                                                                              | pinned in `internal/chclient` (cerberus issue #3078)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           | Forwards as-is; consumed directly by `ConnectionPoolWithFailover`/`PoolWithFailoverBase` at replica-selection time, one shard at a time                                                                                                                                                                                                                                                                                                                                                                                                                                                    | Yes — unconditional, no chopt floor                                                                                                                                                                                                                                                                                           | [docs: fallback_to_stale_replicas_for_distributed_queries](https://clickhouse.com/docs/reference/settings/session-settings/other#fallback_to_stale_replicas_for_distributed_queries) — "Forces a query to an out-of-date replica if updated data is not available … By default, 1 (enabled)"; consumption site is `src/Common/PoolWithFailoverBase.h`                                                                                                                                            |
| `load_balancing` (`first_or_random`) + `load_balancing_first_offset` (`0`)                                                        | pinned in `internal/chclient` (cerberus issue #3086)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           | Forwards as-is, PER SHARD's own remote-connection pool; `GetPriorityForLoadBalancing::getPriorityFunc` gives priority 0 to the replica at the configured offset and priority 1 to every other replica, so — absent recorded errors — every fan-out statement against a shard's `Distributed` connection deterministically selects the SAME (offset-0) replica, closing the cross-statement replica-divergence gap `sessionAffinity` cannot reach past shard 0                                                                                                                              | Yes — unconditional, no chopt floor                                                                                                                                                                                                                                                                                           | [docs: load_balancing](https://clickhouse.com/docs/reference/settings/session-settings/other#load_balancing) ("First or random" section); priority-function source is `src/Common/GetPriorityForLoadBalancing.cpp`; ClickHouse's own default is `random` (`src/Core/Settings.cpp`: `DECLARE(LoadBalancing, load_balancing, LoadBalancing::RANDOM, ...)`), all confirmed at the pinned `v25.8.1.5101-lts` tag; see `internal/chclient/distributed_query_settings.go` for the full decision record |
| `use_hedged_requests` (`0`)                                                                                                       | pinned in `internal/chclient` (cerberus issue #3148)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           | Consumed by the initiator when it acquires each remote shard's connection: with it off, `ConnectionPoolWithFailover` walks the `load_balancing` order sequentially and moves past the offset-0 replica only when connecting to it fails (recorded in `error_count`), when it is stale past `max_replica_delay_for_distributed_queries`, or when it lacks the table (neither recorded in `error_count`); a replica that is merely slow keeps serving every statement it is pinned to                                                                                                        | Yes — unconditional, no chopt floor                                                                                                                                                                                                                                                                                           | [docs: use_hedged_requests](https://clickhouse.com/docs/operations/settings/settings#use_hedged_requests); hedged replica switching is `src/Client/HedgedConnectionsFactory.cpp` (`hedged_connection_timeout_ms`) and `src/Client/HedgedConnections.cpp` (`receive_data_timeout_ms`), the `slowdown_count`-aware ordering is `PoolWithFailoverBase::PoolState::compare`, all confirmed at `v26.6.8.7-stable`; see `internal/chclient/distributed_query_settings.go` for the full decision record |
| `distributed_product_mode` (`global`)                                                                                             | pinned in `internal/chclient` (cerberus issue #3118)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           | Rewrites any non-GLOBAL IN/JOIN whose inner subquery ALSO touches a `Distributed` table into a GLOBAL IN/GLOBAL JOIN: the inner side is computed once at the query initiator and broadcast to every shard, so TraceQL's structural-join / `select(nestedSet*)` / `compare()` self-references against `otel_traces` see the full cross-shard result instead of tripping ClickHouse's own `deny`-mode guard (code 288). `local`/`allow` were rejected — both would silently drop matches whose two self-joined sides land on different shards under cerberus's default `rand()` sharding key | Yes — unconditional, no chopt floor                                                                                                                                                                                                                                                                                           | [docs: distributed_product_mode](https://clickhouse.com/docs/reference/settings/session-settings/other#distributed_product_mode); see `internal/chclient/distributed_query_settings.go` for the full decision record and the rejected-alternatives analysis                                                                                                                                                                                                                                      |

No `internal/chopt`-stamped setting was found to be unsafe or produce wrong
results under `Distributed`, at any version — every row above is
**forwards-as-is**, and the taxonomy has no `disabled-until-fixed` row.
Ten of the eleven feature rows (all but `distinct_spill`; on the
`group_by_two_level_threshold_bytes` row, `exp_histogram_two_level` alone
without an explicit listing), three of the four unconditional plan-shape
stamps the engine applies without a chopt feature (all but `enable_analyzer`,
withheld on a fleet whose every node runs a build on which the analyzer is
faster on native-histogram plans, the bundled 26.8 among them), and the five
unconditional distributed-query pins are reachable against the bundled 26.8
image, and the
`datashard` lane runs that same image (`test/e2e/k3s/cerberus-values-datashard.yaml`,
`E2E_BUNDLED_CH_IMAGES` in `just/e2e.just`), so each of those rows — the
`join_spill` row at its 26.4 floor included — is observed live under fan-out,
not only verified at the source. The `distinct_spill` row is verified at the
source only: no fan-out lane runs a 26.9 server. If a future ClickHouse version changes any of the
above, `just gen-opt-docs`'s own registry table
(`docs/clickhouse-optimizations.md`) and this table are the two places to
re-verify.

#### The solver's `perShardMemoryBytes` setting: `max_memory_usage`

`internal/solver/executor.go`'s `perShardMemoryBytes = cap / (kEff *
DataShardCount)` (cerberus issue #3081, already merged) is stamped as
`max_memory_usage` (`internal/solver/executor.go`, `chclient.WithQuerySetting(pctx,
"max_memory_usage", perShardMemoryBytes)`). The literal setting name and its
Distributed semantics are confirmed against
[docs: max_memory_usage](https://clickhouse.com/docs/reference/settings/session-settings/max-memory-usage#max_memory_usage):

> The maximum amount of RAM to use for running a query on a single server.
> … This setting does not consider the volume of available memory or the
> total volume of memory on the machine. **The restriction applies to a
> single query within a single server.**

The setting name forwards to every shard UNCHANGED, but its enforcement is
**per shard, independently** — which is why the formula divides by
`DataShardCount`. Route A (`kEff == 1`) reaches the same `Distributed` table and
fans out the same way, so it apportions its own base cap by `DataShardCount`
alone in `chclient.Client.querySettings`, sharing the divide-and-floor
arithmetic with `executor.go` via `chclient.ApportionMemoryBytes` so the two
sites cannot independently drift. See
[`operations.background.md`](operations.background.md) for the amplification
this prevents.

#### `skip_unavailable_shards` / `fallback_to_stale_replicas_for_distributed_queries` policy

Both are pinned to the fail-loud value in `internal/chclient/
distributed_query_settings.go`, unconditionally on every data-plane
read-path query (`Client.querySettings`) — harmless no-ops against a
single-shard deployment, and the correct posture once
`dataShards.count > 1`:

- **`skip_unavailable_shards=0`** — ClickHouse's own default already, pinned
  explicitly so the decision survives a future ClickHouse default change. A
  fully-unreachable data shard aborts the query rather than silently
  answering "based on partial data" (the documented `=1` behavior) —
  a correctness-focused gateway must not return a silently incomplete
  answer for a `Distributed`-backed panel.
- **`fallback_to_stale_replicas_for_distributed_queries=0`** — the OPPOSITE
  of ClickHouse's own default (`1`, "forces a query to an out-of-date
  replica if updated data is not available"). Pinned to `0` so a shard whose
  reachable replicas are ALL stale aborts the query instead of silently
  answering from data that may be missing recent writes.

#### Distributed-read pins are fixed

`Client.querySettings` stamps these settings on every data-plane read-path
query, and no cerberus configuration knob changes or omits them:

- `skip_unavailable_shards=0`
- `fallback_to_stale_replicas_for_distributed_queries=0`
- `load_balancing=first_or_random`
- `load_balancing_first_offset=0`
- `use_hedged_requests=0`
- `distributed_product_mode=global`

They cannot be changed on the ClickHouse side either. A setting sent with a
query takes precedence over the same setting's default in the user's settings
profile, so a profile value for any of them has no effect on a cerberus query.
A settings-profile constraint on one of them (`readonly`/`const`, or a
`min`/`max` bound that excludes cerberus's value) makes ClickHouse reject every
cerberus query that sends it, so no query is served. Settings cerberus does not
stamp, such as `max_replica_delay_for_distributed_queries`, keep the value the
server-side profile gives them.

#### Distributed-query error taxonomy

`internal/chclient/distributed_shard_error.go` extends the existing typed
ClickHouse-error-wrapping pattern (`memlimit.go`, `timeout.go`) with the two
error codes a `Distributed` query under the policy above can actually raise
— verified against `src/Common/PoolWithFailoverBase.h`'s
`PoolWithFailoverBase<TNestedPool>::getMany()`, the connection-acquisition
path every shard fan-out runs through:

- **`ALL_CONNECTION_TRIES_FAILED` (code 279)** — `*chclient.ShardUnavailableError`
  — thrown when a shard's usable-replica count falls below `min_entries`
  (`1`, since cerberus pins `skip_unavailable_shards=0`): "All connection
  tries failed." Mapped by `prom`/`loki`/`tempo` to a `503`
  `errorType=unavailable` response — the same class as a tripped circuit
  breaker, since ClickHouse's initiator is healthy and one data shard is not.
  It is classified `breakerScopeServerHealth` in
  `internal/chclient/breaker_classify.go`.
- **`ALL_REPLICAS_ARE_STALE` (code 369)** — `*chclient.StaleReplicaFallbackDeniedError`
  — thrown when a shard's reachable replicas are all stale AND
  `fallback_to_stale_replicas_for_distributed_queries=0`: "Could not find
  enough connections to up-to-date replicas." Same `503`
  `errorType=unavailable` mapping. This issue additionally enrols it in
  `breakerServerHealthCodes` (it was not there before) — a replication-lag
  condition that outlives the statement, matching the criterion every other
  entry in that set already documents.

New fixtures proving wire-format-correct translation of both codes exist per
head: `internal/api/prom/handler_distributed_shard_error_test.go`,
`internal/api/loki/handler_distributed_shard_error_test.go`,
`internal/api/tempo/handler_distributed_shard_error_test.go`.

#### Known ClickHouse risk: predicate pushdown through subqueries against `Distributed` (ClickHouse#29332)

[ClickHouse#29332](https://github.com/ClickHouse/ClickHouse/issues/29332),
"Pushdown of predicate may produce wrong queries with subqueries to
distributed tables", is real but **already closed** — verified by reading
the issue directly rather than assuming the epic's own summary was complete.
It is specific to the **legacy** query pipeline's `enable_optimize_predicate_expression`
rewrite (pre-analyzer): a `WHERE`/`HAVING` predicate pushed through a
subquery over a `Distributed` table got inconsistently rewritten to `GLOBAL
IN` in one scope but plain (shard-local) `IN` in another, producing wrong or
inconsistent results. ClickHouse's own maintainer closed it in comments:
*"This was an issue with the legacy analyzer's `enable_optimize_predicate_expression`
optimization. The new analyzer (default since 24.3+) handles predicate
pushdown completely differently and does not have this issue."*

**Why this is still a genuine, concrete risk for cerberus, not a closed
non-issue.** `enable_analyzer` defaults to `1` (the new analyzer) on every
ClickHouse version cerberus supports (>= 26.3, well past the 24.3+ fix), so
ordinary cerberus queries are not exposed. But
`internal/engine/query_settings_rules.go`'s `applyNativeHistogramAnalyzerFix`
**forces `enable_analyzer=0` unless every reachable node is known to run a
build on which the analyzer is faster on native-histogram plans
(`chopt.NativeHistogramAnalyzerFaster`), or one is known to run 26.9 or
newer** — including when the version probe reaches no node — reactivating the
exact legacy pipeline `#29332` lived in — for every query whose plan reaches a
`chplan.HistogramQuantileNative`, `chplan.HistogramQuantilesNative` or
`chplan.HistogramProjection` node (the native/exponential-histogram
`histogram_quantile()`/`histogram_quantiles()`/`sum()`/`avg()`/
`rate()`/`increase()` family). And that SAME family routinely builds
`chplan.ScalarSubquery` nodes — `internal/chplan/histogram_quantile.go` and
`histogram_quantile_native.go` both document the cross-series total as
"typically a `ScalarSubquery` built from `scalar(<vector>)`" — the exact
subquery-over-predicate shape `#29332`'s class of bug targets. This
combination (forced legacy analyzer + a subquery cerberus's own emitter
routinely builds) exists ONLY once a `Distributed` table is the scan target,
so it has never been exercisable before epic #3074 and chDB's single-node
substrate cannot exercise it either.

Two lanes execute it. `test/chserver`'s
`TestNativeHistogram_LegacyAnalyzerOverDistributed` runs the forced
legacy-analyzer combination on ClickHouse 25.12.11.4, a build that keeps the
stamp, over a two-shard `Distributed` table. It requires `enable_analyzer=0`
in `system.query_log`, a fan-out to both shards, and the same answer as the
unsharded table. The `datashard` e2e lane runs ClickHouse 26.8, where the
stamp is withheld, so it covers the same subquery shapes over `Distributed`
under the new analyzer.

The concrete emitter-grounded subquery and derived-table shapes this risk was
executed against on a real multi-shard cluster — and which of them the
`datashard` lane runs unconditionally — are recorded in
[`operations.background.md`](operations.background.md).

### Multi-data-shard e2e-hardening leg

`.github/workflows/e2e.yml`'s `datashard` job (`just e2e-datashard-up` /
`just e2e-run` / `just e2e-datashard-verify`, mirroring the established
`bwc-minio` k3d pattern) is the leg the two sections above name as closing
the "infrastructure-validated only" gap: a real k3d cluster, a built cerberus
image, and the chart's bundled ClickHouse at `dataShards.count: 2` and
`dataShards.count: 4` (deliberately exceeding `internal/solver`'s own
unmodified `defaultParallel` of 3 — epic #3074's admission-control section
names this exact regime), running the full Go e2e correctness suite plus a
concurrent PromQL/LogQL/TraceQL load burst. The lane runs the chart's own
bundled image (`clickhouse/clickhouse-server:26.8.36.3`,
`test/e2e/k3s/cerberus-values-datashard.yaml`), so the settings table above
describes the server the lane fans out to; its highest floor, `join_spill`
at 26.4, is a setting that does not exist server-side below that version and
is therefore only observed under `Distributed` because the lane's server
clears it.

`.github/scripts/e2e-datashard-verify.mjs` asserts, directly from
`system.query_log` rather than from cerberus's own HTTP responses: a genuine
solver-split (`kEff > 1`) query reached the `Distributed` target; the real,
concurrent per-shard statement count never exceeded `DataShardFanoutCap` —
`DataShardFanoutGate`'s own unconditional ceiling — in BOTH of its scopes
(cerberus issue [#3128](https://github.com/tsouza/cerberus/issues/3128)):
per cerberus *process*, with every statement attributed to the pod whose
gate admitted it via `query_log.client_hostname` (clickhouse-go sends
`os.Hostname()` on every query), and cluster-wide, as `replicas x
per-process cap` — the chart's `clickhouse.bundled.dataShards.fanoutCap`
budget apportioned across the pinned replica count, both numbers read back
from the live Deployment and env ConfigMap rather than from a literal;
observed under load rather than merely asserted by the admission-control
unit tests; every per-shard statement's `max_memory_usage` setting sits
within the `perShardMemoryBytes` formula's predicted ceiling, confirming
that formula's live prediction under real concurrent load (moved here from
the settings-verification sub-issue, #3078, exactly as that issue's own
"Live-load confirmation is #3079's job, not this one's" line names); and no
`MEMORY_LIMIT_EXCEEDED`/OOM anywhere in the cluster during the burst. See
that script's own header comment for the full query_id-trace-grouping
mechanism this relies on. `datashard`, like `bwc-minio`, is INFORMATIONAL —
never a PR gate.

**Posture (experimental lane, advisory only).** Each leg (`N=2` and `N=4`,
plus the `datashard-replica-affinity` sibling) brings the multi-shard cluster
up, seeds it, runs the full Go e2e correctness suite and the concurrent
burst, and asserts every `query_log` claim above: the solver-split evidence,
the memory-apportionment bound, and the admission ceiling in BOTH scopes —
per cerberus process (every per-shard statement attributed to the pod whose
gate admitted it) and cluster-wide (`replicas x per-process cap`, the
chart's `dataShards.fanoutCap` budget read back from the live Deployment and
env ConfigMap). The path stays EXPERIMENTAL because no production support is
offered for it, not because an assertion is red: this lane's verdict is
reported under an advisory heading by
`.github/scripts/notify-nightly-failure.mjs` (`EXPERIMENTAL_LANES`) and never
counts toward the nightly's clean-pass decision — a supported lane regressing
is exactly as loud. `workflow_dispatch` with `datashard_only=true` runs just
this lane for a fast, focused iteration.

**What the lane observes.** It runs the chart's bundled image
(`clickhouse/clickhouse-server:26.8.36.3`,
`test/e2e/k3s/cerberus-values-datashard.yaml`, `E2E_BUNDLED_CH_IMAGES` in
`just/e2e.just`), the server the settings table above is verified against, so
every row whose floor that build clears — the `join_spill` row at 26.4
included — is observed live under fan-out.

### Compat and migration-lane scope: single ClickHouse data shard

**Decision: `compat-promql` / `compat-logql` / `compat-traceql` and
`cerberus migrate` stay scoped to a single ClickHouse data shard,
permanently — not an open-ended deferral.**

See [`operations.background.md`](operations.background.md) for the reasoning:
what a differential harness can and cannot observe about a `Distributed` table,
and why `cerberus migrate`'s own verify step inherits the `datashard` lane's
validation rather than needing a parallel one.

### Hot/cold storage tiering

`CERBERUS_SCHEMA_STORAGE_POLICY` puts a MergeTree `storage_policy` on every
auto-created table, and a policy only declares which volumes a table **may**
use. Parts are written to its first (hot) volume and stay there until
retention deletes them, so a multi-volume hot/cold policy tiers nothing on its
own — the expensive volume keeps data that should have aged onto the cheap one,
and the storage bill is the only symptom.

`CERBERUS_SCHEMA_TIER_VOLUME` plus `CERBERUS_SCHEMA_TIER_AFTER` emit the rule
that moves it. The move age is per signal exactly as retention is
(`CERBERUS_SCHEMA_TIER_AFTER_{METRICS,LOGS,TRACES}`, a zero inheriting the
global), and both actions land in the one `TTL` clause ClickHouse allows:

```sql
TTL toDateTime(Timestamp) + toIntervalDay(7)  TO VOLUME 'cold',
    toDateTime(Timestamp) + toIntervalDay(30) DELETE
```

A configuration that would be accepted while doing nothing is rejected at
startup: a move age with no `CERBERUS_SCHEMA_TIER_VOLUME`, a volume with no
move age, or a move age at or past the same signal's retention (the part would
be deleted before it ever moved). What can only be judged against the live
server — a policy the server does not define, a tiering volume the policy does
not have, or a multi-volume policy with no tiering rule at all — is reported by
the boot **requirements check** as a warning naming the exact fix. Those are
warnings rather than boot failures because storage layout is a cost property of
the tables, not a correctness property of the gateway.

### Local filesystem cache for object-store reads

Production is explicitly a **single node with S3-backed storage** (see
"Helm: bundled ClickHouse on object storage" above), so a cold dashboard scan
is latency-dominated by object-store round trips, not CPU. ClickHouse's local
filesystem cache — a disk-backed cache of the raw S3 byte ranges a MergeTree
read touches, keyed by object path + offset — sits directly on that leverage:
a part whose ranges are already cached serves from local disk instead of
re-fetching from S3 on every scan, which matters most for cerberus's own
access pattern of the same recent partitions being rescanned by every
dashboard refresh.

**This is a SERVER-CONFIG concern, not a `chopt` stamp.** The per-query
toggle (`enable_filesystem_cache`) already defaults to `1` on every
ClickHouse version cerberus supports — confirmed live via chDB (ClickHouse
26.5.1.1) rather than assumed, see "Audited, not adopted" in
[`docs/clickhouse-optimizations.md`](clickhouse-optimizations.md) — so there
is nothing for cerberus to stamp per query. What the per-query default cannot
do is create the cache: a `cache`-type disk has to exist in the server's
`storage_configuration` before `enable_filesystem_cache=1` has anywhere to
write, exactly the gap
[ClickHouse's own "using local cache" doc](https://clickhouse.com/docs/operations/storing-data#using-local-cache)
describes. That disk definition, and the operator work below, lives entirely
in the ClickHouse server config cerberus does not template — cerberus's own
knob is `CERBERUS_SCHEMA_STORAGE_POLICY` (see "Hot/cold storage tiering"
above), which only SELECTS which already-defined server-side policy new
tables use.

**Wiring a cache disk over the S3 disk**, in the ClickHouse server's own
`config.xml`/`config.d` — the shape the doc above walks through, wrapping
whatever `<s3_disk>` the "bundled ClickHouse on object storage" section
already defines:

```xml
<storage_configuration>
  <disks>
    <s3_cache>
      <type>cache</type>
      <disk>s3_disk</disk>
      <path>/var/lib/clickhouse/disks/s3_cache/</path>
      <max_size>107374182400</max_size> <!-- 100 GiB; see sizing below -->
    </s3_cache>
  </disks>
  <policies>
    <s3_main>
      <volumes>
        <main>
          <disk>s3_cache</disk>
        </main>
      </volumes>
    </s3_main>
  </policies>
</storage_configuration>
```

Point `CERBERUS_SCHEMA_STORAGE_POLICY` at the wrapping policy name (`s3_main`
above) so cerberus's auto-created tables land on the cache-backed disk
instead of the raw S3 one directly.

**Sizing the cache disk for the single-node profile.** The cache only pays
off across the "hot" window a dashboard actually rescans — sized past that
window it just holds cold, never-revisited ranges. A first-pass estimate
uses the same production figures already measured elsewhere in this doc
("Metadata-enumeration projections", "Ongoing ingest cost"): ~2,824 rows/s
sustained ingest against a measured ~4 billion rows / ~140 GiB on-disk
(compressed) ratio is ~35 bytes/row, so:

```text
hot_window_bytes ≈ sustained_rows_per_sec × bytes_per_row × hot_window_seconds
                ≈ 2,824 × 35 × hot_window_seconds
```

A 24-hour hot window (the busiest Grafana panels' typical lookback) is
therefore ~**8.3 GiB/day**; a 7-day hot window (weekly comparisons, longer
on-call lookback) is ~**58 GiB**. Recompute with the deployment's OWN
sustained ingest rate and per-row size (`system.parts` on the live table) —
the figures above are this doc's own measured production numbers, not a
universal constant — and size the disk with headroom past the busiest
window an operator's dashboards actually reissue, not the full retention
window: cold, rarely-revisited history gains little from caching and would
just evict the hot ranges that pay for themselves.

**Warm-up for the hot recent window.** ClickHouse's cache metadata persists
across a graceful restart (`load_metadata_threads` reloads it at startup), so
a routine restart does not empty it. It DOES start genuinely cold the first
time a cache disk is wired in, and a cache freshly resized larger has empty
new capacity until something touches it. In either case the fastest path to
a warm cache is deliberately re-issuing the query shapes that would
otherwise warm it organically off real traffic: replay a representative
sample of recent dashboard queries (or, simplest, a broad `SELECT count()`
over the last `hot_window`'s worth of each fact table) once after standing
up or resizing the cache, rather than letting the first wave of real user
traffic pay the cold-scan cost.

**Observability.** `GET /info`'s `filesystemCache` object reports whether a
cache is configured at all (`configured`, `caches`) plus its aggregate
configured capacity and live occupancy (`maxSizeBytes`, `currentSizeBytes`,
`currentElements`), read live from `system.filesystem_cache_settings` on
every poll — so "is the cache actually there, and how full is it" is
answered without a ClickHouse shell. `configured: false` on a deployment that
believes it wired a cache disk is the single most actionable signal this
section can give: it means the `storage_configuration` above never took
effect (a config-reload miss, a typo'd disk name in the policy, or the
policy itself not yet applied via `CERBERUS_SCHEMA_STORAGE_POLICY`).

### Metadata-enumeration projections (curated registry)

Auto-create installs a small **curated registry** of aggregating projections
on the gauge / sum / classic histogram / exponential histogram fact tables. The registry lives in
`internal/schema/ddl` as a `(projectionName, body)` slice; each entry is
emitted as an idempotent `ADD PROJECTION IF NOT EXISTS` against every catalog
table at boot. Two projections ship:

```sql
-- proj_series: serves every windowless metadata-enumeration shape
ALTER TABLE <db>.<table> ADD PROJECTION IF NOT EXISTS proj_series
  (SELECT MetricName, Attributes, max(TimeUnix) GROUP BY MetricName, Attributes)

-- proj_metric_metadata: serves the windowless /api/v1/metadata listing
ALTER TABLE <db>.<table> ADD PROJECTION IF NOT EXISTS proj_metric_metadata
  (SELECT MetricName, any(MetricDescription), any(MetricUnit), max(TimeUnix)
   GROUP BY MetricName)
```

`proj_series` is the workhorse. The four windowless metadata shapes a Grafana
datasource sends on dashboard load — by far the heaviest metadata calls on a
busy backend — all route onto it:

- `label_values(__name__)` — distinct metric names. ClickHouse re-aggregates
  the finer `(MetricName, Attributes)` projection up to the coarser
  `GROUP BY MetricName` via **max-of-maxes**, so one projection serves both
  the per-name enumeration and the per-series shapes below;
- `label_values(<label>)` — distinct values of a label
  (`DISTINCT Attributes['k']` over the grouped form);
- label names (`/api/v1/labels`) —
  `arrayJoin(mapKeys(Attributes))` over the grouped form;
- series cardinality (`count()` over the grouped form).

`proj_series` also covers per-name access: `__name__` routes onto it via
re-aggregation with byte-identical results, so no dedicated per-name projection
is needed. The projection omits any
`Value` aggregate — the histogram catalog tables have no top-level `Value`
column (it lives only inside the `Exemplars` Nested block) and none of the
routed shapes read a value, so a uniform `(MetricName, Attributes,
max(TimeUnix))` body stays valid across all four catalog tables. Note the
**Attributes** map is wide, so `proj_series` is the larger of the two
projections (measured storage overhead ~0.4 % of the catalog table at
realistic per-series row counts); `proj_metric_metadata` is tiny.

**Ongoing ingest cost (the honest part).** An aggregating projection is not
free at write time: ClickHouse re-sorts and writes a projection part for every
insert, so the projections levy a per-insert CPU + write-amplification tax for
as long as they exist — distinct from the one-time `MATERIALIZE` back-fill
below and from the (negligible) storage overhead above. A measured 3-way A/B on
a representative scrape workload:

| Configuration                          | Insert throughput | p50 insert latency | Storage |
| -------------------------------------- | ----------------- | ------------------ | ------- |
| no projection (baseline)               | —                 | —                  | —       |
| `proj_metric_metadata` only            | ~ −18 %           | ~ +33 %            | tiny    |
| `proj_series` + `proj_metric_metadata` | ~ −36 %           | ~ +70 %            | +~0.4 % |

The `proj_series` tax is roughly double the metric-name-only case because each
scrape batch's distinct `(MetricName, Attributes)` series collapse very little
under the grouping key, so the projection re-sorts and writes nearly as many
rows as the batch carries. Background **merge** cost is flat — the tax is paid
at insert, not at merge.

**Why this is acceptable here, with the number that makes it so.** This is a
real per-insert tax, but it is operationally immaterial at current production
scale: sustained ingest runs ~**2,824 rows/s**, against a measured
~**178k rows/s** sustained write ceiling on 4 cores — about **60× headroom**.
A 36 % throughput haircut consumes a sliver of that margin. Treat it as: real
tax, negligible given the headroom, revisit only if ingest headroom tightens
(an instance under genuine write pressure can install `proj_metric_metadata`
alone — it still covers the `__name__` enumeration at roughly half the tax, at
the cost of the per-series shapes `proj_series` adds). No caching or buffering
is involved; this is purely the write-path cost of maintaining the projections.

The handler emits each enumeration as the grouped
`… GROUP BY MetricName[, Attributes] HAVING max(TimeUnix) >= <lookback>`
shape (an aggregate-only predicate — a raw `WHERE TimeUnix >= …` column
filter cannot use a projection), which ClickHouse 26.x routes to the
matching projection, reading a sub-megabyte pre-aggregated part instead of
the fact table. Without the projection these enumerations full-scan the
metrics tables — on a real deployment ~4 billion rows / ~140 GiB / ~10 s for
a single refresh. The result set is identical: the window has no upper
bound, so `max(TimeUnix) >= lookback` is true for exactly the names / values
with a sample at or after `lookback`, future-dated ones included. A routing regression on a
ClickHouse upgrade is caught by the EXPLAIN + `read_rows` guard in
`internal/api/prom/metadata_scan_bound_explain_chdb_test.go` (the routed read
must stay orders below the unprojected baseline), so a silent fall-back to
full scans fails CI rather than degrading prod.

The `match[]`-driven endpoints (`/api/v1/series`, `/api/v1/labels`,
`/api/v1/label/<name>/values`), `/api/v1/query` and `/api/v1/query_range`
read the same projections for a regex `__name__` matcher, the exponential
histogram scans of a selector's native histograms and of the
native-histogram functions over it included: each scan is
filtered by `MetricName IN (SELECT MetricName FROM <table> WHERE
indexHint(<window>) GROUP BY MetricName HAVING <the matcher>)`, so
ClickHouse evaluates the regex once per stored name and the primary key
prunes the scan to the matched names' rows. The window is the request's own
for a metadata endpoint; for a query it is the span Prometheus reads for the
selector — the evaluation range, reached back by the selector's lookback or
range, its offsets and its subqueries, or its `@` instant — widened by one
evaluation step; `info()` reads its second-argument selector at the
instants of the call. `indexHint` keeps the name read to the window's parts
without filtering a row, so the projection still serves it; a part without
the projection is read for `MetricName` within those parts.

A query whose unpinned selector (a regex or negated `__name__` matcher, or
none) reads its native histograms beside its float series first runs a probe
statement: at most one row of the exponential histogram table that the
selector accepts, filtered as the selector's own exponential histogram scan
is, over the instants it reads. When the probe reads no row, the query runs
over the float series alone, reading no exponential histogram row; otherwise
it runs with its native-histogram half. Each such request therefore logs one
statement more in `system.query_log`. A selector read in a shifted frame, or
whose read Prometheus bounds with wrapped sums, and a range query long enough
that the lowering evaluates it in several runs, run with the native-histogram
half and no probe.

A selector that reads a metric table cerberus knows is absent beside one
that exists reads only the tables that exist, rows and names alike, so a
query or a `match[]` answers from the metric tables that exist. A selector
whose every table is absent, or configured as none, matches no series: a
`match[]` drops it, and a query answers it as a selector over no series,
an empty vector ClickHouse evaluates, so `x or y` answers `y`, `absent(x)`
answers 1 and `sum(x)` answers nothing. Cerberus learns which metric tables
are absent when ClickHouse first rejects a request with `UNKNOWN_TABLE`, or
rejects a `merge()` over the gauge and sum tables because neither exists:
it looks the tables up in `system.tables`, runs the request once more, and
holds the finding for a minute. A table created within that minute is not
read until the minute ends; after it, the next request that reads a table
still absent repeats the rejection and the lookup. In a window that
ends in the past, the classic-histogram base names the `match[]` fan-out
classifies a bare name or a regex against are read only for the names those
matchers ask about. The
`test/spec/metadata_name_pruning_realch_integration_test.go` sentinel holds
these requests, the base-name read, `query_range` over regex `__name__`
selectors — over the exponential histogram table too — and
`histogram_count()` over one to a tenth of the window's rows on the minimum
supported ClickHouse line.

`ADD PROJECTION IF NOT EXISTS` is metadata-only and idempotent, so the
auto-create hook (re)applies the whole registry safely on every boot,
covering both freshly-created and pre-existing tables. **New parts written
after the ALTER carry the projections automatically; existing parts are not
back-filled by `ADD PROJECTION` alone.** Until existing parts roll over
(under the metrics TTL) or are back-filled, ClickHouse transparently serves
those parts from the base table — results stay correct, the prune ratio
ramps in as projected parts replace un-projected ones. ClickHouse does not
merge a part without the projections with one that carries them, so the
partition current at the upgrade keeps its older parts apart from its newer
ones until it rolls over or is back-filled.

#### One-time `MATERIALIZE PROJECTION` back-fill runbook

To back-fill existing parts immediately on a deployment that predates the
projections, run the one-time materialize **per projection, per catalog
table** (a background mutation, non-blocking for reads):

```sql
-- proj_series
ALTER TABLE <db>.otel_metrics_gauge                  MATERIALIZE PROJECTION proj_series;
ALTER TABLE <db>.otel_metrics_sum                    MATERIALIZE PROJECTION proj_series;
ALTER TABLE <db>.otel_metrics_histogram              MATERIALIZE PROJECTION proj_series;
ALTER TABLE <db>.otel_metrics_exponential_histogram  MATERIALIZE PROJECTION proj_series;
-- proj_metric_metadata
ALTER TABLE <db>.otel_metrics_gauge                  MATERIALIZE PROJECTION proj_metric_metadata;
ALTER TABLE <db>.otel_metrics_sum                    MATERIALIZE PROJECTION proj_metric_metadata;
ALTER TABLE <db>.otel_metrics_histogram              MATERIALIZE PROJECTION proj_metric_metadata;
ALTER TABLE <db>.otel_metrics_exponential_histogram  MATERIALIZE PROJECTION proj_metric_metadata;
```

`MATERIALIZE` is intentionally **not** issued by the auto-create hook — it
rewrites every existing part and belongs in a deliberate maintenance window,
not the boot path. Track progress in `system.mutations` (the
`is_done` / `parts_to_do` columns).

**Cost / caveat.** Each `MATERIALIZE` reads only the projection's source
columns (`MetricName`, `Attributes`, `TimeUnix` for `proj_series`) and writes
a small aggregated part per source part. On a production gauge table
(~2.9 billion rows / ~108 parts) the `proj_series` source columns are on the
order of **~9 GiB compressed**; the mutation is I/O-bound on that read.
Single-stream throughput measured ~1.4 M rows/s, but the background pool
parallelises across parts, so realistic wall time is **~3–8 minutes**. On a
ClickHouse cluster backed by object storage (S3 / GCS) the mutation **reads
and rewrites those parts through the object store**, so budget for the column
read + the projection-part write against your bucket's throughput and request
costs — on a wide-`Attributes` table the read side dominates. Materialize one
projection at a time and watch `system.mutations` before starting the next so
a maintenance window isn't saturated by both at once.

#### Deleting rows from the catalog tables

Delete rows from the gauge, sum, classic histogram and exponential histogram
tables with `ALTER TABLE ... DELETE`:

```sql
ALTER TABLE <db>.otel_metrics_exponential_histogram DELETE WHERE MetricName = '<name>';
```

A lightweight `DELETE FROM` on these tables fails with code 344
(`SUPPORT_IS_DISABLED`), because they carry projections; on 24.8 it fails
with code 48 (`NOT_IMPLEMENTED`). `ALTER TABLE ... DELETE` is a background
mutation that rewrites each part holding a matching row, its projections
included. Track it in `system.mutations`, or add `SETTINGS mutations_sync = 1`
to wait for it. Leave the table setting `lightweight_mutation_projection_mode`
at its default, `throw`.

### AggregationTemporality skip index

Auto-create also installs a small **data-skipping index** on the sum and
histogram fact tables:

```sql
ALTER TABLE <db>.otel_metrics_sum       ADD INDEX IF NOT EXISTS idx_agg_temporality AggregationTemporality TYPE minmax GRANULARITY 1
ALTER TABLE <db>.otel_metrics_histogram ADD INDEX IF NOT EXISTS idx_agg_temporality AggregationTemporality TYPE minmax GRANULARITY 1
```

Unlike the metadata projections above, this is a `minmax` **skip index**, not
a stored second copy of the table — it costs a small amount of per-granule
`[min, max]` metadata, not additional table storage.

See [`operations.background.md`](operations.background.md) for the split-arm
scan this index prunes and the measured `read_rows` ratio without it.

`ADD INDEX IF NOT EXISTS` is metadata-only and idempotent, so the auto-create
hook (re)applies it safely on every boot, covering both freshly-created and
pre-existing tables. **New parts written after the ALTER carry the index
automatically; existing parts are not back-filled by `ADD INDEX` alone.**

#### One-time `MATERIALIZE INDEX` back-fill runbook

To back-fill existing parts immediately on a deployment that predates the
index, run the one-time materialize per table (a background mutation,
non-blocking for reads):

```sql
ALTER TABLE <db>.otel_metrics_sum       MATERIALIZE INDEX idx_agg_temporality;
ALTER TABLE <db>.otel_metrics_histogram MATERIALIZE INDEX idx_agg_temporality;
```

`MATERIALIZE` is intentionally **not** issued by the auto-create hook — it
rewrites index metadata for every existing part and belongs in a deliberate
maintenance window, not the boot path. Track progress in `system.mutations`
(the `is_done` / `parts_to_do` columns). A `MATERIALIZE INDEX` mutation only
reads and rewrites the indexed column's marks, not the whole part, so it is
far cheaper than a `MATERIALIZE PROJECTION` over the same table.

### The stored-`le` index

Auto-create installs a `set` skip index on the gauge, sum and classic
histogram tables (on the `_local` tables under data sharding), and queues its
back-fill:

```sql
ALTER TABLE <db>.otel_metrics_gauge ADD INDEX IF NOT EXISTS idx_attr_le
  if(has(mapKeys(Attributes), 'le') OR has(mapKeys(ResourceAttributes), 'le'), MetricName, '')
  TYPE set(0) GRANULARITY 1
ALTER TABLE <db>.otel_metrics_gauge MATERIALIZE INDEX idx_attr_le   -- only when the ADD created it
```

- The index holds, per granule, the names of the rows that carry an `le`
  label.
- The apply sends the `MATERIALIZE INDEX` with `alter_sync=0` and only when
  its `ADD INDEX` created the index: boot and readiness never wait for it, and
  a later boot never queues it again.
  - The back-fill is a background mutation that reads the `MetricName`,
    `Attributes` and `ResourceAttributes` columns of every existing part and
    writes the index beside them. Its IO is proportional to those columns'
    size; reads continue meanwhile.
  - Progress shows in `system.mutations` (`is_done`, `parts_to_do`).
  - A failing back-fill is logged at WARN as
    `ddl: the stored-le index backfill on a metrics table is failing; …`
    with its `latest_fail_reason`, every 10 seconds while it fails.
- **The index serves a table** once it is present on every host holding the
  table and no `MATERIALIZE INDEX idx_attr_le` mutation on it is pending in
  `system.mutations`. A background follow-up re-reads that state every 10
  seconds and logs
  `ddl: the stored-le index serves metrics tables; …` when it changes.
  `/info` lists the tables still waiting as
  `clickhouse.leIndexBackfillsPending`.
- **What it changes.** `histogram_quantile` over an argument whose series
  keep a plain metric name (`lat * 1`, `max by (le) (lat)`) and carry no
  `le` matcher:
  - while any table the argument reads is not served, answers the empty
    vector, reading nothing, as a name without the `_bucket` suffix stores
    no `le`;
  - once every such table is served, first runs a statement of its own
    that probes the index for one row of the argument's names carrying
    `le`, one `UNION ALL` arm per table:
    - when the probe finds none, the query answers the empty vector, as
      before, reading no row;
    - when it finds one, the query runs with the same probe on the
      argument's scans, so a name stored with `le` labels answers as
      Prometheus does;
    - when the probe fails, or runs longer than one second, the query
      answers the empty vector and logs
      `engine: a narrowing probe failed; the request runs the narrowed plan`
      at WARN.
- With auto-create off, the follow-up does not run and the index never
  serves a table, whatever the tables carry.
- **An index added by hand** with `ADD INDEX` but no `MATERIALIZE INDEX`
  serves its table as soon as it is present: the parts written before it
  carry no index, so the probe reads their granules of the queried names.
  Answers stay right; only the reads grow. Run
  `ALTER TABLE <db>.<table> MATERIALIZE INDEX idx_attr_le` to back-fill them.
  `cerberus migrate schema` prints the `ADD INDEX`
  without the `MATERIALIZE INDEX`, so a schema applied from it by hand onto
  tables that already hold data needs the same back-fill.
- A table whose index read fails at apply is left without the index until
  the next apply, logged at WARN as
  `ddl: could not read whether a metrics table carries the stored-le index; …`.

See [`operations.background.md`](operations.background.md#why-the-stored-le-index-exists)
for why the index exists and the shape of its probe.

### Column statistics for PREWHERE and join ordering

Auto-create can also install ClickHouse **column statistics** — an opt-in
feature gated behind `CERBERUS_CH_OPTIMIZATIONS=column_statistics` (server
`>= 26.3`; see `docs/clickhouse-optimizations.md`'s `column_statistics`
entry). Enabled, it appends curated statements after the CREATE / projection
/ skip-index statements for each signal:

```sql
-- metrics: every table gets ServiceName + MetricName; sum/histogram add AggregationTemporality
ALTER TABLE <db>.otel_metrics_gauge      ADD STATISTICS IF NOT EXISTS ServiceName, MetricName TYPE uniq
ALTER TABLE <db>.otel_metrics_sum        ADD STATISTICS IF NOT EXISTS ServiceName, MetricName TYPE uniq
ALTER TABLE <db>.otel_metrics_histogram  ADD STATISTICS IF NOT EXISTS ServiceName, MetricName TYPE uniq
ALTER TABLE <db>.otel_metrics_exponential_histogram ADD STATISTICS IF NOT EXISTS ServiceName, MetricName TYPE uniq
ALTER TABLE <db>.otel_metrics_summary    ADD STATISTICS IF NOT EXISTS ServiceName, MetricName TYPE uniq
ALTER TABLE <db>.otel_metrics_sum        ADD STATISTICS IF NOT EXISTS AggregationTemporality TYPE minmax, uniq
ALTER TABLE <db>.otel_metrics_histogram  ADD STATISTICS IF NOT EXISTS AggregationTemporality TYPE minmax, uniq

-- logs
ALTER TABLE <db>.otel_logs ADD STATISTICS IF NOT EXISTS ServiceName, TraceId TYPE uniq
ALTER TABLE <db>.otel_logs ADD STATISTICS IF NOT EXISTS SeverityNumber TYPE minmax, uniq

-- traces
ALTER TABLE <db>.otel_traces ADD STATISTICS IF NOT EXISTS ServiceName, SpanName, TraceId TYPE uniq
ALTER TABLE <db>.otel_traces ADD STATISTICS IF NOT EXISTS Duration TYPE minmax, uniq, tdigest
```

See [`operations.background.md`](operations.background.md) for why each column
carries the types it does, and why the identity and numeric columns need
separate ALTERs.

**ClickHouse Cloud refuses ADD STATISTICS outright** — statistics are not
supported there at all. The auto-create apply path treats that specific
refusal as skip-and-warn rather than fatal (`internal/schema/ddl`'s
`isColumnStatisticsUnsupported`), so a Cloud deployment with the feature
enabled logs a warning per signal and otherwise boots normally instead of
leaving `/readyz` stuck reporting "pending" (setupSchema's background retry
loop would otherwise retry the whole apply forever against a refusal that
can never succeed).

**Insert overhead.** ClickHouse's statistics GA (PR
[#97487](https://github.com/ClickHouse/ClickHouse/pull/97487), which landed
the 26.3 floor above) disables `materialize_statistics_on_insert` by
default: new parts do NOT compute statistics synchronously on every insert,
so the overhead lands on the existing background merge pool rather than the
synchronous write path.

`ADD STATISTICS IF NOT EXISTS` is metadata-only and idempotent, so the
auto-create hook (re)applies it safely on every boot, covering both
freshly-created and pre-existing tables. **New parts written after the
ALTER carry statistics automatically; existing parts are not back-filled by
`ADD STATISTICS` alone.**

#### One-time `MATERIALIZE STATISTICS` back-fill runbook

To back-fill existing parts immediately on a deployment that predates the
statistics, run the one-time materialize per table (a background mutation,
non-blocking for reads):

```sql
ALTER TABLE <db>.otel_metrics_gauge      MATERIALIZE STATISTICS ServiceName, MetricName;
ALTER TABLE <db>.otel_metrics_sum        MATERIALIZE STATISTICS ServiceName, MetricName, AggregationTemporality;
ALTER TABLE <db>.otel_metrics_histogram  MATERIALIZE STATISTICS ServiceName, MetricName, AggregationTemporality;
ALTER TABLE <db>.otel_metrics_exponential_histogram MATERIALIZE STATISTICS ServiceName, MetricName;
ALTER TABLE <db>.otel_metrics_summary    MATERIALIZE STATISTICS ServiceName, MetricName;
ALTER TABLE <db>.otel_logs               MATERIALIZE STATISTICS ServiceName, TraceId, SeverityNumber;
ALTER TABLE <db>.otel_traces             MATERIALIZE STATISTICS ServiceName, SpanName, TraceId, Duration;
```

(`MATERIALIZE STATISTICS` accepts every listed column regardless of which
`ADD STATISTICS` ALTER declared it, so one line per table is enough even
though the identity and numeric columns above were added in separate
ALTERs.)

`MATERIALIZE` is intentionally **not** issued by the auto-create hook — it
rewrites statistics for every existing part and belongs in a deliberate
maintenance window, not the boot path. Track progress in `system.mutations`
(the `is_done` / `parts_to_do` columns), same as the projection and index
runbooks above.

### TraceId `_part_offset` lookup projection for trace-by-id

Trace-by-id lookups and logs<->traces correlation hops filter on `TraceId`,
but neither `otel_traces` (`ORDER BY (ServiceName, SpanName, Timestamp)`) nor
`otel_logs` (`ORDER BY (toStartOfFiveMinutes(Timestamp), ServiceName,
Timestamp)`) sorts on it — these lookups are served only by the
`idx_trace_id` bloom_filter skip index, a probabilistic, GRANULARITY-coarse
filter, not exact row addressing.

Auto-create can install a lightweight **TraceId lookup projection** — an
opt-in feature gated behind `CERBERUS_CH_OPTIMIZATIONS=trace_id_projection`
(server `>= 25.5`, the first release accepting `_part_offset` inside a
normal projection's `SELECT` list; see `docs/clickhouse-optimizations.md`'s
`trace_id_projection` entry). Enabled, it appends one curated statement per
table after each signal's other DDL:

```sql
ALTER TABLE <db>.otel_traces ADD PROJECTION IF NOT EXISTS proj_trace_id (SELECT TraceId, _part_offset ORDER BY TraceId)
ALTER TABLE <db>.otel_logs   ADD PROJECTION IF NOT EXISTS proj_trace_id (SELECT TraceId, _part_offset ORDER BY TraceId)
```

Unlike the metrics catalog projections above, this one carries no `GROUP
BY`: it re-sorts two columns — the sort key plus ClickHouse's per-part
virtual row-offset column, `_part_offset` — rather than pre-aggregating
them, so the merge engine stores only that pair per row, not a second full
copy of the table. That is what makes it usable as a lightweight secondary
index: ClickHouse can binary-search the projection's own TraceId-ordered
part for a seek, then dereference `_part_offset` back into the base part for
the matching rows, on ClickHouse `>= 25.5`. On `>= 25.11` the optimizer can
additionally route an eligible `TraceId` predicate onto a row-precise
PREWHERE **bitmap filter** via this same projection — see the
`trace_id_bitmap_filter` feature below.

Both tables carry it, not traces alone — see
[`operations.background.md`](operations.background.md).

`ADD PROJECTION IF NOT EXISTS` is metadata-only and idempotent, so the
auto-create hook (re)applies it safely on every boot. **New parts written
after the ALTER carry the projection automatically; existing parts are not
back-filled by `ADD PROJECTION` alone.**

#### One-time `MATERIALIZE PROJECTION` back-fill runbook

To back-fill existing parts immediately on a deployment that predates the
projection, run the one-time materialize per table (a background mutation,
non-blocking for reads — see the metrics catalog projections' own
write-amplification discussion above for what this costs on a large table):

```sql
ALTER TABLE <db>.otel_traces MATERIALIZE PROJECTION proj_trace_id;
ALTER TABLE <db>.otel_logs   MATERIALIZE PROJECTION proj_trace_id;
```

`MATERIALIZE` is intentionally **not** issued by the auto-create hook, same
as every other projection/index/statistics runbook above. Track progress in
`system.mutations`.

#### The `trace_id_bitmap_filter` query-time setting (server >= 25.11)

Independently of the projection's own version floor, `CERBERUS_CH_OPTIMIZATIONS`
also carries a second, auto-enabled feature: `trace_id_bitmap_filter`. On a
server `>= 25.11` (upstream PR
[#81021](https://github.com/ClickHouse/ClickHouse/pull/81021)), cerberus
stamps `min_table_rows_to_use_projection_index=0` on any query plan carrying
a `TraceId`-keyed predicate or join — a top-level equality, a flat or
subquery membership test, or a TraceQL structural join's recursive closure
(see `internal/engine.eligibleForTraceIDBitmapFilter`). ClickHouse's own
default for that setting (1,000,000 rows) is cleared trivially by any real
production `otel_traces`/`otel_logs` table, but stamping it to 0 makes the
bitmap-filter path reachable regardless of table size rather than leaving it
contingent on production scale — and, unlike the projection itself, this
setting is a pure query-time knob with no DDL and no version floor below
25.11 to opt into: it stamps automatically once the server clears that
floor, the same way `aggregation_in_order` / `condition_cache` do for their
own floors. It is harmless (a no-op) on a table that carries no
`proj_trace_id` projection at all.

#### ClickHouse builds that filter wrong through `proj_trace_id`

Releases from 25.11 up to 26.10 — 26.3 LTS, 26.8 LTS and 26.9 included —
drop rows a `TraceId`-keyed read should return when its filter negates a
conjunction (TraceQL `!(… && …)`) and the read filters through the
projection's index
([ClickHouse#120286](https://github.com/ClickHouse/ClickHouse/pull/120286)).
25.11 releases also drop rows of a plain `TraceId` lookup. No action is
needed: on those builds cerberus sends `optimize_use_projection_filtering=0`
on just the affected queries, both projection features stay available, and
every other query keeps filtering through `proj_trace_id`
([Shape-scoped defects](clickhouse-optimizations.md#shape-scoped-defects)).
On 25.11 that is every `TraceId`-keyed read, so upgrade to 25.12.11.4 or later
to use the projection index there.

### Config-driven materialized span/resource attribute columns

Every TraceQL predicate on a span/resource attribute (`http.status_code`,
`k8s.namespace.name`, `rpc.method`, …) decodes the full `SpanAttributes` /
`ResourceAttributes` Map per row by default. `CERBERUS_SCHEMA_TRACES_MATERIALIZED_ATTRS_ENABLED`
(`SchemaProvisioning.TraceMaterializedAttrsEnabled`, `AutoCreateSchema`
must ALSO be `true`) provisions a curated default set of dedicated
top-level columns for three high-value keys and routes TraceQL reads
(`FieldAccess`, structural filters, and `tag_values` inventories for
every scope form — `resource.x` / `span.x` read the narrow column
directly, and the auto-scope `.x` form unions each side's
materialized-or-map read, cerberus issue #2870) to them —
`internal/schema/traces.go`'s `DefaultMaterializedSpanAttributeColumns` /
`DefaultMaterializedResourceAttributeColumns`:

- `http.status_code` (span) — the single most common error/latency-triage
  filter, and the numeric-coercion example the proposing issue names.
  Typed `Nullable(Int32)`, not `LowCardinality(String)` like the other two
  keys below — see "Numeric-typed columns" further down (cerberus issue
  #2869).
- `rpc.method` (span) — the RPC-world sibling of `http.status_code`, a
  common structural filter for gRPC-instrumented systems.
- `k8s.namespace.name` (resource) — the SAME key `Logs.MaterializedResourceColumns`
  already materializes for logs, kept consistent across both signals.

This is cerberus's FIRST `ADD COLUMN` onto a table it does not own the
CREATE TABLE body of — the traces spans table ships from the upstream
OTel ClickHouse Exporter template with no such columns. `rpc.method` and
`k8s.namespace.name` — every key except `http.status_code` — are declared:

```sql
ALTER TABLE <db>.otel_traces ADD COLUMN IF NOT EXISTS `__cerberus_materialized_rpc.method` LowCardinality(String) DEFAULT `SpanAttributes`['rpc.method'];
```

The columns are declared `DEFAULT`, not `MATERIALIZED`, so a row in a part that
PREDATES the ALTER has its value computed LAZILY, at read time, from that row's
own already-stored `SpanAttributes` — see
[`operations.background.md`](operations.background.md) for the verification
behind that choice and the measured read-side win.

The practical consequence: **an un-backfilled materialized attribute
column can only be slower to read, never wrong.** Unlike the DELTA-prefix
aggregate table (cerberus issue #2389), there is no "backfill verified"
state for an operator to separately declare — `CERBERUS_SCHEMA_TRACES_MATERIALIZED_ATTRS_ENABLED`
is the ONLY gate, covering both provisioning and query routing (see
`SchemaProvisioning.TraceMaterializedAttrsEnabled`'s doc comment for the
full reasoning, including why this differs from `DeltaPrefixEnabled`'s
two-flag shape).

#### Numeric-typed semconv columns (`http.status_code`)

`http.status_code` is the one key above declared a real ClickHouse
numeric type instead of `LowCardinality(String)` — OTel semantic
conventions define it as an integer, and it is the single most common
TraceQL numeric-comparison target (`{ span.http.status_code >= 500 }`):

```sql
ALTER TABLE <db>.otel_traces ADD COLUMN IF NOT EXISTS `__cerberus_materialized_http.status_code` Nullable(Int32) DEFAULT toInt32OrNull(`SpanAttributes`['http.status_code']);
```

The cast is `toInt32OrNull`, never a bare `toInt32`: an absent or malformed
value resolves to `NULL` instead of aborting the row's DEFAULT evaluation. See
[`operations.background.md`](operations.background.md).

Because the column is already natively numeric, TraceQL emission skips
the `toFloat64OrNull` wrap it applies to every String-typed materialized
(or map-backed) attribute — `chplan.FieldAccess.MaterializedColumnNumeric`
tags the routed column so `internal/traceql/lower.go`'s
`coerceNumericFieldAccess` / `coerceBoolFieldAccess` know not to wrap it.
A `NULL` column value (the absent-key / malformed-value case above) still
drops the row under TraceQL's WHERE semantics exactly like the map path's
`toFloat64OrNull(NULL)` did — computed once at the column instead of once
per query. The tag is a reusable per-key mechanism
(`schema.MaterializedAttributeColumnKindFor`), not an `http.status_code`
special case, so a future numeric semconv key can opt in with a one-line
registry change rather than a new coercion path.

`internal/api/tempo`'s `tag_values` auto-scope routing (cerberus issue #2870)
unions a numeric-materialized arm with a String-typed arm (the
other scope's map fallback, or a future numeric-in-one-scope-only
key) by projecting every materialized arm through `toString(...)` before
the `UNION ALL` — ClickHouse has no common supertype between `Int32` and
`String`, so a bare numeric column alongside a String arm fails the query
with `NO_COMMON_TYPE`; casting both arms to `String` up front sidesteps
that for any key, numeric or not.

#### One-time `MATERIALIZE COLUMN` back-fill runbook

`ADD COLUMN` alone leaves existing parts reading the column via the lazy
`DEFAULT` evaluation above — correct, but no cheaper than reading the map
directly (ClickHouse still decodes `SpanAttributes` to compute the
default). To convert an existing deployment's PAST data onto the narrow
physical column (the actual read-performance win), run the one-time
materialize per configured column:

```sql
ALTER TABLE <db>.otel_traces MATERIALIZE COLUMN `__cerberus_materialized_http.status_code` SETTINGS mutations_sync = 1;
```

Like `MATERIALIZE TTL` / `MATERIALIZE PROJECTION` / `MATERIALIZE INDEX`
elsewhere in this document, `MATERIALIZE COLUMN` is asynchronous by
default — it queues the rewrite and returns as soon as it is queued.
`SETTINGS mutations_sync = 1` blocks until the local replica's mutation
completes; poll `system.mutations` (`is_done`) otherwise. `MATERIALIZE
COLUMN` is **not** issued by the auto-create hook — same posture as every
other `MATERIALIZE`-style backfill above — because an unbounded-duration
mutation has no business running inside the server's boot path. Re-running
it against an already-backfilled column queues a mutation with zero parts
left to touch (confirmed against real ClickHouse 26.6): a cheap, safe
no-op, not a wasted rewrite.

### Loki label-cardinality catalog (refreshable materialized view)

`GET /loki/api/v1/detected_labels` normally answers every request with a
server-side `GROUP BY` over the matched window's distinct
`ResourceAttributes` label sets, deriving per-key cardinality client-side —
real work re-paid on every Grafana logs-explorer open, even the plain
datasource-probe open that carries no stream selector at all.

Auto-create can install a **refreshable materialized view** that maintains a
small label-cardinality catalog, an opt-in feature gated behind
`CERBERUS_CH_OPTIMIZATIONS=loki_catalog_mv` (server `>= 24.10`, upstream PR
[#70550](https://github.com/ClickHouse/ClickHouse/pull/70550), which dropped
the `allow_experimental_refreshable_materialized_view` flag requirement and
made refreshable views GA; see `docs/clickhouse-optimizations.md`'s
`loki_catalog_mv` entry). Enabled, it appends two curated statements after
the logs table's other DDL:

```sql
CREATE TABLE <db>.loki_label_catalog (LabelKey String, CardinalityState AggregateFunction(uniq, String))
ENGINE = AggregatingMergeTree ORDER BY (LabelKey)

CREATE MATERIALIZED VIEW <db>.loki_label_catalog_mv REFRESH EVERY 5 MINUTE
TO <db>.loki_label_catalog AS
SELECT LabelKey, uniqState(LabelValue) AS CardinalityState
FROM <db>.otel_logs
ARRAY JOIN mapKeys(ResourceAttributes) AS LabelKey, mapValues(ResourceAttributes) AS LabelValue
WHERE Timestamp >= now() - toIntervalHour(24) AND LabelValue != ''
GROUP BY LabelKey
```

Every five minutes the view re-aggregates the **trailing 24 hours** of
`otel_logs` (a bounded window, so the refresh's own scan cost stays
predictable regardless of table retention) and, on success, **atomically
swaps** the result into `loki_label_catalog` — ClickHouse's own refreshable
materialized-view mechanism, not a cerberus-built one. A refresh that
errors (a transient ClickHouse restart, a schema hiccup) leaves the target
holding whatever the LAST successful swap produced; it never serves a
partial or empty result. This was verified against a real ClickHouse
server, not assumed from the upstream design doc — see
`internal/schema/ddl.TestLokiLabelCatalog_RefreshAndFailureMode`, which
renames the source table away mid-run to force a real failure and confirms
the catalog table's data is byte-for-byte unchanged afterward, then restores
the source and confirms the next refresh picks back up normally.

**Eligibility is deliberately narrow.** `/detected_labels` (and its sibling
`/detected_fields`, unchanged by this feature — see below) accept a LogQL
stream selector, and Grafana Logs Drilldown's per-service views pass one;
the catalog above is unkeyed by stream, so it can only answer a
SELECTOR-LESS request (an empty `query` param, or one that parses to zero
matchers, e.g. `{}`) — exactly the datasource-open-probe shape. Any request
carrying a real selector stays on the existing per-request `GROUP BY` path
unconditionally — that path is untouched and permanent, not a transitional
shim; nothing about it changes whether this feature is on or off. A
catalog-eligible request that finds the table not yet provisioned, or not
yet successfully refreshed since creation (an empty snapshot), degrades to
the same fallback path rather than erroring.

**`/detected_fields` is not served from this catalog** and is unchanged by this
feature — see [`operations.background.md`](operations.background.md) for why,
and for the catalog's measured before/after cost.

**Cardinality numbers diverge from the peek-based path by design.** Every
OTHER estimate `/detected_labels` and `/detected_fields` emit is
deliberately matched to upstream Loki's own peek-based HyperLogLog sketches
(same library, same sampling shape) so the compat harness diffs clean
against a reference Loki. The catalog computes a full-window server-side
`uniq` aggregate over 24h of real data instead — a different computation
over a different (larger, unsampled) window — so its numbers do NOT
reproduce the peek path's bit-for-bit, and are not expected to. The compat
harness only ever exercises selector-bearing requests (matching real Loki
usage), which always stay on the peek path regardless of this feature's
state, so the divergence never surfaces there.

`system.view_refreshes`' live status for this view is surfaced on `GET
/info` under `lokiCatalogViewRefresh` — `status`, `exception`,
`lastSuccessTime`, `lastRefreshTime`, `retry`, reported verbatim with no
cerberus-side healthy/unhealthy verdict layered on. Note that
`system.view_refreshes` carries no "last refresh result" enum and no
refresh-count column (verified live against a 25.9 server) — a failed
refresh reads as a non-empty `exception` plus `lastRefreshTime` having
advanced past `lastSuccessTime`, not a distinct status value.

### Tempo tag catalog (tag / tag-value endpoints, event and link scopes)

`GET /api/v2/search/tags` and `GET /api/search/tag/{name}/values` normally
answer every request with a live scan of the traces table's attribute
families — a full `arrayJoin(mapKeys(...))` explosion (or, for the two
Nested event/link families, an `arrayFlatten(arrayMap(...))` fan-out on top
of that) per Grafana Explore keystroke, since Tempo's tag/tag-value
autocomplete fires as the user types a TraceQL query.

Auto-create can install a **refreshable materialized view**, the Tempo
sibling of the Loki label-cardinality catalog above, gated behind
`CERBERUS_CH_OPTIMIZATIONS=tempo_tag_catalog_mv` (server `>= 24.10`, the
same refreshable-materialized-view floor `loki_catalog_mv` uses; see
`docs/clickhouse-optimizations.md`'s `tempo_tag_catalog_mv` entry). Enabled,
it appends two curated statements after the traces table's other DDL:

```sql
CREATE TABLE <db>.tempo_tag_catalog (Scope String, TagKey String, TopValuesState AggregateFunction(topK(50), String))
ENGINE = AggregatingMergeTree ORDER BY (Scope, TagKey)

CREATE MATERIALIZED VIEW <db>.tempo_tag_catalog_mv REFRESH EVERY 5 MINUTE
TO <db>.tempo_tag_catalog AS
SELECT Scope, TagKey, topKState(50)(TagValue) AS TopValuesState
FROM (
    SELECT 'resource' AS Scope, k AS TagKey, v AS TagValue FROM <db>.otel_traces
    ARRAY JOIN mapKeys(ResourceAttributes) AS k, mapValues(ResourceAttributes) AS v
    WHERE Timestamp >= now() - toIntervalHour(1) AND v != ''
    UNION ALL
    SELECT 'span' AS Scope, k AS TagKey, v AS TagValue FROM <db>.otel_traces
    ARRAY JOIN mapKeys(SpanAttributes) AS k, mapValues(SpanAttributes) AS v
    WHERE Timestamp >= now() - toIntervalHour(1) AND v != ''
    UNION ALL
    SELECT 'event' AS Scope, k AS TagKey, v AS TagValue FROM <db>.otel_traces
    ARRAY JOIN arrayFlatten(arrayMap(m -> mapKeys(m), Events.Attributes)) AS k,
               arrayFlatten(arrayMap(m -> mapValues(m), Events.Attributes)) AS v
    WHERE Timestamp >= now() - toIntervalHour(1) AND v != ''
    UNION ALL
    SELECT 'link' AS Scope, k AS TagKey, v AS TagValue FROM <db>.otel_traces
    ARRAY JOIN arrayFlatten(arrayMap(m -> mapKeys(m), Links.Attributes)) AS k,
               arrayFlatten(arrayMap(m -> mapValues(m), Links.Attributes)) AS v
    WHERE Timestamp >= now() - toIntervalHour(1) AND v != ''
)
GROUP BY Scope, TagKey
```

Every five minutes the view re-aggregates the **trailing 1 hour** of
`otel_traces` — deliberately narrower than the Loki catalog's 24h window,
because it is sized to match `internal/api/tempo.DefaultSearchLookback`
exactly: the same window the live path already defaults a windowless
discovery request to. A catalog hit and a catalog-miss fallback therefore
describe the SAME trailing window rather than two different ones.

`/search/tags` and `/search/tag/{name}/values` serve from the catalog only
for a **windowless request** (no `start`/`end` at all — the true
datasource-open-probe shape, stricter than the Loki catalog's own
selector-less-only rule because this catalog answers with an actual key/value
LIST rather than a cardinality count, so a window mismatch would silently
omit real entries rather than merely reporting an approximate count), with
**no `q=<TraceQL>` narrowing filter**, and, for `/search/tags`, only for the
`resource`/`span`/`event`/`link`/unscoped `?scope=` values — `?scope=none`
additionally requires the schema to carry no instrumentation-scope column
(`schema.Traces.ScopeAttributesColumn == ""`, true of every default-schema
deployment), since the catalog cannot answer that one bucket and a
catalog-served "none" must not silently omit it. Every other shape — a real
window, a `q=` filter, or `instrumentation`/`intrinsic`/`trace` scope —
stays on the existing live scan unconditionally; that path is untouched and
permanent, not a transitional shim.

Each key's top values carry a bounded top-50 sample (`topKState`/
`topKMerge`, a Space-Saving sketch) rather than the exhaustive value set the
live scan returns — the catalog trades exhaustiveness for a bounded per-key
state, the same kind of documented divergence the Loki catalog's
cardinality numbers accept.

See [`operations.background.md`](operations.background.md) for how the
filtered-lookup guarantee was verified, why the event and link scopes are in
scope while instrumentation scope and service-name keying are not, and the
measured before/after and refresh costs.

`system.view_refreshes`' live status for this view is surfaced on `GET
/info` under `tempoTagCatalogViewRefresh`, the exact same shape and posture
`lokiCatalogViewRefresh` reports for its sibling.

### Curated column compression codecs

Auto-create also installs two curated `MODIFY COLUMN` codec ALTERs, retuning
the upstream OTel-CH exporter template's own compression codec choice on two
columns benchmarked against real production-shaped data:

```sql
ALTER TABLE <db>.otel_logs   MODIFY COLUMN IF EXISTS Body     CODEC(ZSTD(3))
ALTER TABLE <db>.otel_traces MODIFY COLUMN IF EXISTS Duration CODEC(GCD, ZSTD(1))
```

Unlike `ADD PROJECTION` / `ADD INDEX` / `ADD STATISTICS` above, `MODIFY
COLUMN` has no `IF NOT EXISTS`-shaped guard — only `IF EXISTS`, which is a
no-op on an absent column (e.g. a signal not yet auto-created), not on an
unchanged one. Re-running the identical statement is still safe to do on
every boot: ClickHouse compares the declared codec against the column's
current one and only schedules work when they actually differ, so applying
this repeatedly never re-triggers a conversion once the codec has converged
— verified directly against a live server (both a 24.8 container and
the auto-create integration test's 25.9 container): re-issuing the same
`MODIFY COLUMN ... CODEC(...)` statement twice in a row produces no error
and no additional mutation.

The two codecs above are the two that survived measurement against real
production-shaped data; every other candidate the proposing issues named
measured worse and is not adopted, so those columns keep their upstream codecs
unchanged. See [`operations.background.md`](operations.background.md) for the
full benchmark record.

All codecs used above are supported at ClickHouse >= 22.9, well under the
minimum supported ClickHouse version ([Supported ClickHouse versions](#supported-clickhouse-versions)), so — like `ADD PROJECTION`
/ `ADD INDEX` above, and unlike `ADD STATISTICS`'s chopt-gated
`column_statistics` feature — this registry renders **unconditionally**: no
config flag, no chopt feature gate.

A codec change is metadata-only for **new parts only**; existing parts keep
their prior codec until a background merge (or an operator-run `OPTIMIZE
... FINAL`) rewrites them.

#### One-time `OPTIMIZE ... FINAL` back-fill

Unlike the projection / index / statistics ALTERs above, ClickHouse has no
dedicated `MATERIALIZE`-style mutation for a codec change — the general
mechanism is a full part rewrite:

```sql
OPTIMIZE TABLE <db>.otel_logs   FINAL;
OPTIMIZE TABLE <db>.otel_traces FINAL;
```

**Cost / caveat.** Unlike `MATERIALIZE PROJECTION` / `MATERIALIZE INDEX` /
`MATERIALIZE STATISTICS`, which each touch only their own narrow slice of a
part, `OPTIMIZE ... FINAL` reads and rewrites the **entire table**, not just
the recoded column — budget accordingly on a large table, and prefer letting
normal background merges converge new codecs onto old parts over time rather
than forcing an immediate rewrite unless the storage win is needed sooner.

### Operator-opt-in column-level TTL on heavy payload columns

Retention is otherwise all-or-nothing per signal: a row-level TTL DELETE
drops the whole row once it ages out, so keeping N days of queryable log
aggregates means storing N days of full `Body` text (and, on traces, the
`Events` / `Links` Nested blocks' own attribute payload) even though the
row's other columns — severity, attributes, materialized k8s columns, trace
correlation — are a fraction of the size. `CERBERUS_SCHEMA_LOGS_BODY_TTL`
and `CERBERUS_SCHEMA_TRACES_EVENTS_LINKS_TTL` (`SchemaProvisioning`, both
`0` = off by default, the same opt-in posture as
`CERBERUS_SCHEMA_DELTA_PREFIX_ENABLED`) install a COLUMN-level TTL on just
the heaviest column(s) instead:

```sql
ALTER TABLE <db>.otel_logs   MODIFY COLUMN IF EXISTS Body                String TTL toDateTime(Timestamp) + toIntervalDay(7)
ALTER TABLE <db>.otel_traces MODIFY COLUMN IF EXISTS `Events.Attributes` Array(Map(LowCardinality(String), String)) TTL toDateTime(Timestamp) + toIntervalDay(7)
ALTER TABLE <db>.otel_traces MODIFY COLUMN IF EXISTS `Links.Attributes`  Array(Map(LowCardinality(String), String)) TTL toDateTime(Timestamp) + toIntervalDay(7)
```

The row survives at the signal's own row-level TTL (`CERBERUS_SCHEMA_TTL_LOGS`
/ `_TRACES`, or the global `CERBERUS_SCHEMA_TTL`) while the targeted column
empties earlier — a retention shape neither a row TTL nor storage tiering can
express. `internal/schema/ddl.Config.Validate` rejects a column TTL that is
not strictly shorter than the effective row TTL (the "accepted but inert"
shape every other TTL/tiering check in this document already guards).

Unlike `ADD PROJECTION` / `ADD INDEX` / `ADD STATISTICS`, `MODIFY COLUMN` has
no `IF NOT EXISTS`-shaped guard — only `IF EXISTS` (a no-op on an absent
column, not an unchanged one) — the same idempotency contract the codec
ALTERs above rely on: ClickHouse only schedules work when the declared TTL
clause actually differs, so re-applying it on every boot never re-triggers a
conversion once converged.

A `MODIFY COLUMN ... TTL` on `Body` leaves `idx_lower_body` (and
`idx_body_text`) completely unchanged. A Nested subcolumn TTL turns an expired
span's `Events.Attributes` / `Links.Attributes` into arrays of empty maps of
the same length (`[{}, {}]`), while the sibling subcolumns (`Events.Name`,
`Events.Timestamp`, `Links.TraceId`, `Links.SpanId`, `Links.TraceState`) keep
the row's own full retention. See
[`operations.background.md`](operations.background.md) for the verification
behind both.

`CERBERUS_SCHEMA_TRACES_EVENTS_LINKS_TTL` requires every ClickHouse server the
schema lands on to carry the Nested column TTL fix (ClickHouse#129438):
26.3.72.6+, 26.8.48.11+, 26.9.40.9+, 26.10.12.13+, 26.11.2.4+, or any 26.12+
build. On an older server the column TTL empties the Nested block's shared
array sizes in a Wide part whenever it fires — when it is materialized
(`ALTER TABLE ... MATERIALIZE TTL`, including the one the TTL ALTER itself
schedules under `materialize_ttl_after_modify`), on a background merge once
spans have expired, and on the insert of a span that is already expired on
arrival. The expired spans lose their other `Events.*` / `Links.*`
subcolumns, live spans can read elements shifted in from them, and the part
can become **unreadable**: every query that reads `Events.Attributes` or
`Links.Attributes` from it fails with `CANNOT_READ_ALL_DATA` ("Cannot read all
array values"), and a later mutation on it aborts with the same error.

Cerberus judges the build of every server its ClickHouse fleet probe reaches:
each `CERBERUS_CH_ADDRS` entry and every replica of `CERBERUS_SCHEMA_CLUSTER`.
For a Replicated database (`CERBERUS_SCHEMA_DATABASE_REPLICATED`) with no
cluster set, this check alone also reads the database's own replicas, through
`clusterAllReplicas('<db>', system.one)`. Beyond its grants on the database,
the cerberus user needs, on every ClickHouse line:

```sql
GRANT REMOTE ON *.* TO <cerberus user>;
```

and on ClickHouse 26.3 and later also:

```sql
GRANT SHOW COLUMNS ON system.one TO <cerberus user>;
```

`SELECT ON system.one` covers the second as well, and both statements are
accepted on older lines, so granting both works everywhere. Without them the
read fails with `ACCESS_DENIED` (code 497), the replicas' builds count as not
read, and cerberus logs a warning naming the grants, once per distinct
failure. From 25.9 on the error names the missing grant `READ ON REMOTE`,
which `GRANT REMOTE ON *.*` gives. The check runs only when the knob is
non-zero or the traces table carries the column TTL; with the knob at `0` and
no TTL on the table it reads nothing and has no effect on readiness.

With `CERBERUS_AUTO_CREATE_SCHEMA`, when any of those servers lacks the fix,
or their builds have not all been read:

- the schema apply removes any column TTL on `Events.Attributes` /
  `Links.Attributes`, whatever the knob says, and logs a warning naming each
  column it removed. It reads and alters the table that holds the columns —
  `otel_traces`, or `otel_traces_local` on every shard under
  `CERBERUS_CH_DATA_SHARDS` > 1 — with the same `ON CLUSTER` as the
  rest of the schema;
- a non-zero value is refused. The schema apply skips the traces schema and
  still applies the metrics and logs schemas, and cerberus stays not ready,
  retrying on every apply. When a reached server lacks the fix, startup fails
  in the requirements check; when the probe has not read every server yet, the
  check warns and a later apply proceeds once a re-probe reads them all.
  Upgrade ClickHouse, or set the TTL to `0`.

With the knob non-zero, every server must be read on every apply. One server
down — a Replicated database's replica during a rolling restart, with no
cluster set, or any replica of `CERBERUS_SCHEMA_CLUSTER` — leaves the builds
not read, so the apply refuses the traces schema and cerberus stays not ready
until that server answers again. Configuring the cluster does not avoid this,
because the fleet probe then needs every replica of it. To serve through such
an outage, set `CERBERUS_SCHEMA_TRACES_EVENTS_LINKS_TTL` to `0`: the apply
removes the TTL and stops judging the fleet.

A pass that misses a server on a fleet that does carry the fix still
removes the TTL. The next apply on a fully read fleet puts it back, and
putting a column TTL back schedules a `MATERIALIZE TTL` mutation over the
whole traces table (`materialize_ttl_after_modify`, on by default). That
mutation rewrites `Events.Attributes` / `Links.Attributes` in every part. An
apply whose TTL is already in place schedules no mutation.

Removing the TTL stops further damage. It does not recover the spans the TTL
already emptied, and it does not repair an unreadable part. Without
`CERBERUS_AUTO_CREATE_SCHEMA`, remove the TTL by hand on a pre-fix server.
On a single server:

```sql
ALTER TABLE <db>.otel_traces MODIFY COLUMN `Events.Attributes` REMOVE TTL;
ALTER TABLE <db>.otel_traces MODIFY COLUMN `Links.Attributes`  REMOVE TTL;
```

On a cluster, add `ON CLUSTER <cluster>` after the table name, unless the
database uses the Replicated engine, which replicates the `ALTER` itself and
rejects `ON CLUSTER`. Under `CERBERUS_CH_DATA_SHARDS` > 1 the TTL is on
the per-shard local table, so alter `<db>.otel_traces_local` on every shard;
the `otel_traces` Distributed wrapper carries no column TTL.

The operator advisory, tsouza/cerberus#4550, carries the query that checks a
traces table for the TTL.

`ttl_only_drop_parts=1` (set on every auto-created table) governs only the
table's own row-level DELETE TTL — whether ClickHouse may drop a whole part
without rewriting it — and does **not** block a column TTL, confirmed
directly: a column TTL materializes via a normal background merge or
mutation on a table carrying that setting exactly as it would without it.

#### Materializing a column TTL on existing parts

A column TTL is metadata-only for **new parts**; existing parts keep their
current values until a background merge — or an operator-run **`ALTER TABLE
... MATERIALIZE TTL`** — rewrites them:

```sql
ALTER TABLE <db>.otel_logs   MATERIALIZE TTL;
ALTER TABLE <db>.otel_traces MATERIALIZE TTL;
```

**Use `MATERIALIZE TTL`, not `OPTIMIZE ... FINAL`, to force an immediate
back-fill of a column TTL.** This is the opposite of the codec back-fill
guidance above, and the difference is deliberate: `OPTIMIZE TABLE ... FINAL`
against a table where a data-skipping index depends on a column that ALSO
carries a column TTL (`idx_lower_body` + the `Body` TTL above is exactly
this shape) reliably raises a client-visible `Code: 10.
NOT_FOUND_COLUMN_IN_BLOCK` error on that server version — reproduced
independently of any cerberus-specific schema shape (a minimal two-column
table with the same index + TTL combination reproduces it) and independent
of whether the affected partition genuinely needs a merge. The underlying
data is unaffected — a plain `SELECT` still shows the correct post-TTL
values, and the equivalent `ALTER TABLE ... MATERIALIZE TTL` on the exact
same table completes cleanly with no error — so this is a rough edge in how
`OPTIMIZE ... FINAL` reports itself on this specific index+TTL combination,
not a data-correctness bug, but it makes `OPTIMIZE ... FINAL` the wrong tool
here: `MATERIALIZE TTL` is both the semantically correct statement (it
targets exactly the TTL rules, not a general part rewrite) and the one that
does not carry this error.

**`MATERIALIZE TTL` is asynchronous by default** — like every ALTER-driven
mutation, it queues the rewrite and returns as soon as the mutation is
queued, not once it is applied. A query issued immediately afterward can
still see the pre-TTL data; poll `system.mutations` (`is_done`) or, for a
script that needs the rewrite to have actually happened before it
continues, add `SETTINGS mutations_sync = 1` to block until the local
replica's mutation completes:

```sql
ALTER TABLE <db>.otel_logs MATERIALIZE TTL SETTINGS mutations_sync = 1;
```

#### LogQL query-parity tradeoff (`Body` TTL only)

A LogQL `|=` / `!=` / `|~` / `!~` line filter and `line_format` both read
`Body` directly; `bytes_over_time` sums its byte length. Over a query window
that crosses the `Body` TTL boundary, cerberus's results silently diverge
from an equal-retention real Loki: a line filter matches nothing against an
aged-out row's now-empty `Body`, `line_format` renders against an empty
string, and `bytes_over_time` changes value — because the row and its labels
still exist (unlike real Loki, where the row itself would still carry the
full line at the same retention). `/loki/api/v1/query` and `/query_range`
surface this explicitly rather than silently: both stamp
`X-Cerberus-Body-TTL-Window` on any response whose requested window's start
is at or before `now - CERBERUS_SCHEMA_LOGS_BODY_TTL` (`internal/api/loki`'s
`bodyTTLBoundaryCrossed`), regardless of whether the query actually uses a
line filter — the header costs nothing on a deployment that leaves
`CERBERUS_SCHEMA_LOGS_BODY_TTL` at its default `0` (off).

### Text index on logs Body + LogQL line-filter prefilter

The logs table's `idx_lower_body` skip index over `lower(Body)` shipped as a
`tokenbf_v1(32768, 3, 0)` bloom filter — but cerberus's LogQL line filters
(`|=` / `!=` / `|~` / `!~`) emit `position(Body, ?) > 0` / `match(Body, ?)`
against the case-sensitive `Body` column directly, a predicate shape
`tokenbf_v1` never matches. The most expensive LogQL predicate class (a
substring or regex filter over the log line itself) has always full-scanned
Body, even on a deployment that already pays to maintain `idx_lower_body`.

Two independent, opt-in `CERBERUS_CH_OPTIMIZATIONS` features fix this:

#### The `full_text_index` DDL feature (server >= 26.2)

`enable_full_text_index` — the setting gating ClickHouse's own acceptance of
`TYPE text(...)` — flips from default-OFF to default-ON at ClickHouse 26.2
(confirmed live: `SELECT value FROM system.settings WHERE name =
'enable_full_text_index'` reports `0` on a 26.1.12 server and `1` on 26.2.19),
the GA floor this feature gates on. Enabled, a **freshly created** logs table
gets `idx_lower_body` as `TYPE text(tokenizer = 'splitByNonAlpha')` instead of
`tokenbf_v1` — the upstream OTel-CH exporter template's own
`HasFullTextSearch` branch already carries this shape; the feature only
decides which branch a boot renders. An **existing** table (already carrying
the tokenbf branch from an earlier boot) instead gets an ADDITIVE,
separately-named index:

```sql
ALTER TABLE <db>.otel_logs ADD INDEX IF NOT EXISTS idx_body_text lower(Body) TYPE text(tokenizer = 'splitByNonAlpha') GRANULARITY 100000000
```

The additive index carries a second name rather than swapping `idx_lower_body`'s
type in place, and its `GRANULARITY 100000000` reproduces ClickHouse's own
implicit default for a `text` index. See
[`operations.background.md`](operations.background.md) for why.

**Retiring the now-redundant legacy `idx_lower_body` tokenbf index on an
upgraded existing table is out of scope of THIS feature's own render-time DDL
apply** — dropping an index a running deployment's queries may still be
planning against is a real production-cluster decision no boot-time DDL
apply should take unilaterally. `cerberus schema retire-idx-lower-body`
(cerberus issue #2839) is the dedicated, operator-run follow-up; see
"Retiring the legacy `idx_lower_body` tokenbf index" below for the runbook
and the live measurement establishing it is safe.

##### One-time `MATERIALIZE INDEX` back-fill runbook

`ADD INDEX` is metadata-only for NEW parts; existing parts need the one-time
materialize to benefit retroactively:

```sql
ALTER TABLE <db>.otel_logs MATERIALIZE INDEX idx_body_text;
```

(On a freshly created table the index is `idx_lower_body` itself, already
the text type — no separate materialize needed for those parts.) Track
progress in `system.mutations`, same as every other index/projection/
statistics runbook above.

#### The `text_index_line_filter` query-time feature (server >= 26.4)

Independently of the DDL feature's own version floor,
`CERBERUS_CH_OPTIMIZATIONS` also carries `text_index_line_filter`, gating a
chsql emission rewrite, not any DDL statement. On a server `>= 26.4` — the
release introducing `use_text_index_like_evaluation_by_dictionary_scan`
(confirmed live: 0 rows from `SELECT name FROM system.settings WHERE name
ILIKE '%text_index_like%'` on a 26.2.19 server, 3 rows on 26.4.5) — a text
index can answer a `LIKE '%needle%'` predicate by dictionary scan instead of
a row-by-row match. cerberus's LogQL line-filter emitter uses this by
prepending an ANDed per-token strict-superset prefilter ahead of the
UNCHANGED row predicate:

```sql
-- |= "connection reset by peer" becomes:
(lower(Body) LIKE '%connection%' AND lower(Body) LIKE '%reset%' AND lower(Body) LIKE '%peer%'
 AND (position(Body, 'connection reset by peer') > 0))
```

Each conjunct is a necessary (never sufficient) condition for the original
literal to be a substring of `Body` — a strict superset the granule-pruning
index can use to eliminate ranges the row predicate would have rejected
anyway, never one that admits a false positive past the always-kept row
predicate. `by` is dropped (below the 4-rune minimum useful token length —
see `internal/chsql`'s `textIndexLikeMinTokenLength`), and every token is
lowered ASCII-only (matching ClickHouse's own `lower()`, not the Unicode-aware
`lowerUTF8()` idx_lower_body does NOT use) and LIKE-escaped (`\`, `%`, `_`)
before embedding.

**Scope boundary — negated and regex filters:**

- `!=` / `!~` (negated) are passed through byte-identical: a superset
  prefilter has no sound dual for a "must NOT contain" predicate.
- `|~` (regex, non-negated) is rewritten ONLY when the pattern round-trips
  through Go's `regexp/syntax` (RE2 — the same engine ClickHouse's `match()`
  runs) as a single `OpLiteral` — a regex only in name, with no
  metacharacters. Any other regex shape (alternation, anchors, character
  classes, quantifiers) renders exactly as without the feature; this package does
  not compile partial RE2 semantics into index predicates.

**Independent of `full_text_index`, but inert without it**: the floors are
strictly ordered (26.4 > 26.2), so a server can satisfy one without the
other, and the rewrite is a harmless (if pointless) no-op on any table that
carries no text index at all — every LIKE conjunct just evaluates against
the same unindexed `lower(Body)` scan the row predicate already pays for.
The legacy `idx_lower_body` tokenbf_v1 index cannot prune that conjunct
shape either — see
[`operations.background.md`](operations.background.md#why-the-text-index-takes-a-second-name-instead-of-an-in-place-type-swap)
for the live 26.6 measurement behind both statements, and "Retiring the
legacy `idx_lower_body` tokenbf index" immediately below for what to do
with the old index.

##### Retiring the legacy `idx_lower_body` tokenbf index

`idx_lower_body` is dead weight on an upgraded deployment: it prunes nothing for
the `lower(Body) LIKE '%needle%'` shape the line-filter prefilter emits, while
`idx_body_text` alone accounts for the full pruning benefit — real write-path
bloom-filter maintenance on every insert and merge, for zero read-path benefit.
See [`operations.background.md`](operations.background.md) for the live
measurement establishing that.

**Runbook** — `cerberus schema retire-idx-lower-body` (chsql's
`AlterTableDropIndex` Frag, `internal/schema/ddl.DropLegacyBodyTokenBFIndexSQL`)
renders/executes:

```sql
ALTER TABLE <db>.otel_logs DROP INDEX IF EXISTS idx_lower_body;
```

Preview it first with `--dry-run`. Like every other schema-mutation verb in
this section (`delta-prefix-backfill`, `downsample-tier-rebuild`, and the
`full_text_index` DDL feature's own `ADD INDEX` above), this is an
operator-run, one-time ALTER — **not** something cerberus applies
automatically at boot: dropping an index a running deployment's own queries
might still be planning against (for a predicate shape this measurement did
not probe) is a real production-cluster decision, never one a render-time
DDL apply should make unilaterally. Run it only once `idx_body_text` has
been live and `MATERIALIZE`'d (see the back-fill runbook above) for a
confidence period on this deployment. `DROP INDEX` is metadata-only —
ClickHouse discards the index's on-disk bloom-filter blocks for every part
in the background; there is no equivalent of `MATERIALIZE INDEX` for a drop.
Re-adding `idx_lower_body` later (there is no reason to, but if an operator
ever needs the tokenbf_v1 shape back for some OTHER predicate) needs a full
`ADD INDEX` + `MATERIALIZE INDEX` re-backfill, since the drop discards the
existing granule data.

Three further ClickHouse 26.6-26.8 text-index levers — `multiSearchAny` inside
the skip-index analyzer, `use_text_index_postings_cache`, and
`text_index_posting_list_apply_mode=lazy` — were each probed against real
servers and produce no realized win; none is stamped and none is a `chopt`
feature. See [`operations.background.md`](operations.background.md) for the
evidence.

### DELTA-prefix aggregate table + backfill (exact, retention-independent reconstruction)

Auto-create can also provision an **opt-in, cerberus-owned** table + materialized
view backing exact, retention-independent DELTA-temporality prefix
reconstruction — the mechanism `rate()`/`increase()`'s counter-reset /
extrapolation-boundary correction needs for a DELTA-temporality OTel Sum
counter (see `Config.DeltaPrefixLookback`'s doc comment for the mechanism this
supplements). Unlike the metadata projections and the skip index above, no
upstream template backs this table — it never appears unless the operator
opts in, and it is entirely additive.

**Query answering CAN read from this table**, gated behind a separate,
later opt-in from provisioning: `Config.DeltaPrefixReadEnabled`
(`CERBERUS_DELTA_PREFIX_READ_ENABLED`, default `false`). Provisioning the
table (`CERBERUS_SCHEMA_DELTA_PREFIX_ENABLED`) only says the table + MV
exist; it says nothing about whether their one-time backfill (below) has run
and been verified. Reusing one flag for both would flip the read path live
mid-backfill and silently under-count every long-lived DELTA counter's
boundary correction — the exact bug this whole mechanism exists to fix,
reintroduced by the fix itself — so the two are independent knobs by design.
Set `CERBERUS_DELTA_PREFIX_READ_ENABLED=true` only after `delta-prefix-verify`
(below) passes clean. Until then — or for a deployment that never intends to
backfill — `Config.DeltaPrefixLookback`'s bounded approximation remains
cerberus's only DELTA-prefix mechanism, unchanged.

**Provisioning** needs *two* independent flags, both default `false`:
`CERBERUS_AUTO_CREATE_SCHEMA=true` (as for every other auto-created table) AND
`CERBERUS_SCHEMA_DELTA_PREFIX_ENABLED=true`. The table is an opt-in
derived tier with its own storage and write-amplification cost, so a
deployment that already has schema auto-create on for the five upstream
tables does **not** get this table for free — the operator opts in a second
time, explicitly.

```sql
CREATE TABLE IF NOT EXISTS <db>.otel_metrics_sum_delta_prefix
(
    MetricName          LowCardinality(String),
    Attributes           Map(LowCardinality(String), String),
    ResourceAttributes    Map(LowCardinality(String), String),
    ServiceName          LowCardinality(String),
    BucketStart          DateTime64(9),
    PartialSum           SimpleAggregateFunction(sum, Float64)
)
ENGINE = AggregatingMergeTree
ORDER BY (MetricName, BucketStart, Attributes, ResourceAttributes, ServiceName);

CREATE MATERIALIZED VIEW IF NOT EXISTS <db>.otel_metrics_sum_delta_prefix_mv
TO <db>.otel_metrics_sum_delta_prefix AS
SELECT MetricName, Attributes, ResourceAttributes, ServiceName,
       toStartOfDay(TimeUnix) AS BucketStart, sum(Value) AS PartialSum
FROM <db>.otel_metrics_sum
WHERE AggregationTemporality = 1
GROUP BY MetricName, Attributes, ResourceAttributes, ServiceName, BucketStart;
```

`BucketStart` sits right after `MetricName` in `ORDER BY` (not last) so a
date-bounded read prunes on the primary key instead of scanning every bucket
of every series for a metric. `SimpleAggregateFunction(sum, Float64)` on
`AggregatingMergeTree` is what makes a plain `sum(PartialSum)` read correct
regardless of how much background merging has happened — no `FINAL`, no
staleness window (unlike `ReplacingMergeTree`, which would need one). The
table's TTL and storage tiering follow the same `CERBERUS_SCHEMA_TTL_METRICS`
/ `_TIER_AFTER_METRICS` knobs as the five upstream metrics tables, keyed on
`BucketStart` — kept in lockstep with the base table's own retention on
purpose: a bucket TTL'd out of the aggregate table is only ever one the base
table has already dropped too.

#### One-time DELTA-prefix backfill runbook

**A `CREATE MATERIALIZED VIEW` does not retroactively process rows already in
the base table** — the MV only captures INSERTs from the moment it is created
onward. So immediately after provisioning, the aggregate table is correct for
*new* data but **empty for history**, and reading it as-is would silently
**under-count** every long-lived DELTA series (the exact bug the
DELTA-prefix aggregate table was built to eliminate) — worse than not having
the table at all. Two `cerberus
schema` subcommands cover the one-time catch-up, both opening a real
ClickHouse connection from the SAME `CERBERUS_*` / `cerberus.yaml`
configuration the server reads:

```sh
# 1. Record (or look up) the MV's own creation timestamp, e.g. from
#    system.tables.metadata_modification_time, or the wall-clock moment the
#    CREATE MATERIALIZED VIEW statement above ran. A real deployment is
#    almost always cut over mid-day, not at exactly midnight.

# 2. Backfill everything strictly before that exact timestamp.
cerberus schema delta-prefix-backfill --before 2026-08-20T14:32:10Z

# 3. Verify per-metric completeness before flipping the read-side flag.
cerberus schema delta-prefix-verify --before 2026-08-20T14:32:10Z
```

**The `--before` bound is security-review-grade — getting it wrong corrupts
data silently.** It MUST be the MV's own creation timestamp, exactly — not
rounded to a calendar day. Backfilling past it double-counts every row the
live MV already captured, inflating `PartialSum` for every bucket the two
overlap; backfilling with a bound *before* the true creation time
under-counts the gap between the two, just as silently. `delta-prefix-backfill`
and `delta-prefix-verify` both bound strictly by this exact instant, with no
day-rounding: an earlier revision rounded the bound down to its calendar day
(`toStartOfDay`) on the theory that this kept the aggregate table's own
day-granularity bucket from ever straddling "backfilled" and "MV-captured"
contributions — but `PartialSum` is a `SimpleAggregateFunction(sum, ...)`
column, so two partial contributions landing in the same bucket already merge
additively regardless of which writer produced them, and day-rounding instead
created a real gap: for a deployment cut over mid-day (the normal case), every
row between midnight and the MV's real creation instant was excluded from
BOTH the backfill (rounded-down bound skipped it) and the live MV (which
never fires for INSERTs older than its own creation) — a permanent, silent
under-count. Backfilling by the exact instant closes that gap: everything
strictly older than it is backfilled, and the live MV captures everything
from that instant onward, so the two windows meet exactly.

**Run this backfill AS SOON AS POSSIBLE after creating the table/MV — this
warning is as load-bearing as the `--before` bound above.** The DELTA-prefix
table shares its `TTL toDateTime(BucketStart) + <retention>` shape
(`CERBERUS_SCHEMA_TTL_METRICS`) with the base metrics tables — correct for
STEADY STATE, where both tables age out their oldest day together because
both are populated continuously, but not correct for this one-time backfill.
If an operator runs `delta-prefix-backfill` any time *after* the earliest
available historical day has already crossed its own `BucketStart +
<retention>` instant, the resulting `INSERT ... SELECT` writes rows for that
day that are **already past their own TTL the moment they land**. Because
this table is small and merges frequently, ClickHouse's routine background
TTL cleanup reaps those rows almost immediately — often within seconds to
minutes, well before an operator gets a chance to run `delta-prefix-verify`
and see a clean state. **This is unrecoverable**: no sequence of backfill
re-runs, with or without narrowing to just the affected day, with or without
dropping and recreating the table/MV, can bring that day back — the
constraint is the row's own age relative to "now", not anything about the
write path. Run the backfill (and `delta-prefix-verify` right after it)
*before* the earliest day in your history reaches that boundary; once it has
passed, that day's completeness is permanently gone, and both CLI verbs below
detect and report this case explicitly rather than leaving the operator to
diagnose an unexplained failure.

`delta-prefix-backfill` runs a single `INSERT INTO ... SELECT` — the same
`GROUP BY (MetricName, Attributes, ResourceAttributes, ServiceName,
toStartOfDay(TimeUnix))` shape the MV itself uses — filtered to
`AggregationTemporality = 1` (DELTA) and `TimeUnix` strictly before the
exact cutover instant. `--dry-run` prints the exact statement without
executing it, for review before a maintenance window. Cost is bounded to the
DELTA-temporality slice of the base table's history (empirically well under 1%
of real `otel_metrics_sum` rows — see `Config.DeltaPrefixLookback`'s doc
comment) plus one aggregate write per distinct `(MetricName, raw attribute
tuple, day)` — materially cheaper than the projection back-fill above despite
reading a wider column set. Before issuing that INSERT, it also checks — against
the base table, using the resolved `CERBERUS_SCHEMA_TTL_METRICS` retention —
whether any day within `--before`'s scope is already outside the target
table's own TTL as of right now (the unrecoverable case described above); if
so it prints a loud `WARNING` naming the affected day(s) after a successful
run rather than succeeding with zero signal. This is a warning, not an
error — the command still exits `0`, since the operator may already have
accepted the loss for those days or be intentionally re-running to pick up
the still-recoverable ones.

`delta-prefix-verify` compares the aggregate table's per-metric-name totals
(`sum(PartialSum)`, grouped by `MetricName` only) against the base table's own
DELTA-temporality totals (`sum(Value)` under an `AggregationTemporality = 1`
filter) and reports PASS/FAIL with a
`--tolerance`-bounded per-metric mismatch table (`--json` for the
machine-readable form). **Scope note:** this is a per-metric *completeness*
check — did every DELTA row make it into the aggregate table — not a
per-series *identity-alignment* check against cerberus's read-time computed
series key; see `internal/deltaprefix`'s package doc for the full boundary
and where that alignment property is actually proven (a structural
plan-equality test plus a chDB round-trip probe, both in the read-side
mechanism itself — see below). A clean `delta-prefix-verify` pass is the
required confirmation before an operator sets
`CERBERUS_SCHEMA_DELTA_PREFIX_ENABLED=true` **and**
`CERBERUS_DELTA_PREFIX_READ_ENABLED=true`. A deployment that never
backfills is not broken — it simply keeps running today's bounded
`CERBERUS_DELTA_PREFIX_LOOKBACK` approximation indefinitely, a legitimate
permanent choice for an operator who doesn't need exact boundary-correction
precision.

**The cutover day itself is outside the comparison, and the report says
so.** `--backfill`'s `--before` is an exact instant, but `BucketStart` is
calendar-day granularity, so the cutover day's single aggregate bucket holds
*both* the rows the backfill wrote (strictly before the instant) and every
row the live MV has captured since. The base table can only be filtered by
the instant. Bounding the two sides differently would compare a whole day
against a morning — every post-cutover write would read as a mismatch, and
on a deployment still taking DELTA traffic a clean PASS would be
unreachable no matter how complete the backfill was. Both reads are
therefore bounded strictly below the start of the cutover day, and the day
is named in its own `NOTE` rather than silently dropped. The cutover day is
`--before`'s calendar day in the timezone the sum table's timestamp column
type names, or the server's when it names none — the day the MV's
`toStartOfDay(TimeUnix)` buckets split at. It needs no sum
check: the backfill covers everything strictly older than the instant and
the MV covers everything from the instant onward, so the two windows meet
exactly — the property the exact-instant `--before` bound exists to
establish, argued above. A sum comparison could not check it in any case,
since both sides would be racing the same live inserts.

**A day already outside the target table's own retention is never reported
as a bare, unexplained mismatch.** `delta-prefix-verify` resolves the same
`CERBERUS_SCHEMA_TTL_METRICS` retention `delta-prefix-backfill` checks and,
for each day in its comparison window, detects whether that day's
`BucketStart + <retention>` has already elapsed as of the check's own run
time (the unrecoverable case described above). Any such day is EXCLUDED from
`AggregateTotals` / `BaseTotals` / the mismatch table — it can never be
turned into a PASS by any backfill re-run, so folding it into the same FAIL
as a genuine completeness gap would be indistinguishable from a real bug —
and instead surfaced as a separate, clearly labeled `NOTE` naming the
excluded day(s), auto-detected with no flag required (a real completeness
gap must never be silently hidden, so this is safe-by-default: it always
runs, and it is always visually distinct from the PASS/FAIL verdict above
it, in both the text and `--json` report forms).

#### Read-side mechanism and its measured PK-pruning cost

Once backfilled and verified, `CERBERUS_DELTA_PREFIX_READ_ENABLED=true`
switches `rate()`/`increase()`'s DELTA-prefix reconstruction to a two-term
read, replacing `CERBERUS_DELTA_PREFIX_LOOKBACK`'s bounded scalar scan:

1. `sum(PartialSum)` from the aggregate table, bounded to `BucketStart <
   toStartOfDay(<window start>)` — every full day strictly before the
   window's own day. Cost scales with day-count × a per-metric raw-tuple
   multiplicity (attribute key-sanitisation collisions, `Map`
   key-insertion-order variance across collector redeploys, dedicated-column
   overlay — see the series-identity note above), never with retained
   *sample* count.
2. `sum(Value)` from the base table, bounded to `[toStartOfDay(<window
   start>), <window start>]` — the current, still-open bucket's own
   contribution, at most one bucket width.

Both terms carry the same CUMULATIVE-only presence guard the
`CERBERUS_DELTA_PREFIX_LOOKBACK` scalar scan already carries: an
uncorrelated scalar subquery testing whether any row in the eval window is
genuinely DELTA-temporality. ClickHouse evaluates it once and, for the
overwhelmingly common case of a CUMULATIVE-only series, folds the whole
predicate to a constant `false` and skips both table reads entirely —
`rate()`/`increase()` over a CUMULATIVE counter never pays the cost below.
The cost this section measures applies only to a query the guard actually
lets through: a genuinely DELTA-temporality series in the eval window.

Both terms resolve to the same series through cerberus's ordinary
column-name GroupBy resolution — see `chplan.RangeWindow.DeltaPrefixAggregateInput`'s
doc — not a new join-key derivation.

**No PK-level pruning exists below `MetricName`**: this read's cost scales
with `date-range × metric-cardinality` regardless of dataset size, even for a
single-series `rate()`/`increase()` query, and belongs in capacity planning
for any deployment enabling `CERBERUS_DELTA_PREFIX_READ_ENABLED` against a
high-cardinality DELTA metric. See
[`operations.background.md`](operations.background.md) for why the
series-identity predicate cannot prune and for the measurement.

### Downsampled long-range tier (multi-bucket merge, Gauge `last_over_time`)

Auto-create can also provision an **opt-in, cerberus-owned** table fed by
**two independent materialized views**, folding raw samples into a persisted
`timeSeriesLastTwoSamples` aggregate state per 5-minute bucket
(`internal/schema/ddl`, table `otel_metrics_sum_downsample_tier`): one MV
from the Sum table (`otel_metrics_sum_downsample_tier_mv`, issue #2751,
feeding `irate()` / `idelta()` / `last_over_time()`), one from the Gauge
table (`otel_metrics_sum_downsample_tier_gauge_mv`, issue #2858, feeding
`last_over_time()` only — a gauge has no counter-reset semantics for
`irate()`/`idelta()`). Read back by `query_range` shapes whose window is a
positive integer multiple of the bucket (one bucket exactly, or several
merged via `timeSeriesLastTwoSamplesMerge` and re-filtered to the exact
window, per issue #2857). Unlike the DELTA-prefix table above, provisioning
and query routing share a **single** flag:
`CERBERUS_CH_OPTIMIZATIONS=downsample_tier` (a chopt feature, floor
ClickHouse >= 25.9, `AutoSelect=false` — never picked by `auto`). A
not-yet-backfilled or missing bucket degrades to an ABSENT series point at
query time, never a wrong value — see the scope note below — so this
mechanism does not need DELTA-prefix's separate, later `*_READ_ENABLED`
declaration.

The Gauge-sourced MV is skipped when `CERBERUS_SCHEMA_METRICS_GAUGE_TABLE`
is configured identically to the Sum table — in that configuration the
Sum-sourced MV already folds every row either name would otherwise read
twice. Because an UNSUFFIXED metric name is otherwise ambiguous between
Gauge and Sum (the same routing fan-out `/api/v1/series` etc. rely on to
find hostmetrics-style cumulative sums under bare names), `last_over_time()`
only routes a Gauge-table metric to the tier when its name resolves
UNAMBIGUOUSLY to Gauge alone — realistically, a deployment with no Sum table
configured at all. This mirrors the pre-existing restriction
`irate()`/`idelta()` already have for an unsuffixed COUNTER metric (only a
`_total`-suffixed name resolves unambiguously to Sum), applied symmetrically
rather than newly introduced.

**Hard scope boundary — `rate()` / `increase()` / `delta()` never route
here, and never will.** Retaining only the two newest raw samples per bucket
makes a counter reset between DISCARDED intra-bucket samples undetectable;
those three functions need every sample the bucket throws away to detect
such a reset, so routing them here would silently underestimate the true
increase by an unbounded amount. `irate()` / `idelta()` / `last_over_time()`
are exact functions of exactly the last one or two samples in their window —
precisely what the tier retains — so they are exact by construction over
this state; see `chopt.FeatureDownsampleTier`'s registry doc for the full
reasoning and the chDB probe that verified it against a real ClickHouse
instance.

**Resolution-aware routing.** A query only reads the tier when its
`query_range` grid is EXACTLY the tier's own bucket grid: `range == 5m`,
`step` a positive integer multiple of `5m`, and the grid's `start` landing on
a bucket boundary (absolute Unix-epoch alignment) — a 15-second-step query
never touches the 5-minute tier. A wider range (spanning multiple buckets) or
a step finer than the bucket falls straight through to the ordinary raw-scan
path, unchanged.

```sql
CREATE TABLE IF NOT EXISTS <db>.otel_metrics_sum_downsample_tier
(
    MetricName          LowCardinality(String),
    Attributes           Map(LowCardinality(String), String),
    ResourceAttributes    Map(LowCardinality(String), String),
    ServiceName          LowCardinality(String),
    BucketEnd            DateTime64(9),
    LastTwoSamples       AggregateFunction(timeSeriesLastTwoSamples, DateTime64(9), Float64),
    Temporality          SimpleAggregateFunction(any, Int32)
)
ENGINE = AggregatingMergeTree
ORDER BY (MetricName, BucketEnd, Attributes, ResourceAttributes, ServiceName);

CREATE MATERIALIZED VIEW IF NOT EXISTS <db>.otel_metrics_sum_downsample_tier_mv
TO <db>.otel_metrics_sum_downsample_tier AS
SELECT MetricName, Attributes, ResourceAttributes, ServiceName,
       toStartOfInterval(TimeUnix - toIntervalNanosecond(1), toIntervalSecond(300))
           + toIntervalSecond(300) AS BucketEnd,
       timeSeriesLastTwoSamplesState(TimeUnix, Value) AS LastTwoSamples,
       any(AggregationTemporality) AS Temporality
FROM <db>.otel_metrics_sum
WHERE bitAnd(Flags, 1) = 0
GROUP BY MetricName, Attributes, ResourceAttributes, ServiceName, BucketEnd;

CREATE MATERIALIZED VIEW IF NOT EXISTS <db>.otel_metrics_sum_downsample_tier_gauge_mv
TO <db>.otel_metrics_sum_downsample_tier AS
SELECT MetricName, Attributes, ResourceAttributes, ServiceName,
       toStartOfInterval(TimeUnix - toIntervalNanosecond(1), toIntervalSecond(300))
           + toIntervalSecond(300) AS BucketEnd,
       timeSeriesLastTwoSamplesState(TimeUnix, Value) AS LastTwoSamples,
       -1 AS Temporality
FROM <db>.otel_metrics_gauge
WHERE bitAnd(Flags, 1) = 0
GROUP BY MetricName, Attributes, ResourceAttributes, ServiceName, BucketEnd;
```

Both MVs, and every backfill / rebuild / verify statement below, skip a row
carrying the OTel `NoRecordedValue` data-point flag (`Flags` value `1`, bit
0): the collector's translation of a Prometheus stale marker, stored with an
empty `Value` of `0`. Such a row is not a sample, so the tier never folds it
— a range selection over the raw table drops it the same way. The filter
applies under the same condition the PromQL read path recognises stale
markers under: every metric table carries the `Flags` column, or is created
by the schema apply that creates the MVs (with the column). On a deployment
where an existing metric table lacks `Flags`, the MVs and the tier verbs
render no filter and fold every row as a sample, exactly as the read path
reads them.

The Gauge-sourced MV writes the fixed sentinel `-1` in place of a real
`AggregationTemporality` reading — a Gauge series carries no such column at
all. `-1` is chosen outside the OTLP `AggregationTemporality` wire enum's
valid `{0, 1, 2}` range so it can never be misread as a genuine reading; the
only reader of `Temporality` is `irate()` (`idelta()` and `last_over_time()`
ignore it), and `irate()`'s own eligibility already requires an unambiguous
Sum/Histogram-table resolution, so a sentinel-valued row from this MV is
never reachable from an `irate()` query in the first place — this is
verified empirically (a real ClickHouse engine, not just reasoned about)
against a manually-seeded sentinel row.

`BucketEnd` is a **ceiling**, not ClickHouse's native `toStartOfInterval`
floor: PromQL's range-vector window is half-open-left / closed-right
(`(anchor-range, anchor]`), so a raw sample landing exactly on a bucket
boundary must join the bucket ENDING at that instant, not the one starting
there — the `- toIntervalNanosecond(1)` epsilon trick reproduces that
half-open window exactly (verified empirically against a boundary-exact
sample on a real ClickHouse instance). This is what lets the read side look
up a single bucket row per eligible grid anchor with no cross-bucket merge.

`irate()`'s read branches on the carried `Temporality` column the same way
the raw fan-out does (`chsql.CounterOrDeltaPairDelta`): the reset-aware
`if(curr<prev, curr, curr-prev)` for a CUMULATIVE counter, but the raw
current sample alone for a DELTA-temporality one (each DELTA sample already
IS the increment since the prior export). `idelta()` never branches on
temporality, matching this codebase's raw fan-out `idelta()` path.

#### Backfill / rebuild / verify runbook

Three `cerberus schema` subcommands, mirroring the DELTA-prefix verbs'
shape:

```sh
cerberus schema downsample-tier-backfill --before 2026-08-20T14:32:10Z
cerberus schema downsample-tier-verify   --before 2026-08-20T14:32:10Z
```

`downsample-tier-backfill` is the SAME non-retroactive, exact-instant
`--before` bound `delta-prefix-backfill` uses, and the SAME
already-outside-retention-TTL detection (reported as a `WARNING`, not an
error) — checked and applied once PER configured source (Sum, and Gauge
unless it is configured identically to Sum), so `--before` must be the
LATER of the two MVs' own creation timestamps. `downsample-tier-verify` is a
per-metric **completeness** check — distinct `(MetricName, BucketEnd)`
counts, summed across every configured source, base tables vs. tier — not a
value-parity check like `delta-prefix-verify`'s sum comparison: this
mechanism has no aggregate total to parity-check against in the first
place, only samples to be present or absent.

```sh
cerberus schema downsample-tier-rebuild
```

`downsample-tier-rebuild` first replaces the tier MVs with their current
definition: `DROP VIEW IF EXISTS` for both tier MVs, then the `CREATE
MATERIALIZED VIEW` auto-create renders for the Sum-sourced MV, then the same
for the Gauge-sourced MV — only when Gauge and Sum are distinct tables; when
they are the same table the Gauge-sourced MV is dropped and not re-created.
The `Flags` filter in the re-created MVs follows the condition above,
resolved against the live tables before the first `DROP`. Auto-create issues `CREATE MATERIALIZED VIEW IF
NOT EXISTS`, which never alters an MV that already exists, so this verb is
the only path that brings a deployed MV to its current definition. It then
`TRUNCATE`s the tier table and re-populates it in full, from every
configured source's entire currently-retained history — no `--before` bound.

Run `cerberus schema downsample-tier-rebuild` once on a deployment whose
tier MVs were created without the `NoRecordedValue` exclusion shown above
(`SHOW CREATE TABLE <db>.otel_metrics_sum_downsample_tier_mv` has no
`bitAnd(Flags, 1) = 0`): it re-provisions both MVs and purges every bucket
state that folded a stale-marker row as a sample. Rows inserted into the
source tables between the `DROP VIEW` and the re-populating `INSERT ...
SELECT` are covered by the full re-populate. If a statement after the first
`DROP` fails, the command reports that the MVs may be dropped and the tier is
no longer fed; every statement is idempotent, so re-running
`cerberus schema downsample-tier-rebuild` recovers. A row both the re-created MV
and the re-populate fold counts once, because `timeSeriesLastTwoSamples`
keeps one sample per timestamp.

It is also the recovery path for a suspected stranded or
format-incompatible persisted state: `timeSeriesLastTwoSamples` is an
EXPERIMENTAL ClickHouse aggregate function, and a future ClickHouse upgrade
changing its on-disk state format could strand every already-written row.
An incremental `downsample-tier-backfill` cannot repair rows that are
already unreadable — `downsample-tier-rebuild` starts clean instead. All
three verbs accept `--dry-run` to print the statement(s) without executing
them: for rebuild, the MV `DROP`s and `CREATE`s in the order above and the
`TRUNCATE`; for backfill and rebuild, one `INSERT ... SELECT` per configured
source. A dry run connects to nothing, so it renders the `Flags` filter as
for metric tables that carry the column.

### Supported ClickHouse versions

The minimum supported ClickHouse version is **26.3**. The rule: the minimum is
the oldest LTS line upstream ClickHouse still supports, and moves with it.

A server older than 26.3 is unsupported. cerberus exits at startup when any
ClickHouse server its boot probe reads is older, with an error that names the
minimum, the version found and the server's address, before it changes any
schema. `CERBERUS_REQUIREMENTS_CHECK=false` turns the refusal into a warning,
along with the other startup requirements.

- A server that cannot be reached at startup, or whose version cannot be read,
  does not stop cerberus. If it then turns out to be older than 26.3, cerberus
  stays unready and `/readyz` says why.
- An older server that joins while cerberus runs stops nothing. cerberus logs a
  WARN per unsupported build (`clickhouse server is below the minimum supported
  version; …`, with `server_version`, `minimum_supported_version`, `nodes` and
  `addresses`), and counts such nodes on the gauge
  `cerberus_clickhouse_unsupported_nodes`
  ([Observability](observability.md#self-metrics)) and in `/info`
  `clickhouse.unsupportedNodes`
  ([Health](health.md#info--metadata-fingerprint)). The next restart refuses to
  start.

### Startup requirements preflight

`CERBERUS_REQUIREMENTS_CHECK` (**on by default**) runs a boot-time
requirements check immediately **after** the schema-create step. It
converts the classes of misconfiguration that would otherwise surface as
opaque query-time errors — or, for storage layout, as no error at all — into a
precise boot-time finding:

- **ClickHouse too old.** The connected server's `version()` is compared
  against the [minimum supported version](#supported-clickhouse-versions),
  **26.3**. A version below it (or an unparseable one) **fails startup
  fast** — a too-old server is a hard incompatibility that never self-heals.
- **Wrong-shape schema.** A configured table that **exists** but whose shape
  is wrong — a missing essential column, or an attribute-map column
  (`Attributes` / `ResourceAttributes` / `ScopeAttributes`) typed something
  other than `Map(String, String)` — **fails startup fast.** A wrong shape is
  a genuine misconfiguration, not a race, so failing fast is the honest
  signal. The check honours every `CERBERUS_SCHEMA_*` table rename — it
  validates the *active* shape.
  - **Exception: JSON-typed attribute maps on logs/traces.** Cerberus issue
    [#2777](https://github.com/tsouza/cerberus/issues/2777): when a **logs or
    traces** table's attribute-map column is typed ClickHouse's `JSON`
    instead (the upstream OTel exporter's `json:true` schema variant),
    startup **boots** rather than failing, with a **warning** logged naming
    the table/column.
    - **Logs**: per-key attribute lookups work against a JSON-typed
      column — stream-selector label matchers (`{app="foo"}`),
      `detected_level`, and any other bare `MapAccess`/`mapContains` read —
      and so do the full-map and metadata shapes
      ([#3063](https://github.com/tsouza/cerberus/issues/3063)):
      - **Full-map operations** — `withDetectedLevelAndColumns`'s
        `mapConcat`/`mapFilter` identity synthesis (runs on essentially
        every log-stream query), `structuredMetadataExpr`'s `mapFilter`
        over `LogAttributes`, every parser-stage label merge
        (`PipelineLabelsExpr`'s `mapConcat`/`mapApply` chain), and a bare
        attribute-map projection with no wrapping stage at all — all
        render correctly against a JSON-typed column via a bounded-depth
        reconstruction into a genuine `Map(String,String)`
        (`internal/chsql/attr_strategy_fullmap.go`). ClickHouse's JSON type
        has no per-row dynamic-path value extraction (verified empirically:
        `JSONExtractString`/`JSONExtract`/`getSubcolumn` against a JSON
        operand all reject a non-constant path), so the reconstruction
        round-trips through `toJSONString` + the fully-dynamic
        `JSONExtractKeysAndValuesRaw`, re-applied up to
        `maxJSONAttrFlattenDepth` (3) additional levels beyond the first —
        enough to fully flatten any OTel key of up to 4 dot segments (e.g.
        `k8s.container.status.last_terminated_reason`). A key nested
        deeper than that keeps its remaining structure as an **unparsed
        raw JSON substring** under its partial dotted key in the
        reconstructed map — present and non-empty, never silently dropped
        — rather than fully flattening; this bound has not been observed
        to bind on any real OTel semantic-convention key.
      - **Metadata/discovery endpoints and `/tail`** — `/labels`, `/series`,
        `/label/<name>/values`, `/detected_labels`, `/detected_fields` and
        the `/tail` poll build their SQL directly against
        `chsql.NewQuery()` rather than through `chplan`; each renders under
        the request's logs `SchemaStrategies`
        (`internal/api/loki/attr_strategy.go`), with `JSONAllPaths` for key
        discovery and the same bounded reconstruction for whole-map reads.
        `/patterns` never reads an attribute-map column.
      - **`json_type_escape_dots_in_keys` / mixed-history hazard** — see
        the dedicated callout below this list, shared verbatim with
        traces.
    - **Traces**: per-key attribute lookups and comparisons work against
      a JSON-typed column too — span/resource/scope attribute matchers
      (`{ span.foo = "bar" }`), numeric/duration comparisons
      (`{ span.http.status_code > 100 }`), and existence checks
      (`{ span.foo != nil }`) — and so do the response and discovery shapes
      ([#3065](https://github.com/tsouza/cerberus/issues/3065)):
      - **`/api/search`'s baseline response** — `canonicalSampleProjections`
        / `sampleProjectionsWithSelected` (`internal/api/tempo/handler.go`)
        merge `ResourceAttributes` with synthetic trace/span/parent-span-id
        keys on every response via `mapConcat`/`chplan.FnMapMerge`. Over a
        JSON-typed `ResourceAttributes` column that merge renders through the
        bounded-depth reconstruction `chsql` applies to every
        `FnMapMerge`/`FnMapKeys`/`FnMapValues` read, TraceQL's included.
      - **`compare()` and the metrics pipeline** — the spanset-metrics
        operator's well-known/generic attribute enumeration
        (`compareAttrPairsExpr`, `internal/traceql/metrics_compare.go`)
        builds its fan-out from the same `FnMapKeys`/`FnMapValues` shape.
        The `/api/metrics/query_range` and `/api/metrics/query` pipeline's
        `Engine.Lang` adapter (`metricsLang`,
        `internal/api/tempo/metrics_query_range.go`) reports the request's
        traces strategies (`EmitSchemaStrategies`) as `traceqlLang` does, and
        the exemplars statement each metrics response attaches renders under
        the same strategies.
      - **`/api/search/tags` / `/api/v2/search/tags` /
        `/api/search/tag/{name}/values`** — these discovery endpoints
        build their SQL directly against `chsql.NewQuery()` rather than
        through `chplan` — the same shape as Logs' metadata endpoints. Each
        renders under the request's traces `SchemaStrategies`
        (`internal/api/tempo/attr_strategy.go`), threaded onto every
        `chsql.QueryBuilder` it builds, reaching `chsql.Builder.MapAtString` /
        `Builder.MapContains` (the ad-hoc-query-builder equivalents of
        `chplan.MapAccess` / `FnMapContainsKey`) for per-key
        value/existence lookups, and `chsql.DistinctAttrKeys`'s
        `JSONAllPaths`-based rendering for key discovery.
      - **`json_type_escape_dots_in_keys` / mixed-history hazard** — see
        the dedicated callout below this list, shared verbatim with logs.
    - **`json_type_escape_dots_in_keys` / mixed-history hazard — the
      decision, shared by logs and traces (cerberus issues #3063 and
      #3065's identical point 3).** Every JSON rendering above (per-key
      and full-map alike) targets ClickHouse's **default** dot-nesting
      behaviour only: `{"http.status_code":"200"}` nests to a two-level
      path, addressed via the backtick-quoted compile-time token
      `` col.`http.status_code`.:String ``. A table whose ingestion path
      ever set `json_type_escape_dots_in_keys=1` (CH 25.8+,
      percent-encoded FLAT keys — `http.status_code` stored as the
      literal, unnested key `http%2Estatus_code`) reads back **NULL /
      missing** against every rendering this document describes, and a
      table that ingested under BOTH settings at different times (a
      config change, or a mixed exporter fleet) has the same logical key
      live under two different physical paths simultaneously — no
      boot-time `system.columns`-style schema check can rule this out; it
      would need a bounded content sample of `distinctJSONPaths(<col>)`,
      not just a type check. Cerberus's decision, made explicitly rather
      than left implicit: **ship this as a documented, loud limitation
      rather than add a boot-time refuse gate.** A refuse gate would need
      either a `system.settings` probe (which cannot see a *past*
      ingestion-time setting, only the server's *current* one — the
      mixed-history case specifically defeats it) or a new
      operator-facing acknowledgement config knob, and either way could
      only rule out the single-setting case, not the mixed-history one —
      so it would trade a straightforward, honest limitation for a
      partial, false sense of safety plus a new boot-time failure mode
      operators would have to learn. The startup warning this section
      documents already names the exception loudly at boot; that,
      together with this document, is the loud signal. An operator who
      knows their ingestion path ever set `json_type_escape_dots_in_keys=1`
      should not enable JSON-typed attribute columns without first
      re-verifying current ClickHouse behaviour empirically (a version
      bump may change what is and is not supported) and confirming their
      table's own ingestion history — cerberus cannot discover that
      history on their behalf. Any future work that actually detects or
      bridges the escape-dots encoding should update both this section
      and its logs/traces counterparts together, since the hazard and the
      underlying ClickHouse setting are identical for both signals.
    - Metrics attribute-map columns are **not** covered by this exception
      and stay `Map(String, String)`-only — they carry the metric's series
      identity, out of scope per the issue itself.
- **Metrics timestamp column type.** The metric tables' timestamp columns —
  `TimeUnix`, `StartTimeUnix` and the Nested `Exemplars.TimeUnix` — are read
  from `system.columns` and select how PromQL renders against them:
  - `DateTime64(9)`, with or without a time zone (nanosecond precision):
    timestamp functions read the columns directly.
  - `DateTime64(p)` with `p` below 9, or `DateTime`, each with or without a
    time zone (coarser precision; `DateTime` is the column type the
    exporter's metrics templates use from v0.157): timestamp functions read
    the columns through `toDateTime64(<column>, 9)`. Answers are exactly
    those the same samples give in a `DateTime64(9)` table.

  A time zone on a column changes nothing a query returns. The time zone
  the sum table's `TimeUnix` names is resolved as well: the DELTA-prefix
  view buckets that column by its calendar day in that zone, and the
  DELTA-prefix read splits its days in the same one. A type that is
  not a `DateTime` / `DateTime64` **fails startup fast** with a message
  naming the `table`, column and type. Metric tables whose timestamp columns
  mix the two precisions — some `DateTime64(9)`, others coarser — also
  **fail startup fast**: the message lists the columns of each precision and
  names `CERBERUS_SCHEMA_METRICS_TIMESTAMP_PRECISION`, which types only the
  tables cerberus creates and so must match the precision of the tables that
  already exist. A metric table absent at boot contributes nothing; when the
  boot probe takes the not-yet-provisioned path below, the background
  re-probe resolves the type — together with the logs and traces
  attribute-map strategies and every table's sort key — once the tables
  appear, before `/readyz` flips ready. Each request renders every statement
  it emits under the strategies in force when it entered the head (an HTTP
  route or a Tempo gRPC call); strategies a re-probe resolves reach the next
  request. The resolved precision is logged as `metrics_timestamp` on the
  `requirements check passed` line (or on `schema now provisioned`). With
  `CERBERUS_REQUIREMENTS_CHECK=false` nothing is probed, and the columns are
  rendered for `CERBERUS_SCHEMA_METRICS_TIMESTAMP_PRECISION`: `nanos` as
  `DateTime64(9)`, `seconds` through `toDateTime64(<column>, 9)`.
- **Absent (not-yet-provisioned) schema.** When the configured tables are
  **entirely absent** (`system.columns` reports zero rows for them), cerberus
  does **not** crash-loop — it **boots and waits**. This is the cerberus +
  otel-collector startup race: a drop-in gateway deployed alongside the
  ingestion pipeline that owns schema creation may legitimately start before
  any table exists. Cerberus boots, reports **NOT READY** on `/readyz` with a
  precise reason (`schema not yet provisioned: table otel_logs absent`), and
  **re-probes** on the same cadence as the auto-create retry. The moment an
  external writer (the collector, or cerberus' own `CERBERUS_AUTO_CREATE_SCHEMA`)
  provisions the schema, `/readyz` flips ready **without a restart**.
  `/healthz` (liveness) stays **200** throughout — only readiness gates.
- **Absent *configured* metric table.** The one exception to the tolerance
  above, and it turns on **who chose the name**. When a deployment sets
  `schema.metrics.gaugeTable` / `sumTable` / `histogramTable` (or the
  equivalent `CERBERUS_SCHEMA_METRICS_*_TABLE` variable) and a **reachable**
  ClickHouse does not have that table, startup **fails fast** with a message
  naming both the table and the config key that set it. Naming a table is an
  assertion that it exists, and a typo'd or unprovisioned one never
  self-heals — it would instead silently degrade every `/api/v1/series`,
  `/api/v1/labels`, and `/api/v1/label/<name>/values` request into a
  ClickHouse `UNKNOWN_TABLE` error. A metric table whose name cerberus
  **defaulted** carries no such assertion: a deployment that ingests only logs
  and traces never provisions `otel_metrics_gauge` / `_sum` / `_histogram` and
  is not misconfigured for it, so their absence is the ordinary
  not-yet-provisioned race above — cerberus boots, reports NOT READY, and
  re-probes. Spelling a stock name out explicitly opts that table into the
  fail-fast check.
- **Absent (not-yet-created) database.** A step earlier than an absent table:
  the configured **database** itself does not exist yet. Because the connection
  carries the database as its session default, even the version probe's
  `SELECT version()` fails with `UNKNOWN_DATABASE` (ClickHouse code 81,
  `Database <name> does not exist`). This is the same cold-cluster race as an
  absent schema — the database is created moments later by the collector or by
  `CERBERUS_AUTO_CREATE_SCHEMA` — so it is **not** fatal: cerberus boots,
  reports **NOT READY** with a precise reason
  (`database "otel" not yet provisioned: …`), and re-probes until the database
  (and its tables) appear, with no restart. Treating it as fatal would
  crash-loop a gateway pointed at a database its collector hasn't created yet.
- **Inert storage tiering.** When a storage policy or a tiering volume is
  configured, the policy's volumes are read from `system.storage_policies` and
  the combination is checked for being accepted-but-inert: a **multi-volume
  (hot/cold) policy with no tiering rule** to move parts into it, a
  `CERBERUS_SCHEMA_TIER_VOLUME` the policy does not have, or a policy the
  server does not define at all. Each is reported as a **warning** naming the
  fix, never a boot failure — storage layout is a cost property of the tables,
  not a correctness property of the gateway, so refusing to boot would turn a
  storage-bill problem into an outage. A deployment that configures neither
  knob is not probed at all.

**Scoped to the enabled heads.** Every requirement above is scoped by
`CERBERUS_ENABLED_HEADS`: a Head maps 1:1 onto a telemetry signal (`prom` →
metrics, `loki` → logs, `tempo` → traces), and a table's checks — the
wrong-shape gate, the absent-table wait-and-reprobe, and the explicit-name
fail-fast — run **only** for the signals this process actually serves. A
`CERBERUS_ENABLED_HEADS=loki` split-mode pod (see
[`health.md`](health.md#per-head-readiness)) never validates or waits on
`otel_metrics_*` / `otel_traces` existing, so `/readyz` goes ready as soon as
`otel_logs` is provisioned — a logs-only pipeline no longer keeps a
fully-functional pod out of its Service forever waiting on tables it will
never ingest. The unset default (`prom,loki,tempo`) preserves the
all-three-signals behaviour every deployment had before this scoping existed.

The ordering is deliberate: running the preflight **after** auto-create
means a fresh database where cerberus just created the tables passes the
schema gate (it would fail against tables that don't exist yet if the order
were reversed). When a **fatal** gate (too-old version, wrong-shape table)
fails, the process exits non-zero with an **aggregated** message listing
every unmet requirement at once, so an operator fixes the deployment in a
single pass rather than one error per restart. The **transient** findings —
an absent schema, an absent database, and an **unreachable** server — are the
ones that are *not* fatal: each takes the wait-and-reprobe path above, booting
**NOT READY** and flipping ready once the dependency appears. Set
`CERBERUS_REQUIREMENTS_CHECK=false` to skip every gate (logged as one line) —
useful when pointing cerberus at a deliberately non-default ClickHouse layout
that the shape gate doesn't model. The preflight needs ClickHouse reachable to
read the version and column metadata, but a server that is unreachable at the
preflight point is itself classified transient (a dial / connection-refused
error boots unready and re-probes, exactly like the connectivity ping above) —
**not** a fatal exit. What stays fatal is a *reachable* server that fails the
contract: a too-old / unparseable version, a wrong-shape table, a missing
metric table the deployment named itself, or an introspection *error* (as
opposed to a clean zero-row absence of a table nobody named, or the
`UNKNOWN_DATABASE` not-yet-created-database case).

### Schema divergence: metrics sort key and timestamp type

Cerberus auto-creates the OTel-CH schema from upstream's own DDL
templates (the `sqltemplates` API exposed by the
[`cerberus-ddl` fork](upstream-forks.md)). The traces and logs tables match
a stock OTel ClickHouse Exporter deployment. The five metrics tables
(`otel_metrics_gauge`, `otel_metrics_sum`, `otel_metrics_histogram`,
`otel_metrics_exponential_histogram`, `otel_metrics_summary`) differ from
stock in three respects:

- They carry a **MetricName-first sort key**, where stock OTel-CH leads
  its `ORDER BY` with `ServiceName`.
- Their `MetricName` column is `LowCardinality(String)`, where stock
  OTel-CH declares `String`.
- Their timestamp columns (`TimeUnix`, `StartTimeUnix`,
  `Exemplars.TimeUnix`) take the type
  `CERBERUS_SCHEMA_METRICS_TIMESTAMP_PRECISION` selects. The default,
  `nanos`, creates `DateTime64(9)`, the column type stock exporters create
  before v0.157; `seconds` creates `DateTime`, the column type stock
  exporters create from v0.157. The setting changes the column type only,
  and with it the sort key's timestamp term below; every other part of the
  table is the same at either precision, and is not the rest of the v0.157
  schema.

The sort key for each precision:

```sql
-- nanos (default): DateTime64(9) timestamps
ORDER BY (MetricName, Attributes, ServiceName, toUnixTimestamp64Nano(TimeUnix))
-- seconds: DateTime timestamps
ORDER BY (MetricName, Attributes, ServiceName, toUnixTimestamp(TimeUnix))
```

The sort key is **correctness-neutral**: a ClickHouse `ORDER BY` governs
only data-skipping and on-disk row layout, never which rows a query
returns, so cerberus answers identically over a ServiceName-first or a
MetricName-first key. What the MetricName-first key changes is metric-query
speed: the common metric query carries a `MetricName` matcher but no
`service.name` matcher, which prunes the primary key range of a
MetricName-first key and reads ~17× more granules on a ServiceName-first
key (see [`benchmarks.md`](benchmarks.md#metricname-first-order-by)).

The `aggregation_in_order` optimization stamps
`optimize_aggregation_in_order=1` on a statement whose `GROUP BY` is a prefix
of the leading bare columns of the scanned table's sort key. The
[startup requirements preflight](#startup-requirements-preflight) reads each
table's **deployed** key from `system.tables` (and again on each re-probe of
a not-ready boot), so a stock ServiceName-first table gets the setting for a
`ServiceName`-led `GROUP BY` and never for a `MetricName`-led one. A table
whose key cannot be read — the role lacks `SELECT` on `system.tables` —
gets the setting for no `GROUP BY`, and startup logs a warning naming it. A
`Distributed` table, which carries no key of its own, and every table when
the check does not run (`CERBERUS_REQUIREMENTS_CHECK=false`, `cerberus
migrate`'s preview) use the key cerberus provisions.

`PREWHERE` promotion follows the same deployed key. A filter over a table
whose wide columns the statement reads is split into `PREWHERE` and `WHERE`,
and its conjuncts are ordered by the position their column takes in the
table's sort key — each key element counted as the column it reads, so
`toUnixTimestamp64Nano(TimeUnix)` ranks `TimeUnix`. Over a stock
ServiceName-first table a `ServiceName` conjunct therefore comes before a
`MetricName` one. A table renamed through `CERBERUS_SCHEMA_*` is ranked by
its own deployed key. A table whose key cannot be read, a `Distributed`
table, and a table the check did not reach rank by the key cerberus
provisions; with the check off, only the default-named tables get a
`PREWHERE` split, ranked by the provisioned key. The ranking never changes
a result, only which columns ClickHouse reads first.

The timestamp type is **not** correctness-neutral. `seconds` is **lossy**:
ClickHouse truncates every sample, start and exemplar timestamp to its
second on insert. Two samples of one series within the same second become
duplicates, and sub-second offsets are gone from every answer. Queries
serve either type, whichever created the tables (see
[Startup requirements preflight](#startup-requirements-preflight)), and
answer exactly over the samples the columns hold.

The practical contract for adopters:

- **Cerberus runs against an existing stock OTel-CH deployment without
  a schema change.** Pointed at tables that were created by the stock
  exporter (ServiceName-first metrics key, either timestamp type),
  cerberus returns the results those samples give on the optimized key;
  it forgoes the ~17× metric-query granule-prune speedup until the
  metrics tables carry the MetricName-first key.
- **`CERBERUS_AUTO_CREATE_SCHEMA=true`** is what writes the
  MetricName-first key: any metrics table cerberus auto-creates (the
  table does not already exist) gets the optimized sort key and the
  configured timestamp type. The DDL is `CREATE TABLE IF NOT EXISTS`, so
  cerberus never rewrites the sort key or the timestamp type of a table
  that already exists — adopting either on an existing stock table is an
  operator-driven migration (create the new table, backfill), not
  something cerberus does silently.
- **Match `CERBERUS_SCHEMA_METRICS_TIMESTAMP_PRECISION` to the metric
  tables that already exist** when cerberus creates some of them and a
  collector created others: metric tables that mix the two precisions fail
  startup.
- **The gauge, sum and histogram tables need one `MetricName` type.**
  Cerberus's templates declare it `LowCardinality(String)`; the stock
  exporter's declare `String`. The read path unions those three tables
  through `merge()` and filters `MetricName` in `PREWHERE`, which ClickHouse
  rejects with code 182 (`ILLEGAL_PREWHERE`) while their types differ. The
  schema apply checks the three right after its metrics `CREATE`s. Under
  the experimental data sharding (`CERBERUS_CH_DATA_SHARDS` above 1) it
  checks the three `<table>_local` tables. With `CERBERUS_SCHEMA_CLUSTER` set it reads every
  host's tables through `clusterAllReplicas`, which needs
  `GRANT REMOTE ON *.* TO <cerberus user>`.
  - When their types differ, the target is the type most of them carry (a
    tie goes to gauge, then sum, then histogram).
  - A table with another type is retyped to the target only when all of
    these hold:
    - every host reports the table with one type and one engine, and that
      engine is `MergeTree` or `ReplicatedMergeTree`;
    - the change is `String` to `LowCardinality(String)` or back;
    - no projection and no skip index on the table reads `MetricName`;
    - no earlier `MetricName` retype is still mutating the table.
  - The retype is a type-only `MODIFY COLUMN`, sent `ON CLUSTER` where the
    table's other DDL is, with `alter_sync=0`: the apply does not wait for
    the mutation that rewrites the column's parts, and queries read the old
    parts with the new type meanwhile.
    - On a `MergeTree` table it runs before the table's other `ALTER`s.
    - On a `ReplicatedMergeTree` table it runs after every other metrics
      statement, and the apply skips that table's own `ALTER`s (catalog
      projections, temporality skip index, column statistics). A background
      follow-up adds them once the mutation has finished on every host.
      Until then `/info` lists the table under
      `clickhouse.metricNameRetypesPending` and
      `cerberus_schema_metric_name_retypes_pending` counts it. Readiness
      does not wait for it.
    - An apply that finds a `ReplicatedMergeTree` union table still being
      rewritten by a `MetricName` mutation, after a restart, does not retype
      it again and skips its `ALTER`s the same way.
  - Under data sharding, once the three `_local` tables carry one type, each
    `Distributed` wrapper whose `MetricName` type differs is retyped to it.
  - Any other table with another type is left as it is, and the apply logs
    one warning, `ddl: the metrics tables unioned through merge() have
    different MetricName types, and cerberus left them unchanged`, naming
    each table, its type and what blocked the retype. Repair it with
    [Repairing mixed `MetricName` types](#repairing-mixed-metricname-types).
  - The check never fails the apply: a failed probe or retype is logged,
    readiness is unaffected, and the logs and traces DDL still runs.
  - The exponential-histogram and summary tables are never checked or
    retyped.

#### Repairing mixed `MetricName` types

The schema apply retypes the safe cases itself on every layout. Run this
procedure only when the apply warns that the metrics tables' `MetricName`
types differ and names a table it left, for one of these reasons:

- `read by projection …` or `read by skip index …`: a projection or a skip
  index on the table reads `MetricName`;
- `only String and LowCardinality(String) are retyped`: the table or the
  target has another type;
- `<engine> engine, report only`: the table's engine is neither `MergeTree`
  nor `ReplicatedMergeTree`;
- `hosts disagree on its type` or `hosts disagree on its engine`;
- `a MetricName mutation is still running on it` with a type other than the
  target;
- `retype failed: …`;
- the check could not read the tables at all
  (`could not inspect the metrics tables' MetricName types`), for example
  without the `REMOTE` grant `clusterAllReplicas` needs.

The examples use database `otel`, the default table names, and
`otel_metrics_sum` as the table to retype to `LowCardinality(String)`; use
the table and target type the warning names.

1. Read every type and what reads `MetricName` on the table to retype:

   ```sql
   SELECT table, type FROM system.columns
   WHERE database = 'otel' AND name = 'MetricName'
     AND table IN ('otel_metrics_gauge', 'otel_metrics_sum', 'otel_metrics_histogram');

   SHOW CREATE TABLE otel.otel_metrics_sum;

   SELECT name, expr, type, granularity FROM system.data_skipping_indices
   WHERE database = 'otel' AND table = 'otel_metrics_sum';
   ```

   Keep the definition of every `PROJECTION` in the `SHOW CREATE TABLE`
   output and of every skip index whose `expr` reads `MetricName`.

2. Drop each of them, retype the column, re-add them, and rebuild them over
   the existing parts. With the catalog projection `proj_series` and an
   index `idx_metric_name`:

   ```sql
   ALTER TABLE otel.otel_metrics_sum DROP PROJECTION proj_series;
   ALTER TABLE otel.otel_metrics_sum DROP INDEX idx_metric_name;
   ALTER TABLE otel.otel_metrics_sum MODIFY COLUMN MetricName LowCardinality(String);
   ALTER TABLE otel.otel_metrics_sum ADD PROJECTION proj_series
       (SELECT MetricName, Attributes, max(TimeUnix) GROUP BY MetricName, Attributes);
   ALTER TABLE otel.otel_metrics_sum MATERIALIZE PROJECTION proj_series;
   ALTER TABLE otel.otel_metrics_sum ADD INDEX idx_metric_name MetricName
       TYPE bloom_filter GRANULARITY 1;
   ALTER TABLE otel.otel_metrics_sum MATERIALIZE INDEX idx_metric_name;
   ```

   Between the `DROP` and the `MATERIALIZE`, queries the projection or
   index would serve read the table instead: the answers are the same, the
   reads larger.

3. Wait for the mutations to finish:

   ```sql
   SELECT command, is_done, latest_fail_reason FROM system.mutations
   WHERE database = 'otel' AND table = 'otel_metrics_sum' AND NOT is_done;
   ```

On a `ReplicatedMergeTree` table each `ALTER` waits for the mutation the
previous one started, so step 2 takes as long as rewriting the column and
the projection on every replica; run it when the table can spare that.

On a cluster (`CERBERUS_SCHEMA_CLUSTER` set, ordinary database), read the
types on every host in step 1, since each host's tables can differ:

```sql
SELECT hostName() AS host, table, type
FROM clusterAllReplicas('my_cluster', system.columns)
WHERE database = 'otel' AND name = 'MetricName'
  AND table IN ('otel_metrics_gauge', 'otel_metrics_sum', 'otel_metrics_histogram')
ORDER BY host, table;
```

Then add `ON CLUSTER <cluster>` after the table name in every `ALTER`:

```sql
ALTER TABLE otel.otel_metrics_sum ON CLUSTER my_cluster MODIFY COLUMN MetricName LowCardinality(String);
```

In a `Replicated` database (`CERBERUS_SCHEMA_DATABASE_REPLICATED=true`),
run the statements without `ON CLUSTER`; the database replicates them.

Under data sharding, run the steps against `<table>_local` with
`ON CLUSTER <cluster>`. The next schema apply retypes the `Distributed`
wrappers once the three `_local` tables agree; to retype a wrapper by hand
instead:

```sql
ALTER TABLE otel.otel_metrics_sum ON CLUSTER my_cluster MODIFY COLUMN MetricName LowCardinality(String);
```

### Metric name → table resolution

OTel-CH stores metrics in five tables by instrument type
(`otel_metrics_gauge`, `_sum`, `_histogram`, `_exp_histogram`,
`_summary`), but a PromQL `__name__` carries no type. Cerberus resolves a
metric name to the right table(s) and **unions across every physical
layout the name could live in**, so a query never returns 0 series just
because the upstream emitter dropped the rows in a table the Prom naming
convention didn't predict. The candidate set per name shape:

| `__name__` shape            | tables scanned (UNION ALL)                                   |
| --------------------------- | ------------------------------------------------------------ |
| unsuffixed (`foo`)          | gauge, sum                                                   |
| `foo_total`                 | sum                                                          |
| `foo_bucket`                | histogram (classic-bucket fan-out)                           |
| **`foo_count` / `foo_sum`** | **histogram (bare `foo`), sum (suffixed), gauge (suffixed)** |

The `_count`/`_sum` row is the subtle one: the name can be a classic
**histogram companion** (the OTel-CH exporter writes `Count`/`Sum` columns
on the bare-`foo` histogram row), a **cumulative sum** under the suffixed
name (OTel-hostmetrics: `system_cpu_logical_count`, …), **or a standalone
gauge literally named `foo_sum`** — e.g.
[`yace`](https://github.com/nerdswords/yet-another-cloudwatch-exporter)
emits each CloudWatch statistic as a name suffix
(`aws_applicationelb_request_count_sum`, `*_average`, `*_p99`), all plain
gauges. All three are scanned; empty arms are cost-free under the
per-arm `MetricName` primary-key prune, so a genuine histogram companion
pays nothing for the gauge/sum arms it doesn't use. This is why a gauge
named `*_sum`/`*_count` is queryable as its literal name rather than
silently resolving to a non-existent histogram base and returning empty.

The table above assumes a `__name__` **pinned to a literal** — the shape a
suffix heuristic can dispatch on. A classic-histogram row is stored under
its bare base name and exposed on the wire only as the synthetic companion
series `foo_bucket` / `foo_count` / `foo_sum`, so a matcher that pins one
of those names is resolved by stripping the suffix. A **regex** (or negated)
`__name__` matcher has no suffix to strip: applied to the stored
`MetricName` it would be tested against the base alphabet, which is not the
alphabet the client is asking about, and no histogram-derived series could
ever match. The metadata surfaces (`/api/v1/series`, `/api/v1/labels`,
`/api/v1/label/<name>/values`) therefore evaluate an unpinned `__name__`
matcher against the **synthetic name set** — the histogram base names in the
request window, crossed with the companion suffixes the selector lowering
serves — and re-issue each accepted name as a literal-pinned arm. The
enumeration is the same one `/api/v1/label/__name__/values` answers from, so
the names a client can discover and the names a matcher can select are one
set; and because each arm carries a `MetricName` equality it prunes on the
primary-key prefix rather than scanning the window's whole name space.

A second axis of resolution is the **separator**. A PromQL `__name__`
carries only `[a-zA-Z0-9_:]`, but the OTel-CH `MetricName` it must match can
hold the raw instrument name with **dots** (`k8s.pod.cpu.usage`) or
**slashes** — notably GCP Cloud Monitoring metric types, whose name is
`domain.parts/path/parts/leaf_name`, e.g.
`cloudsql.googleapis.com/database/up`. Cerberus reverse-maps the queried
underscored name to a bounded candidate set scanned via the same
PK-pruned `MetricName IN (…)`: the `2^k` dot powerset (each internal `_`
may have been a `.`), unioned with the **zone variants** that model the
GCP shape — contiguous dots, then slashes, then underscores. So
`cloudsql_googleapis_com_database_up` resolves to the slashed raw name
without any write-side renaming. The candidate set stays bounded (a
typical histogram chip ≈ 90 variants), so the `/series` metadata fan-out
stays one round-trip.

Every endpoint names a series by one spelling, the one
`/api/v1/label/__name__/values` advertises: the underscored name when the
candidate set of that name holds the stored one, and the stored name itself
otherwise — as Prometheus names a UTF-8 metric. A stored name holding any
other character outside the grammar (`métrica_total`, `foo-lat`), starting
with a digit, or mixing separators the candidate set does not enumerate
(`a/b.c`) is therefore advertised, returned and selected as stored
(`{"métrica_total"}`, `{__name__="foo-lat"}`). A stored name holding invalid
UTF-8 is spelled with a U+FFFD for each invalid byte, and a `__name__`
equality on that spelling (`{__name__="m\ufffdx"}`) selects it. A classic
histogram's companion series are spelled each by its whole name
(`<base>_bucket`, `_count`, `_sum`), and its family — a bare base in
`match[]`, a key of `/api/v1/metadata` — is spelled as its companions are,
less the suffix. Two stored names spelled alike with one label set
(`sp.m{job="x"}` and `sp_m{job="x"}`) are one series to a selector read as
an instant vector, at one instant or at every step of a range query: its
sample at each step is the latest of either.

A `__name__` equality selects the series advertised under its value and the
series stored under it, and no other: the whole candidate set of an
underscored name, and the name alone for any other value
(`{__name__="foo-bar_baz"}` does not select `foo-bar.baz`). An equality on a
classic histogram's companion selects the bases whose companion is spelled
so: `{__name__="q_w_e_r_t_y_u_count"}` does not select the companion of
`q.w.e.r.t.y.u`, which is advertised as `q.w.e.r.t.y.u_count`.

`/api/v1/metadata?metric=<name>` answers the entry the unfiltered
`/api/v1/metadata` holds under the key `<name>`, and nothing for a name it
holds no entry under: `metric=http.server.duration` answers nothing for the
family stored as `http.server.duration` and keyed `http_server_duration`.

### Shutdown

On `SIGINT` or `SIGTERM`, cerberus:

1. Stops accepting new HTTP connections (`http.Server.Shutdown`).
2. Drains in-flight requests up to a bounded grace period (default
   10 s; the shutdown deadline doubles as the OTLP flush deadline).
3. Flushes pending OTLP batches and tears the providers down.
4. Closes the ClickHouse connection pool.

If the collector is unreachable during shutdown the OTLP exporter logs
the error and returns — cerberus exits cleanly rather than hanging.

The disposable model means a deployment can be rolled, scaled to zero,
or replaced with a new tag without coordinating with cerberus itself:
the process owes nothing to the prior generation beyond the ClickHouse
data already persisted.

## Build, release, run

- **Build** — `goreleaser` produces release artefacts (binaries +
  container images) from a Git tag. Source code is compiled, the binary
  is statically linked (`CGO_ENABLED=0` in release builds), and the
  version string is injected via `-ldflags` so `Version` in
  `cmd/cerberus/main.go` reflects the tag. A single `cerberus` binary
  (`./cmd/cerberus`) ships per release as a `tar.gz` archive
  (`cerberus_<ver>_<os>_<arch>.tar.gz`) and is baked into the container
  image under `/usr/local/bin/`. Every CLI — the server plus the offline
  migration preview (`cerberus migrate …`) and the doc/analysis generators
  — is a subcommand of that one cobra-based binary.
- **Release** — the build output is combined with the deployment
  configuration. In Kubernetes that means a specific image tag/SHA in the
  Helm values (`test/e2e/k3s/cerberus-values.yaml` for the e2e stack) plus
  the chart-rendered env ConfigMap. The release is immutable: rolling back
  means redeploying the previous tag, not editing files in place.
- **Run** — the container is started; the process reads its
  configuration from the environment and binds its HTTP listener. No
  build-time work happens at run time; no `go run`, no `make` in the
  final image.

The distroless image enforces this separation by construction: it
ships only the compiled binary and root CA bundle.

### Release ritual (the ordered cycle)

Publishing is machinery; deciding *what* ships — and in which order — is the
release ritual. Every cycle runs these five steps top to bottom. The ordering
carries as much weight as the steps themselves:

1. **Drive everything merged first.** A cycle opens by draining the board: no
   open PR and no dangling branch-without-a-PR is left behind. A release ships
   the whole delta since the previous one, never a subset.
2. **Settle the retirement set before anything is cut.** When the cycle
   cuts a new minor — which a breaking change is by itself enough to force, see
   below — the line `main` is leaving falls out of the window defined in
   [release support window / EOL policy](#release-support-window--eol-policy)
   in that same cycle: with a one-line window, the departing line never
   receives a backport of its own. This step is a decision, not an action: the
   retirement itself is automatic, with the `eol-retire` job deleting the
   out-of-window branch after the new minor publishes — a no-op if that branch
   was never created (see step 4). A patch-only cycle retires nothing and
   passes straight through.
3. **Audit the delta.** One last pass over the complete diff since the previous
   release: code against comments against docs, DRY, KISS, soundness. This is
   the final gate — findings are fixed and merged onto `main` here, before any
   line is backported and before any tag exists. Run `just
   release-perf-regression` here, once per shard of the corpus partition, and
   review every frozen-baseline difference: set `PERF_SHARD_COUNT` to the size of
   the `perf-guards-shard` matrix in `.github/workflows/chdb.yml` and
   `PERF_SHARD_INDEX` to each value from 1 to that count. A single unsharded run
   profiles the whole corpus and does not fit the recipe's timeout. Expected
   recorded changes still make that explicit audit command fail, so they cannot
   be mistaken for a green no-delta result. Also glance at `perf-nightly`'s
   own trend across the cycle's runs, not just its latest pass/fail: the gate
   catches a single run regressing past its committed ceiling, but a slow,
   multi-cycle creep that stays under headroom on every individual night is
   exactly the shape it cannot see by design. And glance at
   `perf-nightly-selfcheck`'s weekly runs (#2437): a red run there means the
   nightly gate itself stopped catching an injected regression, which is a
   worse, quieter failure than the gate itself going red.
4. **Backport within the current line only.** With a one-line support window
   there is never more than one supported `release/<major>.<minor>.x` line at
   once, so "backport" only ever means: a hotfix lands on `main` while `main`
   is still on the current minor, and ships in that minor's next patch. A cycle
   that cuts a new minor does **not** create a maintenance branch for the line
   it is leaving — that line falls out of the window in the same cycle (step
   2), so a branch created for it would have no window to ever receive a
   backport. See [maintenance lines](#maintenance-lines-hotfix-backports) for
   the branch mechanics, which exist for the general case but sit unused under
   the current one-line policy.
5. **Publish the new MINOR (or patch) release last.** `main`'s release is
   always the final publish of the cycle — there is no backport-line publish
   to sequence ahead of it, since step 4 never produces one under the current
   one-line policy.

**Breaking changes are accepted in a new minor.** On the cerberus version line
(`appVersion` / the `v<major>.<minor>.<patch>` tags) a breaking change does
**not** require a major bump — the minor is its vehicle. That makes "does this
delta break anything?" a step-2 input: a breaking change is on its own
sufficient reason for the cycle to cut a minor rather than a patch, and cutting
a minor is what retires the line `main` is leaving in the same cycle. A cycle
carrying neither a breaking change nor a new feature is a patch cycle: it
retires nothing and passes step 2 straight through.

One property follows from that order: the audit is the last thing that
merges — nothing lands between it and the tag it clears. A fix merged onto
`main` after the audit would ship unaudited in the head release, defeating the
point of auditing at all.

**A standing `perf-guards` drift against the previous release is expected, and
the cut is what clears it.** Ordinary `main` runs execute the rolling
`TestCardinalityRatchet`, while release-branch validation runs that ratchet
together with `TestReleasePerfRegression`, which compares the corpus
against `test/perf/release-baseline/<version>/`, a FROZEN snapshot of the
previous release. That reference moves at exactly one moment — the cut —
because both ways of cutting a release, `prepare-release.yml` and `just
release-prep <version>`, run `just capture-release-perf-baseline <version>`
and stage `test/perf/release-baseline/<version>/` into the release commit
itself, sourced byte-for-byte from the working tree's own rolling
`test/perf/cardinality-baseline/`
(`TestBothReleasePathsStageThePerfBaseline` holds the two to that shape). The gate resolves the SEMVER-HIGHEST
subdirectory present, so the release commit is judged against a copy of the
rolling baseline it is shipping — which clears the lane exactly when
`TestCardinalityRatchet` was already green on those fixtures. A fixture drifting
from the rolling baseline at cut time stays red, as it should: the cut copies
that tree, it does not re-profile.

Between cuts, any correctness fix that legitimately changes a fixture's
measured cardinality is visible in the rolling ratchet while the frozen release
comparison waits for release-branch validation. That preserves the release
audit without turning an expected, already-recorded release delta into a
standing `main` red. The frozen-gate failure names which of the two cases it is
(cerberus issue #3244) — a value the rolling baseline shows some PR recorded
since the release, or live drift nothing has looked at. The second is
root-caused. The first is not a defect hunt: read the recording PR's own
justification against the release value, which is the whole point of a gate
built to catch what a cycle's individually-justified re-baselines SUM to (step
3, "audit the delta", is where that reading belongs). **Never regenerate a
frozen release baseline on a fix branch to clear either**; a release reference
that moves outside a cut stops describing what shipped, which is the one thing
it exists to do.

The single publish in step 5 runs through the machinery below — the head
release by merging its release PR.

### Two-tier test fence: merge gate vs. release gate

Every PR passes through exactly one of two fixed gates, never a per-diff
selection between them:

- **Merge gate** — the required-status-checks set on `main`, waited on by
  every ordinary PR: `check`, `lint`, `CodeQL`, `agpl-clean`, `schema-ddl`,
  `config-docs`, `pr-body`, `link-check`, `forbid-skip` (which subsumes the
  soft-assert / escape-hatch / feature-discipline / should-skip scans),
  `forbid-deferral`, `forbid-sql-raw` and `forbid-chplan-fn-literal` (both
  steps of `forbid-skip`), `quickstart`, `probe`,
  `chart-validate`, `coverage`, `property`, `strict-scan`, and
  `ch-server-safety`. It is small and fast by
  construction: build/correctness basics and the discipline scans, with the
  substrate smoke lanes and every other cost-dominating lane deferred to the
  release gate below.
- **Release gate** — the full matrix: every merge-gate check plus the
  cost-dominating lanes an ordinary PR does not need to wait on —
  `perf-guards` and `benchstat diff`, the chDB `roundtrip` / `integration` /
  `chdb-build` lanes, the full `gremlins` mutation sweep, the four required
  `compatibility/*` differential heads (`prometheus`, `loki`, `tempo`,
  `prometheus-forced-route`; the `prometheus-floor` and `promql-surface` probes
  are `release_posture: advisory` in `.github/ci-lanes.json` and do not gate a
  publish), `migration-e2e`, `perf-nightly` (the #2370 real-data
  regression gate — like `migration-e2e` it has no `pull_request:` trigger
  at all, only `push: [main, release/*.x]` + `schedule` + manual dispatch,
  so it never runs on an ordinary PR, heavy or otherwise), and the substrate
  smoke lanes `compose-smoke` / `dashboard` (never a branch-protection required context
  on `main` — `release.yml`'s preflight is their only reader; see
  `e2e.yml`'s header). Each of those lanes still triggers on every
  `pull_request` (so its check-run stays visible for author feedback), but
  short-circuits to a fast no-op unless the event is a push to `main` / a
  maintenance `release/*.x` branch, a schedule, a manual dispatch, or a pull
  request whose head branch starts with `release/` — the exact `RUN_HEAVY`
  pattern `coverage.yml` and `property.yml` originated (`compose-smoke` /
  `dashboard` short-circuit on the same ordinary-PR / release-PR split,
  documented in `e2e.yml` rather than through `RUN_HEAVY` itself). A release
  PR's head branch always matches, so its green status reflects the complete
  matrix; an ordinary PR pays only the merge gate's cost. `mutation` keeps a
  diff-scoped selection on every pull request and merge group for early
  author-time signal, but it is not a required status check on `main` or on
  the publish path; the complete sweep runs after landing on `main`, nightly,
  or by manual dispatch. The one place `mutation` remains a required status
  check is a pull request into a `release/*.x` maintenance line — see the
  [maintenance-lines section](#maintenance-lines-hotfix-backports).

This is a fixed split, not a per-diff selection: an ordinary PR always runs
the same merge-gate set regardless of which files it touches, and a release
PR always runs the same release-gate superset. See
[`operations.background.md`](operations.background.md) for the
blast-radius-prediction design this replaced.

### Release pipeline (publish-on-merge)

Cerberus publishes when a **validated release PR is merged to main**, not when
a raw tag is pushed (release-please-style). The flow:

1. **Open a release PR.** Apply a `release:*` label to any issue (or run the
   `prepare-release` workflow manually). `prepare-release.yml` bumps the chart
   `version:` and/or `appVersion:`, rewrites the CHANGELOG, regenerates the
   chart README, freezes the release perf baseline
   (`test/perf/release-baseline/<version>/`), and opens a PR from a
   `release/v<app>-chart-<chart>` branch.
2. **The PR runs the release gate.** Because the head branch starts with
   `release/`, every release-gate lane above (the e2e `split` + `crawl` legs
   included) does its real work instead of short-circuiting to a no-op, so a
   release PR's green status reflects the *complete* matrix.
3. **Merge when green.** The maintainer merges once every required check is
   green on a tree up to date with main. That merge-when-green gate covers
   only the checks that are native branch-protection required contexts;
   `compose-smoke` / `dashboard` / `profile` are deliberately not among them
   (see "Two-tier test fence" above), so GitHub's native auto-merge does not
   wait for them — a release PR can auto-merge while one of them is still red.
   `preflight` (below) is what catches that: it re-reads the release-staging
   PR's own `dashboard` check-run — the one CI run that ever exercises the
   k3d Grafana crawl against a release commit — directly from the source PR,
   rather than trusting the weaker push-triggered proxy (tsouza/cerberus#2361).
4. **`release.yml` publishes on the push to main.** It runs two per-line
   version gates:
   - **app** (`release-version-gate.mjs`): is Chart.yaml `appVersion` newer
     than the latest `v*` git tag? If so, create + push `v<appVersion>` at the
     merge commit and run goreleaser (binaries + multi-arch images to GHCR and
     Docker Hub + SLSA provenance).
   - **chart** (`chart-publish.mjs version-gate`): is the chart `version:`
     absent from the OCI registry? If so, create + push `chart-v<version>` at
     the merge commit and publish the chart (helm push + cosign + attest +
     Artifact Hub).
   A merge that bumped **neither** line publishes nothing — both gates return
   `publish=false`, so an ordinary code/docs merge is a complete no-op.

The job graph on a publishing merge is:

```text
gate ─▶ preflight ─▶ goreleaser ─▶ release-artifact-migration ─▶ publish ─┬▶ brew-smoke
                  │                                                       └▶ eol-retire
                  └▶ chart-release
```

Each edge is a gate, not a sequence:

- **`preflight`** runs on **both** paths (main and maintenance) whenever either
  version gate says something would publish. Branch protection alone is not
  enough even on main: it can only require lanes eligible to *be* a
  branch-protection check, and the heavyweight push-triggered lanes — notably
  `migration-e2e` (Layer 14) — are not. So the preflight carries its own
  **expected set** (`RELEASE_REQUIRED_CHECKS`) and refuses to publish when a
  required lane posted *no* check-run on the commit. A lane that did not run has
  not passed. It also re-validates `dashboard` a second, more specific way:
  `dashboard`'s crawl leg never runs on a push (only on a `release/*`-headed
  PR, schedule, or dispatch), so the push-triggered check-run this step
  otherwise reads is a smoke-only proxy with no crawl-coverage evidence for
  the exact commit being published. `release-source-pr-dashboard-gate.mjs`
  resolves the release-staging PR GitHub associates with the merge commit and
  re-reads *that* PR's own `dashboard` check-run instead — closing the gap
  that let PR #2360 auto-merge to main with a red crawl result
  (tsouza/cerberus#2361). Separately, before reading `RELEASE_REQUIRED_CHECKS`
  off the commit, `preflight` also resolves the PR that *produced* the merge
  commit (`lib/resolve-source-pr.mjs`, same `GET /commits/{sha}/pulls`
  endpoint, but filtered on an EXACT `merged && merge_commit_sha === sha`
  match rather than a `release/*` head-ref shape) and credits a required
  lane's green check-run posted on that PR's own tip commit too, alongside
  the commit's own. A squash-merged PR's tip tree is byte-identical to the
  merge commit's, so this lets a lane's `push:`-triggered re-run become
  provably unnecessary for a future release without `preflight` losing
  visibility into the validation that already happened on the PR
  (tsouza/cerberus#2394). It changes nothing about `preflight`'s behaviour —
  every lane still posts its own check-run on the push commit — and resolves
  to nothing on the maintenance path, which merges
  no PR at all (see "Maintenance lines" below).
- **`goreleaser`** builds and uploads, but leaves the GitHub release a **draft**.
- **`release-artifact-migration`** re-runs the migration lane
  (`uses: ./.github/workflows/migration-e2e.yml`) against the image that was just
  built, asserting the running server reports the released version. The
  push-triggered run the preflight required proves the *source tree*; this proves
  the *artifact* — a bad ldflag or Dockerfile drift lives only in the latter.
- **`publish`** performs the draft→published flip. It is a separate job precisely
  so everything that validates the built artifact sits before the point of no
  return. The flip states `--latest` explicitly: GitHub defaults `make_latest`
  to true, so leaving it implicit hands the repo's `Latest` pointer to whichever
  release published most recently — which on a maintenance backport would aim
  `/releases/latest` at an older supported line.
- **`brew-smoke`** installs from the tap and smokes the published binary (see
  below); **`eol-retire`** retires the line that just fell out of the support
  window.

The two version lines are independent: a chart-only fix (template change, new
toggle) ships by bumping `version:` alone, and an app-only release bumps
`appVersion:` (plus a patch to `version:` for the new default image). The
publish gates handle either or both.

`RELEASE_IS_LATEST` — computed in `release.yml` right after the tag is pushed,
by comparing it against the highest stable `v*` tag — is the single answer to
"is this the newest release line?", and every resource that only one line can
hold at a time is gated on it: the rolling `:latest` image tags, the tap's
single Homebrew cask, and the GitHub `Latest` release pointer. A prerelease
or a stable backport never drags any of the three backwards.

#### De-gated lanes on the publish path

A lane's release posture is declared once, in `.github/ci-lanes.json`
(`release_posture`). `release.yml`'s preflight reads the registry from its
checkout and treats every lane whose posture is not `required` as
informational: it runs, it reports, and its verdict does not hold a publish.
That covers the `advisory` lanes (`chaos`, `datashard (N=…)`, `startup-bench`,
`mutation`, `drought`, `update-golden-guard`, `datashard-replica-affinity`, the
`compatibility/prometheus-floor` and `compatibility/promql-surface` probes, the
chDB `integration (…)` legs, `agpl-oracle`, …) and the `post_publish` ones
(`brew-verify`, `external-links`). `TestCILaneRegistry` pins that the
`required` lanes are exactly `RELEASE_REQUIRED_CHECKS`, that no non-required
lane's context swallows a required name, and that `RELEASE_INFORMATIONAL_CHECKS`
never restates a lane the registry already de-gates.

`RELEASE_INFORMATIONAL_CHECKS` is left for check-runs that are NOT a lane's
context — a matrix child or a per-leg check-run posted under its own name —
and each of those carries its reason here.
`TestReleasePreflightCoversEveryBranchProtectionContext` and
`TestDeGatedLanesAreDocumentedWithAReason` (both in
`test/regression/release_required_checks_test.go`) assert that this table and
`RELEASE_INFORMATIONAL_CHECKS` name exactly the same entries.

Note the direction of travel: de-gating here is the exception. The substrate
lanes `compose-smoke`, `dashboard` and `profile` sit the OTHER way — they do
not gate pull requests and are release-required, so this preflight is the
only thing standing between them and a publish.

| Lane                       | Why it does not gate a publish                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| -------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `compose-smoke-shard-info` | A matrix child of `compose-smoke`, which is required. The aggregate deliberately does not `needs:` the crawl info shard, so the shard posts its own check-run; treating that run as required would let a flake in an explicitly non-blocking shard hold a release.                                                                                                                                                                                                                      |
| `gremlins`                 | The `mutation` aggregator's own matrix legs (e.g. `gremlins phase4-promql-a`) post their OWN check-runs, under their own names — they do not share the `mutation` prefix, so de-gating `mutation` alone never covered them. Same reasoning as that row: a test-quality ratchet, not a property of the artifact. Caught when v1.16.0's release commit blocked on 6 pre-existing, already-tracked red `gremlins phase4-promql-*` legs even though `mutation` itself was already de-gated. |

#### Homebrew tap

Stable releases publish a Homebrew cask to the
[`tsouza/homebrew-tap`](https://github.com/tsouza/homebrew-tap) tap, so operators
can install the single `cerberus` binary with:

```sh
brew install --cask tsouza/tap/cerberus
```

That is also the shortest way to get the `cerberus migrate` CLI onto the
machine that holds an operator's rules and dashboards, so the migration
playbook points at it as the default install path — see
[getting the `cerberus` binary](migration.md#step-1-install-the-binary).

The cask is emitted by the goreleaser `homebrew_casks:` block. It installs
under Linuxbrew as well as on macOS, and it carries a post-install hook that
strips the `com.apple.quarantine` xattr so the first run on macOS does not
die with "cerberus is damaged and can't be opened". See
[`operations.background.md`](operations.background.md#why-the-homebrew-tap-ships-a-cask-and-why-it-installs-under-linuxbrew)
for why a cask rather than a formula, how Homebrew's Linux gate decides, and
why the quarantine hook is needed.

The tap holds a SINGLE `cerberus` cask, so `skip_upload` is templated on
`RELEASE_IS_LATEST` — the highest-stable-tag signal `release.yml` computes after
pushing the tag — and only a stable release on the newest line ever writes it.
Neither an `rc.*` nor a maintenance backport touches the tap: a backport is not a
prerelease, so the bare `skip_upload: auto` that predated this let v1.12.1
overwrite v1.13.0's formula and downgrade every `brew install`. The block states
`directory: Casks`, which is both goreleaser's default and where Homebrew
resolves a tap's casks from; it is written out rather than inherited because
`brew-smoke.mjs` pins the same path, and a silent drift between the two would
leave the smoke reading a file no release writes.

Two prerequisites make the push work, and both are one-time:

1. The tap repo `tsouza/homebrew-tap` exists (public).
2. A PAT with push (`contents: write`) access to that tap is stored as the
   `HOMEBREW_TAP_GITHUB_TOKEN` repository secret on `tsouza/cerberus`. The
   default workflow `GITHUB_TOKEN` **cannot** push to another repo, so this
   secret is mandatory — without it the cask push on the next stable release
   fails.

The `brew-smoke` job closes the loop on both of those prerequisites. It reads the
tap's `Casks/cerberus.rb` through the API *before* touching `brew`, because a
deleted `homebrew_casks:` block or an expired `HOMEBREW_TAP_GITHUB_TOKEN` leaves
a stale cask that an install would happily consume. A stable release must find
the cask declaring exactly the version that just shipped; it then installs it and
asserts `cerberus --version` equals that version and that two offline verbs
(`migrate schema`, `config-docs -check`) work from the installed binary. The
install runs the *bare* `brew install tsouza/tap/cerberus` rather than the
`--cask` form operators are given, because the bare ref is the strictly harder
one to satisfy: the two are not equivalent when a tap serves a same-named
formula — Homebrew resolves the bare ref to the FORMULA while `--cask` sails
past it — so proving the bare ref lands on the cask proves the tap is
unambiguous, which a `--cask` install cannot observe. goreleaser writes
`Casks/cerberus.rb` and deletes
nothing, so the tap's whole file listing is additionally scanned for a leftover
formula — every root Homebrew loads formulae from (`Formula/`,
`HomebrewFormula/`, the tap root, the first two recursively so a sharded
`Formula/c/cerberus.rb` counts), not just the historical path — and the smoke
fails while one is present. The repair belongs to the tap repository, which no
release run can touch. Because the ref
being installed is the ambiguous one, the smoke also states *which* artifact
Homebrew picked: after the install, `cerberus` must appear in
`brew list --cask --versions` and must not appear in `brew list --formula
--versions`. Neither `command -v` nor `--version` can tell those two apart.

Deleting the formula decides what a **new** install receives, and a new install
is the only kind this tap supports. Cerberus's formula install path never had a
meaningful user base — it was retired at v1.13.1, several minors before the tap
existed as a documented, supported install path — so there is no
`tap_migrations.json` here and no attempt to carry an old formula install
across to the cask automatically (cerberus#3156 has the history: Homebrew's own
same-tap formula→cask auto-migration hits a cask-trust gate it cannot pass
unattended, on the Homebrew version verified live against this tap, so the
mechanism does not reliably work even where cerberus once used it — not worth
maintaining for an install base this small). Anyone still on the old formula
install gets there themselves with:

```sh
brew uninstall --formula cerberus
brew install --cask tsouza/tap/cerberus
```

`brew-smoke.mjs` still asserts no `Formula/cerberus.rb` (or any sharded
equivalent) exists anywhere Homebrew loads formulae from, so a stray formula
file never silently resurfaces as the ambiguous bare-ref target `brew install
tsouza/tap/cerberus` would otherwise resolve to.

The two shapes that write no cask are **not** skipped — each takes the
opposite assertion. An `rc.*` must have written none, so a cask declaring the
prerelease version is a reported regression; a release that is not the highest
stable tag must have left a strictly NEWER cask in place, so a tap that has
fallen back to the backport's own version is one too. The job runs after
`publish` because
`brew install` downloads the release tarball, which 404s while the release is
still a draft. It runs as a `macos-latest` + `ubuntu-latest` matrix, so that the
cask installs under Linuxbrew is exercised rather than assumed — cerberus is a
Linux-first server binary, and a cask that has lost its Linux artefacts installs
flawlessly on a Mac. (The Ubuntu image does ship Homebrew, under
`/home/linuxbrew`; it just leaves it off `PATH`, which is why one Linux-only
step adds it.) The cask's cross-platform *shape* — all four os/arch artefacts
present, no macOS-only artifact stanza — is additionally asserted from the cask
source on both legs and on all three release branches, because that is the one
failure neither install can see from the other's side.

`brew-smoke` fires exactly once, inside the release run, which leaves one thing
uncovered: it cannot re-check an *already-published* release. `rerun-failed-jobs`
replays the workflow as it existed at the release commit, so a correction to the
job — a different runner, a different tap path — can never be exercised against
the release that needed it, and nothing here would notice a cask rotting
after publish (someone edits the tap, an asset is deleted, a checksum stops
matching). The `brew-verify` workflow covers that: same `brew-smoke.mjs`, same
assertions, but `workflow_dispatch` (with an optional bare `version`, defaulting
to the HIGHEST stable release rather than the most recently published one — a
backport publishes after the line above it) plus a weekly cron. It checks out the
*tag* it is verifying, because `config-docs -check` compares the installed
binary's config registry against the working tree's `docs/configuration.md` —
against `main` it would red on unreleased doc drift that is not a defect.

#### Maintenance lines (hotfix backports)

Beyond the main line, a hotfix can be cut on a **maintenance line** —
`release/<major>.<minor>.x` (e.g. `release/1.4.x`, `release/1.3.x`). The
maintainer cherry-picks the fix straight onto the branch and pushes; `release.yml`
also triggers on `release/*.x` pushes (the `.x` glob deliberately excludes the
main release PR branch shape `release/v1.5.0-chart-0.6.4`). The same per-line
version gates decide what to publish, and because the gates are
absence-keyed (tag-absent / OCI-absent, not newest-wins) a hotfix older than the
latest tag — `v1.4.1` cut after `v1.5.0` — still publishes. A maintenance push
has no PR gate at all, so the `preflight` job (`release-preflight.mjs`) adds two
rules on this path that the main path does not need: the pushed commit must be
the **branch tip**, and the line must still be **inside the support window**. The
required-set check is the same on both paths — every lane in
`RELEASE_REQUIRED_CHECKS` must have posted a green check-run on the commit. That
is why `migration-e2e.yml` push-triggers on `release/*.x` as well as `main`: a
required lane that never runs on the branch would block every hotfix release.
After publication, `maintenance-changelog-sync` extracts only the new tagged
section from the maintenance line's `CHANGELOG.md`, applies it after
`[Unreleased]` on current `main`, and opens a normal PR. It never copies chart
or app versions back, never replaces main's unreleased content, and never
pushes to `main` directly. An identical section is a clean no-op; a conflicting
section fails visibly instead of rewriting published history.

### Release support window / EOL policy

Cerberus maintains **exactly one minor release line: the current minor**. When
a new minor ships, the line it just superseded reaches **end-of-life (EOL)**
immediately. An EOL line:

- gets **no further hotfixes**;
- has its `release/<major>.<minor>.x` maintenance branch **deleted
  automatically** when the new minor ships (the `eol-retire` job — see below);
- has its maintenance-line **publish/CI disabled** (the `preflight` gate refuses
  to publish a push on an out-of-window line — see below).

What stays: the **version tags and GitHub Releases** for EOL versions **remain
available** — only the future-hotfix branch is removed. Already-published images,
charts, and binaries are never unpublished.

**Worked example.** At **v1.6.x** current, the only supported line is
`release/1.6.x`. Shipping v1.6.0 retired `1.5.x`: `release/1.5.x` was deleted,
`v1.5.*` tags and Releases stay up. No older line was ever kept — a minor line's
support ends the moment the next minor ships.

**Enforcement.** The support window is enforced on both halves of the EOL
policy, sharing one piece of window math
(`.github/scripts/release-preflight.mjs`, `SUPPORTED_MINOR_LINES` — single
source of truth):

- **Passive (publish refusal).** The maintenance-release `preflight`
  (`supportWindowProblem`) refuses a push to a `release/<major>.<minor>.x` line
  that is 1+ minor(s) behind the current minor (derived from the stable `v*` tag
  set) — **before** any artifact publishes, independent of how green the commit
  is. An out-of-window line takes no further hotfixes.
- **Active (branch retirement).** When a NEW minor actually ships, the
  `eol-retire` job in `release.yml` deletes the maintenance branch that just
  fell out of the window **automatically** — no manual maintainer step. It runs
  only after a successful new-version publish, computes the line via
  `retireLineForPublish` (the same `SUPPORTED_MINOR_LINES` window: publishing
  `1.6.0` retires `release/1.5.x`, the line it just superseded), and deletes
  that `release/X.W.x` branch iff it exists. Guards: it retires **at most one**
  line and **only on a minor open**
  (`X.Y.0`, `Y>0`) — patches, major bumps, stable backports, and prereleases
  retire nothing; it deletes **only** a provably out-of-window branch that
  exists (idempotent — an already-absent branch is a clean no-op), with a
  `supportWindowProblem` cross-check before the destructive call; and it is
  **fail-open** — the release has already published, so any deletion failure
  (token, protection, network) logs loudly and the step still succeeds,
  leaving a one-line manual `git push origin --delete release/X.W.x` as the
  fallback. The job needs `RELEASE_PAT` — see the ruleset note below for why
  `contents:write` alone is not enough.

The maintenance branches are **not** unprotected. The repository ruleset
*"release maintenance lines"* targets `refs/heads/release/*.x` and is `active`:

- `deletion` — the branch cannot be deleted.
- `non_fast_forward` — no force-push; history is append-only.
- `required_status_checks` — 12 contexts must pass before a backport merges:
  `check`, `lint`, `forbid-skip`, `probe`, `roundtrip (promql)`,
  `roundtrip (logql)`, `roundtrip (traceql)`, `chart-validate`, `coverage`,
  `mutation`, `profile`, and
  `property (PromQL + LogQL + TraceQL, rapid N=500)`. This is not a subset of
  `main`'s seventeen: it drops the PR-hygiene and merge-gate-only contexts
  (`pr-body`, `forbid-deferral`, `CodeQL`,
  `agpl-clean`, `config-docs`, `link-check`, `schema-ddl`, `strict-scan`,
  `ch-server-safety`, `quickstart`) and adds the three `roundtrip` legs, `profile`, and
  `mutation`, none of which `main` requires as a status check. On both main and
  maintenance-line pull requests `mutation` is diff-scoped; `release.yml`'s preflight
  de-gates it from the publish that follows such a merge because the candidate
  already passed the required aggregate (see the
  [de-gated lanes table](#de-gated-lanes-on-the-publish-path)).

There is no `creation` rule, so cutting a **new** line (`git push origin
v1.11.1^{}:refs/heads/release/1.11.x`) needs no bypass. The single bypass actor
is the `admin` RepositoryRole in `always` mode, which is why `eol-retire` needs
`RELEASE_PAT`: an admin-owned PAT inherits the admin role and bypasses the
`deletion` rule (GitHub records this as `Bypassed rule violations`), whereas the
default `GITHUB_TOKEN` acts as `github-actions[bot]` — write, never admin — and
is refused. The `compatibility/*` lanes are not a status check on either
branch: on a maintenance line, as on `main`, the four required heads
(`prometheus`, `loki`, `tempo`, `prometheus-forced-route`) are release gates
enforced by `release.yml`'s preflight (`RELEASE_REQUIRED_CHECKS`) on the commit
being published, as are the substrate lanes (`compose-smoke`, `dashboard`),
which gate no pull request anywhere; the `prometheus-floor` and
`promql-surface` probes are advisory there too.

EOL retirement never unpublishes anything: the `v<major>.<minor>.*` git tags and
their GitHub Releases — and the already-pushed images, charts, and binaries —
stay available; only the future-hotfix branch is removed.

## Dev / prod parity

Local development reads the same env vars and connects to the same
ClickHouse / OTel collector shapes as production. `docker compose --profile grafana up`
or `just e2e-up` (k3d) spin up the full stack — ClickHouse, the OTel
collector, and Grafana — so the development feedback loop exercises
the same code
paths the production deployment will. The compatibility harnesses
(`compatibility/prometheus/`, `compatibility/loki/`,
`compatibility/tempo/`) run the same docker-compose stacks against
reference Prom / Loki / Tempo for differential parity.

Time, locale, and clock sources are not mocked in cerberus's own code
path — `time.Now()` calls are real, and date formatting always uses
UTC. Neither the cerberus container's timezone nor the ClickHouse
server's `timezone` changes which instants a query reads: every absolute
time bound and evaluation anchor is emitted as
`parseDateTime64BestEffort('YYYY-MM-DD HH:MM:SS.NNNNNNNNNZ', 9)`, whose
`Z` designator pins the literal to UTC, and the remaining time
predicates bind epoch values (`fromUnixTimestamp64Nano(...)` and
friends). An instant before 1900-01-01, which that literal cannot name, is
emitted as `fromUnixTimestamp64Nano(toInt64(<Unix nanoseconds>))`, and a
metadata or exemplar window bound before it compares
`toUnixTimestamp64Nano(TimeUnix)` with Int64 nanoseconds. Day-boundary
functions (`toStartOfDay` over the DELTA-prefix buckets and their
materialized view) evaluate in the ClickHouse server's
timezone, on the query side and the ingest side alike. PromQL's date
functions (`hour()`, `day_of_week()`, …) evaluate in UTC.

## Logs

Logs are written as an event stream — see
[`observability.md`](observability.md#logging) for the full contract
(stderr stream shape, OTLP bridge, slog attribute conventions).

## query_log mining

Every data-plane query cerberus runs stamps the ClickHouse `query_id` with a
per-dispatch id of the form `<trace id>-<span id>-<counter>` (always on, no
flag). The cerberus trace id is the leading **prefix**, so each row in
`system.query_log` still joins back to the cerberus trace — while the span id
and a process-global counter keep the id **unique per CH dispatch**, so the
many concurrent queries a single trace fans out (a Grafana dashboard loading
panels, a vector-join / fan-out PromQL) never collide on the same `query_id`
(which ClickHouse would reject with code 216, "Query with id = X is already
running"). With the optional DARK flags from
[`configuration.md`](configuration.md#clickhouse-optimizations), operators also
get the join keys to cluster and rank cerberus's SQL by cost. The async
performance-corpus reconciler (`CERBERUS_CH_OPT_CORPUS_ENABLED`) automates
exactly this join — it records the same per-dispatch `query_id` cerberus stamps
and matches it back against `system.query_log`; see
[`clickhouse-optimizations.md`](clickhouse-optimizations.md#the-systemquery_log-performance-corpus-reconciler).

Join a cerberus trace to its ClickHouse execution (match on the trace-id
prefix — one trace maps to many per-dispatch `query_id`s):

```sql
SELECT query_id, query_duration_ms, memory_usage, read_rows, read_bytes, query
FROM system.query_log
WHERE type = 'QueryFinish'
  AND query_id LIKE '<cerberus trace id>-%'
```

Top query shapes by p99 latency (cluster by ClickHouse's normalized hash):

```sql
SELECT
    normalized_query_hash,
    count() AS runs,
    quantile(0.99)(query_duration_ms) AS p99_ms,
    any(query) AS sample
FROM system.query_log
WHERE type = 'QueryFinish' AND event_time > now() - INTERVAL 1 DAY
GROUP BY normalized_query_hash
ORDER BY p99_ms DESC
LIMIT 20
```

Top shapes by peak memory:

```sql
SELECT
    normalized_query_hash,
    count() AS runs,
    max(memory_usage) AS peak_bytes,
    any(query) AS sample
FROM system.query_log
WHERE type = 'QueryFinish' AND event_time > now() - INTERVAL 1 DAY
GROUP BY normalized_query_hash
ORDER BY peak_bytes DESC
LIMIT 20
```

With `CERBERUS_LOG_COMMENT_SHAPE=true`, every query also carries a compact,
literal-free cerberus shape id in `log_comment` (`cerb:<root>[;mod...]`), so you
can pivot on the cerberus-assigned shape rather than ClickHouse's literal-
sensitive hash — and filter to cerberus traffic with `log_comment LIKE 'cerb:%'`:

```sql
SELECT
    log_comment AS shape,
    count() AS runs,
    quantile(0.99)(query_duration_ms) AS p99_ms,
    max(memory_usage) AS peak_bytes
FROM system.query_log
WHERE type = 'QueryFinish'
  AND log_comment LIKE 'cerb:%'
  AND event_time > now() - INTERVAL 1 DAY
GROUP BY log_comment
ORDER BY p99_ms DESC
LIMIT 20
```

Condition-cache effectiveness (once `condition_cache` is enabled — `auto` turns
it on for servers >= 25.3):

```sql
SELECT
    any(log_comment) AS shape,
    sum(ProfileEvents['QueryConditionCacheHits']) AS cache_hits,
    count() AS runs
FROM system.query_log
WHERE type = 'QueryFinish'
  AND log_comment LIKE 'cerb:%'
  AND event_time > now() - INTERVAL 1 DAY
GROUP BY normalized_query_hash
ORDER BY cache_hits DESC
LIMIT 20
```

The async performance-corpus reconciler (`CERBERUS_CH_OPT_CORPUS_ENABLED`)
persists exactly this `(shape-id, opts, timings)` join to a durable JSONL sink
so the corpus survives `query_log` TTL eviction and is minable offline. See
[`clickhouse-optimizations.md`](clickhouse-optimizations.md#the-systemquery_log-performance-corpus-reconciler)
for its config and row shape.

## Admin commands

Cerberus has no embedded admin REPL. Schema operations are owned by
ClickHouse directly (run `clickhouse-client` against the cluster);
config changes happen by env-var update + process restart. The `gh pr
merge --squash --delete-branch` flow is the source of truth
for operator-driven changes to the binary.

---

For the rationale behind these choices — alternatives considered, incidents, measurements — see [operations.background.md](operations.background.md).
