// ch-server-safety-shards.mjs — plan, run and aggregate the shards of the
// `ch-server-safety` lane (strict-scan.yml, lane `chdb.ch-server-safety`).
//
// test/chserver runs every CPU-bound cancellation build one after another in
// TestCancellation_CPUBoundEmittedShapesAcrossBuilds, behind the
// condition-cache and fleet tests. The lane splits that work across parallel
// jobs without editing the package: each build of the test's
// `cancellationBuilds` table is its own shard, selected with `go test -run`;
// each family of FAMILY_SHARDS (the top-level tests sharing a name prefix) is
// its own shard, selected the same way; and one `rest` shard runs everything
// else, selected as the complement with `go test -skip`. A test, build or
// shape the shard table does not name therefore always lands in `rest`; no
// selection can drop it.
//
// Subcommands:
//
//   plan
//     Writes the shard matrix (`{"include": [{id, name, kind}, ...]}`) to the
//     step output `matrix`, derived from the cancellation test's source.
//
//   images <shard> <image>...
//     Prints the images the shard boots, out of <image>..., every image the
//     package pins (the recipe passes them from just/common.just): a
//     cancellation shard's own build; for a family shard, the images the
//     sources defining its tests name, directly or through a single-line
//     image constant; for `rest`, the images the package's sources name
//     outside the cancellation table; every image for `all`.
//
//   go test <args>...
//     Runs that go test command with the selection of the shard named by
//     CH_SERVER_SAFETY_SHARD appended (`-json`, `-run`, `-skip`) and prints the
//     test output. The run fails when go test fails or when any test the shard
//     owns did not report a pass, so a selection that matches nothing cannot
//     pass as an empty run. The shards of `plan` together run the whole
//     command; `all` runs it unselected.
//
//   <shard> is `all` (the whole package), `rest`, or a cancellation or family
//   shard id from `plan`.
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
export const SHARD_REST = 'rest';
export const KIND_REST = 'rest';
export const KIND_CANCELLATION = 'cancellation';
export const KIND_FAMILY = 'family';
const CANCELLATION_PREFIX = `${KIND_CANCELLATION}-`;

// FAMILY_SHARDS — families of top-level tests that run in a shard of their
// own instead of in `rest`: every top-level test whose name starts with the
// family's prefix. No prefix is a prefix of another, so no test runs in two
// shards. The classic-histogram tests seed tens of millions to hundreds of
// millions of bucket entries per build: the window-stage outcome tests
// (TestClassicWindow_*) and the merge and range tests (TestClassicBucket*,
// including the range quantile past the cap) each take several minutes on the
// CI runner, and in one shard they approach the recipe's 1,200 s timeout.
// TestDistinctSpill_WithheldShapesAnswer drives seven statements over 1M
// unique 256-byte values, each measured several times, and takes four to six
// minutes there. TestDistinctSpill_StampedShapesAnswer seeds 1M unique
// 256-byte values and runs two statements eight times each, about 160 s on a
// developer host. The condition-cache tests (TestConditionCache*) repeat their
// shapes on every ClickHouse build of their table, and with them `rest` runs
// past the recipe's timeout. The native-kernel quantile tests
// (TestNativeKernelQuantile_*) run the PromQL fixture corpus down two paths on
// each build, about three minutes on a developer host.
export const FAMILY_SHARDS = [
  { id: 'classic-histogram', prefix: 'TestClassicBucket' },
  { id: 'classic-histogram-window', prefix: 'TestClassicWindow' },
  { id: 'condition-cache', prefix: 'TestConditionCache' },
  { id: 'distinct-spill-harm', prefix: 'TestDistinctSpill_WithheldShapesAnswer' },
  { id: 'distinct-spill-stamped', prefix: 'TestDistinctSpill_StampedShapesAnswer' },
  { id: 'native-kernel-quantile', prefix: 'TestNativeKernelQuantile' },
];

// cancellationImages — the images of the `cancellationBuilds` table in the
// cancellation test's source, in table order. Each row opens with the image
// literal: `{"clickhouse/clickhouse-server:<tag>", ...}`.
export function cancellationImages(source) {
  const [start, end] = cancellationTableSpan(source);
  const body = source.slice(source.indexOf('}{', start), end);
  const images = [...body.matchAll(/^\s*\{"([^"]+)"/gm)].map((m) => m[1]);
  if (images.length === 0) throw new Error(`${CANCELLATION_SOURCE}: \`${CANCELLATION_TABLE}\` lists no builds`);
  return images;
}

// cancellationTableSpan — the [start, end) offsets of the `cancellationBuilds`
// table in the cancellation test's source.
function cancellationTableSpan(source) {
  const start = source.indexOf(`var ${CANCELLATION_TABLE} = []struct {`);
  if (start < 0) throw new Error(`${CANCELLATION_SOURCE}: no \`var ${CANCELLATION_TABLE}\` table`);
  const end = source.indexOf('\n}\n', start);
  if (end < 0) throw new Error(`${CANCELLATION_SOURCE}: \`${CANCELLATION_TABLE}\` table is not closed`);
  return [start, end];
}

const imageLiteral = /"(clickhouse\/clickhouse-server:[^"]+)"/g;

// namedImages — the ClickHouse image literals a source names in code, in
// order of first appearance. Comment lines are not code and name nothing.
export function namedImages(source) {
  const images = new Set();
  for (const line of source.split('\n')) {
    if (line.trimStart().startsWith('//')) continue;
    for (const m of line.matchAll(imageLiteral)) images.add(m[1]);
  }
  return [...images];
}

// restImages — the images the `rest` shard boots: every image the package's
// sources name outside the cancellation table, whose builds the cancellation
// shards own. `cancellationSource` is the one of `sources` holding the table.
export function restImages(sources, cancellationSource) {
  const images = new Set();
  for (const source of sources) {
    let code = source;
    if (source === cancellationSource) {
      const [start, end] = cancellationTableSpan(source);
      code = source.slice(0, start) + source.slice(end);
    }
    for (const image of namedImages(code)) images.add(image);
  }
  if (images.size === 0) throw new Error(`${PACKAGE_DIR}: no image outside \`${CANCELLATION_TABLE}\`; rest would boot none`);
  return [...images];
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
  return `${CANCELLATION_PREFIX}${imageTag(image)}`;
}

// plan — the shard matrix: one shard per cancellation build, one per family
// of FAMILY_SHARDS, then `rest`.
export function plan(images) {
  const include = images.map((image) => ({
    id: cancellationShardId(image),
    name: `${KIND_CANCELLATION} ${imageTag(image)}`,
    kind: KIND_CANCELLATION,
  }));
  for (const family of FAMILY_SHARDS) include.push({ id: family.id, name: family.id, kind: KIND_FAMILY });
  include.push({ id: SHARD_REST, name: SHARD_REST, kind: KIND_REST });
  return { include };
}

// familyTests — the top-level tests of `tests` in family, in order.
export function familyTests(family, tests) {
  return tests.filter((name) => name.startsWith(family.prefix));
}

// familyPattern — the `go test -run`/`-skip` pattern selecting family's
// top-level tests (and with them every subtest).
export function familyPattern(family) {
  return `^${family.prefix.replace(regexMeta, '\\$&')}`;
}

// selection — what one shard runs: its `-run` and `-skip` patterns, the tests
// that must report a pass, and the images it boots (none named for `all`,
// which boots every pinned image).
export function selection(shard, { cancellation, tests, rest, families }) {
  if (!tests.includes(CANCELLATION_TEST)) {
    throw new Error(`${PACKAGE_DIR} has no ${CANCELLATION_TEST}; the shard table is stale`);
  }
  const buildTest = (image) => `${CANCELLATION_TEST}/${image}`;
  const owned = new Map(FAMILY_SHARDS.map((family) => [family.id, familyTests(family, tests)]));
  for (const [id, names] of owned) {
    if (names.length === 0) throw new Error(`${PACKAGE_DIR} has no test of family ${id}; FAMILY_SHARDS is stale`);
  }
  if (shard === SHARD_ALL) return { run: '', skip: '', expect: tests };
  if (shard === SHARD_REST) {
    const inFamily = new Set([...owned.values()].flat());
    return {
      run: '',
      skip: [
        ...cancellation.map((image) => exactNamePattern(buildTest(image))),
        ...FAMILY_SHARDS.map(familyPattern),
      ].join('|'),
      expect: tests.filter((name) => !inFamily.has(name)),
      images: rest,
    };
  }
  const family = FAMILY_SHARDS.find((candidate) => candidate.id === shard);
  if (family !== undefined) {
    return { run: familyPattern(family), skip: '', expect: owned.get(family.id), images: families[family.id] };
  }
  const image = cancellation.find((candidate) => cancellationShardId(candidate) === shard);
  if (image === undefined) {
    const known = [SHARD_ALL, SHARD_REST, ...FAMILY_SHARDS.map((f) => f.id), ...cancellation.map(cancellationShardId)];
    throw new Error(`unknown shard ${JSON.stringify(shard)}; known: ${known.join(', ')}`);
  }
  return { run: exactNamePattern(buildTest(image)), skip: '', expect: [buildTest(image)], images: [image] };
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

// imageConstants — every single-line Go constant across sources whose value
// is an image literal, `const name = "clickhouse/clickhouse-server:<tag>"`,
// by name.
export function imageConstants(sources) {
  const constants = new Map();
  for (const source of sources) {
    for (const m of source.matchAll(/^const\s+(\w+)\s*=\s*"(clickhouse\/clickhouse-server:[^"]+)"/gm)) {
      constants.set(m[1], m[2]);
    }
  }
  return constants;
}

// familyImages — for each family of FAMILY_SHARDS, the images the sources
// that define one of its tests name, as a literal or through a single-line
// image constant (imageConstants) any source of the package defines. It
// resolves no other indirection, so a family boots only images named one of
// those two ways. A family whose tests name no image at all is an error.
export function familyImages(sources) {
  const constants = imageConstants(sources);
  const images = {};
  for (const family of FAMILY_SHARDS) {
    const named = new Set();
    let defined = false;
    for (const source of sources) {
      if (familyTests(family, topLevelTests([source])).length === 0) continue;
      defined = true;
      for (const image of namedImages(source)) named.add(image);
      const code = source
        .split('\n')
        .filter((line) => !line.trimStart().startsWith('//'))
        .join('\n');
      for (const [name, image] of constants) {
        if (new RegExp(`\\b${name}\\b`).test(code)) named.add(image);
      }
    }
    if (defined && named.size === 0) {
      throw new Error(`${PACKAGE_DIR}: family ${family.id} names no image; its shard would pull none`);
    }
    images[family.id] = [...named];
  }
  return images;
}

// readPackage — the cancellation builds, the top-level tests, the images of
// the `rest` shard and of each family shard, of the package as
// `-tags=integration` compiles it.
export function readPackage(root) {
  const dir = join(root, PACKAGE_DIR);
  const sources = readdirSync(dir)
    .filter((file) => file.endsWith('_test.go'))
    .map((file) => readFileSync(join(dir, file), 'utf8'))
    .filter(builtUnderIntegration);
  const cancellationSource = readFileSync(join(root, CANCELLATION_SOURCE), 'utf8');
  return {
    cancellation: cancellationImages(cancellationSource),
    tests: topLevelTests(sources),
    rest: restImages(sources, cancellationSource),
    families: familyImages(sources),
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

  const problems = verdict(events, sel.expect);
  for (const problem of problems) error(`ch-server-safety shard ${shard}: ${problem}`);
  if (status !== 0 && problems.length === 0) error(`ch-server-safety shard ${shard}: go test exited ${status}`);
  if (status !== 0 || problems.length > 0) return 1;
  notice(`ch-server-safety shard ${shard}: ${sel.expect.length} owned test(s) passed`);
  return 0;
}

async function main(argv) {
  const [command, ...rest] = argv;
  if (command === 'plan') {
    const matrix = plan(readPackage(process.cwd()).cancellation);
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
    log(JSON.stringify(plan(readPackage(process.cwd()).cancellation).include));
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
