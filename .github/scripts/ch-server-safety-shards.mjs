// ch-server-safety-shards.mjs — plan, run and aggregate the shards of the
// `ch-server-safety` lane (strict-scan.yml, lane `chdb.ch-server-safety`).
//
// test/chserver runs its tests one after another. The lane splits them across
// parallel jobs without editing the package:
//
//   - each build of TestCancellation_CPUBoundEmittedShapesAcrossBuilds'
//     `cancellationBuilds` table is a shard of its own, selected with
//     `go test -run`;
//   - every other top-level test is packed by its planned seconds
//     (RECORDED_SECONDS, or DEFAULT_SECONDS) into the fewest shards that each
//     plan at most SHARD_SECONDS, `tests-1` to `tests-N`. A test added to the
//     package is packed like the others, and adds a shard when it does not fit.
//
// `tests-1` runs the complement of every other shard, selected with
// `go test -skip`, so a test this file does not see still runs. A planned test
// that takes more than MAX_OVERRUN times its planned seconds fails its shard,
// which holds a shard's planned tests to MAX_OVERRUN * SHARD_SECONDS, below the
// recipe's `go test -timeout`. A test this file does not see has no planned
// seconds, so in `tests-1` only that timeout bounds it.
//
// Subcommands:
//
//   plan
//     Writes the shard matrix (`{"include": [{id, name}, ...]}`) to the step
//     output `matrix`, derived from the package's sources.
//
//   images <shard> <image>...
//     Prints the images the shard boots, out of <image>..., every image the
//     package pins (the recipe passes them from just/common.just): the images
//     the declarations its tests reach name, or every image for `all`.
//
//   go test <args>...
//     Runs that go test command with the selection of the shard named by
//     CH_SERVER_SAFETY_SHARD appended (`-json`, `-run`, `-skip`) and prints the
//     test output, then each owned test's seconds beside its planned ones. The
//     run fails when go test fails, when a test the shard owns did not report a
//     pass, so a selection that matches nothing cannot pass as an empty run, or
//     when an owned test overran its planned seconds. The shards of `plan`
//     together run the whole command; `all` runs it unselected.
//
//   <shard> is `all` (the whole package) or a shard id from `plan`.
//
//   dump
//     Prints the matrix rows `plan` emits as a JSON array, for the workflow
//     meta-tests that index every check name a job can post.
//
//   aggregate
//     The `ch-server-safety` job's verdict. Env:
//       CHANGES_RESULT  needs.changes.result
//       DOCS_ONLY       needs.changes.outputs.docs_only
//       SETUP_RESULT    needs.ch-server-safety-setup.result
//       SHARDS_RESULT   needs.ch-server-safety-shard.result
//     Fails unless `changes` succeeded and, outside a docs-only change (whose
//     shards skip by design), setup and every shard succeeded.
//
// Exit: 0 on success, 1 otherwise.

import { spawn } from 'node:child_process';
import { readFileSync, readdirSync } from 'node:fs';
import { join } from 'node:path';
import process from 'node:process';
import { createInterface } from 'node:readline';
import { pathToFileURL } from 'node:url';

import { error, errorStderr, log, notice, setOutput } from './lib/gh.mjs';
import { needsProblems } from './lib/needs-verdict.mjs';

export const PACKAGE_DIR = 'test/chserver';
export const CANCELLATION_SOURCE = join(PACKAGE_DIR, 'cancellation_integration_test.go');
export const CANCELLATION_TEST = 'TestCancellation_CPUBoundEmittedShapesAcrossBuilds';
const CANCELLATION_TABLE = 'cancellationBuilds';

export const SHARD_ALL = 'all';
const CANCELLATION_PREFIX = 'cancellation';
const TESTS_PREFIX = 'tests';

// SHARD_SECONDS — the most planned seconds a shard of packed tests holds.
export const SHARD_SECONDS = 450;

// MAX_OVERRUN — how many times its planned seconds a test may take. A slow
// runner stretched a test to 1.4 times its median.
export const MAX_OVERRUN = 2;

// DEFAULT_SECONDS — the planned seconds of a test RECORDED_SECONDS does not
// name.
export const DEFAULT_SECONDS = 15;

// RECORDED_SECONDS — the seconds a CI runner takes for each test that
// DEFAULT_SECONDS does not describe. A shard's log prints the seconds to record
// here. The cancellation test's are those of its slowest build.
export const RECORDED_SECONDS = {
  TestCancellation_CPUBoundEmittedShapesAcrossBuilds: 340,
  TestClassicWindow_OutcomesOnBuild266: 290,
  TestClassicWindow_OutcomesOnBuild268: 285,
  TestDistinctSpill_WithheldShapesAnswer: 235,
  TestConditionCache_CerberusShapesAcrossBuilds: 200,
  TestNativeQuantileRange_PeakBelowTheSort: 200,
  TestNativeKernelQuantile_EveryFixture: 150,
  TestClassicBucketRange_TsGridOverCapAcrossBuilds: 115,
  TestVectorMatchCost_StaysWithTheReference: 130,
  TestNativeHistogramComputedArguments_ExactReference: 100,
  TestClassicBucketMerge_DisjointLayoutAcrossBuilds: 95,
  TestDistinctSpill_StampedShapesAnswer: 90,
  TestVectorMatchGuard_ReferenceRefusals: 90,
  TestSearchTraceLimitDrainPlacementAutoReadsNoMore: 75,
  TestDistinctSpill_StructuralTraceQLAcrossBuilds: 35,
  TestNativeHistogram_AnalyzerPostureAcrossBuilds: 35,
  TestSampleWindowsSkipTheAdaptiveAggregator: 30,
  TestClassicBucketRange_WindowFoldAtIssueScale: 25,
  TestClassicWindow_SeriesCeilingAt16Threads: 25,
  TestSpill_CanonicalSeriesKeyAcrossBuilds: 25,
  TestVectorJoinChain_JoinsOnLabels: 25,
  TestClassicBucketRange_PartialGroupsGuard: 20,
  TestClassicHistogramQuantileMemory: 20,
  TestDroppableSettings_RolledBackNodeAnswers: 20,
  TestMetadataSpill_TagValuesUnderCappedMemory: 20,
  TestNativeKernelCanary_AcrossBuilds: 20,
  TestThrottledUnwrapAnswersWithinTheCompatTimeout: 20,
};

// cancellationImages — the images of the `cancellationBuilds` table in the
// cancellation test's source, in table order. Each row opens with the image
// literal: `{"clickhouse/clickhouse-server:<tag>", ...}`.
export function cancellationImages(source) {
  const start = source.indexOf(`var ${CANCELLATION_TABLE} = []struct {`);
  if (start < 0) throw new Error(`${CANCELLATION_SOURCE}: no \`var ${CANCELLATION_TABLE}\` table`);
  const end = source.indexOf('\n}\n', start);
  if (end < 0) throw new Error(`${CANCELLATION_SOURCE}: \`${CANCELLATION_TABLE}\` table is not closed`);
  const body = source.slice(source.indexOf('}{', start), end);
  const images = [...body.matchAll(/^\s*\{"([^"]+)"/gm)].map((m) => m[1]);
  if (images.length === 0) throw new Error(`${CANCELLATION_SOURCE}: \`${CANCELLATION_TABLE}\` lists no builds`);
  return images;
}

const imageLiteral = /"(clickhouse\/clickhouse-server:[^"]+)"/g;

// declarations — the source text of every package-level declaration across
// sources, comment lines dropped, by declared name. A parenthesised group
// declares each name its lines open with; methods that share a name share an
// entry.
export function declarations(sources) {
  const texts = new Map();
  for (const source of sources) {
    const code = source
      .split('\n')
      .filter((line) => !line.trimStart().startsWith('//'))
      .join('\n');
    for (const text of code.split(/^(?=(?:func|var|const|type)\b)/m)) {
      const single = text.match(/^(?:func(?: \([^)]*\))?|var|const|type) (\w+)/);
      const names = single ? [single[1]] : [...text.matchAll(/^\t(\w+)/gm)].map((m) => m[1]);
      for (const name of names) texts.set(name, (texts.get(name) ?? '') + text);
    }
  }
  return texts;
}

// testImages — the ClickHouse images named by test's declaration or by any
// package-level declaration it reaches, sorted.
export function testImages(test, texts) {
  const reached = new Set([test]);
  const images = new Set();
  for (const name of reached) {
    const text = texts.get(name) ?? '';
    for (const m of text.matchAll(imageLiteral)) images.add(m[1]);
    for (const m of text.matchAll(/\w+/g)) if (texts.has(m[0])) reached.add(m[0]);
  }
  return [...images].sort();
}

// topLevelTests — every `func TestX(t *testing.T)` across the package's
// sources, sorted.
export function topLevelTests(sources) {
  const names = new Set();
  for (const source of sources) {
    for (const m of source.matchAll(/^func (Test\w*)\(t \*testing\.T\)/gm)) names.add(m[1]);
  }
  return [...names].sort();
}

// imageTag — the tag of an image reference: what follows its last `:`.
export function imageTag(image) {
  return image.slice(image.lastIndexOf(':') + 1);
}

const regexMeta = /[.*+?^${}()|[\]\\]/g;

// exactNamePattern — a `go test -run`/`-skip` pattern that matches exactly the
// test named by `path`. go test splits both the pattern and the test name on
// `/`, so a subtest name that itself contains `/` (an image reference) spans
// several levels; each level is anchored on its own.
export function exactNamePattern(path) {
  return path
    .split('/')
    .map((level) => `^${level.replace(regexMeta, '\\$&')}$`)
    .join('/');
}

export function cancellationShardId(image) {
  return `${CANCELLATION_PREFIX}-${imageTag(image)}`;
}

// plannedSeconds — the seconds planned for the test, or subtest, at `path`.
export function plannedSeconds(path, recorded = RECORDED_SECONDS) {
  return recorded[path.split('/')[0]] ?? DEFAULT_SECONDS;
}

// pack — tests in the fewest groups that each plan at most SHARD_SECONDS,
// longest test first into the lightest group. The same tests always make the
// same groups. A test that plans more than a whole group is an error.
export function pack(tests, recorded = RECORDED_SECONDS) {
  const seconds = (name) => plannedSeconds(name, recorded);
  const ordered = [...tests].sort((x, y) => seconds(y) - seconds(x) || (x < y ? -1 : 1));
  if (ordered.length > 0 && seconds(ordered[0]) > SHARD_SECONDS) {
    throw new Error(
      `${ordered[0]} plans ${seconds(ordered[0])} s, more than a shard's ${SHARD_SECONDS} s; split it into several tests`,
    );
  }
  const total = ordered.reduce((sum, name) => sum + seconds(name), 0);
  for (let count = Math.max(1, Math.ceil(total / SHARD_SECONDS)); ; count++) {
    const groups = Array.from({ length: count }, () => ({ seconds: 0, tests: [] }));
    for (const name of ordered) {
      const lightest = groups.reduce((least, group) => (group.seconds < least.seconds ? group : least));
      lightest.seconds += seconds(name);
      lightest.tests.push(name);
    }
    if (groups.every((group) => group.seconds <= SHARD_SECONDS)) return groups.map((group) => group.tests);
  }
}

// namesPattern — a `go test -run`/`-skip` pattern matching exactly the
// top-level tests `names`, with every subtest.
export function namesPattern(names) {
  return `^(${names.join('|')})$`;
}

// shards — every shard of the package: its id and check name, its `-run` and
// `-skip` patterns, the tests that must report a pass, and the images it
// boots. The cancellation shards come first, then the packed ones. `tests-1`
// also owns the cancellation test itself, whose builds it skips.
export function shards({ cancellation, tests, images }, recorded = RECORDED_SECONDS) {
  if (!tests.includes(CANCELLATION_TEST)) {
    throw new Error(`${PACKAGE_DIR} has no ${CANCELLATION_TEST}; the shard table is stale`);
  }
  const stale = Object.keys(recorded).filter((name) => !tests.includes(name));
  if (stale.length > 0) throw new Error(`${PACKAGE_DIR} has no ${stale.join(', ')}; RECORDED_SECONDS is stale`);

  const builds = cancellation.map((image) => {
    const path = `${CANCELLATION_TEST}/${image}`;
    return {
      id: cancellationShardId(image),
      name: `${CANCELLATION_PREFIX} ${imageTag(image)}`,
      run: exactNamePattern(path),
      skip: '',
      expect: [path],
      images: [image],
    };
  });
  const [first, ...others] = pack(tests.filter((name) => name !== CANCELLATION_TEST), recorded);
  const packed = [
    {
      run: '',
      skip: [...builds.map((build) => build.run), ...others.map(namesPattern)].join('|'),
      expect: [...first, CANCELLATION_TEST],
      images: first,
    },
    ...others.map((names) => ({ run: namesPattern(names), skip: '', expect: names, images: names })),
  ].map((shard, i) => ({
    id: `${TESTS_PREFIX}-${i + 1}`,
    name: `${TESTS_PREFIX} ${i + 1}`,
    ...shard,
    images: [...new Set(shard.images.flatMap((name) => images[name]))],
  }));
  return [...builds, ...packed];
}

// plan — the shard matrix.
export function plan(pkg, recorded = RECORDED_SECONDS) {
  return { include: shards(pkg, recorded).map(({ id, name }) => ({ id, name })) };
}

// selection — what one shard runs. `all` names no image: it boots every pinned
// one.
export function selection(shard, pkg, recorded = RECORDED_SECONDS) {
  if (shard === SHARD_ALL) return { run: '', skip: '', expect: pkg.tests };
  const planned = shards(pkg, recorded);
  const found = planned.find((candidate) => candidate.id === shard);
  if (found === undefined) {
    const known = [SHARD_ALL, ...planned.map((candidate) => candidate.id)];
    throw new Error(`unknown shard ${JSON.stringify(shard)}; known: ${known.join(', ')}`);
  }
  return found;
}

// shardImages — the images a selection boots, out of every pinned image, in
// pinned order.
export function shardImages(sel, pinned) {
  if (sel.images === undefined) return pinned;
  for (const image of sel.images) {
    if (!pinned.includes(image)) {
      throw new Error(`${image} is not among the pinned images; add it to just/common.just`);
    }
  }
  return pinned.filter((image) => sel.images.includes(image));
}

// selectionArgs — the go test flags that apply a selection. go test reads its
// flags after the package list too, so they are appended to the command.
export function selectionArgs({ run, skip }) {
  const args = ['-json'];
  if (run !== '') args.push(`-run=${run}`);
  if (skip !== '') args.push(`-skip=${skip}`);
  return args;
}

// verdict — the problems a shard's go test events show: a test that failed,
// and a test the shard owns that never reported a pass.
export function verdict(events, expect) {
  const passed = new Set();
  const failed = new Set();
  for (const event of events) {
    if (event.Test === undefined) continue;
    if (event.Action === 'pass') passed.add(event.Test);
    if (event.Action === 'fail') failed.add(event.Test);
  }
  const problems = [...failed].sort().map((test) => `${test} failed`);
  for (const test of expect) {
    if (!passed.has(test) && !failed.has(test)) problems.push(`${test} did not run`);
  }
  return problems;
}

// testSeconds — the wall-clock seconds each test of a shard's go test events
// took, from its start to its result. go test's own `Elapsed` leaves out a
// test's parallel subtests.
export function testSeconds(events) {
  const started = new Map();
  const seconds = new Map();
  for (const event of events) {
    if (event.Test === undefined) continue;
    const at = Date.parse(event.Time) / 1000;
    if (event.Action === 'run') started.set(event.Test, at);
    if (event.Action === 'pass' || event.Action === 'fail') seconds.set(event.Test, at - started.get(event.Test));
  }
  return seconds;
}

// overruns — the problems of the owned tests that took more than MAX_OVERRUN
// times their planned seconds.
export function overruns(seconds, expect, recorded = RECORDED_SECONDS) {
  return expect
    .filter((test) => seconds.get(test) > MAX_OVERRUN * plannedSeconds(test, recorded))
    .map(
      (test) =>
        `${test} took ${Math.round(seconds.get(test))} s, more than ${MAX_OVERRUN} times the ` +
        `${plannedSeconds(test, recorded)} s planned for it; make it faster, or record its seconds in RECORDED_SECONDS`,
    );
}

// aggregate — the problems in the shard jobs' results.
export function aggregate({ changes, docsOnly, setup, shards }) {
  return needsProblems({
    changes,
    docsOnly,
    producers: [
      ['ch-server-safety-setup', setup],
      ['ch-server-safety-shard', shards],
    ],
  });
}

// builtUnderIntegration — whether a Go source compiles into the package under
// `-tags=integration`: it has no build constraint, or exactly that one.
export function builtUnderIntegration(source) {
  const constraint = source.match(/^\/\/go:build (.+)$/m);
  return constraint === null || constraint[1].trim() === 'integration';
}

// readPackage — the cancellation builds, the top-level tests and each one's
// images, of the package as `-tags=integration` compiles it.
export function readPackage(root) {
  const dir = join(root, PACKAGE_DIR);
  const sources = readdirSync(dir)
    .filter((file) => file.endsWith('_test.go'))
    .map((file) => readFileSync(join(dir, file), 'utf8'))
    .filter(builtUnderIntegration);
  const tests = topLevelTests(sources);
  const texts = declarations(sources);
  return {
    cancellation: cancellationImages(readFileSync(join(root, CANCELLATION_SOURCE), 'utf8')),
    tests,
    images: Object.fromEntries(tests.map((name) => [name, testImages(name, texts)])),
  };
}

function waitFor(child) {
  return new Promise((resolve) => {
    child.on('error', () => resolve(1));
    child.on('close', (code) => resolve(code ?? 1));
  });
}

async function runShard(shard, command) {
  const sel = selection(shard, readPackage(process.cwd()));
  const [cmd, ...args] = [...command, ...selectionArgs(sel)];
  log(`${cmd} ${args.join(' ')}`);
  const child = spawn(cmd, args, { stdio: ['ignore', 'pipe', 'inherit'] });
  const events = [];
  for await (const line of createInterface({ input: child.stdout })) {
    let event;
    try {
      event = JSON.parse(line);
    } catch {
      process.stdout.write(`${line}\n`);
      continue;
    }
    events.push(event);
    if (typeof event.Output === 'string') process.stdout.write(event.Output);
  }
  const status = await waitFor(child);

  const seconds = testSeconds(events);
  for (const test of sel.expect) {
    if (seconds.has(test)) log(`${test}: ${Math.round(seconds.get(test))} s, planned ${plannedSeconds(test)} s`);
  }
  const problems = verdict(events, sel.expect);
  // `all` is the local run of the package: no shard's plan rests on its times.
  if (shard !== SHARD_ALL) problems.push(...overruns(seconds, sel.expect));
  for (const problem of problems) error(`ch-server-safety shard ${shard}: ${problem}`);
  if (status !== 0 && problems.length === 0) error(`ch-server-safety shard ${shard}: go test exited ${status}`);
  if (status !== 0 || problems.length > 0) return 1;
  notice(`ch-server-safety shard ${shard}: ${sel.expect.length} owned test(s) passed`);
  return 0;
}

async function main(argv) {
  const [command, ...rest] = argv;
  if (command === 'plan') {
    const matrix = plan(readPackage(process.cwd()));
    setOutput('matrix', JSON.stringify(matrix));
    return 0;
  }
  if (command === 'images') {
    // stdout is the image list the recipe reads, so errors go to stderr.
    const [shard, ...pinned] = rest;
    if (shard === undefined || pinned.length === 0) {
      errorStderr('usage: ch-server-safety-shards.mjs images <shard> <image>...');
      return 1;
    }
    log(shardImages(selection(shard, readPackage(process.cwd())), pinned).join(' '));
    return 0;
  }
  if (command === 'dump') {
    log(JSON.stringify(plan(readPackage(process.cwd())).include));
    return 0;
  }
  if (command === 'go') {
    const shard = process.env.CH_SERVER_SAFETY_SHARD;
    if (!shard || rest[0] !== 'test') {
      error('usage: CH_SERVER_SAFETY_SHARD=<shard> ch-server-safety-shards.mjs go test <args>...');
      return 1;
    }
    return runShard(shard, argv);
  }
  if (command === 'aggregate') {
    const problems = aggregate({
      changes: process.env.CHANGES_RESULT,
      docsOnly: process.env.DOCS_ONLY,
      setup: process.env.SETUP_RESULT,
      shards: process.env.SHARDS_RESULT,
    });
    for (const problem of problems) error(problem);
    if (problems.length > 0) return 1;
    log('every ch-server-safety shard succeeded.');
    return 0;
  }
  error('usage: ch-server-safety-shards.mjs plan | dump | images <shard> <image>... | go test <args>... | aggregate');
  return 1;
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    process.exit(await main(process.argv.slice(2)));
  } catch (err) {
    errorStderr(err.message);
    process.exit(1);
  }
}
