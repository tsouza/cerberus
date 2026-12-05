// k8s.mjs — shared k8s + in-cluster-ClickHouse lookups for the e2e Node
// scripts (cerberus issues #3075, #3082, #3096).
//
// Started as `lib/bwc-k8s.mjs`, scoped to the bundled-ClickHouse ("bwc") e2e
// verify scripts alone (`e2e-bwc-verify-placement.mjs` and
// `e2e-bwc-verify-mode-toggle.mjs`), which both needed a namespaced
// `kubectl` runner and a "find the bundled ClickHouse pod" lookup.
// `e2e-datashard-verify.mjs` (issue #3079) became a third consumer of
// `makeKubectl` — nothing here is actually bwc-specific — and issue #3096's
// `e2e-wait-otel.mjs` needs the same `kubectl`-exec ClickHouse query pattern
// those bwc scripts each re-implemented locally as their own `chQuery`.
// Renamed and promoted rather than left as a second parallel k8s-helper
// module: one source of truth for every e2e script that needs to shell a
// `kubectl`/ClickHouse command into the cluster (CLAUDE.md's DRY rule).
//
// Before adding a NEW helper here, check whether an existing e2e script
// already has an equivalent inlined before reaching for a parallel
// implementation. `chQuery` takes an optional `format` (the
// `--format TSVRaw` shape `e2e-datashard-verify.mjs` and
// `e2e-datashard-replica-affinity-verify.mjs` both read multi-column rows
// through, each behind a two-line row-splitting wrapper of its own), so a
// new script needing a different output format passes it here rather than
// re-implementing the `kubectl exec ... clickhouse-client` invocation.
// `waitForClusterHealth` (cerberus issue #3172) is the same story one level
// up: it started as `e2e-datashard-replica-affinity-verify.mjs`'s own
// private poll loop and was promoted here so every datashard-lane script
// that fires load right after `just e2e-datashard-up` can wait out the
// same startup race, not just the one script that first hit it.

import { existsSync, readFileSync } from 'node:fs';
import { connect } from 'node:net';

import { error } from './gh.mjs';
import { pollUntil } from './poll.mjs';

// Returns a `kubectl(args, opts) => capture() result` closure pinned to the
// given namespace.
export function makeKubectl(capture, ns) {
  return (args, opts = {}) => capture('kubectl', ['-n', ns, ...args], opts);
}

// Resolve the bundled ClickHouse pod by the chart's immutable selector
// label. Exits 1 (with an ::error:: annotation) if no such pod exists yet —
// callers never need to handle a missing pod themselves.
export function clickhousePodName(kubectl, ns) {
  const res = kubectl([
    'get', 'pod',
    '-l', 'app.kubernetes.io/component=clickhouse',
    '-o', 'jsonpath={.items[0].metadata.name}',
  ]);
  const name = res.stdout.trim();
  if (res.status !== 0 || !name) {
    error(`could not resolve bundled ClickHouse pod in namespace ${ns}: ${res.stderr.trim()}`);
    process.exit(1);
  }
  return name;
}

// Run a ClickHouse query inside a pod/Deployment via `kubectl exec ... --
// clickhouse-client`, WITHOUT exiting on failure — the caller decides what a
// non-zero status means (e2e-wait-otel.mjs's poll loop treats a not-yet-
// query-able ClickHouse as "count is 0 so far", never a hard failure).
// `target` is anything `kubectl exec` accepts (a pod name, or `deploy/foo`).
// `timeoutMs`, when set, kills the `kubectl exec` after that long (the
// result then carries a non-zero status), so a query stuck on a hung peer
// cannot hold the caller past its own deadline.
export function chQueryRaw(kubectl, target, { database, user = 'cerberus', password = 'cerberus', format, timeoutMs } = {}, sql) {
  const args = ['exec', target, '--', 'clickhouse-client', '--user', user, '--password', password];
  if (database) args.push('--database', database);
  if (format) args.push('--format', format);
  args.push('--query', sql);
  return timeoutMs ? kubectl(args, { timeout: timeoutMs }) : kubectl(args);
}

// chQueryRaw, but exits 1 (with an ::error:: annotation) on a non-zero
// status and returns the trimmed stdout directly — the shape every
// assertion-style verify script (never a best-effort poll) wants.
export function chQuery(kubectl, target, opts, sql) {
  const res = chQueryRaw(kubectl, target, opts, sql);
  if (res.status !== 0) {
    error(`clickhouse query failed: ${sql}\n${res.stderr.trim()}`);
    process.exit(1);
  }
  return res.stdout.trim();
}

// distributedReplicaErrorHalfLifeSeconds is ClickHouse's default
// `distributed_replica_error_half_life`: `system.clusters.errors_count`
// HALVES every this-many seconds (PoolWithFailoverBase decays
// error_count by one bit per elapsed half-life), so a count of N reaches
// 0 only after ceil(log2(N + 1)) half-lives.
export const distributedReplicaErrorHalfLifeSeconds = 60;

// clusterHealthSettleHalfLives sizes the DEFAULT wait for a clean cluster:
// the startup race waitForClusterHealth exists for leaves 1-3 refused
// dials per target (one per peer that was not yet dialable), and a count of
// 2-3 needs TWO half-lives to decay to 0. A single-half-life deadline
// (which every caller used to default to) times out on a cluster whose
// errors_count is still 1 — healthy, merely decaying — and reports the
// race it was meant to wait out as a failure.
export const clusterHealthSettleHalfLives = 2;

// clusterHealthDefaultDeadlineSeconds is what a verify script waits for a
// clean errors_count when HEALTH_POLL_SECONDS is not set — the one source
// every datashard-lane script reads it from.
export const clusterHealthDefaultDeadlineSeconds =
  clusterHealthSettleHalfLives * distributedReplicaErrorHalfLifeSeconds;

// clusterHealthPollIntervalMs is deliberately wider than pollUntil's own
// DEFAULT_POLL_INTERVAL_MS: each iteration here spawns a fresh `kubectl
// exec` + `clickhouse-client` subprocess (chQuery has no persistent-session
// mode), and the phenomenon this poll waits out — the errors_count decay
// above — moves once per half-life, so sub-second responsiveness buys
// nothing a caller could observe. 5s keeps a worst-case wait to a few dozen
// subprocess spawns while staying far finer than the time constant it is
// tracking.
const clusterHealthPollIntervalMs = 5_000;

// clusterHealthAttemptTimeoutMs bounds ONE poll attempt. A
// `clusterAllReplicas` read waits on every peer, and a peer that accepts TCP
// but never answers would otherwise hold the attempt for clickhouse-client's
// own receive timeout (300s) — far past any caller's deadline. An attempt
// that hits this bound counts as "not clean yet" and the poll retries.
export const clusterHealthAttemptTimeoutMs = 20_000;

// waitForClusterHealth polls `system.clusters` until every (shard, replica)
// row's errors_count is 0 on EVERY node of the cluster, or deadlineMs
// elapses (cerberus issue #3148, promoted to this shared module by issue
// #3172 — same class as #3109/PR #3125's mode-toggle readiness race).
//
// The error counts are per NODE: each ClickHouse server keeps its own
// `PoolWithFailoverBase` state for the peers it dials, and any data-shard-0
// replica can be the initiator a cerberus pod's sessionAffinity lands on.
// Reading only `target`'s own `system.clusters` would pass while another
// initiator still carries a refused dial, so the poll reads every node's
// view through `clusterAllReplicas`.
//
// THE RACE THIS EXISTS TO CLOSE: `just e2e-datashard-up`'s readiness gate
// is `kubectl rollout status`, which only proves each ClickHouse pod's own
// container passed its liveness/readiness probe — NOT that its inter-node
// connections to every OTHER data shard (and, on a multi-replica-per-shard
// topology, every peer replica) are already dialable. The first cross-node
// dial issued before that settles gets refused, and ClickHouse increments
// the target's `system.clusters.errors_count` server-side
// (`PoolWithFailoverBase::Pool::error_count`) — during that decay window a
// verify script observing replica/shard selection, or firing load that
// assumes a settled cluster, would see behavior the startup race caused
// rather than the steady-state behavior it means to check. This is why the
// wait belongs here rather than in any ONE verify script: every datashard-
// lane script that fires load right after cluster-up is exposed to it.
//
// `target` and `chOpts` are chQueryRaw's own (a pod name or `deploy/foo`, and
// `{ database, user, password }`). Returns the elapsed seconds on success.
// Throws with the last-seen dirty rows on timeout — firing load into a
// cluster that never settled would only reproduce the exact race this poll
// exists to wait out.
export async function waitForClusterHealth(kubectl, target, chOpts, { cluster, deadlineMs, intervalMs = clusterHealthPollIntervalMs } = {}) {
  const start = Date.now();
  let lastDirty = [];
  let lastQueryFailure = '';
  const ok = await pollUntil(
    async () => {
      const remainingMs = Math.max(1, deadlineMs - (Date.now() - start));
      // chQueryRaw, never chQuery: a peer that is not dialable yet makes
      // `clusterAllReplicas` fail (code 279) — that is exactly the
      // not-settled state this poll waits out, so it retries instead of
      // exiting the process on the first attempt.
      const res = chQueryRaw(
        kubectl,
        target,
        { ...chOpts, format: 'TSVRaw', timeoutMs: Math.min(clusterHealthAttemptTimeoutMs, remainingMs) },
        `SELECT hostName() AS node, shard_num, replica_num, errors_count
         FROM clusterAllReplicas('${cluster}', system.clusters) WHERE cluster = '${cluster}'
         ORDER BY node, shard_num, replica_num`,
      );
      if (res.status !== 0) {
        lastQueryFailure = res.stderr.trim();
        return false;
      }
      lastQueryFailure = '';
      const rows = res.stdout.split('\n').map((l) => l.trimEnd()).filter((l) => l.length > 0);
      lastDirty = rows.map((r) => r.split('\t')).filter(([, , , errorsCount]) => Number(errorsCount) !== 0);
      return lastDirty.length === 0;
    },
    { deadlineMs, intervalMs, label: 'cluster-health' },
  );
  if (!ok) {
    const detail = lastQueryFailure
      ? `last poll query failed: ${lastQueryFailure}`
      : lastDirty
          .map(([node, shard, replica, n]) => `node=${node} shard=${shard} replica=${replica} errors_count=${n}`)
          .join('; ');
    throw new Error(
      `system.clusters never reached a clean state (errors_count=0 for every replica, on every node) within ` +
        `${(deadlineMs / 1000).toFixed(0)}s: ${detail} — firing load now would risk observing a ` +
        `decision still influenced by the connection errors this poll exists to wait out`,
    );
  }
  return (Date.now() - start) / 1000;
}

// ---------------------------------------------------------------------------
// The seed scripts' port-forward wait (e2e-seed.mjs, e2e-seed-rolling.mjs).
//
// `kubectl port-forward` listens on its local port only after it has resolved
// the Service to a pod and opened its stream to that pod through the API
// server. While the cluster is absorbing a burst of new pods, as it is right
// after an e2e bring-up applies its fixtures, that setup takes seconds instead
// of a tenth of one. A fixed ten one-second probes lost that race (#4421). The
// wait now ends on the forward itself: it returns as soon as the local port
// accepts a connection, fails at once if the forwarder exits, and is bounded
// only by kubectl's own default `--pod-running-timeout`, the longest kubectl
// itself will wait for the pod before giving up.

// kubectl's default `--pod-running-timeout`.
export const kubectlPodRunningTimeoutMs = 60_000;
export const forwardProbeIntervalMs = 500;

// portOpen — true once a raw TCP connect to 127.0.0.1:port succeeds.
export function portOpen(port) {
  return new Promise((resolve) => {
    const sock = connect({ host: '127.0.0.1', port }, () => {
      sock.end();
      resolve(true);
    });
    sock.on('error', () => resolve(false));
  });
}

// waitForForward — { ready: true } once the forward's local port accepts a
// connection; { ready: false, reason } when the forwarder exited first
// (`forwarderExited`, for a forward that is not respawned by a supervisor) or
// the bound passed.
export async function waitForForward(
  port,
  {
    deadlineMs = kubectlPodRunningTimeoutMs,
    intervalMs = forwardProbeIntervalMs,
    portOpenFn = portOpen,
    forwarderExited = () => false,
  } = {},
) {
  let exited = false;
  const settled = await pollUntil(
    async () => {
      if (await portOpenFn(port)) return true;
      exited = forwarderExited();
      return exited;
    },
    { deadlineMs, intervalMs, label: 'port-forward' },
  );
  if (!settled) return { ready: false, reason: `no connection accepted on 127.0.0.1:${port} within ${deadlineMs / 1000}s` };
  if (exited) return { ready: false, reason: 'the port-forward exited before accepting a connection' };
  return { ready: true };
}

// forwardDiagnostics — what a failed forward wait prints: the forwarder's own
// log, and the status of the pods behind the Service it forwards to.
export function forwardDiagnostics(kubectl, { service, logPath }) {
  const sections = [];
  const log = existsSync(logPath) ? readFileSync(logPath, 'utf8').trim() : '';
  sections.push(`--- port-forward log (${logPath}) ---\n${log || '(empty)'}`);
  const selector = kubectl(['get', 'svc', service, '-o', 'jsonpath={.spec.selector}']);
  let labels = '';
  try {
    labels = Object.entries(JSON.parse(selector.stdout || '{}')).map(([k, v]) => `${k}=${v}`).join(',');
  } catch {
    // Not JSON: the Service reports no usable selector, so labels stays empty.
  }
  if (selector.status !== 0 || !labels) {
    sections.push(`--- svc/${service} ---\n${(selector.stderr || 'no selector').trim()}`);
    return sections.join('\n');
  }
  const pods = kubectl(['get', 'pods', '-l', labels, '-o', 'wide']);
  sections.push(`--- pods behind svc/${service} (${labels}) ---\n${(pods.stdout || pods.stderr).trim()}`);
  const endpoints = kubectl(['get', 'endpoints', service, '-o', 'wide']);
  sections.push(`--- endpoints/${service} ---\n${(endpoints.stdout || endpoints.stderr).trim()}`);
  return sections.join('\n');
}
