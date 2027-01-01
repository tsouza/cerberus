# Helm: bundled ClickHouse

`clickhouse.bundled.enabled` (`deploy/helm/cerberus/templates/clickhouse/`) renders a
self-contained ClickHouse StatefulSet — plus its Services, plus a Keeper
ensemble once `bundled.replicas > 1` or `dataShards.count > 1` (or
`keeper.enabled: true` explicitly) — and defaults cerberus to point at it.
This is the **data tier** and is orthogonal to `mode` (monolith / split) — the
gateway topology is unchanged. With the default `clickhouse.bundled.enabled:
false` the chart renders byte-for-byte as if this whole block did not exist.

Two independent toggles pick the storage tier — **both default `true`**, so
**hot/cold is the chart's default storage mode**, not an opt-in:

- `clickhouse.bundled.objectStorage.enabled` (default `true`) — an S3 / GCS /
  Azure object-store disk (`bwc_object_disk`) fronted by a local read-through
  cache (`bwc_object_cache`, a ClickHouse `cache` disk).
- `clickhouse.bundled.hotVolume.enabled` (default `true`) — a genuine
  local-disk "hot" tier (`bwc_hot_disk`): authoritative local storage that new
  parts land on directly, IN ADDITION TO the cold volume's read-through cache,
  which hot/cold mode keeps. The two are not interchangeable: ClickHouse's
  `cache` disk is a transparent write-through wrapper — every write still
  round-trips to object storage — so a hot tier that were "a cache too" would
  collapse straight back into object-store mode.

## ClickHouse's own metrics

The bundled ClickHouse serves ClickHouse's Prometheus endpoint on port 9363 at
`/metrics`, enabled by default (`clickhouse.bundled.metrics`). Cerberus itself
exposes no `/metrics` endpoint — its self-metrics are pushed over OTLP
([`observability.md`](observability.md)) — so this endpoint is the only
place the data tier's health is visible: parts count, merge activity,
replication lag, background pool depth, and cache hit rates all live in
`system.*` and are exported here. Cerberus's own metrics describe the
query-serving side and say nothing about the storage beneath it.

The port is exposed on the ClickHouse container and on both the ClusterIP and
headless Services, and on every per-shard Service pair when
`dataShards.count > 1`.

Point a scrape job at it:

```yaml
scrape_configs:
  - job_name: clickhouse
    kubernetes_sd_configs:
      - role: pod
    relabel_configs:
      - source_labels: [__meta_kubernetes_pod_container_port_name]
        action: keep
        regex: metrics
```

`metrics.enabled: false` renders no `<prometheus>` block, no container port
and no Service entry, for an operator who scrapes ClickHouse another way or
does not want the port open.

## The four-cell matrix

| `hotVolume.enabled`  | `objectStorage.enabled`  | Mode                     | `storage_policy`    | Result                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| -------------------- | ------------------------ | ------------------------ | ------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `true` (default)     | `true` (default)         | **Hot/cold**             | `bwc_hot_cold`      | The chart's DEFAULT. Two-volume policy: `hot` (local disk, listed first so new inserts land there) + `cold` (the object-store disk/cache chain). Parts age off `hot` onto `cold` via a `TTL ... TO VOLUME` clause driven by `schema.tierVolume`/`tierAfter*` once they cross that age; `move_factor` (`hotVolume.moveFactor`, default `0.2`) is a separate, free-space-triggered backstop move, independent of that age-based one. Backend-agnostic by construction — the object-store disk block is reused verbatim from object-store mode below. |
| `false`              | `true`                   | **Object-store**         | `bwc_object_store`  | Single-volume object storage — set `hotVolume.enabled: false` explicitly to get it. One object-store disk fronted by a local cache disk, single-volume policy. Every write round-trips through the cache to object storage. **A deployment provisioned in this mode must pin it before upgrading** — see below.                                                                                                                                                                                                                                    |
| `true`               | `false`                  | **Hot-only**             | `bwc_hot_only`      | Pure local-disk ClickHouse, no object-store dependency at all — no object disk, no Secret, no credential env. Requires `schema.ttl` to be set explicitly (see below).                                                                                                                                                                                                                                                                                                                                                                              |
| `false`              | `false`                  | *(invalid)*              | —                   | **Fails the render**, naming both `hotVolume.enabled` and `objectStorage.enabled` — a bundled ClickHouse with no storage tier at all is never silently rendered.                                                                                                                                                                                                                                                                                                                                                                                   |

The policy name is mode-derived automatically; an explicit
`clickhouse.bundled.storagePolicyName` always overrides it, in every mode.

## Upgrading into the hot/cold default

The chart's default storage mode is hot/cold; chart versions before 0.16.0
defaulted to single-volume object storage. A fresh install just works, but
an **existing** `clickhouse.bundled.enabled: true` deployment provisioned
under the object-store-only default that upgrades without itself pinning
`hotVolume.enabled` asks for a `bwc_hot_cold` policy where its ClickHouse
only has `bwc_object_store` on disk.

ClickHouse's own startup validation catches this loudly rather than
corrupting anything: each mode's `storage_policy` has a distinct name (see the
mode-toggling section below), and ClickHouse refuses to add a policy that
doesn't match what's already provisioned — the pod fails to start with an
"unknown storage policy" — style error, not silent data loss. Still, that is a
scary and avoidable surprise for an operator who didn't expect a default
change. `templates/NOTES.txt` renders a prominent warning on every `helm
upgrade` of a `bundled.enabled: true` release that resolves to hot/cold mode,
naming the fix.

**The fix: pin `clickhouse.bundled.hotVolume.enabled: false` in your own
values BEFORE upgrading**, if you are relying on (or unsure whether you're
relying on) single-volume, object-storage-only behavior. That one line keeps
the object-store mode indefinitely, regardless of any future default change.
A fresh hot/cold install needs no action.

**Hot-only requires `schema.ttl`.** A bounded local disk with no cold tier and
unset `schema.ttl` (infinite retention) would fill unboundedly, so the chart
**fails the render** in hot-only mode unless `schema.ttl` is explicitly set —
no silent default retention is guessed on the operator's behalf.

**Hot/cold auto-tiering.** In hot/cold mode, `cerberus.bundled.apply` defaults
`schema.tierVolume=cold` and, independently, `schema.tierAfter=7d` — but only
when the operator hasn't set that BASE value themselves. A per-signal override
(`schema: { TIER_AFTER_METRICS: "3d" }`) only customizes that one signal; it
does not suppress the base `tierAfter=7d` default that still covers the
signals the operator did not touch. See
[Hot/cold storage tiering](operations.md#hotcold-storage-tiering) for what
the emitted `TTL ... TO VOLUME` clause actually does.

## The local hot volume: capacity risk

The default hot volume needs **no new PVC** — it's a subpath of the existing
`metadata` PVC (already sized for CH system metadata plus the object-store
cache). That default's real benefit is skipping the object-store round trip on
writes, **not** delivering materially faster storage: it shares `metadata`'s
storage class and I/O budget with CH's own system metadata and the cache disk.

Two capacity risks follow, and the chart surfaces rather than hides them:

1. The hot volume is a **third, effectively unbounded consumer** of
   `clickhouse.bundled.persistence.size`, alongside CH's system metadata and
   the object-store cache.
2. Unlike the object-store disk (zero-copy replicated), a local disk is
   **not** replicated between StatefulSet pods — under
   `clickhouse.bundled.replicas > 1` each replica fills its own `metadata` PVC
   independently, so the consumption in (1) **multiplies by the replica
   count**.

`templates/NOTES.txt` renders a warning naming both, whenever `hotVolume.
enabled` is on without a dedicated `hotVolume.persistence` (and additionally
names the replica multiplier once `bundled.replicas > 1`). For any non-toy
deployment, set `clickhouse.bundled.hotVolume.persistence.enabled: true` — a
dedicated PVC, ideally on a faster StorageClass — instead of relying on the
zero-new-PVC default.

## Mode toggling is an initial-install-only operation

Each mode's `storage_policy` gets a **distinct name**
(`bwc_object_store` / `bwc_hot_only` / `bwc_hot_cold`). That is deliberate:
ClickHouse permits only *additive* storage-policy changes on a running server
— it never allows renaming or removing a volume already in use. So toggling
`hotVolume.enabled` or `objectStorage.enabled` against an **already-populated**
cluster fails ClickHouse's own startup validation loudly (the new policy name
doesn't exist yet on disk, or the old one still does) rather than silently
corrupting data.

This is supported at **initial install only**. Migrating a populated cluster
between modes is an out-of-band operation — e.g. a blue-green cutover via
ClickHouse's `remote()` table function or `INSERT SELECT` into a
freshly-installed release in the new mode — not something the chart automates.
This is exactly the mechanism behind the ["Upgrading into the hot/cold
default"](#upgrading-into-the-hotcold-default) hazard above: it fails loudly
for the same additive-only-policy reason, by default rather than only on a
deliberate mode change.

This loud-failure claim is codified as a repeatable `bwc-minio` e2e check:
the lane's `mode-toggle` scenario installs and seeds a real object-storage
cluster, `helm upgrade`s it into hot-cold mode without pinning
`hotVolume.enabled: false`, and asserts the bundled ClickHouse pod's own
startup validation refuses with `Unknown storage policy ...
(UNKNOWN_POLICY)` — never a silent success, a generic non-ready pod, or a
plain timeout. The [Support / validation matrix](#support--validation-matrix)
below records it as runtime-proven.

## Multi-replica consistency

`clickhouse.bundled.replicas > 1` auto-enables a Keeper ensemble and
`ReplicatedMergeTree`: the chart defaults `schema.replicated` on with the
`otel` database's Keeper root, and `schema.CLUSTER` to its own `cluster.xml`
name (`bwc_cluster`), so cerberus's `CREATE DATABASE ... ENGINE =
Replicated(...)` runs `ON CLUSTER` and every replica attaches the database —
a Replicated database replicates DDL only to the hosts that have attached it,
and cerberus issues that statement once, through the Service below.

The bundled chart defaults `CERBERUS_CH_ADDR` to a **single-element** address
list (the ClusterIP Service name). Which backend pod a connection reaches is
then decided by **kube-proxy's per-new-TCP-connection Service DNAT**, which
no client-side setting controls.

The bundled ClickHouse's ClusterIP Service therefore carries
`sessionAffinity: ClientIP` (default on), with a configurable affinity window
(`clickhouse.bundled.service.sessionAffinityTimeoutSeconds`, default `10800`
seconds = 3 hours): every new connection a given cerberus pod opens routes to
the **same** replica for the affinity window, closing cross-replica divergence
within a single multi-statement request — including every sharded-pushdown
fan-out. Set `clickhouse.bundled.service.sessionAffinity: "None"` to opt back
out to plain kube-proxy per-connection routing. See
[`helm-clickhouse.background.md`](helm-clickhouse.background.md) for the
client-side alternative that was considered and rejected.

**What this does NOT claim.** `sessionAffinity` does not eliminate temporal
read-skew from concurrent ingestion during a request — ClickHouse has no
cross-statement consistent-snapshot mechanism. That residual risk is
pre-existing to the sharded-pushdown solver against *any* target, replicated
or not; it is not introduced or solved by this mechanism. `CERBERUS_CH_
CONN_OPEN_STRATEGY` remains unexposed by the chart and untouched (binary
default `in_order`); see
[`configuration.md`](configuration.md#dependency-matrix) for the one case
where `round_robin` actually does anything — a manually configured multi-host
`CERBERUS_CH_ADDR` outside the bundled chart's default.

## Support / validation matrix

Backends and modes differ in how far they have been exercised. Treat anything
below "runtime-proven" as needing a real-cloud validation pass against your
own bucket/credentials before production use:

| Configuration                                                                                    | Status                                                                              | How it is validated                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| ------------------------------------------------------------------------------------------------ | ----------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| Object-store mode, S3 / MinIO, single-node                                                       | **Runtime-proven**                                                                  | k3d e2e (`bwc-minio` lane, object-storage scenario): live MinIO, real read/write, placement asserted                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| Hot-only mode, single-node                                                                       | **Runtime-proven**                                                                  | k3d e2e (`bwc-minio` lane, hot-only scenario): explicit `schema.ttl`, parts asserted on the local hot disk, no object-store disk/secret/env rendered                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| Hot/cold mode, S3 / MinIO, single-node                                                           | **Runtime-proven**                                                                  | k3d e2e (`bwc-minio` lane, hot-cold scenario): fresh rows land on `hot`; rows aged past `tierAfter` are asserted to move onto `cold`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| Mode-toggle migration safety (storage-policy rejection)                                          | **Runtime-proven**                                                                  | k3d e2e (`bwc-minio` lane, mode-toggle scenario): install-with-data → incompatible-mode `helm upgrade` → ClickHouse startup failure asserted to be exactly `Unknown storage policy ... (UNKNOWN_POLICY)`. The lane is push/nightly/dispatch-only, never a PR gate                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| Object-store / hot/cold, S3 on real AWS                                                          | Render / kubeconform-validated                                                      | `deploy/helm/cerberus/ci/bwc-aws-values.yaml` renders; no live-AWS run                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| Object-store / hot/cold, GCS (S3-compat HMAC)                                                    | Render / kubeconform-validated                                                      | `deploy/helm/cerberus/ci/bwc-gcs-values.yaml` renders; no live-GCS run                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| Object-store / hot/cold, Azure Blob                                                              | Render / kubeconform-validated                                                      | `deploy/helm/cerberus/ci/bwc-azure-values.yaml` renders; no live-Azure run                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| IRSA / GKE / AKS workload identity                                                               | Render / kubeconform-validated                                                      | env / SA annotations render; no live cloud-identity run                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| Multi-replica + Keeper (ReplicatedMergeTree), hot-only                                           | Runtime-exercised by an informational lane; the lane's verdict is this row's status | k3d e2e (`bwc-replicated` lane, `.github/workflows/e2e.yml`): the chart installed at `clickhouse.bundled.replicas: 2` with nothing else pinned, so the Keeper ensemble, the Replicated database and its `zookeeperPath` come from the chart's own defaulting; `.github/scripts/e2e-bwc-replicated-verify.mjs` reads each ClickHouse pod and asserts the auto-created table set is identical on both replicas, every MergeTree-family table is a `Replicated*` engine registered in `system.replicas` at `total_replicas = active_replicas = 2` on both, and a row written through each replica reads back from the other. cerberus issues its `CREATE DATABASE ... ENGINE = Replicated(...)` once, through the bundled Service, and a Replicated database replicates DDL only to hosts that have attached it, so the chart names its cluster in `CERBERUS_SCHEMA_CLUSTER` and that one statement runs `ON CLUSTER`, attaching the database on every replica before the first table is created. Push/nightly/dispatch-only, never a PR gate                         |
| Multi-replica + Keeper over an object store (zero-copy replication)                              | Render / kubeconform-validated                                                      | `deploy/helm/cerberus/ci/bwc-replicated-values.yaml` renders; the replication axis itself is the row above, but no live run replicates over an object disk, so `allow_remote_fs_zero_copy_replication` is exercised nowhere                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| Dedicated hot-volume PVC (`hotVolume.persistence`)                                               | Render / kubeconform-validated                                                      | `deploy/helm/cerberus/ci/bwc-hot-cold-values.yaml` renders a dedicated `hot` volumeClaimTemplate; no live multi-node run                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `dataShards.count: 2` / `4` topology (EXPERIMENTAL, single-replica-per-shard)                    | **Runtime-proven** by an informational lane                                         | The `datashard` e2e lane (`.github/workflows/e2e.yml`: the `datashard` `N=2` / `N=4` matrix + the `datashard-replica-affinity` leg) brings the chart's multi-shard render up on k3d with a built cerberus image, runs the Go e2e suite and a concurrent solver-split burst, and asserts the fan-out ceiling per cerberus process and cluster-wide — see [Validation status](#validation-status-experimental-exercised-by-an-informational-e2e-lane). Never a PR or release gate                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `dataShards.count > 1` + `replicas > 1` (multi-replica per shard, classic `ReplicatedMergeTree`) | Render / kubeconform-validated; cross-shard replica-affinity **runtime-proven**     | `chart-render-assert.mjs`'s replicated+dataShards section renders; no live multi-shard-multi-replica run for general query correctness, but issue #3086's `datashard-replica-affinity` e2e leg (`dataShards.count=2`, `replicas=2`) proves the `load_balancing` pin's specific claim — see the [hot/cold compatibility section](#hotcold-default-compatibility-the-object-disk-path-is-shard-agnostic-sessionaffinitys-new-gap) below                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |

Only S3/MinIO single-node, in every one of the three storage modes, is proven
end to end on the CI substrate (the k3d e2e brings up real MinIO and a
real ClickHouse and writes / reads / tiers through the real disks), together
with the mode-toggle migration-safety leg that runs on the same substrate.
Hot-only two-replica replication is exercised on the same k3d substrate by
the `bwc-replicated` lane (two real ClickHouse pods and a real Keeper
ensemble, read pod by pod), and that row's status is whatever the lane
reports. Those lanes are push/nightly/dispatch-only, so their evidence
arrives after a merge rather than on the pull request. Every
remaining row is rendered and schema-validated only; the XML wiring is correct
by construction but the cloud round-trip has not been exercised in CI.

## Pre-requisites the chart does NOT handle for you

- **The bucket / container MUST be pre-created.** ClickHouse object disks (S3
  *and* Azure) do not create the bucket/container — point `objectStorage.bucket`
  (or `azure.container`) at one that already exists, or the disk fails on first
  write. (Hot-only mode has no bucket at all — this doesn't apply.)
- **GCS** is reached over its S3-compatible (interop) endpoint with HMAC keys; a
  region/location hint on the bucket that matches your workload's region avoids
  cross-region egress. GCS rejects multi-object delete, so the chart already
  emits `<support_batch_delete>false</support_batch_delete>`.
- **S3 addressing** follows `s3.forcePathStyle`: a custom `endpoint`
  (MinIO/localstack) is always path-style; on real AWS, `false` (default) builds
  a virtual-hosted endpoint (`https://<bucket>.s3.<region>.amazonaws.com/`) and
  `true` builds the legacy path-style form.

## Graceful shutdown

Every bundled ClickHouse pod, per-shard pods included, shuts down on one
budget, set under `clickhouse.bundled.shutdown`:

| Value                   | Default | Renders as                                                               |
| ----------------------- | ------- | ------------------------------------------------------------------------ |
| `waitUnfinishedSeconds` | `null`  | `shutdown_wait_unfinished` in `tuning.xml`: the wait described below     |
| `overheadSeconds`       | `30`    | added to the wait for the pod's grace, never rendered alone              |
| (derived)               | `150`   | `terminationGracePeriodSeconds` on every ClickHouse pod, wait + overhead |

With `waitUnfinishedSeconds: null` the wait is the longest per-query timeout
any cerberus pod of the release runs with: `query.timeout`, and in split mode
each enabled head's `split.<head>.timeout`. When none is set, or it is `0`
(no cap), the wait is the binary's default query timeout, 120 seconds. Raising
`query.timeout` to `5m` therefore renders a 300-second wait and a 330-second
grace. An explicit `waitUnfinishedSeconds` shorter than that timeout fails the
render, and a timeout that is not a Go duration (`90s`, `2m`, `1m30s`) fails
it too. A timeout set only through `config` or `extraEnv` is not seen; set it
through `query.timeout` or `split.<head>.timeout`.

The chart also renders `shutdown_wait_unfinished_queries: 1`. On SIGTERM the
server closes its listening sockets, lets the queries already running finish
for up to the wait, then flushes and exits. A query still running when the
wait ends is cancelled. The pod grace is always the wait plus
`overheadSeconds`, and `overheadSeconds` is at least 1, so the server always
finishes its own shutdown before Kubernetes' SIGKILL.

The budget belongs to the ClickHouse pods only:

- Keeper pods carry no `terminationGracePeriodSeconds` and keep Kubernetes'
  30-second default.
- The top-level `terminationGracePeriodSeconds` (default `30`) is the grace of
  the cerberus pods, monolith and split, and does not reach ClickHouse.

A rolling update therefore takes up to the wait plus `overheadSeconds` per
pod while queries are running, and seconds per pod when none are.

`chart-render-assert.mjs` pins the rendered budget in the single-shard,
replicated and multi-shard layouts. The `bwc-replicated` e2e lane
(`.github/scripts/e2e-bwc-shutdown-verify.mjs`) deletes a ClickHouse pod while
a bounded query runs against it, asserts the query completes and the pod exits
before its grace ends, and then rolls the whole StatefulSet.

### Externally managed ClickHouse

The same relationship holds for a ClickHouse server this chart does not
render: whatever stops the server (a pod's `terminationGracePeriodSeconds`,
systemd's `TimeoutStopSec`, an operator's own setting) must allow longer than
the server's `shutdown_wait_unfinished` plus its shutdown work. ClickHouse's
own default for `shutdown_wait_unfinished` is 5 seconds up to 26.7 and 120
seconds from 26.8, above Kubernetes' 30-second default grace, so a Kubernetes
deployment upgraded to 26.8 without either value set can be killed mid-shutdown.
With `shutdown_wait_unfinished_queries` at its default `0`, running queries are
cancelled at SIGTERM and the wait covers only closing connections.

## On-disk format across ClickHouse upgrades

A rolling upgrade runs old and new servers side by side over the same data:
replicas fetch each other's parts (or, with zero-copy replication, read each
other's object-store blobs), and a rollback restarts the older server on the
parts the newer one wrote. Two part formats change across the 26.6 to 26.8
lines:

| Written by | Text indexes (`text_index_serialization_version`) | Small skip indices (`packed_skip_index_max_bytes`) |
| ---------- | ------------------------------------------------- | -------------------------------------------------- |
| 26.6, 26.7 | `v1_with_codec`                                   | one file per index (`0`)                           |
| 26.8       | `v2_with_positions`                               | packed into `skp_idx.packed` (`1048576`)           |

| Server     | Reads text indexes    | Reads the 26.8 `skp_idx.packed` | Knows both settings |
| ---------- | --------------------- | ------------------------------- | ------------------- |
| 26.2–26.5  | `v0_initial` only     | no                              | no                  |
| 26.6       | `v0`, `v1`, `v2`      | no                              | yes                 |
| 26.7, 26.8 | `v0`, `v1`, `v2`      | yes                             | yes                 |

### The chart's pin

`clickhouse.bundled.settings` defaults to `packed_skip_index_max_bytes: 0`,
rendered into `<merge_tree>` on every ClickHouse pod. It keeps every part a
26.7 or 26.8 server writes readable by 26.6, so the supported path — 26.6 to
the chart's bundled 26.8 (or to 26.7), rolling, with a rollback to 26.6 —
needs nothing else. The text-index format needs no pin on that path: 26.6
reads all three versions.

Advance the pin once the rollout is final and no replica will run 26.6
again: `helm upgrade --set clickhouse.bundled.settings.packed_skip_index_max_bytes=null`.
Merges from then on pack small skip indices, and a server older than 26.7 can
no longer open those parts.

A server older than 26.6 knows neither setting and refuses to start with
either one in its configuration (`UNKNOWN_SETTING`, exit code 115). The chart
reads the server line from the tag of `clickhouse.bundled.image` and fails the
render when either setting is present for a line below 26.6, naming the value
to set to `null`, so a `helm upgrade` stops before any pod restarts. A tag
that carries no version (`latest`, a digest, a custom tag) is not checked: the
settings render as given, and an operator running such an image below 26.6
sets them to `null` by hand.

The `clickhouse-upgrade` lane proves this path against real servers
(`test/clickhouse-upgrade/format_integration_test.go`): a 26.6 replica and
a replica on the chart's bundled 26.8 build, both running the chart's
settings, share every cerberus table, the 26.6 replica fetches and reads every
part the 26.8 replica merged, both answer the same LogQL queries, and the 26.8 replica restarts and rolls back to 26.6
on its own disk with no part detached.

### What cerberus serves during a rollback

Cerberus resolves its optimizations against the oldest node its last probe
reached. On a fleet fully on 26.8 it sends 26.8-only names, and a replica rolled
back to 26.6 rejects those until a probe reaches it:

- A query carrying a 26.8-only setting that only selects an execution strategy
  or memory bound — `enable_adaptive_aggregator` on PromQL and TraceQL queries
  that window every series' samples, such as `rate()`, unless they keep many
  groups above the window, and
  `adaptive_aggregator_freeze_threshold_bytes` on LogQL ones — is sent
  again without it, and without the other droppable settings 26.6 does not
  know, and answers. Each such retry counts on
  `cerberus_ch_unknown_name_rejections_total{action="retried"}`.
- The first rejection moves the next capability probe to at most 10 seconds
  after the previous one, and logs `clickhouse node rejected a setting cerberus
  sent; re-probing the fleet early`. Once the probe reaches the 26.6 replica,
  cerberus resolves against 26.6 — `clickhouse optimizations re-resolved` with
  `server_version` 26.6 — and stops sending the 26.8-only names. The
  native-histogram `enable_analyzer=0` stamp, which 26.8 does without, stays
  withheld when the rolled-back replica runs 26.6.8.7 or a later 26.6 build,
  where the analyzer is faster on those plans too, and returns in the same
  step on an earlier 26.6 build.

The window lasts one probe, about 10 seconds, and every affected query in it is
answered through the retry. A replica the probe cannot reach individually — not
among the configured addresses, and `CERBERUS_SCHEMA_CLUSTER` unset — is
re-resolved against when a probe connection first lands on it. Until then, its
droppable-setting queries keep going through the retry, and a query that calls
a function it lacks answers HTTP 502. From then on cerberus remembers the
replica, and probes that land on the other replicas do not raise the
resolution back above its build while it serves
([Replicas behind a load balancer](clickhouse-optimizations.md#replicas-behind-a-load-balancer)).
Listing every replica, or setting the cluster, reads the rolled-back replica
on the first early probe.

### Mixed clusters with a 26.2–26.5 server

Text indexes need both settings when any participant, or the rollback target,
is 26.2–26.5. On every server at 26.6 or later only:

```yaml
clickhouse:
  bundled:
    settings:
      packed_skip_index_max_bytes: 0
      text_index_serialization_version: v0_initial
```

The same pin applies to an externally managed cluster through each newer
server's `<merge_tree>` configuration.

### Rolling back past a format

A server that cannot read a part's format either fails every read of that
part or, when it finds the part at startup with an older covered part still on
disk, detaches it as broken (`system.detached_parts`) and serves the older part
in its place:

| Rolled back to | Error                                                                  | Cause                                 |
| -------------- | ---------------------------------------------------------------------- | ------------------------------------- |
| 26.6           | `UNKNOWN_FORMAT_VERSION: Unknown format (1) of packed data`            | a 26.8 merge without the chart's pin  |
| 26.2–26.5      | `CORRUPTED_DATA: Unsupported version of sparse index (1)` or `(2)`     | a text index written by 26.6 or later |

To recover, roll forward to the newer server, set the pin, rewrite the parts,
and roll back again:

1. Run the newer server with the pin in `clickhouse.bundled.settings`.
2. Rewrite the affected parts: `ALTER TABLE <table> MATERIALIZE INDEX <index>
   SETTINGS mutations_sync = 2` for each text index, or `OPTIMIZE TABLE
   <table> FINAL` to rewrite every part with every skip index.
3. Roll back. For a target older than 26.6, remove both settings in the same
   `helm upgrade` that changes the image.

### What the pin does not cover

`text_index_serialization_version` is a preference: an index the requested
version cannot represent is written in the newest version that can. Cerberus's
schema creates `text(tokenizer = 'splitByNonAlpha')` indexes, which every
version represents. Phrase search (`support_phrase_search` from 26.7,
`positions` on 26.6) stores token positions only `v2_with_positions` can hold,
so a table with it cannot be rolled back below 26.6 at all. Cerberus never
creates one, and the text index is a skip-index hint beneath LogQL's own line
filters, so no format version changes a LogQL answer.

## ClickHouse cluster DATA-shard topology (`dataShards.count`)

> **EXPERIMENTAL — off by default, not production-supported.**
> `dataShards.count > 1` renders only with
> `clickhouse.bundled.experimentalDistributedMode: true` (the chart fails the
> render otherwise, naming the key), and that opt-in is forwarded to cerberus
> as `CERBERUS_EXPERIMENTAL_DISTRIBUTED_MODE=true` so the binary's own
> boot-time gate makes the same decision — there is no way onto this path
> without explicit values-level consent. The data-shard fan-out admission
> ceiling is a per-cerberus-process semaphore, so `dataShards.fanoutCap`
> (below) is the cluster-wide budget the chart apportions across the cerberus
> replica count — set it so the ceiling the cluster sees stays bounded at
> `replicaCount > 1`. Plain replication (`replicas > 1`, above) is supported
> and needs none of this.

`clickhouse.bundled.dataShards.count` (cerberus issue
[#3077](https://github.com/tsouza/cerberus/issues/3077), part of epic
[#3074](https://github.com/tsouza/cerberus/issues/3074)) is a **different**
axis than everything above: `replicas` picks how many identical COPIES of the
same dataset exist; `dataShards.count` picks how many independent DATA
PARTITIONS the dataset is split across, fanned out via a `Distributed`-engine
table (`internal/schema/ddl`'s `Config.DataShardCount`, see
[`operations.md`](operations.md#clickhouse-cluster-data-shard-topology-distributed-engine-tables)
for the DDL side). It is also unrelated to this chart's own
`{shard}`/`{replica}` Keeper-coordination macros (`schema.replicated.
zookeeperPath`) and to `internal/solver`'s own query-time-range "shard" — see
`internal/chopt/topology.go`'s terminology table for the full picture.

**`count: 1` (default) renders the single-shard shape** — unsuffixed
StatefulSet/Service names, the single-shard `cluster.xml` — pinned by
`chart-render-assert.mjs`'s own `dataShards.count=1` assertions.

**`count > 1` renders every shard, INCLUDING index 0**, via a `range` —
`<fullname>-datashard-<i>` StatefulSets, `<headlessName>-datashard-<i>`
headless Services, a `<fullname>-datashard-<i>` ClusterIP Service, each with
its own `macros-datashard-<i>.xml` ConfigMap key — aliased to `macros.xml`
via the `config` ConfigMap volume's own `items[].path` list — never a
silent partial rename. `remote_servers.xml` (in the shared, cluster-global
`cluster.xml` key) lists every shard's every replica identically on every
pod, and carries a `<secret>` read from the environment so a Distributed
query forwards the ORIGINATING user's identity to its peers. That secret is
required: without it ClickHouse forwards as `default` with an empty
password, so every cross-shard query fails `AUTHENTICATION_FAILED` on any
deployment whose `default` user has a real password, while direct client
connections to each node keep working and hide the cause. Supply it with
`clickhouse.bundled.interserverSecret`, or name your own Secret with
`interserverExistingSecret`; the render refuses `dataShards.count > 1`
without one. A single shard with `replicas > 1` renders the same `<secret>`
into its `remote_servers` block when one is supplied, but no `Distributed`
table exists on that render, so nothing forwards a query across replicas
and the secret is optional there. Keeper auto-enables from `dataShards.count > 1` alone, independent of
`replicas`: ClickHouse's own `ON CLUSTER` DDL-coordination mechanism (which
every per-shard `CREATE ... ON CLUSTER` statement relies on) needs Keeper
regardless of per-shard replica count. Each per-shard StatefulSet/Service
pair carries a `cerberus.io/data-shard: "<i>"` discriminator label, which
keeps their pod selectors disjoint. See
[`helm-clickhouse.background.md`](helm-clickhouse.background.md) for the
reasoning behind the render's per-shard choices.

**`dataShards.fanoutCap` — the cluster-wide admission budget.** cerberus's
`DataShardFanoutGate` (`docs/solver.md`, point 5) bounds how many per-shard
ClickHouse statements one cerberus **process** has in flight, so with `R`
cerberus replicas the ceiling the cluster experiences is `R x per-process
cap` (cerberus issue [#3128](https://github.com/tsouza/cerberus/issues/3128)).
Only the chart knows `R`, so `clickhouse.bundled.dataShards.fanoutCap` is a
cluster-wide budget the chart apportions: per-process cap =
`floor(fanoutCap / effective replicas)`, where effective replicas is
`autoscaling.maxReplicas` when the HPA is on, else `replicaCount`, and in
`mode: split` the sum of every enabled head's `replicaCount` — rendered
into `CERBERUS_SOLVER_DATA_SHARD_FANOUT_CAP`. The render fails when the
share would drop below `count` (every dispatch charges its full width, so
such a share could admit nothing — `config.FromEnv` refuses the same shape
independently), when a different explicit `config.CERBERUS_SOLVER_DATA_SHARD_FANOUT_CAP`
is set alongside it (one knob, two contradicting scopes), or when `count`
is 1 (no gate exists to budget). Leaving it `null` keeps the per-process
default (`CERBERUS_CH_MAX_OPEN_CONNS`).

`CERBERUS_CH_ADDR` defaults to **shard 0's own** per-shard ClusterIP Service
once `count > 1` (the unsuffixed Service no longer exists). A single
connection landing on any one shard's replica is sufficient: the
`Distributed` wrapper table exists identically on every node of every shard
(created `ON CLUSTER`), so that one connection already fans a query out
across the WHOLE cluster internally.

**`replicas > 1` (multi-replica PER shard) together with `dataShards.count >
1`** does NOT reuse the plain `replicas > 1` Replicated-database default
above — a Replicated database spanning several data shards is not a
topology this chart has verified on a real cluster. Instead, this combination defaults
`schema.TABLE_ENGINE` to the CLASSIC explicit
`ReplicatedMergeTree('/clickhouse/tables/{shard}/{database}/{table}',
'{replica}')` form (ClickHouse's own built-in `{database}`/`{table}` macros,
no cerberus templating needed) — unless the operator has already set
`schema.replicated.enabled` or `schema.TABLE_ENGINE` themselves, which always
wins. Either way, BOTH mechanisms draw on the SAME `{shard}`/`{replica}`
macro slot `macros-datashard-<i>.xml` populates with a DISTINCT `<shard>`
value per data shard, and
`internal/schema/ddl`'s `TestDataShardCount_ReplicatedCombination` pins that
the single-data-shard Replicated-database form (an operator's own explicit
choice, or the `replicas == 1` default path) renders correctly alongside
`DataShardCount`.

### `1 -> N` is a MANUAL-MIGRATION-ONLY operation

Bumping `dataShards.count` from `1` to `N > 1` on an ALREADY-populated
deployment is **not** a supported in-place `helm upgrade` — there is no
automatic migration path, and the chart does not attempt one. Renaming even
shard 0's StatefulSet (`<fullname>` -> `<fullname>-datashard-0`) changes the
identity Kubernetes derives `volumeClaimTemplates`-backed PVC names from: the
new StatefulSet schedules its pods against brand-new, EMPTY PVCs (`metadata`,
and, if `hotVolume.persistence.enabled`, the dedicated hot-volume PVC too)
while every PVC that already existed — and the data on it — sits stranded,
orphaned under the OLD, now-unreferenced name.

There is no runbook this chart can automate here: a genuine shard split
means physically repartitioning the existing dataset across the new shard
count, which is an operator-driven, out-of-band data migration (e.g. a
blue-green cutover through `remote()`/`INSERT SELECT` into a freshly
provisioned `count: N` release), not a manifest change. Do not bump
`dataShards.count` on a live, populated deployment without such a plan; a
fresh install at the target `count` has no such hazard.

### Validation status: experimental, exercised by an informational e2e lane

`count > 1` is proven at the render/kubeconform layer (every `ci/*.yaml`
fixture plus the dedicated dataShards assertions in
`chart-render-assert.mjs`), and the `datashard` e2e lane
(`.github/workflows/e2e.yml`) is its standing runtime proof: a built
cerberus image inside the cluster, the full Go e2e correctness suite, and a
real concurrent PromQL/LogQL/TraceQL burst through the sharded-pushdown
path, at both `count: 2` and `count: 4`. That lane asserts correctness,
memory apportionment against `system.query_log`, and the admission-control
ceiling in both of its scopes — per cerberus process and cluster-wide, the
latter being `dataShards.fanoutCap` apportioned across the cerberus replica
count. [`operations.md`'s e2e-hardening section](operations.md#multi-data-shard-e2e-hardening-leg)
states exactly what it checks and its result. The feature is EXPERIMENTAL
because no production support is offered for it: the lane is informational,
never a PR or release gate. Every compat/migration harness in this
repository remains single-shard-only by permanent, stated design (see
[`operations.md`'s scoping section](operations.md#compat-and-migration-lane-scope-single-clickhouse-data-shard)).
[`helm-clickhouse.background.md`](helm-clickhouse.background.md) records the
manual k3d run that preceded the lane.

### Hot/cold default compatibility: the object-disk path is shard-agnostic; sessionAffinity's new gap

Two properties of the storage-tiering + `sessionAffinity` work hold under
`dataShards.count > 1`:

- **The object-disk path template needs no per-shard macro.** `storage.xml`
  (`cerberus.clickhouse.storageXML`) references no `{shard}`/`{replica}`
  macro anywhere, and is mounted from the SAME cluster-global ConfigMap key
  on every pod of every shard regardless of `dataShards.count`. Multiple
  data shards safely share one bucket/prefix, so `objectStorage.path` stays
  a single, chart-wide value; nothing here needs a `-datashard-<i>` suffix.
- **`sessionAffinity` alone does not pin remote-shard replica selection;
  `internal/chclient` does.** `sessionAffinity: ClientIP` (see
  ["Multi-replica consistency"](#multi-replica-consistency) above) pins a
  cerberus pod's connection to ONE replica **within the shard that
  Service's selector reaches** — under `dataShards.count > 1` each
  per-shard Service pair still provides that guarantee for ITS OWN shard,
  so a multi-statement request that only ever touches shard 0 (e.g. because
  `CERBERUS_CH_ADDR` defaults there) still gets the same closed
  cross-replica-divergence property it always did. Which replica of every
  OTHER shard a `Distributed` query reads from is decided inside ClickHouse
  by the `load_balancing` setting, invisible to and uncoordinated by any k8s
  Service. Cerberus therefore stamps `load_balancing=first_or_random` +
  `load_balancing_first_offset=0`, plus `use_hedged_requests=0`,
  UNCONDITIONALLY on every data-plane query
  (`internal/chclient/distributed_query_settings.go`), so every statement
  against a remote shard's `Distributed` connection pool deterministically
  selects that ONE offset-0 replica, however slowly it answers, unless
  connecting to it fails (recorded in `system.clusters.errors_count`), it is
  stale past `max_replica_delay_for_distributed_queries`, or it lacks the
  table (this chart's `<replica>` list is rendered in StatefulSet-ordinal
  order with no `<priority>` tag, so offset 0 always names that shard's own
  `-0` pod). See
  [`operations.md`'s per-query-setting table](operations.md#per-query-setting--distributed-behavior)
  for the `Distributed`-forwarding analysis.

  **The trade-off.** This pin concentrates every cerberus read against a
  remote shard's `Distributed` connection on that shard's ONE offset-0
  replica while it stays healthy; the shard's other replicas serve
  durability/failover only, not read-scaling, for as long as this pin
  stands, and a slow offset-0 replica is waited on rather than raced by
  ClickHouse's hedged requests. The pin is fixed: no cerberus setting
  changes it, and ClickHouse cannot override it either (see
  [`operations.md`'s fixed-pins section](operations.md#distributed-read-pins-are-fixed)).
  The
  behaviour is verified empirically on a real multi-replica-per-shard k3d
  cluster by the `datashard-replica-affinity` e2e leg
  (`.github/workflows/e2e.yml`,
  `.github/scripts/e2e-datashard-replica-affinity-verify.mjs`): every
  remote-shard child statement within a genuinely solver-split (`kEff > 1`)
  trace is asserted to land on the SAME `system.query_log.hostname` — and
  specifically on each shard's own ordinal-0 pod, confirming the mechanism,
  not just its consequence — and every statement is asserted to have run
  with `use_hedged_requests=0`.

  See [`helm-clickhouse.background.md`](helm-clickhouse.background.md) for
  how the pin was arrived at and why the trade-off is permanent.

## What's out of scope

The verification of `internal/chopt`'s per-query settings against a real
`Distributed` table and the runtime proof of `dataShards.count > 1` under
concurrent load live outside this chart: the settings analysis is
[`operations.md`'s Distributed-query settings section](operations.md#clickhouse-distributed-query-settings-error-taxonomy-and-known-risks),
and the runtime proof is the `datashard` e2e lane
([Validation status](#validation-status-experimental-exercised-by-an-informational-e2e-lane)
above). The path remains EXPERIMENTAL by design — an informational lane, no
production support.

`internal/schema/ddl`'s `Config.DataShardCount` wires the local/`Distributed`
split for the base signal tables only. The four opt-in auxiliary features —
DELTA prefix (`DeltaPrefixEnabled`), downsample tier
(`DownsampleTierEnabled`), Loki label catalog (`LokiLabelCatalogEnabled`) and
Tempo tag catalog (`TempoTagCatalogEnabled`) — are single-data-shard-only:
combining `DataShardCount > 1` with any of them is rejected at
config-validation time (`Config.Validate`).

The router-calibration corpus (`cerberus_router_corpus`,
`CERBERUS_CH_OPT_CORPUS_SINK_MODE=chtable`) is NOT in that carve-out. Its
table is provisioned by the corpus sink, which stamps `ON CLUSTER
<CERBERUS_SCHEMA_CLUSTER>` on its own `CREATE` and `ALTER` statements — which
the chart always sets under `dataShards.count > 1` — so the table exists on
every node and an INSERT is correct wherever it lands. Wherever
`CERBERUS_SCHEMA_DATABASE_REPLICATED` (the single-shard `replicas > 1` path)
or `schema.TABLE_ENGINE` (the `ON CLUSTER` path) says the deployment
replicates, the corpus table is created with a bare `ReplicatedMergeTree`
and its rows replicate within each shard's replica set. The corpus gets no
`Distributed` wrapper: rows never leave the shard they were written on, and
the query path never reads them.

---

For the rationale behind these choices — alternatives considered, incidents, measurements — see [helm-clickhouse.background.md](helm-clickhouse.background.md).
