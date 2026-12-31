# `.github/scripts/` — reusable CI step logic (Node ESM)

Non-trivial step logic — multi-line `bash` / `jq` / `awk` / `perl` embedded
in a workflow `run:` block, or in a Justfile recipe body — lives here as
dependency-light Node ESM (`.mjs`) modules, not inline YAML or `just`
recipes. See invariant 15 in the repo `CLAUDE.md` for the why.

Each module:

- imports only `node:` builtins (no npm deps, no `@actions/*`), so a bare
  `run: node .github/scripts/<name>.mjs` works on `ubuntu-latest` with no
  `setup-node` step;
- reads its inputs from env vars (documented at the top of the file and in
  the table below);
- prints `::error::` / `::notice::` GitHub workflow commands on the
  relevant outcome;
- `process.exit(1)` on failure, `0` on success — preserving the exact
  exit semantics of the bash it replaced.

The one module that runs an npm package in-process is `eslint-run.mjs`: it
imports ESLint from the root `node_modules`, installed from
`package-lock.json` by `npm ci` (in CI, the `setup-node-toolchain`
composite action). Every `*.mjs` file here is linted by it against the
repo-root `eslint.config.mjs`.

`lib/gh.mjs` is the shared helper library: workflow-command emitters
(`error` / `notice` / `warning` / `group`), `capture` / `exec` / `git`
wrappers around `node:child_process`, a `lsFiles` `git ls-files -z`
wrapper, plus `appendStepSummary` / `setOutput` / `exportEnv` for the runner
files. `setOutput` and `exportEnv` differ by consumer, not by mechanism: a step
output has to be named by whoever reads it, while `$GITHUB_ENV` carries a
decision that changes how the REST of the job behaves and has no single reader. Both
build each entry with `fileCommandEntry`: a name outside
`[A-Za-z_][A-Za-z0-9_]*` is refused (`::error::`, exit 1), a single-line value
is written as `name=value` byte for byte, and a value with `\n` or `\r` is
written in the heredoc form under a random `ghadelimiter_<uuid>` delimiter the
value is checked not to contain, so no value can add a second entry to either
file. Every script writes the runner files through these helpers rather than a
local copy. `lib/gh.test.mjs` is the `node --test` guard (ci.yml).

`lib/image-globs.mjs` is the one image-ref glob (`*` never crosses a `/`)
behind every "skip these images" filter: `k3d-image-import.mjs`'s
`IMAGE_IMPORT_EXCLUDE` and `pull-images.mjs`'s `IMAGE_PULL_EXCLUDE`.

`lib/gh-api.mjs` is the one GitHub REST client: `ghHeaders(token)` (the
`Accept` / `Authorization` / `X-GitHub-Api-Version` block), `ghJSON(url,
{ token, what, notFound, init, fetchImpl })` (one request, parsed; `notFound`
is REQUIRED — `NOT_FOUND_NULL` for a lookup that may legitimately miss,
`NOT_FOUND_THROW` for a resource that must exist — so every caller states
what a 404 means to it instead of inheriting one of eleven pasted copies that
disagreed), `issueNumber(value, what)` (an issue or pull request number for a REST path,
as a positive integer, refusing anything else so a value read from a file
cannot add path segments or a query), and `ghPaginate({ url, token, pick,
maxPages })` (every item across
every `per_page=100` page, stopping on the first short one; with `maxPages`, a
walk that never shortens throws instead of returning a silent prefix).
A GET/HEAD that fails in transport, or is answered 502, 503 or 504, is retried
under `lib/registry.mjs`'s attempt budget with a linear backoff, and the final
error names the last status; any other status and every write fail at once.
`GITHUB_PER_PAGE` is the one named copy of the page size. Used by every
script that reads the API: `forbid-deferral`, `rejection-parity-divergence-
liveness`, `update-golden-guard`, `issue-label`, `chaos-not-applicable-rate`,
`release-gate-drift`, `coverage-verdict`, `release-source-pr-dashboard-gate`,
`release-preflight`, `brew-smoke`, `lib/resolve-source-pr`,
`lib/merge-queue-draft`. Tested by `lib/gh-api.test.mjs`.

`lib/merge-queue-draft.mjs` resolves a Mergify merge-queue draft pull request
to the batch it checks: `isMergeQueueDraft(pr, repository)` (the
`mergify[bot]` login, a `Bot` account, a head branch in this repository and the
`mergify/merge-queue/` prefix, all four), `batchNumbers(body)` (the
`pull_requests:` list of the metadata block Mergify writes into the draft) and
`resolveMergeQueueBatch` (reads the live draft and each member, and requires
each member's base to be the draft's and its head to be in the draft's head).
`pr-body-check` and `forbid-deferral` judge a draft by its batch's own
descriptions through it. Tested by `lib/merge-queue-draft.test.mjs`, with the
draft fixture in `lib/merge-queue-draft.fixture.mjs`.

`lib/pull-request.mjs` exports `fetchPullRequest({ apiUrl, repository,
number, token, fetchImpl })`, which reads the live pull request and returns
its `{ title, body }`, throwing when the request fails or either field is
missing. Every pull-request metadata gate judges the live object rather than
the event payload through it: `pr-body-check`, `commitlint-pr-title` and
`dependabot-pr-title`. Tested by `pr-hygiene-metadata.test.mjs` (run in
`pr-hygiene.yml`).

`lib/compat-baseline.mjs` is the one loader and writer of the sharded
compatibility parity baseline (`compatibility/parity-baseline/`): a
`manifest.json` plus a fixed roster of 64 SHA-256 buckets, each case ID owned
by one bucket (`bucketForCaseId`). `loadParityBaseline` reconstructs
`{ heads: { <head>: { passed, total, cases } } }` with one globally sorted
roster per head; `syncParityBaselineHead` rewrites one head's buckets from a
run's case IDs; `materializeParityBaseline` writes a whole baseline. Used by
`compat-ratchet`, `compat-baseline-sync`, `doc-counts` and
`generated-baseline-structural-guard`. Tested by
`lib/compat-baseline.test.mjs` (run in `ci.yml`).

`lib/compose-image.mjs` reads a pinned image reference out of a
docker-compose file: `composeImage(text, repository)` returns the first
`image: <repository>:<tag>` reference or null, and `readComposeImage(path,
repository)` applies it to a file and throws when the file pins none.
`promql-surface-gate` names its reference Prometheus image through it.
Tested by `lib/compose-image.test.mjs` (run in `ci.yml`).

`lib/sharded-json.mjs` stores a flat JSON ledger as a directory of one small
JSON file per entry, so two pull requests editing different entries never
write the same path. Keys split into segments, each percent-escaped
(`encodeSegment` / `decodeSegment`) and joined with `__` (`shardFileName` /
`segmentsFromShardFileName`), which keeps the file-name mapping injective.
`loadShardedMap` / `loadShardedEntries` merge a directory back into the
object a single file would have parsed to; `writeShardedMap` regenerates
one. Used by `coverage-summary`, `coverage-package-floor`, `gen-coverage`,
`doc-counts`, `promql-surface-gate` and
`generated-baseline-structural-guard`. Tested by
`lib/sharded-json.test.mjs` (run in `coverage.yml`).

`lib/run-heavy.mjs` exports `createRunHeavyDecider({ scriptName, ... })`, the
shared `RUN_HEAVY` decision scaffold behind `chdb-run-heavy`,
`coverage-run-heavy`, `property-run-heavy` and `perf-profile-run-heavy`.
Each wrapper supplies its script name and the phrases naming its lanes, and
gets back `decide` (the event-and-scope branching, on
`lib/scope-gate.mjs`'s `runsFullLane`), a fail-safe push source-PR
resolution (`lib/resolve-source-pr.mjs`), and the CLI entry that emits the
decision as a step output. Tested by `lib/run-heavy.test.mjs` (run in
`chdb.yml`).

`lib/mutation-cache.mjs` is the pure half of the content-keyed verdict cache
of one `mutation` leg: the key input classes (`KEY_INPUT_CLASSES` —
toolchain, runner, gremlins, phase row without `diff_ref`, runner env, scope
diff, runner scripts, Go module), `legCacheKey` over them, the entry shape
(`buildEntry` / `validateEntry`, schema `CACHE_SCHEMA`), the timing-stability
rule that decides whether a verdict is cacheable (`timingStability`), and
`validateProvenance` for the per-leg `run` / `cache` provenance records. Its
only importer is `mutation-cache.mjs`, which collects the inputs from a
checkout and drives the workflow steps; `mutation-cache.test.mjs` pins both.

`lib/mutant-cache-env.mjs` names the environment variables the per-mutant
gremlins verdict cache leaves out of its key (`MUTANT_CACHE_ENV_IGNORE`,
passed as `--cache-env-ignore`: the runner's `GITHUB_*` / `RUNNER_*` /
`ACTIONS_*` identifiers, `INVOCATION_ID`, `JOURNAL_STREAM`,
`SYSTEMD_EXEC_PID`, `DIFF_REF` and the memory guard's hold and ledger), plus
`GREMLINS_UNKEYED_ENV`, `envIgnored` and `keyedEnvDigests`, which lists every
keyed variable with a short digest of its value. Used by `mutation-run.mjs`;
`mutation-run.test.mjs` fails when any Go source under `internal/` names an
ignored variable.

`lib/semantic-guide.mjs` builds `docs/semantic-guide.md` and
`docs/semantic-guide.json`: `buildGuide(report, registry)` projects the
`lib/semantic-report.mjs` report into a compact contract index, worked
examples and a selected architectural-rule block, and `renderMarkdown` /
`renderJSON` render it. All three are pure functions of their inputs. Its
importer is `semantic-guide.mjs`; `semantic-guide.test.mjs` pins it.

`lib/k8s.mjs` (started as `lib/bwc-k8s.mjs`, promoted and renamed once a
third consumer outside the bwc lane showed up — cerberus issue #3096) holds
the k8s + in-cluster-ClickHouse lookups the e2e Node scripts share: a namespaced
`kubectl` runner (`makeKubectl`), the bundled-ClickHouse pod lookup
(`clickhousePodName`, by the chart's immutable
`app.kubernetes.io/component=clickhouse` selector label), and a `kubectl exec
... clickhouse-client` query runner in both a never-exits `chQueryRaw` form
(a poll loop treats a not-yet-queryable ClickHouse as "no data yet", not a
hard failure) and an exits-on-failure `chQuery` form (with an optional
`format`, the `TSVRaw` shape the verify scripts read multi-column rows
through). Used by `e2e-bwc-verify-placement.mjs`,
`e2e-bwc-verify-mode-toggle.mjs`, `e2e-bwc-replicated-verify.mjs`,
`e2e-datashard-verify.mjs`, `e2e-datashard-replica-affinity-verify.mjs`, and
`e2e-wait-otel.mjs`. One
source of truth so a new e2e verify/wait script never has to re-copy them.

`lib/shard-coverage.mjs` holds the Playwright spec-partition rules the two
e2e shard-matrix modules share — `discoverSpecs()` (the tracked spec
universe, from `PLAYWRIGHT_DIR`) and `collectShardCoverageViolations()`
(unassigned / double-assigned / phantom / stale-exclude / bad-shard-name).
One implementation means a new rule guards BOTH lanes at once.

`lib/registry.mjs` owns the one retry policy every container-registry fetch
follows — the attempt budget (`registryAttempts`), the linear backoff
(`readBackoffStepSeconds` / `sleepSeconds`), and the classification that decides
whether another attempt is help or harm. It sorts a failure into three classes,
not two:

- **transport** (`isTransientRegistryFailure()`): manifest HEAD failure, TLS /
  reset / DNS / 5xx / module-proxy transport. Retryable — the registry is still
  willing, this attempt just didn't land.
- **rate limit** (`isRegistryRateLimit()`): `429` / `toomanyrequests` / `pull
  rate limit`. **Never retryable.** Docker Hub counts pulls per account, or per
  runner IP when the pull is unauthenticated, over a rolling window measured in
  hours; a retry budget measured in seconds cannot outlast it, and each attempt
  spends more of the quota that is already exhausted. Asked FIRST, because
  BuildKit reports a 429 as `unexpected status from HEAD request …` — a
  transport signature — so the rate-limit answer has to win outright.
  `rateLimitDiagnosis()` is the one explanation every consumer prints for it.
- **everything else**: a genuine build / command failure. Fails on the first
  attempt, unretried.

The same module is the policy for every other network fetch CI performs: the
Go module proxy (`go-module-fetch.mjs`, `go-mod-tidy-check.mjs`), the GitHub
REST API (`lib/gh-api.mjs`), the artifact store (`gh-run-download.mjs`) and the
k3d release binary (`setup-k3d.mjs`).
`transientHttpStatuses` (502, 503, 504) and `isTransientHttpStatus()` are the
HTTP half of the transport class, also recognised in the GitHub CLI's
`HTTP 503: …` output. `retryCommand({ argv, backoffStepSeconds,
neverRetryable, beforeRetry, … })` is the loop for any command-shaped fetch: it
asks `neverRetryable` first, retries only a transient fault, runs
`beforeRetry` before each new attempt, and returns the attempt count and a
verdict. Tested by `lib/registry.test.mjs`.

`pullImageWithRetry(ref, …)` is that policy applied to acquiring one image, and
is the only implementation of the loop: `pull-buildkit-image.mjs` (the buildx
bootstrap image, the one caller that accepts a locally present copy in place of
a fetch), `compose-pull-images.mjs` (a compose stack's fetchable services),
`promql-surface-gate.mjs` (the reference Prometheus it starts) and
`migration-artifact.mjs` (the released image it extracts a binary from) all go
through it. `build-with-registry-retry.mjs` (a build's own `FROM` resolution)
and `chart-kubeconform.mjs`'s image probe apply the same classification to
commands rather than to a single ref. Everything hits the same quota bucket and
fails the same way, so nothing re-derives the policy.

The loop is written once, as a generator of steps (`docker` / `sleep` / output),
with two drivers. `pullImageWithRetry` performs each step synchronously as it is
yielded. `pullImageAsync` performs the same steps without blocking and holds the
image's output; `pullImages(refs, …)` runs a pool of at most
`MAX_CONCURRENT_PULLS` of them — one pull per vCPU of the GitHub-hosted runner,
since each pull's layer downloads are already parallel and its extraction is
not — emits each image's output as one contiguous block when that image
finishes, and returns the images that failed and, under `stopOnFailure`, the
ones never started. `pull-images.mjs` and `compose-pull-images.mjs` acquire
their lists through the pool.

`go-module-fetch.mjs` applies the same three-class classification one registry
over, to the **Go module proxy**. `lib/registry.mjs`'s transport list already
carried the Go-proxy signatures (`http2: stream error`, `INTERNAL_ERROR;
received from peer`, a `proxy.golang.org`-scoped 403), because a `go mod
download` inside a build stage fails exactly like a manifest fetch — so the Go
path imports that policy rather than growing a second one. What it adds is the
class registry.mjs has no analogue for: a **never-retryable** module answer —
`SECURITY ERROR` / checksum mismatch, `404` / `410` / `unknown revision` /
`invalid version` / `no matching versions`, `missing go.sum entry` — asked
FIRST and winning outright, on the same reasoning that makes a rate limit win
there. Retrying a checksum refusal is how a poisoned module eventually gets
accepted.

The pre-pull fetches with `docker pull`, never `docker compose pull`: the two
paths do not share a credential source. Measured four seconds apart in one job,
the CLI pull carried the runner's Docker Hub login while compose's was refused
as *unauthenticated* — so routed through compose, the mechanism built to absorb
Docker Hub failures was spending the anonymous per-IP quota (issue #1565).

`pullImageWithRetry` also reaches the GHCR mirror BEFORE Docker Hub: it pulls
the mirrored copy and `docker tag`s it to the upstream name, so the caller asks
for the upstream ref and the local daemon ends up holding something
indistinguishable from an upstream pull. A miss is a fallback, not a failure.

**Mirror-only mode** is the exception to that last sentence, and the one shape in
which a mirror miss is fatal. A registry can also be UNREACHABLE, which is
neither a refusal nor an answer: when `registry-login.mjs` exhausts its retries
on a `transient` verdict against **Docker Hub**, it exports
`CERBERUS_REGISTRY_MIRROR_ONLY=1` through `$GITHUB_ENV` and exits 0 instead of
failing the job — a Docker Hub outage is precisely what the mirror was built to
survive, and killing the job there fails a lane whose every image is sitting in a
registry nothing has contacted (issue #1933). In that mode `pullImageWithRetry`
**removes** the Docker Hub fallback rather than deprioritising it: a Docker Hub
ref the mirror cannot serve is a hard error naming the image, and
`buildBaseImageRef` returns `null` so a build is never started against a `FROM`
that cannot resolve. The mode constrains **Docker Hub acquisitions only** — a
ref on a registry Docker Hub does not meter (`ghcr.io/…/telemetrygen`, the
released `ghcr.io/tsouza/cerberus` image, `gcr.io/distroless/*`) is reached over
a path the outage cannot touch and is acquired exactly as always. Keying that
refusal off `mirroredRef(...) === null` would conflate "the mirror has no copy
of this" with "this never needed one" and take down the very e2e and migration
lanes the mode exists to save. The alternative —
`continue-on-error: true` on the login — is a regression rather than a fix,
because an unauthenticated job does not fail, it degrades to the shared anonymous
Docker Hub quota and reads as flake on the day that quota runs out. Two jobs opt
out with `ON_TRANSPORT_FAULT: fail`: `mirror-images.yml` READS the inventory from
Docker Hub and `release.yml` PUSHES to it, and a mirror cannot stand in for
either — R6 pins that boundary in both directions, keyed on registry write
permission rather than on a job name. The mode is never entered on a `rate-limit` or `credential` verdict, and
never on a login to any registry but Docker Hub.

Because every login is a hard gate, the ORDER of the two logins decides whether
an outage is survivable, so the `ghcr.io` login runs FIRST in every job — the
primary path authenticated ahead of the fallback. `assert-image-jobs-authenticate.mjs`'s
R5 pins that, and `test/regression/mirror_only_downgrade_test.go` measures the
property the whole mirror rests on: with Docker Hub unreachable, a job whose
images are all mirrored runs to completion, and one whose image is not mirrored
fails loudly rather than pulling anonymously.

`lib/mirror.mjs` is that mirror's inventory and its upstream→mirror mapping —
`mirrorRegistry`, `mirroredImages`, `mirroredRef(ref)`. It exists because
moving every pull onto the authenticated account bucket does not work: an
authenticated CLI `docker pull` of `clickhouse/clickhouse-server` was refused as
*unauthenticated* while `grafana/loki` succeeded on the same path 0.8s later
(run 30713014897), so the refusal follows the IMAGE and not the credential path.
A ref that names GHCR reaches GHCR whichever path resolves it, including the
paths nobody has audited yet, and GHCR's budget is not the one every other
tenant of the runner's IP is drawing on. The packages are **private**, so every consuming
job needs a `registry-login.mjs` step against `ghcr.io` with its own `GITHUB_TOKEN`
and `packages: read`; a job that forgets is slower and quota-exposed, never
broken — except for a retained image, below. Nothing in the tree names a mirrored ref — compose files, Kubernetes
manifests, the quickstart and the Helm chart keep naming Docker Hub, because
operators read those files and should not be pointed at a mirror this project
runs for its own CI.

`retainedImages` (with `retainedDigest(ref)`) lists the inventoried refs whose
upstream no longer serves them, each mapped to the index digest of the copy the
mirror holds. That copy is the source of record: `mirroredRef` names it by
digest, `mirror-images.mjs` reads it back instead of re-copying it and fails
when it no longer resolves, and `pullImageWithRetry` / `pullImages` treat a
mirror miss for it as a hard error instead of falling back to an upstream that
has nothing to serve.

`lib/scope-gate.mjs` answers "does THIS change touch the scope a heavy lane
guards?" — `runsFullLane()` (which events must never take a scoped subset),
`changedPaths()` (the change's own diff — a pull request against its merge base,
a merge-queue entry across `base_sha..head_sha` — or `null` when it cannot be
computed, which callers must read as "run everything" rather than as "nothing
changed"), and segment-wise `underPrefix` / `matchesAny`.
It exists so the two dangerous parts — the always-full event set and the
uncomputable-diff fallback — cannot drift between the lanes that use it.

`lib/lane-harness.mjs` answers the other half of that question: "which files
does the lane ITSELF execute?" — the set that must force the FULL matrix,
because a change to any of them reaches every leg. `laneHarnessClosure()`
derives it from the workflow rather than from a hand-written array: the
workflow's own `node …` steps and `uses: ./.github/actions/…` manifests are the
entry points, and the transitive `.mjs` graph reachable from those — static
`import` specifiers and equally the bare module literals a script resolves
against its own directory to spawn — is the closure. Anchoring on the `node`
verb is what keeps a script that a comment merely NAMES out of the graph, and
whole-literal matching is what keeps prose that mentions a `.mjs` filename out
of it. A hand-written list was the previous answer and it rotted exactly as
lists do: `mutant-memory-guard.mjs` sat in front of every mutation leg's test
binary deciding each mutant's fate and was never added, so a PR editing only the
guard moved every leg's numbers while selecting no leg at all (cerberus #2948).
Deriving makes "the runner gained a file" and "the harness set gained a path"
one event instead of two. Only what the lane READS rather than executes — a
tool's config, `go.mod` — is still declared by the caller, since no source scan
can find it; `*.test.mjs` suites are reachable from no entry point and stay out,
because a test-only edit cannot change a verdict and must not spend the matrix.
An entry point in a form the walk does not model — a checked-in script run
through a shell, which has no module graph — throws rather than being dropped,
so the first one to appear extends the model instead of quietly shrinking the
harness set.

`lib/crawl-budget.mjs` owns the two nested time budgets the Grafana surface
crawl runs under — the SPEC budget `crawl.spec.ts` sets on itself
(`testInfo.setTimeout`) and the JOB cap the shard planners put on the runner —
and the ordering between them: the job cap is always the spec budget plus a
fixed overhead headroom, so the spec times out first and reports a real
`failure` with its partial inventory. Get that ordering backwards and the
runner kills the job instead, which GitHub records as `cancelled` — not a
verdict, and the state that let the nightly full-depth sweep go unenforced.
Both `compose-smoke-matrix.mjs` and `dashboard-matrix.mjs` derive their crawl
caps from `crawlShardTimeoutMinutes(depth)` here, and
`parseSpecBudgetsFromSource()` lets the guard test read the real spec file so
the pinned numbers cannot drift away from what the crawl actually asks for.

`lib/coverage-fold.mjs` (issue #3095, epic #3091) holds the `mode: set`
union fold every coverage-lane profile merge needs: `foldProfile()` keeps one
row per coverage block, the widest execution count seen for it anywhere,
sorted — exactly what `-coverpkg`'s multiply-instrumented raw profiles
require, since every linked test binary emits a row for every block it
links. `just/test.just`'s `_coverage-fold` recipe (a single-file, in-place
fold) and `coverage-merge.mjs`'s two folds (the ratchet-shard fold and the
cover.out+cover-chdb.out merge) all call `writeFoldedProfile()` here instead
of each hand-copying the same three-line awk pipeline. `writeFoldedProfile()`
reads each input a chunk at a time (`readProfileLines()`), so a raw profile
longer than the longest string V8 holds still folds.

`lib/regen-diff.mjs` (issue #3095, epic #3091) is `printDiffStat(paths,
label)` — the "review this diff before committing" banner every
`update-*-baseline` recipe (plus `gen-config-docs`, `bench-report`, and
`migration-golden`) prints after regenerating a committed artefact. Replaces
twelve copies of `@echo` / `@echo "Diff of regenerated <thing>:"` /
`@git --no-pager diff --stat <path...> || true` with one call each; an
absent `label` prints the bare diff-stat with no banner, matching
`update-parity-enrolment-baseline`'s one exception to the pattern.

`lib/rejection-catalogue.mjs` reads `test/rejection-parity/catalogue/`, the
rejection-parity catalogue stored as one JSON shard per lowering source file:
`readCatalogueShards(dir)` returns each shard with its path, and
`mergeShards(shards)` concatenates their entries. Both throw on an empty
directory or a shard without an `entries` array. Shared by
`rejection-parity-divergence-liveness.mjs` and
`rejection-parity-classification.mjs`.

## CI lane registry

`.github/ci-lanes.json` is the machine-readable inventory of Cerberus's test
fences. Schema v1 names every logical lane independently of its current
workflow layout and records:

- its owning workflow jobs, explicit aggregate producer jobs, the one job that
  publishes its check context, and its registry-owned execution roster;
- the test layers, oracle, command or `just` recipes, build tags, package
  surface, substrate, and risk domains it covers;
- its merge, main, and release posture, plus source/artifact applicability;
- timeout and service-level budgets, and its accountable owner.

The inventory is total by construction. Every workflow under
`.github/workflows/` must either own at least one lane or appear in the sorted
`non_lane_workflows` classification. `impact_selection.known_nonimpact_globs`
names the paths (docs, `CLAUDE*`, `LICENSE*`, and similar) that a diff can
touch without ever making a lane relevant; `quickstart-canary.mjs`'s own
`select` step is the one live consumer, pairing it with the `e2e.quickstart`
lane's `package_globs` to decide whether a diff can skip the published
quickstart canary.

`ci-lane-contract.mjs` is the Node-builtins-only schema and cross-reference
validator for the registry, run as `MODE=registry node
.github/scripts/ci-lane-contract.mjs` in the `forbid-skip` job (`loadRegistry`
and `matchesGlob` are also imported directly by `quickstart-canary.mjs`). It
rejects unknown or missing fields, schema drift, unsorted or duplicate IDs, a
missing canonical test layer, nonexistent workflow paths or `just` recipes,
unclassified workflows, prefix-matched protected contexts, unsafe or stale
package globs, invalid execution rosters or aggregate producers, impossible
applicability/posture combinations, an SLO above its timeout, a merge SLO
above 20 minutes, a release-required SLO above 120 minutes, and observational
lanes marked release-required. It also enforces each query head's oracle
floor: PromQL Layer 6a, LogQL Layer 6b, and TraceQL Layer 6c must each retain
source-applicable `execution`, `property`, and `reference` oracle providers
that run on `main` and are required before a release. Every `reference`
provider must additionally name its own head's query-path packages
(`internal/<ql>` and `internal/api/<head>`) in `package_globs`, because those
are the seeds the affected-path derivation below starts from.
`GITHUB_STEP_SUMMARY`, when set, receives a short registry summary. Direct
execution emits a GitHub `::error::` and exits non-zero on any contract
failure.

`lib/lane-closure.mjs` derives what a lane actually validates, rather than
reading it off `package_globs` (#2902). Those globs name a lane's own
directories, which cannot express the fact that every head's SQL flows through
one shared pipeline: PR #2824 moved `internal/chclient`, `internal/chopt`,
`internal/engine`, `internal/config` and `cmd/cerberus`, matched none of
`compatibility.loki`'s three globs, and produced #2895's 144-case LogQL parity
regression on the lane that had just declared itself unaffected. The module
treats the declared globs as SEEDS and unions them with the first-party
dependency closure `go list` reports for those seeds — the same derivation
`lib/golden-shards.mjs` applies to the golden shards, at the scale a 27-lane
sweep needs: one `go list -json ./...` per distinct build-tag set (~20s)
rather than one `go list -deps -test` per lane (~82s). Non-Go inputs — a
compose file, a workflow, a reference-stack config — stay in `package_globs`,
which is why the derived set is a union rather than a replacement.
`merge-risk.mjs` is the live consumer; it exits non-zero rather than falling
back to the raw declaration if the graph cannot be loaded, because a silent
fallback would report the pre-#2902 answer under the post-#2902 name.

`test/regression/ci_lane_registry_test.go`'s `TestCILaneRegistry` binds the
registry to the workflow graph itself — total job ownership, the exact check
names GitHub emits, and the dependency edges that keep an aggregate from
reporting green without its producers — facts `ci-lane-contract.mjs` cannot
see without parsing Actions YAML; it also cross-checks `protected` and
`release_posture` against live branch protection and `release.yml`'s
`RELEASE_REQUIRED_CHECKS`. `mutation-matrix.mjs` separately reads the
`quality.mutation` lane's `package_globs` to decide whether a change to the
registry itself must re-run the full mutation matrix.

An earlier design (issue #2230) additionally planned a selection/report
qualification protocol — a total per-PR lane selection manifest, per-lane
JSON evidence reports, and posture-scoped SLOs — meant to replace branch
protection's fixed required-check set with diff-scoped impact routing. That
protocol shipped in schema (`rollout: "shadow"`, `MODE=reports`,
`selector`/`report_schema_version` fields) but was never wired into any
workflow as an actual selector. #2230 was closed in favor of the simpler
fixed two-tier merge-gate/release-gate split, and the unused protocol was
retired (#2261): `ci-lanes.json` and `ci-lane-contract.mjs` now describe only
what actually runs.

## Semantic contract model

`test/semantic/` is the versioned, hand-authored JSON registry for the semantic
conformance framework (epic #3421, issue #3426): six files — `heads.json`,
`capabilities.json`, `contracts.json`, `verifiers.json`, `bindings.json`,
`executions.json` — separating a semantic CONTRACT (an obligation a head owes
its users) from a VERIFIER (a technique that can produce evidence for one,
with its own detection blind spots), a BINDING (a concrete test offering a
verifier's evidence for one contract) and an EXECUTION (an observed run of a
binding). Every record carries a stable, scope-prefixed ID (`HEAD-`, `CAP-`,
`PROMQL-`/`LOGQL-`/`TRACEQL-`/`SIGNAL-`/`ARCH-` for contracts, `VERIFIER-`,
`BINDING-`, `EXEC-`) that is never recycled — a record that stops applying is
marked `status: "superseded"` with a `replaces`/`replaced_by` pair that names
its successor back, not deleted.

`lib/semantic-model.mjs` is the Node-builtins-only loader and validator —
`loadSemanticModel()` / `validateSemanticModel()`, exported for downstream
catalog work (issues #3427–#3430, #3445, #3456) to import directly rather
than re-parsing the files. It rejects duplicate or dangling IDs, unknown
keys/heads/capabilities, cyclic contract inheritance or replacement chains,
and an empty statement, and it distinguishes malformed metadata (tagged
`[schema]`/`[reference]`/`[cycle]` in `SemanticModelError.problems`) from
missing required evidence (tagged `[assurance]`) — a contract's `status`
(`draft` / `active` / `superseded` / `explicit_deficit`) decides whether
evidence completeness is enforced at all, but never how it reads: only a
fully-covered `active` contract counts as assured, and `computeAssurance()`
buckets every other status as explicitly excluded rather than silently
passing. Assurance is deliberately a SET of required evidence classes plus
independence groups, not a numeric score — a required independence group is
satisfied only by a binding tagged with that exact group, so several
correlated bindings sharing one group can never stand in for a second,
distinct one. `semantic-model.mjs` is the thin CLI `just semantic-check`
runs; `semantic-model.test.mjs` (`node --test`) pairs each of the acceptance
criteria above with both a failing and a passing fixture, plus an end-to-end
pass over the real committed `test/semantic/` files and the real CLI.

`lib/semantic-evidence-adapter.mjs` (issue #3428) is the join between a
binding's `test_ref` and the identity it actually claims to evidence, in
whichever of six ALREADY-EXISTING systems owns it: the property-test
ShapeID rosters (`test/property/gen`), TXTAR spec fixtures (`test/spec/**`,
including the `#sql_optimized` / `#args_optimized` pair a fragment-scoped
`test_ref` can target), the surface-parity inventory
(`test/surface-parity/inventory/`), the rejection-parity catalogue
(`test/rejection-parity/catalogue/`), the QL feature inventory
(`test/e2e/grafana/ql-inventory/`, generated by `test/oracle/inventory`),
and the source tree itself for a plain path reference — a file that must
exist, a `file:TestName` whose file must declare `func TestName(`, a
`file#token` whose file must contain the token, or a directory that must
hold `.go` files. Every binding is resolved through exactly one of the six;
a `test_ref` no scheme can parse is reported as dangling, never skipped.
It never copies a row or an expected answer from any of the six — every
resolver returns a reference or names exactly what's missing, never data —
and it never writes to any of them or to `test/semantic/*.json`. The one
system with no Node-readable serialized form is the ShapeID rosters (Go
compile-time values exposed only through exported functions), so
`test/semantic/cmd/property-shape-export` (an untagged, read-only, thus
fully deterministic Go binary; see its own header) is the one Go export
helper this module needs — run live via `go run`, never cached in a
checked-in file, so the roster data can never itself go stale.
`discoverPropertyRosterFamilies` independently re-derives the six live
property-roster families straight from `test/property/*_test.go` source,
without importing `test/regression/property_live_roster_floor_test.go`'s own
pinned table. `semantic-evidence-adapter.mjs` is the thin CLI (`just
semantic-evidence-check`); `semantic-evidence-adapter.test.mjs` pairs every
acceptance criterion with a real-repository positive case and a
drift/removal negative case. Its CLI is not yet wired into `ci.yml` as a
standing gate — three bindings in the `#3426` example set reference TXTAR
fixtures that were never created (tracked by #3475) — only its `node --test`
suite runs in CI today, the same posture `verify-just-invocations.mjs` uses
below for the same reason.

## Semantic counterexamples

`test/semantic/counterexamples/*.json` (issue #3445) is a bounded,
hand-curated cohort of real historical bugs, each joining a source GitHub
issue, its fix, the semantic contract(s) it violated, how it was originally
FOUND, and which test currently replays it — a triple the six-file model
above never records, since nothing in `contracts.json`/`bindings.json`
points a fixed bug back at the evidence that once missed it. A record never
copies a bug's minimized input into the JSON; it only points at the
fixture/test that already carries it. `seed_provenance` distinguishes three
situations a historical repro can be in today: `"verified"` (the cited
locator/replay files are real and current), `"reconstructed"` (the original
repro has since expired, so the record binds to a permanent regression test
reproducing the same minimal shape instead), and `"not-replayed"` (no
committed artifact reproduces the original discovery method at all). A
record's own `mutation_class` is this module's small, closed taxonomy of
defect shapes (`boundary-condition` / `constant-substitution` /
`configuration-divergence`) — deliberately not gremlins' eleven mutator
operator IDs (`.gremlins.yaml`), since none of those arithmetic/conditional/
bitwise/loop-control operators can express a call-omission or two
independently-declared config values silently disagreeing, and two of the
three seed bugs' root causes sit in test-only code gremlins never mutates in
the first place.

`lib/semantic-counterexamples.mjs` is the Node-builtins-only loader and
validator — `loadCounterexamples()` reads every `*.json` file directly under
the counterexamples directory (default `test/semantic/counterexamples`,
overridable via `SEMANTIC_COUNTEREXAMPLES_DIR`) as one record each and
validates it against the already-validated model, reusing
`lib/semantic-model.mjs`'s own `SemanticModelError` and low-level field
validators rather than reimplementing them. `validateCounterexampleRecord()`
checks schema shape, that `id` matches `CTREX-<source_issue>`, that a
`source_issue_url`/`fix_pr_url` embedded number agrees with its sibling
integer field, that every `contracts[].contract_id` and
`related_bindings[]` entry resolves against the live model (and that a
related binding actually binds the entry's own contract), and that every
`locator_path`/`replay_test_path` resolves on disk today — a dangling path
is a validation failure, not a silently stale string. `renderCounterexamplesSummary()`
produces the one-line `GITHUB_STEP_SUMMARY` rollup by `seed_provenance`. A
counterexample record is explicitly **not** a seventh evidence class:
pointing a `related_bindings` entry at an existing active `BINDING-*` only
cites standing evidence that already counts toward `computeAssurance()`
elsewhere, and this module never touches that computation.

There is no separate CLI or `just` recipe for this module — its records are
validated as part of the SAME command that validates the six-file model:
`semantic-model.mjs`'s CLI (`just semantic-check`) loads and validates both
in one pass, so a developer never needs to know the counterexamples exist as
a distinct step. `semantic-counterexamples.test.mjs` (root, `node --test`)
pairs every acceptance criterion with a fixture and an end-to-end run
against the real committed `test/semantic/counterexamples/` directory and
the real CLI; it runs in `ci.yml` alongside `semantic-model.test.mjs` in the
same "Validate the semantic contract metadata model" step.

**Adding a fourth (or later) record.** A counterexample record only earns
its keep if its `contracts[].replay_*`/`locator_*` fields stay true to the
bug they claim to replay. Before adding a new `test/semantic/counterexamples/
issue-<N>.json`:

1. Pick and confirm the real fix commit and its regression test — read the
   fix PR's diff, not just its title, and confirm the test it added (or the
   fixture it touched) is the one that would have caught the original bug.
2. Verify the query/dataset the regression pins still matches the record's
   own `summary`/`discovery_narrative`: read the fixture's `seed:` section
   or the test's own seeded rows, and check they still exercise the
   described defect shape rather than something the code has since grown
   past.
3. Run `just semantic-replay-repin` so the new record's contract entries
   get a real, current region fingerprint in
   `test/semantic/replay-fingerprints.json` instead of shipping
   unfingerprinted — a missing fingerprint fails closed at replay time (see
   "Semantic replay" below), it does not silently pass.
4. Run `just semantic-replay CTREX-<N>` and confirm it actually resolves a
   mechanism for every contract entry and reports `PASS` (or, for a
   chdb/docker-dependent mechanism on a machine missing that substrate,
   `SUBSTRATE-UNAVAILABLE` — never `FAIL`/`ERROR`/`STALE`) before merging
   the record. A record whose replay mechanism cannot even be resolved is a
   record `just semantic-check`'s schema validation will not catch, because
   routing is structural over `locator_path`/`replay_test_path`, not a
   field the six-file model validates.

## Semantic replay

`.github/scripts/lib/semantic-replay.mjs` (issue #3446) routes a
counterexample record's contract entries to the real, already-existing
test/harness that replays the historical bug it joins to its fix, and runs
it. `semantic-counterexamples.mjs` (above) only proves a record's pointers
resolve to files that exist on disk; it never runs anything. This module is
the next step: given a record id, actually execute what its `locator_path`/
`replay_test_path` point at and report a real verdict.

**Routing is structural, not prose.** A contract entry's free-text
`replay_command` field is inconsistent prose across records — never parsed
as a source of truth. The real command is derived from the structured
fields plus the target file's own `//go:build` line (read, never guessed),
via three routing kinds:

- **go-test-direct** — `replay_test_path` is a `_test.go` file whose content
  is not a table-driven `spec.Walk`/`spec.WalkShard` corpus walk, and
  `replay_test_name` names a real `^Test[A-Za-z0-9_]+$` function the file
  defines. Runs `go test [-tags <read from file>] -count=1
  -run '^<Name>$' ./<dir>/...`.
- **go-test-fixture** — either `replay_test_path` is a table-driven
  `_test.go` file and `locator_path` is a sibling `.txtar` fixture, or
  `replay_test_path` IS the `.txtar` fixture itself, in which case the
  companion `*_test.go` in the same directory is located by convention
  (`roundtrip_chdb_test.go` if present, else the first sorted `*_test.go`
  that calls `spec.Walk`/`spec.WalkShard`). Either way the fixture's
  basename becomes the `-run` pattern's subtest segment:
  `go test [-tags ...] -count=1 -run '^<TestFunc>$/^<fixture>$' ./<dir>/...`,
  matching `test/spec.WalkShard`'s own subtest-naming convention
  (`Case.Name`, the fixture's basename without `.txtar`).
- **compat-corpus** — `locator_path` or `replay_test_path` names a file
  under `compatibility/<head>/`. Routes to `just compat-<ql>` (`loki` ->
  `compat-logql`, `prometheus` -> `compat-promql`, `tempo` ->
  `compat-traceql`). None of the three differential-harness drivers expose
  a per-case selector flag (confirmed by reading each driver's own
  `flag.StringVar`/`flag.BoolVar` declarations), so this is always a
  whole-lane run, and is labeled as such in the reported result.

A contract entry can resolve to more than one mechanism — CTREX-1741's
`LOGQL-LABEL-MATCHER-REGEX-ANCHORING` entry names both a spec fixture and a
compat corpus file for the same historical bug, and both are run and
reported distinctly.

**Region-fingerprint mechanism.** Before running any mechanism, the tool
recomputes a SHA-256 over the REGION each of the entry's resolved
mechanisms executes — a go-test-direct mechanism's test function (its
source from the `func Test...(` line to the next top-level declaration,
`goFuncRegion`), a go-test-fixture mechanism's fixture file, a
compat-corpus mechanism's corpus file — delimiter-joined in resolution
order (`lib/semantic-fingerprint.mjs`'s `regionFingerprint`, the same
scheme the mutant records pin their patch regions with, see "Semantic
mutation runner" below), and compares it against the value checked in at
`test/semantic/replay-fingerprints.json`, keyed by
`"<counterexample-id>#<contract-id>"`. An edit to a sibling test function
in the same file does not move the fingerprint. A missing or mismatched
fingerprint is reported as `STALE`, distinct from a real `FAIL`/`ERROR` — it
means the replay region changed since it was pinned, not that the replayed
test failed. The snapshot is a generated artefact (CLAUDE.md invariant 9);
regenerate it, never hand-edit it:

```sh
just semantic-replay-repin        # node .github/scripts/semantic-repin.mjs replay
```

**Independent-oracle-assertion boundary.** This tool's job ends at invoking
the real target and relaying ITS verdict — exit code + failure text —
verbatim. It never adds its own "does this output look correct" judgment on
top. A `PASS` means "the same recorded regression, with the same oracle
assertions the original fix's test already carries, still passes"; it is
never proof that some newly generated answer is independently correct.

**Substrate-unavailable vs. a real failure.** A chdb-tagged mechanism checks
`libchdb.so` is installed (`CHDB_INSTALL_PATH`, the same env var and default
`just/chdb.just` and `chdb-install.mjs` already use) before running `go
test`; a compat-corpus mechanism checks `docker info` succeeds before
attempting `just compat-<ql>`. Either check failing reports
`SUBSTRATE-UNAVAILABLE`, never folded into `FAIL`/`ERROR`.

**Fail-closed conditions**, each independently distinguishable via the
result's `status` + `reasonKind`: an unknown counterexample id (the CLI's
own `EXIT_CODES.UNKNOWN_ID`, before any entry is processed); a missing or
unresolvable selector (`ERROR` / `unresolved-selector`); zero selected tests
actually executing — a `-run` pattern that matched nothing (`ERROR` /
`zero-selected`); a region-fingerprint mismatch (`STALE`, see above).

Usage:

```sh
just semantic-replay CTREX-1741
node .github/scripts/semantic-replay.mjs CTREX-1741       # equivalent
just semantic-replay-repin                                # refresh the fingerprint snapshot
```

Exit codes: `0` every resolved mechanism passed; `1` at least one mechanism
`FAIL`ed, `ERROR`ed, or was `STALE`; `2` the counterexample id does not
resolve to a record; `3` nothing failed/errored/was stale, but at least one
mechanism was `SUBSTRATE-UNAVAILABLE` — inconclusive, never conflated with a
clean pass.

**Non-goals.** No new runtime test-assertion framework — this only shells
out to `go test` / `just <compat-recipe>` and relays what they report. No
automatic golden updates. This never becomes a required CI status check
replacing or duplicating the existing fixed lanes: it is a routing/
reporting layer run by hand, like `semantic-lane-policy-snapshot.mjs`, not a
merge gate. Only `semantic-replay.test.mjs`'s pure-routing unit tests are
wired into `ci.yml` (alongside `semantic-counterexamples.test.mjs`, in the
same "Validate the semantic contract metadata model" step) — that suite
never shells out to the compat-corpus mechanism's live Docker Compose stack,
since doing so from inside a fast metadata-validation step would turn it
into a multi-minute integration test; it verifies that mechanism routes
correctly and leaves running it to a developer's own
`just semantic-replay <id>`.

## Semantic mutation runner

`test/semantic/mutants/*.json` (issue #3448, unblocked by spike #3447) is a
mutant record: one hand-authored, contract-linked source transformation,
paired with the detector(s) that should catch it, the isolation it needs,
and — for a mutant the author has hand-reviewed and judged equivalent — an
audited review tied to the exact source it reviewed. Unlike the gremlins
lane's automatic operator sweep (`mutate` / `mutate-chdb`, `just/mutation.just`,
neither of which this module reads, writes, or otherwise touches), a mutant
record here names one specific, reviewable mutation as a unified diff — the
format #3447's spike settled on precisely because it is also what lets a
mutant be reviewed and versioned like a #3445 counterexample record — never a
bulk-generated AST edit. The committed corpus is two cohorts under one
directory: eight real (`synthetic: false`) domain mutations — two LogQL,
two PromQL and two TraceQL from issues #3449-#3451, one in the regex
literal-set rewrite every head's label matcher shares, and one in the
per-trace window of a TraceQL metrics statement — whose patches target
`internal/chplan/per_trace_window.go`, `internal/chsql/builder.go`,
`internal/chsql/range_window.go`, `internal/chsql/regex_literal_set.go`,
`internal/logql/lower.go` and `internal/traceql/lower.go` and whose
detectors are real spec fixtures,
property tests and chDB-executed Go tests; and seven synthetic
(`synthetic: true`) self-test records that exercise every one of the
runner's seven classification paths against the throwaway package under
`test/semantic/mutants/testdata/fixtures/`. That fixture package — never
imported by production code — sits under a `testdata/` path component
deliberately: Go's own
tooling ignores that component in every `...` wildcard (`go build ./...`,
`go vet ./...`, the coverage-floor ledger, `go list ./...`), so this
synthetic package never needs a `test/coverage-floor/` entry the way a real
package would, while `go test ./.../testdata/fixtures` — exactly how every
detector invokes it — still works fine given an explicit path. #3520/#3532
closed the gap that once existed here: `NON_SYNTHETIC_CLASSIFICATIONS`
restricts a non-synthetic record's `expected_detection` to `"killed"` or
`"equivalent-reviewed"` only — a bare `"survived"` on real evidence would be
an expected-failure/tolerance-list entry, forbidden outright by repo
invariant 7. Only the synthetic `MUTANT-SYNTH-SURVIVED-CAPACITY` record may
still declare it, since exercising that classification path is its own
entire purpose, not a claim about production code.

`lib/semantic-mutation.mjs` is the Node-builtins-only loader/validator
(`validateMutantRecord()` / `loadMutants()`, reusing `lib/semantic-model.mjs`'s
own schema primitives — including the shared `existingPathValue()` that
`lib/semantic-counterexamples.mjs` also imports from there now, rather than
each keeping its own copy) plus the execution engine implementing the
protocol #3447's spike approved: apply the mutant's patch to a scratch copy
of its target file and point `go test -overlay` at the swap — never a
disposable worktree, never a write to this checkout.

**Patch-region fingerprints.** A record pins its patch with two SHA-256
values computed by `lib/semantic-fingerprint.mjs` from the patch file
alone: `transformation.pre_image_fingerprint` over every hunk's context +
removed lines (the exact text the target must contain for the hunk to
apply) and `transformation.post_image_fingerprint` over every hunk's
context + added lines (what the target contains at that place afterwards).
Neither covers the target file as a whole: an edit anywhere else in
`internal/chsql/range_window.go` or a lowerer leaves every hunk's pre-image
intact, `git apply` locates the hunk at its new offset, and the record is
still valid — only an edit INSIDE the mutated region is drift. Both values
are generated artefacts (CLAUDE.md invariant 9) and change only through

```sh
just semantic-mutant-repin MUTANT-PROMQL-RANGE-WINDOW-BOUNDARY-CLOSED-LEFT
```

(`semantic-repin.mjs mutant <id>`, which rewrites exactly the two values in
place and leaves the record's formatting untouched, followed by
`just semantic-mutate <id>` so the re-pinned record is verified against its
declared `expected_detection` in the same step). A patch whose pre-image no
longer occurs in the target must be re-authored against the current source
first — re-pinning cannot repair a hunk that no longer applies.
`MUTANT-SYNTH-INVALID-FINGERPRINT` is deliberately mis-pinned and must never
be re-pinned; its own `notes` say why.

`applyTransformation()` fails closed in four independent ways, checked in
order, the first two BEFORE `git apply` ever runs and every one naming the
repin recipe in its `detail`: `pinned-fingerprint-mismatch` (the record's
two pins disagree with what its patch file hashes to — the patch changed
since it was pinned); `pre-image-not-in-target` (some hunk's context +
removed lines no longer occur in the live target — the mutated region
changed); `patch-check-failed` / `patch-apply-failed` (`git apply --check`,
then `git apply`, rejected the patch); `post-image-not-applied` (a hunk's
context + added lines are not present in the mutated copy after applying).
`classifyGoTestOutput()` is the pure verdict reader: a per-test
`--- FAIL: TestName` line is `killed` (a panic testing's OWN harness caught
and reported this way counts too, per the spike's own finding), a bare
`PASS` is `survived`, a `[build failed]` trailer (stdout only — Go's compiler
diagnostics themselves land on stderr, which this check deliberately never
heuristically pattern-matches, to avoid false-positiving on a passing
detector's own printed output) is `build-failed`, Go's own
`panic: test timed out after ...` watchdog signature or this runner's own
wall-clock SIGKILL is `timeout`, and anything else that leaves no
interpretable PASS/FAIL — an external signal, or an exit with neither a
`PASS` nor a `--- FAIL:` line (a direct `os.Exit()` bypassing testing's own
reporting; a panic on a goroutine testing is not supervising, which tears
the whole process down without a `--- FAIL:` line either) — is
`infrastructure-error`. Only an outcome the detector's OWN harness
adjudicated is ever `killed`; an unadjudicated process death never is.
`runMutant()` orchestrates all seven as one closed, never-collapsed
vocabulary: it runs each selected detector's clean control FIRST and aborts
the whole measurement as `infrastructure-error` on any failure (a broken
baseline is never silently skipped), then verifies the transformation, then
runs the mutant, then — only for a bare `survived` — reclassifies to
`equivalent-reviewed` when the record carries a non-null
`equivalence_review`. The review is consulted only after
`applyTransformation()` verified the patch is byte-for-byte the one the
record pins, so it can only ever be applied to the exact mutation it was
written about — a review of a since-changed region is unreachable, because
that record is `invalid-transform` first. This is never an automatic
exemption list (repo invariant 7): the review is prose a human wrote about
one pinned patch, not a name on a list.

`runGoTest()` passes Go's own `-timeout=<timeout_seconds>s` on every
invocation — this repo's own documented timeout doctrine
(`just/test.just`, `test/regression/go_test_timeout_budget_test.go`): Go's
watchdog dumps every goroutine's stack before the process exits on its own,
which a runner-level SIGKILL alone cannot produce. This runner's own
wall-clock kill still exists, a few seconds later, purely as a backstop for
the case where Go's watchdog itself somehow does not fire, and — since `go
test`'s `-exec` wrapper spawns the test binary as a descendant — it kills
the whole detached process GROUP, not just the top-level `go` PID, so a
mutant that trips `mutant-memory-guard.mjs`'s own breach handling can never
be left running orphaned past this runner's own deadline. Isolation reuses
`mutant-memory-guard.mjs` entirely unchanged, via `go test -exec` (its value
double-quoted, since `-exec` is whitespace-split with no shell involved and
an unquoted path containing a space would silently truncate), exactly as
that script's own header documents — this module imports its
`byteSize()`/`goDurationSeconds()` parsers to validate a record's
`isolation.memory_max`/`memory_hold` rather than duplicating that grammar,
and every record sets `memory_hold` comfortably below its own
`timeout_seconds` so a real breach's ledger evidence has time to be written
before this runner's own deadline reaps the tree. `readMemoryBreaches()`
reads that ledger — before the scratch directory is ever removed — and folds
any breach record into the corresponding detector's own result under
`memory_breaches`, so a real breach is never silently collapsed into a bare
`timeout` with no trace of why the detector actually hung.

Every write lands under one `mkdtempSync()` scratch directory per invocation
(`RUNNER_TEMP` when set, the OS temp dir otherwise — `scratchRootFor()`),
unique by construction, so concurrent runs never collide and nothing is ever
written into a real target file; `createScratchDir()` is called by the CLI
BEFORE any async work starts specifically so a `SIGINT`/`SIGTERM` handler
registered immediately after can still clean up the exact path, and cleanup
runs on every exit path — normal completion, a thrown error, or a signal —
via one idempotent function, only AFTER the result (scratch-relative paths,
folded-in memory-ledger evidence and all) has already been printed.

`semantic-mutation.mjs` is the thin CLI `just semantic-mutate <mutant-id>`
runs: loads the record, runs it, prints the full result (every mutant/source/
detector/artifact identity field, on every outcome) as JSON, appends a
`renderMutantsSummary()` overview plus a one-line per-record row to
`GITHUB_STEP_SUMMARY`, and exits `0` only when the observed classification
matches the record's own declared `expected_detection` — the same "did this
regress" posture `gremlins-threshold.mjs` and `forbid-contradicted-mutants.mjs`
already apply to the unrelated gremlins lane, which this module never
modifies. `semantic-mutation.test.mjs` (root, `node --test`) pairs every
acceptance criterion with a fixture — including the three pure negative
cases the issue calls out by name (a failing clean control aborts before the
mutant is ever attempted, zero selected detectors is a hard usage error
raised before any run, and a pinned-fingerprint mismatch never invokes
`git` at all) — plus real `git apply`/filesystem integration tests, an
argv-assertion test pinning `runGoTest()`'s exact `go test` invocation
against an injected `spawnFn`, the region scheme's own class tests (an edit
outside the patch region keeps the record valid, an edit inside it is
`invalid-transform` before git runs, and `repinMutantRecord()` round-trips
a mis-pinned record back to `killed` touching nothing but the two values),
and an end-to-end load of the real committed `test/semantic/mutants/`
corpus. `semantic-fingerprint.test.mjs` pins the hunk parser and region
helpers themselves. None of that needs a Go toolchain (confirmed by running
the suite with `go` removed from `PATH`) — `.github/scripts/
semantic-mutation-corpus.mjs` is the one place a real `go test -overlay`
actually runs, against every real committed record, in a Go-equipped CI job
(`check-build` in `ci.yml`); its own header explains why the split is
load-bearing rather than redundant.

## Semantic lane adapter

`lib/semantic-lane-adapter.mjs` binds the semantic contract model above to
the EXISTING CI lane registry (`ci-lanes.json`, `ci-lane-contract.mjs`)
instead of duplicating execution policy in the semantic layer (issue #3427).
It keeps three concerns separate rather than merging them:

- **Execution vs status.** A lane can run without being a required status
  check (an ordinary PR short-circuits `compose-smoke`/`dashboard`/`profile`
  to a no-op), and a no-op, missing or cancelled run must never count as
  observed evidence — `classifyObservedEvidence()` enforces that regardless
  of what conclusion the wrapping check-run itself reports.
- **Three policy authorities, recorded separately.** `main_ruleset` (a
  pull_request/merge_group entry to `main`), `maintenance_ruleset` (a
  pull_request into a `release/*.x` line), and `release_required_checks`
  (release.yml's own EXPECTED set, checked on a publishing push to `main`)
  are three genuinely different sources of truth — `mutation` is the
  running example: `merge_posture: impact` (diff-scoped, not required) on
  an ordinary PR, `release_posture: advisory` (not required) on the publish
  path, and required only on a maintenance-line PR, a fact
  `classifyLaneRequiredness()` derives from the maintenance ruleset rather
  than a hand-maintained note.
- **Drift diagnostics.** `diagnoseRegistryDrift()` cross-checks every
  lane's self-declared `context.protected` / `release_posture === required`
  against a captured, offline-readable snapshot of live policy
  (`test/semantic/policy-snapshot.json`), one check per distinct context
  name (not per lane — several lanes can legitimately share a required
  context name, and only one needs to claim it). This is exactly how the
  issue's own worked example was found: `governance.update-golden-guard`
  still declared `context.protected: true` after the live check was removed
  from the ruleset and its workflow disabled.

`semantic-lane-policy-snapshot.mjs` captures that snapshot, reusing
`release-gate-drift.mjs`'s own `readRequiredContexts` (the live
`main`-ruleset read) and `parseCheckLists` (the `RELEASE_REQUIRED_CHECKS`
parser) rather than re-implementing either, plus one new live read for the
maintenance-lines ruleset (`GET /repos/{o}/{r}/rulesets` +
`/rulesets/{id}`, resolved by ruleset name so an ID rotation doesn't go
unnoticed). It is **run by hand, not scheduled**: that endpoint has no
corresponding Actions `permissions:` scope at all (`administration` is not
a valid workflow permission), so `github.token` can never read it — see
the script's own header for why provisioning a secret for this would
repeat the exact silent-no-op failure mode `release-gate-drift.yml`'s own
history comment already warns against. Refresh with `node
.github/scripts/semantic-lane-policy-snapshot.mjs --write` (needs a
credential with repo admin read, e.g. a maintainer's own `gh auth token`)
whenever `main`'s ruleset, the maintenance-lines ruleset, or
`RELEASE_REQUIRED_CHECKS` changes, and commit the refreshed snapshot
alongside that change.

`semantic-lane-adapter.mjs` is the thin CLI `just semantic-lane-check`
runs — fully offline, validating `ci-lanes.json` against the checked-in
snapshot only, never a live network call (same reasoning as invariant 5:
no live check on every PR). `semantic-lane-adapter.test.mjs` pairs each
acceptance criterion with a fixture, including a regression pin over the
real registry and the real snapshot together.

## Semantic report

`lib/semantic-report.mjs` (issue #3435) builds
`docs/semantic-conformance.{md,json}` — the deterministic report joining the
validated semantic contract model above, the CI lane registry
(`ci-lane-contract.mjs`), and its captured policy snapshot
(`lib/semantic-lane-adapter.mjs`). It answers three questions a raw test
count cannot, each pulling from a different existing seam rather than
re-deriving or hand-copying its answer:

- **Bound vs observed.** "Bound executable evidence" is a structural fact
  from the model alone (reused from `model.assurance.perContract`, never
  re-walked); "observed passing on revision X" is a separate fact read from
  `executions.json` — a binding with bound evidence but zero recorded
  executions reports observed status `"unknown"`, never an assumed `"pass"`.
- **Correlation-safe rollup.** `rollupObserved()` collapses multiple
  executions of one binding, or multiple bindings sharing one independence
  group, to ONE pass/fail/unknown verdict per required evidence class and
  independence group — a boolean OR over the set, so N correlated passes
  report exactly the same as one. `contractObservedRollup()` then combines
  those per-requirement verdicts conjunctively into the contract's overall
  status: any `"fail"` or `"unknown"` anywhere holds the whole contract back.
- **Contract-to-lane.** `resolveBindingObligations()` calls
  `resolveBindingLanes()`/`classifyLaneRequiredness()` (both
  `lib/semantic-lane-adapter.mjs`) rather than re-declaring which lane owns
  which binding or which check is required.

`validateExecutions()` (`lib/semantic-model.mjs`) rejects any execution
record whose `run_ref` ends in an all-zero placeholder run number, so every
observation on a model that loads points at a run somebody can open.
`verifierComplementGaps()` flags, informationally
only, when an active binding's verifier names a documented complement
(`complemented_by`) that no active binding on the same contract actually
supplies. `buildReport()` assembles all of the above into one plain object —
the single source `renderMarkdown()` and `renderJSON()` both draw from, so
the two output formats can never disagree with each other. Both render
functions are pure: no `Date.now()`, no unsorted iteration, no environment
read, so two regenerations from the same source `test/semantic/*.json` +
`ci-lanes.json` + `policy-snapshot.json` are byte-identical. The report
deliberately never computes a global correctness percentage or score, never
claims a declared test "ran" beyond a real recorded pass/fail, and never
selects or recommends a CI workflow — it reports facts already true of the
model, it does not grade them into one number.

`semantic-report.mjs` is the CLI: `node .github/scripts/semantic-report.mjs`
writes `docs/semantic-conformance.md` and `.json` (default), and `--check`
re-renders in memory and fails on drift without touching the working tree,
safe inside a read-only CI job — the same "regenerate, then diff" shape
`config-docs.yml` uses for `docs/configuration.md`. Since `renderMarkdown()`
emits plain, unformatted Markdown, the CLI runs the same two fixers
lefthook's pre-commit hooks run on staged Markdown, in the same order
(`.github/scripts/align-md-tables.mjs`, then `markdownlint-run.mjs --staged`), against
a throwaway temp copy so `--check` stays read-only. `just semantic-report`
runs the CLI and prints a `regen-diff.mjs` summary of what changed; `just
semantic-report-check` runs `--check` as the CI gate. Both generated files
carry a `DO NOT EDIT` header and need no `-merge` `.gitattributes` entry,
since CI gates drift directly rather than relying on a merge driver.
Env: `SEMANTIC_MODEL_DIR`, `SEMANTIC_LANE_REGISTRY_PATH`,
`SEMANTIC_LANE_POLICY_SNAPSHOT`, `GITHUB_STEP_SUMMARY` (all optional, same
defaults as the modules above). This CLI **is** wired into `ci.yml` as a
standing gate ("Validate the generated semantic conformance report is
fresh": `semantic-report.test.mjs`'s `node --test` suite, then `just
semantic-report-check`) — a stale generated doc is a plain diff CI can catch
on every PR.

## Semantic mutation cohort report

`lib/semantic-mutation-report.mjs` (issue #3452) extends the semantic report
above with a bounded, versioned cohort report over `test/semantic/mutants/`
— embedded as `docs/semantic-conformance.{md,json}`'s own `.mutation_cohort`
key, never a separate generated pair. It never computes a universal kill
percentage: the seven synthetic harness self-test records (`synthetic_cohort`
— one is DESIGNED to survive, one to time out, exercising every one of
`lib/semantic-mutation.mjs`'s own seven classification paths) and the six
real, per-head domain mutations (`semantic_cohort`) stay permanently
separate, and `escape_rate`/`kill_rate` are computed ONLY over the latter.

`dispositionBucket()` is the one function every rate calls to draw the
denominator line: `"killed"`/`"survived"` are `denominator` (a real detector
ran, against a validly-applied, non-equivalent mutation, with a passing
clean control — `runMutant()`'s own contract already guarantees the control
passed for either of these two outcomes), `"equivalent-reviewed"` is its own
`equivalent` bucket, `"invalid-transform"` is `invalid`, and
`"build-failed"`/`"timeout"`/`"infrastructure-error"` are `incomplete` — the
measurement itself never finished, so none of the three ever counts as
either a kill or a clean escape. `dispositionRates()` reports every
`CLASSIFICATIONS` value explicitly (even at zero) alongside the denominator-
scoped rate, `null` (never `0`) when the denominator is zero, and a
`small_sample` flag below `SMALL_COHORT_DENOMINATOR_FLOOR` (10) — today's
real six-record denominator is flagged.

**Every disposition is the declared `expected_detection`, re-verified on
every PR.** A mutant record's own `expected_detection` is a declaration —
but not an unverified one: the required `ci.check` corpus step
(`semantic-mutation-corpus.mjs`) runs every committed record for real on
every PR and fails the build on any record whose observed classification
differs from its declaration, so a record on `main` always classifies as it
declares, and this report reads the declaration as the verified disposition
it is. There is no separate observation ledger for the cohort: a
classification `main` cannot be in has nothing to report. `cohortFingerprint()`
(published as `cohort_revision`) hashes every record's id, synthetic flag,
disposition and violated contracts, so a classification change moves the
published revision even when a rate's own digits do not.

## Semantic impact

`lib/semantic-impact.mjs` (issue #3460) is `just semantic-impact <base>
<head>`'s derivation: which semantic contracts a git range affects, why,
what evidence they require, the exact existing verifier recipe to run per
binding, and the current merge/release obligations — assembled entirely from
machinery that already exists rather than a second, hand-maintained
dependency graph. It reuses the validated contract model,
`lib/lane-closure.mjs`'s dependency-closure derivation of what a lane's
declared globs actually reach (the same one `merge-risk.mjs` consumes), the binding-to-lane
join and requiredness classification from `lib/semantic-lane-adapter.mjs`,
and `classifyBindingEvidenceSystem()`/`resolveBindingObligations()`
re-imported directly from `lib/semantic-report.mjs` above. The one join this
module adds on top of those: which of a diff's changed files fall inside the
derived affected-path set of a lane that owns at least one active semantic
binding (`touchedLanes()`, `impactedContracts()`).

The module is deliberately conservative on unknown input: a base/head ref
the checkout cannot resolve, or an import graph `go list` cannot load, never
collapses to "nothing affected" (indistinguishable from a genuinely clean
diff) — both failure modes instead widen to every lane the model has active
evidence on, with the reason naming exactly what could not be computed
(`resolveLaneClosures()`, `buildImpactReport()`). Every impacted contract
reports an `adversarial_mutants` list — the real (non-synthetic) records of
the semantic mutation pilot (`test/semantic/mutants/`, loaded through
`lib/semantic-mutation.mjs`'s `loadMutants()`) whose `violated_contracts`
name it, each with its declared `expected_detection` — so "no committed
mutant targets this contract" is a derived fact, never a hand-written
sentence. The module is
advisory only: it never selects, skips, or approves a CI workflow, and a
targeted local green from a recipe it prints is never, by itself, a claim
that the owning lane's merge or release obligation is satisfied (the
`MERGE_RELEASE_CAVEAT` constant, printed with every report, says so
explicitly). `renderText()`/`renderJSON()` render the same `buildImpactReport()`
result the CLI's `--json` flag switches between.

`semantic-impact.mjs` is the CLI (`node .github/scripts/semantic-impact.mjs
<base> <head> [--json]`, `just semantic-impact base head`), built on
`lib/gh.mjs`'s `assertSafeArg()` and `merge-risk.mjs`'s own
`changedFiles()`/`revExists()` rather than reimplementing either. Env:
`SEMANTIC_MODEL_DIR`, `SEMANTIC_LANE_REGISTRY_PATH`,
`SEMANTIC_LANE_POLICY_SNAPSHOT` (same defaults as `semantic-report.mjs`
above). Unlike that module, this CLI is not itself CI-gated — being
advisory-only, there is nothing for a gate to enforce — but
`lib/semantic-impact.test.mjs`'s self-test still runs directly via `node
--test` in `forbid-deferral.yml` (no `just` recipe wraps it) to assert the
derivation agrees with `lane-closure.mjs`'s own logic and never over-matches.

## Modules

- **`align-md-tables.mjs`** — the lefthook `pre-commit` `md-table-align`
  hook, and `lib/markdown-lintfix.mjs` (through its exported
  `alignMarkdown()`). Pads every Markdown table in the named `.md` files so
  markdownlint's MD060 `aligned` style passes: each cell is padded to its
  column's widest cell (measured in code points), the separator row becomes
  dashes of the column width, a run of rows that disagree on the column count
  is left alone, and line endings are normalised to `\n`. A file is rewritten
  only when its content changes. `align-md-tables.test.mjs` is the
  `node --test` guard (`lint` job).
  - Args: the files to align; arguments not ending in `.md` are ignored.
  - Exit: `0` once every file is aligned; `1` with an `::error::` when a file
    cannot be read or written.
- **`compose-project-suffix.mjs`** — the Justfile's `COMPOSE_PROJECT_SUFFIX`
  export, `.envrc`, `bench/histogram/run.sh`, and
  `lib/compat-compose-lifecycle.mjs` (through its exported `deriveSuffix()`).
  Prints the suffix every compose project name and locally built image tag
  carries: empty in a primary checkout (every CI checkout) and outside git,
  `-` plus the first eight hex characters of `git hash-object` over the
  worktree root in a linked worktree. The checkout described is the one
  holding the script, whatever the caller's working directory.
  `test/regression/compose_project_isolation_test.go` pins the derivation and
  its wiring.
  - Env: `COMPOSE_PROJECT_SUFFIX` (optional; an already-set value is printed
    back unchanged).
  - Output: the suffix on stdout, no trailing newline. Exit: `0`; `1` with an
    `::error::` on stderr when a git call fails inside a linked worktree.
- **`gen-coverage.mjs`** — renders the `coverage-glance` and
  `coverage-tables` AUTOGEN blocks of `docs/coverage.md` from
  `test/surface-parity/inventory/`: the per-head summary counts (tallied by
  `lib/surface-coverage.mjs`, the module `doc-counts.mjs` re-derives the same
  cells with) and one table per head and symbol kind with the probe query and
  the user-facing support state. Backslash escapes in a rendered block are
  resolved as a regular-expression replacement template resolves them (`\\`
  -> `\`; #3695). `gen-coverage.test.mjs` is the `node --test` guard (`lint`
  job).
  - Args: `--check` compares instead of writing.
  - Exit: `0` written / fresh; `1` stale under `--check`, or a ledger head or
    class the glance table has no column for.

- **`verify-just-invocations.mjs`** — the CI-safety gate for the Justfile
  modularization epic (#3091, #3093). Scans every `.github/workflows/*.yml`
  file, extracts ONLY the literal shell text of each step's `run:` value
  (never a YAML comment or an echoed prose string), finds every `just
  <recipe> [args...]` invocation inside it, and validates each with `just
  --dry-run <exact invocation>` — catching both a missing recipe and an
  arity mismatch (a plain `just --show` existence check is blind to the
  latter) with zero side effects, since `--dry-run` never executes a recipe
  body. Every quoted shell argument and `${{ … }}` expression is neutralized
  to one opaque token first, so a real invocation's argument count survives
  intact while prose that merely contains the word "just" inside a quoted
  string can never be mistaken for one. This is the pre-merge check each
  phase of the Justfile split runs against its own branch before proposing
  that phase's PR — not a standing gate on every unrelated PR, which is why
  only its own self-test is wired into `ci.yml`.
  - Env: `REPO_ROOT` (optional; default `process.cwd()`), `JUST_BIN`
    (optional; default `just`).
  - Exit: `0` when every extracted invocation dry-runs clean; `1` naming
    every broken one, with its originating file:line(s).
- **`ch-server-safety-shards.mjs`** — `strict-scan.yml`'s
  `ch-server-safety-setup`, `ch-server-safety-shard` and `ch-server-safety`
  jobs, and `just/test.just`'s `ch-server-safety-pull SHARD` and
  `ch-server-safety-integration SHARD` recipes.
  `plan` emits one shard per build of test/chserver's `cancellationBuilds`
  table, then packs every other top-level test into the fewest `tests-<n>`
  shards that each plan at most `SHARD_SECONDS` (a test plans the seconds
  `RECORDED_SECONDS` gives it, or `DEFAULT_SECONDS`), and `dump` prints the same
  rows for the workflow meta-tests' check-name index; `images` prints the images
  a shard boots, those named by the declarations its tests reach (every pinned
  image for `all`); `go test ...` runs the recipe's go test command with the
  selection of the shard named by `CH_SERVER_SAFETY_SHARD` (`-json` / `-run` /
  `-skip`) appended and fails when any test the shard owns did not pass, so an
  empty selection cannot pass, or took more than `MAX_OVERRUN` times its planned
  seconds; `aggregate` is the `ch-server-safety` verdict, green without work on
  a docs-only change. `tests-1` is the complement of the other shards (`-skip`),
  so a test or build the planner does not see runs there. A shard's log ends
  with each test's seconds beside its planned ones: when a test overran, make it
  faster or record its seconds in `RECORDED_SECONDS`.
  `ch-server-safety-shards.test.mjs` is the `node --test` guard, run first in
  `ch-server-safety-setup`.
  - Env: `CH_SERVER_SAFETY_SHARD` (`go test`); `CHANGES_RESULT`, `DOCS_ONLY`,
    `SETUP_RESULT`, `SHARDS_RESULT` (`aggregate`).
  - Exit: `0` on success, `1` otherwise.
- **`strict-scan-aggregate.mjs`** — `strict-scan.yml`, the `strict-scan` job.
  Rolls the `strict-scan-shard` matrix up into the one `strict-scan` status
  context: fails unless `changes` succeeded and, outside a docs-only change
  (whose shards skip by design), every shard succeeded, so a failed, cancelled
  or skipped shard fails it. `strict-scan-aggregate.test.mjs` is the
  `node --test` guard, run first in the same job. Which step runs on which
  shard is pinned by `test/regression/strict_scan_shards_test.go`.
  - Env: `CHANGES_RESULT`, `DOCS_ONLY`, `SHARDS_RESULT`.
  - Exit: `0` on success, `1` otherwise.
- **`lib/needs-verdict.mjs`** — the verdict rule `strict-scan-aggregate.mjs`
  and `ch-server-safety-shards.mjs aggregate` share: every aggregated job's
  `needs` result must be `success`, except on a docs-only change reported by
  a `changes` job that succeeded. `lib/needs-verdict.test.mjs` is its
  `node --test` guard, run in `strict-scan.yml`'s `strict-scan` job.
- **`chdb-install.mjs`** — `just/chdb.just`'s `chdb-install` recipe (issue
  #3094, epic #3091). Owns the platform-detection, chdb-core release URL
  construction, `curl`/`tar`/`sudo install` sequence, and idempotency
  short-circuit that recipe body used to encode inline as `case "$os"` /
  `case "$arch"` bash. Deliberately self-contained (no `lib/gh.mjs` import,
  no `::error::`/`::notice::` annotations) per the issue's own scope: its
  two callers — a contributor's bare shell and the identical recipe running
  inside CI — both want the exact plain stdout narration the replaced bash
  printed, and adding workflow-command annotations here would be a behavior
  change the issue's "identical to current behavior" acceptance criterion
  doesn't ask for.
  - Env: `CHDB_VERSION` / `CHDB_INSTALL_PATH` (both required, always passed
    by `just/chdb.just`); `CHDB_PLATFORM` / `CHDB_ARCH` (optional test-only
    overrides for `process.platform` / `process.arch`).
  - Exit: `0` on a fresh install or the idempotent short-circuit; `1` on an
    unsupported platform or any `curl`/`tar`/`sudo install` failure.
- **`main-coalescing.mjs`** — `ci.yml` plus the enrolled deep-test workflows.
  Models the only replaceable event/ref pairs (main push and main schedule),
  binds their exact workflow-level concurrency expressions to the lane
  registry, and requires every other pair to use a unique run-id group. The
  exhaustive E2E and published quickstart workflows are explicit negative
  controls; quickstart additionally requires unique non-PR groups so every main
  push completes. Nested job groups must be run-bound and non-cancelling.
  `QUEUE_COALESCED_WORKFLOWS` is a narrower tier inside the enrollment
  (tsouza/cerberus#2991): a member keeps the canonical GROUP — a burst of
  pushes still collapses to one PENDING run, which costs nothing because a
  pending run holds no runner — but carries a literal `cancel-in-progress:
  false`, because killing a run already in progress only pays when the run is
  short enough for the killed work to be worthless. `coverage.yml` runs ~52
  minutes against a median 38-minute push cadence on main, and cancellation
  left 71 of its last 120 push runs killed a median 27 minutes in, against 6
  successes; that is not coalescing, it is starvation. Opting out is a
  declared enrollment here, never something a workflow can do to itself by
  editing one line. `CANCEL_COALESCED_WORKFLOWS` is its reasoned complement
  (tsouza/cerberus#2994) — the enrolled workflows for which mid-flight
  cancellation is still correct, each carrying the measurement behind that
  answer. A lane is queue-coalesced when the trunk would permanently lose a
  record the successor will not restore AND the measured loss is material;
  determinism alone does not excuse a kill, since a deterministic verdict still
  posts a per-commit check-run. The two tiers must partition the enrollment exactly, so a newly
  enrolled workflow cannot inherit cancellation as an unexamined default, and
  the pin is two-sided: a member of either tier that carries the other tier's
  `cancel-in-progress` value fails the audit.
  - Env: `CI_LANE_REGISTRY` (optional; default `.github/ci-lanes.json`).
  - Exit: `0` only when enrollment, registry posture, exclusions, and workflow
    expressions agree; `1` on any drift. `main-coalescing.test.mjs` carries the
    event/ref decision table and structural negative controls.
- **`agpl-clean.mjs`** — `ci.yml`, the `agpl-clean` job. The provably-clean-build
  licence gate: runs `go list -deps` over `./cmd/cerberus` and every package a
  tracked Dockerfile builds, once per build configuration — each GOOS/GOARCH
  pair of `.goreleaser.yml`'s cerberus build crossed with each build-tag set the
  tree builds those binaries with (untagged, a Dockerfile's literal `-tags`, and
  a `-tags "${ARG}"` variable's default plus every value a just recipe's
  `--build-arg` passes it, resolved through `env_var_or_default` to the values
  workflows and recipes assign the env var) — and fails when any module of
  those graphs is licensed AGPLv3, has no licence file, or a Dockerfile runs a
  bare `go mod download`. A Go command argument or tag source of a shape the
  scan cannot classify (a package that is not a `./` path, an unknown flag) is a
  failure, not a skip. `agpl-clean.test.mjs` pins the parsers and runs the gate
  over a fixture module whose AGPL imports sit behind `darwin` and
  `chaos_sleep` build constraints.
  - Env: `AGPL_CLEAN_PACKAGE` (optional; scans that one package instead of the
    Dockerfile-built set).
  - Exit: `0` clean; `1` on a violation. ENFORCING (a violation fails CI) and a
    required status check on `main`.
- **`go-fix-check.mjs`** — `ci.yml`, the `lint` job step "go fix fixed-point
  check", plus the `just lint` and `just go-fix` recipes. Runs `go fix -diff`
  in every tracked Go module (the root one and each nested `go.mod`) over the
  two build configurations golangci-lint analyses (the `run.build-tags` union
  read from `.golangci.yml`, then untagged) and fails when any pass would
  rewrite a file, annotating each one. `go fix -diff` exits 1 for a pending
  rewrite as well as for a load failure; the script tells them apart by the
  diff on stdout and an empty stderr. Holds the tree at the pinned toolchain's
  modernizer fixed point, so a change cannot quietly reintroduce an idiom
  `go fix` removed. The companion `go-fix-check.test.mjs` pins the tag reader,
  the diff parser, the module discovery, the exit classification and both
  modes.
  - Env: `GO_FIX_MODE` (`check` default, `apply` rewrites in place — the
    `just go-fix` recipe); `GOLANGCI_FILE` (default `.golangci.yml`).
  - Exit: `0` clean, `1` on a pending rewrite or a `go fix` failure, `2` on a
    bad `GO_FIX_MODE`.
- **`forbid-sql-raw.mjs`** — `ci.yml`, the `forbid-skip` job step "Reject raw
  SQL writes outside the chsql Frag layer". Scans `internal/chsql/**/*.go`
  (excluding `builder.go` and test files) for `strings.Builder`, `sb.Write*`,
  and `writeSQL(` usage. Fails on any match outside the two known-good emitter
  files (`emit_node.go`, `emit.go`). A chsql-scoped SUBSET of CLAUDE.md
  invariant 10 (§ "No raw SQL strings"): format-string SQL construction
  (`fmt.Sprintf`) and `verbatim()` shape-building are reviewer-caught, not
  gate-caught — the same formatting primitives legitimately build non-SQL
  strings everywhere else, so neither the pathspec nor the pattern is wider.
  See #1441. No env inputs; always runs the full scan. The companion
  `forbid-sql-raw.test.mjs` pins the pattern, the inventory and a real
  `git ls-files` run over a flat `internal/chsql/` (#2321).
  - Exit: `0` clean, `1` on any raw-write violation.
- **`forbid-verbatim-concat.mjs`** — `ci.yml`, the `forbid-skip` job step
  "Reject verbatim() calls built via string concatenation". Scans
  `internal/chsql/**/*.go` (non-test, excluding `builder.go`) for a
  `verbatim(...)` call whose argument has a top-level `+` outside a string
  literal. `KNOWN_GOOD` lists the approved synthetic-token concatenations,
  keyed by file and argument text.
  - Exit: `0` clean, `1` on a violation.
  - Tests: `forbid-verbatim-concat.test.mjs` (run in `ci.yml`).
- **`forbid-chplan-fn-literal.mjs`** — `ci.yml`, the `forbid-skip` job step
  "Reject raw chplan Fn literal construction", and the matching pre-push
  lefthook. Scans tracked and untracked Go sources and rejects direct
  `chplan.Fn("raw-spelling")` / `Fn("raw-spelling")` conversions outside the
  `fnresolution` boundary. Call sites must use a named constant declared in
  `internal/chplan/fn.go`, whose ClickHouse spelling is resolved centrally in
  `internal/chsql/fnresolution.go`. The companion Node test pins tracked,
  untracked, dynamic-conversion, and boundary behavior.
  - Exit: `0` clean, `1` on any raw literal construction.
- **`forbid-parity-duplicate-samples.mjs`** — `ci.yml`, the `forbid-skip` job
  step "Reject parity-enrolled fixtures seeding differing-value duplicate
  timestamps", and the matching pre-push lefthook. Walks `test/spec/promql`,
  `test/spec/logql` and `test/spec/traceql`, and fails when a fixture carrying
  `-- parity --` also seeds two metric samples at one `(MetricName, labels,
  TimeUnix)` carrying different payloads. Which of two samples at a timestamp
  survives is implementation-defined on both sides — Prometheus's TSDB appender
  keeps the first ingested, ClickHouse keeps both — so such a fixture asserts
  what neither engine promises (#2905). Identical-value duplicates are allowed:
  they have a right answer to converge on, and
  `increase_duplicate_timestamp_dedup.txtar` deliberately seeds one to pin the
  rate family's dedup contract against the reference. Metric tables are
  recognised structurally (a DDL declaring both `MetricName` and `TimeUnix`),
  and a classic-histogram table is grouped apart because its rows reach the
  reference as `_bucket`/`_count`/`_sum` series. A scan that finds no
  metric-shaped seed at all fails as a broken scan.
  - Env: `REPO_ROOT` (default `process.cwd()`), `SPEC_DIRS` (default
    `test/spec/promql,test/spec/logql,test/spec/traceql`).
  - Exit: `0` clean, `1` on any violation or a vacuous scan.
- **`crawl-surface-inventory-guard.mjs`** — `ci.yml`, the `forbid-skip` job
  step "Crawl surface inventory canonical-form ratchet (#1674)". The PR-time
  content ratchet over
  `test/e2e/playwright/crawl/grafana-surface-inventory.<stack>.json`, the one
  `-merge` family that had none: live content is exercised by the release-gated
  `dashboard` and `compose-smoke` lanes, not by ordinary pull requests. Their
  committed FORM is a pure function of their content (`marshalInventory` in
  `crawl/lib.ts`), so the canonical bytes
  are rebuilt offline and compared exactly — no stack, no browser. Stacks are
  discovered by filename pattern, so a third one is covered the day it
  registers, and discovering none is itself a failure. It cannot see a `lean`
  bit paired with the wrong `url`; that residue is on-stack `diffInventory`
  work and the script's header says so.
  - Env: `CRAWL_DIR` (default `test/e2e/playwright/crawl`).
  - Exit: `0` every discovered inventory is canonical, `1` on a violation, an
    unreadable/unparseable file, or an empty discovery.
  - Pins: `crawl-surface-inventory-guard.test.mjs` (`node --test`), which
    drives the real script over temp fixtures with a negative control per
    check, plus a positive control over the real committed files.
- **`crawl-surface-inventory-purity.mjs`** — `ci.yml`, the `forbid-skip` job
  step "Crawl surface inventory purity gate (#1872)". The sibling
  canonical-form ratchet above proves the committed bytes are the canonical
  FORM of themselves; this one asks whether their CONTENT is a function of
  the Grafana application. It was not: the pin carried log field names,
  dashboard tags, span attribute names and detected severity levels, so a
  full-depth run against a different dataset legitimately produced a
  different pin and the ratchet could not tell that from a regression. The
  gate fails on any interaction fragment (`<canonical>#<control>=<value>`)
  whose value is neither the representative placeholder nor a member of a
  CLOSED option set the control declares. A control declares one two ways:
  its discovery key already embeds the vocabulary (`radio[Grid|Rows]`,
  `tabs[a|b|c]` — the value half says nothing the key half has not), or
  `test/e2e/playwright/crawl/control-vocabularies.json` names it with a
  rationale. That manifest is the same file the crawler reads when it plans
  gestures, so this gate cannot certify a pin the crawler would not produce,
  and the crawler re-checks each declared set against the live app on every
  run. Offline, no stack, no browser. It deliberately does NOT assert that
  the pin survives a row permutation: the marshaller sorts, so that
  assertion cannot fail and would be coverage in name only — the visit-order
  axis is pinned by the "crawl: canonicalization pins" specs, which the next
  step in the same job runs.
  - Env: `CRAWL_DIR` (default `test/e2e/playwright/crawl`).
  - Exit: `0` when every discovered inventory pins no literal outside a
    declared vocabulary, `1` on any violation, a malformed manifest, an
    unparseable inventory, or an empty discovery.
  - Pins: `crawl-surface-inventory-purity.test.mjs` (`node --test`), which
    drives the real script and pairs every clean case with the dirty one it
    must catch, using the real defect rows the committed inventories carried.
- **`verify-code-citations.mjs`** — `ci.yml`, the `forbid-skip` job step "Reject
  a note that names code by number instead of by construct". A comment names
  code in THREE places and the gate checks all three, so an address cannot
  survive by moving one word to the left.
  - **The backticked citation** (#2953). Every `file.go:…` citation in a Go
    comment or string must name the CONSTRUCT it is about
    (``range_window.go:`numAnchors-1` ``, or
    ``range_window.go:emitRangeWindow:`numAnchors-1` `` when the construct
    repeats in the file), and the gate resolves it: the path must be a file in
    this repository, and the construct must appear on exactly one CODE line of
    that file, or of the named top-level func. Blank lines and whole-line `//`
    comments are never searched, so a citation cannot resolve to one. A line
    number is rejected outright — it is unverifiable, and measured over the 200
    commits before this gate it would have been invalidated 575 times with the
    construct it named untouched in 573 of them. `.go:` followed by anything
    else carries no address and is left alone: ordinary prose, a bare function
    reference, and `test/rejection-parity`'s `path.go:func#hash` site ids.
  - **The prose around it** (#2964). The same address written as words —
    `line 613`, `line 92:20`, `lines 273-276`, `col 27`, `(@97:23)` — is
    rejected over the note's own prose and over a `t.Errorf` / `t.Fatalf`
    message, the two places this repository writes notes. A tab-indented block
    is quoted material rather than prose and belongs to the next shape; an
    expected-error string a test asserts on is not a note. `column N` spelled
    out and an unmarked `N:M` pair are deliberately unmodelled — see
    `docs/test-strategy.md` § "The same address, written as prose" for the
    measurement behind each.
  - **The block quoted under it** (#2969). A tab-indented block whose text
    lives in this repository in a file OTHER than the one its citation names is
    rejected as a mis-attribution. A block that resolves NOWHERE is not — it is
    indistinguishable from the mutant's rewritten form, which is the point of an
    adjudication note. A line that is itself a citation (an indented citation
    list) and a line with no identifier character (a bare `...`) name nothing to
    attribute and are skipped.
  - Env: `REPO_ROOT` (default `process.cwd()`), `PATHSPECS` (default `*.go`).
  - Exit: `0` when every citation, prose address and quoted block resolves; `1`
    on any violation or on a pathspec that matches no Go file at all.
  - Pins: `verify-code-citations.test.mjs` (`node --test`), which drives the
    real CLI over a throwaway git repository and pairs every rejection with the
    nearest-miss acceptance, so neither widening the gate into uselessness nor
    narrowing it into noise passes.
- **`verify-chart-version-not-stale.mjs`** — `ci.yml`, the `forbid-skip`
  job step "Verify main's chart version is not behind a published tag".
  Fails when `deploy/helm/cerberus/Chart.yaml`'s `appVersion` is behind the
  highest `v*` tag or its `version` is behind the highest `chart-v*` tag; a
  chart ahead of the latest tag passes.
  - Env: `CHART_DIR` (default `deploy/helm/cerberus`).
  - Args: `--self-test` runs the in-process assertion suite, which the same
    step runs first.
  - Exit: `0` when not behind, `1` when behind or on a git / parse failure.
- **`forbid-contradicted-mutants.mjs`** — `ci.yml`, the `forbid-skip` job step
  "Reject a mutant adjudicated both killed and equivalent". A mutant gets ONE
  verdict. `docs/test-strategy.md` § "Surviving-mutant policy" offers a
  surviving mutant two remedies — prove it equivalent and document it, or add a
  genuinely distinguishing test — and they are opposite conclusions about the
  same thing, so recording both means one is false. The gate reads every kill
  claim (`// TestX kills …`, a sentence-initial `Kills …`, or `killed by
  TestX`) and every equivalence verdict (a `NOT KILLABLE` footer, or a
  file-header ledger that says `equivalent` / `unkillable` in so many words),
  resolves the construct each cites through `verify-code-citations.mjs`'s own
  resolver, and fails when one construct carries both. Two mutants on `main`
  did, and the mutation lane recorded each of them LIVED (#2958).
  - The VERDICT is per comment PARAGRAPH, not per block: one footer in this
    tree names three mutators across nine citations, and letting a whole run
    cast a verdict would make a disclaimer ("this test does NOT kill …") or a
    neighbouring note read as one.
  - Which MUTATOR a verdict is about is a property of the whole note, though,
    because a good footer states the rewrite once and then enumerates the sites
    it applies to. So a citation paragraph that names no mutator inherits its
    comment run's — and only when the run names exactly one, since an ambiguous
    preamble lends nothing. This widens the evidence, never the verdict.
    Measured over the tree: 10 equivalence paragraphs need it, all under a run
    naming exactly one mutator, with none naming more; no kill paragraph
    qualifies, so the rule is symmetric at zero cost. A paragraph that still
    names nothing matches ANY mutator, which is the fail-closed reading — no
    evidence is not a defence.
  - One construct is not one mutant, so two refinements apply. By POSITION,
    `best < 0 || r < best` hosts an independent CONDITIONALS_BOUNDARY per
    operand — verdicts conflict only when their constructs OVERLAP by
    containment, and disjoint siblings on a shared line are different mutants.
    By MUTATOR, `err != nil && srcErr == nil` carries CONDITIONALS_NEGATION
    mutants a test kills and an INVERT_LOGICAL mutant a footer proves
    equivalent — two notes naming disjoint mutators describe different mutants.
    Naming nothing is no evidence, and the pair is still reported.
    A real pair in `internal/promql` is exactly this shape: a
    CONDITIONALS_NEGATION kill and an INVERT_LOGICAL equivalence on one guard,
    both true.
  - One mutator striking one construct TWICE (`*2` and `+6` in
    `len(groupAliases)*2+6`) is deliberately not discriminated: keying on the
    `` `X` -> `Y` `` rewrite a note spells was tried and rejected, because two
    notes about the same mutant routinely spell it differently and the rule
    traded a narrow false positive for silently missed contradictions. The
    remedy is to narrow both citations to the operand each is about.
  - The mutator vocabulary is read from `.gremlins.yaml` rather than
    hard-coded; an empty one is a hard error, since it would silently widen the
    gate rather than break it. A citation that does not resolve to exactly one
    code line is left to `verify-code-citations.mjs`, which owns that failure
    and runs immediately before this gate.
  - Env: `REPO_ROOT` (default `process.cwd()`), `PATHSPECS` (default
    `*_test.go`).
  - Exit: `0` when no mutant carries two verdicts, `1` otherwise — including a
    pathspec that matched no file (a green over zero files is not evidence) and
    an unreadable mutator vocabulary.
  - Pins: `forbid-contradicted-mutants.test.mjs` (`node --test`), 22 cases
    driving the real CLI over a throwaway git repository and pairing every
    rejection with its nearest-miss acceptance — the sibling-mutants-on-one-line
    and different-mutators shapes that must stay green, each beside the
    one-token variant that must fail; a footer paragraph that never says
    "equivalent" and must still count; a ledger outside any footer that must
    count; the disclaiming test that defers to a footer; a `kill-switch` that
    is not a claim; a citation list that inherits its note's single mutator
    beside the ambiguous note that must lend nothing; and the empty vocabulary
    and empty scan that must both be errors.
- **`generated-baseline-structural-guard.mjs`** — `ci.yml`, the `forbid-skip`
  job step "Structural sanity check over generated baseline shapes (#1568)".
  A fast, dependency-free structural pre-filter (unique key, sorted order,
  and — where verified uniform — one consistent field set) over the subset
  of `-merge`-marked generated baselines (see `.gitattributes`) whose shape
  was hand-checked against the committed content. Exists because #1568 found
  that GitHub's server-side merge does not honour `-merge` at all (verified
  empirically — see the script's own doc comment), so the content-exact
  regenerate-and-diff ratchets that already cover most of these files (listed
  in the doc comment) only ever run against the tree as a PR saw it;
  `post-merge-golden-drift.mjs` is what runs them against the bytes that
  actually land, and this script is a cheap, always-on second signal. No env
  inputs.
  - Exit: `0` clean (or self-test passed), `1` on a structural violation or
    an unreadable/unparseable file.
- **`post-merge-golden-drift.mjs`** — `post-merge-drift.yml`, two roles
  selected by `MODE`. Runs on every push to `main`. `MODE=plan` (the `plan`
  job) diffs the push's `before`/`after` commits, derives which golden shards
  the merge could have staled (via `lib/golden-shards.mjs`'s `impliedShards`,
  so an ordinary push implies little or nothing) and emits the per-shard
  matrix (plus a `cardinality` fan-out flag) the rest of the workflow fans out
  over — one CI job per implied shard, mirroring `update-golden.yml`'s own
  `plan` → per-shard-matrix structure (below) for the identical regeneration
  work. Unset `MODE` (the `regenerate` matrix, scoped to one shard via
  `POST_MERGE_SHARDS`, and the `cardinality-seal` job) runs that shard's real
  regeneration command — skipped when `POST_MERGE_SKIP_REGENERATE=1`, which is
  how `cardinality-seal` reuses this same reporting path after its own
  `cardinality-leg` matrix has already regenerated the shard — and fails if
  the tree moved. Exists because branch protection has `strict: false`: a PR's
  regenerate-and-diff ratchets run against its own merge base, so two PRs each
  green in isolation can produce a `main` neither validated (#1877). It
  reports on the merge commit, so it is not a required check, and it never
  publishes anything — every job runs with read-only `contents: read` — the
  failure message names the artefact, the regeneration command, and both
  commits whose interleaving produced the drift, and (with `fail-fast: false`
  across every matrix) one shard's drift never cancels another's still-running
  check.
  - Env: `MODE` (`plan` or unset), `POST_MERGE_BEFORE` (required,
    `github.event.before`), `POST_MERGE_AFTER` (default `HEAD`),
    `POST_MERGE_SHARDS` (optional, an explicit shard set replacing the derived
    one — used by the pins and by a matrix job to scope itself to one shard),
    `POST_MERGE_SKIP_REGENERATE` (optional, skips straight to diffing —
    `cardinality-seal`'s own path), `JUST_EXECUTABLE`.
  - Exit: `0` nothing implied, or every implied shard regenerates to the
    committed bytes; `1` on drift, on a failed regeneration command, or on
    unusable inputs.
  - Pinned by `post-merge-golden-drift.test.mjs` (`ci.yml`, the `forbid-skip`
    job), which drives it over a real git repository in both directions,
    including `MODE=plan`'s matrix shape and `POST_MERGE_SKIP_REGENERATE`.
- **`forbid-skip.mjs`** — `ci.yml`, the `forbid-skip` discipline scans;
  `compatibility.yml`, the cheap-first `gate`.
  - Env: `CHECK` is `all` (every scan, in registry order) or one of `t-skip`,
    `soft-assert`, `should-skip`, `escape-hatch`, `feature-discipline`. The
    `CHECKS` registry in the script is the one list — `all` iterates it, and
    `doc-counts.mjs` asserts every workflow `CHECK:` value names a live entry,
    so a removed scan cannot leave a caller behind.
  - Every scan derives its file set from `lib/gh.mjs`'s `lsFiles()`, which
    scans the tracked git INDEX plus every untracked-but-not-`.gitignore`d
    working-tree path — not the tracked set alone. A bare `git ls-files`
    made a generated-but-unstaged file locally invisible to every scan here,
    sound on CI (the runner checks out a committed tree) and sound at push
    time (lefthook's `pre-push` scans a committed tree too), but a real gap
    for `node .github/scripts/forbid-skip.mjs` run directly against a local
    working tree mid-edit — exactly the narrowed local reproduction CLAUDE.md
    asks for after a red CI check (issue #1938).
  - Exit: `0` clean, `1` on any banned pattern or bad `CHECK`.
  - `forbid-skip.test.mjs` is the `node --test` guard (run as the first step
    of the `forbid-skip` job, before any scan): it builds a throwaway git
    repository and proves `CHECK=t-skip` fails on a `t.Skip` file that is
    present in the working tree but never `git add`-ed, not only on a
    committed one, and that the `compatibility/*/upstream/**` exclude
    pathspec still applies to an untracked path.
- **`forbid-deferral.mjs`** — `forbid-deferral.yml`, its own workflow. The prose
  sibling of `forbid-skip`: where that one rejects a test that declines to
  assert, this rejects a change that names work it is not doing and walks away.
  Scans exactly three surfaces, all of them the change's OWN additions — the PR
  description, the commit messages in `BASE_SHA...HEAD_SHA`, and the `+` lines
  of that diff — against the exported `DEFERRAL_MARKERS` table, and requires
  every hit to cite an issue in this repository that is **open** and is an issue
  rather than a pull request (GitHub's issues endpoint returns both; the
  `pull_request` key discriminates). Citation scope follows the author's own
  structure: a marker on a markdown heading is satisfied anywhere in the section
  that heading introduces (through to the next heading of the same or higher
  level), any other prose marker within its own paragraph, and a diff marker
  within `CITATION_WINDOW_LINES` either side — so both the sanctioned
  heading-then-list-of-issues body and a comment block that already names its
  issue satisfy the gate.
  It lives in its own workflow rather than in `ci.yml` because one of its
  surfaces is the PR description and its remedy asks the author to edit it:
  `ci.yml`'s bare `pull_request:` trigger excludes `edited`, so a corrected body
  raised no event and the stale failure stood with no code to push. The split
  buys `types: [… edited …]` for the price of one checkout instead of the whole
  suite; `test/regression/forbid_deferral_trigger_test.go` pins both halves.
  The commit-message surface is measured, not assumed: of 217 commits on `main`
  carrying deferral text, 178 carry it ONLY in intra-branch commit messages, so
  a description-only gate would miss ~82% of them.
  The tree at large is deliberately NOT scanned — the same phrases are ordinary
  architecture prose in `internal/**`, and a gate that fired on those would be
  routed around. That is scoping, not an allow-list: there is no tolerance file
  and no way to park a violation.
  The description surface carries one narrowing on the same grounds: a pull
  request opened by `dependabot[bot]` has its DESCRIPTION left unread, because
  that body is written by the bot and consists of a `<details>` block per bumped
  module holding the module's upstream changelog and commit subjects verbatim.
  That is quoted third-party material in exactly the sense `stripFencedBlocks`
  already means, and scanning it reports the quotation rather than the change's
  own commitment — an upstream commit titled "remove obsolete `<marker>`" was
  reported four times, once per bumped module, as the bump parking work. The
  commit-message and diff surfaces are read on **every** change from every
  author with no exception, which is what keeps this scoping rather than an
  exemption: the surface a marker must survive to reach the tree is the diff,
  and nothing narrows it. The accepted cost, stated rather than sold: a human
  who edits a bot pull request's description gets that prose unread; their
  commits and their diff are still read. The author is resolved from
  `GITHUB_EVENT_PATH`'s payload rather than a workflow-interpolated string, and
  every failure to resolve it — no path, no file, unparseable JSON, no `login`
  — scans the description as normal, so the gate never stops reading a surface
  because it could not determine something.
  Anti-vacuity is explicit — a missing
  description surface, an unresolvable commit range, an empty commit list, an
  empty file set or an empty marker table each fail LOUDLY rather than passing
  A citation the API cannot resolve is never read as a citation that names
  nothing. GitHub answers a resource the caller may not read with **404, not
  403** — it declines to confirm the resource exists — so at the issue endpoint
  "this number is not an issue" and "this token may not read issues" are the
  same status code, and mapping both to "untracked" tells an author who filed
  the issue that they filed nothing (PR #1413's red, whose only variable was a
  workflow version without the `issues: read` grant). The first unresolvable
  number therefore triggers a one-per-run capability probe: `GET
  /repos/{owner}/{repo}` (readable by any token that can see the repository at
  all, needing only the implicit metadata permission) followed by `GET
  /repos/{owner}/{repo}/issues` (needing exactly `issues: read`, and answering
  200 with an empty array even where there are no issues). The two requests
  differ in one variable, so a failure of the first is reported as an
  unreadable repository and a failure of only the second as a missing issues
  grant — and because both are authenticated, the discrimination holds on
  private repositories, where the obvious "probe a public resource anonymously"
  alternative answers 404 for everyone and would flag every run.
  `forbid-deferral.test.mjs` is the `node --test` guard (run as the step
  BEFORE the gate): it proves every table row fires on a real example and that
  the measured false-positive shapes — Go's `defer` statement, the phrase that
  records COMPLETED work in prose or in a past-tense heading, a change that only
  DELETES a marker line, and a heading whose section cites its issue below it —
  stay clean.
  - Env: `GITHUB_REPOSITORY`, `GITHUB_TOKEN` (needs `issues: read` and
    `pull-requests: read`; a token without either fails the run with a
    permission diagnostic rather than a verdict about the author's prose),
    `GITHUB_EVENT_NAME`, `PR_BODY` (required on a `pull_request` run; may be
    empty, may not be unset), `GITHUB_EVENT_PATH` (runner-provided; read for
    `pull_request.user.login` only, and an unreadable payload scans the
    description as normal), `BASE_SHA`, `HEAD_SHA`, `GITHUB_API_URL`
    (optional; runner-provided).
  - Exit: `0` when every marker is tracked by an open issue (or none were
    found); `1` on an untracked deferral or a malformed input. ENFORCING and a
    required status check on `main`.
- **`perf-sentinel-obligation.mjs`** — `forbid-deferral.yml`, the
  `forbid-deferral` job. A change whose code lines (added or removed,
  comments stripped) name something in the engine's memory-bounding surface
  must also touch `test/perf/smoke/sentinels.go` or
  `test/perf/nightly/sentinels.go`, or cite `PERF-SENTINEL-WAIVER: #<issue>`
  naming an open issue in the description or a commit message of the range.
  The surface is derived from the trigger files under `internal/engine/`
  through each `setting<Name>` const's `perf-sentinel:` classification
  (`memory-bounding` or `neutral`); an unclassified setting, an empty
  surface, or a bare string literal passed to `WithQuerySetting` fails. Only
  a setting const may be classified `neutral`: a function, var or field
  carrying that tag fails, since no declaration's lines are exempt from the
  obligation.
  Citation resolution reuses `forbid-deferral.mjs`'s exports.
  - Env: the same as `forbid-deferral.mjs` (`GITHUB_REPOSITORY`,
    `GITHUB_TOKEN`, `GITHUB_EVENT_NAME`, `PR_BODY`, `GITHUB_EVENT_PATH`,
    `BASE_SHA`, `HEAD_SHA`, `GITHUB_API_URL`).
  - Exit: `0` when nothing in the surface changed or the change carries
    sentinel coverage or a valid waiver; `1` otherwise or on malformed input.
  - Tests: `perf-sentinel-obligation.test.mjs` (run in
    `forbid-deferral.yml`).
- **`rejection-parity-divergence-liveness.mjs`** — `forbid-deferral.yml`, the
  same `forbid-deferral` job, as an additional step. The liveness half of the
  `test/rejection-parity/catalogue/` `class: "divergence"` contract (see
  `test/rejection-parity/doc.go`'s "Why `divergence` is not the allow-list this
  package forbids" section): a divergence entry cites an open GitHub issue
  tracking closure of a deliberate cerberus/reference-backend gap, and that
  citation must stay live forever, not just at the moment it was written. The
  Go meta-tests in `test/rejection-parity` run offline and pin only the
  STRUCTURAL half (`TrackingIssue` is a positive integer —
  `TestCatalogueEntriesAreClassified`); this script pins the LIVENESS half by
  re-reading the catalogue's shards on every run (not just a diff) and resolving each
  cited number through the GitHub API. It runs unconditionally, because the
  failure mode it exists to catch — someone closes the tracking issue without
  ever touching this repository's tree — leaves no diff for a scoped gate to
  see. Reuses `forbid-deferral.mjs`'s exported `issuesReadability` two-request
  capability probe unchanged (same 404-means-two-things reason: GitHub answers
  an issue the token cannot read the same way it answers one that does not
  exist), and mirrors (does not import, since they are unexported) its private
  `apiHeaders` / `probeStatus` / `apiJson` / `requireEnv` helpers and its
  probe-at-most-once-per-run resolution loop.
  `rejection-parity-divergence-liveness.test.mjs` is the `node --test` guard
  (run as the step BEFORE the gate): it pins the pure halves — which entries
  count as `divergence`, the structural check, and the open/closed/pull-request
  verdict — reusing the same three real fixture numbers (`#1535` open,
  `#1486` closed, `#1143` a closed pull request) `forbid-deferral.test.mjs`
  already resolves, so the two gates' notion of "what a resolved citation looks
  like" cannot drift apart silently.
  - Env: `GITHUB_REPOSITORY`, `GITHUB_TOKEN` (needs `issues: read`; already
    granted to the `forbid-deferral` job), `GITHUB_API_URL` (optional;
    runner-provided), `CATALOGUE_DIR` (optional; default
    `test/rejection-parity/catalogue` — the per-source-file shard directory;
    a directory holding no shard is an error, never an empty pass).
  - Exit: `0` when every divergence entry cites an open issue (or there are no
    divergence entries); `1` on a missing / closed / PR-shaped citation, a
    malformed entry, or a capability fault. ENFORCING and a required status
    check on `main` (as a step of the required `forbid-deferral` context).
- **`rejection-parity-classification.mjs`** — no workflow step of its own; the
  last step of `just update-parity-ledgers`, so it runs in every local
  `just update-golden parity` and in every `update-golden.yml` leg that runs the
  `parity` shard. Lists each `test/rejection-parity/catalogue/` entry whose
  `class` is not `rejection`, `internal` or `divergence` — a new rejection site,
  or an `internal` entry demoted by evidence drift — with its site key, head,
  message and shard file, what each class requires, and the command that
  verifies the classification. The recipe's own validation leaves out
  `TestCatalogueEntriesAreClassified`; that gate stays in
  `go test ./test/rejection-parity/` and fails until the entry is classified by
  hand. `rejection-parity-classification.test.mjs` (wired in `ci.yml`) pins
  the report and ties its class vocabulary to the `Class*` constants in
  `test/rejection-parity/catalogue.go`.
  - Env: `CATALOGUE_DIR` (optional; default `test/rejection-parity/catalogue`),
    `GITHUB_STEP_SUMMARY` (optional; runner-provided — the report is appended
    to the job summary).
  - Exit: `0` whether or not entries need classification; `1` when the
    catalogue is missing, holds no shard, or a shard is malformed.
- **`rust-module.mjs`** — `just rust-build` and `rust.yml`'s `rust` job
  (`just rust-build-check`). Builds the xcerb WebAssembly module from `rust/`
  with a fresh cargo home and target directory, no cargo or rustc variable of
  the caller's, and remapped paths, so the bytes depend on the source, the
  pinned toolchain and the lockfile only. Writes `internal/xcerb/xcerb.wasm`
  and its `.sha256` manifest, or fails when the committed ones differ.
  - Env: `MODE` (`write`, the default, or `check`), `REPO_ROOT` (optional).
  - Exit: `0` when written or matching; `1` otherwise.
  - Tests: `rust-module.test.mjs` (run in `ci.yml`).
- **`rust-discipline.mjs`** — `just rust-lint`. The rules for `rust/` that
  neither rustc nor clippy enforces: every crate opts in to the workspace
  lints, every crate root and fuzz target but `xcerb-abi`'s forbids `unsafe`
  code, and no test is `#[ignore]`d.
- **`rust-coverage.mjs`** — `just rust-test`. Runs the tests of each crate the
  workspace's `default-members` name under `cargo llvm-cov nextest`, one crate
  at a time, and holds each to a floor of 100% of its lines. Coverage merged
  over the crates' test binaries loses lines of the crates they share.
  - Env: `REPO_ROOT` (optional).
  - Exit: `0` when every crate's tests pass and cover its lines; `1` with one
    `::error::` per crate that falls short, or when it finds no crate.
  - Tests: `rust-coverage.test.mjs` (run in `ci.yml`).
  - Env: `REPO_ROOT` (optional).
  - Exit: `0` when clean; `1` with one `::error::` per violation, or when it
    finds no crate.
  - Tests: `rust-discipline.test.mjs` (run in `ci.yml`).
- **`repo-hygiene.mjs`** — `ci.yml`, the `forbid-skip` job's committed-artefact
  gate. Every other gate asks whether the tree COMPILES and PASSES; none asks
  what it CONTAINS, so a build artefact that is `git add`-ed by accident
  survives indefinitely. Three scans close that class, and a fourth holds
  step logic to its home. `binary` rejects any
  tracked blob that is compiled output, detected by CONTENT — an executable
  magic (ELF / Mach-O / PE / WebAssembly / ar archive) at offset 0, or a NUL
  byte inside the same leading window git itself sniffs when it classifies a
  blob as binary — and never by extension, since a Go binary built from
  `./cmd/<name>` carries none. Submodule gitlinks and symlinks are skipped
  (neither stores content in this repository). Two kinds of binary belong in
  the tree: the module `rust-module.mjs` rebuilds and compares, and the seeds
  under `rust/fuzz/corpus/` that are not executables. `root-allowlist` holds the
  repository root to `ROOT_ALLOWLIST`, an exhaustive list rather than a
  pattern: dotfiles are enumerated too, so a stray `.perf-profile` is caught
  exactly like a stray `perf-profile`. The comparison runs in BOTH directions
  — an allow-list entry that is no longer tracked is also an error, so the
  list cannot rot into a pre-approval for a future file of the same name. The
  gate fails CLOSED: a tracked blob that cannot be read from the working tree
  is retried out of the object store and, failing that, exits non-zero rather
  than being assumed to be text. All three scans' file set is the tracked git
  INDEX plus every untracked-but-not-`.gitignore`d working-tree path — not
  the tracked set alone (`pathsInScope()` / `blobsInScope()`; issue #1938),
  so an untracked entry is scanned straight off disk (it has no object-store
  blob to fall back on). The companion fix for anything this catches is a
  `git rm` (or simply deleting an untracked offender) PLUS a `.gitignore`
  rule — the ignore rule is what stops it coming back. `registry-login`
  rejects any workflow step that `uses: docker/login-action`: that Action has
  no retry input, so a login losing one handshake fails the job before it has
  pulled anything, and because a mirror miss falls back to Docker Hub a failed
  GHCR login is SILENT at the point of use. Registry logins go through
  `registry-login.mjs` instead, which retries transport faults and refuses to
  retry a spent quota or a rejected credential. The scan matches the `uses:`
  form only, so prose NAMING the Action — this paragraph included — stays
  legal; a gate that policed the word instead of the step would make its own
  rationale unwritable. `step-logic` rejects any Python or shell script —
  by extension (`.py`, `.sh`, `.bash`) or by a `#!` line naming a Python or
  POSIX-shell interpreter — outside the places shell is accepted: under
  `test/` and `bench/`, where a script is a helper of the harness it sits
  beside, and `.envrc`, whose language direnv fixes. Python is accepted
  nowhere. Step logic is Node ESM in `.github/scripts/` (invariant 15), and a
  top-level `scripts/` directory fails `root-allowlist`.
  `repo-hygiene.test.mjs` is the `node --test` guard (cheap discipline lane,
  run as the step BEFORE the gate): it builds a throwaway git repo, plants a
  synthetic ELF blob, a stray root file, and a workflow step using
  `docker/login-action`, and asserts a non-zero exit naming each, plus a clean
  exit on a conforming fixture — a gate never shown to fail is
  indistinguishable from one that does nothing. It also plants each of those
  three fixtures WITHOUT `git add`-ing them, asserting the gate still fires on
  an untracked violation and not only a committed one (issue #1938). For
  `step-logic` it plants Python and shell scripts in and out of the accepted
  places and asserts exactly the out-of-place ones are named, and it plants a
  top-level `scripts/` directory for `root-allowlist`.
  - Env: `CHECK` is one of `binary`, `root-allowlist`, `registry-login`,
    `step-logic`;
    `REPO_ROOT` (optional) points the scan at another checkout (the
    self-test's fixture repo).
  - Exit: `0` clean, `1` on any tracked binary / unsanctioned or rotted root
    entry / `docker/login-action` step / out-of-place Python or shell script /
    unreadable blob / bad `CHECK`.
- **`clickhouse-version-sync.mjs`** — `ci.yml`, the `forbid-skip` job's
  ClickHouse version-consistency gate. Reads `versions.yaml` (the single
  source of truth) and asserts the docker-compose quickstart, the chart's
  bundled image, the migration lane's Tier-1 stack and the compatibility image
  tags all track the quickstart (deployment-surface) line rather than the chDB
  substrate, that the version assumed for an unreachable server matches
  `probe_fallback_clickhouse`,
  that `internal/chopt`'s minimum supported version, which the boot refuses a
  server below, matches `min_clickhouse` (check (i)), and that the quickstart is new
  enough for
  every optimization it enables (floors derived from
  `internal/chopt/registry.go`, not duplicated). See
  `docs/optimization-rules.md` (Rule 1, step 4). One lane is a deliberate
  exception to "every compatibility image == `quickstart_clickhouse`":
  `compatibility/prometheus/docker-compose.yml` parametrises its ClickHouse
  tag as `${CH_IMAGE:-clickhouse/clickhouse-server:<quickstart build>}` so
  `compatibility.yml`'s `prometheus-floor` job (#1500) can override it to run
  the same corpus against `min_clickhouse` instead — check (f) reads that
  job's `CH_IMAGE` and asserts it equals `min_clickhouse`, keeping the
  exception itself under the same sync discipline as everything else.
  - Args: `--self-test` pins the parse / compare / drift-detection logic
    (run as a CI step before the gate); no args runs the gate over the tree.
  - Exit: `0` consistent (or self-test green), `1` on any drift.
  - The CHECK-arm count here is the source of truth for the "N checks"
    claim in `docs/forbid-skip.md`, asserted live by `doc-counts.mjs`.
- **`chdb-version-sync.mjs`** — `ci.yml`, the `forbid-skip` job's chDB
  substrate pin gate. The `libchdb.so` every chdb-tagged lane runs on is
  pinned in three places that must agree: `versions.yaml`'s `chdb_substrate`,
  `just/chdb.just`'s `CHDB_VERSION` (the chdb-core release tag the installer
  downloads), and every `actions/cache` key of the form
  `libchdb-<os>-<arch>-<tag>` across `.github/workflows`. Nothing read them
  against each other, and the cache keys sat under a comment claiming they
  were derived. They were nine hand-typed copies in front of an installer that
  SKIPS when the file already exists, so a bump that missed one restored the
  old engine and the recipe declined to replace it — the lane kept running on
  the previous ClickHouse while the repository believed it had moved (issue
  #3186). The gate also fails when it finds no cache key at all, so the scan
  cannot report success after silently stopping matching.
  - Args: `--self-test` pins each assertion by proving it FAILS on a
    deliberate mismatch (run as a CI step before the gate); no args runs the
    gate over the tree.
  - Exit: `0` consistent (or self-test green), `1` on any drift.
- **`doc-refs.mjs`** — `ci.yml`, the `doc-to-code reference check` step in
  the `lint` job. The GATE that keeps prose docs honest about the code they
  cite: greps `docs/**/*.md` for inline `(internal|cmd|test|deploy)/<path>.go`
  references (with an optional leading module prefix, so
  `compatibility/prometheus/cmd/seed/prom_remote.go` is captured WHOLE) and
  HARD-FAILS when the path no longer exists (`git ls-files`). A `:line` /
  `:start-end` pin is BOUNDS-checked only — fail iff the (high) line exceeds
  the file's length; docs pin approximate / tilde line numbers that drift by
  a line as code moves, so the cited line is NOT required to contain anything
  specific, only to be in range. A trailing-slash / no-`.go` token is a
  directory-existence check. `./`/`../`-prefixed tokens are accepted under
  EITHER the repo-root or doc-relative interpretation (a `go test ./test/...`
  snippet vs a `[..](../test/..)` markdown link), so only a path dead under
  every interpretation is a violation. Vendored snapshots
  (`compatibility/*/upstream/**`) are excluded, mirroring the markdownlint /
  forbid-skip exclude set. Structure mirrors `forbid-skip.mjs`: pure exported
  helpers + a `--self-test` flag; `doc-refs.test.mjs` is the `node --test`
  guard (cheap lint lane) that pins the extraction regex + verdict logic and
  proves each detector fires. The companion lychee gates are the OFFLINE
  internal `link-check` job (ci.yml) and the schedule-only
  `link-check-external.yml` — link existence/anchors vs doc-to-code path
  existence are complementary, non-overlapping concerns.
  - Env: `DOCS_GLOBS` (optional; default `:(glob)docs/**/*.md`); argv
    `--self-test` runs the in-process assertion suite.
  - Exit: `0` when every cited path exists + pins are in range (or self-test
    passes), `1` on any dead reference / out-of-range pin (or a failed
    self-test).
- **`link-check-external.mjs`** — `link-check-external.yml`, after the
  online lychee run. Reads lychee's JSON verdict and re-probes each error
  that carries an HTTP status once. A 2xx answer means the link is alive and
  is only counted; a response with a vendor bot-challenge header
  (`x-vercel-mitigated: challenge`, `cf-mitigated: challenge`) is reported as
  bot-challenged instead of dead. Renders the tracking-issue
  markdown and looks up the open tracking issue (by exact title and label) so
  the issue step updates it rather than opening a duplicate.
  `link-check-external.test.mjs` is the `node --test` guard (ci.yml).
  - Env: `LYCHEE_JSON`, `REPORT_PATH` (required); `GITHUB_TOKEN`,
    `GITHUB_REPOSITORY`, `ISSUE_TITLE`, `ISSUE_LABEL` (issue lookup);
    `GITHUB_API_URL` (optional API base).
  - Outputs: `dead_count`, `issue_number` (empty when none is open).
  - Exit: `0` once the report is written; `1` on missing/unreadable input or
    a failed issue lookup.
- **`commitlint-range.mjs`** — `ci.yml`, the `lint` job's `commitlint` step
  (pull_request only). Lints a PR's commit range while skipping commits that
  touched no files — GitHub Copilot's coding-agent workflow opens every PR it
  authors with an empty "Initial plan" placeholder commit, which trips
  commitlint's `subject-empty` / `type-empty` rules and reds the whole `lint`
  required check (issue #1643). commitlint's own `--from`/`--to` range mode
  enumerates every commit via its internal traversal and lints all of them
  regardless of diff content; `--git-log-args=--diff-filter` was tried and
  verified ineffective (byte-identical output with or without it). This
  module filters the commit list itself — `git diff-tree --no-commit-id
  --name-only -r <sha>` empty means "not a real change" — rather than keying
  on Copilot's exact commit-message text (a commitlint `ignores` predicate
  matching the literal string "Initial plan" was confirmed to work today but
  would rot the moment the wording changes, and would also exempt any
  accidental non-empty commit sharing that subject from real linting).
  Surviving commits are linted exactly as before, one at a time via
  commitlint's stdin mode.
  - Env: `BASE_SHA` / `HEAD_SHA` (required, PR base/head SHAs),
    `COMMITLINT_CONFIG` (optional; default `.commitlintrc.json`), `GIT_CWD`
    (optional; default `process.cwd()`).
  - Exit: `0` when every commit that touched a file passes commitlint (or the
    range has no such commit), `1` on a real lint failure or an unresolvable
    range (anti-vacuity: an unresolvable range fails rather than reading as
    "no commits").
  - Tests: `commitlint-range.test.mjs` (run in `ci.yml` immediately before the
    `commitlint` step), exercised against real ephemeral git repos with an
    injected fake linter (offline; the real commitlint wiring was verified
    separately against the actual CLI). Negative controls: a genuinely bad
    commit still fails the gate even beside a skipped empty one, and a
    non-empty commit whose subject merely reads "Initial plan" is still
    linted — proving the filter is diff-based, not text-based.
- **`dco.mjs`** — `ci.yml`, the `lint` job's `dco` step (pull_request only).
  Requires every commit a PR contributes to carry a Developer Certificate of
  Origin `Signed-off-by: Name <email>` trailer whose email is the commit
  author's (case-insensitive) — the trailer `git commit -s` writes. The
  commits checked are `commitlint-range.mjs`'s (`selectLintableCommits`,
  imported rather than duplicated): non-merge commits in the range that
  touched a file. Commits authored by the Dependabot and GitHub Actions
  service accounts (`SERVICE_BOT_AUTHORS`) are exempt; every other author,
  including any other bot account, needs the sign-off.
  - Env: `BASE_SHA` / `HEAD_SHA` (required, PR base/head SHAs), `GIT_CWD`
    (optional; default `process.cwd()`).
  - Exit: `0` when every contributed commit is signed off by its author or
    authored by an exempt service account (or the range contributes none),
    `1` when one is neither, or on a missing bound or an unresolvable range.
  - Tests: `dco.test.mjs` (run in `ci.yml` immediately before the `dco`
    step), against real ephemeral git repos. Negative controls: an unsigned
    commit beside signed ones fails, a sign-off by someone other than the
    author fails, an unresolvable range fails, a look-alike of a service
    account's address is checked, and an AI agent bot's unsigned commit
    fails.
- **`markdownlint-run.mjs`** — the ONLY markdownlint-cli2 invocation in the
  repository, shared by three callers: `ci.yml`'s `lint` job, the `lint-md` /
  `fmt-md` recipes, and lefthook's `markdownlint` pre-commit hook. It exists
  because those three each resolved to a DIFFERENT engine — the Justfile pinned
  markdownlint-cli2 0.18.1 (markdownlint 0.38.0), the CI action bundled 0.23.2
  (markdownlint 0.41.1), and the hook ran whatever was on `$PATH`. markdownlint
  ignores a config key naming a rule it does not implement, so
  `.markdownlint.yaml`'s `MD060` — a rule that arrived in markdownlint 0.40 —
  configured nothing under the local pin. `just lint-md` reported `0 error(s)`
  on a table CI then failed on, which made CLAUDE.md invariant 5's "reproduce
  the red check locally" unsatisfiable for every rule newer than that pin
  (tsouza/cerberus#2997).
  - Modes: no args lints the tree; `--fix` auto-fixes it; `--staged FILE...`
    fixes the named files for the hook; `--print-version` feeds
    `just install-tools`.
  - Env: `GITHUB_ACTIONS` (when set, each finding is ALSO emitted as an
    `::error file=,line=,col=,title=::` annotation — the one thing the action
    added over running cli2 directly; the raw `file:line:col RULE …` line is
    printed either way, because that text is what a developer reproduces);
    `PATH` (searched for a binary in `--staged` mode).
  - Exit: markdownlint-cli2's own — `0` clean, non-zero on any finding.
  - **No drift gate, deliberately.** The usual shape here would be a checker
    comparing the Justfile pin, the hook's pin and the workflow's pin. There is
    nothing left for it to compare: `PINNED_CLI2_VERSION` is the only
    markdownlint-cli2 version literal in the tree and `GLOBS` the only file
    set, so agreement is structural rather than asserted, and a gate over one
    declaration asserts a tautology. The one edge that is NOT structural is the
    hook's `$PATH` binary, which cannot use `npm exec` — npm's startup alone is
    ~4s, five times the budget CLAUDE.md sets for `pre-commit`. That edge is
    closed in `chooseEngine`, which accepts a `$PATH` binary ONLY at exactly
    the pinned version and otherwise falls back to the pinned `npm exec`, so
    the hook is slow-but-correct in the worst case and never runs a different
    engine. A reviewer checking this should look for a version literal
    reappearing anywhere else — a hardcoded `markdownlint-cli2@x.y.z`, or a
    workflow going back to the action — rather than for a red gate.
  - Tests: `markdownlint-run.test.mjs` (run in `ci.yml` immediately before the
    `markdownlint` step). Its load-bearing case is anti-vacuity: a version
    comparison cannot see a rule that is *configured but not implemented*,
    which is the whole defect, so the suite runs the pinned engine against a
    deliberately misaligned table and requires MD060 to fire, then requires an
    aligned one to pass. Lowering the pin below markdownlint 0.40 or dropping
    the `MD060` key turns the suite red instead of turning `just lint-md`
    quietly green — verified by re-pinning to the old 0.18.1 and watching both
    that case and the `chooseEngine` refusal case fail.
- **`eslint-run.mjs`** — the ONLY ESLint invocation in the repository,
  shared by three callers: `ci.yml`'s `lint` job, the `lint-js` recipe (and
  so `just lint`), and lefthook's `eslint` pre-commit hook. It lints every
  `*.mjs` file `git ls-files --cached --others --exclude-standard` lists
  under the working directory, or the files it is given, against the repo-root
  `eslint.config.mjs`: `js.configs.recommended` with `no-undef` and
  `no-unused-vars` (an `_`-prefixed argument and a binding beside a
  `...rest` are allowed) over the Node globals, plus
  `eslint-plugin-import-x`'s error rules (`no-unresolved`, `named`,
  `namespace`, `default`, `export`) with its Node resolver. An unused
  `eslint-disable` directive is itself an error. ESLint, `@eslint/js`,
  `globals` and `eslint-plugin-import-x` are exact-pinned in the root
  `package.json`; the module loads ESLint from the root `node_modules` and
  refuses one whose version differs from the pin, naming `npm ci` as the fix.
  - Args: none lints the tree; `FILE...` lints the named files (the hook
    passes the staged `*.mjs` files).
  - Env: `GITHUB_ACTIONS` (when `true`, each finding is ALSO emitted as an
    `::error file=,line=,col=,title=<rule>::` annotation; the stylish report is
    printed either way).
  - Exit: `0` when no file has a finding; `1` on any finding, or when ESLint
    is missing or not the pinned version.
  - Tests: `eslint-run.test.mjs` (run in `ci.yml` immediately before the
    `eslint` step). It runs the CLI against the real config over throwaway
    git repositories holding one defect each — an unused import, an undefined
    name, an import of a missing named export, an import of a missing file —
    and requires each to exit 1 naming its rule, then requires a clean tree to
    pass. Turning any of those rules off in `eslint.config.mjs` turns its case
    red.
- **`doc-counts.mjs`** — `ci.yml`, the `forbid-skip` job step "Assert
  doc-stated counts match source". The assert-from-source gate that stops
  doc-stated integer counts from drifting away from the source structures
  they describe. It derives each count LIVE — NOT from a hardcoded literal
  (which would just relocate the staleness) — and asserts every matching
  prose claim equals it:
  - **forbid-skip CHECK count** — parses the keys of the `CHECKS` registry in
    `forbid-skip.mjs` (today: 5 — `t-skip`, `soft-assert`, `should-skip`,
    `escape-hatch`, `feature-discipline`) and asserts the "N checks / scans /
    CHECK categories" claims in `docs/forbid-skip.md` match. The doc
    distinguishes the 7 regex pattern ROWS from the 5 dispatched scans; the
    gate keys on the scan/check vocabulary, never the ambiguous bare
    "patterns".
  - **forbid-skip workflow callers** — parses every `CHECK:` value the
    workflows hand `forbid-skip.mjs` and asserts each names a live registry
    entry (or `all`). Not cosmetic: an unknown `CHECK` exits 1, and
    `compatibility.yml`'s `gate` is `needs:` for all three required
    compatibility heads, so one stale caller reds every PR in the repo.
  - **test-layer count** — counts the DISTINCT integer layer numbers across
    the `### Layer N[sub]` headings in `docs/test-strategy.md` (1..14,
    collapsing 2a/2b/6d/7b to their integer = 14) and asserts the
    "N-layer test map" / "tested in N layers" claims in `CLAUDE.md`,
    `docs/test-strategy.md`, and `README.md` match.
  - **compat parity by reference** — the per-head `<passed>/<total>` is
    reconstructed from `compatibility/parity-baseline/`, and the two
    hand-written descriptions of the parity gate (`compat-ratchet.mjs`'s
    header and `docs/compatibility.md`) state it by pointing at that tree
    rather than copying it. The assertion is therefore an ABSENCE check:
    neither site may write a baseline integer down as its own standalone
    number, and each must still name `compatibility/parity-baseline/`.
    The `.mjs` is scanned through its `//` comment prose only, so an exit
    code or an array index cannot read as a count. Copies had to go, not
    just be compared: the roster table drifted below the baseline across
    three consecutive corpus moves, and while a comparison caught that, it
    left every corpus-adding PR hand-carrying two extra files and
    conflicting with any other such PR.
  - **surface-parity glance table** — tallies the `class` field of
    `test/surface-parity/inventory/` per head and asserts all sixteen
    cells of the "Coverage at a glance" table in `docs/coverage.md`. The fold
    (`parity-accept` + `wrong-accept` → supported, `parity-reject` →
    intentionally rejected, `wrong-reject` → wrong-rejected) is
    `lib/surface-coverage.mjs`, the module `gen-coverage.mjs` renders the table
    with; an unrecognised head or class throws rather than dropping out of
    every column, so a fourth ledger verdict cannot deflate the headline
    wrong-rejection cell.
  - **shape-divergence count** — counts the `class: "divergence"` rows across
    `test/rejection-parity/catalogue/*.json` (the argument shapes the
    reference answers and cerberus rejects) and asserts the "N open
    argument-shape divergences" claim in `docs/coverage.md`. This is a
    SECOND, shape-level measurement standing beside the ledger's
    symbol-level one, and the doc must state both so a reader cannot take
    the symbol-level zero for a global one.
  - Counts are parsed from the actual structures (registry keys / markdown
    headings / table cells / ledger records), never from a string match on the
    prose they validate, so a doc can only go green by matching reality.
  - **`--self-test`** is a meta-test that feeds the derivers / extractors
    deliberately-drifted inputs and proves each assertion FAILS on a
    mismatch (and ACCEPTS the corrected wording). The CI step runs
    `--self-test` first, then the real assertion.
  - Env: none (paths are repo-relative to the script).
  - Exit: `0` when every doc count matches source (or every self-test
    meta-assertion passes), `1` on any drift / undetected mutation.
- **`pr-body-check.mjs`** — `pr-hygiene.yml`, the `pr-body` job. Rejects a
  pull request with an empty or stub description (the `gh pr create … --body
  'cat'` incident, where a malformed heredoc shipped a PR whose entire body was
  the word `cat`). Strips boilerplate that carries no description (the AI footer,
  `Co-authored-by:` trailers, HTML/template comments, image-only lines), then
  requires the remainder to be substantive: at least `MIN_CHARS` (20) of
  meaningful text and not a lone placeholder token (`cat`/`wip`/`todo`/…). Runs
  on `pull_request` (incl. `edited`, so fixing the body re-runs the gate), on
  `merge_group`, and on a push to `main` / `release/*.x` — `pr-body` is a
  required context, so it has to post on every surface branch protection and
  the release preflight ask it about. Only `pull_request` carries a body in the
  payload; the other two resolve the description from the pull request
  associated with the head commit through `forbid-deferral.mjs`'s
  `descriptionSurface`, so the two gates cannot drift on what "the
  description" means. A commit with NO associated pull request passes — it has
  no description to be a stub — and `pr-body-check.test.mjs` drives the real
  resolver to pin that the exemption keys off the resolver's own origin label
  rather than off emptiness. The body is read from the `PR_BODY` env var —
  never interpolated into a shell line.
  - Env: `PR_BODY` (the pull request body, `pull_request` only);
    `GITHUB_EVENT_NAME`; `GITHUB_REPOSITORY` / `GITHUB_SHA` / `GITHUB_TOKEN`
    (needs `pull-requests: read`, off the `pull_request` path);
    `GITHUB_API_URL`; argv `--self-test`.
  - Exit: `0` when the description is substantive, the commit has no pull
    request, or the self-test passes; `1` on an empty / stub body (with one
    `::error::` explaining what to write).
- **`pr-type-label.mjs`** — `pr-label.yml`, BOTH jobs (`label` + `backfill`).
  The single source of truth for the PR-title -> Conventional-Commit type-label
  mapping. Pure exported `labelsForTitle(title)` returns the label array a PR
  with that title should carry (`feat`->enhancement, `fix`->bug, `docs`->
  documentation, `ci`/`test`/`refactor`/`chore`/`build`/`revert`-> same name,
  `perf`->performance, `style`->none); scope overrides `*(deps)`->dependencies
  and `chore(release)`->release+chore take precedence over the bare type. The
  two workflow jobs `require()` this module so the event-driven and the
  self-healing backfill paths can't drift. Unlike the other scripts this one is
  imported into a `github-script` step (node24 `require(ESM)`), not run as a
  standalone `node ...` process, so it has no env contract — the title comes
  from the caller. The `backfill` job walks every OPEN PR and applies any
  MISSING expected label (idempotent; skips already-correct PRs), self-healing
  the case where the event-driven run was queued / failed / never fired (the
  #1049 / #1050 incident). Bot-authored PRs (`login` ending `[bot]`) are skipped
  by both paths — Dependabot self-labels via `.github/dependabot.yml`, and a
  label edit from here would block its auto-rebase.
  - Env: none (the title is passed by the caller); argv `--self-test` pins the
    full mapping incl. the deps/release scope overrides and the no-match cases.
    The self-test runs on the `forbid-skip` lane, in the same step as
    `issue-label.test.mjs`.
  - Exit: `0` on a green self-test, `1` on any failed assertion.
- **`issue-label.mjs`** — `issue-label.yml`, BOTH jobs (`label` + `backfill`).
  The issue-side counterpart to `pr-type-label.mjs`: an ISSUE carries no
  Conventional-Commit prefix, so its labels are inferred deterministically from
  what the issue says. Two independent passes, both pure functions of
  `(title, body)` — no LLM, no network guess:
  1. **area** — `PATH_PREFIX_TO_AREA` maps repo subtrees to `area/*` by
     LONGEST prefix (`internal/promql`->area/promql, `test/spec/logql`->
     area/logql, `.github/workflows`->area/ci); cerberus issues cite exact
     `file:line`, so the dominant cited subtree names the area. Production
     citations (`internal/`, `cmd/`) outrank harness citations by
     `PRODUCTION_PATH_WEIGHT`, because an issue's area is where the code under
     discussion LIVES, not where the tests that observed it live. The title's
     own `<prefix>:` token (`TITLE_PREFIX_TO_AREA`) ranks first when present,
     with a head-keyword fallback (`HEAD_KEYWORD_TO_AREA`) for titles that
     carry no prefix. At most `MAX_AREA_LABELS` (2), and every SECONDARY area
     must clear `AREA_SECONDARY_MIN_PATHS` (2) distinct citations.
  2. **type** — an issue-kind title prefix comes first: `epic:` yields
     `epic` (`TITLE_PREFIX_TO_TYPE`), while the area still comes from the rest
     of the title and the body's cited paths. Next, a Conventional-Commit title
     prefix is authoritative and is resolved by importing `labelsForTitle()`
     from `pr-type-label.mjs` (the type table has exactly ONE definition in
     this repo). Otherwise a scored scan of `TYPE_SIGNALS` — curated phrases,
     not bare words — over the TITLE first and the body only as a fallback: wrong answer / divergence / silent
     empty -> `bug`, missing coverage / hollow test / mutation survivor ->
     `test`, unbounded resource / scan cost / fan-out -> `performance`,
     duplication / half-finished mechanical change -> `refactor`, stale or
     contradictory prose -> `documentation`. Ties break by
     `TYPE_TIEBREAK_ORDER`.

  The apply step is ADDITIVE (only ever POSTs missing labels; never removes or
  replaces one a human set) and IDEMPOTENT (re-running is a no-op). The caps
  count labels already present, so a human-set `area/*` or type label is
  respected rather than doubled. ANTI-VACUITY guards fail the run rather than
  exiting green on nothing: empty mapping tables, an issue whose `body` key was
  never fetched, ZERO issues processed, a backfill that applied zero labels
  while unlabeled issues remain, and any issue no rule classifies (reported by
  number — a growing residue means the mapping is too narrow). NOT a required
  status check: this is automation, and its own correctness is gated by
  `issue-label.test.mjs` on the `forbid-skip` lane.
  - Env: `ISSUE_LABEL_MODE` (`event` | `backfill`, required), `GITHUB_TOKEN`,
    `GITHUB_REPOSITORY`, `GITHUB_EVENT_PATH` (event mode),
    `ISSUE_LABEL_DRY_RUN` (`1`/`true` computes + reports, applies nothing),
    `ISSUE_LABEL_FIXTURE` (dry-run only: a JSON array of
    `{number, title, body, labels}` read INSTEAD of the API, so a dry run is
    reproducible offline), `GITHUB_API_URL`; argv `--check-tables` asserts the
    mapping tables are non-empty (spelled differently from its sibling's
    `--self-test` because importing `pr-type-label.mjs` would consume that
    flag first).
  - Exit: `0` when every scanned issue was classified and its missing labels
    applied, `1` on any vacuity guard, unclassifiable issue, or API error.
- **`merge-queue-requeue.mjs`** — `merge-queue-requeue.yml`, the `requeue`
  job, on every push (`pull_request_target` `synchronize`) to a pull request
  labelled `queue`. Reads the live labels and, when `queue` is present,
  removes and re-adds it so Mergify queues the new head again; a pull request
  without the label is left alone.
  - Env: `GITHUB_REPOSITORY`, `GITHUB_TOKEN` (needs `pull-requests: write`),
    `PR_NUMBER` (all required); `GITHUB_API_URL` (optional).
  - Exit: non-zero when an API call fails or a required input is unset.
  - Tests: `merge-queue-requeue.test.mjs` (run in `merge-queue-requeue.yml`).
- **`merge-queue-requeue-dequeued.mjs`** — `merge-queue-requeue.yml`, the
  `requeue-dequeued` job, when Mergify adds `dequeued` or removes `queued`, or
  when the `queue` label is added (`pull_request_target` `labeled` /
  `unlabeled`). Reads the queue status from the payload of Mergify's newest
  status comment and posts `@mergifyio queue` for an entry dequeued at an
  unchanged head, at most once per dequeue: on a dequeue, only for
  `CHECKS_INTERRUPTED` and at most `MAX_INTERRUPTED_REQUEUES_PER_HEAD` times
  per head commit, each attempt recorded first as a `merge-queue-requeue`
  commit status on the head; on `queue`, for `CHECKS_INTERRUPTED`,
  `PR_DEQUEUED` or `PR_MANUALLY_DEQUEUED`. Every other dequeue reason,
  `CHECKS_FAILED` included, is left alone.
  - Env: `GITHUB_REPOSITORY`, `GITHUB_TOKEN` (needs `pull-requests: write` and
    `statuses: write`), `PR_NUMBER`, `TRIGGER` (`<action>:<label>`) (all
    required); `GITHUB_API_URL` (optional).
  - Exit: non-zero when an API call fails, a status payload is unreadable, the
    trigger is not one the script maps, or a required input is unset.
  - Tests: `merge-queue-requeue-dequeued.test.mjs` (run in
    `merge-queue-requeue.yml`).
- **`coverage-aggregate.mjs`** — `coverage.yml`, the `coverage` aggregator job.
  `coverage` used to be one job running `just coverage` (the default-tag AND
  chdb-tagged lanes, serially) on a single runner, and it repeatedly hit or
  came within minutes of its 60-minute timeout as the package/fixture corpus
  grew (tsouza/cerberus#2634) — `-coverpkg` instrumentation makes the job's
  cost scale with the WHOLE package graph, not just the packages under active
  test. The fix splits the two lanes into parallel `coverage-default` /
  `coverage-chdb` jobs (later joined by a third, `coverage-chdb-ratchet`, a
  2-leg matrix carrying `TestCardinalityRatchet`'s extra shards —
  tsouza/cerberus#2645) and keeps ONE aggregator named exactly `coverage` —
  the name branch protection and release.yml's RELEASE_REQUIRED_CHECKS both
  resolve by exact text — mirroring `perf-guards-shard`/`perf-guards` in
  chdb.yml and `profile-shard`/`profile` in perf-profile.yml. Tells a
  legitimate skip (ordinary PR, no lane ran, nothing to merge) apart from an
  illegitimate one (a heavy run where a lane never ran, or failed, or was
  cancelled by its own timeout — for `coverage-chdb-ratchet`, GitHub Actions
  reports that the moment ANY one of its two matrix legs does), and treats
  `coverage-plan` (the leading job computing RUN_HEAVY) not succeeding as its
  own hard failure regardless of the other facts — otherwise an unset
  RUN_HEAVY output would read identically to an ordinary PR's legitimate
  no-op. It is deliberately blind to `coverage-enrollment`: that verdict is a
  one-line step at the END of the same aggregator job, so it cannot stop the
  merge and upload an unfloored package's author needs
  (tsouza/cerberus#2987). `coverage-aggregate.test.mjs` is the `node --test`
  guard.
  - Env: `PLAN_RESULT` (`needs.coverage-plan.result`), `RUN_HEAVY`
    (`needs.coverage-plan.outputs.run_heavy`), `DEFAULT_RESULT`
    (`needs.coverage-default.result`), `CHDB_RESULT`
    (`needs.coverage-chdb.result`), `CHDB_RATCHET_RESULT`
    (`needs.coverage-chdb-ratchet.result`).
  - Exit: `0` when it is safe to proceed (merge on a heavy run, or report the
    no-op on a non-heavy one), `1` otherwise.
- **`coverage-verdict.mjs`** — `coverage.yml`, the `coverage` aggregator job's
  measurement verdict (tsouza/cerberus#2991). `coverage` is a required context,
  and on an ordinary pull request every job that produces a profile is skipped;
  the aggregator ran anyway — deliberately, so the required context could not go
  missing — and reported plain SUCCESS. A reader of that green tick could not
  tell "the floors were compared and every package cleared them" from "nothing
  was measured", and for four days the second was the truth on every PR while
  main's own heavy run was red. Skipping the lanes is a legitimate latency
  choice; reporting a measurement that did not happen is not. So the aggregator
  now states its verdict — `MEASURED`, `NOT MEASURED`, or a red `BROKEN` — as
  the first block of its step summary and as a `::notice::` / `::warning::` /
  `::error::` annotation on the check itself. The verdict is derived from the
  EVIDENCE, not from the claim: it reads the merged profile and the
  digest-bound `<profile>.lanes.json` record `coverage-summary.mjs` writes
  beside it, and reports `MEASURED` only when that record proves THOSE bytes
  carry the full `default+chdb` lane set — the same "derive it, do not assert
  it" shape tsouza/cerberus#2992 gave the floor-UPDATE path. RUN_HEAVY is then
  cross-checked against that evidence and any disagreement, in either
  direction, is a hard failure rather than a downgrade. Every verdict also
  reports when the trunk was last MEASURED and how many commits have landed
  since, warning past `MAX_UNMEASURED_TRUNK_COMMITS` — the signal that was
  missing while `main` went 90 runs without a successful measurement. That
  lookup is best-effort: no token, no network, or an API error degrades to
  "unavailable", never to a red required context.
  `coverage-verdict.test.mjs` is the `node --test` guard, and it drives all
  four failing branches as well as the two passing ones.
  The trunk lookup is evidence-derived too: a successful trunk run counts as a
  measurement only once it is seen to carry the `coverage-profile` artifact,
  because a `release/*`-headed PR's merge commit produces a push run that
  succeeds having measured nothing (`coverage-run-heavy.mjs`'s redundant case),
  and crediting one would reset the staleness counter on a non-measurement. The
  probe is bounded by `MAX_TRUNK_CANDIDATE_PROBES`. Its evidence check is not a
  second copy of `coverage-summary.mjs`'s: `inspectEvidence` delegates to that
  module's `resolveUpdateLanes`, so the function deciding whether a profile may
  become floors and the one deciding whether it counts as a measurement cannot
  drift apart.
  - Env: `RUN_HEAVY` (`needs.coverage-plan.outputs.run_heavy`, delivered by the
    aggregator's job-level `env:`), `GATE_OUTCOME` (`steps.floor-gate.outcome`;
    empty or unset reads as `skipped`, since a step that reported no outcome did
    not run), `COVERAGE_PROFILE` (default `cover-merged.out`), `EVENT_NAME`,
    `TRUNK_BRANCH` (default `main`), `CURRENT_SHA`, `GITHUB_REPOSITORY`,
    `GITHUB_TOKEN` (`actions: read`), `GITHUB_API_URL`, `GITHUB_STEP_SUMMARY`.
  - Exit: `0` for `MEASURED`-and-clear and for `NOT MEASURED`; `1` for a missed
    floor and for any claim/evidence disagreement. `NOT MEASURED` is a GREEN
    outcome on purpose — the verdict makes the skip legible, it does not turn
    every ordinary pull request into a blocked merge.
- **`coverage-chdb.mjs`** — `just/test.just`'s `coverage-chdb` recipe
  (tsouza/cerberus#3113, following `coverage-merge`'s own #3095/#3091
  extraction). The chdb-tagged coverage lane: the `CHDB_INSTALL_PATH`/
  libchdb.so existence check (graceful skip, not a failure, when absent),
  the `go list`-derived `-coverpkg`, the composite-tag `go test` invocation
  with its streamed `-coverpkg`-echo line filter, the local
  `SKIP_RATCHET_FANOUT` branch into `perf-coverage-fanout.mjs`, and the
  unconditional `COVERAGE_REQUIRE_LANES=default+chdb` fail-closed tail
  (reached whether or not the libchdb.so branch ran). Moving this out of the
  Justfile recipe body required teaching the scanners that used to parse its
  exact bash text to read this file's source instead:
  `test/regression/tagged_test_enrollment_test.go`'s `readCoverageChdbTaggedRun`/
  `taggedCoverageChdbLaneIsFailClosed`, `coverage_recipe_fail_closed_test.go`,
  and `perf-coverage-fanout.test.mjs` (its `mainSweepArgv()`/`CHDB_TAGS`
  imports). `coverage-chdb.test.mjs` is the `node --test` guard, exercising
  the full flow (skip, fail-closed tail, the main sweep, and the real
  fan-out call) against a fake `go` executable — no chDB needed. With
  `COVERAGE_SHARD_INDEX`, the shard's tests are named by one or more `-run`
  selectors (`lib/coverage-partition.mjs` splits a shard's names into runs
  whose selector fits the 64 KiB argument budget). Each selector is one
  `go test` run writing `cover-chdb-run-<shard>-<run>.out`: the first over
  `./...`, as an unsplit shard, and each later one over only the packages
  that own its selector's names. The runs fold into
  `cover-chdb-part-<shard>.out`, and the receipt proves every selected test
  passed exactly once across them.
  - Env: `CHDB_INSTALL_PATH` (required — the recipe always passes it),
    `CERBERUS_RAPID_SEED` (required once the libchdb.so branch runs),
    `SKIP_RATCHET_FANOUT`, `COVERAGE_REQUIRE_LANES`, `COVERAGE_SHARD_INDEX`,
    `GO` (default `go`, test seam).
  - Exit: `0` on a graceful skip or a successful run; `1` on a failed
    `go test`, a failed fan-out, or `COVERAGE_REQUIRE_LANES=default+chdb`
    with no `cover-chdb.out` produced.
- **`perf-coverage-fanout.mjs`** — `coverage-chdb.mjs`'s
  `TestCardinalityRatchet` fan-out (shards 2..`RATCHET_FANOUT` of the corpus
  walk; shard 1 is that script's own main sweep). Two modes: local (no
  `LEG_INDEX`) runs every remaining shard CONCURRENTLY as sibling processes
  on one machine, the same technique `property-fanout.mjs` established for
  the identical timeout shape in `test/property`; CI matrix mode
  (`LEG_INDEX=2|3`, `coverage.yml`'s `coverage-chdb-ratchet` job,
  tsouza/cerberus#2645) runs exactly the one named shard on its OWN runner
  and exits with its code — replacing an earlier design that ran those same
  shards serially, in-process, AFTER `coverage-chdb`'s own main sweep on the
  same runner, which caused two consecutive real job timeouts as the corpus
  grew. `perf-coverage-fanout.test.mjs` is the `node --test` guard.
  - Env: `TAGS`, `COVERPKG` (required both modes), `LEG_INDEX` (CI matrix
    mode only), `GO` (default `go`, test seam).
  - Exit: `0` when every shard this invocation is responsible for passes,
    `1` on a failed shard, an out-of-range `LEG_INDEX`, or missing env.
- **`coverage-merge.mjs`** — `just/test.just`'s `coverage-merge` recipe
  (issue #3095, epic #3091). Merges cover.out (default-tag lane, required)
  with cover-chdb.out (chdb-tagged lane, optional) into cover-merged.out and
  hands off to `coverage-summary.mjs`'s floor gate. Folds any
  `cover-chdb-ratchet-*.out` sibling shard profiles (tsouza/cerberus#2645)
  into cover-chdb.out first — erroring if shards exist with no cover-chdb.out
  to fold into — then folds cover.out + cover-chdb.out together, or copies
  cover.out alone when no chdb-tagged profile was produced, deciding the
  `COVERAGE_LANES` value (`default+chdb` or `default`) it passes to
  `coverage-summary.mjs`. Both folds go through `lib/coverage-fold.mjs`'s
  `foldProfile()`/`writeFoldedProfile()`. Shares `isNonEmptyFile()` (the
  `test -s <file>` check) with `coverage-chdb.mjs` via `lib/gh.mjs`.
  `coverage-merge.test.mjs` is the `node --test` guard, exercising the
  merge/fold mechanics with synthetic profiles (no chDB needed).
  - Env: none of its own; forwards the caller's environment plus a computed
    `COVERAGE_LANES` to the `coverage-summary.mjs` subprocess it spawns.
  - Exit: `1` if cover.out is missing/empty or a ratchet shard has no
    cover-chdb.out to fold into; otherwise `coverage-summary.mjs`'s own exit
    status.
- **`coverage-summary.mjs`** — `coverage.yml`, invoked at the end of the `just
  coverage` recipe rather than as its own workflow step (so a local run gets the
  same verdict CI does). Renders the per-package coverage table into the step
  summary AND holds every package to the floor committed in
  `test/coverage-floor/` (one shard file per package). The floor is what makes the lane a gate: it used
  to print an awk-built table nothing compared against, so coverage could rot
  one package at a time with every run green. The comparison runs in BOTH
  directions — a package below its floor, a package carrying statements with no
  floor, and a floor whose package contributed no statements are all failures,
  because a one-directional check degrades into an allow-list the moment a
  package stops being measured. `just update-coverage-floor` ratchets the ledger
  UP only and refuses to lower an entry, so a coverage drop has to be a
  hand-edited, reviewable line in the diff. `coverage-summary.test.mjs` is the
  `node --test` guard.

  The compare path writes a lane record beside the profile
  (`<profile>.lanes.json`: the `COVERAGE_LANES` value, bound to the SHA-256 of
  the profile's bytes), and the update path refuses to record floors unless that
  record exists, hashes to the profile in hand, and names `default+chdb`. Floors
  measured without the chdb lane under-record every package it reaches, and the
  ratchet never lowers one, so a floor written too low is never corrected. The
  digest is what makes the record evidence about the profile rather than about
  the directory it sits in. That distinction is what the `libchdb.so` test this
  replaces got wrong (tsouza/cerberus#2988): it proved only that the chdb lane
  could have run on this machine.
  - Env: `COVERAGE_PROFILE` (default `cover-merged.out`), `COVERAGE_FLOORS`
    (default `test/coverage-floor`), `COVERAGE_LANES` (`default+chdb` or
    `default`; `just coverage-merge` sets it from whether a non-empty
    `cover-chdb.out` was there to merge, and the compare path stamps it into the
    lane record),
    `COVERAGE_REQUIRE_LANES` (CI sets `default+chdb` so a soft-failing chdb
    install cannot silently downgrade the gate to a skip),
    `COVERAGE_UPDATE_FLOORS=1` (rewrite instead of compare),
    `GITHUB_STEP_SUMMARY`.
  - Exit: `0` when every package clears its floor (or the ledger was
    rewritten), `1` on unreadable input, a lane mismatch, a lane set the update
    path cannot prove is `default+chdb`, or a violation.
- **`coverage-package-floor.mjs`** — `coverage.yml`'s cheap structural gate on
  every PR, in its own `coverage-enrollment` job. Enumerates the default and `chdb,agpl_oracle,chdb_agpl_oracle`
  builds with `go list`, asks `go tool cover` whether each active source file
  carries statements, and requires every statement-carrying package to have a
  positive entry in `test/coverage-floor/`; it also rejects a floor whose
  statement-carrying package vanished. Declaration-only packages need no entry.
  This catches structural drift before merge without running tests or installing
  chDB; the full push/nightly/release lane remains responsible for measured
  coverage. The job it runs in is a LEAF that gates nothing
  (tsouza/cerberus#2987): as a step inside `coverage-plan` its failure skipped
  the measuring lanes, and the ledger it demands is derived from those lanes'
  merged profile, so the gate suppressed its own remedy. The required
  `coverage` context still carries the verdict — the aggregator's last step
  reads `needs.coverage-enrollment.result` — but it lands after the profile is
  uploaded. `coverage-package-floor.test.mjs`
  exercises a hermetic temporary Go module with statement and declaration-only
  packages.
  - Env: `COVERAGE_FLOORS` (default `test/coverage-floor`),
    `COVERAGE_PACKAGE_PATTERN` (default `./...`; test-fixture override).
  - Exit: `0` when every statement-carrying full-lane package has a
    positive floor and every floor names a live package, `1` on
    listing/instrumentation/input failure or structural drift.
- **`coverage-run-heavy.mjs`** — `coverage.yml`, the leading `coverage-plan`
  job's `decide run_heavy` step (split out of the old single `coverage` job
  by tsouza/cerberus#2634's lane sharding, the same way perf-profile.yml's
  `decide-run-heavy` sits ahead of its `profile-shard` matrix). Decides
  whether the `coverage-default` / `coverage-chdb` lane jobs (`just
  coverage-default` + `just coverage-chdb`: the full instrumented test runs +
  chdb install) do real work for this event (tsouza/cerberus#2416, part 2 of
  #2394). `pull_request` / `merge_group` / `schedule` / `workflow_dispatch`
  are unchanged from the old inline GHA expression — delegated to
  `lib/scope-gate.mjs`'s `runsFullLane`, the same helper `mutation.yml` and
  `compose-smoke-scope.mjs` share. A `push` gets an ADDITIONAL check: it
  resolves the PR that produced the pushed commit (`lib/resolve-source-pr.mjs`'s
  exact `merged && merge_commit_sha` match) and skips the heavy run ONLY when
  that PR resolved AND its own head ref started with `release/` — i.e. only
  when the identical tree already ran heavy and posted `coverage`'s
  check-run somewhere `release-preflight.mjs`'s SOURCE-PR CREDIT will find
  it. Every other push (an ordinary-PR merge, an unresolved match, a
  maintenance-line hotfix with no PR at all) still runs heavy — fail-safe by
  construction. `coverage-run-heavy.test.mjs` pins the decision table; it
  runs inside `coverage-plan`'s own always-on "Test coverage gates" step
  (that workflow has a `pull_request:` trigger, unlike release.yml, so it
  needs no separate ci.yml wiring).
  - Modes: `verify` (loads the policy, no network) | `emit` (decide + append
    `run_heavy=true|false` to `GITHUB_OUTPUT`; calls the GitHub API only on a
    `push` event).
  - Env: `MODE` (also argv[2]), `EVENT_NAME`, `HEAD_REF` (pull_request /
    merge_group only), `GITHUB_SHA` / `GITHUB_REPOSITORY` / `GITHUB_TOKEN` /
    `GITHUB_API_URL` (push only), `GITHUB_OUTPUT`.
  - Exit: `0` always in `emit` mode (a resolution failure fails SAFE to
    `run_heavy=true`, logged via `::notice::`, never a hard failure); `1` on an
    unrecognised `MODE`.
- **`property-run-heavy.mjs`** — `property.yml`, the `decide run_heavy` step.
  A straight port of `coverage-run-heavy.mjs`'s #2416 fix to a second lane
  (tsouza/cerberus#2426): skips property.yml's push-to-main run ONLY when it
  is redundant with a resolved, `release/*`-headed source PR that already ran
  the heavy rapid sweep and posted the check-run release-preflight.mjs's
  SOURCE-PR CREDIT will find. Same decision table, same fail-safe default —
  see that module's own header, and `coverage-run-heavy.mjs`'s above, for the
  full rationale. `property-run-heavy.test.mjs` pins the decision table; it
  runs inside `property.yml`'s own always-on "Test property gates" step.
  - Modes: `verify` (loads the policy, no network) | `emit` (decide + append
    `run_heavy=true|false` to `GITHUB_OUTPUT`; calls the GitHub API only on a
    `push` event).
  - Env: `MODE` (also argv[2]), `EVENT_NAME`, `HEAD_REF` (pull_request /
    merge_group only), `GITHUB_SHA` / `GITHUB_REPOSITORY` / `GITHUB_TOKEN` /
    `GITHUB_API_URL` (push only), `GITHUB_OUTPUT`.
  - Exit: `0` always in `emit` mode (a resolution failure fails SAFE to
    `run_heavy=true`, logged via `::notice::`, never a hard failure); `1` on an
    unrecognised `MODE`.
- **`gremlins-threshold.mjs`** — `mutation.yml`, the
  `enforce efficacy threshold` step. Gates on `(killed + runTimedOut) /
  (killed + lived + timedOut + runTimedOut)`, the detection rate over every
  mutant the runner ATTEMPTED to adjudicate, rather than on gremlins' own
  `killed / (killed + lived)`. The two timeout statuses mean opposite
  things: `RUN TIMED OUT` is the test binary's own watchdog firing on a
  clock no compile can spend, so the mutant stopped its suite terminating
  and is a detection (#2944); `TIMED OUT` is the compile+run backstop,
  which cannot say which phase spent it, so it is unadjudicated and moving
  a mutant into it can never raise the score — a starved runner reads as
  red rather than as a flattering green (#2903). The recognised status set
  is CLOSED: an unknown status fails the gate rather than dropping those
  mutants out of both sides of the ratio.
  - Env: `REPORT` (default `gremlins.json`), `THRESHOLD` (a number).
  - Exit: `0` when efficacy is `>=` threshold, `1` when below.
- **`mutation-phases.mjs`** — data, imported by `mutation-matrix.mjs`. The single
  source of truth for the `mutation` lane's phase partition: each entry is one
  gremlins run (`scope` package, optional scope-relative RE2 alternation naming
  either the files the leg owns (`include_files`, used by every curated leg) or
  the files it skips (`exclude_files`, used by the one catch-all leg per scope),
  `workers` cap, `--threshold-efficacy` bar), rendered straight into
  `mutation.yml`'s `strategy.matrix`. It carries the per-leg rationale — the
  logql/traceql OOM splits, the equivalent-mutant analysis behind each bar — that
  used to live in the workflow. Also exports `HARNESS_PATHS`: the paths that
  change the lane itself and therefore force the FULL matrix. That set is
  DERIVED, not listed — `lib/lane-harness.mjs` walks `mutation.yml`'s own `node`
  steps and composite actions into the module graph reachable from them, and
  only the read-only inputs no scan can find (`MUTATION_DATA_PATHS`:
  `.gremlins.yaml`, `go.mod`, `go.sum`) are declared here.
  - Env: none (the phase table is pure data; the harness closure reads the
    workflow and script sources at import time, relative to this module's own
    location rather than to `process.cwd()`).
- **`mutation-cache.mjs`** — `mutation.yml`, the `mutate` legs and the
  `mutation` aggregator. Drives the content-keyed verdict cache of one leg
  (`lib/mutation-cache.mjs` holds the key, entry and provenance rules), by
  mode: `key` (write the leg's `key`), `check` (validate a restored entry
  and verify its producing run, set `hit`), `store` (record provenance, keep a timing-stable verdict, set
  `cacheable`), `mutant-pick` / `mutant-verify` / `mutant-seal` (the
  per-mutant cache: pick a verified entry of this pull request's scope,
  believe the restored directory only when it matches, record the producing
  run), and `aggregate` (every phase has a valid provenance record). Only
  `MUTATION_CACHE=read-write` enables the cache.
  - Env: per mode, listed in the script header.
  - Exit: `0` on success (a cache miss included), `1` on any failure.
  - Tests: `mutation-cache.test.mjs` (run in `ci.yml`).
- **`mutation-matrix.mjs`** — `mutation.yml`, the `select` job. Decides WHICH
  phases run and emits them as the `mutate` `strategy.matrix`. On push /
  schedule / dispatch and on a `release/*` PR it selects every phase; on an
  ordinary PR — and on a merge-queue entry, off its own `base_sha..head_sha` —
  it selects only the legs whose scope the diff touches, applying each leg's
  file pattern to the SCOPE-RELATIVE path exactly as gremlins does.
  A changed path that lies inside a phase scope while claiming no leg is a
  coverage gap and fails the job rather than being dropped. `verify` mode asserts
  the table alone (every scope an existing directory, every pattern legal under
  Go's RE2 — no lookaround, no backreferences — and every `include_files`
  allowlist re-deriving from the real tree, so a name left behind by a deleted or
  renamed file cannot shrink a leg silently); `emit` re-runs verify first, so
  it cannot ship a matrix built from a table that would have failed. `dump`
  validates and then writes the table to stdout as JSON and nothing else —
  that is the stream `test/regression/mutation_leg_partition_test.go` parses to
  assert every mutable file under a mutated package is claimed by exactly one
  leg, an invariant no single leg's regex can express.
  - Env: `MODE` (`emit` | `verify` | `dump`, also argv\[2]; default `verify`),
    `EVENT_NAME`, `HEAD_REF`, `BASE_SHA`, `HEAD_SHA`, `GITHUB_OUTPUT`.
  - Outputs: `matrix` (`{include:[…]}`), `has_phases` (`true` | `false` — the
    aggregator reads it to tell "nothing in scope changed" apart from "the matrix
    did not run").
  - Exit: `0` clean / matrix emitted; `1` on a table violation, a coverage gap,
    or a bad `MODE`.
  - Tests: `node --test .github/scripts/mutation-matrix.test.mjs` (run by the
    `forbid-skip` job).
- **`mutation-run.mjs`** — `mutation.yml`, the `gremlins unleash` step. Owns the
  changed-line/full decision and the argv gremlins actually receives, so a
  missing or malformed report field can never read as a cheap successful
  phase. A non-empty `DIFF_REF` first invokes gremlins' native merge-base
  `--diff` filter; if that report executed zero mutants (a comment-only or
  otherwise mutation-free edit), it deletes the report and reruns the phase in
  full rather than letting a hollow incremental run report green. Also derives
  the per-mutant budget by MEASURING this leg's own recompile+link+run cycle on
  this runner — it edits a byte of the scope's largest production file, times
  the scope's tests as gremlins runs them for a mutant, restores the file, and
  scales the result by the concurrent-mutant count and a named headroom. The
  flat budget it replaced bounded a `go test` child that is 80-98%
  COMPILATION, so a contended runner starved ordinary mutants into `TIMED OUT`
  (#2903). The measured cycle is passed as BOTH of the fork's bounds — the
  `--timeout-max` run leash and the `--compile-allowance` the compile is charged
  to — because the probe cannot separate the run from the compile inside it and
  the cycle is an upper bound on each (#2910). Their sum is the deadline
  gremlins gives up at, which is what the memory guard's hold is sized from.
  - Env: `SCOPE`, `REPORT`, `MUTANT_TIMEOUT_MIN`, `MUTANT_TIMEOUT_MAX`
    (required); `WORKERS`, `EXCLUDE_FILES`, `DIFF_REF` (optional).
    `MUTANT_TIMEOUT_MIN` is the floor the measurement may raise but never
    lower, so an unmeasurable cycle leaves the lane where it was;
    `MUTANT_TIMEOUT_MAX` is the ceiling, so one pathological measurement
    cannot spend the job's whole wall clock on hung mutants.
  - Exit: `0` when the final report executed at least one mutant; `1` on a bad
    env value, a pre-existing report at `REPORT`, a gremlins invocation
    failure, or zero mutants surviving the full fallback.
  - Tests: `node --test .github/scripts/mutation-run.test.mjs` (run by the
    `forbid-skip` job).
- **`release-tag.mjs`** — `release.yml`, the `goreleaser` job's `Create +
  push v<appVersion> tag at merge commit` step. Creates the annotated release
  tag at `GITHUB_SHA` and pushes it; a re-run that finds the tag already at
  that commit is a no-op, and a tag at a DIFFERENT commit is a hard error (a
  moved release tag is never correct). Invoked only from release.yml — never
  from a Justfile recipe, because release-version-gate.mjs reads an existing
  tag as "already released" (`TestNoJustfileRecipePushesAReleaseTag`).
  - Env: `TAG`, `GITHUB_SHA` (required); `REMOTE` (default `origin`).
  - Exit: `0` when the tag exists at `GITHUB_SHA`; `1` otherwise.
  - Tests: `release-tag.test.mjs` (run in `ci.yml`, against a throwaway
    repository with a bare remote).
- **`release-is-latest.mjs`** — `release.yml`, the `goreleaser` job's
  `Compute RELEASE_IS_LATEST` step. Whether the tag being released is the
  highest STABLE `vX.Y.Z` (prereleases never count): the one signal that
  decides the rolling `:latest` images, the Homebrew cask and the GitHub
  `Latest` pointer, so a stable backport cut after a newer minor takes none
  of them. Writes `RELEASE_IS_LATEST` to `$GITHUB_ENV` and `is_latest` to
  `$GITHUB_OUTPUT`; replaced an inline `git tag -l | awk | sed | sort -V`
  pipeline.
  - Env: `TAG` (required); reads the checkout's tags (`fetch-depth: 0`).
  - Exit: `0`; `1` on a missing `TAG`.
  - Tests: `release-is-latest.test.mjs` (run in `ci.yml`).
- **`go-mod-tidy-check.mjs`** — `ci.yml`, the `check-build` job's `go.mod is
  tidy` step. Runs `go mod tidy` in every module (the root and the nested
  `test/oracle`, which drifts the same way) and fails with the diff when
  go.mod / go.sum changed — goreleaser's `before` hook tidies on every
  release, so an untidy module means the release mutates the tree it cuts
  from. Replaced an inline loop plus diff branch. Each tidy runs through
  `go-module-fetch.mjs`'s `runWithRetry`: tidy resolves `all`, tests of
  dependencies included, which the warm step does not fetch, so a transient
  module-proxy fault is retried; any other failure stops on the first attempt.
  - Env: `MODULES` (optional; default `. test/oracle`; `rust.yml`
    passes `test/xcerb`).
  - Exit: `0` when tidy changed nothing; `1` with the diff otherwise.
  - Tests: `go-mod-tidy-check.test.mjs` (run in `ci.yml`, with a stub `go` and
    a scripted one for the retry).
- **`gh-run-download.mjs`** — every workflow step that downloads its own run's
  artifacts (`e2e.yml`'s compose and k3d crawl slices, `update-golden.yml`'s
  golden and cardinality patches, `post-merge-drift.yml`'s cardinality patches).
  Runs `gh run download <args>` under `lib/registry.mjs`'s `retryCommand`: a
  502/503/504 from the artifact store (for example `HTTP 503: 503 Egress is
  over the account limit.`) is retried with a linear backoff, while a 4xx or a
  pattern no artifact matches fails on the first attempt. `gh run download`
  refuses to extract over a file an earlier attempt wrote, so each retry first
  removes the destination; `--dir` is required and must not exist beforehand,
  so the script only ever removes what it created.
  - Args: the `gh run download` arguments, `--dir` included.
  - Env: `GH_DOWNLOAD_BACKOFF_STEP_SECONDS` (optional; default `10`).
  - Exit: `gh run download`'s status; `1` when `--dir` is missing or exists.
  - Tests: `gh-run-download.test.mjs` (run in `ci.yml`).
- **`setup-k3d.mjs`** — the `./.github/actions/setup-k3d` composite every
  k3d-backed `e2e.yml` job installs k3d through. Downloads the pinned release
  binary with curl under `lib/registry.mjs`'s `retryCommand`: a 502/503/504 or a
  transport fault is retried with a linear backoff, any other HTTP answer fails
  on the first attempt. The bytes are compared with the pinned SHA-256 before
  they are installed, and a mismatch is never retried. `k3dVersion` and
  `k3dSha256` in this file are the only k3d pin; take the checksum for a bump
  from the release's `checksums.txt`.
  - Env: `K3D_INSTALL_DIR` (required).
  - Exit: `0` with a verified `$K3D_INSTALL_DIR/k3d`; `1` with an `::error::`
    naming the cause and nothing installed.
  - Tests: `setup-k3d.test.mjs` (run in `ci.yml`, real curl against a local
    server).
- **`piped-download.test.mjs`** — run in `ci.yml`. Fails when a workflow,
  composite action, just recipe, `lefthook.yml`, shell script or Dockerfile
  feeds a `curl` / `wget` download straight into a shell. Download to a file,
  verify it, then run it.
- **`release-version-gate.mjs`** — `release.yml`, the `gate` job (app side).
  The publish-on-merge pipeline ships when a validated `release/*` PR is MERGED
  to main (not on a raw pushed tag — that trigger is retired). On the resulting
  push to main this gate decides whether the APP needs a release: it parses
  Chart.yaml's `appVersion:` and sets `publish=true` ONLY when no `v<appVersion>`
  git tag exists yet (a genuinely new app version), else `publish=false` (the
  no-op case an ordinary code/docs merge hits). The app's release identity IS
  the `vX.Y.Z` git tag — goreleaser derives `{{ .Version }}` from it and the
  immutable GitHub release is keyed on it — so "already released" == "the tag
  exists" (`git tag -l v*`). This is the app-side twin of `chart-publish.mjs`'s
  `version-gate` (which gates the chart on its own `version:` line vs the OCI
  registry); together they make a merge that bumped neither line a complete
  no-op. Pure exported `parseAppVersion(chartYaml)` + `decide(appVersion,
  existingTags)` (no I/O, no `process.exit`) + a `--self-test` the workflow runs
  before the gate. A prerelease appVersion (e.g. `1.5.0-rc.1`) is gated on the
  exact `v1.5.0-rc.1` tag, never masked by a stable `v1.5.0`. Because the gate is
  tag-ABSENT and not newest-wins, a MAINTENANCE-line hotfix (`v1.4.1` cut off
  `release/1.4.x` while `v1.5.0` is already the latest tag) still publishes — its
  `v1.4.1` tag simply doesn't exist yet.
  - Env: `CHART_DIR` (default `deploy/helm/cerberus`), `GITHUB_OUTPUT`
    (runner-provided; sets `publish` / `version` / `tag`); argv `app-version-gate`
    (or no argument) runs the gate, `--self-test` runs the assertion suite.
  - Exit: `0` after writing the outputs (or a green self-test), `1` on a
    missing/malformed `appVersion`, a `git tag` failure, or a bad subcommand.
- **`resolve-release-trigger.mjs`** — `prepare-release.yml`, the `resolve
    trigger` step. Normalises the workflow's two entrypoints — a manual
    `workflow_dispatch` and an `issues: labeled` event — into the
    `version`/`bump`/`chart_bump` outputs the `stage release files` step
    (`prepare-release.mjs`) consumes. On dispatch it passes the three inputs
    through verbatim; on a label it parses `github.event.label.name`:
    `release:patch|minor|major` -> `bump=<that>`, `chart_bump=patch`;
    `release:<semver>` (e.g. `release:1.4.2`) -> `version=<semver>` (v-prefix
    stripped), `chart_bump=patch`; anything else under `release:` is an error.
    `prepare-release.mjs` still owns the value semantics (explicit VERSION
    overrides BUMP, BUMP=none is its no-op placeholder); this resolver only
    decides which event shape supplied them. Pure exported `resolve(env)` + a
    `--self-test` the workflow runs before it stages anything.
  - Env: `EVENT_NAME` (`workflow_dispatch` | `issues`); dispatch path reads
    `VERSION` / `BUMP` / `CHART_BUMP`; issues path reads `LABEL_NAME`;
    `GITHUB_OUTPUT` (runner-provided; sets `version` / `bump` / `chart_bump`).
  - Exit: `0` after writing the outputs (or a green self-test), `1` on an
    unrecognised `release:` label or an unsupported event.
- **`prepare-release.mjs`** — `prepare-release.yml`, the release-staging
    workflow (`workflow_dispatch` or an `issues: labeled` `release:*` trigger;
    see `resolve-release-trigger.mjs`); also `just release-prep` /
    `just release-prep-backport` (`just/release.just`), the same staging logic
    run for a controlled local cut. Bumps the chart `version:` + `appVersion:`,
    the image tag, and the Artifact Hub `changes` annotation, and rewrites the
    CHANGELOG `[Unreleased]` section into a dated `## [vX.Y.Z]` one — deriving
    the change summary and the PR body from the conventional commits since the
    last `v*` tag. The commit history is the single source of truth: the
    generated section is always what lands and any stale `[Unreleased]` content
    is discarded (maintainers enrich the prose by editing the opened PR, not by
    hand-staging `[Unreleased]`). Pure exported helpers (`bumpSemver`,
    `parseCommits`, `renderChangelogSection`, `renderAhChanges`, `editChart`,
    `editChangelog`, `releaseBranchName`, `releaseCommitMessage`,
    `isMaintenanceBranch`) + a `--self-test` flag the workflow runs before it
    edits anything.
    `RENDER_HELM_DOCS=1` and `REQUIRE_MAINTENANCE_BRANCH=1` are the two Justfile
    recipes' own logic folded in here (CLAUDE.md invariant 15, issue #3100,
    epic #3091): the `awk '/^version:/{print $2; exit}'` chart-version read and
    the `docker run … jnorwood/helm-docs …` README regeneration were duplicated
    verbatim across both recipe bodies, and this file already computes
    `chartVersion` in-process — re-reading it from the file it had just written
    was pure duplication, not merely duplicated text. `RENDER_HELM_DOCS=1`
    calls `renderHelmDocs()` from `./lib/helm-docs.mjs` — split out of this
    file rather than kept inline, so `verify-changelog-fresh.mjs` (which
    imports this file's changelog helpers only) is not read as an
    image-acquiring script by `assert-image-jobs-authenticate.mjs`, which
    follows every relative import a module has, transitively. `renderHelmDocs`
    acquires the pinned `jnorwood/helm-docs:v1.14.2` image through
    `pullImageWithRetry` (`./lib/registry.mjs`) before running it, the same
    transport-retry / rate-limit-fails-fast policy every other docker-driving
    script in this directory uses (issue #1562); `prepare-release.yml`'s
    `prepare` job logs in to ghcr.io + Docker Hub ahead of it (folding in the
    workflow's own separate `uses: docker://jnorwood/helm-docs:…` step, which
    ran this same regeneration unauthenticated). `release-prep-backport`'s
    branch-detection guard (a shell `case "$(git rev-parse --abbrev-ref HEAD)"
    in release/*.x) …esac`) moves the same way, checked BEFORE any file is
    touched. `release_branch` / `commit_message` are additionally emitted so
    neither recipe re-derives the staging branch name or the commit/PR-title
    string (the two were always the identical literal) by hand.
  - Env: `VERSION` (explicit target appVersion; overrides `BUMP`), `BUMP`
    (`patch`|`minor`|`major`, or the workflow's `none` placeholder),
    `CHART_BUMP` (default `patch`), `PR_BODY_FILE` (default `release-pr-body.md`),
    `RENDER_HELM_DOCS` (`1` to regenerate the chart README after the Chart.yaml
    edit; default: skip — the workflow instead runs its own `helm-docs`
    Actions step), `REQUIRE_MAINTENANCE_BRANCH` (`1` to fail before touching
    any file unless HEAD is on a `release/*.x` branch; default: no check),
    `GITHUB_OUTPUT` (runner-provided / a local temp file; sets `new_version` /
    `chart_version` / `release_branch` / `commit_message`).
  - Exit: `0` after staging the files (or a green self-test), `1` on a bad /
    missing version input, a malformed Chart.yaml / CHANGELOG, a failed
    `REQUIRE_MAINTENANCE_BRANCH` check, or a failed helm-docs acquisition/run.
- **`chart-publish.mjs`** — `release.yml`, the `chart-release` job. Three
  subcommands (argv[2]): `version-gate` compares the local Chart.yaml
  `version:` against the latest chart tag in the OCI registry and sets the
  `publish=true|false` + `version` step outputs (an app-only `v*` tag must NOT
  republish an unchanged chart); `push` runs `helm push` and parses the pushed
  `sha256:` digest out of helm's output into the `digest` + `ref` step outputs
  for the downstream cosign-sign / attest steps; `ah-metadata` idempotently
  pushes `artifacthub-repo.yml` as the special Artifact Hub OCI artifact via
  `oras`. The `version-gate` is ABSENCE-keyed, not newest-wins: it publishes iff
  this exact chart version is not already in the registry, so a MAINTENANCE-line
  chart hotfix whose version is OLDER than the latest published chart still
  publishes. Pure exported `notFoundError(stderr)` + `decideFromProbe({status,
  stderr})` (classify probe → `{publish}` | `{error}`, no I/O) + a `--self-test`
  the `gate` job runs before deciding.
  - Env: `CHART_DIR` (default `deploy/helm/cerberus`), `OCI_REPO` (default
    `oci://ghcr.io/tsouza/cerberus/charts`), `CHART_NAME` (default `cerberus`),
    `CHART_TGZ` (push only), `GITHUB_OUTPUT` (runner-provided); argv `--self-test`
    runs the assertion suite.
  - Exit: `0` on success (gate sets `publish` either way, or a green self-test);
    `1` on a parse failure / `helm push` / `oras push` error, or when the
    version-gate cannot definitively determine existence (fails closed, with one
    `::error::`).
- **`fork-monitor-health.mjs`** — `fork-tag-drift.yml`, the last step of the
  daily `drift` job. Fails when `tsouza/cerberus-forks-monitor` has stopped
  cutting fork tags: its `daily.yml` is not `active`, its last successful run
  is older than `MONITOR_STALENESS_DAYS` (3), or the newest upstream Prometheus
  release is older than that bound and `tsouza/prometheus` has no
  `v0.(100*MAJOR+MINOR).PATCH-cerberus-parser` tag for it.
  - Env: `GH_TOKEN`, `FORK_HOST` (default `https://github.com`). Suite:
    `fork-monitor-health.test.mjs`.
  - Exit: `0` when the chain is alive; `1` on any of the three conditions or a
    failed gh / git call.
- **`fork-tag-drift.mjs`** — `fork-tag-drift.yml`, the daily `drift` job.
  Reads every tracked go.mod's `tsouza/*` fork `replace` lines, lists each
  fork's `-cerberus-*` tags with `git ls-remote`, and picks the newest version
  tagged for every replaced submodule. A newer tag on a replace-only fork is
  pushed to `deps/fork-tag/<fork>` (every go.mod rewritten, each module
  re-tidied) and opened as one pull request; a branch that already pins the tag
  is left alone. A fork whose tag core equals its `require` (prometheus) gets
  one issue instead, since its move also moves the require and the reference
  image.
  - Env: `GITHUB_REPOSITORY`, `GH_TOKEN` (RELEASE_PAT, so the pull request runs
    its checks), `BASE_BRANCH` (default `main`), `DRY_RUN=1` (report only),
    `FORK_HOST` (default `https://github.com`). Suite:
    `fork-tag-drift.test.mjs`.
  - Exit: `0` when the plan was carried out or empty; `1` when a git, go or gh
    step failed, or a required env var is missing.
- **`release-gate-drift.mjs`** — `release-gate-drift.yml`, the weekly `drift`
  job. Rot detector for the EXPECTED set `release-preflight.mjs` gates on. Reads
  `RELEASE_REQUIRED_CHECKS` + `RELEASE_INFORMATIONAL_CHECKS` out of release.yml
  itself (one copy of the data, one parser; an empty parse throws rather than
  comparing against nothing) plus the registry-derived de-gate set
  (`registryInformationalMatchers`, the same one the preflight applies) and
  checks two directions the preflight structurally cannot see from the inside.
  PROTECTION DRIFT: a live required context in neither list, whose registry lane
  is release-required, is a lane every PR must pass and the release does not
  wait for — the dangerous direction, and invisible to an allow-list of names to
  wait for.
  LANE DRIFT: a required name that posted no check-run anywhere in the scanned
  commit window no longer matches a lane, so the next release waits out its full
  window and aborts mid-publish. The window spans many commits because a single
  commit's check-runs are a subset of the lane inventory (a docs-only push skips
  `check`); absent from every commit means dead, not skipped. It also spans every
  PAGE of each commit's check-runs — a busy `main` commit carries ~150 across
  ~26 check suites, and a first-page-only read reported the healthy
  `forbid-deferral` lane as dead. PIN DRIFT: set equality between the live
  contexts and `branchProtectionContexts`, the repo's own pin of them in
  `test/regression/release_required_checks_test.go`. Every in-tree gate reasons
  off that pin because a Go test does not reach the network, so a
  pinned-but-unenforced context is a lane that posts green on every PR while
  contributing nothing to the merge decision — and nothing else in the tree can
  tell.
  The live set is read from `GET /repos/{owner}/{repo}/rules/branches/{branch}`,
  the RULESET API: this repository's legacy branch-protection object was replaced
  by a ruleset and deleted, so `branches/{branch}/protection` answers `404`. That
  endpoint returns the flattened rules in force, each tagged with the
  `ruleset_id` that contributed it, and more than one ruleset can match a branch
  (a second one governs `refs/heads/release/*.x`) — so the governing set is the
  UNION across every `required_status_checks` rule, and rule types the script
  does not model (`deletion`, `non_fast_forward`, `pull_request`, `merge_queue`)
  are ignored by type rather than by position. It needs no elevated credential:
  the read is served to `${{ github.token }}`, so the lane depends on NO secret.
  It used to depend on a `BRANCH_PROTECTION_TOKEN` that was never provisioned,
  which left the pin comparison without a single verdict from 2026-08-04 to
  2026-09-01; `TestReleaseGateDriftDetectorRunsLiveAndNotSelfTestOnly` now
  rejects any secret reference or `if:` guard in the workflow for that reason.
  Pure exported `parseBlockScalar` / `parseCheckLists` / `parsePinnedContexts` /
  `protectionDrift` / `laneDrift` / `pinnedProtectionDrift` / `describeRulesets`
  / `rulesetContexts` / `apiPaged` / `readRequiredContexts` plus a `--self-test`
  the job runs first, and `ci.yml` runs on every PR. The self-test pins a
  RECORDED rules-endpoint response so a further shape change fails a test rather
  than a Monday cron nobody reads, and rejects a missing token, HTTP 403, a
  non-list payload, a branch with no `required_status_checks` rule, malformed
  parameters, a non-string context and a zero-context rule rather than treating
  any of them as a clean empty set.
  - Env: `GITHUB_TOKEN` (the only credential — least-privilege workflow token,
    used for the ruleset read as well as the commit/check/status reads),
    `GITHUB_REPOSITORY`, `GITHUB_API_URL` (default
    `https://api.github.com`), `DRIFT_BRANCH` (default `main`), `DRIFT_HISTORY`
    (default 20 commits), `RELEASE_WORKFLOW` (default
    `.github/workflows/release.yml`), `PROTECTION_PIN_FILE` (default
    `test/regression/release_required_checks_test.go`).
  - Exit: `0` when all three directions are clean; `1` on any drift, an API read
    failure, an unparseable release.yml, or the rules endpoint reporting no
    `required_status_checks` rule or zero contexts (fails closed — an unreadable
    live set is not a clean bill of health).
- **`release-preflight.mjs`** — `release.yml`, the `preflight` job. The
  green-check guard for BOTH release paths, gated on the publish decision rather
  than on the branch: it runs whenever `app_publish` or `chart_publish` is true,
  in `mainline` mode on `main` and in `maintenance` mode on a
  `release/<major>.<minor>.x` push. Before the publish jobs run it reads the
  pushed commit's check-runs + legacy statuses via the GitHub API and FAILS the
  release unless every check it gates is settled green (success / skipped /
  neutral). Branch protection is not sufficient on either path: it can only
  cover lanes eligible to BE a branch-protection check, and the heavyweight
  push/schedule-only lanes (`migration-e2e`) are not.
  **ABSENCE IS A FAILURE.** The gate is not derived from what the API returned —
  `RELEASE_REQUIRED_CHECKS` is an EXPECTED SET, and a required lane that posted
  no check-run on the commit is a blocking problem, not a silence. Three
  degradations are themselves blocking problems: an EMPTY required set (the gate
  would collapse back into an observational deny-list), a required name also
  listed in `RELEASE_SELF_JOBS`, and a required name swallowed by a
  `RELEASE_INFORMATIONAL_CHECKS` prefix. Because `release.yml` fires on the SAME
  push as the CI workflows, the driver first WAITS — polling the commit's
  check-SUITES (`allSuitesSettled`) until every suite except this release run's
  own (resolved via `GITHUB_RUN_ID` -> `check_suite_id`) is `completed`, AND
  polling `requiredChecksPending` until every required lane is present and
  completed, so a lane that never starts times out loudly instead of reading as
  settled. The wait is bounded (`releaseWaitMinutes` / `pollIntervalMs` ~30 s);
  on timeout it ABORTS naming the missing lanes and the still-running suites
  (fail-safe — never publish on an incomplete state). The release run's own jobs
  (`gate` / `preflight` / `goreleaser` / `release-artifact-migration` /
  `publish` / `brew-smoke` / `chart-release`) are excluded via
  `RELEASE_SELF_JOBS`, along with their reusable-workflow children (`<self-job>
  / <child>`, split on `REUSABLE_JOB_SEPARATOR`) — gating on in-flight self-jobs
  would deadlock. Latest-per-name dedup means a green re-run supersedes an
  earlier red. The branch-tip rule is `maintenance`-only: `main` legitimately
  moves while a release waits on CI. The publish jobs guard
  `needs.preflight.result == 'success'` with no `|| skipped` disjunction, since
  the preflight now fires on every publishing run. It ALSO enforces
  the **release support-window / EOL policy** (`SUPPORTED_MINOR_LINES = 1`): the
  pushed line must be the current minor line — no prior minor is supported;
  a push to a line 1+ minor(s) behind the current minor (derived from the stable
  `v*` tag set, listed via the API so no fetch-depth is needed) is REFUSED
  before any artifact publishes, independent of how green the commit is. See
  `docs/operations.md` "Release support window / EOL policy". The SAME module
  also drives the **active** half of the EOL policy via the `eol-retire-line`
  command (the `eol-retire` job in `release.yml`): post-publish, it computes the
  line that just fell out of the window with `retireLineForPublish` (the same
  `SUPPORTED_MINOR_LINES` math — publishing `1.6.0` retires `release/1.5.x`) and
  DELETES that `release/X.W.x` branch via the Git refs API iff it exists.
  Conservative + fail-open: it retires at most one line, only on a minor open
  (`X.Y.0`, `Y>0`) — patches / major bumps / backports / prereleases retire
  nothing — deletes only a provably out-of-window branch that exists (idempotent
  on a 404) with a `supportWindowProblem` cross-check, and ANY deletion failure
  logs `::error::` and still exits 0 (the release already published). Pure
  exported `MAINTENANCE_BRANCH_RE` + `currentMinor(tags)` +
  `supportWindowProblem({branch, tags, windowSize})` +
  `retireLineForPublish({version, tags, windowSize})` + `evaluate({branchHead,
  pushedSha, checkRuns, statuses, selfJobs, branchLabel, tags, informational,
  required, mode})` + `requiredChecksPending(checkRuns, required)` (no network,
  no `process.exit`) + a `--self-test`. `release-preflight.test.mjs` is the
  `node --test` sibling wired into the required `lint` lane — `release.yml` has
  no `pull_request:` trigger, so without it every edit to the gate would be
  unverified until a release is cut. Its headline case is an absent required
  lane blocking the publish, paired with the negative control that the same
  world is green once the name leaves `required`.
  - Env (preflight, default command): `GITHUB_TOKEN` (checks:read +
    statuses:read + contents:read), `GITHUB_REPOSITORY`, `GITHUB_SHA` (pushed
    commit), `GITHUB_REF_NAME` (`main` -> `mainline` mode,
    `release/<major>.<minor>.x` -> `maintenance` mode), `GITHUB_API_URL`
    (default `https://api.github.com`), `RELEASE_SELF_JOBS` (newline-separated
    self-job names to exclude), `RELEASE_REQUIRED_CHECKS` (newline-separated
    EXPECTED set — every name must have posted a green check-run; empty is a
    hard failure), `RELEASE_INFORMATIONAL_CHECKS` (newline-separated name
    PREFIXES to observe but not gate on — only for check-runs that are not a
    registry lane's context; every lane whose `release_posture` in
    `.github/ci-lanes.json` is not `required` is de-gated by that declaration,
    via `registryInformationalMatchers`, and `CI_LANE_REGISTRY` overrides the
    registry path). All three lists are split on the NEWLINE
    and only the newline: check-run names are job display names that may
    contain commas — `property (PromQL + LogQL + TraceQL, rapid N=500)` is a
    branch-protection required context — so a comma-separated value yields
    names no lane can ever post, and the preflight waits out its whole window
    and aborts the release. `release.yml` declares all three as YAML block
    scalars, one name per line.
  - Env (`eol-retire-line` command): `GITHUB_TOKEN` (contents:write — the
    workflow passes `RELEASE_PAT || github.token`), `GITHUB_REPOSITORY`,
    `RELEASE_APP_VERSION` (the just-published `X.Y.Z`), `GITHUB_API_URL`.
  - Args: argv `--self-test` runs the assertion suite; `eol-retire-line` runs
    the active-EOL retirement; no command runs the preflight gate.
  - Exit (preflight): `0` when every required lane ran green and all other gated
    checks are green (plus, in `maintenance` mode, the line is in-window and the
    commit is the branch tip) — or a green self-test; `1` on a required lane
    that never ran, an empty / self-colliding / informational-swallowed required
    set, any red/running gated check, an end-of-life line, a non-tip /
    unresolved commit, or a missing required env var.
  - Exit (`eol-retire-line`): `0` always (fail-open — a retirement failure must
    never fail an already-published release); `1` only on a gross wiring error
    (missing repo/token) before any publish-affecting work.
- **`release-source-pr-dashboard-gate.mjs`** — `release.yml`, the `preflight`
  job, one step after `release-preflight.mjs`. Closes tsouza/cerberus#2361:
  `dashboard`'s crawl leg (the ~50min k3d Grafana BFS) is dispatched by
  `dashboard-matrix.mjs`'s `INCLUDE_CRAWL` only for a `release/*`-headed
  `pull_request`, `schedule`, or manual dispatch — never for a `push` — so the
  push-triggered `dashboard` check-run `release-preflight.mjs` reads on the
  merge commit is a smoke-only verdict with zero crawl-coverage evidence for
  that commit, even when it reports `success`. `dashboard` is also not a
  native branch-protection required context on `main` (a deliberate trade —
  see `e2e.yml`'s header), so GitHub's auto-merge never waited for it either:
  PR #2360 auto-merged to `main` with its own `dashboard` / crawl result
  FAILURE and nothing before this step would have refused it. Given the merge
  commit, this resolves the release-staging PR GitHub associates with it
  (`GET /commits/{sha}/pulls`, filtered to a `release/`-headed `head.ref` —
  the same signal `dashboard-matrix.mjs` / `e2e.yml`'s `dashboard-setup`
  already condition the crawl leg on) and re-reads THAT PR's own `dashboard`
  check-run on its own head commit — the one run that ever actually exercised
  the crawl leg — instead of trusting the push run's smoke-only proxy. A
  commit with no associated `release/`-headed PR (an ordinary merge, or a
  maintenance-line hotfix pushed with no PR at all) is a clean no-op: nothing
  extra to re-validate, and `release-preflight.mjs`'s existing
  `RELEASE_REQUIRED_CHECKS` read already covers whatever ran on it. **ABSENCE
  IS A FAILURE**, the same posture as `release-preflight.mjs`: a release PR
  whose own head commit never posted a `dashboard` check-run at all (e.g.
  merged before the k3d lane finished) blocks exactly like a red one.
  Pure exported `isReleaseStagingPR(pr)` + `releaseStagingSourcePRs(pulls)` +
  `latestDashboardCheckRun(checkRuns)` + `sourcePRDashboardProblem({pr,
  checkRuns})` + `evaluateSourcePRs({pulls, checkRunsByPR})` (no network, no
  `process.exit`) + a `--self-test`.
  `release-source-pr-dashboard-gate.test.mjs` is the `node --test` sibling
  wired into the required `lint` lane — `release.yml` has no `pull_request:`
  trigger, so without it every edit here would be unverified until a release
  is cut. Its headline case is the exact #2361 incident shape: a release-
  staging PR whose own `dashboard` check-run is FAILURE blocks the publish.
  - Env: `GITHUB_TOKEN` (`pull-requests:read` + `checks:read`),
    `GITHUB_REPOSITORY`, `GITHUB_SHA` (the pushed merge commit),
    `GITHUB_API_URL` (default `https://api.github.com`).
  - Args: argv `--self-test` runs the assertion suite; no command re-validates
    the merge commit's release-staging source PR(s).
  - Exit: `0` when no `release/`-headed source PR is associated with the
    commit, or every one found has a completed, successful `dashboard`
    check-run on its own head commit — or a green self-test; `1` on any
    absent / still-running / non-`success` `dashboard` result on a source
    PR's own head commit, or a missing required env var.
- **`maintenance-changelog-sync.mjs`** — `release.yml`, the
  `maintenance-changelog-sync` job, after a successful publish from a
  `release/X.Y.x` branch. Extracts the published tag's `CHANGELOG.md` section
  from the release checkout, switches to `origin/main` on
  `chore/changelog-<version>`, inserts the section after `[Unreleased]`
  (a no-op when an identical section exists; an error when a conflicting one
  does), pushes with `--force-with-lease`, and opens a pull request to `main`
  when none is open. Never pushes to `main`.
  - Env: `RELEASE_TAG` (`vX.Y.Z`), `RELEASE_BRANCH` (`release/X.Y.x`),
    `GITHUB_REPOSITORY`, `GH_TOKEN`.
  - Exit: non-zero on invalid inputs or any failed git / `gh` step.
  - Tests: `maintenance-changelog-sync.test.mjs` (run in `ci.yml`).
- **`brew-smoke.mjs`** — `release.yml`, the `brew-smoke` job (post-`publish`),
  and `brew-verify.yml`, which re-runs the identical assertions on demand or
  weekly against an ALREADY-published version (the release-run job cannot be
  replayed with a fix, since `rerun-failed-jobs` restores the workflow as it
  was at the release commit). Both jobs run a `macos-latest` + `ubuntu-latest`
  matrix, so `brew install` is exercised under Linuxbrew as well as on a Mac —
  cerberus is a Linux-first server binary, and a cask broken for Linux is
  indistinguishable from a healthy one when only macOS installs it. The Ubuntu
  image ships Homebrew under `/home/linuxbrew` but leaves it off `PATH`; one
  Linux-only step adds it.
  Proves the Homebrew tap actually serves the version that just shipped. Reads
  `Casks/cerberus.rb` from `tsouza/homebrew-tap` through the API FIRST: that
  is the anti-vacuous check, because a deleted `homebrew_casks:` block or an expired
  `HOMEBREW_TAP_GITHUB_TOKEN` leaves a STALE cask that a warm `brew install`
  would install happily. Then it branches EXPLICITLY on the release kind rather
  than skipping: a stable `X.Y.Z` on the newest release line requires the
  cask to declare exactly that version, then installs it and asserts the
  binary lands under `brew --prefix`,
  that `cerberus --version` EQUALS the bare release version (string equality, so
  an off-by-`v` or a stale ldflag cannot pass a substring test), and that two
  OFFLINE payload verbs work — `migrate schema` (emits `CREATE` DDL) and
  `config-docs -check` against `REPO_ROOT`'s `docs/configuration.md`. The other
  two release shapes take negative branches, because `.goreleaser.yml`'s
  `skip_upload` template keeps both out of the tap: an `rc.*` must NOT have
  written a cask, and a release that is not the highest stable tag (a
  maintenance backport) must have left a STRICTLY NEWER cask in place — the
  regression that let v1.12.1, cut after v1.13.0, downgrade every
  `brew install`. `migrate gate` / `migrate verify` are deliberately unused —
  they exit non-zero on a legitimate no-go, so they cannot distinguish a broken
  binary from a correct verdict. On EVERY branch — including the two that
  install nothing — the cask source is also checked for cross-platform shape:
  all four `darwin_amd64` / `darwin_arm64` / `linux_amd64` / `linux_arm64`
  artefacts present, and no macOS-only artifact stanza (`app`, `pkg`,
  `installer`, …), which is the sole condition Homebrew's Linux cask installer
  refuses on. Whatever cask the tap holds is what every `brew install` gets, so
  a Linux-broken cask is broken today regardless of which release was allowed
  to write it. Pure exports `isStableRelease(version)`,
  `caskVersion(rbSource)` (declaration, then archive-name fallback, then
  THROWS — an unparseable cask never degrades into a pass),
  `caskPortabilityProblems(rbSource)`,
  `formulaShadowProblems(tapPaths)` / `tapShadowingFormulaPaths(tapPaths)` — the
  tap must not still serve the `Formula/cerberus.rb` it held before
  `.goreleaser.yml` moved off `brews:`, because Homebrew resolves a bare
  `tsouza/tap/cerberus` to the FORMULA when a tap holds both, and goreleaser
  deletes nothing it did not write; the whole tap listing is matched against
  every root Homebrew loads formulae from, so a sharded or relocated formula
  cannot slip past — `installedArtifactProblems(caskList, formulaList)` — which
  of the two the bare install actually resolved to, read off
  `brew list --{cask,formula} --versions`, via the shared
  `brewListNames(out)` —
  `compareVersions(a, b)` and `verdict({version, caskSource, isLatest})`,
  covered by `brew-smoke.test.mjs` on the required `lint` lane and as the job's
  own first step.
  - Env: `RELEASE_VERSION` (the BARE `X.Y.Z[-rc.N]`, i.e.
    `needs.gate.outputs.app_version`, never the `v`-prefixed tag),
    `RELEASE_IS_LATEST` (`"true"`/`"false"` — whether this is the highest stable
    tag, i.e. the line that owns the tap's single cask; required, and
    rejected unless it is exactly one of those two words, since it selects the
    assertion branch), `GITHUB_TOKEN` (contents:read on the tap),
    `GITHUB_API_URL` (default `https://api.github.com`), `REPO_ROOT`
    (checkout root, for the `config-docs -check` payload).
  - Exit: `0` when the cask state matches the release kind and (newest stable
    line only) the installed binary passes every assertion; `1` on a stale /
    missing / unparseable cask, a prerelease cask that should not exist, a
    tap cask that a backport overwrote, a missing or unrecognised
    `RELEASE_IS_LATEST`, a failed install, a version mismatch, or a failing
    payload verb.
- **`goreleaser-deprecations.mjs`** — `ci.yml`, the `lint` job. Fails the build
  when `.goreleaser.yml` uses any goreleaser feature upstream has deprecated.
  `goreleaser check` prints a deprecation as an advisory line and still exits
  `0`, and release.yml (which has no `pull_request:` trigger) is the only other
  place goreleaser runs — so a deprecation notice first becomes visible in the
  scroll-back of a release that already published, which is how `brews:` stayed
  in the config for several releases after `homebrew_casks:` replaced it. The
  gate reads the real tool's output rather than scanning the YAML for a
  hardcoded list of dead keys, so a deprecation announced upstream tomorrow is
  caught without this module knowing about it in advance. The CI step installs
  the same `distribution` / `version` release.yml pins, so the gate reports
  exactly what the next release run will warn about. Pure export
  `deprecationsIn(output)` returns the DEDUPLICATED notices in a transcript
  (goreleaser repeats one line per offending block, and reporting the same
  migration N times obscures how many distinct ones are outstanding), covered by
  `goreleaser-deprecations.test.mjs` on the same lane.
  - Env: `GORELEASER_CONFIG` (default `.goreleaser.yml`), `GORELEASER_BIN`
    (default `goreleaser`).
  - Exit: `0` when the config validates with no deprecation notices; `1` on any
    notice, or when `goreleaser check` itself fails or cannot run.
- **`grafana-plugin-build.mjs`** — `deploy/grafana/Dockerfile`, built
  locally by the e2e lanes (`just e2e-grafana-image`) and never pushed to a
  registry. Downloads the Metrics Drilldown source archive at a pinned
  commit, verifies its SHA-256, applies the zero-context `metrics-drilldown.patch`
  by line number (`git apply --unidiff-zero`), builds the
  plugin with `pnpm` / `rspack`, and checks the built `plugin.json` names the
  pinned plugin ID and version. The archive and patch stay in the build
  directory.
  - Env: `GRAFANA_PLUGIN_BUILD_DIR` (default `/build`).
  - Exit: `0` on a built plugin, `1` on any download, checksum, patch, build
    or identity failure.
- **`chart-kubeconform.mjs`** — `chart-ci.yml`, the `Render + kubeconform`
  step. Renders the chart for the default values and every `ci/*-values.yaml`
  fixture, schema-validates each manifest set with `kubeconform -strict`, and
  probes the rendered container image tag against the registry — the guard for
  an `appVersion` pointing at an unpublished tag. An image passes only when the
  probe positively confirms it: a definitive not-found fails, and so does any
  probe that reaches no verdict (auth refusal, DNS/TLS, a rate limit), because a
  guard that could not run has verified nothing. Because the chart renders a
  Docker Hub ref and a runner's path to Docker Hub blips, a probe with no verdict
  is retried — five attempts with linear backoff, mirroring the Justfile's
  `_pull-retry` — so a transport fault does not become a permanent
  non-verdict; a verdict (`present` or a definitive not-found) is never
  retried, and neither is a rate-limit refusal, which is its own
  `'rate-limited'` state (classified through `lib/registry.mjs`): it fails the
  check exactly as `'unknown'` does, but re-probing it would only charge the
  quota that refused. Exhausted retries still fail. The one exemption is the appVersion
  the change itself stages, and it covers a definitive not-found only. The
  `--self-test` drives the real probe against a controlled failing command, so
  the spawn options are pinned at the call site and the retry loop runs for
  real with its sleep injected.
  - Env: `CHART_DIR` (default `deploy/helm/cerberus`), `KUBE_VERSION` (default
    `1.28.0`), `SKIP_IMAGE_CHECK` (set `1` to skip the registry probe entirely
    — the only waiver, for air-gapped runs).
  - Args: argv `--self-test` runs the assertion suite; no args runs the gate.
  - Exit: `0` when all fixtures validate and every image is confirmed present
    (or exempt); `1` on any kubeconform failure, a missing image, or an image
    the probe could not verify.
- **`chart-notes-assert.mjs`** — `e2e.yml`, the `bwc-minio` job. Asserts
  the rendered `templates/NOTES.txt` of the chart, which `helm template`
  never renders, through `helm install --dry-run` / `helm upgrade --dry-run`
  against the job's k3d cluster: the hot-volume capacity warning (present,
  naming the replica multiplier, or absent, across four `hotVolume`
  scenarios) and the hot-cold-default upgrade-hazard warning (only on an
  upgrade of a release resolving to the hot-cold default). The upgrade
  scenarios install and remove one throwaway release with the bundled tier
  disabled.
  - Env: `CHART_DIR` (default `deploy/helm/cerberus`), `NAMESPACE` (default
    `default`). Needs `helm` and a reachable Kubernetes API.
  - Exit: `0` when every assertion passes, `1` on any failure.
- **`chart-render-assert.mjs`** — `chart-ci.yml`, the `Render assertions`
  step. Behavioural render checks kubeconform's schema validation cannot make:
  split mode renders one PodDisruptionBudget per enabled head (each with its
  `app.kubernetes.io/component` selector), the monolith PDB render is unchanged,
  and each container gets a `GOMEMLIMIT` env sized to ~80% of its own
  `resources.limits.memory` (per-head in split, per-pod in monolith) — with an
  explicit `extraEnv` `GOMEMLIMIT` always winning and an unset limit emitting
  nothing.
  - Env: `CHART_DIR` (default `deploy/helm/cerberus`).
  - Exit: `0` when every assertion holds; `1` on the first failure.
- **`render-helm-docs.mjs`** — `chart-ci.yml`, the `chart-validate` job's
  `helm-docs drift check` step. Regenerates the chart README by calling
  `renderHelmDocs()` from `lib/helm-docs.mjs`, the same implementation
  `prepare-release.mjs` uses, which acquires the helm-docs image through
  `lib/registry.mjs`. The render target is fixed in the library.
  - Exit: `0` on a regenerated README, `1` when the image cannot be acquired
    or helm-docs fails.
- **`compat-step-summary.mjs`** — `compatibility.yml`, every lane's
  `Summarise report and append score to step summary` / `Append score to step
  summary` step. Logs the upstream tester's raw report tally (the three
  prometheus lanes — the tester encodes "no error" as an empty string, not
  null, and the tally partitions on that; this replaced an inline `jq` copied
  three times) and appends the one-row parity table to the step summary (the
  forced-route and floor lanes used to carry an inline bash copy of it).
  - Env: `HEAD` (`prometheus`, `tempo`, or `loki`), `SCORE` (path to that
    head's `compat-score.json`), `TITLE` / `LABEL` (optional heading and row
    label for a variant lane), `REPORT` (optional path to the tester's
    `report.json` to tally).
  - Exit: always `0` (housekeeping; never gates).
  - Tests: `compat-step-summary.test.mjs` (run in `ci.yml`).
- **`run-prometheus-compatibility.mjs`** — `compatibility.yml`, the
  `prometheus`, `prometheus-forced-route` and `prometheus-floor` harness
  steps, and `just compat-promql`. Brings the compose stack up, seeds it,
  build-time patches the vendored promql-compliance-tester's comparer
  (symmetric matrix sort; the per-comparison deadline — 45s on the 26.5
  lanes, 90s only for a `CH_IMAGE` below the native-rate floor, chosen by
  `comparerTimeoutSeconds()`), runs the tester at
  `DEFAULT_TESTER_QUERY_PARALLELISM` (2) unless overridden, then the
  rejection-parity, metadata-parity and scorer passes. A run whose report
  is unparseable or EMPTY exits non-zero whatever the tester's rc — the
  tester exits 0 on "every query passed", which an empty report also
  satisfies. The comparer patch matches `N*time.Second` by shape, so a
  checkout an earlier run already patched (the submodule is `ignore =
  dirty`) re-patches instead of failing.
  - Env: see the script header (`TESTER_*`, `CH_IMAGE`, `FAIL_ON_DIFF`,
    `COMPOSE_KEEP`).
  - Exit: `0` on a completed run (parity drift lives in `report.json`, not
    the exit code, unless `FAIL_ON_DIFF`); non-zero on an infrastructure
    failure, an unusable report, or (under `FAIL_ON_DIFF`) any drift.
  - Tests: `run-prometheus-compatibility.test.mjs` (run in `ci.yml`).
- **`run-loki-compatibility.mjs`** — `compatibility.yml`, the `loki` job,
  and `just compat-logql` / `compat-logql-smoke` / `compat-logql-keep`. Brings
  up reference Loki, cerberus and ClickHouse with `docker compose up --wait`,
  runs the Go seeder (which asserts `/labels` is non-empty), builds and runs
  the `cmd/loki-compliance-tester` diff driver against both, and writes its
  report, score and case roster. The stack is torn down on every exit path
  through `lib/compat-compose-lifecycle.mjs`.
  - Env: `COMPOSE_KEEP`, `DRIVER_SKIP`, `DRIVER_REPORT`, `DRIVER_SCORE`,
    `DRIVER_CASES` and the others in the script header.
  - Exit: `0` when smoke and driver completed (parity drift lives in the
    report); non-zero on a harness failure or a driver hard error.
- **`run-tempo-compatibility.mjs`** — `compatibility.yml`, the `tempo` job,
  and `just compat-traceql` / `compat-traceql-keep`. Brings up reference
  Tempo, cerberus and ClickHouse, seeds the same deterministic trace fixture
  into both, then runs the TraceQL corpus through both over HTTP (`diff`) and
  over the `StreamingQuerier` gRPC service (`diff-grpc`), writing
  `diff*.md`, `compat-score*.json` and `compat-cases*.json` to `REPORT_DIR`.
  The stack is torn down through `lib/compat-compose-lifecycle.mjs`.
  - Env: `REPORT_DIR` (default `compatibility/tempo/reports/`),
    `COMPOSE_KEEP`.
  - Exit: `0` when seed and diff completed (parity drift lives in the score
    files); non-zero when the stack, seeder or differ fails.
- **`compat-ratchet.mjs`** — `compatibility.yml`, the three
  `Parity-regression ratchet` steps. The GATE that makes the required
  `compatibility/{prometheus,loki,tempo}` checks fail on a parity
  regression (not just on infra breakage). Compares the run's
  `compat-cases.json` roster against the committed roster in
  `compatibility/parity-baseline/` and fails on any case that moved:
  REGRESSED (recorded case now diverges), VANISHED (recorded case did not
  run), ARRIVED-FAILING (new case diverges on arrival), UNRECORDED (new
  case passes but nothing gates on it yet). Gating on case identity rather
  than a count is the point — a count cannot tell a swap from a steady
  state. Case IDs come from static corpus identity, so it can't flake. Not
  an allow-list: the roster names the cases that must pass, and the
  baseline records full parity (`passed == total == cases.length`), so
  there is no shape in which a divergence is recordable as acceptable.
  - Env: `HEAD` (`prometheus`, `tempo`, or `loki`), `SCORE` (path to that
    head's `compat-score.json`), `CASES` (path to that head's
    `compat-cases.json`), `BASELINE` (optional; default
    `compatibility/parity-baseline/`).
  - Exit: `0` when the run matches the baseline roster exactly, `1` on any
    moved case or a missing/malformed/internally-inconsistent score,
    cases, or baseline file.
  - Tests: `compat-ratchet.test.mjs` (run in `ci.yml`), which drives the
    script over fixture artefacts and includes the negative control — a
    case regresses while an unrelated one starts passing, so every
    aggregate count is satisfied and the gate must still fail.
- **`compat-baseline-sync.mjs`** — not wired into a workflow; run by hand
  when a corpus change legitimately moves a head's roster. Rewrites
  one head's deterministic buckets in `compatibility/parity-baseline/`
  from a run's `compat-cases.json` artefact. The shared loader reconstructs
  a globally sorted roster with counts derived from it, so the committed
  list cannot drift from what the harness ran; every other head stays
  byte-identical.
  Refuses to write a roster that omits a failing case — that would make it
  an allow-list generator.
  - Args: path to a `compat-cases.json` (its `head` field selects the
    entry to rewrite).
  - Env: `BASELINE` (optional; default
    `compatibility/parity-baseline/`).
  - Exit: `0` on a rewritten (or already-current) entry, `1` on bad
    arguments, unreadable/malformed input, or a run containing a failing
    case.
- **`compat-publish-score.mjs`** — `compatibility.yml`, the three
  `Publish score to compat-scores branch` steps. Publishes the head's
  shields.io endpoint-badge JSON to `badges/<head>.json` on the
  `compat-scores` orphan branch, which the README badges read over the raw
  URL. Projects the score file down to the four endpoint-schema keys
  (shields.io renders an `invalid properties` title if it sees cerberus's
  `passed` / `total` / `percent`), bootstraps the orphan branch on first
  run, and retries a rejected push so the three head jobs can race the same
  branch. The workflow's `if:` gate keeps it to push-to-`main`. All git work
  happens in a throwaway `git worktree` under `$RUNNER_TEMP` that is torn
  down on every exit path, so the job's checkout is never switched: later
  steps and the POST phase of a local composite action such as
  `./.github/actions/setup-buildx` resolve their files out of it.
  - Env: `HEAD` (`prometheus`, `tempo`, or `loki`), `SRC` (path to that
    head's `compat-score.json`); `RUNNER_TEMP` (optional; the OS temp dir
    off-runner) sites the scratch worktree.
  - Exit: `0` published / already current / no score file to publish; `1`
    on a wiring slip, an unreadable score, or every push attempt rejected.
  - Tests: `compat-publish-score.test.mjs` (run in `ci.yml`), which
    publishes against a real bare-repo remote in a temp dir and asserts on
    every scenario that the checkout came out on its original branch with
    its files and scratch-worktree count unchanged.
- **`semantic-guide.mjs`** — `just semantic-guide` (write) and `just
  semantic-guide-check` (`--check`, which `ci.yml`'s `forbid-skip` job runs).
  Builds the report through `semantic-report.mjs`'s `loadReport()`, projects
  it with `lib/semantic-guide.mjs`, and writes `docs/semantic-guide.md` /
  `docs/semantic-guide.json`, or with `--check` compares them in memory and
  fails on drift.
  - Env: the `SEMANTIC_*` paths `semantic-report.mjs` reads, plus
    `GITHUB_STEP_SUMMARY`.
  - Exit: `0` on a write or a clean check, `1` on drift or a build failure.
  - Tests: `semantic-guide.test.mjs` (run in `ci.yml`).
- **`semantic-repin.mjs`** — `just semantic-mutant-repin <id>` and
  `just semantic-replay-repin`, the one sanctioned way the semantic
  family's region fingerprints change (`lib/semantic-fingerprint.mjs`; see
  "Semantic mutation runner" and "Semantic replay" above). `mutant <id>`
  rewrites exactly `transformation.pre_image_fingerprint` /
  `post_image_fingerprint` in `test/semantic/mutants/<id>.json` from the
  record's own patch file, in place, leaving the record's formatting and
  every other field byte-identical; `replay` regenerates
  `test/semantic/replay-fingerprints.json` via `lib/semantic-replay.mjs`'s
  `writeFingerprints`.
  - Env: `SEMANTIC_MUTANTS_DIR` (optional; default `test/semantic/mutants`).
  - Exit: `0` on a rewrite or when nothing moved; `1` on an unknown
    subcommand or mutant id, an unparseable patch, or a record whose two
    fingerprint fields are not exactly where the schema puts them.
  - Tests: `semantic-mutation.test.mjs`'s region-scheme cases (run in
    `ci.yml`) exercise `repinMutantRecord()` directly.
- **`semantic-replay.mjs`** — `just semantic-replay <id>`, run by hand.
  Replays one `test/semantic/counterexamples/<id>.json` record's contract
  entries against their target tests through `lib/semantic-replay.mjs` and
  prints each mechanism's status and fingerprint state.
  - Args: the counterexample id.
  - Exit: `0` every mechanism passed; `1` a mechanism failed, errored or was
    stale; `2` unknown id; `3` nothing failed but a substrate (chDB, Docker)
    was unavailable.
  - Tests: `semantic-replay.test.mjs` (run in `ci.yml`).
- **`resolve-bench-refs.mjs`** — `perf-benchmark.yml`, the
  `resolve baseline + ref SHAs` step.
  - Env: `INPUT_BASELINE_REF` (optional); writes `ref_sha`,
    `baseline_sha`, and `baseline_ref` to `$GITHUB_OUTPUT`.
  - Exit: `0` resolved, `1` on baseline `==` ref or a git error.
- **`chaos-run.mjs`** — `e2e.yml`, the `chaos` job (live-stack
  chaos-engineering lane, Layer 12). Fault-injects against the running
  k3d e2e stack (kubectl pod-kill / NetworkPolicy partition / slow-query
  timeout / concurrency burst / a memory-cap-crossing query_range) and
  asserts the gateway's resilience contracts (circuit breaker, per-query
  wall-clock timeout, admission control, replica resilience,
  failure-driven route-memo A->B activation) hold under real faults.
  Phase-1 scenarios
  run sequentially with heal-between-each; metric corroboration is read
  back through cerberus's own Prom head (settle poll). After a
  CH-destructive scenario (which recreates CH empty on ephemeral storage),
  the heal gate shells out to `just e2e-reseed` to repopulate ClickHouse
  before the next scenario asserts. INFORMATIONAL — never a PR gate.
  - Env: `CERBERUS_URL` (default `http://localhost:8080`), `CHAOS_NS`
    (default `cerberus`), `CHAOS_PHASE` (`phase-1` | `all`, default
    `phase-1`), `CHAOS_SCENARIOS` (comma list to run a subset),
    `CHAOS_MANIFESTS` (default `test/e2e/chaos/manifests`).
  - Exit: `0` all selected scenarios passed (or recorded not-applicable
    with a `::notice::`), `1` on any contract-assertion failure.
- **`chaos-not-applicable-rate.mjs`** — `chaos-not-applicable-rate.yml`, the
  weekly `drought` job. Drought detector for `chaos-run.mjs`'s not-applicable
  outcomes (ch-network-partition, route-memo-activation): one not-applicable
  run is legitimate (an environment/data precondition didn't materialise),
  but the SAME precondition failing forever would let the lane report success
  while exercising nothing, indistinguishable from a genuine green streak.
  Discovers the scenario set by scanning `chaos-run.mjs`'s source for
  `notApplicableMarker()` call sites (one registry, not a second
  hand-maintained list), samples the last `CHAOS_RATE_WINDOW` completed
  `chaos` job logs via the Actions API, and flags any scenario that executed
  in at least `CHAOS_RATE_MIN_RUNS` of them and was not-applicable in ALL of
  them. A run where the scenario has no trace at all (phase/scenario
  selection skipped it) is excluded from that scenario's denominator, never
  counted as a not-applicable sample. Pure exported
  `scenariosWithNotApplicableBranch` / `scenarioOutcomeInLog` /
  `droughtReport` plus a `--self-test` the job runs first, pinned against the
  real `chaos-run.mjs` source so a rename of the marker call breaks loudly.
  - Env: `GITHUB_TOKEN` (default token suffices — `actions:read`, not the
    admin rights `release-gate-drift.mjs` needs), `GITHUB_REPOSITORY`,
    `GITHUB_API_URL` (default `https://api.github.com`),
    `CHAOS_RATE_WORKFLOW` (default `e2e.yml`), `CHAOS_RATE_JOB` (default
    `chaos`), `CHAOS_RATE_WINDOW` (default 12 runs), `CHAOS_RATE_MIN_RUNS`
    (default 5).
  - Exit: `0` no scenario in drought (or too few sampled runs to judge any
    of them), `1` a scenario was not-applicable in every sampled run it
    executed in.
- **`e2e-bwc-replicated-verify.mjs`** — `e2e.yml`, the `bwc-replicated` job
  (cerberus issue #3566), invoked via `just e2e-bwc-replicated-verify` after
  `just e2e-bwc-replicated-up` has installed the chart at
  `clickhouse.bundled.replicas: 2` (the supported Replicated-database path,
  `dataShards.count: 1`) and cerberus has auto-created the schema. Reads EACH
  ClickHouse pod directly via `kubectl exec` — never the bundled Service,
  whose `sessionAffinity` would pin every query to one replica — and proves
  the render replicates: the StatefulSet's `.spec.replicas` read back is
  `>= 2` and that many pods exist (never vacuous); `system.tables` reports
  an identical, non-empty table set on every pod (polled to
  `DDL_SYNC_SECONDS`, since the Replicated database applies cerberus's DDL
  to the pods it did not dial asynchronously); every MergeTree-family table
  is a `Replicated*` engine and `system.replicas` on every pod reports each
  one at `total_replicas = active_replicas =` the pod count (the
  `{shard}/{replica}` Keeper-path bug reports `1`); and a marker row
  inserted through each pod is read back from every other pod after
  `SYSTEM SYNC REPLICA` on the reader. Pure verdict functions
  (`tableSetDefects`, `engineDefects`, `replicaRegistryDefects`) are
  unit-tested in `e2e-bwc-replicated-verify.test.mjs`. INFORMATIONAL —
  never a PR gate — but a SUPPORTED-path lane, so its result counts toward
  the nightly's clean pass.
  - Env: `NAMESPACE` (default `cerberus`), `DB` (default `otel`),
    `CH_USER`/`CH_PASSWORD` (default `cerberus`/`cerberus`), `STATEFULSET`
    (default `cerberus-clickhouse`), `PROBE_TABLE` (default `otel_logs`),
    `DDL_SYNC_SECONDS` (default `90`), `ROW_SYNC_SECONDS` (default `60`).
  - Exit: `0` all assertions passed, `1` on any failure.
- **`e2e-bwc-shutdown-verify.mjs`** — `e2e.yml`, the `bwc-replicated` job,
  through `just e2e-bwc-shutdown-verify` after `just e2e-bwc-replicated-up`.
  Proves the bundled ClickHouse graceful-shutdown contract on the live
  StatefulSet: the pods' grace period exceeds the server's
  `shutdown_wait_unfinished` with `shutdown_wait_unfinished_queries` on; a
  bounded in-flight query survives deletion of its pod, which exits before
  its grace period ends; the replacement turns Ready with writable replicated
  tables; and a `kubectl rollout restart` completes with every pod Ready and
  writable.
  - Env: `NAMESPACE`, `STATEFULSET`, `HEADLESS_SERVICE`, `CH_USER` /
    `CH_PASSWORD`, `BOUNDED_QUERY_SECONDS`, `RECOVERY_SECONDS`,
    `ROLLOUT_SECONDS` (defaults in the script header).
  - Exit: `0` when every assertion passes, `1` on any failure.
  - Tests: `e2e-bwc-shutdown-verify.test.mjs` (run in `ci.yml`).
- **`e2e-bwc-verify-mode-toggle.mjs`** — `e2e.yml`, the `bwc-minio` job's
  `mode-toggle` scenario (cerberus issue #3082), invoked via
  `just e2e-bwc-verify-mode-toggle` after `just e2e-bwc-toggle-mode` has
  helm-upgraded an already-populated `bwc_object_store` cluster into hot-cold
  mode without pinning `hotVolume.enabled: false`. Proves ClickHouse's own
  startup validation refuses the incompatible storage-policy change with the
  SPECIFIC "Unknown storage policy ... (UNKNOWN_POLICY)" exception (error code
  478) — never merely a non-ready/crash-looping pod, a plain non-zero `helm`
  exit, a timeout, or a silent success — by polling `kubectl logs` (both the
  current and `--previous` container instance) for that exact signature.
  Pins the pod's `metadata.uid` before polling and only trusts a "still
  Ready" reading once a pod with a DIFFERENT uid has appeared (cerberus issue
  #3109) — `helm upgrade` returns long before the StatefulSet controller
  actually replaces the pod, so an immediate readiness read would otherwise
  just observe the pre-toggle pod and falsely call the hazard unreproduced.
  Requires `clickhouse.bundled.configOverrides` to have turned on
  `<logger><console>1</console></logger>`
  (`cerberus-values-bwc-mode-toggle.yaml`), the only reason the exception
  reaches `kubectl logs` at all. INFORMATIONAL — never a PR gate.
  - Env: `NAMESPACE` (default `cerberus`), `POLL_SECONDS` (default `180`),
    `EXPECTED_POLICY` (default `bwc_object_store`).
  - Exit: `0` the exact UNKNOWN_POLICY failure was observed and the pod never
    became Ready; `1` on anything else.
- **`e2e-bwc-verify-placement.mjs`** — `e2e.yml`, the `bwc-minio` job
  (bundled-ClickHouse-on-object-storage lane), invoked via
  `just e2e-bwc-verify`. Asserts the bundled CH data tier physically lives on
  object storage: `storage_policy='bwc_object_store'` stamped on every
  cerberus-managed OTel MergeTree table, all active `system.parts` on the
  object/cache disk (never the local `default` disk), and the MinIO bucket
  non-empty after the seed (polled; placement object writes lag the insert).
  INFORMATIONAL — never a PR gate.
  - Env: `NAMESPACE` (default `cerberus`), `DATABASE` (default `otel`),
    `CH_USER`/`CH_PASSWORD` (default `cerberus`/`cerberus`), `BUCKET` (default
    `cerberus-bwc`), `STORAGE_POLICY` (default `bwc_object_store`), `MC_IMAGE`
    (default the pinned `minio/mc` RELEASE), `POLL_SECONDS` (default `30`).
  - Exit: `0` all assertions passed, `1` on any placement-assertion failure.
- **`e2e-cerberus-restart-gate.mjs`** — `e2e.yml`, the `Assert zero
  cerberus restarts` step on the k3d dashboard/crawl shards. Sums
  `restartCount` across the cerberus pods; on any restart dumps the
  OOM-specific evidence the inline bash lacked — `lastState.terminated`
  Reason (OOMKilled surfaced loudly; a `--previous` log tail is empty for an
  OOM kill), `resources.limits` + `GOMEMLIMIT`, `kubectl top` per-container
  usage (best-effort, skips gracefully when metrics-server is absent in
  k3d), and a live `/debug/pprof/heap` pulled from each running container
  (when `CERBERUS_DEBUG_PPROF` is on) into `PPROF_OUT_DIR` for artifact
  upload. A kubectl read failure is treated as "couldn't determine" (exit 0,
  matching the prior leniency) rather than a false fail.
  - Env: `NAMESPACE` (default `cerberus`), `PPROF_OUT_DIR` (default `/tmp`).
  - Exit: `0` when restarts == 0 (or unreadable), `1` when restarts > 0
    (after dumping evidence).
- **`e2e-chaos-overlay.mjs`** — the Justfile (`e2e-chaos-overlay`, `e2e.yml`'s
  `chaos` job), extracted from the recipe's inline bash (cerberus issue
  #3096). Parses `test/e2e/chaos/manifests/chaos-overlay.env` (one
  `KEY=VALUE` per non-blank, non-comment line) into `kubectl set env`
  arguments, patches the running `cerberus` Deployment's pod env in one
  rollout, then waits for the rollout so every pod carries the overlay
  before fault injection starts. Idempotent — re-applying the same values is
  a no-op rollout.
  - Env: `NAMESPACE` (default `cerberus`), `DEPLOYMENT` (default
    `cerberus`), `OVERLAY_ENV_FILE` (default
    `test/e2e/chaos/manifests/chaos-overlay.env`), `ROLLOUT_TIMEOUT_SECONDS`
    (default `120`).
  - Exit: `0` on success, `1` on an unreadable overlay file or any kubectl
    failure.
- **`e2e-datashard-replica-affinity-verify.mjs`** — `e2e.yml`, the
  `datashard-replica-affinity` job (cerberus issue #3086, epic #3074),
  invoked via `just e2e-datashard-replica-affinity-verify <count> <replicas>`
  against a cluster where every data shard has MORE than one replica (the
  `datashard` job's own lane runs `replicas: 1`, so it has no replica
  diversity to observe at all). Proves that ClickHouse's OWN remote-shard
  replica-selection logic — not any k8s Service — is deterministic across
  the several statements one solver-split (sharded-pushdown) request fans
  out: reads `system.clusters` first to confirm the topology genuinely has
  `REPLICAS` distinct replicas per shard (never vacuously passing against a
  degenerate render), fires a few sequential solver-splitting
  `query_range` requests, then reads `system.query_log.hostname` for every
  remote-shard child statement of each real `kEff > 1` trace and asserts
  every child touching the SAME data shard within that trace landed on the
  SAME physical replica — and specifically that shard's own ordinal-0 pod,
  confirming the `load_balancing=first_or_random` +
  `load_balancing_first_offset=0` mechanism
  (`internal/chclient/distributed_query_settings.go`), not just its
  consequence. Also asserts every statement of those traces reached the
  initiator with `use_hedged_requests=0` (`system.query_log.Settings`).
  Before firing the burst, polls every node's `system.clusters.errors_count`
  (via `clusterAllReplicas`) to a clean state, retrying a poll query that
  fails while a peer is not yet dialable and bounding each attempt with
  `lib/k8s.mjs`'s `clusterHealthAttemptTimeoutMs` (overall bound
  `HEALTH_POLL_SECONDS`, default two `distributed_replica_error_half_life`
  periods) — pod readiness
  (`e2e-datashard-up`'s own gate) proves a container passed its probe, not
  that every node can already reach every peer replica. On any failure it
  prints the replica-selection evidence captured at that moment: every
  node's `system.clusters` row (`errors_count`, `slowdowns_count`,
  `estimated_recovery_time`), and per multi-statement trace the initiator
  rows' hedging settings and profile events plus the child statements
  grouped by (hostname, type), each read with `skip_unavailable_shards=1` so
  a down replica does not empty the dump. INFORMATIONAL — never a PR gate.
  - Env: `NAMESPACE` (default `cerberus`), `CERBERUS_URL` (default
    `http://localhost:8080`), `DB` (default `otel`), `CH_USER`/`CH_PASSWORD`
    (default `cerberus`/`cerberus`), `CH_CLUSTER` (default `bwc_cluster`),
    `DATA_SHARD_COUNT` (required, `>= 2`), `REPLICAS` (required, `>= 2`),
    `REQUEST_COUNT` (default `3`), `FLUSH_WAIT_SECONDS` (default `10`),
    `HEALTH_POLL_SECONDS` (default `lib/k8s.mjs`'s
    `clusterHealthDefaultDeadlineSeconds`).
  - Exit: `0` all assertions passed, `1` on any failure.
- **`e2e-datashard-verify.mjs`** — `e2e.yml`, the `datashard` job (multi-data-shard
  lane, cerberus issue #3079), invoked via `just e2e-datashard-verify <count>`
  after a concurrent PromQL/LogQL/TraceQL burst has run against the
  `Distributed` target. Reads `system.query_log` (never cerberus's own HTTP
  responses) to prove: a genuine solver-split (`kEff > 1`) query reached the
  cluster at all (otherwise the leg is vacuous); the real, concurrent
  per-shard `Select` statement count issued by cerberus pods
  (`is_initial_query=0` rows, attributed per pod via `client_hostname`)
  never exceeded `DataShardFanoutGate`'s own ceiling — Σ (scans × kEff ×
  DataShardCount) ≤ cap, `scans` being `chsql.EmitCounted`'s physical-table
  count — in BOTH scopes: per process (the cap read back from the chart's
  env ConfigMap) and cluster-wide (`replicas × cap`), with the peak instant
  required to hold children of at least two distinct dispatches so the
  cross-request bound was genuinely exercised; no cerberus 5xx during the
  burst (admission control degrades, never rejects); every cerberus-issued
  per-shard statement's own `max_memory_usage` setting sits within
  `perShardMemoryBytes`'s predicted ceiling for THAT STATEMENT's own `kEff`
  (joined back via its `initial_query_id`, not a group-wide bound, with the
  cap read back from `CERBERUS_CH_QUERY_MAX_MEMORY` in the same ConfigMap)
  and no `MEMORY_LIMIT_EXCEEDED`/OOM appears anywhere in the cluster (OOMKills
  baselined before the burst). `kEff` and the per-shard fan-out are both
  recovered by grouping `query_id` on its leading 32-hex-char trace-id
  component (`internal/chclient/client.go`'s `mintQueryID` shape) — see the
  script's own header for the full mechanism. INFORMATIONAL — never a PR
  gate.
  - Env: `NAMESPACE` (default `cerberus`), `CERBERUS_URL` (default
    `http://localhost:8080`), `DB` (default `otel`), `CH_USER`/`CH_PASSWORD`
    (default `cerberus`/`cerberus`), `CH_CLUSTER` (default `bwc_cluster`),
    `DATA_SHARD_COUNT` (required), `CERBERUS_DEPLOYMENT` (default
    `cerberus`), `CERBERUS_ENV_CONFIGMAP` (default `cerberus-env`),
    `BURST_SECONDS` (default `20`), `BURST_CONCURRENCY` (default `6`),
    `FLUSH_WAIT_SECONDS` (default `10`).
  - Exit: `0` all assertions passed, `1` on any failure.
- **`e2e-datasource-sync.mjs`** — the Justfile (`e2e-up`'s split-mode block),
  extracted from its inline `awk` + poll loop (cerberus issue #3096). In
  `E2E_MODE=split` the chart-managed datasource hostnames change (each head
  gets its own bare-named Service), so the kustomize-applied Grafana
  datasource ConfigMap (which still points every type at the monolith
  `http://cerberus:8080`) has to be rewritten per-type — but Grafana
  provisions datasources into its DB ONCE at boot from the mounted file, and
  the kubelet's ConfigMap->volume sync lags a pod's startup, so updating the
  ConfigMap object alone does nothing until the corrected content has
  actually synced onto disk. Rewrites the ConfigMap (`rewriteDatasourceUrls`
  — the same `type:`-tracking state machine the extracted `awk` one-liner
  ran), applies it, BLOCKS until `kubectl exec`ing into the Grafana pod
  proves the new `url:` line landed, then restarts Grafana so it
  re-provisions from the corrected file. This is the v1.4.0 split-mode
  dashboard-lane breakage's fix.
  - Env: `NAMESPACE` (default `cerberus`), `CONFIGMAP` (default
    `grafana-datasources`), `GRAFANA_DEPLOYMENT` (default `grafana`),
    `ROLLOUT_TIMEOUT_SECONDS` (default `120`), `SYNC_POLL_ATTEMPTS` (default
    `60`), `SYNC_POLL_INTERVAL_SECONDS` (default `2`).
  - Exit: `0` on success, `1` if the per-head URLs never sync within the
    poll budget, or any kubectl step fails.
- **`e2e-seed.mjs`** — the Justfile (`e2e-seed`, `e2e-reseed`), extracted
  from the two recipes' near-identical inline bash and parameterized by
  `PORT`/`LOG_PATH` so one script backs both (cerberus issue #3096): the
  initial seed (port `19000`) and the chaos lane's one-shot re-anchor after
  a CH-recreating scenario (port `19001` — distinct so it never races
  `e2e-seed-rolling`'s own long-lived forward). Opens a throwaway `kubectl
  port-forward svc/clickhouse <PORT>:9000`, waits for it to accept a
  connection (`lib/k8s.mjs`'s `waitForForward`), runs the Go seeder
  (`test/e2e/seed/cmd/seed`) against it, and tears the forward down on every
  exit path.
  - Env: `NAMESPACE` (default `cerberus`), `PORT` (default `19000`),
    `LOG_PATH` (default `/tmp/cerberus-e2e-seed-pf.log`).
  - Exit: the Go seeder's own exit status; `1` if the port-forward exits or
    never accepts a connection, after printing its log and the status of the
    pods behind `svc/clickhouse` (`forwardDiagnostics`).
- **`e2e-seed-rolling.mjs`** — the Justfile (`e2e-seed-rolling`), extracted
  from the recipe's inline bash (cerberus issue #3096). Launches the
  reconnecting port-forward supervisor
  (`test/e2e/seed/port_forward_supervisor.sh`) under `setsid` (its own
  session/process-group leader, so `e2e-seed-stop.mjs` can signal the whole
  group), waits for the forward, builds the seeder binary once, launches it
  detached under `--re-seed-interval=30s`, then blocks until the seeder's
  own log reports the initial seed landed — so the caller
  (`e2e-wait-otel`/`e2e-run`) sees a populated database. Replaces the
  static-window arms-race that widened the seed envelope to ±15 min in PRs
  #590/#615/#617/#693 just to survive Playwright suite drift.
  - Env: `NAMESPACE` (default `cerberus`), `PORT` (default `19000`).
  - Exit: `0` once the initial seed lands; `1` if the port-forward never
    opens (with the supervisor's log and the ClickHouse pod status printed),
    or the initial seed does not land within its own wait budget.
  - The forward wait is `lib/k8s.mjs`'s `waitForForward`, shared with
    `e2e-seed.mjs`: it ends as soon as kubectl's local port accepts a
    connection and is bounded by kubectl's own default
    `--pod-running-timeout` (1 minute). kubectl opens its stream to the pod
    before it listens, and that takes seconds while the cluster is absorbing
    a burst of new pods, as it is right after an e2e bring-up.
- **`e2e-seed-stop.mjs`** — the Justfile (`e2e-seed-stop`, also called from
  `e2e-down`), extracted from the recipe's inline bash (cerberus issue
  #3096). Idempotent teardown of the rolling seeder + its port-forward
  supervisor: SIGTERMs the seeder's plain PID, and signals the supervisor by
  PROCESS GROUP (a negative PID — it is its own `setsid` group leader) so
  the supervisor AND its live `kubectl port-forward` child both die in one
  syscall, falling back to a plain-PID signal only if the group form itself
  is rejected. A missing PID file, or a PID that no longer exists, is a
  silent no-op — called unconditionally from `e2e-down` and must never fail
  a teardown that has nothing left to stop.
  - Exit: always `0`.
- **`e2e-wait-otel.mjs`** — the Justfile (`e2e-wait-otel`), extracted from
  the recipe's inline bash (cerberus issue #3096). Polls ClickHouse (via
  `kubectl exec` against `deploy/clickhouse`, `lib/k8s.mjs`'s `chQueryRaw` —
  no host-side port-forward needed) until every OTel signal table (logs,
  the `clickhouse` service's own log stream, traces, one of the metrics
  tables) has data AND the metric stream (whichever of `otel_metrics_sum` /
  `otel_metrics_gauge` is live) plus its histogram companion
  (`otel_metrics_histogram` for `HISTOGRAM_METRIC`) each carry
  `MIN_HISTORY_SECONDS` of `TimeUnix` spread — the span `rate(x[1m])`-shaped
  windowed queries need before they return a vector. A poll iteration where
  ClickHouse briefly refuses a query is "no data yet", never a hard failure.
  - Env: `NAMESPACE` (default `cerberus`), `CLICKHOUSE_TARGET` (default
    `deploy/clickhouse`), `DATABASE` (default `otel`),
    `CH_USER`/`CH_PASSWORD` (default `cerberus`/`cerberus`),
    `HISTOGRAM_METRIC` (default `http_server_request_duration`),
    `POLL_SECONDS` (default `180`), `POLL_INTERVAL_SECONDS` (default `5`),
    `MIN_HISTORY_SECONDS` (default `60`).
  - Exit: `0` once every signal clears the floor; `1` on timeout.
- **`k3d-image-import.mjs`** — the Justfile (`e2e-up` and `e2e-bwc-up`),
  extracted from `e2e-up`'s image-import-and-verify retry loop (cerberus
  issue #3096). k3d bundles every image into one tarball and runs `ctr image
  import` inside a transient tools node — the bundled tarball intermittently
  vanishes mid-import (importing one image at a time shrinks the race), and
  `k3d image import` reports success even on a silent node-level failure (so
  landing is VERIFIED against the node's own containerd, never trusted from
  k3d's exit code). Designed from day one for reuse by `e2e-bwc-up`
  (sub-issue #3097, wired up in that issue): an arbitrary argv image list
  plus an `IMAGE_IMPORT_EXCLUDE` glob-pattern parameter let `e2e-bwc-up`
  reuse this script unchanged, skipping the standalone
  `clickhouse/clickhouse-server:*-alpine` image its kustomization never
  applies. The multi-data-shard `e2e-datashard-up` (issue #3107) still
  duplicates this loop rather than reusing this script. The import path
  depends on the Docker HOST's image store, detected once from `docker info
  --format '{{json .DriverStatus}}'`: on the classic overlay2 graphdriver
  (every CI runner) it is `k3d image import`, unchanged; on the containerd
  image store (`driver-type: io.containerd.snapshotter.v1`) k3d's own import
  fails with `ctr: content digest sha256:…: not found` — `docker save` there
  writes the full multi-platform index with only the pulled platform's blobs
  and k3d's `ctr image import --all-platforms` demands the rest — so the
  script streams `docker save` straight into the server node's `ctr -n
  k8s.io images import -` instead (cerberus issue #3589). Either way the
  landing is verified against containerd; the exhausted-budget error names
  the store, the path taken and the last import error.
  - Usage: `node .github/scripts/k3d-image-import.mjs <image>...`.
  - Env: `K3D_CLUSTER` (required), `IMAGE_IMPORT_EXCLUDE` (optional,
    whitespace-separated globs), `IMAGE_IMPORT_ATTEMPTS` (default `5`),
    `IMAGE_IMPORT_BACKOFF_SECONDS` (default `2`).
  - Exit: `0` once every non-excluded image verifies in containerd; `1` as
    soon as one exhausts its import attempts, or when `docker info` fails and
    no import path can be chosen.
- **`setup-playwright-chromium.mjs`** — the
  `setup-playwright-browsers` composite action (`e2e.yml`'s compose and
  dashboard shards). `plan` reads Playwright's own chromium OS-package list for
  the host (`npx playwright install-deps --dry-run chromium` with an `apt-get`
  shim first on `PATH` that records its arguments), drops what dpkg has
  installed, and writes `apt_cache_key` — the OS release plus a hash of the
  missing set and apt's `APT::Architecture-Variants`, empty when nothing is
  missing — for the staged-`.deb` cache.
  `install` downloads chromium on a browser-cache miss (`npx playwright install
  chromium`, 1200 s deadline, 2 attempts), then installs the missing packages:
  nothing to do when none are missing; else the staged `.deb`s by path with
  every apt source switched off (`Dir::Etc::SourceList=/dev/null`, an empty
  `Dir::Etc::SourceParts`), skipping a `.deb` at or below the installed version
  and a package staged at two versions; else `apt-get update` (a failure or
  deadline is a `::warning::`, not the end of the attempt) and `apt-get
  install` of the missing names, 240 s deadline each, 3 attempts, with stray
  apt processes, locks and half-configured packages cleared between them.
  After an install it copies the `.deb` of every package the install added or
  changed, at its installed version, from apt's archive cache into the staging
  directory, matching a file named for an architecture variant (`amd64v3`) to
  the architecture dpkg records (`amd64`). `setup-playwright-chromium.test.mjs` drives every route against a
  fake apt and dpkg with a source down (`ci.yml`).
  - Usage: `node .github/scripts/setup-playwright-chromium.mjs plan|install`.
  - Env: `PLAYWRIGHT_DIR` (default cwd), `APT_STAGING_DIR` (default
    `~/.cache/apt-archives-chromium`), `BROWSER_CACHE_HIT` (`true` skips the
    download), `APT_ARCHIVES_DIR` (default `/var/cache/apt/archives`).
  - Exit: `0` once chromium and every package Playwright lists are installed,
    or the plan is written; `1` otherwise.
- **`promql-surface-gate.mjs`** — `compatibility.yml`, the
  `compatibility/promql-surface` job (reference-backed full-surface PromQL
  rejection-completeness gate, #106). Stands up a flag-enabled reference
  Prometheus (`--enable-feature=promql-experimental-functions`), probes
  every PromQL parser symbol over HTTP `/api/v1/query`, and fails on any
  symbol the reference ACCEPTS that cerberus REJECTS but isn't a recorded
  wrong-reject (a silent coverage gap), on artifact drift, or on a
  showcase declared-rejection panel the reference accepts.
  - Reference image: the `prom/prometheus` image
    `compatibility/prometheus/docker-compose.yml` pins, read through
    `lib/compose-image.mjs`, so the gate and the compatibility lane run one
    reference release.
  - Env: `REF_PORT` (default `39090`), `INVENTORY` (the shard directory), `ARTIFACT` (the
    small reference/oracle/generated_by manifest), `ARTIFACT_DIR` (the
    per-symbol verdict shard directory), `SHOWCASE` (defaults under
    `test/surface-parity/` + the compose showcase dashboard), `REGENERATE`
    (`1` rewrites the verdict artifact from the live reference + exits),
    `KEEP_REF` (`1` leaves the reference container up for local debugging).
  - Exit: `0` all checks pass / regenerate done, `1` on any gap / drift /
    misfile / infra error. Self-managing: starts + `docker rm -f`s its own
    reference container.
  - Acquires the reference image through `pullImageWithRetry` from `lib/registry.mjs`
    before `docker run`, so a transport fault is retried and a Docker Hub rate
    limit is diagnosed as such instead of surfacing as an opaque
    container-start failure (#1562).

- **`quickstart-canary.mjs`** — `quickstart.yml`, the selector, one-stack
  executor, HTTP probe, and stable required rollup. Its five modes form one
  fail-closed contract:
  - `select` proves the checkout is the exact clean projected SHA, diffs that
    SHA against the event base, and emits `selected`, `checkout_sha`, and
    `reason`. The registry's first-class `non_documentation` posture makes every
    non-documentation change run even when another impact lane already owns the
    path; the root README always runs; empty/uncomputable diffs run; only an
    explicit trusted-documentation result omits.
  - `verify-checkout` repeats the clean exact-SHA proof in the execution job.
  - `up` passes the exact `docker compose --profile grafana up --wait` argument vector through
    `build-with-registry-retry.mjs`, at the repository root, under a bound
    shorter than the job timeout.
  - `probe` retries `/healthz`, `/readyz`, Grafana `/`, Grafana database health,
    the three canonical datasource records, exact seeded Prometheus/Loki/Tempo
    queries through their Grafana proxy routes, the exact target roster of the
    provisioned home dashboard, and every one of those dashboard expressions
    through its named Grafana proxy until the bounded whole snapshot is healthy.
  - `aggregate` permits a skipped run only after selector success with
    `selected=false`; missing/malformed selection and every selected result
    other than `success` fail.
  `quickstart-canary.test.mjs` supplies negative controls for every decision,
  response validator, timeout, and aggregate conclusion on the required
  `forbid-skip` job. `test/regression/quickstart_canary_test.go` binds the script
  and workflow back to the root README command and published Grafana URL.
  - Env: `MODE`, `EVENT_NAME`, `BASE_SHA`, `HEAD_SHA`, `CHECKOUT_SHA`,
    `EXPECTED_SHA`, `CERBERUS_URL`, `GRAFANA_URL`,
    `QUICKSTART_UP_TIMEOUT_MS`, `QUICKSTART_PROBE_TIMEOUT_MS`, `SELECT_RESULT`,
    `SELECTED`, `RUN_RESULT`, and `GITHUB_OUTPUT`.
  - Exit: `0` only when the selected mode's complete evidence is valid, `1` on
    missing, malformed, stale, unhealthy, timed-out, or non-success evidence.

- **`compose-grafana-smoke.mjs`** — `just compose-grafana-smoke`. Runs the
  compose-stack Grafana Playwright spec against an already-running `docker
  compose up --wait` stack: installs the suite's npm deps (`npm ci` when a
  lockfile is present, failing hard on error; `npm install` only when it is
  absent), installs the browser, and runs the spec.
  - Env: `PLAYWRIGHT_DIR` (default `test/e2e/playwright`), `PLAYWRIGHT_SPEC`
    (default `compose_grafana_smoke.spec.ts`), `GRAFANA_BASE_URL`,
    `GRAFANA_URL`, `CERBERUS_URL` (forwarded to the spec).
  - Exit: `0` when the spec passes, non-zero on any install or spec failure.
  - Tests: `compose-grafana-smoke.test.mjs` (run in `ci.yml`).
- **`compose-smoke-scope.mjs`** — `e2e.yml`, the `compose-smoke-scope` job.
  Event gate for exhaustive Compose/Playwright release qualification. Ordinary
  pull requests and merge groups omit because the required `quickstart` context
  owns projected-trunk Compose validation. Push, schedule, and `release/*` pull
  requests run the full matrix. Manual dispatch runs only when it asks to
  regenerate the Compose crawl inventory; an unfamiliar event runs fail closed.
  `emit` writes `in_scope` to `$GITHUB_OUTPUT`, while `verify` validates the
  module policy. `compose-smoke-scope.test.mjs` pins every event arm on the
  required `forbid-skip` job, and the `compose-smoke` aggregator treats a
  skipped setup as green only when this job succeeded and reported false.
  - Env: `MODE` (`verify` | `emit`; also `argv[2]`; default `verify`),
    `EVENT_NAME`, `HEAD_REF`, `UPDATE_CRAWL_INVENTORY`, `GITHUB_OUTPUT`.

- **`compose-smoke-matrix.mjs`** — `e2e.yml`, the `compose-smoke-setup` job.
  Single source of truth for how the `compose-smoke` release gate fans its
  10 Playwright spec files out across a balanced matrix of isolated-compose-
  stack shards. The three heaviest specs are each one indivisible async
  `test()` (Playwright's native `--shard` can't split them), so the
  parallelism is LOGICAL — split the spec FILES across jobs, each booting its
  own stack. The `SHARDS` partition + `EXCLUDED` list live in this module;
  specs are DISCOVERED (`git ls-files`) so a new `*.spec.ts` is a hard CI
  failure unless assigned to a shard or named in `EXCLUDED` — no silent
  no-run. Coverage assertion is collect-all-violations: unassigned (the
  forbidden gap), double-assigned, phantom/stale, and bad-shard-name are each
  reported, then `exit 1`. `compose-smoke-matrix.test.mjs` is the `node --test`
  guard (run on the cheap `forbid-skip` job) that pins the invariant + proves the
  detectors fire. Two extra responsibilities: (1) it carries the per-shard
  `timeoutMinutes` ceiling on each emitted entry — the crawl shard's cap is
  derived from its own spec budget at the depth this event sweeps at
  (`lib/crawl-budget.mjs`; fail fast, release the concurrency slot, but always
  ABOVE the spec budget so the spec times out first), non-crawl shards keep 120
  (nightly full, `IS_SCHEDULE=true`) / 45 (PR/push lean); (2) it splits the
  partition into a REQUIRED `matrix` and an
  informational `matrix_informational` (the `GATE_EXCLUDED_SHARDS` coverage
  shards — today `shard-crawl`). The required `compose-smoke` aggregator
  `needs:` only the required matrix, so a crawl flake/hang reports its own
  visible `compose-smoke-shard-info (shard-crawl)` check but does NOT fail the
  required gate. Both matrices derive from the same `SHARDS` +
  `GATE_EXCLUDED_SHARDS`, so they can't drift.
  - Env: `MODE` (`verify` | `emit`; also `argv[2]`; default `verify`),
    `PLAYWRIGHT_DIR` (default `test/e2e/playwright`), `IS_SCHEDULE` (emit:
    `"true"` selects the full non-crawl timeout), `GITHUB_OUTPUT` (emit: the
    runner file the `matrix` / `matrix_informational` / `has_informational` /
    `gate_excluded` outputs are written to).

- **`assert-crawl-terminal.mjs`** — `e2e.yml`, the `crawl-terminal` job. The
  de-gated crawl lane's only reader. `compose-smoke-shard-info (shard-crawl)`
  is deliberately outside the required `compose-smoke` gate so a crawl hang
  cannot block a release — which also means nothing was reading its result, and a
  crawl killed by its own job cap reported `cancelled` and enforced NOTHING
  while the lane still looked present. This job asserts TERMINALITY, not
  correctness: the crawl shard must reach `success` or `failure`. `cancelled`
  (job cap hit, or the runner reclaimed it), `skipped` (never dispatched), and
  any unknown conclusion all fail with a message naming the depth, which
  surface pin went unenforced, and the two budgets from `lib/crawl-budget.mjs`
  to compare. It also fails when the setup job stopped emitting an
  informational matrix at all — an empty `has_informational` means the shard
  silently stopped existing, which is coverage loss disguised as a green lane.
  The one clean no-op is an event outside the crawl lane's scope: setup
  `skipped` behind a `compose-smoke-scope` that itself succeeded. A scope job
  that crashed leaves the crawl undecided, and that fails.
  - Env: `SCOPE_RESULT`, `SETUP_RESULT`, `HAS_INFORMATIONAL` (the setup job's
    output of the same name), `CRAWL_SHARD_RESULT` (the informational matrix's
    rolled-up result), `SWEEP_DEPTH` (`full` on schedule, else `lean` — names
    which pin was at stake in the failure message).
  - Exit: `0` when the crawl reached a verdict or was legitimately out of
    scope, `1` on any non-terminal outcome.
  - Exit: `0` clean / matrix emitted, `1` on any coverage violation or bad
    `MODE`.

- **`merge-crawl-slices.mjs`** — `e2e.yml`, the `compose-crawl-merge` and
  `dashboard-crawl-merge` jobs. Merges the per-shard crawl slice artifacts
  and applies the surface-inventory ratchet once: slice metadata must match
  the invocation, the shard indexes must form a unique cover, no surface may
  be claimed by two shards, and the merged set must equal the pinned
  `grafana-surface-inventory.<stack>.json` (a new surface or an unvisited
  pinned one is a violation).
  - Env: `CRAWL_SLICE_DIR`, `CRAWL_STACK` (both required), `SWEEP_DEPTH`
    (`lean` / `full`; defaults to the slices' own depth).
  - Exit: `0` on a clean merge, `1` on any violation or malformed input.
  - Tests: `merge-crawl-slices.test.mjs` (run in `ci.yml`).
- **`notify-nightly-failure.mjs`** — `e2e.yml`, the `nightly-health-notify`
  job (`schedule` trigger only). Reaching a real terminal `failure` instead of
  `cancelled` (the job above) is not the same as anyone SEEING that failure —
  the nightly trigger has no PR, no reviewer, nothing watching it by default,
  and a real nightly `failure` ran FOUR consecutive nights before anyone
  noticed, by accident (#1861's reopening comment). This rolls every terminal
  job the nightly produces (`compose-smoke`, `crawl-terminal`, `dashboard`,
  `dashboard-crawl-terminal`, `startup-bench`, `chaos`, `bwc-minio`) up with
  the same strict `!== 'success'` rule the aggregators use, and files (or
  comments on) a single tracking issue — matched by an exact, stable title so
  consecutive bad nights update the same issue instead of piling up
  duplicates — labelled `automated` + `area/ci` (both pre-existing labels; no
  new label to provision). A clean night with a tracking issue still open
  closes it, so a stale issue can't be mistaken for a live incident.
  `notify-nightly-failure.test.mjs` is the `node --test` guard (run on
  `ci.yml`'s scripts lane, even though the job itself only runs on
  `schedule`) — the roll-up/dedup logic is pure and unit-tested; a few
  regex-over-source cases additionally pin the job's `needs:` list and its
  `if: … && github.event_name == 'schedule'` guard, mirroring
  `crawl-frontier-workflow.test.mjs`.
  - Env: `REPO`, `RUN_ID`, `RUN_URL`, and one `RESULT_*` var per terminal job
    (`needs.<job>.result`).
  - Exit: `0` on a clean night (whether or not it closed a stale tracking
    issue), `1` when any job was not a clean `success`, or when a `gh` call
    itself fails.

- **`perf-guards-aggregate.mjs`** — `chdb.yml`, the `perf-guards` job. Rolls the
  sharded `perf-guards-shard` matrix up into the single status check branch
  protection and `release.yml`'s `RELEASE_REQUIRED_CHECKS` both resolve by exact
  text. The lane was one process profiling the whole TXTAR corpus serially;
  `TestCardinalityRatchet`'s runtime is a straight line in corpus size and the
  corpus is deliberately growing, so it walked from ~8 minutes to 867s against a
  900s budget in a single day (#2002). It cannot be parallelised in-process
  (chdb-go caches ONE session per process regardless of DSN and is not
  concurrency-safe — #1987), so the corpus is split across separate runner
  processes, which renames what GitHub posts: `perf-guards-shard (n)`, never
  `perf-guards`. An aggregator keeps the name, so no branch-protection entry
  moves when the shard count changes — per-shard required contexts would have to
  be added before they can first report (a window with the gate unenforced) and
  a stale one blocks every PR on a check that never arrives. The verdict is a
  strict `!== 'success'` on the matrix roll-up, which catches `failure`,
  `cancelled` (how a `timeout-minutes` kill is recorded) and `skipped` in one
  comparison. A docs-only skip is green only on TWO facts together — the
  `changes` job SUCCEEDED and it is the one that said `docs_only` — because a
  crashed `changes` job also skips the matrix, and that is a lane that failed to
  decide rather than one with nothing to do.
  `perf-guards-aggregate.test.mjs` is the `node --test` guard (run on `ci.yml`'s
  scripts lane) that pins both directions.
  - Env: `CHANGES_RESULT`, `DOCS_ONLY` (the `changes` job's output),
    `SHARDS_RESULT` (the matrix's rolled-up result).
  - Exit: `0` when every shard passed or the lane was correctly
    short-circuited, `1` otherwise.

- **`perf-nightly-selfcheck.mjs`** — `perf-nightly-selfcheck.yml`, the
  `perf-nightly-selfcheck (<clickhouse>)` matrix legs, one per server of
  `perf-nightly.yml`'s matrix. Each leg applies the mutations whose
  `clickhouse` lines include its server's, so the PREWHERE split is broken
  where the emitter places it (24.8, 26.8) and where ClickHouse does (25.9).
  #2437's periodic mutation-style self-check
  that the #2370 perf sentinel gates (`perf-nightly.yml`, and the smoke
  corpus) still catch a real regression: deliberately breaks each mechanism
  its `MUTATIONS` list names one at a time — among them
  `internal/chsql/rate_window_fanout_bound.go`'s `maxRateWindowFanoutRows`
  (1000x wider, defeating #2429's resource bound), `internal/engine/
  spill.go`'s `spillThreshold` (inflated, disabling the external-group-by/sort
  spill safety net), the emitter's PREWHERE split, its partition,
  `move_to_prewhere`'s auto range and the native-histogram analyzer hazard — and
  asserts the mutation's own recipe FAILS under each,
  via an exact-string replacement that throws if the target text has drifted
  rather than silently mutating nothing. A mutation counts as caught only
  when every sentinel it names reports a failed subtest, so a recipe that
  fails for an unrelated sentinel does not read as coverage. Reverts every mutation via `git checkout --`
  from a `finally` block, even on a crash; never commits or pushes. A gate
  that stays green through an injected regression is worse than no gate — it
  reads as coverage that is not there. `perf-nightly-selfcheck.test.mjs` is
  the `node --test` guard (run both inside the workflow's own recipe AND on
  `ci.yml`'s scripts lane, since this workflow has no `pull_request:`
  trigger at all): MUTATIONS is well-formed and its `find` text currently
  matches the checked-in source exactly once (the same drift check the
  script itself enforces, run here as a fast unit test rather than the next
  expensive real-ClickHouse self-check run), and `applyMutation`'s
  zero-or-multiple-occurrences drift detection is pinned against a temp
  file. The actual mutate-and-assert-caught path (needs Docker + real
  ClickHouse) is exercised only by the weekly workflow itself.
  - Env: `PERF_NIGHTLY_CH_IMAGE` (the leg's ClickHouse image; its tag's
    major.minor selects the leg's mutations).
  - Exit: `0` when every mutation of the leg was caught, `1` when the image
    is unset or no mutation applies to it, the working tree wasn't clean at
    the start, a mutation's target text was not found, or any mutation was
    not caught (the real bit-rot signal).

- **`perf-nightly-aggregate.mjs`** — `perf-nightly.yml`, the `perf-nightly`
  job: the context `release.yml`'s preflight waits on. Passes only when the
  `perf-nightly-sentinels` matrix (one leg per ClickHouse server) and the
  `perf-nightly-replays` job both succeeded — on a recalibration dispatch,
  when the `perf-nightly-calibrate` matrix succeeded instead — and writes each perf-nightly
  job's wall time of the run attempt to the step summary (a report; a
  failure to read it does not change the verdict). On a recalibration
  dispatch it also combines every leg's downloaded `nightly-rounds-*`
  artifact into one bound file (`go run ./test/perf/nightly/calibrate`),
  sets the step output `written` when that file exists to upload, and names
  every leg of the calibrate matrix whose rounds are missing.
  - Env: `SENTINELS_RESULT`, `REPLAYS_RESULT`, `CALIBRATE_RESULT`,
    `CALIBRATE` (`true` on a recalibration dispatch, which skips the
    sentinels and the replays), `GH_TOKEN`, `REPO`,
    `RUN_ID`, `RUN_ATTEMPT`; recalibrating, `ROUNDS_DIR` (the downloaded
    rounds) and `BASELINE_OUT` (the combined bound file).
  - Exit: `0` when both results are `success` and, recalibrating, every leg
    uploaded rounds and the combine wrote the bound file with no refused
    sentinel; `1` otherwise.
  - Tests: `perf-nightly-aggregate.test.mjs` (run in `ci.yml`).

- **`perf-nightly-step-summary.mjs`** — `perf-nightly.yml`, each
  `perf-nightly-sentinels (<clickhouse>)` leg, under `if: always()` after the
  test step. Renders the
  per-sentinel verdict JSON the Go test wrote into a Markdown table in the
  step summary, taking pass/fail from the JSON's own `Pass` field; a missing
  results file prints a notice.
  - Env: `PERF_NIGHTLY_RESULTS_JSON` (path to the results JSON).
  - Exit: always `0` (housekeeping; never gates).
  - Tests: `perf-nightly-step-summary.test.mjs` (run in `ci.yml`).
- **`notify-perf-nightly-selfcheck-failure.mjs`** — `perf-nightly-
  selfcheck.yml`, the `perf-nightly-selfcheck-health-notify` job (`schedule`
  trigger only). Third consumer of `lib/nightly-health-notify.mjs` (after
  `notify-nightly-failure.mjs` and `notify-perf-nightly-failure.mjs`) — same
  create/comment/close/no-op lifecycle, a third distinct stable title
  (`perf-nightly self-check found an injected regression was not caught`)
  and a distinct tracking issue (#2437, not #2370): a red run here means the
  self-check found the nightly gate silently stopped catching a regression,
  a strictly worse signal than perf-nightly's own tracking issue (a real
  regression the gate correctly caught) and never confused with it.
  `notify-perf-nightly-selfcheck-failure.test.mjs` is the `node --test`
  guard (run on `ci.yml`'s scripts lane, even though the job itself only
  runs on `schedule`), mirroring `notify-perf-nightly-failure.test.mjs`'s
  own shape.
  - Env: `REPO`, `RUN_ID`, `RUN_URL`, `RESULT_PERF_NIGHTLY_SELFCHECK`
    (`needs.perf-nightly-selfcheck.result`).
  - Exit: `0` when every mutation was caught (whether or not it closed a
    stale tracking issue), `1` otherwise, or when a `gh` call itself fails.

- **`perf-profile-aggregate.mjs`** — `perf-profile.yml`, the `profile` job. Same
  shape as `perf-guards-aggregate.mjs`, one level simpler: the corpus-wide
  fan-out PROFILE (breadth report, not a pass/fail assertion) was one job
  walking the whole TXTAR corpus serially, and 9 of the 11 most recent non-PR
  runs before a stopgap timeout doubling were killed by the job's own timeout
  as `test/spec` kept growing, with no error of their own (tsouza/cerberus#2375).
  It shards the SAME corpus through the SAME partition
  (`test/perf/profile.ProfileCorpusShard`) `perf-guards-shard` already uses, so
  `profile-shard (n)` — never `profile` — is what GitHub actually posts, and
  this aggregator keeps the required name. It has no `changes`/`docs_only`
  input (this lane is release-gated, not PR-gated, so its skip condition is
  simpler): a heavy run (push / schedule / dispatch / release PR) must see the
  matrix roll up to `success`, and an ordinary PR must see it `skipped`; any
  other combination means the two jobs' RUN_HEAVY gates drifted apart. On a
  green verdict the `profile` job goes on to run
  `go run ./cmd/perf-profile -merge '<dir>/*.json' ...` (see
  `cmd/perf-profile/report.go`) to fold the shards' JSON outputs into the one
  combined report + step summary the lane always produced.
  tsouza/cerberus#2426 added a THIRD input: `decide-run-heavy` (below) is now
  its own leading job, and a hard failure there (a real bug, not the
  gracefully-handled "source PR did not resolve" case) leaves RUN_HEAVY unset
  and `profile-shard` skipped — indistinguishable from an ordinary PR's
  legitimate no-op without checking `decide-run-heavy`'s own result first.
  `perf-profile-aggregate.test.mjs` is the `node --test` guard (run on
  `ci.yml`'s scripts lane) that pins both directions.
  - Env: `DECIDE_RESULT` (`needs.decide-run-heavy.result`), `RUN_HEAVY` (this
    job's own env value, sourced from `decide-run-heavy`'s output),
    `SHARDS_RESULT` (the matrix's rolled-up result).
  - Exit: `0` when decide-run-heavy succeeded and the shards rolled up the
    way RUN_HEAVY says they should, `1` otherwise.
- **`perf-profile-run-heavy.mjs`** — `perf-profile.yml`, the `decide-run-heavy`
  job's `decide run_heavy` step. A port of `coverage-run-heavy.mjs`'s #2416
  fix to a third lane (tsouza/cerberus#2426): skips perf-profile.yml's
  push-to-main run ONLY when it is redundant with a resolved, `release/*`-
  headed source PR that already ran the heavy profile and posted the
  `profile` check-run release-preflight.mjs's SOURCE-PR CREDIT will find.
  Runs as its OWN leading job (unlike `coverage-run-heavy.mjs`/
  `property-run-heavy.mjs`'s single-job shape) because `profile-shard`'s
  job-level `if:` — which skips the WHOLE 8-leg matrix, not just its steps —
  can only read a `needs` output, never a `steps` output from within its own
  job; see the script's own header for the full account.
  `perf-profile-run-heavy.test.mjs` pins the decision table; it runs inside
  `decide-run-heavy`'s own always-on "Test perf-profile run_heavy gate" step.
  - Modes: `verify` (loads the policy, no network) | `emit` (decide + append
    `run_heavy=true|false` to `GITHUB_OUTPUT`; calls the GitHub API only on a
    `push` event).
  - Env: `MODE` (also argv[2]), `EVENT_NAME`, `HEAD_REF` (pull_request only —
    perf-profile.yml carries no merge_group trigger), `GITHUB_SHA` /
    `GITHUB_REPOSITORY` / `GITHUB_TOKEN` / `GITHUB_API_URL` (push only),
    `GITHUB_OUTPUT`.
  - Exit: `0` always in `emit` mode (a resolution failure fails SAFE to
    `run_heavy=true`, logged via `::notice::`, never a hard failure); `1` on an
    unrecognised `MODE`.

- **`docs-only-filter.mjs`** — `./.github/actions/docs-only`, the composite
  every workflow with a docs-only short-circuit uses for its `changes` job
  (`ci.yml`, `compatibility.yml`, `chdb.yml`, `schema-integration.yml`,
  `strict-scan.yml`, `agpl-oracle.yml`). `MODE=filters` renders the
  `dorny/paths-filter` input — a `code` key matching `**` minus every
  `impact_selection.known_nonimpact_globs` entry of the lane registry — as the
  multi-line `filters` output; `MODE=compute` turns the filter's `code`
  verdict into `docs_only` (`true` only on a `pull_request` whose `code` came
  back `false`; every other event is `false`, so the heavy jobs run). The six
  workflows used to carry their own copies of the glob list and had drifted
  from the registry; `test/regression/docs_only_action_test.go` refuses an
  inline copy and pins the action's wiring.
  - Env: `MODE` (`filters` | `compute`), `CI_LANE_REGISTRY` (filters; default
    `.github/ci-lanes.json`), `EVENT_NAME` + `CODE_CHANGED` (compute),
    `GITHUB_OUTPUT`.
  - Exit: `0` with the output written; `1` on an unknown `MODE`, an
    unreadable registry, or an empty glob list.
  - Tests: `docs-only-filter.test.mjs` (run in `ci.yml`).

- **`chdb-run-heavy.mjs`** — `chdb.yml`, the `changes` job's `decide run_heavy`
  step. A port of `coverage-run-heavy.mjs`'s #2416 fix to a fourth lane
  (tsouza/cerberus#2426), replacing the inline shell branch the `compute`
  step used to compute `run_heavy` in (semantically identical to
  `scope-gate.mjs`'s `runsFullLane`, just hand-duplicated in shell). Skips
  chdb.yml's push-to-main run — for ALL six lanes `run_heavy` gates
  (`chdb-build`, `roundtrip` ×3, `perf-guards`/`perf-guards-shard`,
  `integration-<ql>` ×3) at once, since they all read the SAME `changes`
  output — ONLY when it is redundant with a resolved, `release/*`-headed
  source PR that already ran them heavy and posted their check-runs on its
  tip commit. Same decision table, same fail-safe default as every other
  #2416/#2426 lane; `docs_only` (computed in the same job) is untouched.
  `chdb-run-heavy.test.mjs` pins the decision table; it runs inside
  `changes`'s own always-on "Test chdb run_heavy gate" step.
  - Modes: `verify` (loads the policy, no network) | `emit` (decide + append
    `run_heavy=true|false` to `GITHUB_OUTPUT`; calls the GitHub API only on a
    `push` event).
  - Env: `MODE` (also argv[2]), `EVENT_NAME`, `HEAD_REF` (pull_request /
    merge_group only), `GITHUB_SHA` / `GITHUB_REPOSITORY` / `GITHUB_TOKEN` /
    `GITHUB_API_URL` (push only), `GITHUB_OUTPUT`.
  - Exit: `0` always in `emit` mode (a resolution failure fails SAFE to
    `run_heavy=true`, logged via `::notice::`, never a hard failure); `1` on an
    unrecognised `MODE`.

- **`chdb-roundtrip.mjs`** — `chdb.yml`'s `roundtrip (<ql>)` matrix job (logql,
  traceql) and its `roundtrip-promql-shard` job (promql). Runs one head's
  chDB-executing TXTAR walk: `./test/spec/<ql>/` (pre-optimizer) and
  `./internal/<ql>/` (post-optimizer plus the reference-engine parity). It
  replaces a bare `go test` line for two reasons that line could not express.
  First, an explicit per-process `-timeout`: without one every leg runs under
  `go test`'s own DEFAULT 10-minute watchdog, which is applied per test BINARY
  and is entirely independent of the job's `timeout-minutes`. The promql leg
  had been finishing inside 550-600s of that 600s budget for weeks and then
  crossed it, failing a PR on a walk that was still making forward progress —
  the timeout panic named a subtest one second old, at fixture 475 of 582.
  Second, an in-runner fan-out (`FANOUT`): the promql corpus outgrew what one
  runner's whole job can clear inside a sane timeout (582 fixtures then, 700+
  now), where logql's and traceql's whole JOBS finish in 173-181s, so promql
  is split across ~3 processes over the SAME `SPEC_SHARD_INDEX` /
  `SPEC_SHARD_COUNT` partition `just update-golden` already fans out on
  (`lib/golden-shards.mjs`, `test/spec/shard.go`). That in-runner fan-out has a
  hard ceiling of its own — chDB threads WITHIN a single query, so
  oversubscribing past ~3-4 processes on one 4-core runner hurts rather than
  helps (measured on the update-golden fan-out: 8 legs on an 8-core box came
  out WORSE than 4). tsouza/cerberus#2629 added a SECOND, outer axis for
  promql once that ceiling was hit for real: `ROUNDTRIP_SHARD_INDEX` /
  `ROUNDTRIP_SHARD_COUNT` (set only by `roundtrip-promql-shard`'s own matrix,
  one runner per shard) name the cross-runner shard this process owns, and
  `outerShardFromEnv` + `legCommands` compose that outer shard with the inner
  `FANOUT[ql]` fan-out into one combined `SPEC_SHARD_INDEX`/`COUNT` pair, so
  total parallelism is shard count × in-runner fan-out. logql and traceql never
  set the outer pair, so their partition is unchanged. A build-only `-run=^$`
  pass runs first, because Go's build cache dedupes stored output rather than
  concurrent work and multiple legs would otherwise compile the same two
  binaries at once on a cold runner. `chdb-roundtrip.test.mjs` is the
  `node --test` guard (run on `ci.yml`'s scripts lane); its load-bearing
  assertion reads `chdb.yml` and requires each job's per-process timeout to
  stay strictly BELOW that job's own `timeout-minutes`, because only `go
  test`'s own alarm prints the goroutine dump that names a wedged libchdb
  frame — a runner kill prints nothing.
  - Env: `QL` (`promql` | `logql` | `traceql`), `TAGS` (the leg's build tags),
    `ROUNDTRIP_SHARD_INDEX` / `ROUNDTRIP_SHARD_COUNT` (optional outer shard,
    both-or-neither), `GO` (test seam; default `go`).
  - Exit: `0` when every leg passed, `1` on a failed leg, bad input, or a
    half-declared outer shard.
  - Partition of the head's own top-level tests: every `SELF_SHARDING_TESTS`
    entry runs on every leg and takes its own slice of its cases; every other
    test runs whole on one leg. Each leg's package binaries start from their
    measured self-sharding slices, and the tests the committed weight ledger
    `WEIGHTS_LEDGER` (`test/chdb-roundtrip/promql-weights-baseline.json`)
    weighs above zero are placed heaviest first, each on the leg where its
    package's binary is lightest so far. A test the ledger weighs at zero or
    does not list is placed by a hash of its name. The leg notices every test
    the ledger does not list and every ledger entry naming no live test; a
    stale entry is ignored.
    `chdb-roundtrip.test.mjs` holds every promql leg's predicted slowest test
    binary within `LEG_BINARY_BUDGET_SECONDS`: on a runner
    `CI_RUNNER_SLOWDOWN` x `SLOW_RUNNER_FACTOR` times slower than the host the
    ledger was measured on, it still finishes inside `TIMEOUT_HEADROOM_SHARE`
    of the `-timeout`.

- **`chdb-roundtrip-weights.mjs`** — `just update-chdb-roundtrip-weights`.
  Regenerates the promql weight ledger with serial `go test -json` runs of
  `test/spec/promql` and `internal/promql`, under the `chdb.roundtrip-promql`
  lane's tags from `.github/ci-lanes.json`: one run times every
  non-self-sharding top-level test whole, then one run per global leg (the leg
  count `chdb.yml` runs) times each `SELF_SHARDING_TESTS` entry's slice under
  that leg's `SPEC_SHARD_INDEX` / `SPEC_SHARD_COUNT`. A run with a failing test
  writes nothing.
  - Env: `GO` (default `go`).
  - Exit: `0` once the ledger is written, `1` on a failed or incomplete run.

- **`go-test-fanout.mjs`** — `chdb.yml`, the `probe` job, through `just
  test-chdb`. Runs the `go test` invocation it is handed as arguments, with
  each package in its `FANOUT` table (`internal/api/prom`,
  `internal/api/tempo`, `internal/chsql`) split across that entry's
  `processes` concurrent processes: it resolves the package patterns with
  `go list` under the invocation's own `-tags`, lists each split package's
  top-level tests with `go test -json -list`, and partitions them into `-run`
  selectors balanced by measured time. Each entry's `testSeconds` records
  every test measured at `MEASURED_TEST_FLOOR_SECONDS` or more and
  `unlistedSeconds` the rest together; the partitioner places the longest
  test first, each onto the process with the least measured time so far
  (`lib/longest-first.mjs`, which `chdb-roundtrip.mjs` shares), and fails
  when `testSeconds` names a test `go test` does not list. The entries'
  `processes` add up to `PARTITION_PROCESSES`, one per vCPU of the `probe`
  runner beside the process that runs every other package, split so the
  slowest planned process is as short as it can be. A passed test without a
  `testSeconds` entry that ran `UNMEASURED_REPORT_SECONDS` or more raises a
  workflow warning naming it. A partition whose selector would pass
  the 64 KiB argument budget runs as one process per selector. Each process
  runs with `-json` and fails unless exactly the tests its selector names
  passed, each once, so a selector that matched nothing cannot pass. libchdb executes one query at a time
  per process, so a package's chDB suite is serial inside its own test binary
  and its whole wall-clock counts against the one `-timeout`; separate
  processes are the only parallelism it can get (#3674). Each process keeps
  the invocation's own flags, including `-timeout`. Output is buffered per
  process and printed in a group, titled with its exit code and wall-clock
  seconds, as soon as that process exits.
  `go-test-fanout.test.mjs` is the `node --test` guard (`ci.yml`'s
  `forbid-skip` job): every listed test lands in exactly one partition,
  partitions balance measured time rather than test count, every `FANOUT`
  package plans each process inside two thirds of `test-chdb`'s `-timeout`,
  the process split matches the `probe` runner's vCPUs and plans the least, a
  partition that runs none of its tests fails the script, and the `test-chdb`
  recipe routes through the script.
  - Args: `go test [flags] <./-relative packages>`, with flags in any of
    the `-name`, `--name`, `-test.name` spellings, `=value` or separate. The
    script sets `-run`, `-list` and `-json` itself, so they are rejected.
    `-skip` is rejected because the inventory would still list the skipped
    tests, `-bench` and `-fuzz` because they run what the inventory does not
    describe, and the output and profile flags (`-o`, `-outputdir`,
    `-coverprofile`, `-cpuprofile`, `-memprofile`, `-blockprofile`,
    `-mutexprofile`, `-trace`) because every process would write the same
    file.
  - Exit: `0` when every process passed; `1` on a failed process, a failed
    listing, or an argv it cannot run faithfully.

- **`roundtrip-promql-aggregate.mjs`** — `chdb.yml`, the `roundtrip-promql`
  job. Rolls the sharded `roundtrip-promql-shard` matrix (tsouza/cerberus#2629)
  up into the single `roundtrip (promql)` status check `release.yml`'s
  `RELEASE_REQUIRED_CHECKS` and `.github/ci-lanes.json` both resolve by exact
  text — the same shape as `perf-guards-aggregate.mjs` above, applied to the
  promql leg of `roundtrip (<ql>)` once its own in-runner fan-out ceiling
  forced a second, cross-runner axis of parallelism. The matrix children post
  as `roundtrip-promql-shard (n)`, never `roundtrip (promql)`, so without this
  aggregator the required name is never posted. The verdict is a strict
  `!== 'success'` on the matrix roll-up (catches `failure`, `cancelled` — how
  a `timeout-minutes` kill is recorded — and `skipped` in one comparison), and
  a docs-only/non-heavy skip is green only when the `changes` job actually
  decided that, never when it crashed before deciding.
  `roundtrip-promql-aggregate.test.mjs` is the `node --test` guard (run on
  `ci.yml`'s scripts lane) that pins both directions.
  - Env: `CHANGES_RESULT`, `DOCS_ONLY`, `RUN_HEAVY` (the `changes` job's
    outputs), `SHARDS_RESULT` (the matrix's rolled-up result), `SHARD_COUNT`
    (log line only).
  - Exit: `0` when every shard passed or the lane was correctly
    short-circuited, `1` otherwise.

- **`migration-e2e.mjs`** — `ci.yml`'s `lint` job (`MODE=verify`) and
  `migration-e2e.yml` (all four modes). The Layer-14 migration lane's
  coverage ratchet, tier-matrix emitter, scenario runner and lane roll-up.
  `TIER_JOBS` is the single table of which tiers `migration-e2e.yml` has a job
  for, each tier's ceiling, and whether that job is matrix-driven — tier0 is
  one generic runner fanned out by `strategy.matrix`; tier1 is a fixed stanza
  that raises a compose stack around the suite, so it is runnable but stays
  out of the emitted matrix (a tier1 matrix entry would run the tier-1 suite
  on a bare runner with no stack behind it). `MODE=rollup` folds the tier
  results: every tier `emit` selected must report `success` — `cancelled` and
  `skipped` included, which is exactly what a `contains(needs.*.result,
  'failure')` fold would wave through — and a tier that ran without being
  selected is reported too, since the job gate and the roll-up read the same
  `tiers` output and must not disagree. It consumes the
  JSON that `test/e2e/migration/cmd/scenarios` projects out of the Gherkin
  feature files — it never parses Gherkin itself, so exactly one Gherkin
  parser exists in the tree — and holds that scenario set to anchors derived
  LIVE from `docs/migration-testing.md`: the 26-story table in section 4, the
  Tier(s) column in section 6, and the archetype table in section 7 (which is
  cross-checked against the directories under `test/e2e/migration/archetypes`).
  Fifteen collect-all violation classes cover a stale/duplicate/missing story
  tag, a tier tag contradicting the doc, an unrecognised tag (the route by
  which `@wip` / `@skip` reach the ratchet), an unknown archetype, a Scenario
  with no `Then` (it asserts nothing), and a number or an operator in step
  text (an inline epsilon is a per-case allow-list; the arithmetic lives in
  Go). `test/e2e/migration/coverage-baseline.json` pins the aggregate
  scenario floor — raise-only, and growing coverage without raising it fails
  too, so the ratchet tightens instead of ossifying. It is NOT an allow-list:
  it names no story, and every structural class applies unconditionally to
  every scenario that exists. `migration-e2e.test.mjs` is the `node --test`
  guard (run on the required `lint` lane) that pins the doc parsers against
  the live doc and proves each detector fires.
  `MODE=attest` is the execution gate: `verify` walks feature FILES, so a
  scenario that never ran counts exactly the same as one that passed — the
  shape that let a branch report "30/30 across 26/26 stories; 0 violations"
  while its Tier-2 scenarios had been skipped by a `needs:` cascade.
  `MODE=run` therefore owns the path each tier's godog suite writes a
  cucumber-JSON run report to (via `test/e2e/migration/lib.SuiteFormat`, so a
  new tier is attestable by construction), each tier job uploads it, and the
  `migration-aggregate` job downloads them all and holds every counted
  scenario to *appeared in a report, every step passed*. It attests only the
  tiers `emit` SELECTED — the same `tiers` output the roll-up reads — so a
  narrowed dispatch is not failed by the tiers it deliberately skipped.
  `verify`'s notice reports enumerated and attested coverage as two different
  numbers. `test/e2e/migration/pass-assertions.pin.json` hashes every
  section-6 PASS cell: it does not forbid narrowing a PASS assertion, it
  forbids narrowing one *silently*, by making the re-pin a reviewed line in
  the same diff (there is deliberately no regeneration mode).
  - Env: `MODE` (`verify` | `emit` | `run` | `attest` | `rollup`; also
    `argv[2]`; default `verify`), `SCENARIOS_JSON` (default
    `build/migration-scenarios.json`), `STORIES_DOC` (default
    `docs/migration-testing.md`), `ARCHETYPE_ROOT` (default
    `test/e2e/migration/archetypes`), `FEATURE_ROOT` (default
    `test/e2e/migration/features`), `COVERAGE_BASELINE` (default
    `test/e2e/migration/coverage-baseline.json`), `PASS_ASSERTION_PIN`
    (default `test/e2e/migration/pass-assertions.pin.json`), `REPORT_DIR`
    (run/attest/verify's notice; default `build/migration-reports`), `TIER`
    (emit/run: `all` | `tier0` | `tier1` | `tier2`; default `all`), `STORY`
    (run/attest: a single MIG id), `CERBERUS_BIN` (run: a prebuilt binary,
    passed through to the suite), `GITHUB_OUTPUT` (emit: the runner file the
    `matrix` output is written to), `EXPECTED_TIERS` (rollup/attest: `emit`'s
    `tiers` output, verbatim), `SETUP_RESULT` / `RESULT_TIER0..2` (rollup).
    `MIGRATION_REPORT` is an OUTPUT, not an input: `MODE=run` exports it to
    the `go test` child as the absolute report path.
  - Exit: `0` clean, `1` on any coverage violation, an unattested scenario, a
    PASS-cell pin mismatch, an unknown `MODE`, a missing/malformed input, a
    requested tier the workflow has no job for, or a failed suite run.

- **`migration-artifact.mjs`** — `migration-e2e.yml`, the first step of every
  tier job (`migration-tier0` / `migration-tier1` / `migration-tier2`). The
  single decision point for *which cerberus the lane proves*, and the reason the
  lane can be pointed at a released artifact at all. Two inputs travel together
  and are the whole contract: supply both `cerberus_image` + `expect_version`
  (`release.yml` calls the lane this way, naming the image goreleaser just
  built) and the module pulls that image, `docker cp`s
  `/usr/local/bin/cerberus` out of it, and exports it as `CERBERUS_BIN`;
  supply neither (every PR / dispatch / push run) and it `go build`s the CLI
  from the tree instead. Supplying exactly one is an error, not a default — a
  half pair would run a source build under an artifact-shaped job name, which
  is the exact hollow green the module exists to prevent. The CLI is extracted
  FROM the image rather than from a release tarball so the binary the scenarios
  exec and the server the stack runs are the same bytes. Whichever binary it
  produced is then held to its expected version: the module runs `--version`,
  requires exit 0 and exactly one non-empty line, and string-compares it — a
  build that is not the build this run claims to drive fails here, before a
  single scenario runs, instead of passing thirty of them against the wrong
  artifact. The two paths carry different stamps by construction (`dev` for a
  bare `go build`, `e2e` for `Dockerfile.local`, `<version>` for a goreleaser
  build), which is what makes the probe a real discriminator; the same
  constants live in `test/e2e/migration/lib/provenance.go` for the Go side, and
  `test/regression/migration_tier1_test.go` holds every copy equal. The
  exported `CERBERUS_IMAGE` is what the tier-1/tier-2 compose stacks
  interpolate
  (`image: ${CERBERUS_IMAGE:-cerberus:migration-tier1${COMPOSE_PROJECT_SUFFIX:-}}`,
  `pull_policy: never`), and `CERBERUS_EXPECT_VERSION` is exported only on the
  image path — on the source path the CLI and the compose image are two
  different builds, so each is held to its own stamp rather than to a shared
  one. `migration-artifact.test.mjs` is a `node --test` guard on the required
  `lint` lane covering the plan resolver, including the mutation control that a
  half pair never yields a plan in either direction.
  - Env: `CERBERUS_IMAGE_INPUT` / `CERBERUS_EXPECT_VERSION_INPUT` (the two
    workflow inputs; both empty = build from source, both set = test that
    image, exactly one set = error),
    `GITHUB_ENV` (the runner file `CERBERUS_BIN` / `CERBERUS_IMAGE` /
    `CERBERUS_EXPECT_VERSION` are appended to), `COMPOSE_PROJECT_SUFFIX` (the
    per-checkout suffix the local image tag carries, so the tag this module
    names is the one the stack runs; empty in a CI checkout, which is what
    every CI checkout is — see `.github/scripts/compose-project-suffix.mjs`).
  - Exit: `0` once a binary exists and its `--version` matches, `1` on a half
    pair, a failed build / pull / extract, a `--version` that errors, prints
    nothing, prints more than one line, or prints the wrong stamp.
  - The image path acquires `cerberus_image` through `pullImageWithRetry` from
    `lib/registry.mjs`, without `acceptLocalCopy` — the point of the path is to
    exercise the RELEASED bytes, so falling back to a same-named image the
    daemon happens to hold is exactly the substitution this module exists to
    prevent.

- **`migration-cerberus-image.mjs`** — `just/migration.just`'s
  `migration-cerberus-image` recipe, extracted from its inline `if [ "$img" =
  "$local_tag" ]` body (issue #3099). The build-vs-pull decision `just
  migration-tier1-up` / `migration-tier2-up` call as a sub-invocation before
  every stack `up`: `CERBERUS_IMAGE` unset resolves to `MIGRATION_LOCAL_IMAGE`
  and builds it from `Dockerfile.local` through `build-with-registry-retry.mjs`
  (the one retry wrapper every image build in the tree goes through);
  `CERBERUS_IMAGE` set to anything else pulls that ref through `just
  _pull-retry`. `migration-cerberus-image.test.mjs` pins the decision,
  including the edge case of `CERBERUS_IMAGE` set to exactly the local tag
  (still the build path — a string-equality test, not an is-it-set check).
  - Env: `MIGRATION_LOCAL_IMAGE` (required), `CERBERUS_IMAGE` (optional).
  - Exit: the build or pull command's own status; `1` if `MIGRATION_LOCAL_IMAGE`
    is unset.

- **`migration-tier-seed.mjs`** — `just/migration.just`'s
  `migration-tier1-seed` / `migration-tier2-seed` recipes, folded into one
  tier-parameterized script (issue #3099) so Tier-2 reuses Tier-1's own
  default-archetype-list handling instead of a near-duplicate recipe. An
  explicit archetype argument seeds only that one; the empty default seeds
  every archetype `DEFAULT_ARCHETYPES[tier]` lists (Tier-1: `three-signal` +
  `kube-prometheus-stack`; Tier-2: `three-signal` alone, matching what
  `migration-tier2-seed` always hardcoded before this extraction). Manifest
  paths follow the existing convention every scenario reader hardcodes:
  `three-signal` writes the unsuffixed `manifest.json`, every other archetype
  writes `manifest-<archetype>.json`. `migration-tier-seed.test.mjs` pins the
  tier-to-defaults mapping, the manifest-path convention, and the `go run`
  argv construction.
  - Usage: `node .github/scripts/migration-tier-seed.mjs [archetype]`.
  - Env: `MIGRATION_SEED_TIER` (required; `tier1` | `tier2`).
  - Exit: the first failing seeder's own status; `1` for an unrecognised tier.

- **`migration-tier-logs.mjs`** — `just/migration.just`'s
  `migration-tier1-logs` / `migration-tier2-logs` recipes, folded into one
  tier-parameterized script (issue #3099) so Tier-2 reuses Tier-1's own
  `docker compose ps` + per-service `logs --tail` loop instead of duplicating
  its shape over a second compose file and a longer service list. Never fails
  on its own — every `docker` invocation runs the same way the replaced
  `|| true`-guarded bash did, since the CI job runs this on FAILURE, before
  teardown deletes the containers it reads from, and a dump must never itself
  turn a lane red or mask the real failure. `migration-tier-logs.test.mjs`
  pins the tier-label mapping, the whitespace-list parsing, and the
  `docker compose` argv construction (repeated `-f` per file, `--tail=N` per
  service).
  - Usage: `node .github/scripts/migration-tier-logs.mjs`.
  - Env: `MIGRATION_LOG_TIER`, `MIGRATION_COMPOSE_FILES` (whitespace-separated
    `-f` targets, in order), `MIGRATION_LOG_SERVICES` (whitespace-separated
    service names, in order), `MIGRATION_LOG_TAIL` — all required.
  - Exit: always `0`.

- **`dump-cluster-state.mjs`** — `e2e.yml` (the compose-smoke shards,
  `dashboard`, `chaos`, `bwc-minio`, `datashard` and
  `datashard-replica-affinity` jobs) and `compatibility.yml` (every harness
  job): the "dump state on failure" step, extracted from twelve inline
  `run:` blocks that had drifted in what they dumped and in the disk-full
  threshold they used. Purely diagnostic and always exits 0. With
  `NAMESPACE` set it dumps the k3d cluster — node conditions, all pods,
  namespace events, network policies, workloads, `describe pods`, and the
  current AND previous-container logs of EVERY pod in the namespace (never
  `logs deploy/...`, which picks one pod and hides a crash-looping
  replica); with `COMPOSE=true` it dumps `docker compose ps` plus the tail
  of every defined service's log; with neither, root-fs usage alone (the
  compatibility harness tears its own stack down). `SEED_LOG` names local
  log files to tail afterwards. Ends with two `::notice::` breadcrumbs:
  `infra:` on an affirmative disk-pressure signal (never the bare field
  names a healthy `describe nodes` prints) or root-fs usage at/above the
  single `DISK_FULL_PERCENT` (90 — the fraction the kubelet's own
  `nodefs.available < 10%` eviction signal keys on, chosen over the
  compatibility lanes' old "< 2 GB free" because a byte count is a
  different threshold on every runner size), and `resource:` on
  `Insufficient cpu/memory`, `FailedScheduling` or `OOMKilled`.
  - Env: `NAMESPACE` (optional), `COMPOSE` (optional, `"true"`), `SEED_LOG`
    (optional, whitespace-separated paths).
  - Exit: always `0`.
- **`dashboard-matrix.mjs`** — `e2e.yml`, the `dashboard-setup` job. The k3d
  twin of `compose-smoke-matrix.mjs`: single source of truth for how the
  `dashboard` (k3d) lane fans its Playwright spec set across a MODEST matrix
  (3) of isolated-k3d-cluster shards. The dominant cost is the crawl BFS — one
  indivisible async `test()`, the ~50min long pole — so the parallelism is
  COARSE: two smoke shards (non-crawl specs, `CRAWL_STACK` unset → `crawl/**`
  ignored) run CONCURRENTLY with a DEDICATED crawl shard (`CRAWL_STACK=k3d`,
  `SWEEP_DEPTH=full`). Splitting the crawl frontier itself is the follow-up.
  The `SHARDS` partition (each carrying `specs` + `crawlStack` + `runGoE2E`) +
  `EXCLUDED` list live in this module; specs are DISCOVERED (`git ls-files`) so
  a new `*.spec.ts` is a hard failure unless assigned or excluded — no silent
  no-run. Coverage assertion is collect-all-violations (unassigned,
  double-assigned, phantom/stale, bad-shard-name, and the "exactly one shard
  runs Go e2e" invariant), then `exit 1`. `dashboard-matrix.test.mjs` is the
  `node --test` guard (run on the cheap `forbid-skip` job) pinning the invariant +
  proving the detectors fire. k3d is heavy + flaky, so the shard count is kept
  deliberately small. Each emitted entry also carries a per-shard
  `timeoutMinutes`: the crawl shard gets the FULL-depth cap from
  `lib/crawl-budget.mjs` (this shard always sweeps `SWEEP_DEPTH=full`; fail fast,
  release the k3d concurrency slot, but above the spec budget so the spec times
  out first), the smoke shards keep their 75-min cluster-lifetime bound
  (`SMOKE_SHARD_TIMEOUT_MIN`).
  The `dashboard` aggregator is a branch-protection required check; the crawl
  shard runs only on schedule, dispatch, and release/* PRs, so it never gates
  an ordinary PR's merge-when-green.
  - Env: `MODE` (`verify` | `emit`; also `argv[2]`; default `verify`),
    `PLAYWRIGHT_DIR` (default `test/e2e/playwright`), `INCLUDE_CRAWL` (emit:
    `"true"` adds the crawl shard — schedule, dispatch, and release/* PRs),
    `INCLUDE_SPLIT` (emit: `"true"` fans the smoke shards over monolith AND
    split mode — same event set as `INCLUDE_CRAWL`), `GITHUB_OUTPUT`
    (emit: the runner file the
    `{include:[{name,specs,crawlStack,runGoE2E,timeoutMinutes}]}` matrix JSON is
    written to).
  - Exit: `0` clean / matrix emitted, `1` on any coverage violation or bad
    `MODE`.
- **`dependabot-tidy-nested-modules.mjs`** — `dependabot-tidy-nested-modules.yml`,
  a scheduled workflow. `test/oracle` is a nested Go module carrying
  `replace github.com/tsouza/cerberus => ../..`, so its module graph is
  entangled with the root's; a root-only Dependabot bump routinely leaves
  `test/oracle/go.mod`/`go.sum` stale and fails `ci.yml`'s "test oracle
  module" and "go.mod is tidy" steps. The script lists the open Dependabot
  Go-module PRs of this repository and, for each, fetches its branch into a
  git worktree of the default-branch checkout, runs `go mod tidy` in each
  nested module and, only if that produced a diff, commits and pushes a fixup.
  The checkout persists `RELEASE_PAT`, so the push starts the PR's checks
  without an approval; that secret is present only because a scheduled run is
  never Dependabot-triggered. A push rejected because the branch moved is left
  for the next run; one PR's failure does not stop the others. Pinned by
  `dependabot-tidy-nested-modules.test.mjs`, run from `ci.yml`.
  - Env: `GITHUB_REPOSITORY`, `GITHUB_TOKEN`, `PUSH_TOKEN_SET` (`"true"`;
    all required), `GITHUB_API_URL`, `WORKTREE_ROOT` (default `RUNNER_TEMP`),
    `NESTED_MODULE_DIRS` (space-separated, default `test/oracle`),
    `GIT_USER_NAME` / `GIT_USER_EMAIL` (default `github-actions[bot]`
    identity).
  - Exit: `0` every PR tidy, fixed, or moved since fetched; `1` on a missing
    input, an empty `RELEASE_PAT`, an API failure, or any PR whose fetch,
    `go mod tidy`, commit or push failed.
- **`dependabot-pr-title.mjs`** — `pr-hygiene.yml`, the `dependabot-title`
  job, which `pr-body` waits for. Rewrites a `dependabot[bot]` PR title whose
  squash subject (the title plus `(#N)`, composed by
  `commitlint-pr-title.mjs`'s `landingSubject`) is over the
  `.commitlintrc.json` `header-max-length`. Qualifiers are removed in a fixed
  order — `across N directories`, `in the <group> group`, `in /<directory>`,
  `from <old-version>`, then leading dependency-path segments (replaced by
  `...`) — stopping at the first form that fits; the prefix, the dependency
  and the target version always stay. `pr-body` then lints the repaired title
  in the same run. Pinned by `dependabot-pr-title.test.mjs`, run from
  `pr-hygiene.yml`.
  - Env: `PR_NUMBER`, `PR_AUTHOR`, `GITHUB_REPOSITORY`, `GITHUB_TOKEN`
    (required; reads the live title and edits it), `GITHUB_API_URL`,
    `COMMITLINT_CONFIG` (default `.commitlintrc.json`).
  - Exit: `0` skipped, already compliant, or rewritten; `1` when no rewrite
    fits, an input is missing, or the API call failed.
- **`pull-buildkit-image.mjs`** — `.github/actions/setup-buildx` (the composite
  every image-building job goes through). Acquires the BuildKit bootstrap image
  into the local docker daemon, with retry, before
  `docker/setup-buildx-action` boots a builder from it. The
  `docker-container` driver pulls `moby/buildkit:<tag>` single-attempt inside
  its own bootstrap — a step no `run:`-level retry can reach — so one reset
  connection to Docker Hub fails the job before a single image is built. buildx
  falls back to a locally present copy when its pull fails, which is what makes
  pre-acquiring it sufficient; the module therefore asserts presence in the
  daemon rather than a successful pull. The composite passes the same image ref
  to `driver-opts: image=…`, so the warmed ref and the booted ref cannot drift.
  A rate-limit refusal ends the loop immediately (after the local-image
  fallback, which is a pass regardless of why the pull failed).
  - Env: `BUILDKIT_IMAGE` (required — image ref to acquire),
    `BUILDKIT_PULL_BACKOFF_SECONDS` (optional; default `3` — linear backoff
    step, attempt N sleeps N × this).
  - Exit: `0` when the image is in the local daemon, `1` when it is not.
- **`compose-pull-images.mjs`** — the Justfile (`_compose-pull-retry`, used by
  `migration-tier{1,2}-up`), the three `compatibility/*/scripts/run-*.sh`
  harnesses, `e2e.yml`'s two compose-smoke jobs, and `bench/histogram/run.sh`.
  Acquires every image a compose stack FETCHES,
  before `docker compose up` reaches for them. Two decisions carry the module.
  What is fetchable is read off the compose model's `build:` sections
  (`docker compose config --format json`, compose's own `--ignore-buildable`
  semantics) and never inferred from daemon state — absence from the daemon
  means "not built yet" as often as "not fetched yet", and pulling Tier-2's
  built-during-`up` `dead-end-receiver` from a registry that serves it nowhere
  failed a lane five attempts deep (run 30281594098). And the fetch itself is
  `docker pull`, because compose's pull path does not carry the credentials
  `docker login` wrote (issue #1565). An image already in the daemon is skipped,
  which is what `--policy missing` did.
  - Args: the compose files the lane brings up (each becomes a `-f`), then
    optionally `--` and the service names to narrow the model to. Pass the
    services when a stack starts one SEPARATELY because its failure is
    tolerated (`bench/histogram`'s `mimir`, brought up with `|| MIMIR_OK=0`);
    folding such an image into the core stack's pre-pull would turn a tolerated
    failure into a hard one.
  - Env: `COMPOSE_PULL_BACKOFF_SECONDS` (optional; default `3`).
  - Exit: `0` when every fetchable image is in the local daemon, `1` otherwise.
  - Gated by `compose-pull-images.test.mjs` on the required `check` lane (the
    model → image-set decision, including the built-service shapes the live tree
    does not yet contain) and by
    `test/regression/justfile_pull_retry_test.go`, which drives the module over
    the REAL `test/e2e/migration` compose files with a stub `docker`, pins the
    pulled set exactly, and scans the whole tree — Justfile recipes, shell
    scripts, workflow files — so no unit can bring a compose stack up without
    pre-pulling through this module first.
- **`build-with-registry-retry.mjs`** — the Justfile (`e2e-up`, `e2e-bwc-up`,
  `migration-cerberus-image`, `migration-tier{1,2}-up`), `e2e.yml`'s
  compose-smoke shards, the three `compatibility/*/scripts/run-*.sh` harnesses,
  and `bench/histogram/run.sh`. Runs an image-building command (`docker build` /
  `docker compose up|build`), retrying it when — and only when — its output
  names a registry or network fault. It exists because a build's BASE images are
  resolved by BuildKit *during* the build, so no host-side pre-pull protects
  them: a Docker Hub 429 on `golang:1.26` (the `FROM` of `Dockerfile.local`)
  failed `e2e` and `migration-e2e` on main with `unexpected status from HEAD
  request … 429 Too Many Requests`. The retry wraps the command rather than
  pre-pulling the ref because the built-in `docker` driver resolves `FROM` from
  the daemon's image store while the `docker-container` driver
  (`.github/actions/setup-buildx`) never does — a pre-pull would protect some
  lanes and silently protect nothing in the rest. Unlike the bootstrap pull
  there is no local-image fallback: a tag an earlier run left in the daemon
  attests nothing about this tree, and a build failure that is not a registry
  failure fails on the FIRST attempt so a real break is never retried into
  invisibility. A rate-limit refusal fails on the first attempt too, for the
  opposite reason: the retry cannot work and the attempts themselves are what
  keep the quota window open (issue #1561). Takes the command as its trailing
  argv, so the Justfile's host-side pulls route through it as well and inherit
  the same three-way classification.
    It also resolves the base images themselves, which retry alone cannot do: a
    refusal that repeats every attempt is not a transport fault, and the wrapper
    correctly declines to retry it. Before running the command it sets each name
    in `lib/mirror.mjs`'s `buildBaseImageArgs` — one build arg per base image —
    to that image's mirror ref when the mirror answers, and to the upstream ref
    when it does not, so a `FROM ${GO_IMAGE}` resolves through GHCR without any
    Dockerfile naming a package an outside contributor cannot read (issue
    #1576). Every build site in the tree passes the arg through, so the wrapper
    is the single place the decision is made.
  - Env: `IMAGE_BUILD_RETRY_BACKOFF_SECONDS` (optional; default `10` — linear
    backoff step, attempt N sleeps N × this; the Justfile's pull recipes pass
    `3`). `GO_IMAGE` (optional) — the Go toolchain base ref. Normally unset and
    computed as above; an explicit non-empty value is left alone, so a caller
    can pin a base image without the mirror overriding it.
  - Exit: `0` on success; the command's own status when it failed for a reason
    another attempt cannot clear (a genuine failure, or a rate-limit refusal);
    `1` when the retry budget is spent on transport faults.
- **`pull-images.mjs`** — the Justfile (`_pull-retry`, which the k3d e2e
  recipes and the `-tags=integration` ClickHouse lanes go through). Acquires a
  NAMED list of images, where `compose-pull-images.mjs` acquires the list a
  compose model implies. The two shapes are the same policy from a different
  source of truth: `k3d image import` and testcontainers just know their refs.
  It exists so `_pull-retry` stops hand-rolling `docker pull` in a shell loop —
  a hand-rolled loop reaches Docker Hub directly, so it never consults the GHCR
  mirror and spends the quota the mirror exists to stop spending. The refs are
  acquired through `pullImages`' bounded pool. The first failure stops the
  pool from starting another pull (in-flight ones finish): the lane cannot
  start without the image, and a further pull into a spent quota only deepens
  the deficit for every concurrent job. The run then fails with one error
  naming every failed ref and every ref left unstarted.
  - Args: the image refs to acquire.
  - Env: `IMAGE_PULL_BACKOFF_SECONDS` (optional; default `3`);
    `IMAGE_PULL_EXCLUDE` (optional; whitespace-separated `lib/image-globs.mjs`
    patterns to skip — the bwc / datashard recipes pass the standalone
    `clickhouse/clickhouse-server:*-alpine` image their kustomization never
    applies, the same pattern `k3d-image-import.mjs` takes as
    `IMAGE_IMPORT_EXCLUDE`, instead of a hand-rolled `case … continue` loop
    around `_pull-retry`).
  - Exit: `0` when every non-excluded ref is in the local daemon, `1` as soon
    as one is not.
- **`wait-container-ready.mjs`** — `e2e.yml`, the `startup-bench` job's `Wait
  for ClickHouse` step. Polls `docker exec <container> wget --spider <url>`
  through `lib/poll.mjs` until the endpoint answers inside the container, and
  prints the container's log tail on the deadline; replaced an inline
  `for i in $(seq …)` loop.
  - Env: `CONTAINER`, `URL` (required); `DEADLINE_SECONDS` (default `120`),
    `POLL_INTERVAL_SECONDS` (default `5`).
  - Exit: `0` once the probe answers; `1` on the deadline or a missing input.
  - Tests: `wait-container-ready.test.mjs` (run in `ci.yml`, with a stub
    `docker` on PATH).
- **`assert-gate-suites-wired.mjs`** — `ci.yml`, the `lint` job. Enumerates
  every `.github/scripts/**/*.test.mjs` on disk and every literal
  `node .github/scripts/run-node-tests.mjs <path>...` invocation across
  `.github/workflows/`, and fails on any suite no workflow runs. It also fails
  on any bare `node --test <suite>` in `.github/workflows/` or `just/`.
  - Env: `REPO_ROOT` (default cwd), `SCRIPTS_DIR` (default
    `.github/scripts`), `WORKFLOW_DIR` (default `.github/workflows`),
    `JUST_DIR` (default `just`).
  - Exit: `0` when every suite is invoked through the wrapper, `1` otherwise.
  - Tests: `assert-gate-suites-wired.test.mjs` (run in `ci.yml`).
- **`run-node-tests.mjs`** — every workflow step and just recipe that runs a
  suite. Runs `node --test` over the named suites between
  `::stop-commands::<token>` and `::<token>::` (random token per run), so the
  `::error::` / `::warning::` / `::notice::` lines a suite's failure-path cases
  print stay log text instead of becoming annotations. The child runs without
  `NODE_TEST_CONTEXT`, which would otherwise make it skip every file. A failed
  run prints one `::error::` naming its suites after the resume marker.
  - Usage: `node .github/scripts/run-node-tests.mjs <suite.test.mjs>...`
  - Env: `GITHUB_ACTIONS` (`true` prints the markers).
  - Exit: the exit code of `node --test`; `1` when no suite is named or the
    child is killed by a signal.
  - Tests: `run-node-tests.test.mjs` (run in `ci.yml`).
- **`assert-image-jobs-authenticate.mjs`** — the required `check` lane. Fails
  when a job that acquires an image has not logged in to the registry it
  acquires from. An anonymous pull is not an error: it succeeds until the shared
  per-runner-IP quota happens to be spent, and then surfaces as a 429 in an
  unrelated lane, which is why the mirror shipped and three jobs were still on
  the anonymous path afterwards — nothing in CI was asking the question.
  - Resolves what a step DOES rather than what it says: through `just` recipes
    and their variables, through the `.mjs` modules and the commands they spawn,
    through a local composite action's own steps, and through `docker compose`
    and `k3d`. Grepping for `docker pull` would see almost none of it.
  - "Logs in" is not "uses `docker/login-action`". A `run:` step whose script
    spawns `docker login` counts, with the registry read off the step's `env:`
    (unset means Docker Hub, matching `docker login` itself) — so
    `registry-login.mjs` is a login on the same terms.
  - There is no allow-list and no exempted job name. The one shape that looks
    like an acquisition and is not — this lane's own `node --test` of a module
    that pulls images, directly or through `run-node-tests.mjs` — is excluded
    because `node --test` imports a module and runs its tests rather than its
    CLI, which is a fact about the command and holds for every module.
  - Presence is not order. R5 requires the `ghcr.io` login to run BEFORE the
    Docker Hub one where a job has both: every login is a hard gate, so
    authenticating the fallback ahead of the primary path is what let a Docker
    Hub outage kill `compatibility/promql-surface` before the mirror holding
    every image it needed was contacted (run 31148765992, issue #1933).
  - R6 requires `ON_TRANSPORT_FAULT: fail` on a Docker Hub login exactly when
    the job holds registry **write** permission, and forbids it otherwise. The
    permission is what separates a producer from a consumer: a job writing to a
    registry cannot be served by a mirror, and one only reading from it must not
    quietly opt itself back out of surviving an outage.
  - Env: `WORKFLOW_DIR` (optional; default `.github/workflows`), `REPO_ROOT`
    (optional; default the working directory).
  - Exit: `0` when every acquiring job is authenticated, `1` on a violation, on
    a reference that resolves to nothing, or when no acquiring job is found at
    all — a scan that reads nothing must not report the same green as a clean
    tree.
  - Gated by `assert-image-jobs-authenticate.test.mjs`, which strips a login
    step out of the real workflow text and asserts each rule goes red. A gate
    that cannot fail is a gap, not coverage.
- **`go-module-fetch.mjs`** — the warm step inside `./.github/actions/setup-go`,
  and `mutation.yml`'s `go install` of the gremlins fork. Runs ONE fetch-only Go
  command under `lib/registry.mjs`'s retry policy, because the Go module
  resolver does not retry past a dropped HTTP/2 frame: a single `INTERNAL_ERROR;
  received from peer` in a ~340-module download stream kills the job (runs
  33080257221 / 33084966918 / 33093118010).
  - A bare invocation runs `go mod download` in the working directory. For a
    `go 1.17`-or-later module that is exactly go.mod's explicit requirements,
    `// indirect` entries included — verified to cover the three modules whose
    fetch actually failed — so `all`, which adds the test dependencies OF
    dependencies, buys nothing.
  - It cannot mask a real failure, and each layer is asserted on the ATTEMPT
    COUNT rather than the exit code. (a) `isFetchOnly()`, checked inside
    `runWithRetry` itself, refuses anything but `go mod download` / `go
    install` / `go mod tidy` (which resolves and fetches but compiles nothing),
    so `go test`, `go list`, `go build`,
    `just` and `gremlins unleash` are unwrappable by construction and still fail
    on attempt 1. (b) A retry requires an `isTransientRegistryFailure()` match,
    which a Go compile error never gets. (c) The never-retry set above is asked
    first and wins even when the output also names a transport fault.
  - Args: nothing, or `-- <command>` to wrap an explicit fetch.
  - Env: `GO_FETCH_BACKOFF_STEP_SECONDS` (optional; default `3`).
  - Exit: the wrapped command's status; `1` when handed a command that is not
    fetch-only.
  - Gated by `go-module-fetch.test.mjs`, whose positive fixtures are the
    verbatim stderr of the runs above.
- **`assert-go-setup-hardened.mjs`** — the required `check` lane. No job may
  reach the point where setup-go's post-job step archives the module cache with
  an EMPTY GOMODCACHE. `actions/setup-go` saves that cache keyed on go.sum, only
  on a primary-key MISS, and without checking that there is anything to save —
  so a Go-less job with `cache: true` can archive an empty one on
  `refs/heads/main`, after which every job (and every PR ref falling back to
  main's scope) restores nothing, declines to save, and re-downloads the whole
  graph until the next go.sum bump. Run 32705099037 did exactly that, in 35
  seconds, with a 7,616-byte archive.
  - **R1** A step reaching `actions/setup-go` directly must set `cache: false`
    as a LITERAL. The rule is keyed on the mechanism: a step that never saves
    the shared cache cannot poison it, so it is outside the rule's subject
    rather than exempted from it. Everything that CAN write that cache goes
    through `./.github/actions/setup-go`, where the warm step is unconditional.
  - **R2** A job holding such a step must also run `go-module-fetch.mjs`.
    Opting out of the cache is not opting out of the fetch.
  - **R3** No composite action other than the wrapper may use the Action at all
    — there is no job scope there in which R2 could be satisfied.
  - **R4** The wrapper exists, delegates, warms, and its warm step carries no
    `if:`. A conditional warm leaves the hole open.
  - **R5** At least one step actually uses the wrapper.
  - Why R1 takes a literal rather than an input: `update-golden.yml`'s three
    regenerating jobs check out target-branch code under the default branch's
    privileges, and `cache: false` is what stops that code persisting bytes into
    later workflows. Routed through the composite the value reaches the Action
    as `${{ inputs.cache }}`, which no static analysis can resolve, and CodeQL's
    `actions/cache-poisoning/poisonable-step` query then reports all three jobs
    as poisonable. A trust boundary has to be legible to a reader and to a
    scanner. The gate never demands `cache: true`.
  - There is no allow-list. The one file permitted to name `actions/setup-go`
    unconditionally is permitted by identity — it is the wrapper's own
    `action.yml`, the definition site, which cannot be a call site of itself.
  - Env: `WORKFLOW_DIR` / `ACTIONS_DIR` / `REPO_ROOT` (all optional).
  - Exit: `0` when every rule holds, `1` on a violation or when NO call site
    uses the wrapper at all.
  - Gated by `assert-go-setup-hardened.test.mjs`, which reverts a call site in
    the real workflow text, templates a `cache:` value, strips a warm step, and
    makes the wrapper's warm step conditional, and asserts each goes red.
- **`mirror-images.mjs`** — `mirror-images.yml` (daily cron, `workflow_dispatch`,
  and pushes to the mirror's own files). Copies every ref in `lib/mirror.mjs`'s
  inventory into cerberus's GHCR namespace with `docker buildx imagetools
  create`, which transfers the manifest LIST between registries — every
  architecture, the original digests — without materialising layers on the
  runner. `docker pull && docker tag && docker push` would flatten a multi-arch
  image to the runner's architecture, which is how a mirror silently starts
  serving amd64 to an arm64 consumer. A failure here is FATAL, unlike a miss on
  the consumer side: consumers fall back to upstream because failing a lane over
  a perfectly reachable image would be worse than the problem the mirror solves,
  and that tolerance is only honest if completeness is asked somewhere it can be
  answered. `TestMirrorInventoryCoversEveryUpstreamImage` closes the other
  direction on the required `check` lane — a new upstream image in the tree
  fails there rather than quietly never being mirrored. A ref in
  `retainedImages` is not copied — its upstream serves nothing — but read back
  at its pinned digest, and a copy that no longer resolves fails the job.
  - Args: `--list` prints the upstream→mirror plan and copies nothing.
  - Env: `IMAGE_MIRROR_REGISTRY` (optional; a scratch namespace to copy into
    while changing the job — unset in CI), `GITHUB_STEP_SUMMARY` (optional;
    appended with the per-image outcome table).
  - Exit: `0` when every inventoried image is in the mirror (copied, or
    retained and resolving at its pinned digest), `1` otherwise.
  - Gated by `mirror-images.test.mjs` on the required `check` lane, which pins
    the inventory→ref mapping and rejects two upstream refs colliding on one
    mirror ref — the one mirror bug that presents as a WRONG image rather than
    as a miss.
  - Every copy is read back with `imagetools inspect` before it counts as
    mirrored. "The copy command exited 0" and "a consumer can resolve this ref"
    are different claims, and the difference is invisible downstream: an
    unresolvable mirror is a miss, and a miss falls back to Docker Hub.
- **`registry-login.mjs`** — every login step in every workflow. `docker
  login` under the same retry policy every other registry interaction here has.
  It exists because `docker/login-action` has no retry input and the workflow
  died on its first real run (30724446834) with `context deadline exceeded` on
  the `/v2/` handshake, before pulling anything — so the mirror shipped inert
  while the PR merged green, and every lane silently fell back to Docker Hub.
  The classification is not re-implemented: it imports `lib/registry.mjs`'s
  classifiers, so a login inherits the same verdicts a pull gets. Four classes,
  asked in this order — a quota refusal fails on the first attempt (retrying
  spends the window it was refused for), a rejected credential fails
  immediately (wrong on attempt 1 is wrong on attempt 5), a transport fault
  retries, anything else is fatal rather than retried five times and read as
  flake.
  - A spent TRANSPORT-fault budget on **Docker Hub** does not fail the job: it
    exports `CERBERUS_REGISTRY_MIRROR_ONLY=1` through `$GITHUB_ENV` and exits 0,
    downgrading the job to mirror-only (see the registry-policy section above).
    That is a narrowing, not a tolerance — a quota refusal and a rejected
    credential still fail on the first attempt, a login to any other registry
    still fails outright, and every later acquisition either comes from the
    mirror or fails loudly naming the image it wanted.
  - Env: `REGISTRY` (blank/unset means Docker Hub, matching `docker login`'s own
    default), `USERNAME` (required), `PASSWORD` (required; passed on stdin,
    never argv, so it cannot reach a process listing),
    `REGISTRY_LOGIN_BACKOFF_STEP_SECONDS` (optional; default `2` — attempt N
    waits N × step), `ON_TRANSPORT_FAULT` (optional; `mirror-only` by default,
    `fail` for the two jobs Docker Hub is not a fallback for — an unrecognised
    value exits rather than silently taking the permissive branch), `GITHUB_ENV`
    (runner-provided; the channel the mirror-only flag is exported through).
  - Exit: `0` on a successful login and on a Docker Hub transport fault that
    downgraded the job; `1` on any class that is not retried, on a transport
    fault that outlived every attempt without downgrading, and on an
    `ON_TRANSPORT_FAULT` value that is neither of the two.
  - Gated by `registry-login.test.mjs` on the required `check` lane, which pins
    the ORDER rather than the patterns: three of the four classes can match the
    same output, and each wrong order fails silently in its own way. It also
    pins the downgrade by DENYING each of its three conditions in turn, because
    the risk is a downgrade that happens where it must not. The end-to-end half
    is `test/regression/mirror_only_downgrade_test.go`, which drives this script
    and `pull-images.mjs` in sequence against a stub `docker` that answers every
    Docker Hub call with the outage's own error text.

- **`golden-update.mjs`** — no workflow. This one is invoked by
  `just update-golden <shard>...`, the local regeneration recipe, and it is
  listed here because it is the only script in this directory a contributor runs
  by hand. It regenerates just the artefact groups the caller named, in the stage
  order the shard table encodes (`solver` / `migration` / `parity` ahead of the
  fixture-golden body, `cardinality` after it), and refuses to start when those
  shards do not cover what the branch's own diff implies has gone stale. That
  refusal is what makes sharding safe: the recipe used to regenerate everything
  unconditionally because of #1573, where a contributor repaired one artefact,
  saw zero remaining churn, and met a red lane on a different one. CI can only
  detect that drift — the harness refuses to rewrite a golden when `CI` is set —
  so the coverage has to be computed locally, before the run.
  - Env: `GOLDEN_SHARDS` (required; space/comma separated, or `all` — empty is an
    error that prints the vocabulary, there is deliberately no default),
    `GOLDEN_UPDATE_BASE_REF` (optional; a ref whose merge-base with HEAD is
    the base — never the ref's tip — default `origin/main`; an unresolvable
    merge-base is an error), `GOLDEN_UPDATE_CHANGED_FILES` (optional; replaces the
    git-derived file list, which is how the regression pin drives the check over
    a synthetic diff), `GOLDEN_UPDATE_CHECK_ONLY`, `GOLDEN_UPDATE_PRINT_PLAN`,
    `CHDB_INSTALL_PATH`, `JUST_EXECUTABLE`.
  - Exit: `0` on a clean regeneration; `1` on an empty or unknown shard set, a
    coverage violation, a missing `libchdb.so`, or the first shard that fails.
  - `lib/golden-shards.mjs` owns the vocabulary and both staleness derivations —
    per-fixture baselines resolve their own shard ids back to the corpus that
    explains the most of them, and code inputs come from `go list -deps -test`.
    Neither relation is written down as a table of paths;
    `test/regression/golden_shard_coverage_test.go` pins that, along with the
    check firing in both directions.
  - Before running the LOCAL `just update-golden <shard>...` recipe by hand,
    `GOLDEN_UPDATE_CHECK_ONLY=1 GOLDEN_SHARDS=<any one shard name> node
    .github/scripts/golden-update.mjs` is a seconds-long, chDB-free dry run of
    this same check, and a failure's `run: ...` line is the exact command to
    retype. A single `internal/promql` or `internal/chplan` change routinely
    implies most or all of the other shards; verified directly (`go list
    -deps -test`), that is real coupling — `internal/chplan` is the shared IR
    nearly every generator's package closure reaches, and several generators'
    own test files import `internal/promql` directly — not this check
    over-firing. There is no need to run this before dispatching
    `update-golden.yml`, though: that workflow's own `plan` job (see
    `manual-golden-update.mjs` below) computes and merges in the same implied
    set automatically, so a narrow `-f shards=` guess there no longer costs a
    round trip to correct.

- **`manual-golden-update.mjs`** — `update-golden.yml`, the trusted controller
  for manually regenerating selected shards on an existing same-repository PR
  branch. The dispatch accepts `shards` and `branch`; generation runs as a
  read-only matrix and uploads one patch per shard, then one publisher validates
  that the branch has not moved, applies only shard-owned paths, commits once and
  pushes once. Later-stage rows regenerate selected predecessor shards as local
  context, so `cardinality` observes newly generated fixture SQL without letting
  a matrix leg publish or letting duplicate predecessor output enter its patch.
  The workflow rejects the default branch and requires `RELEASE_PAT`: a push
  made with the default `GITHUB_TOKEN` would not trigger the target PR's checks.
  `buildPlan` treats the dispatched `shards` as a FLOOR, not the final answer:
  it merges in whatever `impliedShards` (`lib/golden-shards.mjs`) says the
  target branch's own diff needs before building the matrix, so a dispatch
  that under-names the shard set still regenerates everything on the first
  try — a `::notice::` names what got added. This is the opposite choice from
  `golden-update.mjs`'s LOCAL recipe (which still refuses and prints the exact
  command instead of silently doing more): there, a contributor is standing by
  to read a refusal and retype it in seconds; here, a CI dispatch that fails
  the old coverage check three stages downstream, after the matrix already
  ran short, cost a ~15-minute round trip for an answer the dependency graph
  already had.
  `cardinality` is the one exception to "one shard, one matrix row" (#2341):
  `buildPlan` excludes it from `matrix.include` and reports it separately (which
  OTHER selected shards its legs need regenerated first), because its own
  regeneration is CI-matrix-sharded across `cardinality-leg` / `cardinality-seal`
  jobs rather than run as a single row — see those jobs' comments in
  `update-golden.yml` and `cardinality-baseline-update.mjs`'s header. Those jobs
  still finish by calling this same controller's ordinary `MODE=package`
  (`SHARD=cardinality`), so `publish` needed no cardinality-specific code at all.
  `post-merge-drift.yml` (#2635) reuses `MODE=package` and `MODE=apply-legs`
  for the identical `cardinality-leg`/`cardinality-seal` split on its own
  diff-only path — that workflow never dispatches `MODE=plan` or
  `MODE=apply-push` at all, since it has no branch to plan against and nothing
  to push; it only ever packages one leg's slice and applies every leg's patch
  back together before diffing the result.
  - Env: `MODE` (`plan`, `package`, `apply-push`, `apply-predecessors`,
    `apply-legs`) plus the mode-specific inputs documented at the top of the
    script.
  - Exit: `0` only for a valid plan, a shard-owned patch, or an atomic publish;
    branch movement, missing/duplicate patches, unexpected paths and unsafe refs
    fail closed before the push.

- **`update-golden-guard.mjs`** — `update-golden-guard.yml`, the PR check
  (Info-only today — see `docs/test-strategy.md`'s CI-gate inventory) that
  closes issue #2350: PR #2347 merged (deleting its branch, per this repo's
  `--delete-branch` convention) while its own `update-golden.yml` dispatch was
  still regenerating, and the publish job's `assertTargetUnmoved` correctly
  refused to push into a branch that no longer existed — silently losing the
  already-computed, correct regenerated diff. On `pull_request` the check takes
  ONE snapshot of the `update-golden.yml` runs `requested`/`queued`/
  `in_progress` against the PR's own branch and fails fast if one targets it,
  never reading that run's conclusion — a dispatch that finished, however it
  concluded, is no longer a race hazard for the snapshot. The `workflow_run`
  trigger is what flips the failed-fast check back without a new push.
  - Finding which branch an in-flight run targets at all needs a workaround:
    the Actions run-list API never exposes `workflow_dispatch` inputs, only
    `head_branch` — which for a dispatch is the ref the workflow was
    triggered FROM (always `main`), never the `-f branch=` target.
    `update-golden.yml` stamps `run-name: update-golden[${{ inputs.branch }}]`
    for exactly this reason; the API surfaces that as `display_title`, and
    `runTargetsBranch()` is the one place that shape is parsed.
  - Three triggers, one question. `pull_request` is the snapshot above.
    `workflow_run` (requested/completed, on `update-golden` itself) covers a
    dispatch made after the PR's check already went green — or already failed
    fast — which fires no new `pull_request` event: it finds the open PR(s)
    whose head branch the dispatch targets and CREATES a fresh
    `update-golden-guard` check-run on each head SHA through the Checks API —
    the same object, name and app as the `pull_request` job's own check-run,
    so GitHub's newest-check-run-wins rule supersedes it (a commit status under
    the same name would not: statuses and check-runs are distinct objects, and
    a `success` status leaves a `failure` check-run red). That check-run is
    `in_progress` while any run still targets the branch, `failure` naming
    the run when the dispatch that just completed did not conclude `success`
    (a cancelled or failed regeneration pushed nothing, so the goldens are
    still stale), and `success` otherwise. `merge_group` covers the merge
    queue, where the merge no longer happens on the pull request at all — a
    required context that never posts there leaves the queue entry unresolved
    forever, and a context that posts a free pass would REGRESS #2350, since a
    queued PR sits between "last green" and "merged" for the whole duration of
    merge-group CI. So the queue run repeats the snapshot: it resolves the pull
    request from the group's own `gh-readonly-queue/<base>/pr-<n>-<sha>` ref
    (GitHub builds one such branch per queued PR, so that resolution is
    complete rather than a sample of a batch), reads its head branch through
    the Pulls API, and gates on that. A ref it cannot parse fails the check —
    an unresolved merge group is exactly the state in which the guard has
    verified nothing.
  - Env: `GH_TOKEN`, `REPO` (all paths); `BRANCH` (`pull_request`);
    `MERGE_GROUP_HEAD_REF`, `MERGE_GROUP_BASE_REF` (`merge_group`);
    `WORKFLOW_RUN_ACTION`, `WORKFLOW_RUN_CONCLUSION`,
    `WORKFLOW_RUN_DISPLAY_TITLE`, `WORKFLOW_RUN_HTML_URL` (`workflow_run`);
    `API_URL` (optional).
  - Exit: `0` when the snapshot finds no matching run, or once a
    `workflow_run` event was reflected onto its PR(s) whatever check-run it
    produced; `1` if the snapshot finds one in flight, if a merge group's head
    ref cannot be resolved to a pull request, or if the API calls themselves
    failed.

- **`capture-release-perf-baseline.mjs`** — `just
  capture-release-perf-baseline <version> [ref]`, which `just release-prep`
  calls for the version being cut. Copies `test/perf/cardinality-baseline/`
  byte-for-byte into `test/perf/release-baseline/<version>/cardinality/`,
  from the working tree or, with `--ref`, from a git ref via `git archive`,
  and writes a `meta.json` recording the source ref, commit and capture date.
  `TestReleasePerfRegression` compares later releases against that frozen
  tree. Refuses to overwrite an existing version.
  - Args: `--version <x.y.z>`, optional `--ref <git-ref>`.
  - Exit: `0` on a written snapshot, `1` on a missing `--version`, an
    existing version, or a capture holding no `.json` shard.
  - Tests: `capture-release-perf-baseline.test.mjs` (run in `ci.yml`).
- **`cardinality-baseline-update.mjs`** — three callers. Unmoded (default), it
  is the script a contributor runs by hand, through `just update-cardinality-
  baseline`: it regenerates `test/perf/cardinality-baseline/` by fanning the
  chDB profile pass out across the same 8 legs `perf-guards-shard` uses for the
  gating pass — LOCAL PROCESSES within this one invocation — each leg owning a
  disjoint slice of the corpus, then runs a closing step that asserts the
  slices together covered it. The fan-out is only safe because
  `baselineShards.writeShard` scopes each leg's prune to its own slice, so a leg
  cannot delete a sibling's rows — before #2122 it could, which is why the
  regeneration was a single serial pass over ~950 fixtures.
  `MODE=leg`/`MODE=seal` (#2341) is the second caller: `update-golden.yml`'s
  `cardinality-leg`/`cardinality-seal` jobs invoke this same script to run the
  IDENTICAL partition across separate CI MATRIX JOBS instead — one process per
  job rather than N processes in one job, so the split buys N runners' worth of
  wall-clock instead of capping out at one job's core count. `MODE=leg` runs
  exactly one leg's `TestCardinalityRatchet` (env-supplied `PERF_SHARD_INDEX`/
  `PERF_SHARD_COUNT`, no local GOMAXPROCS division — a CI runner owns its cores
  outright); `MODE=seal` runs `TestCardinalityBaselineCoversTheCorpus` once,
  against whatever every leg's downloaded-and-applied patch already put on
  disk — the cross-JOB analogue of the local closing step. `post-merge-
  drift.yml` (#2635) is the third caller, dispatching the same `MODE=leg`/
  `MODE=seal` pair for its own `cardinality-leg`/`cardinality-seal` jobs — the
  identical partition, just profiling the already-committed tree at
  `github.sha` instead of a branch mid-regeneration, so a leg here needs no
  predecessor patch applied first.
  - Env: `CHDB_INSTALL_PATH`, `CARDINALITY_BASELINE_TIMEOUT` (per leg),
    `CARDINALITY_BASELINE_FANOUT` (optional, local mode only; for measuring the
    split on a differently shaped machine — the plan printed WITHOUT it is what
    the regression pin reads), `CARDINALITY_UPDATE_PRINT_PLAN`, `MODE`
    (`leg`/`seal`; unset runs the local default), `PERF_SHARD_INDEX` /
    `PERF_SHARD_COUNT` (required for `MODE=leg`).
  - Exit: `0` on a clean regeneration/leg/seal; `1` on a missing `libchdb.so`,
    any leg failing, or a seal reporting a tree that does not match the corpus.
  - `test/regression/cardinality_baseline_fanout_test.go` pins the LOCAL plan: a
    fan-out that collapsed to one command, a leg list that is not the contiguous
    `1..N` the partition divides by, a leg that lost its `UPDATE_*` marker (and
    so asserts instead of rewriting), a missing closing step, and the leg count
    drifting from the count `test/perf/profile/shard_test.go` asserts the
    partition's cover and balance at. `test/regression/cardinality_ci_matrix_
    test.go` pins the CI-matrix side the same way, over BOTH
    `update-golden.yml` and `post-merge-drift.yml`: the `cardinality-leg`/
    `cardinality-seal` jobs exist and are wired into whichever job consumes the
    sealed result (`publish` there, this script's own diff-and-report step
    here), the leg matrix is a contiguous `1..N` at that same partition count,
    and the `MODE=leg`/`MODE=seal` env contract with this script matches.
  - `lib/spawn-tagged.mjs` holds the child-process runners this and
    `golden-update.mjs` fan out with (line-tagged, streamed output; every leg
    allowed to finish before the group's verdict), plus `runLegBuffered`, the
    buffer-then-print-whole runner `perf-coverage-fanout.mjs`,
    `property-fanout.mjs` and `chdb-roundtrip.mjs` share for legs whose
    failures are multi-line blocks that streaming would interleave.

## Notes

- **`forbid-skip.mjs` regexes are a contract.** The script is the only
  copy of every discipline regex: `ci.yml` and `lefthook.yml` both invoke
  it with `CHECK: <arm>`, and `forbid-skip.test.mjs` drives the real CLI
  against a match and a no-match fixture per pattern. When widening or
  normalising a pattern, update `docs/forbid-skip.md` and
  `forbid-skip.test.mjs` in the same change.
- **Local check / behaviour test.** Each script is plain Node — run it
  directly with representative env (e.g.
  `THRESHOLD=95 REPORT=/tmp/g.json node .github/scripts/gremlins-threshold.mjs`)
  and `node --check .github/scripts/<name>.mjs` for a syntax check.
- **Trivial one-liners and official Actions stay inline** in the
  workflow YAML — only extract steps that encode real logic.
