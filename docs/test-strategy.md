# Test strategy

Cerberus is tested in 14 layers, ordered roughly cheapest-and-fastest
to slowest-and-most-realistic. Each layer pins a different class of
contract: AST shape, plan-IR invariants, optimizer behaviour, emitted
SQL bytes, semantic equivalence under chDB execution, function-surface
parity, HTTP wire conformance, process lifecycle, browser UX,
deterministic failure-mode resilience, performance ceilings,
compute-fan-out guards, and live-stack chaos resilience.

This document is the canonical map of what each layer covers, where
the tests live, which CI gates run them, and how to add a new test
inside each layer.

## At a glance

| Layer   | Name                                       | Lives in                                                                                                                                                                                                                                                                      | Catches                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              | Misses                                                                                                                                                                                                                                                                                                                                             |
| ------- | ------------------------------------------ | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| 1       | Parser smoke / AST-shape pinning           | `internal/{promql,logql,traceql}/parser_*_test.go`                                                                                                                                                                                                                            | Upstream parser renames a field, swaps an enum, changes a root-node type after a fork rebase                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         | Semantic divergence below the AST surface                                                                                                                                                                                                                                                                                                          |
| 2a      | chplan IR snapshots in TXTAR               | `test/spec/<head>/*.txtar` (`-- chplan --` sections)                                                                                                                                                                                                                          | Lowering regressions that don't change emitted SQL bytes                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             | Optimizer changes that preserve emitted SQL and rows                                                                                                                                                                                                                                                                                               |
| 2b      | Lowering edge cases                        | `internal/{promql,logql,traceql}/lower_*_test.go`                                                                                                                                                                                                                             | Edge inputs (NaN, empty matrix, scalar coercions) that don't appear in golden fixtures                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               | Combinatoric blow-up — keep table-driven                                                                                                                                                                                                                                                                                                           |
| 3       | chplan IR invariants                       | `internal/chplan/{equal,walk}_invariants_test.go`                                                                                                                                                                                                                             | `Equal()` false-positives / negatives; `Walk` / `Children` ordering drift; pointer-identity                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          | Lowering bugs — IR is generic                                                                                                                                                                                                                                                                                                                      |
| 4       | Optimizer rule properties                  | `internal/optimizer/{rule_interaction,termination,decision_pins,regression_bank}_test.go`                                                                                                                                                                                     | Rule-pair commutation, non-termination, mis-rewrites, decision-pin regressions                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       | Cross-rule chDB row drift (covered by Layer 6 chDB property)                                                                                                                                                                                                                                                                                       |
| 5       | chsql Frag + QueryBuilder goldens          | `internal/chsql/{frag_goldens,query_builder_invariants,emit_node_goldens}_test.go`                                                                                                                                                                                            | Frag render shape, slot-ordering invariants, append/replace semantics, Build idempotency                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             | SQL that compiles but executes incorrectly — covered by Layer 6                                                                                                                                                                                                                                                                                    |
| 6a      | PromQL chDB roundtrip                      | `test/spec/promql/*.txtar` + `internal/promql/lower_test.go`                                                                                                                                                                                                                  | Pre-optimizer and post-optimizer row drift, plus live reference parity                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               | Behaviour outside the seeded corpus                                                                                                                                                                                                                                                                                                                |
| 6b      | LogQL chDB roundtrip                       | `test/spec/logql/*.txtar` + `internal/logql/lower_test.go`                                                                                                                                                                                                                    | Same as 6a for LogQL                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 | Same as 6a                                                                                                                                                                                                                                                                                                                                         |
| 6c      | TraceQL chDB roundtrip                     | `test/spec/traceql/*.txtar` + `internal/traceql/lower_test.go`                                                                                                                                                                                                                | Same as 6a for TraceQL                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               | Same as 6a                                                                                                                                                                                                                                                                                                                                         |
| 6d      | Function-surface parity ledger             | `test/surface-parity/`, `test/rejection-parity/`, `test/oracle/inventory/`                                                                                                                                                                                                    | A symbol cerberus fails to lower (wrong-reject) or answers when the reference rejects (wrong-accept)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 | Whether an accepted symbol returns the *right rows* (Layer 6a-c)                                                                                                                                                                                                                                                                                   |
| 6e      | Strict-scan differential (real CH)         | `test/spec/strictscan_integration_test.go` + `test/spec/metadata_endpoints_realch_integration_test.go` + `internal/routerrules/realch_integration_test.go` + `internal/optcorpus/{queryexit,enummigrate}_realch_integration_test.go`                                          | Emit-type bugs where chDB coerces a column (UInt8/UInt64 -> `*float64`) but prod clickhouse-go strict-scans and 502s. The router-corpus arm extends this to the OFFLINE corpus WRITE + READ seams e2e never touch (#1064). The metadata-endpoints arm covers the non-matrix Loki/Prometheus label-values + index-stats/volume + metadata decoders (`QueryLabelSets` / `QueryIndexStats` / `QueryStrings` / `QueryIndexVolume` / `QueryMetricMeta`), which bypass `engine.QueryPlan` entirely and previously had no fixture corpus at all (#1634). The optcorpus arms cover the two seams a fake passes SILENTLY: a `system.query_log.type` predicate naming a non-member (ClickHouse coerces the comparison to String and matches nothing), and a deployed `exit_status` Enum8 narrower than the member set the binary writes (`CREATE TABLE IF NOT EXISTS` is a no-op against an existing table, so every batch is rejected with `unknown element`) | TraceQL metrics-pipeline fixtures (`rate()` / `count_over_time()` stages): production sends those through `metricsLang`'s own wrap, not the search wrap this lane reconstructs, so their pre-wrap SQL classifies non-matrix; compat-traceql is their real-CH coverage. Tempo search rows are in scope. Rows that scan but are *wrong* (Layer 6a-c) |
| 6f      | Connection-teardown differential (real CH) | `internal/chclient/conn_teardown_integration_test.go`                                                                                                                                                                                                                         | Whether a pooled connection SURVIVES a cursor teardown: clickhouse-go releases a connection when its query ends on a live context and destroys the socket when it ends on a cancelled one, and the difference is asserted from both ends — the driver's pool census and the server's own record of which TCP connection ran each statement plus its live TCP-session count, read over an independent observer client. The probe pins `max_block_size` so the result streams past the driver's block-buffer depth: with a single block the driver's teardown select is a coin flip, and the arms stop diverging                                                                                                                                                                                                                                                                                                                                       | Which callers use the contract (Layer 10 pins the prom handler seam); the ordering inside `CloseCursor` itself (unit tests). It rides the required `strict-scan` lane, so a real-CH teardown regression blocks the merge; the Layer 8 / Layer 10 pins on the `check` lane hold the ordering and startup sequencing independently of a live server  |
| 7       | HTTP handler conformance                   | `internal/api/{prom,loki,tempo}/conformance_test.go`                                                                                                                                                                                                                          | Wire-format drift, error envelope shape, header pins, range-param parsing, admission control                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         | Real-network failure modes (Layer 10) and UX flows (Layer 9)                                                                                                                                                                                                                                                                                       |
| 7b      | Consumer-corpus replay                     | `test/consumer-corpus/`                                                                                                                                                                                                                                                       | Consumer-decode drift on captured Grafana request shapes (proto envelopes, bare JSON, drilldown queries)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             | Shapes Grafana hasn't been observed sending — crawler mines captures                                                                                                                                                                                                                                                                               |
| 8       | System / process lifecycle                 | `internal/config/`, `internal/api/health/`, `cmd/cerberus/`, `internal/telemetry/`, `schema/ddl/`, `test/regression/{telemetry_provider_ordering,ch_conn_lifetime_margin}_test.go`                                                                                            | Env-var contract, `/readyz` TTL coalescing, OTel telemetry attributes, signal-driven shutdown                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        | Cross-process behaviour — Compose / k3d (Layer 9)                                                                                                                                                                                                                                                                                                  |
| 9       | Playwright UX flows                        | `test/e2e/playwright/*.spec.ts`                                                                                                                                                                                                                                               | Grafana Explore / Logs / Trace panel request sequences against cerberus's three datasource APIs                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      | Pure backend logic — Layers 1–8                                                                                                                                                                                                                                                                                                                    |
| 10      | Chaos / failure-mode (deterministic)       | `internal/{chclient,api/{prom,loki,tempo,admit}}/chaos_test.go`, `test/regression/{goleak,cursor_teardown_order}_test.go`                                                                                                                                                     | CH-failure, mid-stream cursor faults, goroutine leaks, panic-mid-handler slot release, CH-disconnect circuit breaker (stubbed-querier injection), cursor-close-before-cancel ordering at the HTTP seam                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               | Long-tail platform-specific failures; real-deployment fault behaviour (Layer 13)                                                                                                                                                                                                                                                                   |
| 11      | Perf benchmarks + alloc regressions        | `internal/*/*_bench_test.go`                                                                                                                                                                                                                                                  | Allocation count regressions per pipeline stage; bounded-RSS streaming cursor                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        | Wall-clock perf regressions — left to `perf-benchmark.yml` benchstat                                                                                                                                                                                                                                                                               |
| 12      | Compute fan-out guards                     | `internal/perf/fanout`, `test/perf/` (scaling harness; cardinality / wall / decision ratchets)                                                                                                                                                                                | Upward fan-factor regression, a new unbounded shape (`CrossJoin` / uncapped `WITH RECURSIVE`), super-linear scaling                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  | A fan-out in a construct with no guard and no fixture (the nightly profiler)                                                                                                                                                                                                                                                                       |
| 13      | Live-stack chaos (real faults)             | `.github/scripts/chaos-run.mjs`, `test/e2e/chaos/manifests/`                                                                                                                                                                                                                  | Resilience contracts under REAL faults against the k3d stack: CH-outage breaker trip + recovery, query-timeout breaker-neutrality, replica resilience, admit shed, network partition                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 | Pure backend logic (Layers 1-8); steady-state UX (Layer 9) — chaos is fault-injection only                                                                                                                                                                                                                                                         |
| 14      | Migration-scenario e2e (scheduled)         | [`docs/migration-testing.md`](migration-testing.md) (harness under `test/e2e/migration`; Tier-0 offline scenarios driven by godog + `test/e2e/migration/cmd/scenarios`; Tier-1 substrate assertions build-tagged `migration_tier1`, its structural pins in `test/regression`) | The operator migration journey per archetype: offline harvest/explain/classify/rulegraph/gate correctness, live query-result parity (`cerberus migrate verify` diverge-count zero) over a Tier-1 stack whose reference Prometheus/Loki/Tempo, shared reference configs and ClickHouse tag are pinned and single-sourced, fed by one deterministic all-signal fixture written to both sides and read back over a seeder-published closed window (metric matrices, log entries and trace identities compared against an in-process oracle, plus a negative control that proves a disagreement is observable), ingest-bridge type reconstruction, schema/label/histogram fidelity, alert-firing parity via a real shadow ruler                                                                                                                                                                                                                          | Pure backend logic (Layers 1-13) — a workflow lane, not a code lane; a lowering/emitter bug reaches it only when an archetype corpus names that shape; customer topologies beyond the eight seeded archetypes                                                                                                                                      |

## CI gates

Cerberus runs a fixed **two-tier** test fence (#2230) — see
[`operations.md`'s "Two-tier test fence"](operations.md#two-tier-test-fence-merge-gate-vs-release-gate)
for the design rationale. Every ordinary PR waits on the **merge gate**: the
seventeen **required** status checks on `main` — `check`, `lint`, `forbid-skip`,
`forbid-deferral`, `pr-body`, `chart-validate`, `probe`, `agpl-clean`,
`config-docs`, `link-check`, `schema-ddl`, `coverage`, `strict-scan`,
`ch-server-safety`, `quickstart`, `CodeQL`, and `property (PromQL + LogQL +
TraceQL, rapid N=500)`. This is a small, fixed set chosen for speed and
build/correctness coverage, not a per-diff selection. One member of it is
inert on an ordinary pull request: `property (…)` posts an unconditional
green no-op there (`property.yml`; a context must post on every PR to be
requirable on `release/*`) and does its real work only as a release gate
below, so its green on a merge means the workflow ran, not that the
property suite did.

Everything else in this section's table short-circuits to a green no-op on
an ordinary pull request and a merge-group entry, and does its real work on
push-to-main, a maintenance `release/*.x` push, a nightly schedule, a manual
dispatch, or a `release/*` head-branch pull request. Within that set two
postures exist, and `release.yml` is the source of truth for which lane has
which. The **release gates** are the lanes named in its
`RELEASE_REQUIRED_CHECKS`: `roundtrip (<head>)`, the four required-posture
`compatibility/<head>` heads, `perf-guards`, `perf-nightly`, `compose-smoke`,
`dashboard`, `profile`, `migration-e2e` and the merge-gate contexts repeated
there; nothing publishes until each has posted a green check-run on the
commit being shipped. Every other heavy lane — the `integration (<head>)`
legs, `chdb-build`, `perf-benchmark`, `bwc-minio (*)`, `datashard (N=*)`,
`datashard-replica-affinity`, `agpl-oracle`, `post-merge-drift`'s `drift` — carries
`release_posture: advisory` in `.github/ci-lanes.json` and blocks nothing:
it is a measurement, not a gate. The heaviest of them (`compose-smoke`,
`dashboard`, `profile`) boot real substrate (a compose stack per shard, a k3d
cluster per shard, a chDB walk of the whole executable corpus), which is why
they run on the merge commit rather than on every PR. `mutation` is the one exception with a real,
non-blanket per-PR mechanism: rather than a blanket no-op, it keeps a
diff-scoped selection (only the gremlins phases whose package the PR touched)
for early author-time signal. It is not required on `main` and not required
on the publish path (`release.yml` de-gates it); the one place it is a
required status check is a pull request into a `release/*.x` maintenance
line, whose ruleset lists it — see
[`operations.md`'s maintenance-lines section](operations.md#maintenance-lines-hotfix-backports).
The gate moved; it did not disappear.

`quickstart` is the required, one-stack Compose canary. On every main push and
every non-documentation pull request and merge-group projection it checks out the
exact proposed SHA, proves the tree is clean, executes the repository-root
README command with the exact `docker compose --profile grafana up --wait` argument vector, and
probes liveness, readiness, the published Grafana root, Grafana's database,
the three provisioned datasource records, one exact seeded query through each
Grafana datasource proxy, and every actual target expression in the provisioned
home dashboard through its named proxy. The
root README is always in scope even though it is Markdown. An empty or
uncomputable diff runs;
selector failure, missing output, a skipped/cancelled/timed-out selected run,
or teardown failure makes the stable `quickstart` context red. Documentation-
only changes short-circuit only after that explicit successful decision. The
lane registry models this as the first-class `non_documentation` posture, not a
set of impact-package globs: a non-documentation path already owned by another
lane must still select this canary. Non-PR runs use a unique concurrency group,
so rapid main pushes cannot replace a pending canary before it starts.

The exhaustive `compose-smoke` Playwright matrix remains a release gate. It
short-circuits on every ordinary pull request because repeating the same stack
boot per browser shard would duplicate `quickstart` and restore the long merge
tail. Pushes, nightly/manual qualification, and `release/*` pull requests still
run it in full; `.github/scripts/compose-smoke-scope.mjs` owns and tests that
event policy. Every other job below is
informational — it runs (push-to-main, nightly, or dispatch) and reports,
but a red result does not block a merge. Informational does **not** mean
tolerated: a red informational lane is a real failure to fix, it is just
not wired as a branch-protection gate (typically because it needs the chDB
substrate, a Docker stack, or a soak streak before promotion).

Replaceable deep-test workflows coalesce only a `push` or `schedule` run whose
ref is exactly `refs/heads/main`. Main pushes share one `latest-main-push`
group; scheduled runs key their group by the exact cron expression. A routine
push therefore cannot erase nightly-only coverage, and two differently scoped
schedules cannot erase each other. Every pull request, merge group, manual
dispatch, reusable-workflow call, maintenance branch, tag, release event, and
unknown event/ref pair receives a unique run-id group. The exhaustive E2E
workflow (`e2e.yml`) is enrolled in the queue-coalesced tier below: its main
pushes share `latest-main-push`, its nightly keys on its cron, and every pull
request, `release/*.x` push and dispatch keeps a unique run-id group, as do its
job-level groups. The required `quickstart`, post-merge generated-artifact
drift, core gates, publication, stateful mirroring, and monitors are explicit
negative controls.
`.github/scripts/main-coalescing.mjs` binds the enrolled workflow expressions
to the lane registry, and its tests exercise the cancellation decision table.
Its `QUEUE_COALESCED_WORKFLOWS` tier separates the two halves of "coalesced":
a member keeps the shared latest-main group, so a superseded run is still
replaced while it is pending, but carries a literal `cancel-in-progress: false`
so a run already executing is never killed.

Enrollment in that tier is a per-workflow decision, not a default. Each enrolled
workflow answers one ordered pair of questions, and the recorded answer is what
puts it in `QUEUE_COALESCED_WORKFLOWS` or in `CANCEL_COALESCED_WORKFLOWS`
beside it: first, does the trunk permanently lose a record the successor will
not restore (yes for any lane that posts a durable per-commit check-run; no
only for `codeql`, whose code scanning surfaces just the latest analysis for a
ref); second, is the measured loss material? Only a lane answering yes to both
is queue-coalesced. The check requires the two tiers to partition the
enrollment exactly, so a new enrolled workflow cannot inherit mid-flight
cancellation as an unexamined default. See
[test-strategy.background.md](test-strategy.background.md#why-some-main-push-lanes-are-queue-coalesced-rather-than-cancelled)
for the measurement behind the tier and what the flip does and does not cost.

One subtlety on the three `compatibility/<head>` checks: each gates in two
layers. The harness is *scored* — it accumulates per-case results into
`compat-score.json` plus a per-case roster in `compat-cases.json`, and exits
0 even when an individual case diverges
([#503](https://github.com/tsouza/cerberus/pull/503)), so the harness step
alone reddens the job only on infrastructure breakage. The gate is the step
after it: `.github/scripts/compat-ratchet.mjs` compares the run's roster
against the committed per-head roster in
`compatibility/parity-baseline/` and **fails the required job on any
case that moved** — a recorded case that now diverges, a recorded case that
stopped running, a new case that diverges on arrival, or a new case that
passes but is not yet recorded. Because it gates on case *identity* rather
than on a count, a regression cannot hide behind an unrelated case that
started passing in the same run.
`compatibility/prometheus-forced-route` runs the harness with
`FAIL_ON_DIFF=1`, hard-failing inside the harness step itself.
See [`compatibility.md`](compatibility.md#parity-regression-ratchet-the-gate)
for the rosters themselves and the procedure for moving one.

| Gate                                        | Workflow (job)                                                                                                                                           | Trigger                                                                  | Required? | Scope                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| ------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------ | --------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `check`                                     | `ci.yml` (`check` over `check-test` + `check-build`)                                                                                                     | PR + queue + push                                                        | Required  | `just test-unit` (`go test -race ./...`) and, concurrently, `just build` + `just vet-tagged` + the oracle module + the `go mod tidy` drift gate. Default-tag lanes: 1, 2a, 2b, 3, 4, 5, **6d** (surface / rejection / inventory parity ratchets), 7, 7b stub, 8, 10, 11, 12 solver-decision ratchet                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `lint`                                      | `ci.yml` (`lint`)                                                                                                                                        | PR + queue + push                                                        | Required  | `golangci-lint` v2 + `go fix` fixed-point check + `go-arch-lint` + `actionlint` + `commitlint` (PR) + `markdownlint-cli2` + `eslint` over every `*.mjs` (`eslint-run.mjs`) + `doc-refs` + the Layer-14 story/scenario coverage ratchet + DCO sign-off (`dco`, PR)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `forbid-skip`                               | `ci.yml` (`forbid-skip`)                                                                                                                                 | PR + queue + push                                                        | Required  | `t.Skip*`, "not implemented" in prod code, soft-assertion / silent-recover, escape-hatch patterns, `should_skip` overlay, scenario-suppressing `.feature` tags + godog skip routes, regex self-test, doc-count gate (`doc-counts.mjs`), auto-labeler self-tests (`pr-type-label.mjs --self-test`, `issue-label.test.mjs`), the CI lane registry contract (`ci-lane-contract.mjs`), and — enrolled in `.github/ci-lanes.json` as lane `ci.semantic-conformance` — the Semantic Conformance Framework's own merge fence: `just semantic-check` (model schema/reference/cycle/assurance), `semantic-lane-check` (lane requiredness vs the captured ruleset snapshot), `semantic-evidence-check` (every binding's `test_ref` resolves to a real identity in one of six systems — a property-shape roster entry, a TXTAR fixture and section, a surface-parity symbol, a rejection-parity site, an oracle-inventory row, or a source path: an existing file, a `file:TestName` that declares `func TestName(`, a `file#token` the file contains, or a directory holding `.go` files — and a `test_ref` no scheme can parse is itself dangling), `semantic-report-check` (`docs/semantic-conformance.{md,json}` freshness), and `semantic-guide-check` (`docs/semantic-guide.{md,json}` freshness) — assures the ENROLLED contracts in `test/semantic/contracts.json` have live, non-dangling evidence and a fresh report; it says nothing about behavior no contract has been written for yet (see `docs/semantic-conformance.md`'s own "Scope and denominator" section)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `forbid-deferral`                           | `forbid-deferral.yml` (`forbid-deferral`)                                                                                                                | PR (incl. edited) + queue + push                                         | Required  | The change's own additions — PR description, commit messages in its range, `+` lines of its diff — scanned for the marker classes in `DEFERRAL_MARKERS` (`.github/scripts/forbid-deferral.mjs`); each hit must cite an OPEN issue (not a pull request) in its scope: a heading's whole section, a paragraph otherwise, `CITATION_WINDOW_LINES` in a diff. Its own workflow, so `edited` re-runs it on a corrected description. A cited number the API cannot resolve is separated from one that names nothing by a one-per-run capability probe (repository read, then issue-list read), so a token without `issues: read` fails as a permission fault instead of as the author's prose. Pinned by `forbid-deferral.test.mjs` + `test/regression/forbid_deferral_trigger_test.go` + `test/regression/forbid_deferral_permission_test.go`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `pr-body`                                   | `pr-hygiene.yml` (`pr-body`)                                                                                                                             | PR (incl. edited) + queue + push                                         | Required  | Rejects a pull request whose description is empty or a stub (`.github/scripts/pr-body-check.mjs`): boilerplate that carries no description — the AI footer, `Co-authored-by:` trailers, HTML/template comments, image-only lines — is stripped, and the remainder must be at least `MIN_CHARS` of meaningful text and not a lone placeholder token. Only the `pull_request` event carries a body in its payload; on the queue and on a push the description is resolved from the head commit's associated pull request through `forbid-deferral`'s own resolver, so the two gates cannot drift on what "the description" is. A commit with NO associated pull request passes — it has no description to be a stub — and `pr-body-check.test.mjs` drives the real resolver to pin that the exemption keys off its origin label rather than off emptiness                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `update-golden-guard`                       | `update-golden-guard.yml` (`update-golden-guard`)                                                                                                        | PR (opened/sync/reopened/ready_for_review) + queue + `update-golden` run | Info      | Not a required status check on `main` (absent from the seventeen-check required list above) nor on a `release/*.x` maintenance-line PR (a separate ruleset), and not named in `release.yml`'s `RELEASE_REQUIRED_CHECKS`, so it runs and reports on every PR but a pending or red run does not itself block a merge through GitHub's branch-protection mechanism. Closes the #2350 race: `update-golden.yml` can be dispatched against an open PR's own branch, and nothing previously stopped that PR from merging (deleting its branch) while the dispatch was still regenerating, silently losing the already-computed diff. Takes a single snapshot of the Actions API (`.github/scripts/update-golden-guard.mjs`) for an `update-golden.yml` run whose `run-name: update-golden[<branch>]` names this PR's head branch and is `requested`/`queued`/`in_progress`; fails immediately rather than blocking if one is found, and never reads the run's own conclusion — a finished dispatch is no longer a race hazard whatever it concluded. The `workflow_run` trigger (requested/completed, for `update-golden.yml` itself) is what closes the loop without blocking a runner: it creates a fresh `update-golden-guard` check-run through the Checks API straight on the affected PR's head SHA — the same object, name and app as the `pull_request` job's own check-run, so GitHub's newest-check-run-wins rule supersedes a failed-fast one with no new push needed (a commit status under the same name would not: statuses and check-runs are distinct objects). That check-run is in progress while a dispatch is in flight, a failure naming the run when the dispatch that just completed did not conclude `success` (a cancelled or failed regeneration pushed nothing, so the goldens are still stale), and success otherwise. On a merge queue the merge moves off the pull request onto a projected trunk, so the `merge_group` run resolves the queued PR from the group's own `gh-readonly-queue/<base>/pr-<n>-<sha>` ref and takes the identical snapshot against that PR's head branch — a free pass there would widen #2350's window to the whole of merge-group CI rather than close it, and an unparseable ref fails rather than certifies. A merge-group snapshot that fails does not self-heal onto the queue's own ephemeral commit the way the pull_request path does (see the mjs file header); today that is moot in practice since this check is Info-only, not required, so its state has no effect on whether a queue entry proceeds — the reasoning targets the check's intended eventual role. Pinned by `update-golden-guard.test.mjs`, which also runs the script end-to-end against a stub API using the env block read out of the workflow itself                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `probe`                                     | `chdb.yml` (`probe`)                                                                                                                                     | PR + queue + push + nightly                                              | Required  | chDB driver sanity (`TestChDBProbe`) + `just test-chdb` (api-handler + Layer 7b chdb lane + the `system.query_log` Enum8 resolution probe behind the optimizer corpus reconciler)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `roundtrip (promql)`                        | `chdb.yml` (`roundtrip-promql` aggregator)                                                                                                               | PR + queue + push + nightly                                              | Release   | Pre-optimizer `test/spec/promql` and post-optimizer `internal/promql` chDB execution plus live reference parity, using `chdb` (Layer 6a). Sharded across separate runners since #2629 — each shard still fans out a couple of in-runner processes (`chdb-roundtrip.mjs`'s `FANOUT.promql`) — with an aggregator posting the exact status-check name the shard matrix itself does not. No-op on an ordinary PR / merge-group entry (`run_heavy`); real on push / schedule / dispatch / a `release/*` PR                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `roundtrip (logql / traceql)`               | `chdb.yml` (matrix)                                                                                                                                      | PR + queue + push + nightly                                              | Release   | Pre-optimizer `test/spec/<head>` and post-optimizer `internal/<head>` chDB execution plus live reference parity for both heads, using `chdb,agpl_oracle,chdb_agpl_oracle` (Layer 6b-c). No-op on an ordinary PR / merge-group entry (`run_heavy`); real on push / schedule / dispatch / a `release/*` PR                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `compatibility/prometheus`                  | `compatibility.yml` (`compatibility/prometheus`)                                                                                                         | PR + queue + push + nightly + disp.                                      | Release   | PromQL differential vs two reference Prometheus servers, default flags and `promql-unquoted-utf8-names` (`prometheus/compliance` harness, one run and parity head each: `prometheus`, `prometheus-unquoted-names`), the declared-differences check (`compatibility/prometheus/declared-differences.json`), and parity-regression ratchets vs `compatibility/parity-baseline/`. No-op on an ordinary PR / merge-group entry (`run_heavy`); real on push / schedule / dispatch / a `release/*` PR                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `compatibility/loki`                        | `compatibility.yml` (`compatibility/loki`)                                                                                                               | PR + queue + push + nightly + disp.                                      | Release   | LogQL differential vs reference Loki + `loki:pkg/logql/bench` corpus (module cache) + parity-regression ratchet vs `compatibility/parity-baseline/`. No-op on an ordinary PR / merge-group entry; real on push / schedule / dispatch / a `release/*` PR                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `compatibility/tempo`                       | `compatibility.yml` (`compatibility/tempo`)                                                                                                              | PR + queue + push + nightly + disp.                                      | Release   | TraceQL differential vs reference Tempo (cerberus-owned TXTAR corpus), two transport arms — HTTP (`diff`) and gRPC/h2c `StreamingQuerier` (`diff-grpc`, #1453) — each with its own parity-regression ratchet vs `compatibility/parity-baseline/` (`heads.tempo` / `heads.tempo-grpc`). No-op on an ordinary PR / merge-group entry; real on push / schedule / dispatch / a `release/*` PR                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `quickstart`                                | `quickstart.yml` (`quickstart`)                                                                                                                          | non-doc PR + queue + push                                                | Required  | One clean projected-trunk checkout; exact repository-root `docker compose --profile grafana up --wait`; `/healthz`, `/readyz`, Grafana `/`, database health, canonical datasource metadata, exact seeded Prom/Loki/Tempo queries, and every provisioned home-dashboard target expression through Grafana; unconditional `down -v --remove-orphans`; fail-closed selector and rollup                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `compose-smoke`                             | `e2e.yml` (`compose-smoke`)                                                                                                                              | release PR + push + nightly                                              | Release   | Root Compose stack + Playwright dashboard catch-net and `compose` crawl (lean push, full release/nightly); ordinary pull requests use the required single-stack `quickstart` context instead                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `chart-validate`                            | `chart-ci.yml` (`chart-validate`)                                                                                                                        | PR + queue + push + dispatch                                             | Required  | Helm chart lint + `helm-docs` README drift gate + `kubeconform` render + render assertions (split PDBs / derived `GOMEMLIMIT`) + `ct lint` over `deploy/helm/cerberus`; short-circuits to a green no-op when no chart file changed, so it reports on every PR                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `compatibility/prometheus-forced-route`     | `compatibility.yml` (forced-route job)                                                                                                                   | PR + queue + push + nightly + disp.                                      | Release   | Corpus-wide proof that the solver route B (`CERBERUS_EVAL_ROUTE=sharded`) is byte-identical to route A vs reference Prom. No-op on an ordinary PR / merge-group entry; real on push / schedule / dispatch / a `release/*` PR                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `compatibility/promql-surface`              | `compatibility.yml` (`compatibility/promql-surface`)                                                                                                     | PR + queue + push + nightly + disp.                                      | Info      | Re-probes a **flag-ON** reference Prometheus over every `parser.Functions` symbol; asserts cerberus rejects nothing the reference accepts. Pins `test/surface-parity/inventory/` against drift (Layer 6d, live half). No-op on an ordinary PR / merge-group entry; real on push / schedule / dispatch / a `release/*` PR                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `compatibility/prometheus-floor`            | `compatibility.yml` (`compatibility/prometheus-floor`)                                                                                                   | PR + queue + push + nightly + disp.                                      | Info      | Same PromQL differential corpus as `compatibility/prometheus`, but against `clickhouse/clickhouse-server:26.3` — cerberus's minimum supported version (`versions.yaml` `min_clickhouse`) — instead of the 26.8 every other lane runs. Forces `internal/chopt`'s auto-picker to resolve every >26.3 feature OFF, so the SQL 26.3 resolves to (no `join_spill`, no `histogram_adaptive_aggregator_off`) executes end to end instead of the newer-server native paths every other substrate always takes. Gated by the same `compat-ratchet.mjs` against the same `compatibility/parity-baseline/` `prometheus` roster (#1500). This is the ONE deliberate exception to "every compatibility image tracks `versions.yaml`'s `chdb_substrate`": `.github/scripts/clickhouse-version-sync.mjs` check (f) reads this job's `CH_IMAGE` and asserts it equals `min_clickhouse` instead, so the exception is a tracked invariant rather than an unenforced drift point. No-op on an ordinary PR / merge-group entry; real on push / schedule / dispatch / a `release/*` PR                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `perf-guards`                               | `chdb.yml` (`perf-guards` + `perf-guards-shard`)                                                                                                         | PR + queue + push + nightly                                              | Release   | `just perf-chdb` (`go test -tags chdb ./test/perf/...`): the cardinality / scale-wall ratchets, per-construct scaling harness, and cycle-guards (Layer 12 chdb lanes). SHARDED across 8 runner processes over disjoint slices of the TXTAR corpus (`PERF_SHARD_INDEX` / `PERF_SHARD_COUNT`, partitioned by `test/perf/profile/shard.go`) because `TestCardinalityRatchet`'s runtime is a straight line in corpus size and chdb-go's one-session-per-process cache rules out in-process parallelism (#2002, #1987). `perf-guards` is the AGGREGATOR that posts the release-gate context; the matrix children report as `perf-guards-shard (n)`. No-op on an ordinary PR / merge-group entry (`run_heavy`); real on push / schedule / dispatch / a `release/*` PR                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `latency-gate`                              | `latency-gate.yml` (`latency-gate` + `latency-gate-measure` + `latency-gate-drift`)                                                                      | PR + queue + push + disp.                                                | Required  | Pre-merge latency gate (Layer 11, assurance layer 6 in `performance.md`): builds the previous release, the merge base and the head, runs every executable TXTAR fixture and every perf-nightly and perf-smoke sentinel shape on all three against real ClickHouse at the supported floor and the deployment line in interleaved rounds, and judges each shape's ClickHouse CPU and peak memory from `system.query_log` by a bootstrap threshold, a calibrated floor and, for a noisy shape, its calibrated noise bar; reports every shape against the release and fails a PR on a shape regressed against the merge base unless the head had ClickHouse do the merge base's own work or an accepted-cost review names it; on main, screens the per-commit series for slow drift and opens an issue per step                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `perf-profile`                              | `perf-profile.yml` (`profile`)                                                                                                                           | release PR + push + nightly + disp.                                      | Release   | Corpus-wide compute-fan-out profiler over every executable TXTAR fixture (EXPLAIN + per-subquery `count()` fan-factor); top-40 to step summary (Layer 12, Component B)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `perf-benchmark`                            | `perf-benchmark.yml` (`benchstat diff`)                                                                                                                  | PR (path-match) + weekly + dispatch                                      | Info      | benchstat wall-clock regression vs baseline (Layer 11). No-op on every pull request, including a path-matching one; real only on the weekly schedule or manual dispatch                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `dashboard`                                 | `e2e.yml` (`dashboard`)                                                                                                                                  | release PR + push + nightly + disp.                                      | Release   | k3d + cerberus + Grafana + Playwright full smoke + `k3d` crawl (Layer 9)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `chaos`                                     | `e2e.yml` (`chaos`)                                                                                                                                      | push + nightly + dispatch                                                | Info      | k3d live-stack fault injection — resilience contracts under real faults (Layer 13). Phase-1 on push; full set on nightly/dispatch                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `startup-bench`                             | `e2e.yml` (`startup-bench`)                                                                                                                              | push + nightly + dispatch                                                | Info      | cerberus reaches `/healthz` under 2 s against an inline ClickHouse                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `strict-scan`                               | `strict-scan.yml` (`strict-scan`)                                                                                                                        | PR + queue + push + nightly + disp.                                      | Required  | Strict-scan differential (Layer 6e): executes the matrix golden SQL corpus against a real ClickHouse (testcontainers) through the production strict scan, then runs the router-corpus WRITE + READ seams and the optcorpus query_log-predicate + exit_status-enum reconciliation arms; fails on any coercion error chDB hides. Also hosts the real-CH differentials that need a driver + server rather than chDB: TraceQL spans-scan resource bounds, the Tempo traces-scan WINDOW partition-pruning differential (#1509), solver memory apportionment, the route-B result differential (the IDENTICAL query answered via route A and forced route B against the same real ClickHouse through the real production emitter, since every other route-B test runs on chDB only or drives a fake emitter), the Loki + Prometheus metadata/label-values endpoints differential (one real case per endpoint through the real `loki.Handler` / `prom.Handler`, #1634), the histogram real-exporter-schema differential (native exp-histogram quantile + columnar-decode fall-back + classic-histogram bucket discovery against the REAL upstream `clickhouseexporter` table shapes, #1642), the connection-teardown pool census (Layer 6f), and the perf-smoke sentinel differential (#2370 PR 1: the real-CH memory-bounding guard for the #2364 incident class — drives the mounted production `prom` + `tempo` handlers over real HTTP at the scale each of #2364's root-cause mechanisms needs to actually engage, with the boot-resolved `engine.SettingsRules` a real deployment carries, and reads peak per-query memory AND the stamped per-query settings back from `system.query_log`; it boots one container per `smoke.ServerFloor` tier, so a mechanism gated above the repo-wide pinned image — `chopt.FeatureJoinSpill`'s 26.4 floor — is covered without moving any existing sentinel's baseline); the steps run on five parallel `strict-scan-shard` jobs, grouped by the Go packages they compile, and the `strict-scan` job aggregates them                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `regex-jit`                                 | `strict-scan.yml` (`regex-jit`)                                                                                                                          | PR + queue + push + nightly + disp.                                      | Info      | `test/regexjit`'s `integration`-tagged real-server corpus, beside `strict-scan` rather than inside it so neither lane's wall clock grows with the other's: cerberus-emitted PromQL and LogQL regex shapes (label matchers, `label_replace`, line filters, stream selectors, `duration()` / `bytes()` unwrap, the `regexp` parser, template regex functions) driven through the production `prom` / `loki` handlers on pinned 26.7 and 26.8 builds and the 24.8 floor. Requires the answers with `compile_regular_expressions` off, on, and at the default threshold to agree byte for byte, to equal Go-regexp references (Prometheus's matcher and `label_replace` expansion, Loki's line filter, `time.ParseDuration`, `humanize.ParseBytes`), and each shape to be compiled exactly when the corpus records it is                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| `query-log-union`                           | `strict-scan.yml` (`query-log-union`)                                                                                                                    | PR + queue + push + nightly + disp.                                      | Info      | Query-actuals query-log source (Layer 6e) on real servers — the supported floor and the first build maintaining `system.all_query_log`: two data shards behind a `Distributed` table and a server upgraded from the floor so its `query_log` rotates. Measures what the local log misses after the reader's connection fails over and after the rotation, that the native packet path already covers the dispatching process's own queries on every shard, that a remote child's log row is never taken for a query, that a routed request's shard statements are one observation of the request's total in another process, that an HTTP-protocol dispatch is observed from the log with its real totals rather than as a zero-row packet observation, and that the union finds the rest once — across repeated polls, union members, initiators and children — with stable one-row paging and no cluster-wide grant (`test/querylog`).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `ch-server-safety`                          | `strict-scan.yml` (`ch-server-safety`)                                                                                                                   | PR + queue + push + nightly + disp.                                      | Required  | `test/chserver`'s `integration`-tagged real-server probes, beside `strict-scan` rather than inside it so neither lane's wall clock grows with the other's: the query-condition-cache wrong-result reproductions across thirteen pinned builds (the floor and the last affected / first fixed release of every backported line) and the CPU-bound cancellation probes across three, each checked against the version policy `internal/chopt` records for that build; each cancellation build is its own parallel shard, `ch-server-safety-shards.mjs` packs the rest of the package into shards by planned seconds, and the `ch-server-safety` job aggregates them                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `mutation` (per phase)                      | `mutation.yml` (matrix)                                                                                                                                  | PR + queue + push + nightly + disp.                                      | Info      | Diff-scoped mutation lane on every PR and merge group — not a required status check on `main` or the publish path (see the `mutation` paragraph above the table); required only on a `release/*.x` maintenance-line PR. Only phases whose production scope changed run, while harness-only changes are covered by focused Node guards. Push-to-main, nightly, and manual dispatch sweep the full matrix. An uncomputable PR/queue selection reports red rather than promoting itself to a full sweep                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| `property`                                  | `property.yml`                                                                                                                                           | PR + queue + push + nightly + disp.                                      | Required  | rapid-driven oracle property tests, PromQL / LogQL / TraceQL (Layer 4 + 6 cross-check)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `coverage`                                  | `coverage.yml` (`coverage-enrollment` + `coverage-plan` + `coverage-default` + `coverage-chdb` + `coverage-chdb-ratchet` matrix + `coverage` aggregator) | PR + queue + push + nightly + disp.                                      | Required  | merged default-tag + chdb-tagged cover profile, per-package summary, and the per-package floor gate (`.github/scripts/coverage-summary.mjs` vs `test/coverage-floor/`). The floor is what makes this a gate rather than a report: it compares in BOTH directions — below its floor, carrying statements with no floor, carrying statements with a floor of `0` (a floor nothing can fall through), and a floor whose package contributed nothing all fail — so coverage cannot rot one package at a time behind a green run. The profile is built with `-coverpkg` over the lane's own `go list` package set (which is why the go.mod-`ignore`d vendored upstream trees stay out of the ledger), so a package is measured by every test binary that executes it rather than only its own: extracting a helper into its own package no longer resets its measured coverage to zero. `test/perf`'s `TestCardinalityRatchet` corpus walk — the same straight-line-in-corpus-size runtime `perf-guards` shards above — is sharded nine ways via `.github/scripts/perf-coverage-fanout.mjs`: `coverage-chdb`'s own `go test` carries shard 1 (`PERF_SHARD_INDEX=1`/`PERF_SHARD_COUNT=9`), and shards 2-9 run as separate jobs in the `coverage-chdb-ratchet` 8-leg matrix, with up to four matrix jobs running on independent hosted runners (`LEG_INDEX` mode, tsouza/cerberus#2645) rather than serially, in-process, after `coverage-chdb`'s main sweep — the source of two consecutive real timeouts on that job before the split. A bare local `just coverage`/`just coverage-chdb` fans the extra shards out in bounded pairs of child processes instead, the same technique `property-fanout.mjs` established for the identical timeout shape in `test/property` (chdb-go's one-session-per-process cache rules out an in-process `t.Parallel()` alternative). `just update-coverage-floor` ratchets up only, and refuses to record a `0`; a drop must be a hand-edited line in the diff. The three lanes run as PARALLEL jobs (`coverage-default` / `coverage-chdb` / `coverage-chdb-ratchet`), split out of the single serial job that repeatedly hit its timeout as the package/fixture corpus grew (tsouza/cerberus#2634, #2645) — `coverage-plan` decides RUN_HEAVY once for all three, and the `coverage` aggregator (the required-context name, mirroring `perf-guards-shard`/`perf-guards` and `profile-shard`/`profile`) downloads every lane's profile (including each ratchet leg's) and runs `just coverage-merge`, which folds the ratchet shard profiles into the chdb profile before merging with the default-tag one, so the floor gate always evaluates the FULL merged profile, never a partial per-lane one. The structural package-floor enrollment scan is its own leaf job, `coverage-enrollment`, which gates through the `coverage` aggregator (below) rather than directly and never gates the measuring lanes. As a step inside `coverage-plan` it would starve its own remedy: every lane job `needs:` that job with a plain `if:`, so an unfloored package skipped all three lanes, and the ledger is derived from the profile only those lanes produce — no floor, no lanes, no profile, no floor, on every trigger (tsouza/cerberus#2987). The gate is unchanged in strength: the `coverage` aggregator reads `needs.coverage-enrollment.result` and fails on anything but success, as its LAST step, so the merged profile is uploaded before the verdict lands and a new package can be enrolled from a dispatched run's artifact — `docs/toolchain.md` carries that procedure. The context also states, in its own step summary and as an annotation, WHETHER it measured anything (tsouza/cerberus#2991): `MEASURED`, `NOT MEASURED`, or a red `BROKEN`, via `.github/scripts/coverage-verdict.mjs`. `NOT MEASURED` is a GREEN outcome — the verdict makes the skip legible in the context's own output, it does not turn every ordinary PR into a blocked merge. It used to report plain success on an ordinary PR with every measuring lane skipped, so a green tick was indistinguishable from a measured pass. The verdict is derived from the merged profile and its digest-bound `.lanes.json` record rather than from the RUN_HEAVY claim, and a disagreement between the two — a heavy run with no provable full-lane profile, or a non-heavy run holding one — is a hard failure in either direction. It also reports how many commits have landed on the trunk since coverage was last measured there, warning past its `MAX_UNMEASURED_TRUNK_COMMITS`. The concurrency group no longer cancels an in-flight main measurement: it coalesces a burst into one QUEUED run instead, because `coverage-chdb` runs 35-50 minutes against a median 38-minute push cadence and cancelling left 71 of 120 pushes measured by nothing at all |
| `migration-tier1`                           | `migration-e2e.yml` (`migration-tier1`)                                                                                                                  | push + nightly + dispatch                                                | Info      | Layer 14 Tier-1 substrate: pinned reference Prometheus / Loki / Tempo + ClickHouse + collector + cerberus, one all-signal fixture seeded into both sides, `migration_tier1`-tagged parity assertions plus the `@tier1` Gherkin scenarios, one compose lifecycle per run                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `migration-tier2`                           | `migration-e2e.yml` (`migration-tier2`)                                                                                                                  | push + nightly + dispatch                                                | Info      | Layer 14 Tier-2 substrate: the Tier-1 stack plus the query-only external ruler (Grafana-managed alerting against cerberus), its recording-rule write-back bridge and the dead-end notification receiver, running the `@tier2` Gherkin scenarios and the `migration_tier2`-tagged substrate self-check. `needs: migration-tier1` — firing parity is not provable before query parity                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `migration-e2e`                             | `migration-e2e.yml` (`migration-e2e`)                                                                                                                    | push + nightly + dispatch                                                | Release   | Layer-14 migration-scenario aggregate: the Tier-0 godog suite over committed archetype fixtures (offline, no Docker) plus the Tier-1/Tier-2 substrate below. No `pull_request:` trigger and no branch-protection entry, but release.yml's `RELEASE_REQUIRED_CHECKS` names `migration-e2e`, so it blocks a publish though never a PR merge. Its coverage ratchet + detector guard run on the required `lint` job                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `CodeQL`                                    | `codeql.yml` (`CodeQL`)                                                                                                                                  | PR + queue + push + weekly                                               | Required  | Static security analysis (GitHub Advanced Setup, not server-side default setup) over Go, JavaScript/TypeScript and GitHub Actions YAML via a `go, javascript-typescript, actions` `analyze` matrix that uploads SARIF per language; the umbrella `CodeQL` job — the required check name — passes only when every language's `analyze` job succeeds, so branch protection still blocks on all three analyses through the one context. `CodeQL` evaluates **new** alerts against the PR, so it never re-reports a pre-existing alert — a dismissed one stays dismissed until the code that produced it changes. Being a workflow the repo owns rather than server-side default setup, it declares `merge_group` alongside `push`, `pull_request` and a weekly `schedule` — see "Merge-queue posture" below                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `rust`                                      | `rust.yml` (`rust`)                                                                                                                                      | PR + nightly + disp.                                                     | Info      | the xcerb WebAssembly module (`rust/`): clippy, tests with every line covered, dependency policy, a byte-for-byte rebuild of the committed module, and `test/xcerb`, which runs that module under wasmtime against the pinned Prometheus, bit for bit ([`toolchain.md`](toolchain.md#rust))                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `rust-deep`                                 | `rust.yml` (`rust-deep`)                                                                                                                                 | Nightly + disp.                                                          | Info      | Miri, fuzzing and mutation testing of the same crates                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| `agpl-clean`                                | `ci.yml` (`agpl-clean`)                                                                                                                                  | PR + queue + push                                                        | Required  | `go list -deps` module licence check over `./cmd/cerberus` and every package a tracked Dockerfile builds: fails if any module in those build graphs is AGPLv3 or carries no root licence file, or if a Dockerfile runs a bare `go mod download` (`.github/scripts/agpl-clean.mjs`)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `config-docs`                               | `config-docs.yml` (`config-docs`)                                                                                                                        | PR + queue + push                                                        | Required  | Regenerates `docs/configuration.md` from `internal/config`'s live `CERBERUS_*` env-key metadata and viper defaults, and fails on any drift; NOT short-circuited on docs-only PRs — a hand-edit to the generated doc is exactly the drift this gate exists to reject                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `link-check`                                | `ci.yml` (`link-check`)                                                                                                                                  | PR + queue + push                                                        | Required  | `lychee --offline --include-fragments`: every relative `[text](./other.md#anchor)` link resolves to a file that exists, and every `#fragment` resolves to a real heading/anchor. No network, so it cannot flake on a slow/blocked host; external `http(s)://` links are checked separately by the schedule-only `link-check-external.yml`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `schema-ddl`                                | `schema-integration.yml` (`schema-ddl`)                                                                                                                  | PR + queue + push + nightly                                              | Required  | `internal/schema/ddl`'s `integration`-tagged tests against a real ClickHouse (testcontainers-go): the `AUTO_CREATE_SCHEMA` DDL actually accepted by a live server, including that a Replicated database really replicates (`system.replicas`) — a class of bug the rendered-SQL unit tests and the chDB lanes cannot see (three production incidents shipped through that blind spot)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| `clickhouse-upgrade`                        | `schema-integration.yml` (`clickhouse-upgrade`)                                                                                                          | PR + queue + push + nightly                                              | Info      | `test/clickhouse-upgrade`'s `integration`-tagged tests against real ClickHouse servers on both sides of a bundled-server upgrade: a 26.6 and a 26.8 replica sharing cerberus's schema read each other's parts through a restart and a rollback, the documented rollback procedures are replayed, and the quickstart collector's ClickHouse receiver runs against 26.6 and 26.8                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |

### Instrumented coverage partitions

The heavy coverage run executes four disjoint groups of top-level Go tests under
the `chdb,agpl_oracle,chdb_agpl_oracle` tags. Discovery uses `go test -json -list .`
with the same tags and coverage instrumentation as execution. Tests, examples,
and fuzz seeds are assigned by test name; each discovered package/test pair runs
in exactly one group. Every group retains whole-module coverage instrumentation.

Each group uploads a statement profile and an execution receipt containing the
complete inventory, selected tests, completed tests, source revision, and profile
digest. The aggregate requires all four groups, matching inventories and revisions,
complete execution, and valid profile digests before merging. Ratchet corpus shards
are folded into that complete profile before the unchanged coverage floor runs.

Use `just coverage-chdb-plan` to compile and inspect all partition sizes without
executing tests. `COVERAGE_SHARD_INDEX=1 just coverage-chdb` runs one group;
`just coverage-chdb` without an index retains the complete local sweep.

### What a green pull request does not cover

Three gates ride the `forbid-deferral` job and share its required context,
because each needs the same two things that workflow already provides: the
`edited` trigger, so a fix made in the description re-runs the check, and a
`fetch-depth: 0` checkout.

`perf-sentinel-obligation.mjs` obligates new perf-sentinel coverage — or an
open-issue `PERF-SENTINEL-WAIVER:` citation — when a change adds or alters a
memory-bounding mechanism. The mechanism is derived, not declared here: every
ClickHouse setting const in `internal/engine/query_settings_rules.go` and
`internal/engine/spill.go` carries a `perf-sentinel:` doc classification of
`memory-bounding` or `neutral` (the engine's single plan inspection,
`internal/engine/plan_shape.go`, carries the same tag as a function), and the
gate closes over those files' and `internal/engine/engine.go`'s reference graph
from the memory-bounding ones: what stamps a bound, what it reaches to compute
or gate it (including the plan-shape facts a bound reads), and — one hop up,
never expanded further — the seam that composes the bounds, so deleting the call
that wires one in owes a sentinel while the neutral rules the same seam names do
not join. A change obligates only when one of its own changed lines, added or
removed and with comments stripped, names something in that closure. A comment
fix, a rename, or a result-equivalent optimizer knob living in the same file
therefore owes nothing. An unclassified setting const, or a `WithQuerySetting`
stamping a bare string literal, fails the gate rather than being assumed
harmless.

`merge-risk.mjs` answers the other half: what this pull request's green does not
prove. It REJECTS a stale-base golden race — both the change and `main` writing
under one shard's golden root while either side moves Go code — because a golden
is a function of its corpus and its generator code, so whichever artefact lands
second was written by the other side's generator. That is the targeted form of
branch protection's `strict: true`, which stays off: it forces an update-branch
only on the PRs that actually race a generated artefact instead of on all of
them. Same-file races need no help here; git already reports those as conflicts.
The gate also REPORTS, without blocking, the lanes that gate `main` yet declare
`merge_posture: never` and so never run on a pull request — the compatibility
harnesses, the chDB round-trip and perf-guard shards, `perf-nightly`, the e2e
family — naming each one and the command that runs it, so a skipped lane is
never read as a passing one. Attribution is the first-party dependency closure
`go list` reports for the packages each lane's `package_globs` name, unioned
with those globs so the non-Go inputs a lane also has stay covered
(`.github/scripts/lib/lane-closure.mjs`). Reading the declaration alone was
issue #2902's blind spot: a lane's globs name its own directories, so the shared
`chplan` → `optimizer` → `chsql` → `chclient` pipeline every head runs through
belonged to none of them, and PR #2824 moved exactly that pipeline without
`compatibility.loki` considering itself touched — the lane #2895 then left red
on `main` for 31 runs. The contract keeps the seeds honest: a `reference` lane
must name its own head's `internal/<ql>` and `internal/api/<head>` packages,
because the closure is only as wide as what it starts from.

### Test-fence enrollment contracts

The lane registry describes ownership and policy, but registry metadata alone
is never accepted as proof that a test executes. The required `check` gate
enforces that distinction with
`test/regression/tagged_test_enrollment_test.go`. It parses every
build-constrained root-module `_test.go` file into a Go AST and discovers each
`Test*`, `Fuzz*`, and executable `Example*` symbol (`TestMain` and examples
without an output directive are not assertions). Independently, it reads real
workflow `run` steps, the statically named Just recipes they invoke, direct
`go test` commands, and the migration execution adapter. A registry lane may
bind those two discoveries only when its workflow job, build-tag roster,
package arguments, optional `-run` expression, source globs, and
command/recipe/script entrypoint all match. `go vet`, compile-only test
invocations, prose, and dynamic commands are not execution evidence. Execution
must also be reachable and failure-propagating: a statically disabled workflow
step, unconditional `continue-on-error`, unmodelled shell control flow, a pipeline without
`errexit`/`pipefail`, a non-Linux runner, a non-root working directory, or an
override of Go's build-context environment cannot certify a symbol. Prior
`GITHUB_ENV` writes are included in that environment check. The coverage
recipe's intentional local conditional is accepted only when CI requires both
named coverage lanes and the fail-closed summary join consumes their result.
Adding a tagged assertion without a matching executing lane therefore fails
closed.

Each query head also has a structural oracle floor in
`.github/scripts/ci-lane-contract.mjs`. PromQL Layer 6a, LogQL Layer 6b, and
TraceQL Layer 6c must each retain source-applicable `execution`, `property`, and
`reference` oracle providers that run on `main` and are required before a
release. This is a semantic contract rather than a list of lane IDs: a provider
may be renamed or split, but deleting it, changing its oracle class or posture,
or moving it out of that head's risk domain fails registry validation. One
head's providers cannot satisfy another head's floor.

### Merge-queue posture

Pull requests merge through the Mergify merge queue (`.github/mergify.yml`;
[`agent-workflow.md`](agent-workflow.md) has the procedure). A pull request
labelled `queue` enters it once its own required checks pass. Mergify checks up
to five queued pull requests together by opening a draft pull request of its
own, on a `mergify/merge-queue/<id>` branch, holding `main` plus the batch.
Once every check the main ruleset requires passes on that draft, Mergify
squash-merges each pull request in the batch. One batch is checked at a time.
A failed batch gets one split-and-recheck round, and the pull requests still
failing after it leave the queue. `test/regression/mergify_config_test.go` pins
that configuration.

**The queue's checks are ordinary `pull_request` runs.** The draft is a pull
request, so every workflow runs on it under the `pull_request` event, and the
required check names it posts are the ones every pull request posts. Three
consequences follow:

- The lanes that short-circuit on a pull request (`coverage`, `property`)
  short-circuit on the draft too. The diff-scoped mutation selector and
  `quickstart` select against the draft's base and head, which span the union
  of the batch's diffs. The heavier sweeps run on the push to `main` that each
  squash-merge makes.
- Workflows whose `cancel-in-progress` is true on a pull request key their
  concurrency group by the run's own ref or pull request number, so only a
  newer run on the same draft cancels a draft's run.
- A gate that judges a pull request's description or commit messages
  (`pr-body`, `forbid-deferral`, the pull-request-title commitlint) recognises a merge-queue draft
  through `.github/scripts/lib/merge-queue-draft.mjs` and judges the batch's
  own pull requests rather than the text Mergify wrote. The ruleset also
  requires each pull request's own checks before it merges, so those gates
  judge every pull request on the pull request itself as well.

**Workflows also post on `merge_group`.** Every workflow owning a required
context declares `merge_group:` alongside `pull_request:`, with byte-identical
check names, and no `cancel-in-progress` reachable from a `merge_group` run is
true: the recognised forms are literal `false`, the pull-request-only
expression, and the exact main-push/schedule expression.
`test/regression/merge_queue_test.go` pins both
(`TestEveryRequiredContextPostsOnTheMergeGroup`,
`TestMergeGroupRunsAreNeverCancelledByConcurrency`). The main ruleset carries
no GitHub merge-queue rule, so GitHub never dispatches `merge_group` to this
repository; the triggers and the pins hold the workflows ready for GitHub's own
merge queue.

The three release lanes (`compose-smoke`, `dashboard`, `profile`) gate the
*publish*, not the merge. The publish preflight inspects the commit `main`
holds, and their check-runs come from the push that lands it.

`CodeQL` runs through `.github/workflows/codeql.yml` (GitHub Advanced Setup)
rather than server-side default setup, and declares `merge_group` alongside
`push`, `pull_request` and a weekly `schedule`.
`test/regression/merge_queue_test.go` asserts that `CodeQL` is absent from
`queueExternalContexts`, which holds only contexts with no workflow owner in
this repository, and that the workflow itself declares `merge_group`.

`strict-scan` is a branch-protection gate, so every real-ClickHouse differential
it hosts — strict-scan coercion (Layer 6e), the connection-teardown pool census
(Layer 6f), the spans-scan resource bounds — blocks a merge when it goes red. It
is the only required lane that observes the strict production scan; nothing else
in the required set can catch the emit-type class, because chDB coerces the very
divergence the class is made of.

The `compatibility/promql-surface` lane rides the same `compatibility.yml`
workflow as its four `compatibility/<head>` release-gate siblings and runs on
every PR (short-circuiting to a no-op there like they do), but is not named in
release.yml's `RELEASE_REQUIRED_CHECKS` — it stays informational until it has
held a green soak streak, the same flip discipline `strict-scan` and (in its
narrower window as a branch-protection gate, before #2230 moved the whole
`compatibility/*` category to the release gate for cost reasons) the four
required heads went through. Anything that lane proves must not regress
silently also needs a pin on the required `check` job, since neither gate it
could join runs on every commit the way `check` does.
`perf-guards` went through that same flip once: its cardinality and scale-wall
ratchets went from reporting green without gating to actually blocking a
merge, closing a real gap where the rows it guards had drifted out of step
with the corpus while the lane looked healthy. #2230 later moved it, like the
rest of the chDB/roundtrip and compatibility categories, off the merge gate
and onto the release gate — a cost decision, not a reversion of that
correctness fix: the ratchets still block every publish, just not every PR.
`test/regression/perf_guards_gate_test.go` holds the job name, the recipe and
the release-set membership that guarantee still depends on.

The connection-teardown contract carries exactly that pairing
regardless of gate status: `internal/chclient/conn_teardown_integration_test.go`
proves the driver behaviour against a real server, and the Layer 8 / Layer 10
pins in `test/regression/` hold the ordering, the bound and the startup
sequencing on the required lane. The chdb-free half of the
function-surface ledger (`test/surface-parity/`, `test/rejection-parity/`,
`test/oracle/inventory/` regenerability ratchets) DOES gate on every PR through the
required `check` job, so a wrong-reject / wrong-accept regression fails red
regardless of the live-reference lane's gate status.

## Per-layer guidance

### Layer 1 — Parser smoke / AST-shape pinning

Tests live in `internal/{promql,logql,traceql}/parser_*_test.go`. Each
exercises the upstream parser on a corpus of queries representative of
cerberus's lowering surface and asserts:

- The parse succeeds for valid input and the AST root-node type is the
  expected one.
- Invalid input fails with the documented error class.
- Field accessors used by `lower.go` produce the expected shapes (e.g.
  `LabelMatchers.Type`, `RangeAggregation.Operation`).

Add a case by appending to the table-driven test in the relevant file.
The corpus deliberately overlaps with `test/spec/` fixtures so a
parser-shape change surfaces here AND in the golden TXTAR diff.

### Layer 2a — chplan IR snapshots in TXTAR

`test/spec/<head>/<name>.txtar` carries a `-- query.<head> --` section,
`-- sql --` and `-- args --` sections for the raw lowering, and a `-- chplan --`
section from the deterministic IR printer in `test/spec/chplan_print.go`.
Lowering changes that alter the IR but not the SQL surface here.

The three lowering harnesses also record `-- sql_optimized --` and
`-- args_optimized --` from the same optimized plan their chDB roundtrip executes.
TraceQL search fixtures include the reconstructed search wrapper in this pair.
`-- settings --` records the resolved feature IDs as `enabled_opts` and the
production engine's plan-dependent settings under a
fixed capability profile: all optional plan-dependent rules enabled, default OTel
schemas, a 1 GiB statement memory cap, five-minute result-cache lag and TTL, and
`2026-01-01T00:00:01Z` as the current time. This pins eligibility changes without
applying newer-server settings to the floor-compatible chDB execution.

Use the `.claude/skills/cerberus-add-fixture.md` skill to scaffold; once the
lowering lands, fill in the expected text by dispatching the regeneration
workflow against the topic branch — `gh workflow run update-golden.yml -f
shards=<shard>... -f branch=<topic>` — which runs `just update-golden
<shard>...` under the pinned toolchain and pushes one reducer commit back
(`docs/agent-workflow.md`). The shard argument is required and has no
default — `solver promql cardinality` for a PromQL fixture, `logql
cardinality` or `traceql cardinality` for the other two heads. Name too few
and the recipe refuses to start, naming the ones it computed from the
branch's own diff. A local `just update-golden` is blocked by the
`guard-heavy-local.mjs` hook; `CERBERUS_ALLOW_HEAVY_LOCAL=1` lifts it for one
command when the workflow itself is being debugged.

### Layer 2b — Lowering edge cases

Table-driven tests in `internal/<head>/lower_*_test.go` cover edge
inputs that don't appear in the golden corpus: NaN scalars, empty
matrices, type coercions, off-by-one anchor counts.

### Layer 3 — chplan IR invariants

`internal/chplan/equal_invariants_test.go` and `walk_invariants_test.go`
pin the generic IR contract: `Equal()` is symmetric and reflexive,
`Walk` and `Children` iterate in the documented order, pointer identity
is not load-bearing.

### Layer 4 — Optimizer rule properties

`internal/optimizer/rule_interaction_test.go` runs every rule pair on a
small corpus and asserts commutativity (or documented
non-commutativity). `termination_test.go` runs the fixpoint loop with
a bounded iteration cap to catch non-terminating rewrites.
`decision_pins_test.go` pins specific input → rewrite outcomes that the
optimizer is committed to.

### Layer 5 — chsql Frag + QueryBuilder goldens

`internal/chsql/frag_goldens_test.go` pins every Frag type's render
output. `query_builder_invariants_test.go` confirms slot-ordering
semantics (`Select` then `From` then `Where` etc.) and Build
idempotency.

### Layer 6 — chDB roundtrip

Fixtures with both `-- seed --` and `-- expected_rows --` sections run
twice against chDB. `test/spec/<head>` executes the pre-optimizer SQL,
while `internal/<head>` executes the post-optimizer SQL. Both compare the
result set to `expected_rows`; the post-optimizer walk then runs live reference
parity. The required roundtrip lanes use `chdb,agpl_oracle,chdb_agpl_oracle`
for all three heads, matching the CI-lane registry. Each lane still walks only
its own head's corpus. For the AGPL-backed heads, the three-tag set keeps each
in-house parser and its independent reference evaluator in the same binary; the
parity seam fails loudly if that evaluator compiles out, so a self-comparison
cannot report green.
The LogQL matrix leg also runs the narrowly selected `test/spec` parity-exemption
helper tests once, under the same three tags; this executes the shared and Tempo
classification seams without repeating them in every corpus shard.

PromQL's leg outgrew a single `roundtrip` matrix entry (700+ TXTAR fixtures) and
runs as its own `roundtrip-promql-shard` matrix instead — one dedicated runner
per shard, each still fanning out a couple of in-runner processes — with a
`roundtrip-promql` aggregator posting the `roundtrip (promql)` status check
(#2629). LogQL and TraceQL stay on the shared `roundtrip` matrix.

Each head's `update-golden` shard regenerates this layer too — the
`update-golden.yml` dispatch runs a second, chdb-tagged pass over that head's
corpus so `expected_rows` cells can never go stale behind a `-- sql --` change
(the workflow installs `libchdb.so` itself). `just spec-chdb` verifies the
pre-optimizer expected-row pass locally without rewriting; the workflow runner
additionally owns the post-optimizer and live-reference comparisons.

Live-reference enrollment is baselined independently for every language.
`test/regression/parity_enrolment_test.go` derives the exact sorted identities
of TXTAR fixtures carrying a `-- parity --` section under each head and compares
them with that head's committed `baseline.txt` in
`test/regression/parity-enrolment-baselines/`. The baseline files are the source
of truth; copied counts and event-named checkpoints are not part of the
contract. Removing one fixture and adding another in the same head therefore
fails even though the total is unchanged. A deliberate roster change is made
by dispatching `update-golden.yml` with the `parity` shard and reviewed as an
exact identity diff. The
same shard also regenerates the parser-surface and rejection-parity ledgers,
and a fixture change cannot pass its shard-coverage check without naming it.
The generated files refuse line merging so unrelated additions cannot blend
with a stale removal.

Enrolment is a closed set rather than an aspiration, and it is closed for all
three heads. Every PromQL, LogQL and TraceQL fixture carries either a
`-- parity --` section or a `-- parity_exempt --` one declaring, from a closed
vocabulary of structural reasons (`test/spec/parity_exempt.go`), why it cannot
be compared against a reference engine; `test/regression/
parity_coverage_test.go` makes "neither" and "both" failures, walking the same
`parityEnrolmentHeads` list the identity baseline does, so a fourth head enrols
its corpus by appearing in that one place.

A reason is a claim about what the reference engine can be SHOWN, never about
what has not been got to yet, and each is established by running the fixture
against the live oracle and reading the harness's own named refusal rather than
by inspection: every refusal site carries a `refusalClass`, and
`exemptionVerdict` (`test/spec/parity_chdb.go`) keeps an exemption live only on
the refusal class or disagreement that `exemptionEvidenceByReason` pairs with
the DECLARED reason — agreement means the exemption is stale, and a refusal of
another kind means the fixture cites the wrong reason. Several reasons name a
boundary of the in-process oracles in
particular: `reference-fetch-layer` covers a TraceQL answer that upstream
produces partly in its storage layer — `= nil`, whose absence sentinel only the
fetch layer writes, and a span with more than one event or link, whose per-record
matching is an iterator join rather than a pipeline step — while
`reference-intrinsic-unsupported` covers an intrinsic upstream's own evaluator
declines. On the LogQL side `structured-metadata-unobservable` covers a seed
carrying structured metadata, and an answer that depends on the synthesised
`detected_level` label — a metric answer carrying it or grouped by it, a log
query that reads it — which upstream produces at ingestion, in a step its
in-process querier never runs. It also covers a grouping by a name of cerberus's
own that Loki has no label for: `level`, read as `detected_level`, or a top-level
column. A log answer that disagrees while its query does
not read the level is a defect, and `exemptionVerdict` refuses the exemption. A
LogQL log query is compared stream by stream: cerberus's log rows grouped by
label set against the reference's streams, and a fixture whose answers differ by
`detected_level` alone enrols with `scope: except-detected-level`, every other
axis compared; the level's value is not. Lines are compared by their text, and a
comparison in which neither engine answers a line is refused. The reference is
shown each row's resource attributes under the names Loki's OTLP ingestion
stores them by (`service.name` as `service_name`), `ServiceName` as
`service_name`, and any other top-level column as a stream label when the
query's selector names it. The reason `duplicate-timestamp-seed` covers a seed
that deliberately carries two
metric samples at one `(series, timestamp)` with different values: Prometheus's
TSDB appender keeps a single sample per timestamp and drops the rest at commit,
so the reference answers over rows cerberus never saw, with a survivor decided
by ingestion order. Such a fixture pins its contract with a cerberus-vs-cerberus
differential instead — the strategy under test against the fan-out strategy it
must agree with, over the identical rows. `.github/scripts/
forbid-parity-duplicate-samples.mjs`, a step of the required `forbid-skip` job
and of the pre-push hook, is what keeps the two claims from being made at once:
it walks all three head corpora and fails a `-- parity --` fixture whose seed
carries such a duplicate. Identical-value duplicates stay enrollable, because
that divergence has a reference answer for cerberus to converge on.

Both sections are load-bearing: a fixture with a `-- seed --` but no
`-- expected_rows --` is **inert** — the runner returns before it touches
chDB, and the `GOLDEN_UPDATE=1` rewrite sits downstream of that return, so
regeneration cannot create the missing section either. Such a fixture
contributes a `-- sql --` shape golden while looking like round-trip
coverage. `test/regression/inert_seeded_fixture_test.go` (untagged, so it
runs in the required `check` gate) enumerates the corpus and fails on that
shape. A fixture whose query genuinely needs a ClickHouse feature above
the pinned chDB floor declares it in the fixture itself:

```text
-- above_chdb_floor --
feature: <ClickHouse function + minimum version>
validated: <the lane that proves it instead>
```

Both keys are required and the gate rejects a marker on a fixture that
does round-trip, so the marker cannot decay into a blanket exemption. The
corpus carries no marker — the pinned chDB substrate clears every floor
the corpus exercises.

#### Pairing a chdb-only regression pin with an untagged companion

A `chdb`-tagged test runs only on the release gate — the `roundtrip` /
`probe` lanes on push-to-main, nightly, manual dispatch, or a
`release/*`-headed PR (see "CI gates" above) — never on an ordinary PR's
own required `check` lane. So when a real production incident is
root-caused to a bug that only a real ClickHouse execution can reproduce,
the direct regression pin for that incident is necessarily `chdb`-tagged
too, and a future PR that reintroduces the SAME regression is not blocked
at review time — it only surfaces after merge, on the next push to main
or the next release PR's full matrix (#2654).

Where the underlying invariant is expressible without a real ClickHouse,
pair the `chdb`-tagged direct reproduction with a second, plain-`go test`
companion that pins the same invariant in pure Go — no `chdb` build tag,
so it runs in every `go test -race ./...` invocation and blocks the
required `check` gate at PR time. #2651's fix (PR #2653) is the worked
example: `range_bucket_grid_native_bound_test.go`'s
`TestRangeBucketGridNativeBound_PassesNearProductionReferenceCardinalityOrdinaryWindow`
is the `chdb`-tagged direct reproduction — a real ClickHouse execution at
the exact production shape that tripped the resource bound. Its companion,
`range_bucket_grid_native_bound_headroom_test.go`'s
`TestRangeBucketGridNativeBound_AxisOneHasSentinelHeadroom`, asserts the
same underlying invariant — the calibrated constant
(`maxRangeBucketGridNativeRows`) keeps a minimum multiple of headroom
above a reference cardinality — as pure integer division, with no chDB
dependency at all.

This pairing is not universal. Most chDB-only tests — TXTAR roundtrip
fixtures, live reference parity, the compat corpora — assert row-level or
wire-level correctness that genuinely needs a real ClickHouse execution
and has no untagged equivalent. The pattern applies narrowly, to a
resource-bound or calibration-constant regression whose invariant is
itself pure arithmetic (a constant's ratio to a reference value, a
threshold's distance from a measured cliff) — #2651's class, not the
general case. It is a convention enforced by reviewer discipline, not a
CI gate: #2654 evaluated a structural check in the spirit of
`forbid-skip.mjs` and concluded the signal is not precise enough to be
worth one — see that issue's closing PR for the reasoning.

#### The chdb lane and the race detector

Every chdb-tagged test binary loads libchdb.so — an embedded ClickHouse —
with `dlopen`, and chdb-go caches ONE process-wide session for the life of
the process; nothing on the Go side ever shuts it down. Running such a
binary under `-race` crashes the process on exit unless
`internal/chdbsession.CloseForExit` closes that cached session first — see
[test-strategy.background.md](test-strategy.background.md) for the crash
mechanism. Calling it first makes the native teardown run against an
already-shut-down engine. It is per-package by necessity — `TestMain` is the
only process-exit seam Go offers and it is declared per package — so
`test/regression/chdb_race_exit_test.go` is the ratchet: it walks the tree
for chdb-tagged test files and fails any package whose `TestMain` does not
call it. Without that gate a newly added chdb-tagged package would silently
reintroduce the crash.

The `chdb` CI job still runs without `-race`, for cost rather than
correctness — see the background doc for the measured overhead. A developer
or agent CAN run
`go test -race -tags chdb,agpl_oracle,chdb_agpl_oracle ./...` to chase a
suspected data race across the complete chDB-tagged surface, which before was
structurally impossible.

### Layer 6d — Function-surface parity ledger

Layers 6a-c prove that an *accepted* query returns the right rows. Layer
6d proves cerberus accepts and rejects the right *set* of grammar symbols
in the first place — the conformance frontier between the three upstream
parsers' grammars and what cerberus's `parse → fold → lower → optimize →
emit` pipeline actually admits. Three sibling packages, all chDB-free, all
gating on every PR through `check`:

- **`test/surface-parity/`** — the authoritative ledger. It enumerates
  every symbol the three upstream parser symbol tables expose (PromQL
  `parser.Functions` + aggregators + binary ops + modifiers, LogQL `Op*`
  consts, TraceQL intrinsics + metrics-ops), runs the cerberus verdict
  (accept / reject) and the reference-backend verdict on each, and
  classifies every pair into a four-way grid: `parity-accept` (both
  accept), `parity-reject` (both reject), `wrong-reject` (cerberus 422s a
  symbol the reference accepts — a real coverage gap), `wrong-accept`
  (cerberus answers a query the reference won't). The sharded
  `test/surface-parity/inventory/` directory is the pinned artifact; `inventory_test.go` runs a three-leg ratchet
  (regenerability + a raise-only floor on the wrong-reject and wrong-accept
  sets), so a NEW wrong-reject — a freshly-added grammar symbol cerberus
  doesn't lower, or one that regressed from accept — fails CI red, and a
  burndown that *closes* a gap also fails until the inventory is
  regenerated (`CERBERUS_UPDATE_INVENTORY=1`), keeping the ledger in
  lock-step with the surface.

  The PromQL reference oracle is the **flag-ON** reference Prometheus HTTP
  verdict (started with `--enable-feature=promql-experimental-functions`,
  matching cerberus's own parser config), pinned one shard per symbol under
  `promql-reference-verdicts/` (metadata in the `promql-reference-verdicts.json`
  manifest alongside it). The in-process ratchet reads the pinned artifact
  (Docker-free); the `compatibility/promql-surface` CI job re-probes the
  live reference and fails on drift, so the artifact can never silently
  diverge from the real backend.

- **`test/rejection-parity/`** — the SITE-based complement. Where
  surface-parity starts from the parser's accepted grammar, rejection-parity
  diffs cerberus's KNOWN 422 code-sites against the reference's error class
  for the same probe, so a rejection whose *message / status* drifts from
  the reference is caught even when the accept/reject verdict agrees.
  The `catalogue/` shard directory (one JSON shard per lowering source file)
  - `catalogue_test.go` ratchet it the same way.

  Two harness conditions make that diff mean something, and both are pinned
  by `test/regression/compat_rejection_parity_reference_test.go`: the
  reference Prometheus runs **flag-ON**
  (`--enable-feature=promql-experimental-functions`), matching cerberus's own
  parser config, so "both 4xx" can never record agreement about a feature
  flag instead of about the guard under test; and the driver evaluates at
  `-eval-time` inside the seeded fixture window, so upstream guards that
  validate per series (`double_exponential_smoothing`'s smoothing / trend
  factors) actually run instead of short-circuiting on an empty selector.
  The same test pins every PromQL trigger query onto a family the compat
  seeder writes.

- **`test/oracle/inventory/`** — per-head capability inventories
  (`{promql,logql,traceql}_test.go`), regenerable under the same
  `CERBERUS_UPDATE_INVENTORY=1` convention.

The user-facing translation of this ledger — every function / operator /
intrinsic with its support status — lives in
[`coverage.md`](coverage.md), which is generated from the
`test/surface-parity/inventory/` shards and
presents the ledger classes in honest support language (an experimental fn
cerberus implements that a reference *without* the experimental-functions
flag would reject is "Supported (experimental)", not a raw "wrong-accept").

### Layer 7 — HTTP handler conformance

`internal/api/{prom,loki,tempo}/conformance_test.go` exercises every
documented HTTP endpoint with representative payloads and asserts the
wire envelope shape (`status`, `data.resultType`, content keys),
response headers, error envelope, and admission-control 503 + `Retry-After`.

### Layer 7b — Consumer-corpus replay

`test/consumer-corpus/` is the shift-left lane for consumer-contract
bugs: a corpus of REAL request shapes Grafana sends
(`grafana-<version>/*.json`, one entry per file with provenance,
the Grafana-side request, and per-entry expectations), replayed
against the in-process handlers and decoded EXACTLY as the consumer
decodes — strict gogo/proto unmarshal into `tempopb` types for the
Tempo proto endpoints, bare logproto-shaped JSON for Loki, Prom API
envelopes for Prometheus. The 2026-06 incident week (bare `Trace` vs
`TraceByIDResponse` #764, enveloped `detected_fields` #774, missing
`spanSets` #770, drilldown `<groupBy> != nil` 422s, blank regex
`__name__` breakdowns #769) was only caught by the e2e browser stack;
every one of those is reproducible here at unit cost.

Two lanes share the corpus: the default-tag lane (runs in `check`)
backs handlers with canned-row stubs and pins routing, status, and
consumer decodability; the `chdb`-tagged lane (runs in the chdb
workflow's `probe` job via `just test-chdb`) executes the full
parse → lower → optimize → emit → chDB pipeline over small seeds and
additionally evaluates each entry's data predicates. A ratchet
meta-test forbids corpus shrink (total + per-datasource entry floors
are raise-only) and rejects entries naming decoders / predicates /
stub fixtures the harness doesn't implement.

Division of labour with Layers 7 and 9: Layer 7 pins cerberus's OWN
wire contract endpoint by endpoint; Layer 7b pins what GRAFANA
actually sends and reads, request by captured request. The e2e
crawler and drilldown specs (Layer 9) are the corpus MINERS — when a
Grafana bump introduces a new request shape, capture it into a new
version-keyed corpus directory rather than widening assertions in
place. Known-unfixed bugs stay as failing entries (never tolerated,
never allow-listed): a red corpus entry is the layer doing its job.

### Layer 8 — System / process lifecycle

Covers env-var parsing (`internal/config/`), `/healthz` + `/readyz`
TTL coalescing, OTel resource attribute composition, schema DDL
idempotency, and signal-driven shutdown.

### Layer 9 — Playwright UX flows

`test/e2e/playwright/*.spec.ts` boots a k3d cluster (cerberus +
ClickHouse + Grafana + telemetrygen), provisions the cerberus
datasources, and walks Explore / Dashboard / Logs / Trace panel
flows.

### Layer 10 — Chaos / failure-mode (deterministic)

`internal/{chclient,api/...}/chaos_test.go` injects CH connection
drops, mid-stream cursor faults, panic-mid-handler, and the
`goleak`-pinned no-goroutine-leak invariant via a **stubbed querier** —
deterministic, in-process, on the required `check` lane. The
CH-disconnect circuit breaker shields cerberus from amplifying transient
CH outages into a 503 storm. This layer proves the *logic* of each
resilience contract; Layer 13 proves the same contracts hold against a
*real deployment* under *real faults*.

### Layer 11 — Perf + alloc regressions

`BenchmarkXxx` measures per-stage allocation counts via
`testing.AllocsPerRun`. `TestAllocs_Xxx` pins documented zero-alloc
hot paths (e.g. emitter slot append, Frag render). benchstat-based
wall-clock comparisons live in `perf-benchmark.yml` (manual dispatch).

### Layer 12 — Compute fan-out guards

The axis Layer 11's read-side benchmarks are blind to: peak intermediate
cardinality and wall-time scaling against a query parameter (step count,
chain depth, recursion depth). The thing cerberus watches is the **fan
factor** — peak intermediate rows ÷ leaf scan rows — and five lanes hold
it flat from cheap-static to broad-corpus (see
[`performance.md`](performance.md#how-fast-is-kept-fast--the-assurance-framework)
for the strategy):

- **Static fan-out lint** (`internal/perf/fanout`, in `check`) — flags
  structurally-unbounded shapes (an unbounded `CrossJoin`, an `arrayJoin`
  feeding a `JOIN`, an uncapped `WITH RECURSIVE`, a correlated subquery) on
  the lowered plan *and* emitted SQL of every corpus fixture. No chDB
  needed.
- **Per-construct scaling harness** (`test/perf/scaling`, chdb `perf-guards`
  job) — sweeps a parameter for a known-hot construct and asserts wall-time
  stays sub-linear *and* peak intermediate cardinality stays bounded.
- **Cardinality + scale-wall ratchets** (`test/perf/cardinality_ratchet_test.go`,
  `scale_wall_pin_chdb_test.go`, chdb `perf-guards` job) — pin every
  fixture's fan factor + structural flags + recursion depth in
  `cardinality-baseline/<head>/<name>.json` / `scale-wall-baseline.json` and
  fail on an upward regression, a new unbounded shape, or a deeper recursion. A
  decrease never blocks; the ceiling tightens only on a deliberate
  regeneration — the `cardinality` shard of an `update-golden.yml` dispatch
  (`just update-cardinality-baseline` under the hood), demanded by the
  recipe's coverage check the moment a
  TXTAR fixture moves, so adding one records its ratchet shard in the same
  pass that fills the goldens (closing the recurring "unrecorded fixture →
  red `perf-guards` on main" miss). `scan_rows` and
  `has_array_join` are compared for exact equality rather than ratcheted:
  neither has a "better" direction, so a change is the shard ceasing to
  describe its fixture, and a stored field nothing compares is a hole rather
  than soft coverage.
- **Solver-decision ratchet** (`test/perf/solver_decision_ratchet_test.go`,
  chDB-free, in `check`) — pins the per-fixture route A/B classification
  against `solver-decision-baseline/<query>.json` so a routing-heuristic
  change surfaces in the diff.
- **Corpus-wide fan-out profiler** (`test/perf/profile`, the `perf-profile`
  workflow, nightly + push, a required release-gate lane — release.yml's
  `RELEASE_REQUIRED_CHECKS` names `profile`, not the informational trio in
  the "CI gates" table above) — profiles every executable TXTAR fixture via
  in-process chDB `EXPLAIN` + per-subquery `count()`, ranks by fan factor,
  and surfaces the worst as a job step-summary. The wide net for a fan-out
  in a construct nobody wrote a guard for.

### Layer 13 — Live-stack chaos (real faults)

The robustness layer *above* Layer 10's deterministic unit chaos: it
fault-injects against the running k3d e2e stack (cerberus + ClickHouse +
Grafana + OTel collector that `just e2e-up` stood up) and asserts the
landed resilience contracts hold under **real** faults, not
stubbed-querier injection. Lives as the `chaos` job in
`.github/workflows/e2e.yml`, driven by `.github/scripts/chaos-run.mjs`
(node ESM, kubectl + `fetch`) with the overlay/NetworkPolicy manifests
under `test/e2e/chaos/manifests/`. Locally: `just e2e-up &&
just e2e-seed-rolling && just e2e-wait-otel && just e2e-chaos-overlay &&
just e2e-chaos`.

What it proves (the contracts, mapped to their landing PRs):

- **Circuit breaker (#883).** `ch-pod-kill` deletes the single-replica
  CH Deployment (Recreate → clean outage). Under fault, a tight query
  loop forces the shared breaker OPEN: every head returns 503 +
  `Retry-After` (the breaker's own `CERBERUS_CH_BREAKER_OPEN_INTERVAL`, `5`
  at the shipped defaults) `errorType=unavailable` (accepting the documented
  502-then-503 ordering), `/readyz` goes 503 with `circuit` in the body,
  and `/healthz` stays 200 (liveness is breaker-independent — a CH
  outage must NEVER restart cerberus). After CH auto-recreates, the
  HALF-OPEN probe closes the breaker, `/readyz` and all heads return to
  200, `cerberus_ch_breaker_trips_total >= 1` (monotonic) and
  `cerberus_ch_breaker_state == 0`.
- **Per-query wall-clock timeout (#886).** `ch-slow-query-timeout`
  issues a deliberately slow `query_range` (wide range, 1 s step →
  millions of anchors) that blows past the small `CERBERUS_QUERY_TIMEOUT`
  the overlay set → clean 503 `errorType=timeout`. Critically
  **breaker-neutral**: CH code-159 `TIMEOUT_EXCEEDED` is coerced to
  success in `breaker.record`, so a burst of slow queries does NOT trip
  the breaker (`state == 0`, `trips_total` unchanged), `/readyz` stays
  200, and a separate fast query still 200s (admit slot + pooled
  connection released).
- **Replica resilience.** `cerberus-pod-kill` deletes ONE of the ≥2
  HPA-floor replicas (scoped by name, never both); the Service keeps
  serving from the survivor (aggregate success ≥ 95 %, retrying a single
  mid-drain connection reset). The replacement rejoins endpoints; the
  surviving replica set shows no unexpected restart (the killed pod is
  *replaced*, not restarted in place — so the lane deliberately does NOT
  inherit the dashboard job's blanket `restartCount == 0` assert).
- **Network partition (phase-2).** `ch-network-partition` applies a
  deny-egress NetworkPolicy (kube-router) to blackhole cerberus → CH —
  the slower path to the same breaker-OPEN end state. **Gated** on a
  runtime enforcement probe: if kube-router is not enforcing
  NetworkPolicy in the pinned k3d image, the scenario is recorded
  not-applicable (`::notice::`) and the breaker contract is covered by
  `ch-pod-kill` instead — never a vacuous pass.
- **Admission control + pool (phase-2).** `load-admit-saturation`
  fires 16 concurrent requests carrying the same deterministic
  server-side sleep as `ch-slow-query-timeout`, so every admitted request
  holds its prom admit slot until ClickHouse aborts the sleep. With
  `replicas × CERBERUS_ADMIT_PROM` slots, at least
  `16 − replicas × CERBERUS_ADMIT_PROM` requests shed cleanly with 503 +
  `Retry-After: 1` `server saturated`, and every admitted request must
  have held its slot for at least 2 s; a Loki-head request during the
  saturation still 200s (each head owns its own budget);
  `cerberus_admit_rejected_total` climbs; the breaker stays CLOSED
  (admit rejections are breaker-neutral).
- **Handler panic (#885).** Already pinned deterministically by Layer 10
  — the live lane only corroborates that the process recovered cleanly
  from the cumulative fault storm (all 3 heads 200, no lingering 5xx) as
  a passive end-of-run health gate, not a dedicated scenario.
- **Failure-driven route memo (e01ed68d).** `route-memo-activation` fires
  the pinned 24h/15s aggregating `query_range` shape (the same
  `CERBERUS_CH_QUERY_MAX_MEMORY`-crossing tuple `iterate-time-ranges.spec.ts`
  already pins) with `CERBERUS_SOLVER_ADAPTIVE_ENABLED=true` (chaos
  overlay). A route-A dispatch that trips ClickHouse's
  `MEMORY_LIMIT_EXCEEDED` (code 241, breaker-neutral) is retried once on
  route B; a successful retry both returns the client a 200 (instead of
  the pinned 422) and moves
  `cerberus_route_ab_success_total{cerberus_route_choice="b"}`. Closes the
  gap the mechanism had never been run against a real cerberus process
  fielding real ClickHouse traffic — no e2e/chaos/compose manifest had
  ever set the env var before this scenario. Data-volume-dependent like
  the dashboard sweep's own dual contract: if the tuple never crosses the
  cap this run, the scenario records not-applicable rather than a
  vacuous pass.

Both not-applicable exits are individually legitimate — the precondition
genuinely didn't materialise this run — but nothing about a single green run
distinguishes that from the precondition having permanently stopped
materialising, which would let the lane report success forever while
exercising neither contract. `.github/scripts/chaos-not-applicable-rate.mjs`
(weekly `chaos-not-applicable-rate.yml`, its own scheduled lane, never a PR
check — same reasoning as `release-gate-drift.yml`) mines recent `chaos` job
logs and fails if a scenario has recorded not-applicable in every sampled run;
see that script's own header for the full design.

Design notes (flake resistance): every recovery check polls to a
**generous bounded deadline** (never asserts immediately after a fault);
faults are one-shot + idempotent (`kubectl delete pod` / `apply`
policy), retries live on the ASSERT side only; scenarios run
**sequentially with heal-between-each** so one scenario's residue can't
poison the next; metric-based asserts (read back through cerberus's own
Prom head — cerberus has no `/metrics` endpoint) are POST-recovery
corroboration with a settle poll, because OTLP → collector → CH flush
lags the fault by seconds, so during-fault timing keys on immediate HTTP
status + `/readyz` body + kubectl state. The lane is **informational**:
push-to-main + nightly + manual only, never a PR gate, never a
branch-protection required check (k3d is heavy and chaos flakes).

### Layer 14 — Migration-scenario e2e

The only layer whose unit of work is an **operator journey**, not a code
path. Layers 1–13 ask "does this query lower, emit, execute and render
correctly?"; Layer 14 asks "can a team actually move off Prometheus /
Loki / Tempo onto cerberus without losing data, alerts or sleep?" It
encodes the 26 migration user-stories (ASSESS → TEST → VALIDATE → VERIFY
→ CUTOVER → DECOMMISSION) as Gherkin scenarios and runs them across
three infrastructure tiers. `docs/migration-testing.md` is the canonical
reference — story map, tier definitions, honesty contract and phased
build order all live there; this section is the index entry.

Lives in `test/e2e/migration/`: `features/` (the Gherkin corpus),
`steps/` + `lib/` (the godog bindings), `seed/` (the deterministic
all-signal fixture), `archetypes/` (the eight seeded operator
topologies), `tiers/` (per-tier compose stacks) and the tagged Go
entrypoints `tier1_stack_test.go`, `tier1_parity_test.go`,
`tier2_ruler_test.go`. Driven by `.github/workflows/migration-e2e.yml`.

The tiers escalate substrate, not scope:

- **Tier 0 — offline.** No containers. Exercises the `cerberus migrate`
  CLI surface (harvest / explain / classify / rulegraph / gate) against
  recorded inputs. Cheap enough to run on every push.
- **Tier 1 — parity.** Pinned reference Prometheus / Loki / Tempo beside
  ClickHouse + an OTel collector + cerberus, both sides fed from one
  deterministic all-signal fixture, then read back over a
  seeder-published closed window. `cerberus migrate verify` must report
  a zero diverge-count across metric matrices, log entries and trace
  identities. A **negative control** deliberately perturbs one side and
  asserts the harness reports the disagreement — without it a silently
  broken comparator would read as perfect parity.
- **Tier 2 — firing parity.** Tier 1 plus a query-only external ruler
  (Grafana-managed alerting pointed at cerberus), a recording-rule
  write-back bridge and a dead-end notification receiver, so alert
  *firing* — not just query results — is compared. `needs:
  migration-tier1`, because firing parity is meaningless before query
  parity holds.

**Catches:** the failure modes that only appear when a real operator
workflow crosses the whole stack — ingest-bridge type reconstruction
(what the collector writes vs. what the reference backend stored),
schema / label / histogram fidelity across the write seam, rule-graph
classification errors that would silently drop an alert at cutover,
`migrate verify` comparator bugs (via the negative control), and
alert-firing divergence that query-level parity can't see.

**Misses:** everything Layers 1–13 own. Layer 14 is a *workflow* lane,
not a code lane — a lowering or emitter bug only surfaces here if the
archetype corpus happens to name that shape, and it surfaces as an
opaque parity diff rather than a located defect, so fix it at the layer
that pinpoints it. Customer topologies beyond the eight seeded
archetypes are out of scope by construction, as are the declared scope
limits recorded in `docs/migration-testing.md` §6.4.

The lane carries no `pull_request:` trigger and no branch-protection
entry: push-to-main + nightly + manual dispatch only, because the compose
lifecycles are far too heavy for a PR gate. It is not informational,
though — release.yml's `RELEASE_REQUIRED_CHECKS` names `migration-e2e`, so
it is a release-gate required check that blocks a publish (never a PR
merge) on red. The honesty
guardrails in `docs/migration-testing.md` §6.3 — the pinned PASS-assertion
set in `pass-assertions.pin.json` and the coverage baseline in
`coverage-baseline.json` — are what keep a release-gate lane whose PR-time
posture is silence from quietly decaying into a green no-op.

## Property tests

`test/property/` runs rapid-driven property tests under the composite
`chdb,agpl_oracle,chdb_agpl_oracle` tag set. `just property` is the canonical
local entry point and includes all three query heads. The architecture is:

```text
test/property/
  framework.go        — rapid.Check driver, deterministic examples,
                         fail-closed validators, and result comparator
  gen/
    shapes.go         — exact stable ShapeID rosters for every family
    *.go              — random data + shape-aware query generators
  oracle/             — from-scratch evaluators (PromQL / LogQL / TraceQL)
                         that do NOT import internal/{promql,logql,traceql}
                         so the oracle is not the SUT
  promql_test.go      — instant PromQL random sweep + exact roster pass
  promql_range_test.go
                      — range PromQL random sweep + exact roster pass
  promql_exp_histogram_test.go
                      — native-histogram random sweep + exact roster pass
  instant_window_test.go
                      — exact instant-window value oracle, random sweep,
                         edge controls, and exact roster pass
  logql_test.go       — LogQL random sweep + exact roster pass
  traceql_test.go     — TraceQL random sweep + exact roster pass
```

Every family runs two complementary modes. The rapid sweep:

1. Draws a dataset (rapid).
2. Draws a stable semantic shape and a query against that dataset.
3. Lowers the query to SQL, runs it under chDB.
4. Runs the from-scratch oracle on the same dataset.
5. Compares result sets.

Failures shrink to a minimal repro via rapid's automatic shrinking and
land in the standard test output. This sweep widens literals, data values,
window geometry, and label combinations; it is not used as probabilistic proof
that every finite query shape happened to run.

The deterministic roster pass executes exactly one live differential for every
published `ShapeID`: a stable bounded seed sequence derived from the ID builds
candidate datasets and queries, the independent oracle selects the first
candidate with non-empty row evidence, and the real HTTP/chDB pipeline evaluates
only that selected input. The sequence is independent of roster position, so
inserting or reordering a shape cannot silently change another shape's evidence.
Empty or duplicate IDs, a generator that cannot render one of its published
IDs, oracle errors, and bounded searches with no row evidence fail the
exact-roster tests.

`test/regression/property_live_roster_floor_test.go` independently discovers
the six deterministic roster runners and the six randomized rapid sweeps from
their Go call sites. It requires exactly one of each family and verifies that
the workflow executes the composite tag set with exactly 500 rapid checks.
Registry prose, a compiled-but-unexecuted test, or a deterministic example left
behind after deleting its randomized sweep cannot satisfy that floor.

Both modes fail closed at the harness boundaries. A metrics dataset must have
non-empty series, metric names, and seed DDL; a logs dataset must have non-empty
records and seed DDL; a deterministic example may carry exactly one model
family. Every query must carry a non-empty stable shape ID and non-empty query
text. An oracle error is a harness failure and a system error is a
product/substrate failure: even when both sides error, the result is red rather
than a false agreement. Rows are compared only after both sides return
successfully.

### Exact semantic-shape roster

`test/property/gen/shapes.go` is the executable source of truth. Its 86 stable
IDs are grouped as follows (brace notation below denotes the exact listed
expansion, not an open-ended prefix):

- **PromQL instant — 6.**
  `promql.instant.{selector,sum,sum-by,rate,sum-rate,label-replace}`.
- **PromQL range — 4.** `promql.range.{selector,sum-by,rate,label-replace}`.
- **PromQL native histogram — 20.**
  `promql.native-histogram.{function.count,function.sum,function.avg,`
  `function.stddev,function.stdvar,fraction,selector,sum,sum-by,rate,increase,`
  `quantile-selector,quantile-sum,quantile-sum-by,quantile-rate,`
  `quantile-increase,quantile-sum-rate,quantile-sum-by-rate,`
  `quantile-sum-increase,quantile-sum-by-increase}`.
- **LogQL — 12.**
  `logql.stream.{selector,line-contains,line-excludes,label-format,ip-contains,`
  `ip-excludes,pattern-contains,pattern-excludes,pattern-contains-prefix,`
  `pattern-contains-suffix,pattern-excludes-prefix,pattern-excludes-suffix}`.
  The unqualified pattern pair uses a floating `<_>token<_>` match; the
  prefix/suffix pairs pin the anchored `token<_>` and `<_>token` semantics.
- **TraceQL — 20.**
  `traceql.selector.{service,resource-attribute,span-attribute,regex,`
  `negated-attribute,conjunction,scope-collision-resource,`
  `scope-collision-span,scope-collision-conjunction}`;
  `traceql.intrinsic.{duration,status,name}`;
  `traceql.structural.{child,descendant}`; and
  `traceql.pipeline.{count,duration-aggregate,duration-aggregate-min,`
  `duration-aggregate-max,duration-aggregate-sum,select}`. The unsuffixed
  `duration-aggregate` ID is the average-duration shape. The three
  `scope-collision-*` shapes target the same "environment" attribute name
  stamped at both the resource and span scopes with disjoint value pools
  (see gen/traceql.go's `TraceQLScopeCollisionAttributeKey` doc).
- **PromQL instant window — 24.** The exact Cartesian product
  `promql.instant-window.{wave,positive-increments,monotonic-running-total}.`
  `{sum-over-time,count-over-time,avg-over-time,max-over-time,min-over-time,`
  `rate,increase,delta}`. These prefixes describe the values stored in the
  gauge-table fixture; they are not OTel aggregation-temporality claims.

When a generator widens, update its stable roster and this manifest in the same
change. The independent oracle under `test/property/oracle/<head>/` (or the
inline instant-window oracle for that family) must be able to evaluate every
new shape before the generator publishes it, never the reverse.

## Gremlins mutation

`.gremlins.yaml` carries the enabled mutator set and nothing else — no floor.
Every efficacy floor is per-leg: the phase table — scope, efficacy floor, worker
cap, exclude set, and the rationale behind each — lives in
`.github/scripts/mutation-phases.mjs`, `.github/workflows/mutation.yml`
expands it into the `mutate` job's matrix, and
`.github/scripts/gremlins-threshold.mjs` enforces it against the report JSON.
An unscoped whole-repo `just mutate` reports rather than gates: `.gremlins.yaml`
carries no threshold keys (gremlins reads `unleash.threshold.efficacy` /
`unleash.threshold.mutant-coverage`, and a top-level `threshold-*` key is
silently ignored, so a floor written there would not exist). The rolled-up
`mutation` context runs on every PR and merge-group entry but is not a required
status check on `main` or on the publish path; it is required only on a pull
request into a `release/*.x` maintenance line (see the CI-gate inventory
above). It keeps a real, diff-scoped per-PR selection rather than charging
every pull request for a repository-wide sweep.

On a pull request the lane runs the phases whose scope that PR changed,
and only those. A production-only edit uses gremlins' native merge-base
changed-line filter inside its selected phase. A test, fixture, delete-only,
binary, or malformed changed-line projection runs the selected phase in full;
an incremental report with zero executable mutants also reruns the selected
phase in full before it may report. A PR editing only docs or mutation harness
code runs no mutation leg—the harness's focused Node guards cover those
changes—and the aggregator passes through honestly. Push-to-main, the nightly,
and a manual dispatch sweep the FULL matrix. Registry edits are projected to
the mutation lane's semantic execution and ownership fields across the base
and candidate revisions so the focused guards can validate relevant changes.
Local-only Just recipes do not select CI mutation legs because the workflow
does not consume them.
`.github/scripts/mutation-matrix.mjs` computes that selection from the PR's own
diff against its merge base and is unit-tested in the `forbid-skip` job. If the
PR/merge-group diff or its semantic registry projection cannot be computed,
selection fails and the required aggregate reports red; a PR is never silently
promoted to the full matrix.

Mutation ownership is checked bidirectionally before phase selection.
The `quality.mutation` lane's `package_globs` in `.github/ci-lanes.json`
declare an independent source universe; `.github/scripts/mutation-matrix.mjs`
enumerates the mutable non-test Go files in that universe and reconciles them
against the scopes and exclusions in `mutation-phases.mjs`. Every
registry-owned source file must have exactly one phase owner, and no phase may
claim source outside the registry surface, and every phase must own at least one
such mutable file. A third, independently declared
production-scope anchor in `mutation-phases.mjs` prevents a synchronized
registry-and-phase deletion from erasing its own evidence. Deleting a whole
phase, creating an exclusion gap, duplicating ownership, narrowing the registry
around an existing phase, or deleting the same scope from both mutable
declarations therefore fails. On a scoped change, a registry-owned changed path
with no phase owner also fails instead of selecting an empty matrix.

Each selected leg first computes a content key over everything its verdict
depends on — every file under every main-module package directory in its Go
test closure, the data its tests read by literal path, `go.mod` / `go.sum` /
`.gremlins.yaml`, the Go toolchain and build environment, git's version and
pinned diff settings, the runner image, the gremlins fork commit, its matrix
row (with, for a changed-line leg, the closure-scoped hunks of the
`git diff --merge-base` output gremlins itself reads in place of `diff_ref` —
scoped so a commit outside the closure, such as a docs edit, never moves the
key), the per-mutant bounds and rapid seed, and the harness scripts and
workflow — and looks it up with `actions/cache`. A validated hit skips
gremlins, prints the key, the producing run and the stored survivors, and
re-gates the stored report in the efficacy threshold step; a miss runs
gremlins and stores the verdict, failing ones included. A leg whose tests link
rapid without a pinned seed (`CERBERUS_RAPID_SEED`, set by the workflow,
applied by the package's `rapid.seed` hook) is never cached, and neither is a
verdict that a re-scoring of its own timed-out mutants could flip; a mutant
that completed on the producing runner and would time out on a slower one is
not covered. Every leg uploads a provenance record. For each cache hit the
`mutation` aggregator recomputes the leg's key from its own checkout,
validates the entry against it, and verifies through the API that the entry
was produced by a completed `mutation.yml` run of the same pull request whose
harness files match the current ones; a missing or unverifiable record fails
the check. The cache is read and written on pull requests only, where
`actions/cache` scopes each entry to the PR that wrote it. Main pushes, the
nightly, dispatches and merge groups always run gremlins, and the aggregator
refuses a cache record there. Setting the repository variable
`MUTATION_CACHE_DISABLED` to `true` turns the cache off on pull requests as
well.

A leg that misses runs gremlins with a per-mutant verdict cache
(`--cache-dir`), so a push that changes one file of a leg's closure re-runs
only the mutants whose verdicts that file can move. gremlins keys each verdict
on its own binary, the toolchain, the environment, the mutation, and the
content of the mutated package's `go test` dependency closure, and records every
file and environment variable the tests read through `-test.testlogfile`; a
lookup misses on any difference. The leg's runner inputs (the runner image, the
per-mutant bounds and rapid seed, and the runner scripts) are handed to it as
`--cache-salt`, and the variables that change on every run
(`.github/scripts/lib/mutant-cache-env.mjs`) are left out of the key with
`--cache-env-ignore`; `mutation-run.test.mjs` fails if any Go source under
`internal/` names one of them. The directory is restored with `actions/cache` under the same
pull-request scoping as the leg cache, only when the leg cache is on and the
leg is cacheable. Before the restore, the leg lists the pull request's own
per-mutant entries through the API and takes the newest one whose producing
run passes the same producing-run verification the aggregator applies to a
leg hit, passing over entries of a run still in progress; it restores that
exact key, and uses the directory only when its provenance names the verified
run. Anything else starts the leg with an empty directory.

The selector also pins the phase table's efficacy threshold to an independent
95% minimum. Lowering the shared phase constant cannot turn every leg into a
green zero-evidence run.

The phase inventory is not restated here. `mutation-phases.mjs` is the
one place that carries it: leg names and per-leg efficacy floors change
with the packages they cover, and a table duplicated into prose drifts
out of step without anything going red. Read the module.

`internal/logql` is split into four sibling matrix entries (each scoped
to `./internal/logql` but with disjoint file regexes) to
keep the `go test ./internal/logql` cycle under the ubuntu-latest memory
ceiling. Its `internal/logql/lsyntax` parser
subpackage gets its own pair of dedicated legs (`phase4-logql-parser` /
`phase4-logql-lsyntax`, mirroring the `internal/traceql/ast` split
below) rather than being swept into the four `internal/logql` legs —
gremlins recurses into every subdirectory of a scope, so leaving
`lsyntax` unexcluded there let a relocated, heavier test file bloat
every one of those legs' `go test` cycles (2026-07-25 incident). See
`.github/scripts/mutation-phases.mjs` for the per-phase exclude sets.
Those patterns are handed to Go's regexp, so `mutation-matrix.mjs`
rejects any that reach for lookaround or a backreference — RE2 has
neither, and a leg that only discovers this at run time has already
spent its checkout and toolchain setup.

### Per-mutant time budget

Each mutant is bounded twice, because there are two things to bound and they
scale with unrelated quantities.

`go test -timeout` bounds the test RUN. The Go toolchain starts that clock when
the test binary starts, so compiling the mutated package cannot consume it. This
is the leash that matters: a mutant that inverts a loop advance never terminates
and allocates per iteration, and this is what stops it.

A context deadline — the run bound plus a compile allowance — bounds compilation
and the run together, as a backstop. No `-timeout` can bound a compile that has
hung, because there is no test binary yet to enforce one.

See [test-strategy.background.md](test-strategy.background.md) for the
incident (#2910) that split these two bounds apart.

The other half of that fix is how a verdict is read. `go test` reports a failing
test, a package that does not build and a test that ran past its `-timeout` all
as exit status 1 — only the test *binary* exits 2, and gremlins spawns `go` — so
the fork scans the child's output to tell them apart. Taking the exit status at
face value credits a timeout as a detection and books a mutant that never
compiled as one too.

Both bounds are MEASURED, per leg, per run. `.github/scripts/mutation-run.mjs`
times one mutant's worth of work before gremlins starts — it appends a byte to
the largest production file in the leg's scope, runs the scope's tests exactly
as gremlins runs them for a mutant (`-count=1 -failfast`), and restores the file
— then scales what it measured by the number of mutants gremlins will run
concurrently and by a named headroom multiple. The result is clamped into
`[MUTANT_TIMEOUT_MIN, MUTANT_TIMEOUT_MAX]`, both declared in
`.github/workflows/mutation.yml`. The edit is load-bearing: Go's build cache is
keyed on content, so timing an unedited package times a cache hit and measures
nothing a mutant will ever pay.

The measured cycle is passed as BOTH bounds: as `--timeout-max` (the run leash)
and as `--compile-allowance`. The probe times a whole recompile+link+run and
cannot separate the run from the compile inside it, and the cycle is an upper
bound on each of them, so neither bound can starve an honest mutant. Their sum
is the deadline gremlins gives up at, and it is what the memory guard's hold is
sized from — a hold that expired first would exit 0 and book a memory runaway as
`LIVED` rather than `TIMED OUT`.

It is measured because the dominant cost is a COMPILE, and a compile's cost is a
property of the package and the runner rather than of the test suite — see
[test-strategy.background.md](test-strategy.background.md) for the
per-package measurements (#2903) that established this.

`MUTANT_TIMEOUT_MIN` is the floor a measurement may raise but never lower, so a
probe that cannot measure anything leaves the lane exactly where it was.
`MUTANT_TIMEOUT_MAX` is the ceiling, so one pathological measurement cannot
spend the job's whole `timeout-minutes` on hung mutants — and a leg that hits
that job timeout reports `cancelled`, which the `mutation` aggregator fails.

gremlins itself computes the run bound as
`min(timeout-coefficient x max(coverage_elapsed, 1s), timeout-max)`, where
`coverage_elapsed` is the wall time of its own coverage pass — the same
compile-dominated quantity, but taken on whatever build-cache warmth the
invocation happened to inherit. `mutation-run.mjs` neutralises that input: it
derives `--timeout-coefficient` as `ceil(budget / 1s)`, so
`coefficient x max(elapsed, 1s)` is at least the budget for any elapsed time and
the measured budget is the sole budget on every invocation.

The coefficient is passed on BOTH of `mutation-run.mjs`'s invocations, because
the changed-line run reruns the phase in full, in the same job, when it finds
zero executable mutants — see the background doc for the incident (#2692) a
warmed build cache on that second invocation caused before this neutralisation
existed.

### Which timeout is which, and which one counts

A mutant is leashed twice. `go test -timeout` bounds the RUN, on a clock the Go
toolchain starts when the test binary starts; a context deadline covering
compile AND run is the backstop, because no `-timeout` can bound a compile that
has hung. The pinned fork reports which of the two claimed a mutant, and the two
answers mean opposite things:

| status          | what fired                                                                         | what it proves                                               | side of the ratio |
| --------------- | ---------------------------------------------------------------------------------- | ------------------------------------------------------------ | ----------------- |
| `RUN TIMED OUT` | the test binary's own watchdog, which printed a `panic: test timed out after` line | the suite did not finish inside a bound no compile can spend | numerator         |
| `TIMED OUT`     | the compile+run backstop                                                           | nothing about which phase spent it                           | denominator only  |

`.github/scripts/gremlins-threshold.mjs` therefore scores a leg as

```text
efficacy = (killed + runTimedOut) / (killed + lived + timedOut + runTimedOut)
```

over every mutant the runner ATTEMPTED to adjudicate. gremlins' own
`test_efficacy` is `killed / (killed + lived)`, which drops both timeout kinds
from BOTH sides. The two are computed over different mutant sets, so neither
bounds the other — with no run-phase timeouts the gate is the stricter, and with
them it can read higher, because a mutant gremlins discards entirely is one the
gate counts as a detection. gremlins' number is therefore reported alongside,
never compared against.

**A `RUN TIMED OUT` mutant is a detection because it changed observable
behaviour.** The original suite finishes in a fraction of the bound — the bound
is this leg's own measured recompile+link+run cycle, times the mutant fan-out,
times 2 for runner variance — and the mutated one does not finish at all. The
test binary itself reports that, in its own output. Nothing about the machine
can manufacture it: compilation is charged to the allowance, not to this clock.
That is the mutation-testing convention of counting a timeout as killed, applied
only where the evidence supports it.

**A `TIMED OUT` mutant is unadjudicated and credits nobody.** The backstop
cannot say which phase spent it: a hung compile reaches it identically to a hung
run, and so does a mutant `.github/scripts/mutant-memory-guard.mjs` reaped for
breaching the per-mutant RSS ceiling — the guard kills the child and then HOLDS,
precisely so that no exit status of its own can be read as a verdict, which also
destroys the only evidence the run-phase credit is read from.

The rule the formula encodes: **the score must be monotone non-increasing in
the UNADJUDICATED count.** Moving a mutant into `TIMED OUT` may never raise the
number the gate reads. A gate that breaks that rule pays a slower runner in
efficacy points, and a green run then proves the machine was busy rather than
that the tests are strong.

The one asymmetry is deliberate and is pinned as its own test: moving a mutant
`LIVED` -> `RUN TIMED OUT` DOES raise the score, because a survivor that stops
terminating has stopped surviving. That is why the two statuses may not be
collapsed, and why the gate's status set is CLOSED — a status it does not
recognise fails the run rather than being dropped from both sides of the ratio,
which would raise a leg's score for free.

Counting EVERY timeout as a detection — on the premise that a mutant
exhausting the budget broke termination rather than lost a race with the
compiler — breaks this rule; see
[test-strategy.background.md](test-strategy.background.md) for the two run
signatures that falsify that premise.

The three halves are paired, and none of them is optional. The split leash
(#2929) is what makes the run bound mean the run. The measured budget keeps an
honest leg from timing out for the compiler's sake. The backstop's place in the
denominator is what makes it safe to get that measurement wrong in the tight
direction, because an undersized budget shows up as a RED leg instead of a
flattering one — a collapsed run bound manufactures `RUN TIMED OUT`
specifically, which is why the budget-collapse floor is computed over NORMAL
verdicts (killed or lived) only.

A surviving mutant is either (a) a legitimately weak assertion that
needs strengthening, (b) a functionally-equivalent mutation (`<` vs
`<=` on a boundary that's never hit, slice-cap arithmetic on a hint
whose slice never leaves its builder), or (c) a missing test. The
gremlins JSON artifact on each run names the file + line + mutation
kind. Slice-cap arithmetic belongs to (b) far less often than it
looks — see "When a capacity mutant is equivalent" below.

### Surviving-mutant policy

When a mutant survives the phase threshold, pick the remedy in this
order — the goal is to keep production code clear and let the test
suite carry the discipline:

1. **PREFERRED — prove equivalent.** Add a comment in the source
   explaining why the mutated branch is semantically identical to the
   original, and add (or extend) that source file's own
   `<file>_mutation_test.go` "NOT KILLABLE — documented, not defended
   by a test." footer with the same reasoning. Do **not** drop the
   leg's `efficacy` in `.github/scripts/mutation-phases.mjs` to
   "absorb" it: `MUTATION_MIN_EFFICACY` (95, declared independently in
   `.github/scripts/mutation-matrix.mjs`) is a floor no phase entry may
   go below, checked by `tableViolations` and enforced in CI — see
   "Gremlins mutation" above for why it exists (to stop the *shared*
   phase constant from being lowered to buy every leg a green
   zero-evidence run) and note it applies just as absolutely to a
   single leg's own override. A proven-equivalent mutant is a
   PERMANENT cost: gremlins v0.6.0 has no per-mutant suppression (only
   a whole-file `--exclude-files`, see `.gremlins.yaml`'s own note), so
   every future run pays it again with no way to net it out of the
   kill/live ratio. The only lever available to absorb that permanent
   cost while staying at-or-above 95% is the leg's own size: keep a
   leg's documented-equivalent count comfortably under 5% of its own
   `gremlins unleash --dry-run`-measured mutant total — the same
   dilution principle the phase4-promql-h merge (cerberus issue #2730)
   already applies to a transient CI-timing flake, generalised to a
   permanent one. Cerberus issue #2741 found `phase2-other` at 10
   documented equivalents against 356 measured mutants (≈2.8%,
   comfortably under that margin) once the SIX real gaps that actually
   caused its 94.80% failure were fixed — the equivalents were never
   the cause. See `mutation-phases.mjs`'s own `phase2-other` comment
   for the running count. If a leg's equivalents ever approach the
   margin, re-partition it wider (`mutation-phases.mjs`'s own
   "Rebalance by re-measuring" rule) rather than touching `efficacy`.
2. **ACCEPTABLE — add a distinguishing test.** Write a unit / property
   test whose output differs between the original and the mutated
   branch. This is the right call when the mutation reveals real
   under-tested behaviour.
3. **REJECTED — refactor production code to make the mutant
   distinguishable.** This is the DEFEAT-MUTANT shape — the
   codebase loses clarity to satisfy the mutation tool. Don't do it.

Before picking a remedy, ask **why the mutant was reachable at all**. A
mutant reported LIVED is by definition COVERED, and in an emitter
package that coverage routinely comes from somewhere that pins nothing.
An emitter's real tests are build-tagged (`//go:build chdb`,
`//go:build integration`) because emitted SQL is proven against an
engine, and the mutation lane compiles the UNTAGGED build, so for it
those tests do not exist. What is left untagged is often only a
DISCRIMINATION test — `chplan_ir_discriminates_test.go` asserts two
plans emit *different* SQL, never what either one emits — which
executes the emitter's lines while asserting nothing about them.
Covered-and-unpinned is remedy 2 every time and never remedy 1: the
mutant is not equivalent, it is undefended, and no coverage floor can
see the difference. The tell is a source file with no untagged
`<file>_mutation_test.go` beside it. Cerberus issue #3221 found 21 of
`phase2-other`'s 27 survivors in three files in exactly that state,
after #2338 and #2741 had each closed the same leg's failure as an
instance; that issue's answer to "should the clustered files become
curated legs of their own" — no, plus the graduation rule that replaces
the question — is recorded in `mutation-phases.mjs`'s own
`phase2-other` comment.

Remedies 1 and 2 are opposite verdicts on one mutant, so recording both
means one of them is false — and it is almost always the kill, because a
`// TestX kills …` header costs nothing to write. Two mutants on `main`
carried both, in one file, and the lane recorded each of them LIVED
while a header claimed the kill: `exemplars.go`'s Attributes-map
capacity hint, whose "kill" conceded in its own prose that it gave the
tool "a path to call it dead anyway", and `exemplars.go`'s
`maxPerSeries` guard, whose "kill" asserted the mutated form would emit
`LIMIT 0 BY ...` when `Limit(0)` in fact leaves the statement
byte-identical. The second is why grepping for hedged prose is not the
answer: it was confidently worded and simply wrong. The required
`forbid-skip` job therefore runs
`.github/scripts/forbid-contradicted-mutants.mjs`, which resolves the
construct each verdict cites and fails when one construct carries both
(cerberus issue #2958). A false kill is worth retiring on its own
terms: it never earned the leg an efficacy point, because the mutant it
named was already counted as LIVED.

One construct is not one mutant, so two verdicts on one construct are
not automatically a contradiction. `prewhere.go`'s
`best < 0 || r < best` hosts one CONDITIONALS_BOUNDARY per operand, one
killed and one proven equivalent; and `builder.go`'s
`err != nil && srcErr == nil` carries CONDITIONALS_NEGATION mutants a
test kills alongside an INVERT_LOGICAL mutant a footer proves
equivalent. Both pairings are legitimate.

Keeping them legible costs two habits. **Cite the operand, not the
expression** — a citation spanning both halves of a `||` adjudicates
neither, and narrowing it is what lets the two notes stand side by side.
**Name the mutator** when a construct carries more than one: two notes
naming disjoint mutators are describing different mutants, and a note
that names none cannot claim that defence. Both habits make the note
more useful to the next reader, which is why the gate asks for them
rather than for an exemption.

Naming the mutator once per note is enough. A footer that states the
rewrite in its opening paragraph and then enumerates the sites it
applies to — as `internal/promql`'s `||` -> `&&` INVERT_LOGICAL ledger
does across ten citations — is the clearer way to write it, and the gate
reads the preamble's mutator for the citations it introduces. That
inheritance needs the note to be unambiguous: a preamble discussing two
mutators lends neither, because it cannot say which one the list is
about.

A mutator can also strike one construct twice — `*2` and `+6` in
`len(groupAliases)*2+6` — and there the gate reports the pair even
though both verdicts are true. Narrowing both citations to the operand
each is about is the remedy; it is the same habit as the first, and the
note ends up saying something definite instead of something ambiguous.

Prior PRs #504 and #664 carry remedy-3 refactors. They are not
reverted (their diffs are load-bearing for the published
thresholds), but new violations should follow remedy #1 or #2.

#### Read the mutant; do not retype it

Both remedies need to know what the mutant IS, and a survivor's
`(file, line, column, mutator)` tuple does not say. gremlins mutates the
parsed **AST** and re-prints the file with `go/printer`, so a mutation
that moves an operator to a different precedence level comes back
re-parenthesised in order to preserve the tree. INVERT_LOGICAL on the
first `&&` of `a && b && c` is `(a || b) && c`, never `a || b && c`;
INVERT_BITWISE crosses Go's `&` / `|` levels the same way. The two
programs are both legal, both real, and killed by different tests.

So retyping the mutant from the report — swapping the operator at that
line and column in an editor — can adjudicate a mutant the lane never
ran. That is a live failure mode, not a hypothetical. Cerberus issue #3215
records two tests written against the text-level rewrite of the
`isAttributeRead` predicate in `internal/traceql/lower.go`, and then the
conclusion that the lane must be testing stale sources — while the lane
was reporting the AST-level mutant correctly the whole time.

The lane prints the answer. `.github/scripts/mutation-run.mjs` passes
`--output-diff-statuses l`, so every LIVED mutant's log line is followed
by a unified diff of the original source against the source that
actually ran:

```text
 LIVED INVERT_LOGICAL at lower.go:2226:30
-    return v.Fn == chplan.FnIf && len(v.Args) == 3 &&
+    return (v.Fn == chplan.FnIf || len(v.Args) == 3) &&
         isAttributeRead(v.Args[1]) && isAttributeRead(v.Args[2])
```

Read that diff before writing either a test or an equivalence note. It
is asked for on survivors only: killed mutants need no adjudication, and
printing a diff per kill would bury the handful that do.

#### When a capacity mutant is equivalent

"An `ARITHMETIC_BASE` mutant on a `make` capacity argument is
equivalent" is the single most attractive wrong claim in this file's
adjudication history, and it is wrong on a property that is not visible
anywhere in the mutated expression. It survives only where BOTH of these
hold, and each has to be checked at the site:

- **The slice never escapes its builder.** `cap` is the observation, and
  a test can only take it on a header it can reach. A slice that is
  ranged over and measured with `len` inside one function and then
  dropped is genuinely unobservable; one that becomes a field of a
  returned value is not. `internal/logql/detected_level.go`'s
  `detectedLevelSourceExpr` hosts one of each — `keys := make([]string,
  0, len(allowedLevelFields)+1)` stays local, while `args :=
  make([]chplan.Expr, 0, len(keys)*2+1)` becomes the returned
  `FuncCall`'s exported `Args` — so the same mutator on two hints in the
  same function earns opposite verdicts. Reaching the header through an
  unexported field is enough; the closure in `exemplars.go` that settled
  cerberus issue #2958 is the one shape Go offers no way to read at all.
- **The finished capacity does not read the hint back.** `cap` is the
  observation, and it answers the hint only while the builder has not
  grown past the pre-allocation. Where it has not — whether the appends
  fill the hint exactly or leave it under-filled, since an under-filled
  slice never grows and keeps the capacity it was made with — the
  finished slice still reports the hint and `cap` reads the arithmetic
  straight back.

  That is necessary and not sufficient, and the gap is where the sweep
  found its one real equivalence: the MUTATED hint has to finish on a
  different capacity too, and `append`'s growth schedule can land it back
  on the true one. `internal/promql/schema_lookup.go`'s
  `make([]chplan.Expr, 0, len(pairs)*2)` escapes into a returned
  expression's exported `Args` and still survives, because `pairs` is 1
  at every reachable call: the true hint is 2, the `*` -> `/` rewrite
  gives 0, and the single two-element `append` grows a zero-capacity
  slice to exactly capacity 2. Both builds finish at cap 2. "Does not
  land back" is therefore a claim to assert rather than narrate, per
  "How a note states a number" below.

`ARITHMETIC_BASE` rewrites each arithmetic token to exactly **one**
other token — `+`->`-`, `-`->`+`, `*`->`/`, `/`->`*`, `%`->`*`. That is
the `tokenMutations` table the pinned `tsouza/gremlins` fork declares for
this mutator, in its engine's token-mapping source. The table is named
rather than addressed by path because an upstream file cannot be cited
from here — see "How a note cites the mutant it adjudicates" below;
`docs/upstream-forks.md` is the pointer to the fork boundary, and
`.github/workflows/mutation.yml` installs the fork by version. So a hint
spelling P operators carries P mutants, and a completed run reports P
verdicts on its line.

Enumerating the four other operators per position instead adjudicates
mutants no run emits, and that is not a harmless over-approximation: it
can report a kill the lane will never collect. The two answers genuinely
differ — the `schema_lookup.go` hint above is unkillable under the `/`
gremlins writes and killable under a `+` it never writes, so an
enumeration of the superset would have called it dead while its leg went
on carrying it as a survivor. An adjudication is against the emitted
mutant set, or it is against nothing.

`test/capmutant` is the shared driver. `AssertKilled` takes the hint's
operator positions, a replay of the builder's append sequence, and a
closure that reads the capacity back through the escape surface; it
asserts the real value's capacity against the unmutated hint, checks the
replay against the real builder so a drifted simulation is reported
rather than trusted, and then requires each emitted mutant to move the
finished capacity. That last step is what makes the first re-checkable,
and it is what a prose equivalence note cannot do for itself.
`internal/{chplan,logql,promql}/capacity_hint_mutation_test.go` carry
one call per adjudicated hint; `detected_level_test.go`'s two pairings
predate the driver and enumerate a deliberate superset of the mutant
set, which its own comment says.

Cerberus issue #2974 asked whether `tsouza/gremlins` should stop
EMITTING these instead — a generator-side narrowing in the family of
cerberus issue #2932's type-check gate, which stopped crediting mutants
that never compiled. It should not, and the reason is the measurement
above rather than a principle about denominators. That gate's predicate
is sound and local: whether a candidate compiles is decided by the candidate, and a
mutant that cannot compile tested nothing on either side of the ratio.
Equivalence is neither. The predicate that would have to be implemented
here — "the capacity argument of a slice that neither escapes nor is
exactly filled" — needs whole-program escape analysis that an AST-level
mutation operator does not have, and its available syntactic proxy
("do not mutate a `make` capacity argument") is refuted by the two
mutants a `cap` assertion kills in the same function as one it cannot. A gate
that suppresses killable mutants because a cheaper predicate could not
tell them apart is an allow-list wearing an operator's clothes,
whatever it does to the denominator. The distinction that matters is
whether the predicate is sound, not whether the count goes down.

### How a note cites the mutant it adjudicates

A `NOT KILLABLE` footer, a `// TestX kills …` header and a
`CONDITIONALS_BOUNDARY at …` failure message all point at the mutant
they are about, and that pointer is the only way a reviewer — or a
later agent — re-checks the claim. It names the **construct**, never a
line number:

```go
// NOT KILLABLE — the arms are semantically identical.
//   range_window.go:`numAnchors-1`
//   range_window.go:emitRangeWindow:`ns%stepNS != 0`
```

The second form scopes the search to one top-level func, and is what to
reach for when the construct repeats in the file. `.github/scripts/
verify-code-citations.mjs`, a step of the required `forbid-skip` job,
resolves every such citation: the path must name a file in this
repository (relative to the citing file's directory, else to the
repository root) and the construct must appear on exactly one **code**
line of that file, or of the named func. Blank lines and whole-line
comments are never searched, so a citation cannot resolve to one.

A `file.go:613` citation is rejected outright, and so are its
`file.go:613:22`, `file.go:108-109` and `file.go:97:23/29/38`
variants — naming the construct removes the class of rot a line number
carries instead of merely detecting it after the fact. See
[test-strategy.background.md](test-strategy.background.md) for the
measurement (cerberus issue #2953) behind that call.

An **upstream** file cannot be cited this way at all: a line number in
Prometheus, Loki, Tempo or Grafana is unverifiable from here and rots
the same way, so upstream references name the file and describe the
construct in prose, without a line number. `.go:` followed by anything
other than a digit or a construct carries no address and is left alone,
which is what keeps `test/rejection-parity`'s `path.go:func#hash` site
identifiers — a data format, not a citation — out of the gate's way.

#### When the citation locates the mutant instead of hosting it

A construct citation has to resolve to exactly one code line, and the
mutated token frequently cannot. `INVERT_LOOPCTRL` rewrites a bare
`continue` or `break`, which no substring singles out; a guard such as
`if shape == chplan.HistogramRowShape` is often spelled identically in
every arm of the switch it dispatches. In both cases the citation names
the nearest construct that IS unique, and the note **says which
relation it is naming**:

```go
// TestAbsentSynthLabels_DroppedNameSkipsNotStops kills the INVERT_LOOPCTRL
// mutant on the `continue` taken for a dropped name, guarded by
// range_aggregation.go:`if dropped[name] {`.
//
// The citation names that neighbouring `if` rather than the mutated statement
// itself: the mutant is a bare `continue`, which no substring singles out.
```

Four anchors recur, and each is legitimate: the guard whose body is the
mutated statement, the statement immediately above it, the assignment
that opens the closure the mutant sits in, and the `case` label of the
arm that holds it. What makes any of them honest is that the **mutated
token is named in prose** — the mutator plus the expression it
rewrites — while the citation supplies the address. A header that names
only the anchor asserts a kill on a construct no mutator can touch, and
is unfalsifiable by reading: the mutation lane reports per mutant and
never per claim, so nothing contradicts it.

The same sentence is what a reviewer checks. A `// TestX kills …`
header is the only record that a mutant was adjudicated, so read it
against the construct it points at: if that construct carries no
comparison, no arithmetic operator and no loop-control token, the note
must say what it is anchoring and where the real mutant sits, or it is
claiming something no run can confirm.

No gate enforces this either: a mechanical version was built and measured
before being rejected as a false-positive machine with zero precision (cerberus
issue #2966) — see the background doc. The residue it would have caught — a
kill claim naming an anchor without naming its mutant — is left to reviewer
attention.

#### The same address, written as prose

The `file.go:613` spelling is rejected, so the identical address
survives one word to its left: `line 613`, `line 92:20`, `lines
273-276`, `col 27`, `(@97:23)` — and, in the worst instance found, a
`line 92` carrying no filename at all, which is strictly less
verifiable than the form the gate already refuses. The same script
rejects these too, reading the note's own prose and the message text of
a `t.Errorf` / `t.Fatalf` — the two places this repository writes notes.
An expected-error string a test asserts on is not a note: the "parse
error at line 5, col 0" that `internal/logql/lsyntax` compares against
describes the USER'S input, and no rewrite of it is available or wanted.

Tree-wide when the check landed it rejected 72 addresses and no false
positives, and the rot was not hypothetical. In
`internal/spansscan/internal_test.go` **all ten** numbers already named
something other than the construct their note describes, landing 8 to
160 lines away on closing braces and unrelated statements. In
`internal/logql/jsonpath_mutation_test.go` and
`internal/promql/gremlins_kill_binary_lower_mixed_test.go` every number
was still accurate — both files had been re-verified a few commits
earlier — which is the same observation from the other side: correct at that moment,
unverifiable always, and one insertion above them from being wrong with
nothing to say so.

Two remedies, and the first is the common one:

- **Drop the number** where the prose already names the token. A note
  reading ``col 20 (`agg.Op != parser.COUNT` → `==`)`` under a citation
  that resolves names the mutant twice; the number is decoration, and
  deleting it leaves the note strictly better.
- **Name the construct** where the number is the only address the note
  carries. Read the note first — the number has usually rotted, so what
  it names by then is not what to cite.

An **upstream** line number is the same violation written about
somebody else's tree, and takes the same remedy the section above gives:
`functions.go`'s `extrapolatedRate`, never `functions.go lines 273-276`.

Three spellings sit outside the model, by measurement rather than
oversight, and none is an escape hatch:

- **`column N` spelled out** was a ClickHouse result column or a text
  column in 10 of 10 occurrences and never a source address, while the
  abbreviated `col N` was a source address in 11 of 11. Rejecting the
  spelled-out form would force a rewrite of correct prose, which is the
  false-positive machine the section below refuses.
- **The hyphenated attributive form** (`the line-116 condition`, `both
  line-277 mutants`) is the same address with the space removed, and it
  stays out for the same reason: of the four in note scope, three are
  `line-3` / `line-4` / `line-5`, the NAMES of log lines in an
  `internal/api/loki` fixture, which no rewrite improves. Requiring a
  space after the keyword costs the single real instance — repointed by
  hand when this landed, leaving none — and buys immunity to the three.
- **An unmarked `N:M` pair** (`at 223:11`, `- 76:23`) is the same
  unverifiable address, and it stays unmodelled because nothing lexical
  separates it from data. The 32 that existed were repointed by hand
  (tsouza/cerberus#2981), so what a rule faces is the data
  alone. Counting the bare pair in note scope — a comment's own prose,
  excluding tab-indented quoted blocks, plus `t.Errorf` / `t.Fatalf`
  message text — it matches 383 times, and every one of those is a
  `1:1` correspondence, a chDB fixture clock time, a slice bound such
  as `src[0:0]`, or a `host:9000`. `76:23` the address and `23:59` the
  timestamp are the same token.

  Narrowing the match to a unit that ALSO carries mutation vocabulary
  was measured rather than assumed, and it is the variant that comes
  closest. On the pre-cleanup tree it flagged 36: 30 addresses and 6
  ordinary prose — two fixture clock times, an anchor timestamp inside
  a `t.Errorf`, and `src[0:0]`. It also missed two, both
  `// --- file.go … ---` section headers, which is the shape most
  likely to reappear. On the cleaned tree that same rule flags the 6
  and nothing else: precision zero, six reds on correct prose, and no
  tolerance file exists to hide them. Rescuing it takes three further
  lexical exclusions each fitted to one of those six items, and it
  still fails open on the header shape. Refused, on the same evidence
  the kill-claim gate above was refused on. Reviewer attention is the
  control here.

#### The code block quoted under the citation

A note usually follows its citation with a tab-indented block quoting
the construct in situ. The backticked span resolves, so the gate passes,
while the block underneath is free to show code the cited file does not
contain — the drift class the citation rule closed, arriving through the
door it did not check.

Only the provable half of that is checkable, and the split is the whole
design. **"The block does not resolve in the cited file" is refused.** A
block that resolves nowhere is indistinguishable from the mutant's
rewritten form — which is the entire point of an adjudication note — and
from an elision or a caret-pointer rule. Measured against the tree that
carried the three real instances, that rule flags 10 of which 3 are
genuine; on the tree after they were fixed it flags 6 of which 0 are.
30% precision falling to zero is the #2966 shape, and it is refused for
the #2966 reason.

**Mis-attribution is checkable**, and is what the gate rejects: the block
quotes a line that exists in this repository, in a file OTHER than the
one its citation names. A reader checking the block against the cited
file will not find it. Nothing legitimate is caught by accident, because
a mutant form, an elision and a pointer diagram all resolve nowhere and
are therefore never asked about — that separation is what makes the
check shippable where the wider one is not. It flags 3 of 3 on the
pre-fix tree and 0 on the tree today: a ratchet with no backlog, which
is what it is for. When a block genuinely quotes another file, say so —
give the block its own citation rather than letting the one above it
speak for code it does not contain.

Two block shapes name nothing to attribute and are skipped. A line that
is **itself a citation**, because an indented citation *list* is the
shape several files use to enumerate mutants, and reading those as
quoted code is wrong 23 times out of 23. And a line with **no identifier
character** — a bare `...`, a lone brace — which would otherwise match
the variadic parameter of an unrelated function and report an artefact
of substring search.

### How a note states a number

A citation that resolves is only half of a re-checkable note. The other
half is the sentence wrapped around it, and a note can carry a perfectly
resolving citation while the prose asserts something the code stopped
doing — the citation still reads as evidence (cerberus issue #2957).

Prose is not machine-checkable in general, so the rule is not to check
the sentence but to keep it from carrying load:

- **A count the source can compute is never written down.** Derive it in
  the test and name the derivation. `wantLen :=
  multiIfArgCount(len(canonicalLevelGroups))` is re-checkable; "the 15
  subsequent appends" is a second, unverified statement of the same fact,
  free to disagree with the first. This is the technique
  `.github/scripts/doc-counts.mjs` applies to documentation prose, applied
  by hand where a gate cannot reach.
- **A property the note claims is asserted, not narrated.** "Any
  arithmetic mutation produces a different capacity" is the whole
  equivalence argument; enumerate the mutations and assert it. A `NOT
  KILLABLE` footer that ends in a testable claim usually means the claim
  was testable all along.
- **A fact the code already fixes is read, not restated.** Where the
  production value is derivable in-repo — a rendered DDL, a registry, a
  schema default — read it. `test/perf/orderby_chdb_test.go` takes the
  metrics sort key it benchmarks out of the DDL `internal/schema/ddl`
  renders, so the harness cannot come to disagree with the schema it
  claims to measure.
- **A measurement stays prose, with its context.** "8-17x fewer granules
  on this grid", "95% efficacy floor" — these describe a run, not a
  structure, and no derivation replaces them. Say what was measured and
  on what, so a reader can re-measure rather than trust.

No gate enforces this: a mechanical checker was weighed and rejected on
measurement rather than taste — see the background doc. Reviewer attention
plus the four rules above is the control, and the first rule is what makes
the other three cheap — a number that lives in an assertion cannot rot
without a test going red.

### Non-terminating mutants and a leg's irreducible ceiling

A hand-written scanner — a lexer, a regex source walk, a replacement
template parser — advances an induction variable by hand. Every mutation
that stops that variable advancing (`i++` -> `i--`, `i += n` -> `i = n`,
`break` -> `continue`, a loop guard negated, an offset arithmetic flipped)
turns the loop into a non-terminating one. The mutated program does not
compute a wrong answer; it computes no answer.

Which is a detection. The suite cannot finish, the test binary's own
watchdog says so, and `RUN TIMED OUT` records it — see "Which timeout is
which" above. No assertion will ever run against a program that never
returns, and none needs to: the mutant already changed observable
behaviour, and the suite's own runtime bound is what observed it.

The class splits on HOW the mutant runs away, and only one half is a
permanent cost:

- **spins on the CPU** — reaches the run watchdog, prints the panic, and
  is credited. Nothing to do.
- **allocates inside the loop** — reaches the 1GiB per-mutant RSS ceiling
  first, and `mutant-memory-guard.mjs` kills it there. The kill destroys
  the evidence the credit is read from, so the mutant is claimed by the
  compile+run backstop as `TIMED OUT`: unadjudicated, in the denominator,
  credited to nobody. This half IS a permanent cost with the same shape as
  a proven equivalent, and for the arithmetic it is worse, because neither
  can be converted into a kill by writing a test.

Neither half is converted by writing a test. The allocating half is
converted by changing the SCANNER, which is a third remedy the
surviving-mutant policy does not name because it is not about tests at
all. A loop whose cursor is advanced independently by every arm has no
structural guarantee that any arm advances it, and the mutation that
stops one arm advancing is what exposes the absence. Two shapes close it:

- **Collapse the advance to one site.** `NormalizeDottedLabels` in
  `internal/logql/lsyntax/dotted_labels.go` computes `next := i + 1` once
  and lets each arm override it, so the walker has one advancing
  expression rather than one per branch.
- **Check the advance once per iteration.** Where the arms compute their
  own end offsets from scanned runs and so cannot share one expression,
  the loop records the offset it began the iteration at and refuses when
  an arm hands it back unmoved: `lexer.run` raises a `ParseError`,
  `scanSourceGroups` and `skipCharClass` decline the way they decline
  every construct they cannot classify, and the two replacement-template
  scans stop.

Both are production robustness properties before they are anything else.
Every one of these scanners reads a string that arrived over HTTP inside
a user's query, so an arm that fails to advance is not a wrong answer but
an unbounded allocation driven by untrusted text — and the process dies
under the OOM killer with no query attached to it, which is the hardest
failure of all to attribute afterwards. What the lane gets out of it is a
consequence: a decremented cursor becomes an observable refusal instead
of a runaway the memory guard reaps. That ordering is the discipline. A
progress check added to move a score, and justified by the score, is the
same mistake as accepting a permanently red leg, inverted; the test to
apply is whether the check survives a reviewer who has never heard of
gremlins.

The check is not free to the lane either. Comparing POSITIONS gives a
`CONDITIONALS_BOUNDARY` site whose `<` form is unobservable — no arm moves
the cursor backwards, so nothing distinguishes "did not advance" from
"went backwards" — and each check therefore trades one proven equivalent
for every runaway it converts. Comparing a consumed COUNT against 1 has no
such site, because real input straddles that boundary on every
single-byte step; prefer it where the arms already return counts, and
take the equivalent where they set the cursor directly.

So a leg's ceiling is arithmetic rather than judgement ONCE its scanners
enforce their own progress: a leg whose BACKSTOP `TIMED OUT` count plus
its documented-equivalent count exceeds 5% of its own attempted total
cannot reach the 95% floor however strong its assertions are.
`RUN TIMED OUT` does not enter that sum. Where the residue is not a
scanner at all, the remedy is the dilution lever the surviving-mutant
policy names — re-partition the leg wider against
`gremlins unleash --dry-run` — and it works only while the combined
permanent cost stays under the margin.

Recognising the class matters because it is easy to misread as budget
starvation and answer with a bigger `--timeout-max`. It is not: these
mutants are non-terminating against any finite budget, so a larger bound
converts none of them — it only makes the leg slower. The tells are the
status itself and the per-mutant memory notice the lane emits: a mutant
that reaches the 1GiB ceiling in a package whose whole test binary peaks
near 100MiB is running away, not running slowly.

## Grafana surface crawler (Layer 9 extension)

`test/e2e/playwright/crawl/` extends Layer 9 from *enumerated* UX
flows to *discovered* ones. Where the iterate-\* specs visit known
surfaces (dashboards, panels, the drilldown-app catalogue), the
crawler (`crawl/crawl.spec.ts`) BFS-walks every same-origin link
reachable from the Grafana root, canonicalizes URLs so the
visited-set converges (path + structural-param keys; dynamic
segments like service names, trace ids, and folder uids
parameterize; `/explore` collapses to one surface), and applies the
same universal oracles on every page — no per-page code:

1. **Zero browser console errors** (no cerberus-origin noise filter,
   ever).
2. **Zero non-2xx responses** on the datasource API families
   (`/api/ds/query`, `/api/dashboards/`,
   `/api/datasources/proxy/uid/`, `…/resources/`) and zero tunneled
   `.results.<refId>.error` bodies — the only sanctioned failures are
   those attributable to a panel's declared
   `cerberus.expect: "error:<substring>"` contract.
3. **Panel tri-state**: every rendered panel ends in
   has-data | declared-empty | declared-error; an undeclared
   "No data" fails with the panel title + URL.
4. **No page-level crash banner** and no visible `role="alert"`
   error banner.

**Interaction sweep** (`crawl/interactions.ts`). Visiting a surface
at its default control state is not enough: the 2026-06-10 maintainer
find — clicking the Traces Drilldown breakdown groupBy "kind"
attribute fired `{… && kind != nil} | rate() by(kind)` and cerberus
422'd on the nil-comparison — was a state no harvested link encodes.
After each surface's base audit the crawler therefore discovers its
view-affecting interactive controls and drives every planned
deviation, each against a **fresh navigation** of the surface
(deterministic provenance: one state = surface default + exactly one
control deviation). Control kinds discovered: tab strips
(`role=tablist`), radio groups (`role=radiogroup`, re-found at drive
time by option-name signature — the generated input ids are
mount-order dependent), select/combobox dropdowns (probed open to
learn their option sets; datasource pickers, sort-bys, level
filters), titled option lists (the Traces Drilldown attribute
picker), metric select tiles, and adhoc-filter builders (driven as
one representative key → value pair). Mutating affordances
(save/delete/create/add-tab), free-text search inputs, and the
time/refresh pickers (owned by iterate-time-ranges) are excluded —
the crawl stays read-only.

State identity follows the URL. A deviation the app encodes into the
URL becomes a **first-class surface**: the canonicalizer retains
*structural* params (`StructuralParamRule` in `crawl/lib.ts`) —
low-cardinality ones verbatim (`?actionView=comparison`,
`?var-groupBy=kind`) with the app's cold-boot default dropped, and
high-cardinality ones parameterized (`?metric={metric}`, the
`{service}` doctrine) — and the BFS visits the discovered state
fresh with the full oracle set. A deviation that does **not** encode
to the URL is audited in place with the same oracles and pins into
the inventory under the state notation
`<canonical>#<control>=<value>` (high-cardinality representatives
record `{rep}` so data-derived values can't flicker the inventory).

Bounding (the locked pairwise design, enforced in
`planInteractions`): structural controls (≤ 12 options) enumerate
**fully**; high-cardinality controls take **one representative**;
cross-control combos form **pairwise via surface chaining** — a
surface pinning one structural param sweeps with the representative
plan (one option per control, each interaction forming a param
pair), and surfaces pinning ≥ 2 params are terminal (visited, never
expanded). Every plan is hard-capped (24 single-sweep / 16 pairwise
per surface); overflow **fails the crawl listing the full plan** —
never a silent truncation. Depth doctrine unchanged: lean sweeps the
configured representative roots (the three drilldown app entries)
with one state per control; full sweeps every eligible surface
exhaustively.

Two sibling specs ride the same lane:

- `crawl/dsquery.spec.ts` — consumer-grade replays through
  `POST /api/ds/query`, the datasource plugin **backend**. The plugin
  decode layer (frames, RFC3339 shapes, enums) fails on wire drift
  the datasource-proxy probes pass through, so this is a distinct
  oracle, not duplication. (Tempo replays only `queryType: traceId`
  — the Tempo plugin backend rejects TraceQL search by design.)
- `crawl/lints.spec.ts` — deterministic data-quality lints. Each lint
  pins a named incident class: histogram degeneracy (all observations
  in one bucket fabricating constant quantiles) on every histogram
  family a quantile panel consumes, and identical-quantile-series
  (p50 ≡ p95 bitwise — the same single-bucket signature).

**One engine, N stack configs.** The crawler is a stack-agnostic
framework: the engine — BFS walk, URL canonicalization, the universal
oracles, the ds/query replays, the lints, and the inventory-ratchet
mechanics — lives in `crawl/lib.ts` + the three specs and never
branches on a stack name. Everything that legitimately differs
between Grafana deployments is declared as data in `crawl/stacks.ts`,
one `CrawlStackConfig` per stack: the default Grafana base URL, the
anonymous-auth assumption (typed `true` — the engine drives no login
flow, and the crawl proves the assumption live before walking), the
crawl scope rules, the per-stack inventory + exclusions file names,
the exact datasource UID set the ds/query replays pin (the live
`/api/datasources` answer must EQUAL it — provisioning drift fails
loudly), the lint input floors (floors on lint *input*, never
tolerances on verdicts), the lean representative seeds, and the hard
page caps. `CRAWL_STACK=<name>` selects the config: unset →
`playwright.config.ts` ignores `crawl/**` entirely (0 crawl tests);
an unknown name → loud error at config-load time, never a silent
skip.

Two stacks are registered: `compose` (the repo-root quickstart stack;
the `compose-smoke` job opts in with `CRAWL_STACK=compose` —
`SWEEP_DEPTH` is `lean` on push-to-main and `full` for release, nightly, or
explicit inventory qualification) and `k3d` (the `dashboard` job in `e2e.yml`; its crawl step
runs on schedule + manual dispatch only, always at
`SWEEP_DEPTH=full`). Ordinary pull requests run neither crawl; their required
Compose proof is the one-stack, browser-free `quickstart` context. Depth changes
states, never rules; `full` crawls exhaustively
under a **hard page cap that fails the run when exceeded**, so
surface growth forces a deliberate cap bump in `stacks.ts`.

**The `compose-smoke` matrix-shard split.** `compose-smoke` is the
slowest lane in the release gate, so it shards across a matrix of jobs. The three
heaviest specs — `iterate-panel-kiosk`, `compose_grafana_smoke`, and
`crawl/crawl` — are each a *single* async `test()` that loops
internally over every dashboard/panel/surface, so Playwright's native
`--shard` (which partitions at `test()` granularity, and CI pins
`workers: 1` in `playwright.config.ts`) leaves them whole and buys
nothing. The split is therefore **logical**: the spec FILES
are partitioned across a matrix of jobs, each booting its OWN isolated
compose stack, balanced by measured wall-clock weight. Whether the lane fans out
at all is the earlier event decision made by
`.github/scripts/compose-smoke-scope.mjs` in the `compose-smoke-scope`
job: ordinary pull requests omit, while push, nightly, release-head pull
requests, and explicit Compose inventory regeneration qualify. The aggregator
reads a skipped setup as green only when that job succeeded AND reported the
event out of scope, so a scope job that crashed fails instead of passing for the
wrong reason. The
partition, the explicit non-compose-smoke exclude list, and the
coverage assertion are the single source of truth in
`.github/scripts/compose-smoke-matrix.mjs` (`compose-smoke-setup`
verifies + emits the matrix; `compose-smoke-shard` runs each shard;
the aggregator job literally named `compose-smoke` needs the matrix
and gates on it so the required-check context still appears). Specs
are **discovered** (`git ls-files`), so a newly added `*.spec.ts` is a
hard CI failure until it is either assigned to a shard or named in the
exclude list — never a silent no-run. `crawl/crawl` uses a
`CRAWL_SHARD_INDEX`/`COUNT` contract: every crawl shard retains BFS
discovery, audits its deterministic owned slice, and uploads that slice
for one merge-and-ratchet step against the pinned inventory. The k3d
`dashboard` job uses the same contract with `CRAWL_STACK=k3d`.

**The surface-inventory ratchet.**
`crawl/grafana-surface-inventory.<stack>.json` pins each stack's
canonical visited set (mirroring `test/oracle/inventory/`'s regenerability
convention). A newly discovered surface — e.g. a Grafana bump adding
an app page — fails the crawl until the inventory is regenerated
deliberately:

```sh
# against a healthy instance of the named stack
CERBERUS_UPDATE_INVENTORY=1 SWEEP_DEPTH=full CRAWL_STACK=<stack> \
  npx playwright test crawl/crawl.spec.ts
```

Coverage shrink (a pinned surface no longer visited) fails
symmetrically and has no regen escape. The per-stack exclusions file
(`crawl/grafana-surface-exclusions.<stack>.json`) is empty by design
and shrink-biased; an entry must document genuine impossibility, and
a URL in both files fails as a stale exclusion.

**Adding a stack.** Register a `CrawlStackConfig` in
`crawl/stacks.ts`, commit an *empty* inventory (`"surfaces": []`,
`stack` field matching the config name, in canonical marshalled form)
plus an empty exclusions file, and wire `CRAWL_STACK=<name>` into the
stack's CI lane. The empty inventory is a **bootstrap convention,
never a steady state**: `assertInventoryBootstrapped` fails every run
loudly — with the regen instructions — until the first exhaustive
crawl's inventory is committed; only the regen run itself
(`CERBERUS_UPDATE_INVENTORY=1`) is exempt. Both registered stacks carry
a committed inventory (the k3d one from tsouza/cerberus#1539, crawled
against a local `just e2e-up && just e2e-seed-rolling` cluster because
booting k3d in CI for a one-off is heavy).

**Regenerating from CI.** Both stacks' inventories can be regenerated
without booting anything locally: dispatch the `e2e` workflow
(`workflow_dispatch`) with `update_crawl_inventory` set to `k3d`,
`compose`, or `both`, then download the matching
`grafana-surface-inventory-<stack>` artifact and commit it through a
PR like any other generated file (`grafana-surface-inventory.compose.json`
is `-merge`-gated in `.gitattributes`, so it is never hand-edited).
The selected stack(s) get `CERBERUS_UPDATE_INVENTORY=1` and forced
`SWEEP_DEPTH=full` on their crawl shard — the compose lane otherwise
runs `SWEEP_DEPTH=full` only on the nightly `schedule` event, and a
regen dispatch below full depth would fail
`crawl.spec.ts`'s own exhaustive-crawl assertion by construction. The
default `none` selection leaves an ordinary dispatch behaving exactly
as it always has (tsouza/cerberus#1826). Deliberately regenerating
either stack's inventory after surface growth follows this path — the
red crawl lane in the interim is deliberate pressure that keeps
bootstrap (or a stale regen) from silently becoming permanent.

**Doctrine: the AI sweep generates oracle classes; CI runs them.**
The crawler exists because an off-CI AI screenshot sweep (2026-06-09)
found 34 unique error signatures across 55 BFS-visited pages —
several on surfaces no enumerated spec visits. Every find decomposed
into a deterministic signal once named; the AI's irreplaceable role
is *discovering which invariants to check*. When a future sweep (or a
human) finds a new bug class: name the deterministic signal, cite the
incident in a comment, implement it — as a universal per-page oracle
in `crawl/crawl.spec.ts` if it applies everywhere, or as a lint in
`crawl/lints.spec.ts` if it's an API-level data-quality rule — and
aggregate violations into the existing `failures[]` reporting. Never
per-surface tolerance lists: if a lint can't be deterministic without
one, narrow its scope by *consumption* (see the
histogram-degeneracy lint's quantile-panel scoping for the pattern).

## Regression meta-tests

`test/regression/` pins past CI failures so they can't silently
recur:

- `goleak_test.go` — process-level goroutine leak detection across
  every handler entrypoint.
- `justfile_test.go` — recipe-shape pins so a `just` syntax change
  doesn't silently break CI.
- `seed_test.go` — the e2e seed program's row-count and metric-name
  invariants.
- `generated_artifact_merge_gate_test.go` — pins the `.gitattributes`
  `-merge` gate on every generated baseline, golden and inventory, and
  fails on a new one that arrives ungated.

### Generated baselines never auto-merge

Every baseline, golden and inventory in this document is written by a
regeneration command, and most are sorted arrays of records. Git's
line-based merge blends two such files *without raising a conflict* when
both sides insert entries at nearby offsets: the record boundaries shift,
names pair with the next record's values, and the result still parses as
valid JSON of a plausible length while every blended entry is wrong. A
ratchet fed that file reports green while measuring nothing.

`.gitattributes` marks these paths `-merge`, so git refuses to blend them
and leaves the path conflicted instead — the only correct resolution being
to take the merged code and re-run the generator. That file is also where
the per-artefact regeneration command is recorded, so the conflict names
its own fix. `compatibility/parity-baseline/` is the one exception
worth knowing before you hit it: it is rebuilt from a compatibility run's
`compat-cases.json` artefact and therefore **cannot** be regenerated
locally.

Server-side GitHub merges (the "Update branch" button, `gh pr merge
--squash`, mergeability precomputation) do not honour `.gitattributes`
`-merge` the way a local `git merge` does — see
[test-strategy.background.md](test-strategy.background.md) for how that gap
was found and what actually closes it. In practice nearly every `-merge`
path also carries a content-exact ratchet that regenerates the artefact from
source and diffs it against the committed file — `TestCardinalityRatchet` /
`TestSolverDecisionRatchet` / `TestScaleWallPin` (`perf-guards`),
`TestCatalogueIsRegenerable` and the surface-parity inventory tests
(`check`), `compat-ratchet.mjs` (`compatibility/*`), `coverage-summary.mjs`
(`coverage`), and the Tier-0 migration goldens via `go test
-tags=migration ./test/e2e/migration/tiers/tier0-offline/...` (`lint`).
`check` and `lint` are REQUIRED and PR-blocking, so those two ratchets stop a
corrupted merge before it lands. `coverage` is required too, but its floor
ratchet runs only when `coverage.yml` decides `run_heavy` (push to `main`,
schedule, dispatch, a `release/*` PR); on an ordinary PR it reports NOT
MEASURED and blocks nothing, so a corrupted `test/coverage-floor/` ledger is
caught by the always-on `coverage-enrollment` structural scan pre-merge and by
the floor ratchet on the landed commit. `perf-guards` and `compat-ratchet.mjs`
(`compatibility/*`) are release-gate lanes (#2230) that likewise catch a
corrupted merge on push to `main`, not pre-merge.

`.github/scripts/generated-baseline-structural-guard.mjs`, wired into the
required `forbid-skip` job, adds a fast, dependency-free structural
pre-filter over the subset of `-merge` paths whose shape was hand-checked
against the committed content: for a flat array, a unique key in sorted
order; for a sharded tree, the invariant only a tree can state — every
shard's key field equals the path it is filed under — and, on both shapes
where the records were verified uniform, one consistent field set. It is a cheap, always-on second
signal, not a replacement for the content-exact ratchets above — a
structural check cannot tell a value that is merely out of place from one
that is subtly wrong.

### Semantic evidence fingerprints

Two hand-authored evidence corpora under `test/semantic/` pin the source
they were written against, and both pins are generated artefacts: a
mutant record's `transformation.pre_image_fingerprint` /
`post_image_fingerprint` (`test/semantic/mutants/*.json`) and the
per-contract-entry values in `test/semantic/replay-fingerprints.json`. The
scheme is region-scoped (`.github/scripts/lib/semantic-fingerprint.mjs`):
a mutant pins its patch's own hunk region — every hunk's context + removed
lines, and context + added lines — never the whole target file, and a
counterexample replay pins exactly what its mechanism runs (a test
function's own source, a fixture file, a compat corpus file). An unrelated
edit elsewhere in `internal/chsql/range_window.go`, `builder.go` or a
lowerer therefore leaves every mutant valid; only an edit inside the
mutated region is drift, and the runner reports it as `invalid-transform`
with a detail naming the fix.

`just semantic-mutant-repin <id>` (re-pins one record from its patch, then
re-runs `just semantic-mutate <id>` so the record is verified against its
declared `expected_detection` in the same step) and
`just semantic-replay-repin` are the only way either pin changes. A patch
whose pre-image no longer occurs in the target must be re-authored against
the current source first — re-pinning cannot repair a hunk that no longer
applies. Both corpora are CI-gated on every PR rather than `-merge`-gated:
the required `check` job's corpus step runs every mutant record for real
against its pins, and the `forbid-skip` job's semantic-replay self-test
recomputes every replay fingerprint against the live tree.

`test/e2e/playwright/crawl/grafana-surface-inventory.{compose,k3d}.json` are
the one `-merge` family that lands outside that list. Live content is reached
through the release-gated `dashboard` (k3d) and `compose-smoke` lanes on the
landed commit, release-head pull request, nightly run, or explicit regeneration.
An ordinary pull request performs no live crawl; its required `quickstart`
canary deliberately has no browser-depth work.
`.github/scripts/crawl-surface-inventory-guard.mjs` closes that in
the required `forbid-skip` job. The inventory's content is a live crawl result
that nothing offline can re-derive, but its committed FORM is not: every
inventory is written through `marshalInventory`
(`test/e2e/playwright/crawl/lib.ts`), whose output — keys `{doc, stack,
surfaces}`, rows `{url, lean}`, rows sorted by `byCodepoint` on `url`,
two-space indent, trailing newline — is a pure function of the content. The
guard rebuilds those bytes and demands equality, so a row out of order, a
duplicate row, a missing or extra field, a reordered key, a re-indent, a
dropped newline or a JSON-duplicate key all fail it. Stacks are discovered by
filename pattern, and discovering none is itself a failure, so the gate cannot
quietly disarm itself when a file moves.

What it does not prove is worth stating: a `lean` boolean paired with the
wrong `url`, still sorted and unique, is bytes the generator could legitimately
have emitted. `lean` has no offline source of truth, so that residue belongs to
`diffInventory` on a live stack — the `compose-smoke` crawl and the k3d
`dashboard` full crawl — and the guard's own header and failure text say so.
`crawl-surface-inventory-guard.test.mjs` carries a negative control per check
plus a pin on the documented blind spot, so the gate cannot rot into a rubber
stamp in either direction.

The form ratchet says nothing about whether the inventory's *content* is a
function of the Grafana application, and it was not. Whether a control keyed its
options verbatim was decided by counting how many options happened to render
against a size threshold, and an option count measures the seeded dataset: the
committed rows carried dashboard tags, detected severity levels, a label name and
a span-attribute name, so a full-depth run against a different seed legitimately
produced a different pin and the ratchet could not tell that from a regression.
`.github/scripts/crawl-surface-inventory-purity.mjs` closes the seed axis in the
same required `forbid-skip` job. It fails on any interaction fragment
(`<canonical>#<control>=<value>`) whose value is neither the representative
placeholder nor a member of a closed option set the control *declares* — either
because its discovery key already embeds the vocabulary (`radio[Grid|Rows]`,
`tabs[a|b|c]`, where the value half says nothing the key half has not) or because
`test/e2e/playwright/crawl/control-vocabularies.json` names it with a rationale.
Undeclared controls parameterize, so after the gate passes there is no literal in
the pin that came from a query result. That manifest is the same file
`crawl/interactions.ts` reads when it plans gestures — two copies would let the
gate certify a pin the crawler never produced — and the crawler re-checks every
declared set against the live app on each run, so a declaration that goes stale
fails the crawl loudly instead of quietly readmitting data.

The visit-order axis is the other half of the same property, and it is
deliberately *not* asserted over the committed bytes: `marshalInventory` sorts, so
re-sorting the rows and finding them unchanged is an assertion that cannot fail.
Order independence lives in the crawl's fold — a canonical's representative is
picked from the candidate set rather than from arrival order, and lean membership
is unioned across candidates rather than read off the fold winner — and it is
pinned by the browser-free `crawl: canonicalization pins` specs, which the
required `forbid-skip` job runs directly so they gate at PR time rather than
only in the de-gated compose crawl shard and the nightly k3d lane. No test in
that grep takes
a `page` fixture, so the step installs `@playwright/test` with the browser download
suppressed and runs in about a second — no stack, no browser, and nothing off the
network beyond the seven packages `npm ci` fetches.

---

For the rationale behind these choices — alternatives considered, incidents, measurements — see [test-strategy.background.md](test-strategy.background.md).
