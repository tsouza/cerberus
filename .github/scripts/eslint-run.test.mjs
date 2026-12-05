// eslint-run.test.mjs — proves the ESLint gate fails on each defect class it
// exists for, and passes a clean tree.
//
// Every case runs the real CLI (`node eslint-run.mjs`) against the real
// repo-root `eslint.config.mjs`, over a throwaway git repository in a temp
// directory: an unused import, an undefined name, an import of an export the
// target module does not have, and an import of a file that does not exist.
// Each must exit 1 naming its rule; the clean fixture must exit 0. Turning any
// of those rules off in the config turns its case red here.

import { strict as assert } from 'node:assert';
import { spawnSync } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import process from 'node:process';
import { fileURLToPath } from 'node:url';
import { test } from 'node:test';

import { pinnedVersion } from './eslint-run.mjs';

const SCRIPT = fileURLToPath(new URL('./eslint-run.mjs', import.meta.url));
const ROOT_PACKAGE = fileURLToPath(new URL('../../package.json', import.meta.url));
const ROOT_LOCK = fileURLToPath(new URL('../../package-lock.json', import.meta.url));

// The module every fixture may import from.
const LIB = 'export const answer = 42;\n';

// fixtureRepo — a git repository holding `files`, with every file tracked, so
// the no-argument whole-tree mode (`git ls-files`) is what finds them.
function fixtureRepo(t, files) {
  const dir = mkdtempSync(join(tmpdir(), 'eslint-run-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  for (const [name, text] of Object.entries(files)) writeFileSync(join(dir, name), text);
  const init = spawnSync('git', ['init', '-q'], { cwd: dir, encoding: 'utf8' });
  assert.equal(init.status, 0, init.stderr);
  const add = spawnSync('git', ['add', '--', ...Object.keys(files)], { cwd: dir, encoding: 'utf8' });
  assert.equal(add.status, 0, add.stderr);
  return dir;
}

function lint(cwd, args = []) {
  const env = { ...process.env };
  delete env.GITHUB_ACTIONS;
  return spawnSync(process.execPath, [SCRIPT, ...args], { cwd, env, encoding: 'utf8' });
}

const DEFECTS = [
  {
    name: 'an unused import',
    rule: 'no-unused-vars',
    source: "import { answer } from './lib.mjs';\n\nexport const value = 1;\n",
  },
  {
    name: 'an undefined name',
    rule: 'no-undef',
    source: "import { answer } from './lib.mjs';\n\nexport const value = answer + undefinedName;\n",
  },
  {
    name: 'an import of a missing named export',
    rule: 'import-x/named',
    source: "import { answer, question } from './lib.mjs';\n\nexport const value = [answer, question];\n",
  },
  {
    name: 'an import of a missing file',
    rule: 'import-x/no-unresolved',
    source: "import { answer } from './gone.mjs';\n\nexport const value = answer;\n",
  },
];

for (const defect of DEFECTS) {
  test(`the gate fails on ${defect.name}`, (t) => {
    const dir = fixtureRepo(t, { 'lib.mjs': LIB, 'main.mjs': defect.source });
    const res = lint(dir);
    assert.equal(res.status, 1, `expected exit 1\n${res.stdout}${res.stderr}`);
    assert.match(res.stdout, new RegExp(`main\\.mjs[\\s\\S]*\\b${defect.rule.replace('/', '\\/')}\\b`));
    assert.match(res.stdout, /::error::eslint: 1 finding\(s\) in 1 file\(s\)/);
  });
}

test('the gate passes a clean tree', (t) => {
  const dir = fixtureRepo(t, {
    'lib.mjs': LIB,
    'main.mjs': "import { readFileSync } from 'node:fs';\nimport { answer } from './lib.mjs';\n\n" +
      'export const value = answer;\nexport const read = (path, _unusedOption) => readFileSync(path, process.env.ENCODING);\n',
  });
  const res = lint(dir);
  assert.equal(res.status, 0, `expected exit 0\n${res.stdout}${res.stderr}`);
  assert.match(res.stdout, /eslint: 2 file\(s\) clean/);
});

test('named files are linted without consulting git', (t) => {
  const dir = fixtureRepo(t, { 'lib.mjs': LIB, 'main.mjs': DEFECTS[1].source });
  assert.equal(lint(dir, ['lib.mjs']).status, 0);
  assert.equal(lint(dir, ['main.mjs']).status, 1);
});

test('GITHUB_ACTIONS annotates each finding on its line', (t) => {
  const dir = fixtureRepo(t, { 'lib.mjs': LIB, 'main.mjs': DEFECTS[1].source });
  const res = spawnSync(process.execPath, [SCRIPT], {
    cwd: dir,
    env: { ...process.env, GITHUB_ACTIONS: 'true' },
    encoding: 'utf8',
  });
  assert.equal(res.status, 1);
  assert.match(res.stdout, /^::error title=no-undef,file=main\.mjs,line=3,col=\d+::'undefinedName' is not defined\.$/m);
});

test('ESLint is pinned to an exact version that the lockfile resolves', () => {
  const pinned = pinnedVersion();
  assert.match(pinned, /^\d+\.\d+\.\d+$/, 'package.json must pin ESLint exactly');
  const pkg = JSON.parse(readFileSync(ROOT_PACKAGE, 'utf8'));
  const lock = JSON.parse(readFileSync(ROOT_LOCK, 'utf8'));
  for (const [name, version] of Object.entries(pkg.devDependencies)) {
    assert.match(version, /^\d+\.\d+\.\d+$/, `${name} must be pinned exactly`);
    assert.equal(lock.packages[`node_modules/${name}`]?.version, version, `${name} lockfile drifted from package.json`);
  }
});
