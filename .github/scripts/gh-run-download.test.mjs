// gh-run-download.test.mjs — node:test guard for the artifact-download retry:
// a transient artifact-store refusal is retried from an emptied destination, a
// 4xx or a missing artifact fails on the first attempt, and the script never
// empties a directory it did not create.

import { test } from 'node:test';
import assert from 'node:assert/strict';

import { destinationOf, downloadWithRetry } from './gh-run-download.mjs';

const args = ['123', '--pattern', 'crawl-slice-k3d-*', '--dir', 'crawl-slices'];

function scripted(...results) {
  const calls = [];
  const spawn = (program, argv) => {
    calls.push([program, ...argv]);
    return results[Math.min(calls.length, results.length) - 1];
  };
  return { calls, spawn };
}

function run(results, overrides = {}) {
  const removed = [];
  const { calls, spawn } = scripted(...results);
  const result = downloadWithRetry({
    args,
    spawn,
    sleep: () => {},
    onLog: () => {},
    exists: () => false,
    remove: (dir) => removed.push(dir),
    ...overrides,
  });
  return { result, calls, removed };
}

const egress = { status: 1, stderr: 'error downloading crawl-slice-k3d-0: HTTP 503: 503 Egress is over the account limit.\n' };

test('a transient refusal is retried from an emptied destination', () => {
  const { result, calls, removed } = run([egress, { status: 0 }]);
  assert.deepEqual(result, { status: 0, attempts: 2, verdict: 'succeeded' });
  assert.deepEqual(calls[0], ['gh', 'run', 'download', ...args]);
  assert.equal(calls.length, 2);
  assert.deepEqual(removed, ['crawl-slices'], 'the partial first attempt is removed before the second');
});

test('502 and 504 are retried too', () => {
  for (const stderr of ['HTTP 502: Bad Gateway', 'HTTP 504: Gateway Timeout']) {
    const { result } = run([{ status: 1, stderr }, { status: 0 }]);
    assert.equal(result.attempts, 2, stderr);
  }
});

test('a 4xx or a missing artifact fails on the first attempt', () => {
  for (const stderr of [
    'error downloading crawl-slice-k3d-0: HTTP 404: Not Found',
    'HTTP 422: Validation Failed',
    'no artifact matches any of the names or patterns provided',
  ]) {
    const { result, calls, removed } = run([{ status: 1, stderr }, { status: 0 }]);
    assert.deepEqual(result, { status: 1, attempts: 1, verdict: 'not-transient' }, stderr);
    assert.equal(calls.length, 1, stderr);
    assert.deepEqual(removed, [], stderr);
  }
});

test('the destination must not exist beforehand, so nothing it did not create is removed', () => {
  assert.throws(() => run([{ status: 0 }], { exists: () => true }), /crawl-slices already exists/);
  assert.throws(() => run([{ status: 0 }], { args: ['123', '--pattern', 'x'] }), /needs --dir/);
});

test('destinationOf reads every spelling of the flag', () => {
  assert.equal(destinationOf(['1', '--dir', 'a']), 'a');
  assert.equal(destinationOf(['1', '-D', 'b']), 'b');
  assert.equal(destinationOf(['1', '--dir=c']), 'c');
  assert.equal(destinationOf(['1', '--pattern', 'x']), undefined);
});
