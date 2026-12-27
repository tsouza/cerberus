// rust-coverage.test.mjs — node:test guard for the per-crate coverage floor,
// with a stub cargo: every default member is measured alone at the floor, and
// one that falls short fails the run without hiding the others.

import { test } from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { chmodSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { delimiter, dirname, join } from 'node:path';
import process from 'node:process';
import { fileURLToPath } from 'node:url';

const SCRIPT = join(dirname(fileURLToPath(import.meta.url)), 'rust-coverage.mjs');

const metadata = (members) =>
  JSON.stringify({
    packages: ['a', 'b', 'fuzz'].map((name) => ({ name, id: `path+${name}` })),
    workspace_members: ['path+a', 'path+b', 'path+fuzz'],
    workspace_default_members: members,
  });

// run — the script against a cargo that answers `members` and fails to cover
// the crate `short`; the calls to `cargo llvm-cov` it made.
function run({ members, short = '' }) {
  const root = mkdtempSync(join(tmpdir(), 'rust-coverage-'));
  try {
    mkdirSync(join(root, 'rust'));
    const cargo = join(root, 'cargo');
    const calls = join(root, 'calls');
    writeFileSync(calls, '');
    writeFileSync(
      cargo,
      `#!/bin/sh
if [ "$1" = metadata ]; then echo '${metadata(members)}'; exit 0; fi
echo "$*" >> '${calls}'
case "$*" in *"--package ${short} "*) exit 1;; esac
`,
    );
    chmodSync(cargo, 0o755);
    const { status, stdout, stderr } = spawnSync(process.execPath, [SCRIPT], {
      env: { ...process.env, REPO_ROOT: root, PATH: `${root}${delimiter}${process.env.PATH}` },
      encoding: 'utf8',
    });
    return { status, output: stdout + stderr, calls: readFileSync(calls, 'utf8').split('\n').filter(Boolean) };
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
}

const CLEAN = 'llvm-cov clean --workspace';
const measured = (crate) => `llvm-cov nextest --locked --package ${crate} --fail-under-lines 100`;

test('every default member is measured alone, from a clean build, at a floor of every line', () => {
  const { status, output, calls } = run({ members: ['path+a', 'path+b'] });
  assert.equal(status, 0, output);
  assert.deepEqual(calls, [CLEAN, measured('a'), CLEAN, measured('b')]);
});

test('a crate below its floor fails the run, and the next is still measured', () => {
  const { status, output, calls } = run({ members: ['path+a', 'path+b'], short: 'a' });
  assert.equal(status, 1);
  assert.match(output, /::error::a: /);
  assert.doesNotMatch(output, /::error::b: /);
  assert.deepEqual(calls, [CLEAN, measured('a'), CLEAN, measured('b')]);
});

test('a workspace without a crate to measure fails', () => {
  const { status, output } = run({ members: [] });
  assert.equal(status, 1);
  assert.match(output, /no default member/);
});
