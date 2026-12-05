// k8s.test.mjs — node:test guard for lib/k8s.mjs's kubectl/ClickHouse
// helpers (cerberus issue #3096). Everything here is exercised against a
// FAKE kubectl closure, never a real cluster — the real-cluster contract
// (a namespace flag, an exec target, clickhouse-client's own flags) is
// covered live by `just e2e-*` in the real `e2e` CI job, which is the only
// place a real kubectl/ClickHouse exists.
//
// The failure paths of `clickhousePodName`/`chQuery` call the real
// `process.exit` directly (a pre-existing shape from `lib/bwc-k8s.mjs`, kept
// as-is rather than a DI refactor out of this issue's scope) and so are not
// exercised here — a real `process.exit(1)` inside a `node --test` process
// would kill the whole test run, not just fail one assertion. `chQueryRaw`'s
// own never-exits contract is what e2e-wait-otel.mjs actually relies on, and
// is covered below.

import assert from 'node:assert/strict';
import { once } from 'node:events';
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:net';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';

import {
  chQuery,
  chQueryRaw,
  clickhousePodName,
  forwardDiagnostics,
  makeKubectl,
  portOpen,
  waitForClusterHealth,
  waitForForward,
} from './k8s.mjs';

// fakeCapture — records every invocation and answers from a queue of
// canned { status, stdout, stderr } results, FIFO.
function fakeCapture(results) {
  const calls = [];
  const queue = [...results];
  const capture = (cmd, args) => {
    calls.push([cmd, ...args]);
    return queue.shift() ?? { status: 0, stdout: '', stderr: '' };
  };
  return { capture, calls };
}

test('makeKubectl prefixes every call with -n <namespace>', () => {
  const { capture, calls } = fakeCapture([{ status: 0, stdout: 'ok', stderr: '' }]);
  const kubectl = makeKubectl(capture, 'cerberus');
  kubectl(['get', 'pods']);
  assert.deepEqual(calls, [['kubectl', '-n', 'cerberus', 'get', 'pods']]);
});

test('clickhousePodName returns the trimmed pod name on success', () => {
  const { capture } = fakeCapture([{ status: 0, stdout: 'cerberus-clickhouse-0\n', stderr: '' }]);
  const kubectl = makeKubectl(capture, 'cerberus');
  assert.equal(clickhousePodName(kubectl, 'cerberus'), 'cerberus-clickhouse-0');
});

test('chQueryRaw builds the clickhouse-client invocation and never exits on failure', () => {
  const { capture, calls } = fakeCapture([{ status: 1, stdout: '', stderr: 'boom' }]);
  const kubectl = makeKubectl(capture, 'cerberus');
  const res = chQueryRaw(kubectl, 'deploy/clickhouse', { database: 'otel' }, 'SELECT 1');
  assert.equal(res.status, 1);
  assert.deepEqual(calls, [[
    'kubectl', '-n', 'cerberus', 'exec', 'deploy/clickhouse', '--',
    'clickhouse-client', '--user', 'cerberus', '--password', 'cerberus',
    '--database', 'otel', '--query', 'SELECT 1',
  ]]);
});

test('chQueryRaw omits --database and --format when not given', () => {
  const { capture, calls } = fakeCapture([{ status: 0, stdout: '', stderr: '' }]);
  const kubectl = makeKubectl(capture, 'cerberus');
  chQueryRaw(kubectl, 'chpod', {}, 'SELECT 1');
  assert.deepEqual(calls, [[
    'kubectl', '-n', 'cerberus', 'exec', 'chpod', '--',
    'clickhouse-client', '--user', 'cerberus', '--password', 'cerberus', '--query', 'SELECT 1',
  ]]);
});

test('chQuery returns trimmed stdout on success', () => {
  const { capture } = fakeCapture([{ status: 0, stdout: '  42\n', stderr: '' }]);
  const kubectl = makeKubectl(capture, 'cerberus');
  assert.equal(chQuery(kubectl, 'chpod', { database: 'otel' }, 'SELECT count()'), '42');
});

test('waitForClusterHealth resolves once every replica reports errors_count=0', async () => {
  const { capture, calls } = fakeCapture([{ status: 0, stdout: 'ch-0-0\t1\t1\t0\nch-0-1\t1\t2\t0\n', stderr: '' }]);
  const kubectl = makeKubectl(capture, 'cerberus');
  const elapsed = await waitForClusterHealth(kubectl, 'chpod', { database: 'otel' }, {
    cluster: 'bwc_cluster', deadlineMs: 1000, intervalMs: 0,
  });
  assert.ok(elapsed >= 0);
  assert.equal(calls.length, 1);
  assert.match(calls[0].join(' '), /--format TSVRaw/);
  assert.match(calls[0].join(' '), /cluster = 'bwc_cluster'/);
  // Every node's own selection state, not only the exec target's.
  assert.match(calls[0].join(' '), /clusterAllReplicas\('bwc_cluster', system\.clusters\)/);
});

test('waitForClusterHealth retries until errors_count clears', async () => {
  const { capture, calls } = fakeCapture([
    { status: 0, stdout: 'ch-0-0\t1\t1\t0\nch-0-1\t2\t1\t3\n', stderr: '' }, // another node dirty — retries
    { status: 0, stdout: 'ch-0-0\t1\t1\t0\nch-0-1\t2\t1\t0\n', stderr: '' }, // clean — resolves
  ]);
  const kubectl = makeKubectl(capture, 'cerberus');
  await waitForClusterHealth(kubectl, 'chpod', {}, { cluster: 'bwc_cluster', deadlineMs: 1000, intervalMs: 0 });
  assert.equal(calls.length, 2);
});

test('waitForClusterHealth retries a failed poll query instead of exiting', async () => {
  const { capture, calls } = fakeCapture([
    { status: 1, stdout: '', stderr: 'Code: 279. DB::NetException: All connection tries failed' }, // peer not dialable yet
    { status: 0, stdout: 'ch-0-0\t1\t1\t0\nch-0-1\t2\t1\t0\n', stderr: '' }, // clean — resolves
  ]);
  const kubectl = makeKubectl(capture, 'cerberus');
  const elapsed = await waitForClusterHealth(kubectl, 'chpod', {}, { cluster: 'bwc_cluster', deadlineMs: 1000, intervalMs: 0 });
  assert.ok(elapsed >= 0);
  assert.equal(calls.length, 2);
});

test('waitForClusterHealth bounds each poll attempt with a capture timeout', async () => {
  const seenOpts = [];
  const capture = (cmd, args, opts) => {
    seenOpts.push(opts);
    return { status: 0, stdout: 'ch-0-0\t1\t1\t0\n', stderr: '' };
  };
  const { clusterHealthAttemptTimeoutMs } = await import('./k8s.mjs');
  await waitForClusterHealth(makeKubectl(capture, 'cerberus'), 'chpod', {}, {
    cluster: 'bwc_cluster', deadlineMs: 10 * clusterHealthAttemptTimeoutMs, intervalMs: 0,
  });
  assert.equal(seenOpts.length, 1);
  assert.equal(seenOpts[0].timeout, clusterHealthAttemptTimeoutMs);
});

test('waitForClusterHealth reports the last query failure once deadlineMs elapses', async () => {
  const capture = () => ({ status: 1, stdout: '', stderr: 'Code: 279. peer down' });
  await assert.rejects(
    () => waitForClusterHealth(makeKubectl(capture, 'cerberus'), 'chpod', {}, { cluster: 'bwc_cluster', deadlineMs: 15, intervalMs: 5 }),
    /last poll query failed: Code: 279\. peer down/,
  );
});

test('waitForClusterHealth rejects with dirty-row detail once deadlineMs elapses', async () => {
  const capture = () => ({ status: 0, stdout: 'ch-0-0\t1\t1\t7\nch-0-1\t2\t1\t2\n', stderr: '' });
  const kubectl = makeKubectl(capture, 'cerberus');
  await assert.rejects(
    () => waitForClusterHealth(kubectl, 'chpod', {}, { cluster: 'bwc_cluster', deadlineMs: 15, intervalMs: 5 }),
    /node=ch-0-0 shard=1 replica=1 errors_count=7; node=ch-0-1 shard=2 replica=1 errors_count=2/,
  );
});

test('the default cluster-health deadline spans enough half-lives to clear a startup-race errors_count', async () => {
  const { clusterHealthDefaultDeadlineSeconds, clusterHealthSettleHalfLives, distributedReplicaErrorHalfLifeSeconds } =
    await import('./k8s.mjs');
  // ClickHouse halves errors_count once per half-life; a count of N clears
  // after ceil(log2(N + 1)) of them. The startup race leaves up to 3 refused
  // dials per target, so one half-life (the old default) could never observe
  // a clean cluster from a count of 2 or 3.
  const maxStartupRaceErrors = 3;
  const halfLivesToClear = Math.ceil(Math.log2(maxStartupRaceErrors + 1));
  assert.ok(
    clusterHealthSettleHalfLives >= halfLivesToClear,
    `default deadline spans ${clusterHealthSettleHalfLives} half-lives; ${halfLivesToClear} are needed to decay errors_count=${maxStartupRaceErrors} to 0`,
  );
  assert.equal(clusterHealthDefaultDeadlineSeconds, clusterHealthSettleHalfLives * distributedReplicaErrorHalfLifeSeconds);
});

// waitForForward — the seed scripts' port-forward wait (#4421). Each case uses
// a scripted probe, so only the wait's own decisions are under test.
test('waitForForward returns ready as soon as the local port accepts', async () => {
  let probes = 0;
  const result = await waitForForward(19000, {
    deadlineMs: 5_000,
    intervalMs: 1,
    portOpenFn: async () => ++probes >= 3,
  });
  assert.deepEqual(result, { ready: true });
  assert.equal(probes, 3);
});

test('waitForForward fails at once when the forwarder exits, without waiting out the bound', async () => {
  let probes = 0;
  const started = Date.now();
  const result = await waitForForward(19000, {
    deadlineMs: 60_000,
    intervalMs: 1,
    portOpenFn: async () => { probes += 1; return false; },
    forwarderExited: () => probes >= 2,
  });
  assert.equal(result.ready, false);
  assert.match(result.reason, /exited before accepting/);
  assert.ok(Date.now() - started < 5_000, 'an exited forwarder ends the wait, not the bound');
});

test('waitForForward gives up at its bound, naming it', async () => {
  const result = await waitForForward(19000, { deadlineMs: 30, intervalMs: 5, portOpenFn: async () => false });
  assert.equal(result.ready, false);
  assert.match(result.reason, /no connection accepted on 127\.0\.0\.1:19000 within 0\.03s/);
});

test('portOpen reports a real listener open and a closed port closed', async () => {
  const server = createServer().listen(0, '127.0.0.1');
  await once(server, 'listening');
  const { port } = server.address();
  try {
    assert.equal(await portOpen(port), true);
  } finally {
    server.close();
  }
  await once(server, 'close');
  assert.equal(await portOpen(port), false);
});

test('forwardDiagnostics prints the forwarder log and the pods behind the Service', () => {
  const dir = mkdtempSync(join(tmpdir(), 'pf-diag-'));
  const logPath = join(dir, 'pf.log');
  writeFileSync(logPath, 'supervisor: port-forward svc/clickhouse 19000:9000 exited; respawning in 1s\n');
  const calls = [];
  const kubectl = (args) => {
    calls.push(args.join(' '));
    if (args[1] === 'svc') return { status: 0, stdout: '{"app.kubernetes.io/component":"clickhouse"}', stderr: '' };
    if (args[1] === 'pods') return { status: 0, stdout: 'cerberus-clickhouse-0   1/1   Running', stderr: '' };
    return { status: 0, stdout: 'clickhouse   10.42.0.9:9000', stderr: '' };
  };
  try {
    const out = forwardDiagnostics(kubectl, { service: 'clickhouse', logPath });
    assert.match(out, /respawning in 1s/);
    assert.match(out, /cerberus-clickhouse-0 {3}1\/1 {3}Running/);
    assert.match(out, /10\.42\.0\.9:9000/);
    assert.ok(calls.includes('get pods -l app.kubernetes.io/component=clickhouse -o wide'), calls.join('\n'));
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test('forwardDiagnostics reports the Service itself when its selector is unreadable', () => {
  const calls = [];
  const kubectl = (args) => {
    calls.push(args.join(' '));
    return { status: 0, stdout: 'map[app:clickhouse]', stderr: '' };
  };
  const out = forwardDiagnostics(kubectl, { service: 'clickhouse', logPath: '/nonexistent/pf.log' });
  assert.match(out, /--- port-forward log \(\/nonexistent\/pf\.log\) ---\n\(empty\)/);
  assert.match(out, /--- svc\/clickhouse ---\nno selector/);
  assert.equal(calls.length, 1, 'no pod lookup without a selector');
});
