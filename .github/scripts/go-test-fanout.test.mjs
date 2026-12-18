// go-test-fanout.test.mjs — node:test guard for go-test-fanout.mjs: the argv
// it is handed is run faithfully, and a fanned-out package's partitions cover
// its tests exactly once.

import { test } from 'node:test';
import assert from 'node:assert/strict';
import { chmodSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

import {
  FANOUT, MEASURED_TEST_FLOOR_SECONDS, PARTITION_PROCESSES, UNMEASURED_REPORT_SECONDS, judge, parseInvocation,
  partitionByCost, planCommands, readTestEvents, tagArgs, unmeasuredSlowTests,
} from './go-test-fanout.mjs';

const SCRIPT = fileURLToPath(new URL('./go-test-fanout.mjs', import.meta.url));

const PROM = 'github.com/tsouza/cerberus/internal/api/prom';
const OTHER = 'github.com/tsouza/cerberus/internal/solver';
const FLAGS = ['-timeout', '10m', '-tags', 'chdb', '-count=1'];

// A FANOUT entry for the synthetic inventories below, whose names the real
// table does not measure.
const SPLIT = { [PROM]: { processes: 4, unlistedSeconds: 100, testSeconds: {} } };

function inventoryOf(pkg, names) {
  return names.map((name) => ({ package: pkg, name }));
}

const NAMES = Array.from({ length: 200 }, (_, i) => `TestCase${i}_ChDB`).concat([
  'TestQuery', 'TestQuery_Vector', 'TestQueryRange', 'ExampleHandler', 'FuzzParse',
]);

test('parseInvocation splits flags from packages and keeps both verbatim', () => {
  const inv = parseInvocation(['go', 'test', ...FLAGS, './internal/api/...', './internal/chsql/...']);
  assert.equal(inv.go, 'go');
  assert.deepEqual(inv.flags, FLAGS);
  assert.deepEqual(inv.packages, ['./internal/api/...', './internal/chsql/...']);
});

test('parseInvocation refuses what the script cannot run faithfully', () => {
  assert.throws(() => parseInvocation(['go', 'vet', './...']), /go test/);
  assert.throws(() => parseInvocation(['go', 'test', '-count=1']), /names no/);
  assert.throws(() => parseInvocation(['go', 'test', './a/...', '-v']), /follows the package list/);
  const refused = [
    'run', 'skip', 'list', 'json', 'bench', 'fuzz',
    'o', 'outputdir', 'coverprofile', 'cpuprofile', 'memprofile', 'blockprofile', 'mutexprofile', 'trace',
  ];
  for (const name of refused) {
    for (const spelling of [`-${name}`, `--${name}`, `-test.${name}`, `--test.${name}`]) {
      assert.throws(() => parseInvocation(['go', 'test', spelling, 'X', './a/...']), /cannot be passed/, spelling);
      assert.throws(() => parseInvocation(['go', 'test', `${spelling}=X`, './a/...']), /cannot be passed/, `${spelling}=X`);
    }
  }
  // A refused flag's NAME as another flag's value is not the flag.
  assert.doesNotThrow(() => parseInvocation(['go', 'test', '-tags', 'run', './a/...']));
});

test('tagArgs forwards -tags in both spellings and nothing else', () => {
  assert.deepEqual(tagArgs(FLAGS), ['-tags', 'chdb']);
  assert.deepEqual(tagArgs(['-count=1', '-tags=chdb,x']), ['-tags=chdb,x']);
  assert.deepEqual(tagArgs(['-count=1']), []);
});

test('a fanned-out package runs every listed test in exactly one process', () => {
  const inventories = new Map([[PROM, inventoryOf(PROM, NAMES)]]);
  const commands = planCommands({ go: 'go', flags: FLAGS, importPaths: [OTHER, PROM], inventories, fanout: SPLIT });
  const legs = commands.filter((c) => c.argv.at(-1) === PROM);
  assert.equal(legs.length, SPLIT[PROM].processes);
  for (const leg of legs) assert.ok(leg.argv.includes('-json'), 'a partition runs without -json, so its execution is unverified');
  const selectors = legs.map((c) => new RegExp(c.argv[c.argv.indexOf('-run') + 1]));
  for (const name of NAMES) {
    const hits = selectors.filter((re) => re.test(name)).length;
    assert.equal(hits, 1, `${name} matched ${hits} partitions`);
  }
  // Anchored: a name that extends a listed name is not selected by accident.
  for (const re of selectors) assert.equal(re.test('TestQuery_VectorExtra'), false);
  for (const leg of legs) assert.ok(NAMES.some((n) => new RegExp(leg.argv[leg.argv.indexOf('-run') + 1]).test(n)));
});

test('every process keeps the invocation flags, including its -timeout', () => {
  const inventories = new Map([[PROM, inventoryOf(PROM, NAMES)]]);
  const commands = planCommands({ go: 'go', flags: FLAGS, importPaths: [OTHER, PROM], inventories, fanout: SPLIT });
  assert.equal(commands.length, 1 + SPLIT[PROM].processes);
  for (const c of commands) assert.deepEqual(c.argv.slice(0, 2 + FLAGS.length), ['go', 'test', ...FLAGS]);
  const whole = commands.find((c) => c.argv.at(-1) === OTHER);
  assert.ok(!whole.argv.includes(PROM), 'the fanned-out package also ran whole');
  assert.ok(!whole.argv.includes('-run'));
});

test('a plan without a fanned-out package is the plain invocation', () => {
  const commands = planCommands({ go: 'go', flags: FLAGS, importPaths: [OTHER], inventories: new Map() });
  assert.deepEqual(commands.map((c) => c.argv), [['go', 'test', ...FLAGS, OTHER]]);
});

test('a fanned-out package with no inventory is an error, not a silent skip', () => {
  assert.throws(
    () => planCommands({ go: 'go', flags: FLAGS, importPaths: [PROM], inventories: new Map() }),
    /no test inventory/,
  );
});

test('the test-chdb* recipes run their go test through the fan-out, over every FANOUT package between them', () => {
  const recipes = readFileSync(new URL('../../just/test.just', import.meta.url), 'utf8');
  const blocks = recipes.split(/\n(?=\S)/).filter((block) => /^test-chdb[\w-]*:/m.test(block));
  assert.ok(blocks.length > 0, 'just/test.just has no test-chdb* recipe');
  for (const body of blocks) assert.match(body, /node \.github\/scripts\/go-test-fanout\.mjs go test /);
  const combined = blocks.join('\n');
  for (const pkg of Object.keys(FANOUT)) {
    const rel = `./${pkg.replace(/^github\.com\/tsouza\/cerberus\//, '')}`;
    const parent = rel.split('/').slice(0, -1).join('/');
    assert.ok(combined.includes(`${rel} `) || combined.includes(`${rel}/...`) || combined.includes(`${parent}/...`),
      `no test-chdb* recipe selects ${rel}`);
  }
});

function event(fields) {
  return JSON.stringify(fields);
}

test('a partition passes only when exactly its selected tests passed', () => {
  const inventories = new Map([[PROM, inventoryOf(PROM, NAMES)]]);
  const [leg] = planCommands({ go: 'go', flags: FLAGS, importPaths: [PROM], inventories, fanout: SPLIT });
  const selected = leg.plan.selected.map((t) => t.name);
  const passLines = selected.map((name) => event({ Action: 'pass', Package: PROM, Test: name }));
  const ok = [event({ Action: 'output', Package: PROM, Output: 'ok  \tprom\t1.0s\n' }), ...passLines].join('\n');
  assert.equal(judge(leg, 0, ok).ok, true);
  assert.match(judge(leg, 0, ok).text, /ok {2}\tprom/);

  // A -run that matched nothing exits 0 with "no tests to run".
  const none = event({ Action: 'output', Package: PROM, Output: 'testing: warning: no tests to run\n' });
  const empty = judge(leg, 0, none);
  assert.equal(empty.ok, false);
  assert.match(empty.text, /missing=/);

  // One selected test missing, or one test outside the partition, fails too.
  assert.equal(judge(leg, 0, passLines.slice(1).join('\n')).ok, false);
  const outsider = NAMES.find((n) => !selected.includes(n));
  assert.equal(judge(leg, 0, `${ok}\n${event({ Action: 'pass', Package: PROM, Test: outsider })}`).ok, false);

  // A failing go test fails the partition even when the passes line up.
  assert.equal(judge(leg, 1, ok).ok, false);
});

test('readTestEvents keeps subtests out of the pass set and non-JSON lines in the text', () => {
  const { text, passed } = readTestEvents([
    event({ Action: 'pass', Package: PROM, Test: 'TestA' }),
    event({ Action: 'pass', Package: PROM, Test: 'TestA/sub' }),
    '# github.com/x/y [build failed]',
  ].join('\n'));
  assert.deepEqual([...passed], [`${PROM}/TestA`]);
  assert.match(text, /build failed/);
});

test('the whole-package process is judged by its exit code alone', () => {
  const whole = { name: 'rest', argv: ['go', 'test', OTHER] };
  assert.equal(judge(whole, 0, 'ok').ok, true);
  assert.equal(judge(whole, 1, 'FAIL').ok, false);
});

// main(), end to end, against a stand-in `go` that lists the real table's
// measured tests and forty more, and whose partition runs pass nothing:
// every partition must fail, and so must the script.
test('main exits 1 when a partition runs none of its tests', () => {
  const dir = mkdtempSync(path.join(tmpdir(), 'go-test-fanout-'));
  try {
    const fakeGo = path.join(dir, 'go');
    writeFileSync(fakeGo, `#!/usr/bin/env node
const args = process.argv.slice(2);
if (args[0] === 'list') { console.log('${PROM}'); process.exit(0); }
if (args.includes('-list')) {
  const names = ${JSON.stringify(Object.keys(FANOUT[PROM].testSeconds))};
  for (let i = 0; i < 40; i++) names.push('TestFake' + i);
  for (const name of names) console.log(JSON.stringify({ Action: 'output', Package: '${PROM}', Output: name + '\\n' }));
  process.exit(0);
}
console.log(JSON.stringify({ Action: 'output', Package: '${PROM}', Output: 'testing: warning: no tests to run\\n' }));
process.exit(0);
`);
    chmodSync(fakeGo, 0o755);
    const res = spawnSync(process.execPath, [SCRIPT, fakeGo, 'test', '-count=1', './internal/api/prom'], { encoding: 'utf8' });
    assert.equal(res.status, 1, res.stdout + res.stderr);
    assert.match(res.stdout, /missing=/);
    const { processes } = FANOUT[PROM];
    assert.match(res.stdout, new RegExp(`${processes} of ${processes} process\\(es\\) failed`));
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test('main exits 1 on an argv it cannot run faithfully', () => {
  const res = spawnSync(process.execPath, [SCRIPT, 'go', 'test', '-run', 'X', './a/...'], { encoding: 'utf8' });
  assert.equal(res.status, 1);
  assert.match(res.stdout + res.stderr, /cannot be passed/);
});

test('a partition past the argument budget runs as one process per selector, each judged on its own tests', () => {
  const names = Array.from({ length: 6000 }, (_, i) => `Test${createHash('sha256').update(String(i)).digest('hex')}`);
  const inventories = new Map([[PROM, inventoryOf(PROM, names)]]);
  const legs = planCommands({ go: 'go', flags: FLAGS, importPaths: [PROM], inventories, fanout: SPLIT });
  assert.ok(legs.length > SPLIT[PROM].processes, 'a partition splits into several processes');
  const seen = new Set();
  for (const leg of legs) {
    const selector = leg.argv[leg.argv.indexOf('-run') + 1];
    assert.ok(Buffer.byteLength(selector) <= 64 * 1024, `${leg.name} fits the argument budget`);
    const regex = new RegExp(selector);
    const own = leg.plan.selected.map((t) => t.name);
    assert.deepEqual(names.filter((n) => regex.test(n)), own.slice().sort((a, b) => names.indexOf(a) - names.indexOf(b)));
    for (const name of own) { assert.ok(!seen.has(name), `${name} runs once`); seen.add(name); }
    const passes = own.map((name) => JSON.stringify({ Action: 'pass', Package: PROM, Test: name })).join('\n');
    assert.equal(judge(leg, 0, passes).ok, true);
    assert.equal(judge(leg, 0, `${passes}\n${JSON.stringify({ Action: 'pass', Package: PROM, Test: own[0] })}`).ok, false);
  }
  assert.deepEqual(seen, new Set(names));
});

// Three measured tests that sort after sixty unmeasured ones, whose
// unlistedSeconds make each unmeasured test weigh two seconds. Placed in
// inventory order rather than longest first, the measured tests would land
// last and leave the partitions 20s apart.
const HEAVY = { TestZHeavyA_ChDB: 300, TestZHeavyB_ChDB: 290, TestZHeavyC_ChDB: 280 };
const LIGHT = Array.from({ length: 60 }, (_, i) => `TestLight${i}`);
const LIGHT_SECONDS = 2;
const WEIGHED = { processes: 3, unlistedSeconds: LIGHT.length * LIGHT_SECONDS, testSeconds: HEAVY };

test('partitions balance measured time, not test count', () => {
  const plans = partitionByCost(PROM, inventoryOf(PROM, [...Object.keys(HEAVY), ...LIGHT].sort()), WEIGHED);
  assert.equal(plans.length, WEIGHED.processes);
  for (const name of Object.keys(HEAVY)) {
    assert.equal(plans.filter((p) => p.selected.some((t) => t.name === name)).length, 1, `${name} lands once`);
  }
  const heavyPerPlan = plans.map((p) => p.selected.filter((t) => Object.hasOwn(HEAVY, t.name)).length);
  assert.deepEqual(heavyPerPlan, [1, 1, 1], 'two measured tests share a process while another has none');
  // Each plan's time is its own tests' weights, and the plans end within one
  // unmeasured test of each other although they hold different test counts.
  for (const p of plans) {
    const own = p.selected.reduce((sum, t) => sum + (HEAVY[t.name] ?? LIGHT_SECONDS), 0);
    assert.equal(p.seconds, own);
  }
  const seconds = plans.map((p) => p.seconds);
  assert.ok(Math.max(...seconds) - Math.min(...seconds) <= LIGHT_SECONDS, `unbalanced: ${seconds}`);
  assert.notEqual(new Set(plans.map((p) => p.selected.length)).size, 1, 'balanced by count, not by time');
});

test('a measured test go test does not list is an error, not a stale weight', () => {
  const inventory = inventoryOf(PROM, LIGHT);
  assert.throws(() => partitionByCost(PROM, inventory, WEIGHED), /TestZHeavyA_ChDB, TestZHeavyB_ChDB, TestZHeavyC_ChDB, which go test does not list/);
});

test('a package with fewer tests than processes is an error, not an empty process', () => {
  const entry = { processes: 3, unlistedSeconds: 2, testSeconds: {} };
  assert.throws(() => partitionByCost(PROM, inventoryOf(PROM, ['TestA', 'TestB']), entry), /cannot fill 3 processes/);
});

// The slowest process at or below two thirds of go test's alarm leaves the
// last third for a shared runner's contention (#4921).
const PLANNED_SHARE_OF_TIMEOUT = 2 / 3;

// The slowest planned process of entry split into `processes`, over its
// measured tests and its unmeasured ones as one-second tests, the weight
// partitionByCost gives them when there are unlistedSeconds of them.
function slowestPlan(pkg, entry, processes) {
  const unlisted = Array.from({ length: entry.unlistedSeconds }, (_, i) => `TestUnlisted${i}`);
  const inventory = inventoryOf(pkg, [...Object.keys(entry.testSeconds), ...unlisted].sort());
  return Math.max(...partitionByCost(pkg, inventory, { ...entry, processes }).map((p) => p.seconds));
}

test('every FANOUT package plans each process inside two thirds of the test-chdb -timeout', () => {
  const recipes = readFileSync(new URL('../../just/test.just', import.meta.url), 'utf8');
  const minutes = recipes.match(/^test-chdb:\n.*go-test-fanout\.mjs go test -timeout (\d+)m /m);
  assert.ok(minutes, 'test-chdb names no -timeout in minutes');
  const budget = Number(minutes[1]) * 60 * PLANNED_SHARE_OF_TIMEOUT;
  for (const [pkg, entry] of Object.entries(FANOUT)) {
    for (const [name, seconds] of Object.entries(entry.testSeconds)) {
      assert.ok(seconds >= MEASURED_TEST_FLOOR_SECONDS, `${pkg} ${name}: ${seconds}s is under the floor; fold it into unlistedSeconds`);
    }
    const slowest = slowestPlan(pkg, entry, entry.processes);
    assert.ok(slowest <= budget, `${pkg}: a process plans ${slowest}s, past ${budget}s; raise its processes`);
  }
});

test('FANOUT splits PARTITION_PROCESSES, one per probe vCPU, the way whose slowest process plans the least', () => {
  const workflow = readFileSync(new URL('../workflows/chdb.yml', import.meta.url), 'utf8');
  // The probe job's own lines: from `  probe:` to the next job key.
  const lines = workflow.split('\n');
  const start = lines.indexOf('  probe:');
  assert.ok(start >= 0, 'chdb.yml has no probe job');
  const end = lines.findIndex((line, i) => i > start && /^ {2}\S/.test(line));
  const runner = lines.slice(start, end < 0 ? undefined : end).find((line) => line.startsWith('    runs-on: ubicloud-standard-'));
  assert.ok(runner, 'chdb.yml probe names no ubicloud-standard runner');
  const vcpus = Number(runner.slice('    runs-on: ubicloud-standard-'.length));
  assert.equal(PARTITION_PROCESSES + 1, vcpus, 'one vCPU per partition process and one for every other package');
  const entries = Object.entries(FANOUT);
  assert.equal(entries.reduce((sum, [, e]) => sum + e.processes, 0), PARTITION_PROCESSES);
  const minProcesses = 2;
  const cache = new Map();
  const plan = (pkg, entry, n) => {
    const key = `${pkg} ${n}`;
    if (!cache.has(key)) cache.set(key, slowestPlan(pkg, entry, n));
    return cache.get(key);
  };
  const chosen = Math.max(...entries.map(([pkg, e]) => plan(pkg, e, e.processes)));
  // Every other split of PARTITION_PROCESSES among the packages.
  const best = (index, left) => {
    if (index === entries.length - 1) return left >= minProcesses ? plan(...entries[index], left) : Infinity;
    let least = Infinity;
    for (let n = minProcesses; n <= left - minProcesses * (entries.length - 1 - index); n++) {
      least = Math.min(least, Math.max(plan(...entries[index], n), best(index + 1, left - n)));
    }
    return least;
  };
  assert.equal(chosen, best(0, PARTITION_PROCESSES));
});

test('a passed partition reports the slow tests FANOUT does not measure, from their -json elapsed', () => {
  const pass = (name, seconds) => event({ Action: 'pass', Package: PROM, Test: name, Elapsed: seconds });
  const stream = [
    pass('TestZHeavyA_ChDB', 400),
    pass('TestLight1', UNMEASURED_REPORT_SECONDS),
    pass('TestLight2', UNMEASURED_REPORT_SECONDS - 1),
    pass('TestLight1/sub', 2 * UNMEASURED_REPORT_SECONDS),
  ].join('\n');
  const { timings } = readTestEvents(stream);
  assert.deepEqual(unmeasuredSlowTests(WEIGHED, timings), [{ name: 'TestLight1', seconds: UNMEASURED_REPORT_SECONDS }]);
});
