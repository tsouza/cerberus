// rust-module.mjs — build the xcerb WebAssembly module from rust/, and either
// commit the build beside its SHA-256 manifest or prove the committed one is
// what the source builds.
//
// `internal/xcerb` embeds the committed module, so `go build` and `go test`
// need no Rust toolchain. The check is what ties that artefact to its source:
// it rebuilds the module and fails when the bytes differ.
//
// The build is reproducible: rust/rust-toolchain.toml pins the compiler,
// Cargo.lock the dependencies, the source and registry paths are remapped to
// fixed names, and CARGO_HOME and the target directory are fresh, so no local
// cargo configuration or earlier build reaches it.
//
// Env:
//   MODE       `write` (default) replaces the committed module and manifest;
//              `check` compares and writes nothing
//   REPO_ROOT  repository root (default: the process cwd)
//
// Exit: 0 when the module was written, or matches; 1 otherwise.

import { createHash } from 'node:crypto';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { basename, join, resolve } from 'node:path';
import process from 'node:process';
import { fileURLToPath } from 'node:url';

import { error, exec, log } from './lib/gh.mjs';

// MODULE_PATH — the committed module, inside the Go package that embeds it.
export const MODULE_PATH = 'internal/xcerb/xcerb.wasm';

// MANIFEST_PATH — the module's SHA-256, one line in `sha256sum` format.
const MANIFEST_PATH = `${MODULE_PATH}.sha256`;

const WORKSPACE = 'rust';
const WASM_TARGET = 'wasm32-unknown-unknown';
const MODULE_CRATE = 'xcerb-module';

// MODULE_PROFILE — the cargo profile of rust/Cargo.toml the module is built with.
const MODULE_PROFILE = 'module';

const sha256 = (bytes) => createHash('sha256').update(bytes).digest('hex');

// manifestOf — the content of the manifest of module `bytes`.
export function manifestOf(bytes) {
  return `${sha256(bytes)}  ${basename(MODULE_PATH)}\n`;
}

// buildEnv — env with everything a developer's cargo setup could change in
// the module fixed: the compiler flags, cargo's home and the target directory.
export function buildEnv(env, { workspace, cargoHome, targetDir }) {
  const kept = Object.fromEntries(
    Object.entries(env).filter(([name]) => !/^(?:CARGO_|RUSTC|RUSTFLAGS$|RUSTDOCFLAGS$)/.test(name)),
  );
  const flags = [`--remap-path-prefix=${workspace}=/xcerb`, `--remap-path-prefix=${cargoHome}=/cargo`];
  // The unit separator form, so a path holding a space stays one flag.
  return { ...kept, CARGO_HOME: cargoHome, CARGO_TARGET_DIR: targetDir, CARGO_ENCODED_RUSTFLAGS: flags.join('\x1f') };
}

function build(root) {
  const workspace = resolve(root, WORKSPACE);
  const scratch = mkdtempSync(join(tmpdir(), 'xcerb-module-'));
  try {
    const targetDir = join(scratch, 'target');
    const env = buildEnv(process.env, { workspace, cargoHome: join(scratch, 'cargo'), targetDir });
    exec('cargo', ['build', '--profile', MODULE_PROFILE, '--locked', '--target', WASM_TARGET, '--package', MODULE_CRATE], {
      cwd: workspace,
      env,
    });
    return readFileSync(join(targetDir, WASM_TARGET, MODULE_PROFILE, `${MODULE_CRATE.replaceAll('-', '_')}.wasm`));
  } finally {
    rmSync(scratch, { recursive: true, force: true });
  }
}

// mismatch — why the committed module and manifest are not `built`, or null.
export function mismatch({ built, committed, manifest }) {
  if (!built.equals(committed)) {
    return `${MODULE_PATH} (${sha256(committed)}) is not what ${WORKSPACE}/ builds (${sha256(built)})`;
  }
  if (manifest !== manifestOf(committed)) {
    return `${MANIFEST_PATH} does not name the SHA-256 of ${MODULE_PATH}`;
  }
  return null;
}

function main() {
  const root = process.env.REPO_ROOT ?? process.cwd();
  const mode = process.env.MODE ?? 'write';
  if (mode !== 'write' && mode !== 'check') throw new Error(`MODE must be write or check, got ${JSON.stringify(mode)}`);
  const modulePath = join(root, MODULE_PATH);
  const built = build(root);
  const manifestPath = join(root, MANIFEST_PATH);
  const line = manifestOf(built);
  if (mode === 'write') {
    writeFileSync(modulePath, built);
    writeFileSync(manifestPath, line);
    log(`wrote ${MODULE_PATH}: ${line.trim()}`);
    return;
  }
  const why = mismatch({
    built,
    committed: readFileSync(modulePath),
    manifest: readFileSync(manifestPath, 'utf8'),
  });
  if (why !== null) throw new Error(`${why} — run \`just rust-build\` and commit the result`);
  log(`${MODULE_PATH} is reproduced from ${WORKSPACE}/: ${line.trim()}`);
}

if (process.argv[1] && fileURLToPath(import.meta.url) === resolve(process.argv[1])) {
  try {
    main();
  } catch (e) {
    error(e.message);
    process.exit(1);
  }
}
