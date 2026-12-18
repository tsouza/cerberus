// perf-nightly-measure-ref.mjs — point a perf-nightly leg at another ref's
// product code, keeping the dispatched branch's sentinel definitions.
//
// A perf-nightly dispatch with `measure_ref` set measures the sentinels of
// the dispatched branch against the code of `measure_ref`: this script
// switches the leg's checkout to that ref, then writes the branch's
// SENTINEL_FILES back over it. The rest of the leg (the toolchain setup, the
// recipe, the harness and every package it imports) then runs as that ref
// has them. It is how a new sentinel's bound is calibrated on the previous
// release's code (the bound is the release's measured cost) and how a
// sentinel is shown to fail on the build it exists to catch.
//
// The branch's sentinels.go has to compile against the ref's harness and
// packages; a symbol the ref does not have fails the leg's build, loudly.
//
// Env contract:
//   MEASURE_REF   a tag, branch or full commit SHA. Empty: the leg measures
//                 the dispatched branch itself, and this script does nothing.
//
// Exit codes: 0 on success or when MEASURE_REF is empty; 1 when the ref
// cannot be fetched or checked out.

import { readFileSync, writeFileSync } from 'node:fs';
import process from 'node:process';
import { pathToFileURL } from 'node:url';
import { assertSafeArg, error, git, notice } from './lib/gh.mjs';

// SENTINEL_FILES are what a measured ref takes from the dispatched branch:
// the sentinel definitions and the bounds a gating leg compares them with.
export const SENTINEL_FILES = ['test/perf/nightly/sentinels.go', 'test/perf/nightly-baseline.json'];

// REF_PATTERN is the ref text this script passes to git: a tag, a branch or
// a SHA, never an option or a refspec.
const REF_PATTERN = /^[A-Za-z0-9][A-Za-z0-9._/-]*$/;

// measureRef switches the checkout to ref and restores SENTINEL_FILES from
// the branch. runGit is git(), injectable for the test.
export function measureRef(ref, { runGit = git, readFile = readFileSync, writeFile = writeFileSync } = {}) {
  if (ref === '') {
    return { switched: false };
  }
  if (!REF_PATTERN.test(ref)) {
    throw new Error(`MEASURE_REF ${JSON.stringify(ref)} is not a tag, branch or commit SHA`);
  }
  assertSafeArg(ref, 'MEASURE_REF');
  const kept = SENTINEL_FILES.map((path) => ({ path, body: readFile(path) }));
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
  for (const { path, body } of kept) {
    writeFile(path, body);
  }
  const head = runGit(['rev-parse', 'HEAD']);
  return { switched: true, sha: head.stdout.trim() };
}

function main() {
  const ref = (process.env.MEASURE_REF ?? '').trim();
  try {
    const result = measureRef(ref);
    if (!result.switched) {
      notice('perf-nightly measures the dispatched branch (no measure_ref).');
      return;
    }
    notice(`perf-nightly measures ${ref} (${result.sha}) with the dispatched branch's ${SENTINEL_FILES.join(' and ')}.`);
  } catch (err) {
    error(err.message);
    process.exit(1);
  }
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) {
  main();
}
