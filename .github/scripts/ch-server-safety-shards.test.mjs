// ch-server-safety-shards.test.mjs — node:test guard for the ch-server-safety
// shard plan: every test of test/chserver runs in exactly one shard, a test the
// planner cannot see still runs, no shard plans past its seconds, and neither a
// shard that runs nothing nor a failed or skipped shard job can pass.

import { test } from 'node:test';
import process from 'node:process';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { delimiter, join } from 'node:path';
import { fileURLToPath } from 'node:url';

import {
  CANCELLATION_TEST,
  DEFAULT_SECONDS,
  MAX_OVERRUN,
  SHARD_ALL,
  SHARD_SECONDS,
  aggregate,
  builtUnderIntegration,
  cancellationImages,
  cancellationShardId,
  declarations,
  exactNamePattern,
  overruns,
  pack,
  plan,
  plannedSeconds,
  readPackage,
  selection,
  selectionArgs,
  shardImages,
  shards,
  testImages,
  testSeconds,
  topLevelTests,
  verdict,
} from './ch-server-safety-shards.mjs';

const fixture = `
var cancellationBuilds = []struct {
	image        string
	foldBounded  bool
	regexBounded bool
}{
	{"clickhouse/clickhouse-server:26.6.1.1193-alpine", false, false},
	{"clickhouse/clickhouse-server:26.8.10.6-alpine", true, true},
}

func TestCancellation_CPUBoundEmittedShapesAcrossBuilds(t *testing.T) {
	for _, b := range cancellationBuilds {
		_ = struct{ x string }{"not a row"}
	}
}
`;
const a = 'clickhouse/clickhouse-server:26.6.1.1193-alpine';
const b = 'clickhouse/clickhouse-server:26.8.10.6-alpine';
const floor = 'clickhouse/clickhouse-server:25.3.14.14-alpine';
const pinned = [floor, a, b];

// A package of two tests that fill a shard each and two that share the third.
const recorded = { TestLongA: SHARD_SECONDS, TestLongB: SHARD_SECONDS };
const pkg = {
  cancellation: [a, b],
  tests: [CANCELLATION_TEST, 'TestLongA', 'TestLongB', 'TestShort', 'TestShortToo'],
  images: { [CANCELLATION_TEST]: [a, b], TestLongA: [a], TestLongB: [b], TestShort: [floor], TestShortToo: [floor, a] },
};

// goTestRuns — whether `go test` with a selection's flags runs the test at
// `path`. It mirrors testing's matcher: a pattern is alternatives split on the
// `|` outside parentheses, each split into levels on `/`; -run reaches every
// parent and child of what it names, -skip only what it names and its children.
function goTestRuns({ run, skip }, path) {
  const alternatives = (pattern) => pattern.split(/\|(?![^(]*\))/).map((alt) => alt.split('/'));
  const levels = path.split('/');
  const matches = (alt) => alt.slice(0, levels.length).every((level, i) => new RegExp(level).test(levels[i]));
  if (run !== '' && !alternatives(run).some(matches)) return false;
  return skip === '' || !alternatives(skip).some((alt) => alt.length <= levels.length && matches(alt));
}

// leaves — what the lane must run: every top-level test but the cancellation
// test, and each build of that one.
const leaves = ({ tests, cancellation }) => [
  ...tests.filter((name) => name !== CANCELLATION_TEST),
  ...cancellation.map((image) => `${CANCELLATION_TEST}/${image}`),
];

// timesRun — how many of selections run each of paths.
const timesRun = (selections, paths) =>
  Object.fromEntries(paths.map((path) => [path, selections.filter((sel) => goTestRuns(sel, path)).length]));

const once = (paths) => Object.fromEntries(paths.map((path) => [path, 1]));

test('the cancellation table is read row by row, in order, and nothing past it', () => {
  assert.deepEqual(cancellationImages(fixture), [a, b]);
});

test('a missing or empty cancellation table is an error, never an empty plan', () => {
  assert.throws(() => cancellationImages('package chserver\n'), /no `var cancellationBuilds` table/);
  assert.throws(
    () => cancellationImages('var cancellationBuilds = []struct {\n\timage string\n}{\n}\n'),
    /lists no builds/,
  );
});

test('top-level tests are every Test function, deduplicated and sorted', () => {
  assert.deepEqual(topLevelTests([fixture, 'func TestB(t *testing.T) {}\nfunc helper(t *testing.T) {}\n']), [
    'TestB',
    CANCELLATION_TEST,
  ]);
});

test('an exact name pattern anchors every level, including the levels of an image name', () => {
  assert.equal(
    exactNamePattern(`${CANCELLATION_TEST}/${a}`),
    `^${CANCELLATION_TEST}$/^clickhouse$/^clickhouse-server:26\\.6\\.1\\.1193-alpine$`,
  );
});

test('packing fills the fewest shards that hold their planned seconds, the same way every time', () => {
  const tests = ['TestD', 'TestC', 'TestB', 'TestA'];
  const half = Object.fromEntries(tests.map((name) => [name, SHARD_SECONDS / 2]));
  assert.deepEqual(pack(tests, half), [
    ['TestA', 'TestC'],
    ['TestB', 'TestD'],
  ]);
  assert.deepEqual(pack([...tests].reverse(), half), pack(tests, half));
  // Three tests of 60% of a shard total under two shards, and need three.
  const long = { TestA: 0.6 * SHARD_SECONDS, TestB: 0.6 * SHARD_SECONDS, TestC: 0.6 * SHARD_SECONDS };
  assert.equal(pack(Object.keys(long), long).length, 3);
  assert.deepEqual(pack([], {}), [[]]);
});

test('tests added to the package add shards instead of filling one', () => {
  const perShard = Math.floor(SHARD_SECONDS / DEFAULT_SECONDS);
  const added = Array.from({ length: 5 * perShard }, (_, i) => `TestAdded${i}`);
  const groups = pack(added, {});
  assert.equal(groups.length, 5);
  for (const group of groups) assert.ok(group.length * DEFAULT_SECONDS <= SHARD_SECONDS);
});

test('a test longer than a whole shard is an error, never a shard past its limit', () => {
  assert.throws(() => pack(['TestLong'], { TestLong: SHARD_SECONDS + 1 }), /TestLong plans .* split it/);
});

test('the plan is one shard per cancellation build, then the packed tests', () => {
  assert.deepEqual(plan(pkg, recorded).include, [
    { id: 'cancellation-26.6.1.1193-alpine', name: 'cancellation 26.6.1.1193-alpine' },
    { id: 'cancellation-26.8.10.6-alpine', name: 'cancellation 26.8.10.6-alpine' },
    { id: 'tests-1', name: 'tests 1' },
    { id: 'tests-2', name: 'tests 2' },
    { id: 'tests-3', name: 'tests 3' },
  ]);
});

test('every test and every cancellation build runs in exactly one shard', () => {
  assert.deepEqual(timesRun(shards(pkg, recorded), leaves(pkg)), once(leaves(pkg)));
  // The names one is a prefix of another keep apart.
  assert.deepEqual(selection('tests-3', pkg, recorded).expect, ['TestShort', 'TestShortToo']);
  const prefixed = { ...pkg, tests: [...pkg.tests, 'TestLong'], images: { ...pkg.images, TestLong: [a] } };
  assert.deepEqual(timesRun(shards(prefixed, recorded), leaves(prefixed)), once(leaves(prefixed)));
});

test('the exactly-once check sees a test no shard runs and a test two shards run', () => {
  const planned = shards(pkg, recorded);
  const edit = (id, change) => planned.map((shard) => (shard.id === id ? { ...shard, ...change(shard) } : shard));
  // tests-2 loses its test, which tests-1 still skips.
  const dropped = edit('tests-2', () => ({ run: '^(TestOther)$' }));
  assert.equal(timesRun(dropped, leaves(pkg)).TestLongB, 0);
  // tests-1 no longer skips what tests-2 runs.
  const doubled = edit('tests-1', (shard) => ({ skip: shard.skip.replace('|^(TestLongB)$', '') }));
  assert.equal(timesRun(doubled, leaves(pkg)).TestLongB, 2);
  // tests-1 no longer skips a cancellation build that has its own shard.
  const build = `${CANCELLATION_TEST}/${a}`;
  const doubledBuild = edit('tests-1', (shard) => ({ skip: shard.skip.replace(`${exactNamePattern(build)}|`, '') }));
  assert.equal(timesRun(doubledBuild, leaves(pkg))[build], 2);
});

test('a test the planner cannot see runs in tests-1 and nowhere else', () => {
  const unseen = ['TestUnseen', 'TestLongAUnseen', `${CANCELLATION_TEST}/clickhouse/clickhouse-server:1.2.3`];
  for (const shard of shards(pkg, recorded)) {
    for (const path of unseen) assert.equal(goTestRuns(shard, path), shard.id === 'tests-1', `${path} in ${shard.id}`);
  }
});

test('a packed shard owns its tests and pulls exactly their images', () => {
  const sel = selection('tests-3', pkg, recorded);
  assert.equal(sel.run, '^(TestShort|TestShortToo)$');
  assert.equal(sel.skip, '');
  assert.deepEqual(shardImages(sel, pinned), [floor, a]);
  const first = selection('tests-1', pkg, recorded);
  // The cancellation test itself, whose builds tests-1 skips, boots nothing.
  assert.deepEqual(first.expect, ['TestLongA', CANCELLATION_TEST]);
  assert.deepEqual(shardImages(first, pinned), [a]);
});

test("a test's images are those its declaration reaches, through constants, tables and helpers", () => {
  const texts = declarations([
    `const direct = "${a}"\n\nvar table = []string{direct}\n\nfunc TestTable(t *testing.T) {\n\tfor range table {\n\t}\n}\n`,
    `const (\n\tgrouped = "${b}"\n\tother = 1\n)\n\nfunc (h *helper) boot() {\n\tstart(grouped)\n}\n\nfunc TestHelper(t *testing.T) {\n\th.boot()\n}\n`,
    `func TestLiteral(t *testing.T) {\n\t// not "${a}", nor grouped\n\tstart("${floor}", directly)\n}\n`,
  ]);
  assert.deepEqual(testImages('TestTable', texts), [a]);
  assert.deepEqual(testImages('TestHelper', texts), [b]);
  assert.deepEqual(testImages('TestLiteral', texts), [floor]);
});

test('a cancellation shard runs and owns exactly its build and pulls only its image', () => {
  const sel = selection(cancellationShardId(a), pkg, recorded);
  assert.equal(sel.run, exactNamePattern(`${CANCELLATION_TEST}/${a}`));
  assert.equal(sel.skip, '');
  assert.deepEqual(sel.expect, [`${CANCELLATION_TEST}/${a}`]);
  assert.deepEqual(shardImages(sel, pinned), [a]);
});

test('all runs everything and owns every top-level test', () => {
  const sel = selection(SHARD_ALL, pkg, recorded);
  assert.deepEqual(sel, { run: '', skip: '', expect: pkg.tests });
  assert.deepEqual(shardImages(sel, pinned), pinned);
});

test('an unknown shard, an unpinned build, a renamed cancellation test or a stale record is an error', () => {
  assert.throws(() => selection('cancellation-1.2.3', pkg, recorded), /unknown shard/);
  assert.throws(() => shardImages(selection('tests-3', pkg, recorded), [a, b]), /not among the pinned images/);
  assert.throws(() => shards({ ...pkg, tests: ['TestShort'] }, {}), /shard table is stale/);
  assert.throws(() => shards(pkg, { TestGone: 40 }), /has no TestGone; RECORDED_SECONDS is stale/);
});

test("a test's seconds run from its start to its result, parallel subtests included", () => {
  const events = [
    { Time: '2026-01-01T00:00:00.5Z', Action: 'run', Test: 'TestA' },
    { Time: '2026-01-01T00:00:01Z', Action: 'run', Test: 'TestA/x' },
    { Time: '2026-01-01T00:01:30.5Z', Action: 'pass', Test: 'TestA', Elapsed: 0 },
    { Time: '2026-01-01T00:02:00Z', Action: 'pass', Elapsed: 120 },
  ];
  assert.deepEqual([...testSeconds(events)], [['TestA', 90]]);
});

test('a test past its overrun fails its shard, whether its seconds are recorded or not', () => {
  const build = `${CANCELLATION_TEST}/${a}`;
  const records = { TestRecorded: 100, [CANCELLATION_TEST]: 200 };
  const at = (factor, extra = 0) =>
    new Map(['TestRecorded', 'TestNew', build].map((name) => [name, factor * plannedSeconds(name, records) + extra]));
  const expect = ['TestRecorded', 'TestNew', build];
  assert.equal(plannedSeconds('TestNew', records), DEFAULT_SECONDS);
  assert.deepEqual(overruns(at(MAX_OVERRUN), expect, records), []);
  assert.deepEqual(
    overruns(at(MAX_OVERRUN, 1), expect, records).map((problem) => problem.split(' ')[0]),
    expect,
  );
});

test('the selection flags always ask for -json and carry -run / -skip only when set', () => {
  assert.deepEqual(selectionArgs({ run: '', skip: '' }), ['-json']);
  assert.deepEqual(selectionArgs({ run: 'R', skip: 'S' }), ['-json', '-run=R', '-skip=S']);
});

test('a shard whose owned test never ran fails, even with go test green', () => {
  const events = [{ Action: 'pass', Test: CANCELLATION_TEST }, { Action: 'pass' }];
  assert.deepEqual(verdict(events, [`${CANCELLATION_TEST}/${a}`]), [`${CANCELLATION_TEST}/${a} did not run`]);
});

test('a skipped owned test counts as not run', () => {
  const owned = `${CANCELLATION_TEST}/${a}`;
  assert.deepEqual(verdict([{ Action: 'skip', Test: owned }], [owned]), [`${owned} did not run`]);
});

test('every failed test is reported, owned or not', () => {
  const events = [
    { Action: 'fail', Test: `${CANCELLATION_TEST}/${a}/array_fold` },
    { Action: 'fail', Test: `${CANCELLATION_TEST}/${a}` },
  ];
  assert.deepEqual(verdict(events, [`${CANCELLATION_TEST}/${a}`]), [
    `${CANCELLATION_TEST}/${a} failed`,
    `${CANCELLATION_TEST}/${a}/array_fold failed`,
  ]);
});

test('a shard whose owned tests all passed has no problems', () => {
  const owned = `${CANCELLATION_TEST}/${a}`;
  assert.deepEqual(verdict([{ Action: 'pass', Test: owned }], [owned]), []);
});

test('the aggregate passes only when changes, setup and every shard succeeded', () => {
  const ok = { changes: 'success', docsOnly: 'false', setup: 'success', shards: 'success' };
  assert.deepEqual(aggregate(ok), []);
  for (const bad of ['failure', 'cancelled', 'skipped', '', undefined]) {
    assert.equal(aggregate({ ...ok, shards: bad }).length, 1, `shards=${bad}`);
    assert.equal(aggregate({ ...ok, setup: bad }).length, 1, `setup=${bad}`);
    assert.equal(aggregate({ ...ok, changes: bad }).length, 1, `changes=${bad}`);
  }
});

// runScript — the script's own command line, run on the live package.
const runScript = (args, env) =>
  spawnSync(process.execPath, [fileURLToPath(new URL('./ch-server-safety-shards.mjs', import.meta.url)), ...args], {
    encoding: 'utf8',
    env: { ...process.env, ...env },
  });

// runShardWith — `go test` for shard through a fake `go` that prints one start
// and one `action` for each of tests, `factor` times its planned seconds apart,
// and exits with `status`. Returns the run and the arguments the fake was given.
function runShardWith(shard, { tests, action = 'pass', factor = 1, status = 0 }) {
  const dir = mkdtempSync(join(tmpdir(), 'ch-server-safety-shards-'));
  try {
    const event = (seconds, fields) => JSON.stringify({ Time: new Date(seconds * 1000).toISOString(), ...fields });
    const events = tests.flatMap((name) => [
      event(0, { Action: 'run', Test: name }),
      event(factor * plannedSeconds(name), { Action: action, Test: name }),
    ]);
    const argsFile = join(dir, 'args.json');
    writeFileSync(
      join(dir, 'go'),
      `#!${process.execPath}\n` +
        `require('node:fs').writeFileSync(${JSON.stringify(argsFile)}, JSON.stringify(process.argv.slice(2)));\n` +
        `process.stdout.write(${JSON.stringify(`${events.join('\n')}\n`)});\n` +
        `process.exitCode = ${status};\n`,
      { mode: 0o755 },
    );
    const { status: exit, stdout } = runScript(['go', 'test', './test/chserver'], {
      CH_SERVER_SAFETY_SHARD: shard,
      PATH: `${dir}${delimiter}${process.env.PATH}`,
    });
    return { exit, stdout, args: JSON.parse(readFileSync(argsFile, 'utf8')) };
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

test('a shard run passes its selection to go test and fails on every problem go test shows', () => {
  const live = readPackage(process.cwd());
  const shard = 'tests-2';
  const sel = selection(shard, live);
  const tests = sel.expect;

  const passed = runShardWith(shard, { tests });
  assert.equal(passed.exit, 0, passed.stdout);
  assert.deepEqual(passed.args, ['test', './test/chserver', ...selectionArgs(sel)]);

  const overrun = 2 * MAX_OVERRUN;
  for (const [run, problem] of [
    [{ tests, factor: overrun }, `${tests[0]} took `],
    [{ tests: tests.slice(1) }, `${tests[0]} did not run`],
    [{ tests, action: 'skip' }, `${tests[0]} did not run`],
    [{ tests, action: 'fail' }, `${tests[0]} failed`],
    [{ tests, status: 1 }, 'go test exited 1'],
  ]) {
    const { exit, stdout } = runShardWith(shard, run);
    assert.equal(exit, 1, problem);
    assert.ok(stdout.includes(`ch-server-safety shard ${shard}: ${problem}`), stdout);
  }

  // The unsharded local run has no planned seconds to hold to.
  const all = runShardWith(SHARD_ALL, { tests: live.tests, factor: overrun });
  assert.equal(all.exit, 0, all.stdout);
});

test('the aggregate command exits by its verdict', () => {
  const env = { CHANGES_RESULT: 'success', DOCS_ONLY: 'false', SETUP_RESULT: 'success', SHARDS_RESULT: 'success' };
  assert.equal(runScript(['aggregate'], env).status, 0);
  assert.equal(runScript(['aggregate'], { ...env, SHARDS_RESULT: 'failure' }).status, 1);
});

test('a docs-only change passes with its shards skipped, but never when changes failed', () => {
  assert.deepEqual(aggregate({ changes: 'success', docsOnly: 'true', setup: 'success', shards: 'skipped' }), []);
  assert.equal(aggregate({ changes: 'failure', docsOnly: 'true', setup: 'success', shards: 'skipped' }).length, 2);
});

test('only sources -tags=integration compiles contribute tests', () => {
  assert.equal(builtUnderIntegration('package chserver\n'), true);
  assert.equal(builtUnderIntegration('//go:build integration\n\npackage chserver\n'), true);
  assert.equal(builtUnderIntegration('//go:build !integration\n\npackage chserver\n'), false);
  assert.equal(builtUnderIntegration('//go:build integration && chdb\n\npackage chserver\n'), false);
});

test('live tree: every test and cancellation build runs in exactly one shard, on pinned images', () => {
  const live = readPackage(process.cwd());
  const planned = shards(live);
  assert.deepEqual(timesRun(planned, leaves(live)), once(leaves(live)));
  // Each shard owns exactly what its flags run.
  for (const shard of planned) {
    const run = leaves(live).filter((path) => goTestRuns(shard, path));
    assert.deepEqual(run.sort(), shard.expect.filter((path) => path !== CANCELLATION_TEST).sort(), shard.id);
  }
  const common = readFileSync('just/common.just', 'utf8');
  const livePinned = [...common.matchAll(/^CH_(?:SERVER_SAFETY_IMAGES|HISTOGRAM_REPORT_IMAGE) := "([^"]+)"/gm)].flatMap(
    (m) => m[1].split(/\s+/),
  );
  const booted = new Set(planned.flatMap((shard) => shardImages(shard, livePinned)));
  assert.deepEqual([...booted].sort(), [...livePinned].sort());
});

// The bound the overrun check gives a shard must leave go test's own timeout
// the time to act on a hang.
test("live tree: a shard's bound is at most three quarters of the recipe's go test timeout", () => {
  const minutes = readFileSync('just/test.just', 'utf8').match(
    /ch-server-safety-shards\.mjs go test -timeout (\d+)m .*\.\/test\/chserver/,
  );
  assert.ok(minutes, 'no ch-server-safety go test command with a -timeout in just/test.just');
  assert.ok(MAX_OVERRUN * SHARD_SECONDS <= 0.75 * Number(minutes[1]) * 60);
});
