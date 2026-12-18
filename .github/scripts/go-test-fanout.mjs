// go-test-fanout.mjs — runs one `go test` invocation, with every package named
// in FANOUT split across its FANOUT[pkg].processes concurrent test processes.
//
// Usage (the arguments after the script ARE the `go test` command it runs):
//
//   node .github/scripts/go-test-fanout.mjs go test -timeout 10m -tags chdb -count=1 ./internal/api/... ./internal/chsql/...
//
// The script resolves the package patterns with `go list` under the same build
// tags, enumerates each FANOUT package's top-level tests with
// `go test -json -list`, and partitions them into FANOUT[pkg].processes `-run`
// selectors balanced by measured cost (partitionByCost). It then runs,
// concurrently:
//
//   - one `go test <flags> <every other package>` process; and
//   - one `go test <flags> -json -run <selector> <pkg>` process per partition.
//
// Every partition is non-empty, and every listed test lands in exactly one
// partition, so the union of the processes runs the same tests the plain
// invocation would. Each partition runs with `-json`, and it fails unless
// every test its selector names passed and no other test ran
// (assertExecuted). Each process keeps the invocation's own `-timeout`.
//
// A chDB-tagged test binary executes every query through one process-wide
// libchdb session, one query at a time, so a package whose chDB tests are
// numerous gets no parallelism from `t.Parallel` or from the runner's cores
// unless its tests are spread over several processes.
//
// Each process's output is buffered and printed whole, in a group titled with
// its exit code and wall-clock seconds, the moment that process exits, so a
// goroutine dump from one process is never interleaved with another's output
// and a finished process's diagnostics are already in the log if the step is
// cancelled later. A partition's `-json`
// events are printed as their plain `go test` output text.
//
// Env: none.
//
// Exit: 0 when every process passed; 1 on a failed process, a failed listing,
// or an argv this script cannot run faithfully.
//
// node: builtins only — no npm deps, no setup-node needed.

import process from 'node:process';
import { spawnSync } from 'node:child_process';
import { error, group, log, notice, warning } from './lib/gh.mjs';
import { runLegBuffered } from './lib/spawn-tagged.mjs';
import { placeLongestFirst } from './lib/longest-first.mjs';
import { assertExecuted, parseTestInventory, selectorRuns, selectorTests, testKey } from './lib/coverage-partition.mjs';

/**
 * Import path → how that package's tests are split. Every entry is a package
 * whose own chDB suite runs serially inside one libchdb session, so a
 * process's wall-clock is the sum of its tests' own times.
 *
 * - processes: how many concurrent `go test` processes run the package.
 * - testSeconds: every test whose measured time reaches
 *   MEASURED_TEST_FLOOR_SECONDS, at that time.
 * - unlistedSeconds: the measured time of all the package's other tests
 *   together, which partitionByCost spreads evenly over them.
 *
 * Every time is a test's mean `--- PASS` elapsed over those of the `probe`
 * jobs 154890222946, 155098363033, 155098594157 and 154911633199 it passed
 * in. Those jobs split internal/api/prom four ways by name hash, which put
 * its three tie-order histogram tests (743s together) on two processes; those
 * two ran into go test's 15-minute alarm in three of the four jobs.
 *
 * The three packages measure 3120s (internal/api/prom, 340s of it one test),
 * 1013s (internal/api/tempo, 236s) and 922s (internal/chsql, 328s). The
 * `probe` runner's vCPUs hold one process each: PARTITION_PROCESSES of them
 * split these packages, and the split below is the one whose slowest process
 * plans the least: 9, 3 and 3 processes plan at most 347s, 338s and 328s.
 *
 * Measured per-process seconds, internal/api/prom / internal/api/tempo /
 * internal/chsql:
 *
 * - four-way name hash, 4/4/2 processes on ubicloud-standard-8 (the jobs
 *   above): 621-900 / 173-470 / 251-673, the 900s ones killed by the alarm.
 * - this cost split, 8/4/2 processes on ubicloud-standard-8 (jobs
 *   155121765171, 155122515973, 155122866244): 560-794 / 322-491 / 545-784.
 *   The processes ended within about 100s of each other, so the 15 of them
 *   were bound by the runner's eight vCPUs rather than by their plans.
 * - this cost split, 9/3/3 processes on ubicloud-standard-16 (jobs
 *   155139825670, 155148976193, 155149063598, 155149109294):
 *   293-425 / 260-307 / 215-379, the slowest under half the 15-minute alarm.
 */
export const FANOUT = {
  'github.com/tsouza/cerberus/internal/api/prom': {
    processes: 9,
    unlistedSeconds: 465,
    testSeconds: {
      TestTopKTieOrderHistogramQuantileRangeMatchesReference_ChDB: 340,
      TestTopKTieOrderHistogramQuantileRangeNativeMatchesReference_ChDB: 203,
      TestTopKTieOrderHistogramQuantileInstantMatchesReference_ChDB: 200,
      TestVectorMatchingParity_ChDB: 162,
      TestQuery_RegexName_NativeHistogramSharingAFloatName_ChDB: 126,
      TestMetadataMatch_AbsentMetricTable_ChDB: 118,
      TestQuery_RegexName_NativeHistogram_ChDB: 109,
      TestMetricNameSpelling_RegexSelectorsAnswerTheirNamesUnion_ChDB: 106,
      TestForwardedHistogramSetOpWrappersParity_ChDB: 101,
      TestResultOrder_MatchesPrometheus_ChDB: 94,
      TestQueryRange_MixedOrSubqueryFoldFamily_DuplicateLabelset_ChDB: 93,
      TestParameterAnnotationsMatchReference_ChDB: 62,
      TestProvisionedSchema_TimestampTypes_PromQL_ChDB: 60,
      TestHistogramSetOpBesideHistogramSeriesParity_ChDB: 57,
      TestQuery_RegexName_NativeHistogramReadThroughOffsetOrAt_ChDB: 53,
      TestMetricNameSpelling_AdvertisedNamesSelectTheirSeries_ChDB: 51,
      TestQueryRange_HistOrSubqueryFoldFamily_DuplicateLabelset_ChDB: 51,
      TestSeriesIdentityParity_ChDB: 45,
      TestTrimOperatorsMatchReference_ChDB: 41,
      TestHistogramSetOpUnderScalarBinopParity_ChDB: 40,
      TestTrimInfosMatchReference_ChDB: 37,
      TestHistogramSetOpBesideFloatSeriesParity_ChDB: 32,
      TestQuery_RegexName_AbsentGaugeTable_ChDB: 31,
      TestQuery_RegexSelectorOverAbsentExpHistogramTable_ChDB: 31,
      TestTopKTieOrderRangeMatchesReference_ChDB: 30,
      TestForwardedHistogramSetOpUnderFloatFunctionParity_ChDB: 25,
      TestQuery_RegexName_NativeHistogramNameDropCollision_ChDB: 25,
      TestQuery_CallSubqueryNameDropping_DistinctLabelsets_ChDB: 23,
      TestMetadataEndpoints_RegexNameForms_ChDB: 22,
      TestQueryRange_MixedOrSubquerySelectFamily_DuplicateLabelset_ChDB: 22,
      TestTopKTieOrderRangeNativeMatchesReference_ChDB: 22,
      TestProvisionedSchema_PromQL_ChDB: 21,
      TestQuery_MixedOrSubqueryFoldFamily_DistinctLabelsets_ChDB: 21,
      TestMetricNameSpelling_EqualitySelectsOnlyWhatTheWireNames_ChDB: 20,
      TestNativeQuantileFractionPositiveScale_ExactReference_ChDB: 20,
      TestQueryRange_ExpHistogramWindowSampleBound_RejectedAt422_ChDB: 19,
      TestTopKSeriesKeyMatchesTiedOrder_ChDB: 19,
      TestTrimBucketCountsAreExact_ChDB: 19,
      TestHistogramDivergentMapKeyOrder_ChDB: 18,
      TestQueryRange_LabelRewritePhysicalColumns_ChDB: 18,
      TestTrimInfosOverMixedOperands_ChDB: 18,
      TestQuery_CallSubqueryNameDropping_DuplicateLabelset_ChDB: 17,
      TestQuery_MixedOrSubqueryFoldFamily_DuplicateLabelset_ChDB: 17,
      TestQuery_InfoOverRegexSelectorsAnswers_ChDB: 16,
    },
  },
  'github.com/tsouza/cerberus/internal/api/tempo': {
    processes: 3,
    unlistedSeconds: 221,
    testSeconds: {
      TestCapChainsAnswerTempo_ChDB: 236,
      TestDistinctNestedSetFilterChainAnswersTempo_ChDB: 112,
      TestDistinctNameFilterChainAnswersTempo_ChDB: 64,
      TestSearchArithmeticChain_ChDB: 58,
      TestDistinctCapChainsAnswerTempo_ChDB: 55,
      TestDistinctUnscopedFilterChainAnswersTempo_ChDB: 49,
      TestNestedSetChainWalksWholeTrees_ChDB: 38,
      TestDistinctEventFilterChainAnswersTempo_ChDB: 37,
      TestSearch_SelectMaterializedAttribute_ChDB: 33,
      TestDistinctResourceFilterChainAnswersTempo_ChDB: 27,
      TestTallChainCostIsLinear: 27,
      TestLogicalChainsAnswerTempo_ChDB: 24,
      TestSearch_WindowDrainManyTraces_ChDB: 17,
      TestSearchArithmeticOperands_ChDB: 15,
    },
  },
  'github.com/tsouza/cerberus/internal/chsql': {
    processes: 3,
    unlistedSeconds: 106,
    testSeconds: {
      TestSpansetChainFoldMatchesRelational_ChDB: 328,
      TestNativeClassicHistogramLadder_DualEmitParity: 200,
      TestSpansetChainFoldSharedMarksCost_ChDB: 123,
      TestFusedSubqueryMatchesMaterialized_ChDB: 49,
      TestNestedSetChainCost_ChDB: 36,
      TestClassicBucketKernel_DifferentialAgainstPrometheus_ChDB: 35,
      TestCompactFormAnswersAsFullForm_ChDB: 23,
      TestEmitHistogramQuantileNative_ExhaustedWalkMatchesReferenceFallback: 22,
    },
  },
};

/**
 * A test measured at this many seconds or more has its own testSeconds
 * entry. Weighing the tests under it as an even share of unlistedSeconds,
 * then re-weighing each with its own measured time, puts every process of the
 * split above within 25s of its plan; a 20s floor left internal/api/prom
 * processes 46s apart from theirs.
 */
export const MEASURED_TEST_FLOOR_SECONDS = 15;

/**
 * How many partition processes FANOUT splits its packages into, together:
 * one per vCPU of the `probe` runner (ubicloud-standard-16) beside the one
 * process that runs every other package.
 */
export const PARTITION_PROCESSES = 15;

/**
 * Splits one FANOUT package's inventory into entry.processes partitions,
 * longest test first, each onto the partition with the least measured time
 * so far (lib/longest-first.mjs). A test without a testSeconds entry weighs
 * entry.unlistedSeconds shared evenly among all such tests. A testSeconds
 * entry the inventory does not list is an error, so a renamed or removed test
 * cannot leave its time behind. Each partition is
 * { index, count, selected, selectors, seconds }, the shape
 * lib/coverage-partition.mjs's selectorTests and assertExecuted read.
 */
export function partitionByCost(pkg, inventory, entry) {
  const count = entry.processes;
  if (!Number.isInteger(count) || count < 2) throw new Error(`${pkg}: processes must be an integer of at least 2`);
  if (inventory.length < count) throw new Error(`${pkg}: ${inventory.length} test(s) cannot fill ${count} processes`);
  const listed = new Set(inventory.map(({ name }) => name));
  const stale = Object.keys(entry.testSeconds).filter((name) => !listed.has(name));
  if (stale.length > 0) {
    throw new Error(`${pkg}: FANOUT measures ${stale.join(', ')}, which go test does not list under this invocation's -tags; `
      + 'remove or rename the entry if the test is gone');
  }
  const unlisted = inventory.filter(({ name }) => !Object.hasOwn(entry.testSeconds, name)).length;
  const items = inventory.map(({ name }) => ({
    key: name,
    seconds: Object.hasOwn(entry.testSeconds, name) ? entry.testSeconds[name] : entry.unlistedSeconds / unlisted,
  }));
  const seconds = new Array(count).fill(0);
  const binOf = placeLongestFirst(items, seconds);
  return seconds.map((planned, bin) => {
    const selected = inventory.filter(({ name }) => binOf.get(name) === bin);
    return {
      index: bin + 1,
      count,
      selected,
      seconds: planned,
      selectors: selectorRuns(selected.map(({ name }) => name).sort()),
    };
  });
}

/**
 * Flags the script refuses, by name without the leading dash or `test.`
 * prefix.
 *
 * - `run`, `list`, `json`: the script sets these — `-run` is the partition,
 *   `-list` / `-json` enumerate the inventory and verify execution.
 * - `skip`: the inventory lists every test regardless of `-skip`, so a skipped
 *   test would read as a partition test that never ran.
 * - `bench`, `fuzz`: they run benchmarks or a fuzz target the inventory does
 *   not describe.
 * - The output and profile flags: several processes would each write the same
 *   file, and the last one to exit would silently win.
 */
const REFUSED_FLAGS = [
  'run', 'list', 'json', 'skip', 'bench', 'fuzz',
  'o', 'outputdir', 'coverprofile', 'cpuprofile', 'memprofile', 'blockprofile', 'mutexprofile', 'trace',
];

/** Largest `go list` / `go test -json -list` output capture() accepts. */
const MAX_CAPTURE_BYTES = 64 * 1024 * 1024;

/** A flag's bare name: `--test.run=X` and `-run X` both give `run`. */
function flagName(arg) {
  return arg.split('=')[0].replace(/^--?/, '').replace(/^test\./, '');
}

/**
 * Splits `go test <flags...> <packages...>` into its parts. Packages are the
 * trailing `./`-relative patterns; everything between `test` and the first
 * package is a flag (or a flag's value).
 */
export function parseInvocation(argv) {
  if (argv.length < 3 || argv[1] !== 'test') {
    throw new Error(`expected \`go test [flags] <packages>\`, got ${JSON.stringify(argv)}`);
  }
  const rest = argv.slice(2);
  const first = rest.findIndex((a) => a.startsWith('./'));
  if (first < 0) throw new Error('the go test invocation names no ./-relative package');
  const flags = rest.slice(0, first);
  const packages = rest.slice(first);
  const stray = packages.find((a) => !a.startsWith('./'));
  if (stray !== undefined) throw new Error(`argument ${JSON.stringify(stray)} follows the package list`);
  for (const f of flags) {
    if (!f.startsWith('-')) continue;
    const name = flagName(f);
    if (REFUSED_FLAGS.includes(name)) throw new Error(`-${name} cannot be passed through the fan-out (${f})`);
  }
  return { go: argv[0], flags, packages };
}

/** The `-tags` flag (and its value) out of `flags`, for `go list`. */
export function tagArgs(flags) {
  const out = [];
  for (let i = 0; i < flags.length; i++) {
    if (!flags[i].startsWith('-') || flagName(flags[i]) !== 'tags') continue;
    out.push(flags[i]);
    if (!flags[i].includes('=')) out.push(flags[i + 1]);
  }
  return out;
}

/**
 * The processes one invocation fans out to. `importPaths` is the resolved
 * package list; `inventories` maps each FANOUT package present in it to its
 * parseTestInventory result.
 */
export function planCommands({ go, flags, importPaths, inventories, fanout = FANOUT }) {
  const split = importPaths.filter((p) => Object.hasOwn(fanout, p));
  const whole = importPaths.filter((p) => !Object.hasOwn(fanout, p));
  const commands = [];
  if (whole.length > 0) {
    commands.push({ name: `${whole.length} package(s)`, argv: [go, 'test', ...flags, ...whole], env: {} });
  }
  for (const pkg of split) {
    const inventory = inventories.get(pkg);
    if (!inventory) throw new Error(`no test inventory for ${pkg}`);
    for (const plan of partitionByCost(pkg, inventory, fanout[pkg])) {
      // A partition whose selector is past the argument budget runs as one
      // process per selector, each judged on the tests its selector names.
      plan.selectors.forEach((selector, part) => {
        const run = plan.selectors.length > 1 ? ` run ${part + 1}/${plan.selectors.length}` : '';
        commands.push({
          name: `${pkg} ${plan.index}/${plan.count}${run}`,
          argv: [go, 'test', ...flags, '-json', '-run', selector.pattern, pkg],
          env: {},
          pkg,
          plan: { selected: selectorTests(plan, selector) },
        });
      });
    }
  }
  return commands;
}

/**
 * Reads one partition's `go test -json` stream: the plain output text it
 * carries, the key of every top-level pass, repeats included, and each such
 * pass's name and elapsed seconds. Lines that are not JSON (a build failure's
 * stderr) pass through as text.
 */
export function readTestEvents(stream) {
  const text = [];
  const passed = [];
  const timings = [];
  for (const line of stream.split('\n')) {
    if (line === '') continue;
    let event;
    try {
      event = JSON.parse(line);
    } catch {
      text.push(line);
      continue;
    }
    if (typeof event.Output === 'string') text.push(event.Output.replace(/\n$/, ''));
    if (event.Action === 'pass' && event.Test && !event.Test.includes('/')) {
      passed.push(testKey({ package: event.Package, name: event.Test }));
      timings.push({ name: event.Test, seconds: event.Elapsed ?? 0 });
    }
  }
  return { text: text.join('\n'), passed, timings };
}

/**
 * A test without a testSeconds entry that runs this long is reported. Across
 * the four measured probe jobs one test's slowest run took at most 1.53 times
 * its fastest (TestMetadataScanBound_MetricNamesExplain_Repro, 3.8-5.8s), so
 * a test measured under MEASURED_TEST_FLOOR_SECONDS reaches twice it only
 * when the test itself has grown.
 */
export const UNMEASURED_REPORT_SECONDS = 2 * MEASURED_TEST_FLOOR_SECONDS;

/**
 * The tests of a passed partition that ran UNMEASURED_REPORT_SECONDS or more
 * without a testSeconds entry: partitionByCost weighed each as an even share
 * of unlistedSeconds, so they unbalance the partitions until FANOUT records
 * them.
 */
export function unmeasuredSlowTests(entry, timings) {
  return timings.filter(({ name, seconds }) => seconds >= UNMEASURED_REPORT_SECONDS && !Object.hasOwn(entry.testSeconds, name));
}

/**
 * One finished process's verdict and printable output. A partition fails
 * when go test did, and also when any test its selector names did not pass
 * or a test outside it ran — a `-run` that matched nothing exits 0.
 */
export function judge(command, code, out) {
  if (!command.plan) return { ok: code === 0, text: out };
  const { text, passed, timings } = readTestEvents(out);
  if (code !== 0) return { ok: false, text };
  try {
    assertExecuted(command.plan, passed);
  } catch (e) {
    return { ok: false, text: `${text}\n${e.message}` };
  }
  return { ok: true, text, timings };
}

function capture(argv) {
  const res = spawnSync(argv[0], argv.slice(1), { encoding: 'utf8', maxBuffer: MAX_CAPTURE_BYTES });
  if (res.status !== 0) {
    throw new Error(`${argv.join(' ')} failed (exit ${res.status}): ${res.stderr || res.stdout || res.error}`);
  }
  return res.stdout;
}

async function main() {
  let invocation;
  try {
    invocation = parseInvocation(process.argv.slice(2));
  } catch (e) {
    error(`go-test-fanout: ${e.message}`);
    process.exit(1);
  }
  const { go, flags, packages } = invocation;

  let commands;
  try {
    const importPaths = capture([go, 'list', ...tagArgs(flags), ...packages]).split('\n').filter(Boolean);
    const inventories = new Map();
    for (const pkg of importPaths.filter((p) => Object.hasOwn(FANOUT, p))) {
      // Listing compiles and links the package's test binary, so the
      // partition processes below start from a warm build cache instead of
      // each compiling the same binary at once.
      inventories.set(pkg, parseTestInventory(capture([go, 'test', ...flags, '-json', '-list', '.*', pkg])));
    }
    commands = planCommands({ go, flags, importPaths, inventories });
  } catch (e) {
    error(`go-test-fanout: ${e.message}`);
    process.exit(1);
  }

  notice(`go-test-fanout: ${commands.length} go test process(es)`);
  const started = Date.now();
  const results = await Promise.all(
    commands.map(async (command) => {
      const legStarted = Date.now();
      const { code, out } = await runLegBuffered(command);
      const seconds = Math.round((Date.now() - legStarted) / 1000);
      const verdict = judge(command, code, out);
      group(`${command.name} (exit ${code}, ${seconds}s${verdict.ok ? '' : ', FAILED'})`, () => log(verdict.text.trimEnd()));
      if (verdict.ok && command.pkg) {
        for (const { name, seconds: took } of unmeasuredSlowTests(FANOUT[command.pkg], verdict.timings)) {
          warning(`go-test-fanout: ${command.pkg} ${name} took ${Math.round(took)}s and has no FANOUT testSeconds entry; record it`);
        }
      }
      return verdict;
    }),
  );
  const elapsedSeconds = Math.round((Date.now() - started) / 1000);
  const failed = results.filter((r) => !r.ok);
  if (failed.length > 0) {
    error(`go-test-fanout: ${failed.length} of ${results.length} process(es) failed after ${elapsedSeconds}s`);
    // Let stdout drain: a failed process can have megabytes of diagnostics.
    process.exitCode = 1;
    return;
  }
  notice(`go-test-fanout: ${results.length} process(es) passed in ${elapsedSeconds}s`);
}

// Import-safe: the tests import the pure functions without running anything.
if (process.argv[1] && process.argv[1].endsWith('go-test-fanout.mjs')) {
  await main();
}
