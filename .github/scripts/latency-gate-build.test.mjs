import assert from 'node:assert/strict';
import { test } from 'node:test';
import { buildBoth } from './latency-gate-build.mjs';

function recorder() {
  const calls = [];
  const runCmd = (cmd, args, opts = {}) => {
    calls.push(`${opts.cwd ?? '.'}$ ${cmd} ${args.join(' ')}`);
    if (args[0] === 'rev-parse') return args[1] === 'FETCH_HEAD^{commit}' ? `sha-${calls.length}` : 'checkout-sha';
    return '';
  };
  return { calls, runCmd };
}

test('the base builds from its ref in a worktree, the head from the checkout', () => {
  const { calls, runCmd } = recorder();
  const built = buildBoth({ baseRef: 'v1.25.0', headRef: '', outDir: '/o', runCmd });
  assert.deepEqual(calls, [
    '.$ git fetch --no-tags --depth=1 origin v1.25.0',
    '.$ git rev-parse FETCH_HEAD^{commit}',
    '.$ git worktree add --detach /o/base sha-2',
    '/o/base$ go build -o /o/cerberus-base ./cmd/cerberus',
    '.$ git rev-parse HEAD',
    '.$ go build -o /o/cerberus-head ./cmd/cerberus',
  ]);
  assert.equal(built.base_sha, 'sha-2');
  assert.equal(built.head_sha, 'checkout-sha');
});

test('a named head builds from its ref in a worktree of its own', () => {
  const { calls, runCmd } = recorder();
  const built = buildBoth({ baseRef: 'v1.25.0', headRef: '00cd08110', outDir: '/o', runCmd });
  assert.ok(calls.includes('.$ git fetch --no-tags --depth=1 origin 00cd08110'));
  assert.ok(calls.includes('/o/head$ go build -o /o/cerberus-head ./cmd/cerberus'));
  assert.equal(built.head_ref, '00cd08110');
});

test('a ref that is an option never reaches git', () => {
  const { calls, runCmd } = recorder();
  assert.throws(() => buildBoth({ baseRef: '--upload-pack=x', headRef: '', outDir: '/o', runCmd }));
  assert.deepEqual(calls, []);
});
