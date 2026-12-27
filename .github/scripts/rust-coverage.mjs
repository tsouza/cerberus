// rust-coverage.mjs — run the tests of each crate of rust/ and hold the crate
// to its line-coverage floor.
//
// The crates are the workspace's default members, so a new one is measured
// without being listed. Each is measured alone, after the binaries of earlier
// runs are removed: llvm-cov drops the counters of a function that two binaries
// compiled differently, so a report over more than the crate's own binaries
// loses lines its tests cover.
//
// Env:
//   REPO_ROOT  repository root (default: the process cwd)
//
// Exit: 0 when every crate's tests pass and reach the floor; 1 with one
// ::error:: per crate that does not, or when no crate was found.

import { join, resolve } from 'node:path';
import process from 'node:process';
import { fileURLToPath } from 'node:url';

import { capture, error, log } from './lib/gh.mjs';

const WORKSPACE = 'rust';

// LINE_FLOOR_PERCENT — the share of its lines each crate's own tests cover.
const LINE_FLOOR_PERCENT = 100;

// cratesOf — the names of the default members in `cargo metadata`'s output.
function cratesOf(metadata) {
  const members = new Set(metadata.workspace_default_members);
  return metadata.packages.filter(({ id }) => members.has(id)).map(({ name }) => name);
}

// coverageArgs — the cargo arguments that test and measure `crate` alone.
function coverageArgs(crate) {
  return ['llvm-cov', 'nextest', '--locked', '--package', crate, '--fail-under-lines', String(LINE_FLOOR_PERCENT)];
}

// passes — run cargo with `args`, showing its output; whether it succeeded.
function passes(args, cwd) {
  const { status, stdout, stderr } = capture('cargo', args, { cwd });
  process.stdout.write(stdout);
  process.stderr.write(stderr);
  return status === 0;
}

function main() {
  const cwd = join(process.env.REPO_ROOT ?? process.cwd(), WORKSPACE);
  const metadata = capture('cargo', ['metadata', '--no-deps', '--locked', '--format-version', '1'], { cwd });
  if (metadata.status !== 0) throw new Error(`cargo metadata failed: ${metadata.stderr}`);
  const crates = cratesOf(JSON.parse(metadata.stdout));
  if (crates.length === 0) throw new Error(`${WORKSPACE}/ has no default member to measure`);
  let failed = 0;
  for (const crate of crates) {
    if (!passes(['llvm-cov', 'clean', '--workspace'], cwd)) throw new Error('cargo llvm-cov clean failed');
    if (!passes(coverageArgs(crate), cwd)) {
      error(`${crate}: a test failed, or its tests cover less than ${LINE_FLOOR_PERCENT}% of its lines`);
      failed += 1;
    }
  }
  if (failed > 0) process.exit(1);
  log(`rust-coverage: ${crates.join(', ')} at ${LINE_FLOOR_PERCENT}% of lines`);
}

if (process.argv[1] && fileURLToPath(import.meta.url) === resolve(process.argv[1])) {
  try {
    main();
  } catch (e) {
    error(e.message);
    process.exit(1);
  }
}
