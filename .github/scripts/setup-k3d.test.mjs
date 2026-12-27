// setup-k3d.test.mjs — node:test guard for setup-k3d.mjs. Real curl against a
// local HTTP server: the server runs in a worker because the script blocks
// this thread while curl runs. No network.

import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { once } from 'node:events';
import { mkdtempSync, readFileSync, readdirSync, rmSync, statSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { test } from 'node:test';
import { Worker } from 'node:worker_threads';

import { registryAttempts } from './lib/registry.mjs';
import { installK3d } from './setup-k3d.mjs';

const body = '#!/bin/sh\necho stub-k3d\n';
const bodySha256 = createHash('sha256').update(body).digest('hex');

// serving — run fn against a server answering request N with statuses[N], the
// last one repeating, and return how many requests it got.
async function serving(t, statuses, fn) {
  const hits = new Int32Array(new SharedArrayBuffer(4));
  const worker = new Worker(
    `const { workerData: d, parentPort } = require('node:worker_threads');
     const server = require('node:http').createServer((req, res) => {
       const n = Atomics.add(d.hits, 0, 1);
       const status = d.statuses[Math.min(n, d.statuses.length - 1)];
       res.writeHead(status);
       res.end(status === 200 ? d.body : 'refused');
     });
     server.listen(0, '127.0.0.1', () => parentPort.postMessage(server.address().port));`,
    { eval: true, workerData: { hits, statuses, body } },
  );
  t.after(() => worker.terminate());
  const [port] = await once(worker, 'message');
  const dir = mkdtempSync(join(tmpdir(), 'setup-k3d-test-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  fn({ dir, url: `http://127.0.0.1:${port}/k3d`, backoffStepSeconds: 0, sha256: bodySha256 });
  return { requests: Atomics.load(hits, 0), left: readdirSync(dir), dir };
}

test('a good download is installed executable under the name k3d', async (t) => {
  const { requests, left, dir } = await serving(t, [200], (o) => assert.equal(installK3d(o).attempts, 1));
  assert.equal(requests, 1);
  assert.deepEqual(left, ['k3d']);
  assert.equal(readFileSync(join(dir, 'k3d'), 'utf8'), body);
  assert.equal(statSync(join(dir, 'k3d')).mode & 0o777, 0o755);
});

test('a 503 is retried and the next good answer installs', async (t) => {
  const { requests, left } = await serving(t, [503, 503, 200], (o) => assert.equal(installK3d(o).attempts, 3));
  assert.equal(requests, 3);
  assert.deepEqual(left, ['k3d']);
});

test('a lasting 503 fails after the attempt budget, naming the download', async (t) => {
  const { requests, left } = await serving(t, [503], (o) =>
    assert.throws(() => installK3d(o), new RegExp(`after ${registryAttempts} attempt\\(s\\): every attempt hit a transient fault`)),
  );
  assert.equal(requests, registryAttempts);
  assert.deepEqual(left, []);
});

test('a 404 fails on the first attempt', async (t) => {
  const { requests, left } = await serving(t, [404], (o) =>
    assert.throws(() => installK3d(o), /failed after 1 attempt\(s\): the failure is not transient/),
  );
  assert.equal(requests, 1);
  assert.deepEqual(left, []);
});

test('a wrong checksum fails without a retry and installs nothing', async (t) => {
  const { requests, left } = await serving(t, [200], (o) =>
    assert.throws(() => installK3d({ ...o, sha256: '0'.repeat(64) }), new RegExp(`checksum mismatch.*got ${bodySha256}`)),
  );
  assert.equal(requests, 1);
  assert.deepEqual(left, []);
});

test('every e2e job that brings up a k3d cluster installs k3d through the composite', () => {
  const jobs = readFileSync(resolve('.github/workflows/e2e.yml'), 'utf8').split(/^ {2}(?=[\w-]+:\n)/m);
  const users = jobs.filter((job) => /^\s*(?:- )?run:.*\bjust e2e-(?:[a-z-]+-)?up\b/m.test(job));
  assert.ok(users.length > 0, 'no job runs a `just e2e-*up` recipe: this scan is broken, not the workflow');
  for (const job of users) {
    assert.match(job, /uses: \.\/\.github\/actions\/setup-k3d\n/, `job ${job.split(':')[0]} does not install k3d`);
  }
});
