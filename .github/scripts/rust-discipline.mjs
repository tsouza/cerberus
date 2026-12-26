// rust-discipline.mjs — the rules for rust/ that neither rustc nor clippy
// enforces:
//
//   - every crate, the fuzz targets' included, opts in to the workspace lints (`[lints] workspace = true`).
//     Cargo does not inherit them, so a crate without the line is unlinted;
//   - every crate root, integration test and fuzz target carries
//     `#![forbid(unsafe_code)]`, except xcerb-abi's, the one crate that uses unsafe code;
//   - no test is `#[ignore]`d, the counterpart of the forbid-skip gate.
//
// Env:
//   REPO_ROOT  repository root (default: the process cwd)
//
// Exit: 0 when clean; 1 with one ::error:: per violation, or when no crate
// was found.

import { readFileSync } from 'node:fs';
import { join, resolve } from 'node:path';
import process from 'node:process';
import { fileURLToPath } from 'node:url';

import { error, lsFilesRequired, log } from './lib/gh.mjs';

const WORKSPACE = 'rust';
const UNSAFE_CRATE = 'rust/crates/xcerb-abi';

const lintsOptIn = /^\[lints\]\s*\nworkspace\s*=\s*true\s*$/m;
const forbidUnsafe = /^#!\[forbid\(unsafe_code\)\]$/m;
const ignoredTest = /#\s*\[\s*(?:ignore\b|cfg_attr\s*\([^\]]*\bignore\b)/;

// A file rustc compiles as a crate of its own: a library or binary root, an
// integration test, or a fuzz target.
const crateRoot = /^(rust\/.+)\/(?:src\/(?:lib|main)\.rs|(?:tests|fuzz_targets)\/[^/]+\.rs)$/;
// A crate's manifest; the workspace's own is directly in rust/.
const manifest = /^rust\/.+\/Cargo\.toml$/;

// violations — what `path`, holding `text`, breaks.
export function violations(path, text) {
  const found = [];
  if (manifest.test(path) && !lintsOptIn.test(text)) {
    found.push('the crate does not opt in to the workspace lints: add `[lints]` with `workspace = true`');
  }
  const root = crateRoot.exec(path);
  if (root !== null && root[1] !== UNSAFE_CRATE && !forbidUnsafe.test(text)) {
    found.push(`the crate root does not carry #![forbid(unsafe_code)]; only ${UNSAFE_CRATE} uses unsafe code`);
  }
  if (path.endsWith('.rs') && ignoredTest.test(text)) {
    found.push('a test is #[ignore]d: a test asserts or is removed');
  }
  return found;
}

function main() {
  const root = process.env.REPO_ROOT ?? process.cwd();
  const paths = lsFilesRequired([`${WORKSPACE}/**/*.rs`, `${WORKSPACE}/**/Cargo.toml`], 'rust-discipline', { cwd: root });
  let count = 0;
  for (const path of paths) {
    for (const violation of violations(path, readFileSync(join(root, path), 'utf8'))) {
      error(violation, { file: path });
      count += 1;
    }
  }
  if (count > 0) process.exit(1);
  log(`rust-discipline: ${paths.length} files clean`);
}

if (process.argv[1] && fileURLToPath(import.meta.url) === resolve(process.argv[1])) main();
