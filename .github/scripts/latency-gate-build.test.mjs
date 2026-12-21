import assert from 'node:assert/strict';
import { test } from 'node:test';
import { buildAll, firstParent } from './latency-gate-build.mjs';

const PARENT = 'a'.repeat(40);

function recorder() {
  const calls = [];
  const runCmd = (cmd, args, opts = {}) => {
    calls.push(`${opts.cwd ?? '.'}$ ${cmd} ${args.join(' ')}`);
    if (args[0] === 'rev-parse') return args[1] === 'FETCH_HEAD^{commit}' ? `sha-${calls.length}` : 'checkout-sha';
    if (args[0] === 'cat-file') return `tree ${'t'.repeat(40)}\nparent ${PARENT}\nparent ${'b'.repeat(40)}\nauthor x\n\nmerge`;
    return '';
  };
  return { calls, runCmd };
}

test('the base builds from its ref, the head from the checkout, the merge base from its first parent', () => {
  const { calls, runCmd } = recorder();
  const built = buildAll({ baseRef: 'v1.25.0', headRef: '', mergeBaseRef: '', outDir: '/o', runCmd });
  assert.deepEqual(calls, [
    '.$ git fetch --no-tags --depth=1 origin v1.25.0',
    '.$ git rev-parse FETCH_HEAD^{commit}',
    '.$ git worktree add --detach /o/base sha-2',
    '/o/base$ go build -o /o/cerberus-base ./cmd/cerberus',
    '.$ git rev-parse HEAD',
    '.$ go build -o /o/cerberus-head ./cmd/cerberus',
    '.$ git cat-file -p checkout-sha',
    `.$ git fetch --no-tags --depth=1 origin ${PARENT}`,
    '.$ git rev-parse FETCH_HEAD^{commit}',
    '.$ git worktree add --detach /o/merge-base sha-9',
    '/o/merge-base$ go build -o /o/cerberus-merge-base ./cmd/cerberus',
  ]);
  assert.equal(built.base_sha, 'sha-2');
  assert.equal(built.head_sha, 'checkout-sha');
  assert.equal(built.merge_base_sha, 'sha-9');
});

test('a named head builds from its ref in a worktree of its own, and a named merge base from its ref', () => {
  const { calls, runCmd } = recorder();
  const built = buildAll({ baseRef: 'v1.25.0', headRef: '00cd08110', mergeBaseRef: 'main', outDir: '/o', runCmd });
  assert.ok(calls.includes('.$ git fetch --no-tags --depth=1 origin 00cd08110'));
  assert.ok(calls.includes('/o/head$ go build -o /o/cerberus-head ./cmd/cerberus'));
  assert.ok(calls.includes('.$ git fetch --no-tags --depth=1 origin main'));
  assert.ok(!calls.some((c) => c.includes('cat-file')));
  assert.equal(built.head_ref, '00cd08110');
  assert.equal(built.merge_base_ref, 'main');
});

test('the first parent is read from the commit object, and a root commit has none', () => {
  const { runCmd } = recorder();
  assert.equal(firstParent('c'.repeat(40), { runCmd }), PARENT);
  assert.throws(() => firstParent('c'.repeat(40), { runCmd: () => 'tree x\nauthor y\n\nroot' }), /no parent/);
});

test('a ref that is an option never reaches git', () => {
  const { calls, runCmd } = recorder();
  assert.throws(() => buildAll({ baseRef: '--upload-pack=x', headRef: '', mergeBaseRef: '', outDir: '/o', runCmd }));
  assert.deepEqual(calls, []);
});
