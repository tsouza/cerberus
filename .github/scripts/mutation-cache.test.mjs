import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

import {
  MUTANT_PROVENANCE_FILE,
  MUTANT_PROVENANCE_SCHEMA,
  PRODUCING_WORKFLOW,
  aggregateProblems,
  collectKeyInputs,
  gitBlobSha,
  harnessBlobs,
  provenanceDir,
  rapidDeterminismProblems,
  toolchainFingerprint,
  verifyProducingRun,
  literalRelativePaths,
  mutantCacheSalt,
  mutantVerifyProblem,
  pickMutantCacheEntry,
  runnerScriptHashes,
} from './mutation-cache.mjs';
import {
  KEY_INPUT_CLASSES,
  buildEntry,
  canonicalJson,
  legCacheKey,
  phaseRowForKey,
  timingStability,
  validateEntry,
  validateProvenance,
} from './lib/mutation-cache.mjs';
import { NOT_FOUND_NULL } from './lib/gh-api.mjs';

const here = dirname(fileURLToPath(import.meta.url));
const runUrl = 'https://github.com/o/r/actions/runs/123';

function sh(cwd, cmd, args) {
  const r = spawnSync(cmd, args, { cwd, encoding: 'utf8' });
  assert.equal(r.status, 0, `${cmd} ${args.join(' ')}: ${r.stderr}`);
  return r.stdout;
}

// repo builds a real Go module: scope `a` imports `b`, a's test reads the
// literal path ../fixtures, and `c` plus `notes/` sit outside the closure.
function repo(t) {
  const root = mkdtempSync(join(tmpdir(), 'mutation-cache-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const files = {
    'go.mod': 'module example.com/m\n\ngo 1.21\n',
    'go.sum': '',
    '.gremlins.yaml': 'unleash:\n  workers: 0\n',
    'a/a.go': 'package a\n\nimport "example.com/m/b"\n\nfunc A() int { return b.B() + 1 }\n',
    'a/a_test.go':
      'package a\n\nimport (\n\t"path/filepath"\n\t"testing"\n)\n\n' +
      'var fixtures = filepath.Join("..", "fixtures")\n\nfunc TestA(t *testing.T) { _ = fixtures; if A() != 2 { t.Fatal() } }\n',
    'a/testdata/golden.txt': 'golden\n',
    'b/b.go': 'package b\n\nfunc B() int { return 1 }\n',
    'c/c.go': 'package c\n\nfunc C() int { return 3 }\n',
    'fixtures/data.txt': 'data\n',
    'notes/readme.txt': 'unrelated\n',
  };
  for (const [p, body] of Object.entries(files)) {
    mkdirSync(dirname(join(root, p)), { recursive: true });
    writeFileSync(join(root, p), body);
  }
  sh(root, 'git', ['init', '-q']);
  sh(root, 'git', ['-c', 'user.email=t@t', '-c', 'user.name=t', 'add', '-A']);
  sh(root, 'git', ['-c', 'user.email=t@t', '-c', 'user.name=t', 'commit', '-qm', 'base']);
  return root;
}

const baseParams = {
  scope: './a',
  phaseRow: { phase: 'p1', scope: './a', efficacy: 90, workers: 0, exclude_files: '' },
  diffRef: '',
  runnerEnv: { MUTANT_TIMEOUT_MIN: '15s', MUTANT_TIMEOUT_MAX: '120s' },
  toolchain: {
    version: 'go version go1.26.4 linux/amd64',
    env: { CGO_ENABLED: '1', GOEXPERIMENT: '', GOFLAGS: '' },
    git: 'git version 2.55.0',
    gitConfig: { 'diff.renames': 'true', 'diff.renameLimit': '1000', 'diff.algorithm': 'myers' },
  },
  gremlins: { module: 'github.com/tsouza/gremlins/cmd/gremlins', ref: 'r1', commit: 'a'.repeat(40) },
  scripts: { 'mutation-run.mjs': 'h1', 'lib/gh.mjs': 'h2' },
  runner: { RUNNER_OS: 'Linux', RUNNER_ARCH: 'X64', ImageOS: 'ubuntu24', ImageVersion: '20260901.1', kernel: '6.8.0', node: 'v24.0.0' },
};

function keyOf(root, over = {}) {
  return legCacheKey(collectKeyInputs({ root, ...baseParams, ...over }));
}

function edit(root, path, body) {
  writeFileSync(join(root, path), body);
}

test('the key is stable for identical input and carries no absolute path', (t) => {
  const root = repo(t);
  assert.equal(keyOf(root), keyOf(root));
  const inputs = collectKeyInputs({ root, ...baseParams });
  assert.ok(!canonicalJson(inputs).includes(root), 'key inputs must be relative to the checkout');
  assert.deepEqual(Object.keys(inputs).sort(), [...KEY_INPUT_CLASSES].sort());
});

// Each case flips one input class and asserts the key moves. Dropping that
// class from the key (or from the collector) makes its case fail.
const flips = [
  ['a dependency package source file', (root) => edit(root, 'b/b.go', 'package b\n\nfunc B() int { return 2 }\n')],
  ['a scope source file', (root) => edit(root, 'a/a.go', 'package a\n\nimport "example.com/m/b"\n\nfunc A() int { return b.B() }\n')],
  ['a test file', (root) => edit(root, 'a/a_test.go', `${readFileSync(join(root, 'a/a_test.go'), 'utf8')}// more\n`)],
  ['a testdata file', (root) => edit(root, 'a/testdata/golden.txt', 'changed\n')],
  ['an embedded subdirectory file', (root) => {
    mkdirSync(join(root, 'a/templates'), { recursive: true });
    edit(root, 'a/templates/t.tmpl', 'changed\n');
  }],
  ['a data root a test reads by literal path', (root) => edit(root, 'fixtures/data.txt', 'changed\n')],
  ['go.sum', (root) => edit(root, 'go.sum', 'example.com/x v1.0.0 h1:AAAA=\n')],
  ['go.mod', (root) => edit(root, 'go.mod', 'module example.com/m\n\ngo 1.22\n')],
  ['.gremlins.yaml', (root) => edit(root, '.gremlins.yaml', 'unleash:\n  workers: 2\n')],
];
for (const [name, mutate] of flips) {
  test(`the key changes with ${name}`, (t) => {
    const root = repo(t);
    const before = keyOf(root);
    mutate(root);
    assert.notEqual(keyOf(root), before);
  });
}

const paramFlips = [
  ['the toolchain', { toolchain: { ...baseParams.toolchain, version: 'go version go1.27.0 linux/amd64' } }],
  ['the Go environment', { toolchain: { ...baseParams.toolchain, env: { ...baseParams.toolchain.env, CGO_ENABLED: '0' } } }],
  ['the gremlins ref', { gremlins: { ...baseParams.gremlins, ref: 'r2' } }],
  ['the gremlins commit', { gremlins: { ...baseParams.gremlins, commit: 'b'.repeat(40) } }],
  ['the phase row threshold', { phaseRow: { ...baseParams.phaseRow, efficacy: 91 } }],
  ['the phase row excludes', { phaseRow: { ...baseParams.phaseRow, exclude_files: '^x\\.go$' } }],
  ['the phase row workers', { phaseRow: { ...baseParams.phaseRow, workers: 1 } }],
  ['the runner bounds', { runnerEnv: { ...baseParams.runnerEnv, MUTANT_TIMEOUT_MAX: '90s' } }],
  ['a runner script', { scripts: { ...baseParams.scripts, 'mutation-run.mjs': 'h9' } }],
  ['a runner lib', { scripts: { ...baseParams.scripts, 'lib/gh.mjs': 'h9' } }],
  ['the runner image version', { runner: { ...baseParams.runner, ImageVersion: '20260915.2' } }],
  ['the node version', { runner: { ...baseParams.runner, node: 'v26.0.0' } }],
  ['the git version', { toolchain: { ...baseParams.toolchain, git: 'git version 2.56.0' } }],
  ['the pinned rename setting', { toolchain: { ...baseParams.toolchain, gitConfig: { ...baseParams.toolchain.gitConfig, 'diff.renames': 'false' } } }],
  ['the build tags in GOFLAGS', { toolchain: { ...baseParams.toolchain, env: { ...baseParams.toolchain.env, GOFLAGS: '-tags=chdb' } } }],
];
for (const [name, over] of paramFlips) {
  test(`the key changes with ${name}`, (t) => {
    const root = repo(t);
    assert.notEqual(keyOf(root, over), keyOf(root));
  });
}

test('a file outside the closure does not change the key', (t) => {
  const root = repo(t);
  const before = keyOf(root);
  edit(root, 'c/c.go', 'package c\n\nfunc C() int { return 4 }\n');
  edit(root, 'notes/readme.txt', 'changed\n');
  assert.equal(keyOf(root), before);
});

test('a changed-line leg is keyed on the scope diff, never on the diff_ref commit', (t) => {
  const root = repo(t);
  const base = sh(root, 'git', ['rev-parse', 'HEAD']).trim();
  const fullKey = keyOf(root);
  // No change since the base: the diff is empty, but a changed-line leg is
  // still distinct from a full one.
  const emptyDiff = keyOf(root, { diffRef: base, phaseRow: { ...baseParams.phaseRow, diff_ref: base } });
  assert.notEqual(emptyDiff, fullKey);
  // Same content diff against a different commit yields the same key.
  sh(root, 'git', ['-c', 'user.email=t@t', '-c', 'user.name=t', 'commit', '-q', '--allow-empty', '-m', 'empty']);
  const other = sh(root, 'git', ['rev-parse', 'HEAD']).trim();
  assert.equal(keyOf(root, { diffRef: other, phaseRow: { ...baseParams.phaseRow, diff_ref: other } }), emptyDiff);
  // A scope edit moves it.
  edit(root, 'a/a.go', `${readFileSync(join(root, 'a/a.go'), 'utf8')}// edit\n`);
  sh(root, 'git', ['-c', 'user.email=t@t', '-c', 'user.name=t', 'commit', '-qam', 'edit']);
  assert.notEqual(keyOf(root, { diffRef: base, phaseRow: { ...baseParams.phaseRow, diff_ref: base } }), emptyDiff);
});

test('legCacheKey refuses inputs missing any class, or carrying an unknown one', (t) => {
  const root = repo(t);
  const inputs = collectKeyInputs({ root, ...baseParams });
  for (const cls of KEY_INPUT_CLASSES) {
    const { [cls]: _dropped, ...rest } = inputs;
    assert.throws(() => legCacheKey(rest), new RegExp(cls));
  }
  assert.throws(() => legCacheKey({ ...inputs, extra: 1 }), /unknown key input class/);
  assert.throws(() => legCacheKey({ ...inputs, phaseRow: { diff_ref: 'x' } }), /diff_ref/);
  assert.deepEqual(phaseRowForKey({ a: 1, diff_ref: 'x' }), { a: 1 });
});

test('runnerScriptHashes follows local imports transitively', (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'mutation-cache-scripts-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  mkdirSync(join(dir, 'lib'));
  writeFileSync(join(dir, 'entry.mjs'), "import { x } from './lib/x.mjs';\nimport 'node:fs';\n");
  writeFileSync(join(dir, 'lib/x.mjs'), "export { y as x } from './y.mjs';\n");
  writeFileSync(join(dir, 'lib/y.mjs'), 'export const y = 1;\n');
  const before = runnerScriptHashes(dir, ['entry.mjs']);
  assert.deepEqual(Object.keys(before), ['entry.mjs', 'lib/x.mjs', 'lib/y.mjs']);
  writeFileSync(join(dir, 'lib/y.mjs'), 'export const y = 2;\n');
  assert.notEqual(runnerScriptHashes(dir, ['entry.mjs'])['lib/y.mjs'], before['lib/y.mjs']);
});

test('the real runner-script set covers the runner, the guard, the gate and their libs', () => {
  const names = Object.keys(runnerScriptHashes(here));
  for (const n of [
    'mutation-run.mjs', 'mutant-memory-guard.mjs', 'gremlins-threshold.mjs', 'lib/gh.mjs', 'lib/mutation-cache.mjs',
    '../workflows/mutation.yml', '../actions/setup-go/action.yml',
  ]) {
    assert.ok(names.includes(n), `${n} missing from ${names.join(', ')}`);
  }
});

test('literalRelativePaths reads all-literal relative paths only', () => {
  const src =
    'var a = filepath.Join("..", "..", "test", "spec")\n' +
    'var b = filepath.Join(dir, "x")\n' +
    'var c = "../chplan"\n' +
    'var d = filepath.Join(".", name)\n';
  assert.deepEqual(literalRelativePaths(src), ['../../test/spec', '../chplan']);
});

function report(statuses) {
  return { test_efficacy: 0, mutants_total: statuses.length, files: [{ file_name: 'a.go', mutations: statuses.map((status, i) => ({ type: 'X', status, line: i, column: 1 })) }] };
}
const rep = (k, l, t = 0, r = 0) =>
  report([...Array(k).fill('KILLED'), ...Array(l).fill('LIVED'), ...Array(t).fill('TIMED OUT'), ...Array(r).fill('RUN TIMED OUT')]);

test('timingStability stores a verdict no re-scoring of its timed-out mutants can flip, and refuses one it can', () => {
  assert.equal(timingStability(rep(9, 1), 80).stable, true);
  // 90 killed, 5 lived, 5 timed out: 90..95% under re-timing, all >= 80.
  assert.deepEqual([timingStability(rep(90, 5, 3, 2), 80).stable, timingStability(rep(90, 5, 3, 2), 80).pass], [true, true]);
  // Failing verdict that stays failing: cached too.
  assert.deepEqual([timingStability(rep(1, 9, 1), 80).stable, timingStability(rep(1, 9, 1), 80).pass], [true, false]);
  // 85 killed, 10 lived, 5 timed out: 85%..90% straddles 88.
  assert.equal(timingStability(rep(85, 10, 5), 88).stable, false);
  assert.equal(timingStability(rep(85, 10, 0, 5), 88).stable, false);
  // All-timed-out: completed can reach zero under re-timing.
  assert.equal(timingStability(rep(0, 0, 3), 50).stable, false);
  assert.equal(timingStability(report(['KILLED', 'RUNNABLE']), 50).stable, false);
  assert.equal(timingStability(report(['KILLED', 'WHAT']), 50).stable, false);
  assert.equal(timingStability(report([]), 50).stable, false);
});

const key = 'c'.repeat(64);
const good = () => buildEntry({ key, phase: 'p1', threshold: 90, sourceRunUrl: runUrl, report: rep(10, 0) });

test('validateEntry accepts a sound entry and treats every defect as a miss', () => {
  const ctx = { key, phase: 'p1', threshold: 90 };
  assert.equal(validateEntry(canonicalJson(good()), ctx).ok, true);
  const bad = {
    'corrupt JSON': '{not json',
    'a truncated file': canonicalJson(good()).slice(0, 40),
    'a tampered report': { ...good(), report: rep(9, 1) },
    'a tampered digest': { ...good(), digest: 'd'.repeat(64) },
    'another key': buildEntry({ ...good(), key: 'e'.repeat(64) }),
    'another phase': buildEntry({ ...good(), phase: 'p2' }),
    'another threshold': buildEntry({ ...good(), threshold: 80 }),
    'a malformed run URL': buildEntry({ ...good(), sourceRunUrl: 'nope' }),
    'an older schema': { ...good(), schema: 'v0' },
    'a timing-unstable verdict': buildEntry({ ...good(), report: rep(85, 10, 5), threshold: 90 }),
    null: 'null',
  };
  for (const [name, raw] of Object.entries(bad)) {
    assert.equal(validateEntry(raw, ctx).ok, false, name);
  }
});

const hitFixture = () => {
  const entry = good();
  return { entry, hit: { phase: 'p1', source: 'cache', key, digest: entry.digest, sourceRunUrl: runUrl, runner: {} } };
};
const agg = (matrix, rec, over = {}) =>
  aggregateProblems(matrix, () => rec, {
    cacheAllowed: true,
    recompute: async () => ({ key, cacheable: true, reason: '' }),
    verifyRun: async () => null,
    ...over,
  });

test('the aggregator accepts runs and verified hits, and rejects anything unverified', async () => {
  const matrix = { include: [{ phase: 'p1', efficacy: 90 }] };
  const { entry, hit } = hitFixture();
  assert.deepEqual(await agg(matrix, { provenance: { phase: 'p1', source: 'run', key } }), []);
  assert.deepEqual(await agg(matrix, { provenance: hit, entry }), []);
  const one = async (name, rec, over) => assert.equal((await agg(matrix, rec, over)).length, 1, name);
  await one('missing provenance', {});
  await one('hit without entry', { provenance: hit });
  await one('tampered entry', { provenance: hit, entry: { ...entry, report: rep(1, 9) } });
  await one('digest mismatch', { provenance: { ...hit, digest: 'f'.repeat(64) }, entry });
  await one('unknown source', { provenance: { ...hit, source: 'trust-me' }, entry });
  await one('wrong phase', { provenance: { ...hit, phase: 'p2' }, entry });
  // The key the aggregator holds against is its own recomputation. A leg that
  // wrote a matching key into its record and a matching forged entry is still
  // refused when this checkout keys differently.
  const forgedKey = 'f'.repeat(64);
  const forged = buildEntry({ key: forgedKey, phase: 'p1', threshold: 90, sourceRunUrl: runUrl, report: rep(10, 0) });
  await one('leg key differs from recomputed', { provenance: { ...hit, key: forgedKey, digest: forged.digest }, entry: forged });
  await one('recompute says not cacheable', { provenance: hit, entry }, { recompute: async () => ({ key, cacheable: false, reason: 'rapid' }) });
  await one('producing run unverified', { provenance: hit, entry }, { verifyRun: async () => 'harness differs' });
  await one('recompute throws', { provenance: hit, entry }, { recompute: async () => { throw new Error('go list failed'); } });
  await one('hit where the cache is off', { provenance: hit, entry }, { cacheAllowed: false });
  assert.deepEqual(await agg(matrix, { provenance: { phase: 'p1', source: 'run', key } }, { cacheAllowed: false }), []);
  assert.equal((await agg({ include: [{ phase: 'p1', efficacy: 80 }] }, { provenance: hit, entry })).length, 1, 'threshold drift');
  assert.notEqual(validateProvenance(null, { phase: 'p1', threshold: 90 }), null);
});

const headSha = 'a'.repeat(40);
const mergeBaseSha = 'b'.repeat(40);

// fakeApi answers verifyProducingRun's reads. `blobs` overrides the harness
// files at the producing run's head, `baseBlobs` those at its merge base with
// the PR's base branch; a path mapped to null is absent there, and a missing
// path is a 404. `compare` overrides the compare endpoint's answer.
function fakeApi(over = {}) {
  const repo = 'o/r';
  const run = {
    repository: { full_name: repo },
    path: PRODUCING_WORKFLOW,
    event: 'pull_request',
    status: 'completed',
    pull_requests: [{ number: 7 }],
    head_repository: { full_name: repo },
    head_branch: 'feature',
    head_sha: headSha,
    ...over.run,
  };
  const pr = { head: { repo: { full_name: over.prRepo ?? repo }, ref: 'feature' }, base: { ref: 'main' }, ...over.pr };
  const trees = {
    [headSha]: { '.github/scripts/x.mjs': 'a1', ...over.blobs },
    [mergeBaseSha]: { '.github/scripts/x.mjs': 'a1', ...over.baseBlobs },
  };
  const calls = [];
  const api = async (path, { notFound } = {}) => {
    calls.push(path);
    if (path === '/repos/o/r/actions/runs/123/attempts/1') return run;
    if (path === '/repos/o/r/actions/runs/123') return { ...run, status: 'in_progress' };
    if (path === '/repos/o/r/pulls/7') return pr;
    if (path === `/repos/o/r/compare/main...${headSha}?per_page=1`) {
      if (over.compare instanceof Error) throw over.compare;
      return over.compare ?? { merge_base_commit: { sha: mergeBaseSha } };
    }
    const m = path.match(/^\/repos\/o\/r\/contents\/(.+)\?ref=(.+)$/);
    if (m && Object.hasOwn(trees, m[2])) {
      const blob = trees[m[2]][m[1]];
      if (blob === null || blob === undefined) {
        if (notFound === NOT_FOUND_NULL) return null;
        throw new Error(`HTTP 404 for ${path}`);
      }
      return typeof blob === 'string' ? { sha: blob } : blob;
    }
    throw new Error(`unexpected ${path}`);
  };
  api.calls = calls;
  return api;
}

test('verifyProducingRun accepts only a completed mutation.yml pull_request run of this PR with this harness', async () => {
  const base = { repo: 'o/r', prNumber: 7, sourceRunUrl: 'https://github.com/o/r/actions/runs/123/attempts/1', harness: { '.github/scripts/x.mjs': 'a1' } };
  assert.equal(await verifyProducingRun({ ...base, api: fakeApi() }), null);
  // A fork PR's run lists no pull_requests; head repo + branch identify it.
  assert.equal(await verifyProducingRun({ ...base, api: fakeApi({ run: { pull_requests: [] } }) }), null);
  const bad = {
    'another repo in the URL': [{ sourceRunUrl: 'https://github.com/x/y/actions/runs/123' }, {}],
    'a malformed URL': [{ sourceRunUrl: 'nope' }, {}],
    'another workflow': [{}, { run: { path: '.github/workflows/evil.yml' } }],
    'a push event': [{}, { run: { event: 'push' } }],
    'a run still in progress': [{}, { run: { status: 'in_progress' } }],
    'another PR': [{}, { run: { pull_requests: [{ number: 8 }], head_branch: 'other' } }],
    'a modified harness': [{}, { blobs: { '.github/scripts/x.mjs': 'b2' } }],
    'another repository': [{}, { run: { repository: { full_name: 'x/y' } } }],
  };
  for (const [name, [args, over]] of Object.entries(bad)) {
    assert.notEqual(await verifyProducingRun({ ...base, ...args, api: fakeApi(over) }), null, name);
  }
});

// A pull_request run runs the merge of its head into the base branch. A
// harness file the branch left alone is the base branch's copy in that merge,
// so main changing it after the branch forked must not refuse the entry; a
// file the branch modified is the branch's own and must match byte for byte.
test('verifyProducingRun trusts a differing harness file only where the producer ran the base branch copy', async () => {
  const gh = '.github/scripts/lib/gh-api.mjs';
  const base = {
    repo: 'o/r',
    prNumber: 7,
    sourceRunUrl: 'https://github.com/o/r/actions/runs/123/attempts/1',
    // gh-api.mjs as main carries it now; the branch forked before that change.
    harness: { '.github/scripts/x.mjs': 'a1', [gh]: 'n2' },
  };
  const verify = (over) => verifyProducingRun({ ...base, api: fakeApi(over) });

  // The branch did not modify gh-api.mjs: its head and merge base agree, so
  // the producer ran the base branch's copy.
  assert.equal(await verify({ blobs: { [gh]: 'o1' }, baseBlobs: { [gh]: 'o1' } }), null, 'main changed a file the branch left alone');
  assert.equal(await verify({ blobs: { [gh]: null }, baseBlobs: { [gh]: null } }), null, 'main added a file the branch lacks');

  const refused = {
    'the branch modified the differing file': { blobs: { [gh]: 'm3' }, baseBlobs: { [gh]: 'o1' } },
    'the branch added the differing file': { blobs: { [gh]: 'm3' }, baseBlobs: { [gh]: null } },
    'the branch deleted the file': { blobs: { [gh]: null }, baseBlobs: { [gh]: 'o1' } },
    'the merge base is not reported': { blobs: { [gh]: 'o1' }, baseBlobs: { [gh]: 'o1' }, compare: {} },
    'the pull request names no base branch': { blobs: { [gh]: 'o1' }, baseBlobs: { [gh]: 'o1' }, pr: { base: {} } },
  };
  for (const [name, over] of Object.entries(refused)) {
    assert.notEqual(await verify(over), null, name);
  }
  assert.match(await verify(refused['the branch modified the differing file']), /lib\/gh-api\.mjs differs .* its branch modified it/);
  // Anything unreadable throws, which every caller treats as a refusal.
  await assert.rejects(verify({ blobs: { [gh]: 'o1' }, compare: new Error('HTTP 500') }), /HTTP 500/, 'the compare call fails');
  await assert.rejects(verify({ blobs: { [gh]: 'o1' }, baseBlobs: { [gh]: [{ sha: 'o1' }] } }), /names no blob/, 'a directory at the merge base');

  // A harness identical at the head never reads the merge base.
  const api = fakeApi({ blobs: { [gh]: 'n2' } });
  assert.equal(await verifyProducingRun({ ...base, api }), null);
  assert.ok(!api.calls.some((c) => c.includes('/compare/')), 'no compare call when every file matches at the head');
});

test('harnessBlobs uses git blob ids and covers the workflow and scripts', () => {
  assert.equal(gitBlobSha('hello\n'), 'ce013625030ba8dba906f756967f9e9ca394464a');
  const blobs = harnessBlobs(join(here, '..', '..'));
  for (const p of ['.github/workflows/mutation.yml', '.github/scripts/mutation-run.mjs', '.github/scripts/lib/mutation-cache.mjs']) {
    assert.match(blobs[p] ?? '', /^[0-9a-f]{40}$/, p);
  }
});

test('provenanceDir reads a phase only from its own artifact', (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'mutation-cache-prov-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  // Leg p2 wrote a p1 record into its own artifact.
  mkdirSync(join(dir, 'mutation-provenance-p2', 'p1'), { recursive: true });
  mkdirSync(join(dir, 'mutation-provenance-p1', 'p1'), { recursive: true });
  assert.equal(provenanceDir(dir, 'p1', 2), join(dir, 'mutation-provenance-p1', 'p1'));
  rmSync(join(dir, 'mutation-provenance-p1'), { recursive: true });
  assert.equal(provenanceDir(dir, 'p1', 2), join(dir, 'mutation-provenance-p1', 'p1'), 'never falls back to a foreign artifact');
  const lone = mkdtempSync(join(tmpdir(), 'mutation-cache-lone-'));
  t.after(() => rmSync(lone, { recursive: true, force: true }));
  assert.equal(provenanceDir(lone, 'p1', 1), join(lone, 'p1'));
});

// absent reports whether a path is gone by trying to read it, rather than a
// stat followed by a later write to the same path.
function absent(path) {
  try {
    readFileSync(path);
    return false;
  } catch (cause) {
    if (cause.code === 'ENOENT') return true;
    throw cause;
  }
}

const repoRoot = join(here, '..', '..');

// cli runs check mode from the repository root, where harnessBlobs reads the
// harness, without blocking this process: a fakeGitHub server answers the
// child's API reads from this event loop.
function cli(env) {
  return new Promise((resolve, reject) => {
    const child = spawn(process.execPath, [join(here, 'mutation-cache.mjs'), 'check'], { cwd: repoRoot, env: { ...process.env, ...env } });
    let stdout = '';
    let stderr = '';
    child.stdout.on('data', (d) => { stdout += d; });
    child.stderr.on('data', (d) => { stderr += d; });
    child.on('error', reject);
    child.on('close', (status) => resolve({ status, stdout, stderr }));
  });
}

// fakeGitHub serves `routes` (request path and query -> JSON body) as the REST
// API, answering 404 for anything else. Returns its base URL.
async function fakeGitHub(t, routes) {
  const server = createServer((req, res) => {
    const body = routes[req.url];
    res.writeHead(body === undefined ? 404 : 200, { 'content-type': 'application/json' });
    res.end(JSON.stringify(body ?? { message: 'Not Found' }));
  });
  await new Promise((ready) => server.listen(0, '127.0.0.1', ready));
  t.after(() => server.close());
  return `http://127.0.0.1:${server.address().port}`;
}

// producerRoutes describes runUrl as a completed mutation.yml run of PR 7 in
// o/r whose head carried this checkout's harness, except `headBlobs` at the
// head and `baseBlobs` at its merge base with main.
function producerRoutes({ headBlobs = {}, baseBlobs = {} } = {}) {
  const routes = {
    '/repos/o/r/actions/runs/123': {
      repository: { full_name: 'o/r' },
      path: PRODUCING_WORKFLOW,
      event: 'pull_request',
      status: 'completed',
      pull_requests: [{ number: 7 }],
      head_sha: headSha,
    },
    '/repos/o/r/pulls/7': { head: { repo: { full_name: 'o/r' }, ref: 'feature' }, base: { ref: 'main' } },
    [`/repos/o/r/compare/main...${headSha}?per_page=1`]: { merge_base_commit: { sha: mergeBaseSha } },
  };
  for (const [path, sha] of Object.entries({ ...harnessBlobs(repoRoot), ...headBlobs })) {
    routes[`/repos/o/r/contents/${path}?ref=${headSha}`] = { sha };
  }
  for (const [path, sha] of Object.entries(baseBlobs)) {
    routes[`/repos/o/r/contents/${path}?ref=${mergeBaseSha}`] = { sha };
  }
  return routes;
}

async function checkEnv(t, dir, routes) {
  const env = {
    KEY: key, PHASE: 'p1', THRESHOLD: '90',
    ENTRY: join(dir, 'entry.json'), REPORT: join(dir, 'gremlins.json'),
    PROVENANCE: join(dir, 'provenance.json'), GITHUB_OUTPUT: join(dir, 'out'),
    MUTATION_CACHE: 'read-write',
    RESTORED: 'true', KEY_CACHEABLE: 'true', RUNNER_FILE: join(dir, 'runner.json'),
    GITHUB_REPOSITORY: 'o/r', PR_NUMBER: '7', GITHUB_TOKEN: 'test-token',
    GITHUB_API_URL: await fakeGitHub(t, routes),
  };
  writeFileSync(env.RUNNER_FILE, '{}');
  writeFileSync(env.GITHUB_OUTPUT, '');
  return env;
}

test('check mode: a valid entry is a hit that writes the report; a corrupt or missing one is a miss', async (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'mutation-cache-cli-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const env = await checkEnv(t, dir, producerRoutes());
  let r = await cli(env);
  assert.equal(r.status, 0, r.stdout);
  assert.match(readFileSync(env.GITHUB_OUTPUT, 'utf8'), /hit=false/);
  assert.ok(absent(env.REPORT));

  writeFileSync(env.ENTRY, '{corrupt');
  writeFileSync(env.GITHUB_OUTPUT, '');
  r = await cli(env);
  assert.equal(r.status, 0, r.stdout);
  assert.match(readFileSync(env.GITHUB_OUTPUT, 'utf8'), /hit=false/);
  assert.ok(absent(env.ENTRY), 'a corrupt entry is discarded');
  assert.ok(absent(env.PROVENANCE));

  writeFileSync(env.ENTRY, canonicalJson(good()));
  writeFileSync(env.GITHUB_OUTPUT, '');
  r = await cli(env);
  assert.equal(r.status, 0, r.stdout);
  assert.match(readFileSync(env.GITHUB_OUTPUT, 'utf8'), /hit=true/);
  assert.match(r.stdout, /cache HIT/);
  assert.match(r.stdout, new RegExp(runUrl));
  assert.deepEqual(JSON.parse(readFileSync(env.REPORT, 'utf8')), good().report);
  assert.equal(JSON.parse(readFileSync(env.PROVENANCE, 'utf8')).source, 'cache');

  // An entry that was already in the checkout (committed by the change) is
  // not a restore: without the restore step's hit signal it is discarded,
  // and so is any entry of a leg the key step found not cacheable.
  for (const over of [{ RESTORED: '' }, { RESTORED: 'false' }, { KEY_CACHEABLE: 'false' }]) {
    rmSync(env.REPORT, { force: true });
    writeFileSync(env.ENTRY, canonicalJson(good()));
    writeFileSync(env.GITHUB_OUTPUT, '');
    r = await cli({ ...env, ...over });
    assert.equal(r.status, 0, r.stdout);
    assert.match(readFileSync(env.GITHUB_OUTPUT, 'utf8'), /hit=false/, JSON.stringify(over));
    assert.ok(absent(env.REPORT));
    assert.ok(absent(env.ENTRY));
  }

  // The kill switch: the same valid entry is ignored and discarded.
  rmSync(env.REPORT, { force: true });
  writeFileSync(env.GITHUB_OUTPUT, '');
  for (const off of ['off', '']) {
    writeFileSync(env.ENTRY, canonicalJson(good()));
    r = await cli({ ...env, MUTATION_CACHE: off });
    assert.equal(r.status, 0, r.stdout);
    assert.match(readFileSync(env.GITHUB_OUTPUT, 'utf8'), /hit=false/);
    assert.ok(absent(env.REPORT));
    assert.ok(absent(env.ENTRY));
  }
});

// The aggregator fails a hit whose producing run does not verify, so the leg
// must not carry one: such an entry is a miss, and the gremlins step (gated on
// the cache step's `hit`) runs and records a `run` provenance instead.
test('check mode: an entry whose producing run fails verification is a miss, so the leg runs gremlins', async (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'mutation-cache-cli-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const gh = '.github/scripts/lib/gh-api.mjs';
  const unverifiable = {
    'a harness file the branch modified': [producerRoutes({ headBlobs: { [gh]: 'f'.repeat(40) }, baseBlobs: { [gh]: 'e'.repeat(40) } }), /fails verification: .*gh-api\.mjs differs .* its branch modified it/],
    'a producing run the API cannot find': [{}, /fails verification: cannot verify it/],
  };
  for (const [name, [routes, why]] of Object.entries(unverifiable)) {
    const env = await checkEnv(t, mkdtempSync(join(dir, 'case-')), routes);
    writeFileSync(env.ENTRY, canonicalJson(good()));
    const r = await cli(env);
    assert.equal(r.status, 0, `${name}: ${r.stdout}${r.stderr}`);
    assert.match(readFileSync(env.GITHUB_OUTPUT, 'utf8'), /hit=false/, name);
    assert.match(r.stdout, why, name);
    assert.ok(absent(env.ENTRY), `${name}: the entry is discarded`);
    assert.ok(absent(env.REPORT), `${name}: no stored report stands in for the run`);
    assert.ok(absent(env.PROVENANCE), `${name}: no cache provenance reaches the aggregator`);
  }
  // The same entry is a hit once main, not the branch, changed that file.
  const env = await checkEnv(t, mkdtempSync(join(dir, 'case-')), producerRoutes({ headBlobs: { [gh]: 'f'.repeat(40) }, baseBlobs: { [gh]: 'f'.repeat(40) } }));
  writeFileSync(env.ENTRY, canonicalJson(good()));
  const r = await cli(env);
  assert.equal(r.status, 0, r.stdout + r.stderr);
  assert.match(readFileSync(env.GITHUB_OUTPUT, 'utf8'), /hit=true/);

  // The leg's check step reaches the API, and a miss runs gremlins.
  const wf = readFileSync(join(here, '..', 'workflows', 'mutation.yml'), 'utf8');
  const step = (id) => {
    const at = wf.indexOf(`- id: ${id}\n`);
    assert.notEqual(at, -1, id);
    const next = wf.slice(at + 1).search(/\n {6}- /);
    return wf.slice(at, next === -1 ? undefined : at + 1 + next);
  };
  assert.match(step('cache'), /PR_NUMBER: \$\{\{ github\.event\.pull_request\.number \}\}/);
  assert.match(step('cache'), /GITHUB_TOKEN: \$\{\{ github\.token \}\}/);
  assert.match(step('run'), /if: steps\.cache\.outputs\.hit != 'true'/);
});

function commitAll(root, msg) {
  sh(root, 'git', ['add', '-A']);
  sh(root, 'git', ['-c', 'user.email=t@t', '-c', 'user.name=t', 'commit', '-qm', msg]);
  return sh(root, 'git', ['rev-parse', 'HEAD']).trim();
}

test('a changed-line key moves with the merge base even when HEAD is identical', (t) => {
  const root = repo(t);
  const b1 = sh(root, 'git', ['rev-parse', 'HEAD']).trim();
  // b/b.go is inside the closure (a dependency of scope ./a). This edit sits
  // between b1 and b2, so the b1..HEAD diff carries it and the b2..HEAD diff
  // does not, even though HEAD's own content — and so `packages` — is
  // identical either way once we reach `head`.
  edit(root, 'b/b.go', `${readFileSync(join(root, 'b/b.go'), 'utf8')}// between b1 and b2\n`);
  const b2 = commitAll(root, 'b2');
  edit(root, 'a/a.go', `${readFileSync(join(root, 'a/a.go'), 'utf8')}// head\n`);
  commitAll(root, 'head');
  const at = (ref) => keyOf(root, { diffRef: ref, phaseRow: { ...baseParams.phaseRow, diff_ref: ref } });
  assert.notEqual(at(b1), at(b2));
});

test('a changed-line key is unmoved by a commit outside the leg closure', (t) => {
  const root = repo(t);
  const base = sh(root, 'git', ['rev-parse', 'HEAD']).trim();
  const before = keyOf(root, { diffRef: base, phaseRow: { ...baseParams.phaseRow, diff_ref: base } });
  // A docs-only (or any out-of-closure) commit must not move a changed-line
  // leg's key, or every push on a multi-commit PR would evict every entry.
  edit(root, 'notes/readme.txt', 'unrelated docs edit\n');
  commitAll(root, 'docs');
  const after = keyOf(root, { diffRef: base, phaseRow: { ...baseParams.phaseRow, diff_ref: base } });
  assert.equal(before, after);
});

test('a changed-line key sees a rename whose source lies outside the scope', (t) => {
  const body = `package a\n\n${Array.from({ length: 40 }, (_, i) => `func F${i}() int { return ${i} }`).join('\n')}\n`;
  const build = (keepSource) => {
    const root = repo(t);
    mkdirSync(join(root, 'other'), { recursive: true });
    edit(root, 'other/f.go', body);
    const base = commitAll(root, 'base');
    edit(root, 'a/f.go', body);
    if (!keepSource) rmSync(join(root, 'other/f.go'));
    commitAll(root, 'move');
    return keyOf(root, { diffRef: base, phaseRow: { ...baseParams.phaseRow, diff_ref: base } });
  };
  assert.notEqual(build(true), build(false));
});

test('toolchainFingerprint reads the real go env and the pinned git diff settings', (t) => {
  const root = repo(t);
  const plain = toolchainFingerprint(root, { ...process.env, GOFLAGS: '' });
  assert.match(plain.version, /^go version go/);
  assert.match(plain.git, /^git version /);
  const tagged = toolchainFingerprint(root, { ...process.env, GOFLAGS: '-tags=chdb' });
  assert.equal(tagged.env.GOFLAGS, '-tags=chdb');
  assert.notEqual(canonicalJson(tagged), canonicalJson(plain));
  const cgo = toolchainFingerprint(root, { ...process.env, GOFLAGS: '', CGO_ENABLED: plain.env.CGO_ENABLED === '1' ? '0' : '1' });
  assert.notEqual(cgo.env.CGO_ENABLED, plain.env.CGO_ENABLED);
  const renames = toolchainFingerprint(root, {
    ...process.env, GOFLAGS: '', GIT_CONFIG_COUNT: '1', GIT_CONFIG_KEY_0: 'diff.renames', GIT_CONFIG_VALUE_0: 'false',
  });
  assert.equal(renames.gitConfig['diff.renames'], 'false');
  assert.notEqual(canonicalJson(renames), canonicalJson(plain));
});

test('a leg whose tests link rapid is cacheable only with the seed set and the pin hook present', (t) => {
  const root = repo(t);
  const bin = join(root, 'fakebin');
  mkdirSync(bin);
  // A `go` that reports package a's test binary as linking rapid.
  writeFileSync(
    join(bin, 'go'),
    `#!/bin/sh\nprintf 'example.com/m/a\\t%s\\tfmt pgregory.net/rapid\\n' ${JSON.stringify(join(root, 'a'))}\n`,
    { mode: 0o755 },
  );
  const env = (seed) => ({ ...process.env, PATH: `${bin}:${process.env.PATH}`, CERBERUS_RAPID_SEED: seed });
  assert.equal(rapidDeterminismProblems(root, './a', env('')).length, 2, 'no seed, no hook');
  assert.equal(rapidDeterminismProblems(root, './a', env('1')).length, 1, 'seed, no hook');
  edit(root, 'a/rapid_seed_test.go', 'package a\n\n// CERBERUS_RAPID_SEED applies to flag.Lookup("rapid.seed")\n');
  assert.deepEqual(rapidDeterminismProblems(root, './a', env('1')), []);
  assert.equal(rapidDeterminismProblems(root, './a', env('')).length, 1, 'hook, no seed');
  // A scope whose tests do not link rapid needs neither.
  assert.deepEqual(rapidDeterminismProblems(root, './a', { ...process.env, CERBERUS_RAPID_SEED: '' }), []);
});

test('the per-mutant cache salt moves with every runner input and only with them', () => {
  const base = { runner: { go: '1.25.3', gremlins: 'v1' }, runnerEnv: { MUTANT_TIMEOUT_MAX: '15s' }, runnerScripts: { 'a.mjs': 'x' } };
  const salt = mutantCacheSalt(base);
  assert.match(salt, /^[0-9a-f]{64}$/);
  assert.equal(mutantCacheSalt(structuredClone(base)), salt, 'the same inputs give the same salt');
  for (const changed of [
    { ...base, runner: { ...base.runner, gremlins: 'v2' } },
    { ...base, runnerEnv: { MUTANT_TIMEOUT_MAX: '30s' } },
    { ...base, runnerScripts: { 'a.mjs': 'y' } },
  ]) {
    assert.notEqual(mutantCacheSalt(changed), salt, JSON.stringify(changed));
  }
});

// A per-mutant cache scope as the cache API lists it, with the runs its keys
// name. Run 100 is a completed run of PR 7, run 200 a run of PR 7 still in
// progress, run 300 a completed run of PR 8, and run 400 this run.
const salt = 'f'.repeat(64);
const prefix = `mutation-mutants-p1-${salt}-`;
function scopeApi({ caches, runs }) {
  const calls = [];
  const api = async (path) => {
    calls.push(path);
    const list = path.match(/^\/repos\/o\/r\/actions\/caches\?(.+)$/);
    if (list) {
      const q = new URLSearchParams(list[1]);
      assert.equal(q.get('ref'), 'refs/pull/7/merge', 'the listing is scoped to this PR');
      assert.equal(q.get('key'), prefix);
      return { total_count: caches.length, actions_caches: caches };
    }
    const run = path.match(/^\/repos\/o\/r\/actions\/runs\/([0-9]+)\/attempts\/([0-9]+)$/);
    if (run && runs[run[1]]) return runs[run[1]];
    if (path === '/repos/o/r/pulls/7') return { head: { repo: { full_name: 'o/r' }, ref: 'feature' } };
    const m = path.match(/^\/repos\/o\/r\/contents\/(.+)\?ref=(.+)$/);
    if (m) return { sha: 'a1' };
    throw new Error(`unexpected ${path}`);
  };
  return { api, calls };
}
function prRun(over) {
  return {
    repository: { full_name: 'o/r' },
    path: PRODUCING_WORKFLOW,
    event: 'pull_request',
    status: 'completed',
    pull_requests: [{ number: 7 }],
    head_repository: { full_name: 'o/r' },
    head_branch: 'feature',
    head_sha: 'h'.repeat(40),
    ...over,
  };
}
const scopeRuns = {
  100: prRun({}),
  200: prRun({ status: 'in_progress' }),
  300: prRun({ pull_requests: [{ number: 8 }], head_branch: 'other' }),
  400: prRun({ status: 'in_progress' }),
};
function entry(run, created, ref = 'refs/pull/7/merge') {
  return { key: `${prefix}${run}-1`, ref, created_at: created };
}
async function pick(caches) {
  const { api, calls } = scopeApi({ caches, runs: scopeRuns });
  const verifyRun = (sourceRunUrl) => verifyProducingRun({ repo: 'o/r', prNumber: 7, sourceRunUrl, harness: { '.github/scripts/x.mjs': 'a1' }, api });
  const picked = await pickMutantCacheEntry({ repo: 'o/r', prNumber: 7, prefix, runId: '400', runAttempt: '1', api, verifyRun });
  return { ...picked, calls };
}

test('mutant-pick passes over an entry of a run in progress to an older entry of a completed run', async () => {
  // Listed oldest first: the order of the listing is not trusted.
  const picked = await pick([entry(100, '2026-10-18T10:00:00Z'), entry(200, '2026-10-18T11:00:00Z')]);
  assert.equal(picked.key, `${prefix}100-1`);
  assert.equal(picked.sourceRunUrl, 'https://github.com/o/r/actions/runs/100/attempts/1');
  assert.equal(picked.refused.length, 1);
  assert.match(picked.refused[0], /200-1: source run is in_progress, not completed/);
});

test('mutant-pick misses when every entry belongs to a run still in progress', async () => {
  const picked = await pick([entry(200, '2026-10-18T11:00:00Z')]);
  assert.equal(picked.key, null);
  assert.equal(picked.sourceRunUrl, null);
  assert.match(picked.refused[0], /in_progress/);
  assert.equal((await pick([])).key, null, 'an empty scope is a miss');
});

test('mutant-pick refuses a completed producer of another pull request', async () => {
  // A key naming a completed run of PR 8, listed in this PR's scope.
  const foreign = await pick([entry(300, '2026-10-18T12:00:00Z')]);
  assert.equal(foreign.key, null);
  assert.match(foreign.refused[0], /not a run of pull request #7/);
  // An entry of PR 8's scope is never a candidate, even naming a run that verifies.
  const otherScope = await pick([entry(100, '2026-10-18T12:00:00Z', 'refs/pull/8/merge')]);
  assert.equal(otherScope.key, null);
  assert.ok(!otherScope.calls.some((c) => c.includes('/actions/runs/')), 'no run of another scope is even read');
  // Behind it, this PR's own completed entry still serves.
  assert.equal((await pick([entry(100, '2026-10-18T10:00:00Z'), entry(300, '2026-10-18T12:00:00Z')])).key, `${prefix}100-1`);
});

test('mutant-pick never considers its own run attempt or a key that names no run attempt', async () => {
  const picked = await pick([
    entry(400, '2026-10-18T13:00:00Z'),
    { key: `${prefix}latest`, ref: 'refs/pull/7/merge', created_at: '2026-10-18T13:00:00Z' },
    { key: `${prefix}100-1-x`, ref: 'refs/pull/7/merge', created_at: '2026-10-18T13:00:00Z' },
  ]);
  assert.equal(picked.key, null);
  assert.deepEqual(picked.refused, []);
  assert.ok(!picked.calls.some((c) => c.includes('/actions/runs/')));
  await assert.rejects(pickMutantCacheEntry({ repo: 'o/r', prNumber: 7, prefix, runId: '1', runAttempt: '1', api: async () => ({}), verifyRun: async () => null }));
});

test('mutant-pick verifies at most the newest candidates it is allowed', async () => {
  const caches = [entry(100, '2026-10-18T10:00:00Z'), entry(200, '2026-10-18T11:00:00Z')];
  const { api } = scopeApi({ caches, runs: scopeRuns });
  const seen = [];
  const verifyRun = async (url) => {
    seen.push(url);
    return 'refused';
  };
  const picked = await pickMutantCacheEntry({ repo: 'o/r', prNumber: 7, prefix, runId: '400', runAttempt: '1', api, verifyRun, maxCandidates: 1 });
  assert.equal(picked.key, null);
  assert.deepEqual(seen, ['https://github.com/o/r/actions/runs/200/attempts/1']);
});

test('the per-mutant restore takes only the key mutant-pick verified', () => {
  const wf = readFileSync(join(here, '..', 'workflows', 'mutation.yml'), 'utf8');
  const step = (id) => {
    const at = wf.indexOf(`- id: ${id}\n`);
    assert.notEqual(at, -1, id);
    const next = wf.slice(at + 1).search(/\n {6}- /);
    return wf.slice(at, next === -1 ? undefined : at + 1 + next);
  };
  const restore = step('mutant-restore');
  assert.doesNotMatch(restore, /restore-keys/, 'a prefix restore resolves to the newest entry, verified or not');
  assert.match(restore, /key: \$\{\{ steps\.mutant-pick\.outputs\.key \}\}$/);
  assert.match(restore, /if: steps\.mutant-pick\.outputs\.key != ''/);
  const verify = step('mutant-verify');
  assert.match(verify, /PICKED_KEY: \$\{\{ steps\.mutant-pick\.outputs\.key \}\}/);
  assert.match(verify, /PICKED_SOURCE_RUN_URL: \$\{\{ steps\.mutant-pick\.outputs\.source_run_url \}\}/);
  assert.match(wf, /key: \$\{\{ steps\.mutant-pick\.outputs\.save_key \}\}\n/);
  assert.doesNotMatch(wf, /mutation-mutants-\$\{\{/, 'the key format lives in mutation-cache.mjs alone');
});

test('a restored per-mutant cache is used only when it is the entry whose producing run was verified', () => {
  const url = 'https://github.com/o/r/actions/runs/100/attempts/1';
  const key = `${prefix}100-1`;
  const good = { schema: MUTANT_PROVENANCE_SCHEMA, sourceRunUrl: url };
  const ok = { provenance: good, restoredKey: key, pickedKey: key, pickedSourceRunUrl: url };
  assert.equal(mutantVerifyProblem(ok), null);
  const bad = {
    'nothing was verified': { pickedKey: '', pickedSourceRunUrl: '' },
    'another key was restored': { restoredKey: `${prefix}200-1` },
    'the provenance names another run': { provenance: { ...good, sourceRunUrl: 'https://github.com/o/r/actions/runs/200/attempts/1' } },
    'no provenance': { provenance: undefined },
    'a null provenance': { provenance: null },
    'a string provenance': { provenance: 'x' },
    'another schema': { provenance: { ...good, schema: 'other/v1' } },
  };
  for (const [name, over] of Object.entries(bad)) {
    assert.notEqual(mutantVerifyProblem({ ...ok, ...over }), null, name);
  }
});

function mutantCli(mode, env) {
  return spawnSync(process.execPath, [join(here, 'mutation-cache.mjs'), mode], { env: { ...process.env, ...env }, encoding: 'utf8' });
}

test('mutant-verify discards what it cannot trust and mutant-seal names the run that saved it', (t) => {
  const root = mkdtempSync(join(tmpdir(), 'mutation-cache-mutant-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const dir = join(root, 'cache');
  const out = join(root, 'out');
  const entry = join(dir, 'ab', 'abcd.json');
  const plant = () => {
    mkdirSync(dirname(entry), { recursive: true });
    writeFileSync(entry, '{}');
  };
  const env = { DIR: dir, GITHUB_OUTPUT: out, MUTATION_CACHE: 'read-write', KEY_CACHEABLE: 'true', RESTORED_KEY: '' };

  // Off, or a leg the key step found not cacheable: no directory reaches gremlins.
  for (const over of [{ MUTATION_CACHE: 'off' }, { KEY_CACHEABLE: 'false' }]) {
    plant();
    writeFileSync(out, '');
    const r = mutantCli('mutant-verify', { ...env, ...over });
    assert.equal(r.status, 0, r.stdout + r.stderr);
    assert.match(readFileSync(out, 'utf8'), /enabled=false/);
    assert.ok(absent(entry), JSON.stringify(over));
  }

  // Nothing restored: whatever sits at the path is not from a restore.
  plant();
  writeFileSync(out, '');
  let r = mutantCli('mutant-verify', env);
  assert.equal(r.status, 0, r.stdout + r.stderr);
  assert.match(readFileSync(out, 'utf8'), /enabled=true/);
  assert.ok(absent(entry));

  // Restored but naming no producing run: discarded.
  const picked = { RESTORED_KEY: 'mutation-mutants-p1-s-1-1', PICKED_KEY: 'mutation-mutants-p1-s-1-1', PICKED_SOURCE_RUN_URL: runUrl };
  plant();
  writeFileSync(out, '');
  r = mutantCli('mutant-verify', { ...env, ...picked });
  assert.equal(r.status, 0, r.stdout + r.stderr);
  assert.match(r.stdout, /discarding/);
  assert.match(readFileSync(out, 'utf8'), /enabled=true/);
  assert.ok(absent(entry));

  r = mutantCli('mutant-seal', { DIR: dir, RUN_URL: runUrl });
  assert.equal(r.status, 0, r.stdout + r.stderr);
  assert.deepEqual(JSON.parse(readFileSync(join(dir, MUTANT_PROVENANCE_FILE), 'utf8')), { schema: MUTANT_PROVENANCE_SCHEMA, sourceRunUrl: runUrl });

  // Sealed by the verified run and restored under the verified key: kept.
  plant();
  writeFileSync(out, '');
  r = mutantCli('mutant-verify', { ...env, ...picked });
  assert.equal(r.status, 0, r.stdout + r.stderr);
  assert.match(r.stdout, /1 entries restored/);
  assert.ok(!absent(entry));

  // The same directory restored when nothing was verified: discarded.
  writeFileSync(out, '');
  r = mutantCli('mutant-verify', { ...env, ...picked, PICKED_KEY: '', PICKED_SOURCE_RUN_URL: '' });
  assert.equal(r.status, 0, r.stdout + r.stderr);
  assert.match(r.stdout, /discarding/);
  assert.ok(absent(entry));
});

test('mutant-pick names the save key and settles for a miss when it cannot list', (t) => {
  const root = mkdtempSync(join(tmpdir(), 'mutation-cache-pick-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const out = join(root, 'out');
  const env = {
    GITHUB_OUTPUT: out,
    MUTATION_CACHE: 'read-write',
    KEY_CACHEABLE: 'true',
    PHASE: 'p1',
    MUTANT_SALT: salt,
    GITHUB_RUN_ID: '400',
    GITHUB_RUN_ATTEMPT: '2',
    GITHUB_REPOSITORY: 'o/r',
    GITHUB_TOKEN: 't',
    PR_NUMBER: '7',
    // Nothing listens here, so the listing fails.
    GITHUB_API_URL: 'http://127.0.0.1:9',
  };
  writeFileSync(out, '');
  const r = mutantCli('mutant-pick', env);
  assert.equal(r.status, 0, r.stdout + r.stderr);
  assert.match(r.stdout, /cannot choose an entry/);
  const outputs = readFileSync(out, 'utf8');
  assert.match(outputs, new RegExp(`save_key=${prefix}400-2\n`));
  assert.match(outputs, /^key=$/m);
  assert.match(outputs, /^source_run_url=$/m);
});
