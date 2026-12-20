// perf-nightly-measure-ref.mjs — point a perf-nightly leg at another ref's
// product code, measured by the dispatched branch's harness.
//
// A perf-nightly dispatch with `measure_ref` set measures the code of
// `measure_ref` with the dispatched branch's harness: this script switches the
// leg's checkout to that ref, then puts the branch's harness back over it —
// the package's non-test files (the sentinel definitions, the stand-in, the
// calibration and results code), the lane's own test files (LANE_TEST_FILES),
// and SHARED_FILES (the bound file and the test/spec helpers the harness
// imports). The ref's other test files in the package belong to other lanes,
// which a measure_ref leg does not run, so they are removed rather than kept
// against a harness they were not written for. Every ref is then measured by
// the same harness and the same lowering wiring; only the product code (the
// lowering, the emitter, the engine) is the ref's. It is how a new sentinel's
// bound is calibrated on the previous release's code (the bound is the
// release's measured cost) and how a sentinel is shown to fail on the build
// it exists to catch.
//
// The branch's harness has to compile against the ref's packages; a symbol
// the ref does not have fails the leg's build, loudly.
//
// Env contract:
//   MEASURE_REF   a tag, branch or full commit SHA. Empty: the leg measures
//                 the dispatched branch itself, and this script does nothing.
//
// Exit codes: 0 on success or when MEASURE_REF is empty; 1 when the ref
// cannot be fetched or checked out.

import { readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import process from 'node:process';
import { pathToFileURL } from 'node:url';
import { error, git, notice } from './lib/gh.mjs';
import { checkRef } from './lib/git-ref.mjs';

// HARNESS_DIR is the perf-nightly harness's package.
export const HARNESS_DIR = 'test/perf/nightly';

// LANE_TEST_FILES are the test files of HARNESS_DIR the perf-nightly lane
// runs: TestPerfNightlyRealCH and the package's TestMain.
export const LANE_TEST_FILES = ['realch_perfnightly_integration_test.go', 'testmain_test.go'];

// SHARED_FILES are the files outside HARNESS_DIR a measured ref takes from the
// branch: the bounds a gating leg compares with, and the test/spec helpers the
// harness imports.
export const SHARED_FILES = ['test/perf/nightly-baseline.json', 'test/spec/eval_window.go'];

// harnessFiles is the paths of HARNESS_DIR's entries a measured ref takes
// from the branch.
export function harnessFiles(entries) {
  return entries
    .filter((name) => name.endsWith('.go') && (!name.endsWith('_test.go') || LANE_TEST_FILES.includes(name)))
    .map((name) => `${HARNESS_DIR}/${name}`);
}

// measureRef switches the checkout to ref and puts the branch's harness back
// over it. The git and file-system calls are injectable for the test.
export function measureRef(
  ref,
  { runGit = git, readFile = readFileSync, writeFile = writeFileSync, listDir = readdirSync, removeFile = rmSync } = {},
) {
  if (ref === '') {
    return { switched: false };
  }
  checkRef(ref, 'MEASURE_REF');
  const kept = [...harnessFiles(listDir(HARNESS_DIR)), ...SHARED_FILES].map((path) => ({ path, body: readFile(path) }));
  const steps = [
    ['fetch', '--no-tags', '--depth=1', 'origin', ref],
    ['checkout', '--force', '--detach', 'FETCH_HEAD'],
  ];
  for (const args of steps) {
    const res = runGit(args);
    if (res.status !== 0) {
      throw new Error(`git ${args.join(' ')} failed: ${res.stderr.trim()}`);
    }
  }
  for (const name of listDir(HARNESS_DIR)) {
    if (name.endsWith('.go')) removeFile(`${HARNESS_DIR}/${name}`);
  }
  for (const { path, body } of kept) {
    writeFile(path, body);
  }
  const head = runGit(['rev-parse', 'HEAD']);
  return { switched: true, sha: head.stdout.trim(), files: kept.map(({ path }) => path) };
}

function main() {
  const ref = (process.env.MEASURE_REF ?? '').trim();
  try {
    const result = measureRef(ref);
    if (!result.switched) {
      notice('perf-nightly measures the dispatched branch (no measure_ref).');
      return;
    }
    notice(`perf-nightly measures ${ref} (${result.sha}) with the dispatched branch's harness: ${result.files.join(', ')}.`);
  } catch (err) {
    error(err.message);
    process.exit(1);
  }
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) {
  main();
}
