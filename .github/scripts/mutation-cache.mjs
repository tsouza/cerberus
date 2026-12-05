// mutation-cache.mjs — drive the content-keyed verdict cache of one `mutation`
// leg (.github/workflows/mutation.yml). What the key covers, how timed-out
// mutants are handled, and when an entry is believed are stated in the header
// of ./lib/mutation-cache.mjs.
//
// MODE (env, or argv[2]):
//
//   key        Collect this checkout's key inputs for the leg and write
//              `key=<sha256>` to $GITHUB_OUTPUT.
//              Env: SCOPE, PHASE_ROW (the leg's matrix row as JSON), DIFF_REF,
//              GREMLINS_INSTALL (`<module>/cmd/gremlins@<fork ref>`, the
//              argument the workflow hands `go install`), MUTANT_TIMEOUT_MIN,
//              MUTANT_TIMEOUT_MAX.
//
//   check      After the cache restore. Validate ENTRY against KEY and its
//              producing run through verifyProducingRun. A valid, verified
//              entry writes its report to REPORT, prints the key, the run that
//              produced it and its survivors, writes a `cache` PROVENANCE
//              record, and sets `hit=true`. Anything else deletes ENTRY, says
//              why, and sets `hit=false`, so the leg runs gremlins.
//              Env: KEY, PHASE, THRESHOLD, ENTRY, REPORT, PROVENANCE,
//              PR_NUMBER, GITHUB_TOKEN.
//
//   store      After a real gremlins run produced REPORT. Writes a `run`
//              PROVENANCE record, and writes ENTRY and sets `cacheable=true`
//              only when the verdict is timing-stable.
//              Env: KEY, PHASE, THRESHOLD, ENTRY, REPORT, PROVENANCE, RUN_URL.
//
//   mutant-pick  Before the per-mutant cache restore. Writes `save_key`, the
//              key this run saves its per-mutant cache under, and `key`, the
//              newest entry of this PR's own cache scope whose producing run
//              passes verifyProducingRun (empty when none does, or when the
//              listing fails), with `source_run_url`, the run it verified.
//              Env: PHASE, MUTANT_SALT, KEY_CACHEABLE, PR_NUMBER, GITHUB_TOKEN.
//
//   mutant-verify  After the per-mutant cache restore. Believes the restored
//              DIR only when MUTATION_CACHE is on, the leg is cacheable, the
//              restore matched exactly the key mutant-pick verified, and DIR's
//              provenance names the run mutant-pick verified; otherwise it
//              empties DIR, so gremlins starts cold. Sets `enabled=true` when
//              gremlins may use DIR.
//              Env: DIR, RESTORED_KEY, PICKED_KEY, PICKED_SOURCE_RUN_URL,
//              KEY_CACHEABLE.
//
//   mutant-seal  Before the per-mutant cache save. Records RUN_URL as the run
//              that produced DIR.
//              Env: DIR, RUN_URL.
//
//   aggregate  In the `mutation` aggregator. Every phase of MATRIX must have a
//              provenance record under PROVENANCE_DIR/<phase>/, every `cache`
//              record must carry an entry that validates against the record's
//              key and the phase's own threshold, and no `cache` record is
//              accepted unless MUTATION_CACHE is on.
//              Env: MATRIX, PROVENANCE_DIR, MUTATION_CACHE.
//
// MUTATION_CACHE (check, store, aggregate): `read-write` enables the cache;
// any other value, or none, makes every leg run gremlins and store nothing.
//
// Exit: 0 on success (a miss is a success of `check`); 1 on any failure.

import { createHash } from 'node:crypto';
import { existsSync, mkdirSync, readdirSync, readFileSync, rmSync, statSync, writeFileSync } from 'node:fs';
import { dirname, join, relative, resolve, sep } from 'node:path';
import { release } from 'node:os';
import process from 'node:process';
import { fileURLToPath, pathToFileURL } from 'node:url';

import { DEFAULT_API_BASE, GITHUB_PER_PAGE, NOT_FOUND_NULL, NOT_FOUND_THROW, ghJSON } from './lib/gh-api.mjs';
import { assertSafeArg, capture, error, log, notice, setOutput } from './lib/gh.mjs';
import {
  buildEntry,
  canonicalJson,
  legCacheKey,
  PHASE_ROW_COMMIT_FIELD,
  phaseRowForKey,
  sha256,
  survivors,
  timingStability,
  validateEntry,
  validateProvenance,
} from './lib/mutation-cache.mjs';

const scriptsDir = dirname(fileURLToPath(import.meta.url));

// The scripts a leg executes to reach its verdict. Their local imports are
// followed transitively by runnerScriptHashes().
export const RUNNER_SCRIPT_ENTRIES = Object.freeze([
  'mutation-run.mjs',
  'mutant-memory-guard.mjs',
  'gremlins-threshold.mjs',
  'mutation-cache.mjs',
  // The workflow declares the leg's job env, step flags and runner; the
  // setup-go action decides how the toolchain is installed.
  '../workflows/mutation.yml',
  '../actions/setup-go/action.yml',
]);

export const RUNNER_ENV_NAMES = Object.freeze(['MUTANT_TIMEOUT_MIN', 'MUTANT_TIMEOUT_MAX', 'CERBERUS_RAPID_SEED']);

// The Go environment that changes what a test binary is, beside `go version`.
const toolchainGoEnv = [
  'GOOS',
  'GOARCH',
  'GOAMD64',
  'CGO_ENABLED',
  'CC',
  'CXX',
  'CGO_CFLAGS',
  'CGO_CPPFLAGS',
  'CGO_CXXFLAGS',
  'CGO_LDFLAGS',
  'GOEXPERIMENT',
  'GOFLAGS',
];

// The runner the leg executes on: the hosted image and its version, the
// kernel, and the node that runs the harness.
const runnerImageEnv = ['RUNNER_OS', 'RUNNER_ARCH', 'ImageOS', 'ImageVersion'];

export function runnerFingerprint(env = process.env) {
  return {
    ...Object.fromEntries(runnerImageEnv.map((k) => [k, String(env[k] ?? '')])),
    kernel: release(),
    node: process.version,
  };
}

const localImportPattern = /(?:\bfrom\s+|\bimport\s*\(?\s*)['"](\.{1,2}\/[^'"]+)['"]/g;
const joinCallPattern = /filepath\.Join\(([^()]*)\)/g;
const goStringLiteralPattern = /^\s*"((?:[^"\\]|\\.)*)"\s*$/;
const relativeLiteralPattern = /"(\.\.\/[^"\s]*)"/g;

function required(name) {
  const value = String(process.env[name] ?? '').trim();
  if (value === '') throw new Error(`${name} is required`);
  return value;
}

function run(cmd, args, cwd, env = process.env) {
  const res = capture(cmd, args, { cwd, env });
  if (res.status !== 0) throw new Error(`${cmd} ${args.join(' ')} failed (${res.status}): ${res.stderr.trim()}`);
  return res.stdout;
}

function hashFile(path) {
  return sha256(readFileSync(path));
}

// hashTree maps every regular file under `dir` (recursively when asked) to its
// content hash, keyed by its path relative to `root`.
function hashTree(root, dir, { recursive }) {
  const out = {};
  if (!existsSync(dir)) return out;
  const walk = (d) => {
    for (const name of readdirSync(d).sort()) {
      const p = join(d, name);
      const st = statSync(p);
      if (st.isDirectory()) {
        if (recursive) walk(p);
      } else if (st.isFile()) {
        out[relative(root, p).split(sep).join('/')] = hashFile(p);
      }
    }
  };
  if (statSync(dir).isFile()) {
    out[relative(root, dir).split(sep).join('/')] = hashFile(dir);
    return out;
  }
  walk(dir);
  return out;
}

// runnerScriptHashes hashes each entry script and every local module it
// imports, transitively.
export function runnerScriptHashes(dir = scriptsDir, entries = RUNNER_SCRIPT_ENTRIES) {
  const seen = new Map();
  const visit = (abs) => {
    const rel = relative(dir, abs).split(sep).join('/');
    if (seen.has(rel)) return;
    const text = readFileSync(abs, 'utf8');
    seen.set(rel, sha256(text));
    for (const m of text.matchAll(localImportPattern)) visit(resolve(dirname(abs), m[1]));
  };
  for (const e of entries) visit(resolve(dir, e));
  return Object.fromEntries([...seen.entries()].sort());
}

// mainModulePackageDirs lists the directory of every main-module package in
// the scope's test closure. Without -e, a package that does not load fails the
// listing rather than dropping out of the key.
const mainModuleDirTemplate = '{{if .Module}}{{if .Module.Main}}{{.Dir}}{{end}}{{end}}';

function mainModulePackageDirs(root, pattern) {
  const out = run('go', ['list', '-deps', '-test', '-f', mainModuleDirTemplate, pattern], root);
  return new Set(out.split('\n').map((l) => l.trim()).filter((l) => l !== ''));
}

// RAPID_SEED_ENV pins every rapid property test's seed, through the
// `rapid.seed` flag, in a package that carries the pin hook (see
// internal/chplan/rapid_seed_test.go).
export const RAPID_SEED_ENV = 'CERBERUS_RAPID_SEED';
const rapidModule = 'pgregory.net/rapid';
const rapidPinMarkers = [RAPID_SEED_ENV, '"rapid.seed"'];
const testVariantTemplate = '{{if .ForTest}}{{.ForTest}}\t{{.Dir}}\t{{join .Deps " "}}{{end}}';

// rapidDeterminismProblems lists every test binary in the scope that links
// rapid without a pinned seed. Such a leg draws different inputs per run, so a
// mutant can be KILLED or LIVED at random under one key, and it is never
// cached. The check is structural: any test binary whose dependencies include
// rapid must have CERBERUS_RAPID_SEED set AND a _test.go file in its package
// that applies it to the `rapid.seed` flag.
export function rapidDeterminismProblems(root, scope, env = process.env) {
  const pattern = scope.endsWith('/...') ? scope : `${scope.replace(/\/$/, '')}/...`;
  const out = run('go', ['list', '-test', '-f', testVariantTemplate, pattern], resolve(root), env);
  const problems = new Set();
  const seedSet = String(env[RAPID_SEED_ENV] ?? '').trim() !== '';
  for (const line of out.split('\n')) {
    const [forTest, dir, deps] = line.split('\t');
    if (!forTest || !deps?.split(' ').includes(rapidModule)) continue;
    if (!seedSet) problems.add(`${forTest} links rapid and ${RAPID_SEED_ENV} is not set`);
    const pinned = readdirSync(dir)
      .filter((n) => n.endsWith('_test.go'))
      .some((n) => {
        const text = readFileSync(join(dir, n), 'utf8');
        return rapidPinMarkers.every((m) => text.includes(m));
      });
    if (!pinned) problems.add(`${forTest} links rapid and carries no ${RAPID_SEED_ENV} pin hook`);
  }
  return [...problems].sort();
}

// literalRelativePaths extracts every all-literal relative path a Go source
// writes: `"../x"` and `filepath.Join("..", "x")`.
export function literalRelativePaths(source) {
  const out = new Set();
  for (const m of source.matchAll(joinCallPattern)) {
    const parts = m[1].split(',').filter((a) => a.trim() !== '');
    const literals = parts.map((a) => a.match(goStringLiteralPattern));
    if (literals.length === 0 || literals.some((l) => l === null)) continue;
    const joined = literals.map((l) => l[1]).join('/');
    if (joined.startsWith('..')) out.add(joined);
  }
  for (const m of source.matchAll(relativeLiteralPattern)) out.add(m[1]);
  return [...out].sort();
}

// goPackageInputs returns the `packages` and `dataRoots` key classes for the
// scope, keyed by the package directory relative to root. See the header of
// ./lib/mutation-cache.mjs.
export function goPackageInputs(root, dirs) {
  const absRoot = resolve(root);
  const packages = {};
  const dataRoots = {};
  const inside = (p) => p === absRoot || p.startsWith(absRoot + sep);
  for (const dir of [...dirs].sort()) {
    if (!inside(dir)) throw new Error(`package directory ${dir} is outside ${absRoot}`);
    const rel = relative(absRoot, dir).split(sep).join('/') || '.';
    // Recursive: testdata/, embedded subdirectories and generated files all
    // sit under the package directory. A nested package is counted in its
    // parent too, which only costs a miss.
    packages[rel] = hashTree(absRoot, dir, { recursive: true });
    for (const name of readdirSync(dir).sort()) {
      if (!name.endsWith('.go')) continue;
      for (const lit of literalRelativePaths(readFileSync(join(dir, name), 'utf8'))) {
        const target = resolve(dir, lit);
        if (!inside(target)) throw new Error(`${rel}/${name} reads ${lit}, which is outside the repository`);
        if (!existsSync(target)) continue;
        const key = relative(absRoot, target).split(sep).join('/') || '.';
        if (dataRoots[key] === undefined) dataRoots[key] = hashTree(absRoot, target, { recursive: true });
      }
    }
  }
  return { packages, dataRoots };
}

// go.mod and go.sum pin the module graph; .gremlins.yaml is the config
// gremlins reads from the module root on every run.
export const GO_MODULE_FILES = Object.freeze(['go.mod', 'go.sum', '.gremlins.yaml']);

export function goModuleInputs(root) {
  const out = {};
  for (const name of GO_MODULE_FILES) {
    const p = join(root, name);
    out[name] = existsSync(p) ? hashFile(p) : '';
  }
  return out;
}

// nameStatusPaths parses `git diff --name-status -M<limit>`'s output into the
// set of paths a change touches, on EITHER side of a rename/copy — so a
// rename whose source lay inside the closure and whose target does not (or
// vice versa) is still found by dirsTouched below.
function nameStatusPaths(line) {
  const fields = line.split('\t');
  const status = fields[0]?.[0];
  if (status === 'R' || status === 'C') return [fields[1], fields[2]].filter(Boolean);
  return fields[1] ? [fields[1]] : [];
}

// closureTouchingPaths is every changed path (from a repo-wide diff) that
// falls inside one of the leg's own package directories, `dirs` (absolute).
// This is what makes scopeDiff robust to a rename whose partner lies outside
// the closure (a rename INTO scope reads as a real addition unless git's own
// rename detection pairs it — exactly the signal gremlins' mutant selection
// reads too) while still ignoring a change to a file no package in the
// closure can see, such as a doc.
export function closureTouchingPaths(root, diffRef, dirs) {
  const absRoot = resolve(root);
  const relDirs = [...dirs].map((d) => relative(absRoot, d).split(sep).join('/'));
  const out = run('git', ['diff', '--merge-base', diffRef, '--name-status'], root);
  const touched = new Set();
  for (const line of out.split('\n')) {
    if (line.trim() === '') continue;
    const paths = nameStatusPaths(line);
    if (!paths.some((path) => relDirs.some((d) => path === d || path.startsWith(`${d}/`)))) continue;
    // BOTH sides of a rename/copy pair go in, even the side outside the
    // closure: git only PAIRS a rename when both its old and new path are in
    // the pathspec it is given (a pathspec of the new path alone reads as a
    // plain addition, losing exactly the signal scopeDiff exists to keep).
    for (const path of paths) touched.add(path);
  }
  return [...touched].sort();
}

// scopeDiff is the content of the change a changed-line leg mutates: the
// hunks of the repo-wide `git diff --merge-base <ref>` — the exact command
// the pinned gremlins fork runs to build its changed-line set
// (internal/diff/parse.go) — but READ ONLY for the paths closureTouchingPaths
// finds. Hashing the WHOLE repo-wide diff would move the key on every commit
// that touches anything at all (a docs edit, an unrelated package), which
// defeats caching for every changed-line leg on a multi-commit PR; scoping to
// the closure's own paths keeps the key sensitive to what gremlins can
// actually select mutants from, including the cross-directory rename case
// (see the header of ./lib/mutation-cache.mjs), and nothing else. Rename
// detection and the other diff knobs are pinned for both by the workflow's
// GIT_CONFIG_* env (GIT_DIFF_CONFIG), and git's version and those settings are
// part of the toolchain class.
export function scopeDiff(root, diffRef, dirs) {
  if (diffRef === '') return '';
  if (!/^[0-9a-f]{40,64}$/i.test(diffRef)) throw new Error(`DIFF_REF is invalid: ${diffRef}`);
  const paths = closureTouchingPaths(root, diffRef, dirs);
  // No path this leg's closure can see was touched: still distinct from a
  // full-phase leg's `''`, which is a genuinely different case (no diffRef at
  // all) — see collectKeyInputs.
  if (paths.length === 0) return sha256('');
  return sha256(run('git', ['diff', '--merge-base', diffRef, '--', ...paths], root));
}

export function collectKeyInputs({ root, scope, phaseRow, diffRef, runnerEnv, toolchain, gremlins, scripts, runner }) {
  const pattern = scope.endsWith('/...') ? scope : `${scope.replace(/\/$/, '')}/...`;
  const dirs = mainModulePackageDirs(resolve(root), pattern);
  if (dirs.size === 0) throw new Error(`go list found no main-module package under ${pattern}`);
  return {
    toolchain,
    runner,
    gremlins,
    phaseRow: phaseRowForKey(phaseRow),
    runnerEnv,
    scopeDiff: scopeDiff(root, diffRef, dirs),
    runnerScripts: scripts,
    goModule: goModuleInputs(root),
    ...goPackageInputs(root, dirs),
  };
}

// GIT_DIFF_CONFIG is the git configuration the changed-line diff depends on.
// mutation.yml pins each through GIT_CONFIG_* for gremlins and this script
// alike; the values read back here enter the key.
export const GIT_DIFF_CONFIG = Object.freeze(['diff.renames', 'diff.renameLimit', 'diff.algorithm']);

export function toolchainFingerprint(root, env = process.env) {
  const version = run('go', ['version'], root, env).trim();
  const goEnv = run('go', ['env', ...toolchainGoEnv], root, env).trim().split('\n');
  const gitConfig = Object.fromEntries(
    GIT_DIFF_CONFIG.map((k) => [k, capture('git', ['config', '--get', k], { cwd: root, env }).stdout.trim()]),
  );
  return {
    version,
    env: Object.fromEntries(toolchainGoEnv.map((k, i) => [k, goEnv[i] ?? ''])),
    git: run('git', ['--version'], root, env).trim(),
    gitConfig,
  };
}

function gremlinsFingerprint(env = process.env) {
  const install = String(env.GREMLINS_INSTALL ?? '').trim();
  if (install === '') throw new Error('GREMLINS_INSTALL is required');
  const at = install.lastIndexOf('@');
  if (at <= 0) throw new Error(`GREMLINS_INSTALL has no @ref: ${install}`);
  const module = install.slice(0, at);
  const ref = install.slice(at + 1);
  assertSafeArg(ref, 'GREMLINS_REF');
  const repo = module.replace(/\/cmd\/[^/]+$/, '');
  const out = run('git', ['ls-remote', `https://${repo}`, `refs/tags/${ref}`, `refs/tags/${ref}^{}`, `refs/heads/${ref}`]);
  const lines = out.trim().split('\n').filter((l) => l !== '');
  // A peeled annotated tag names the commit; otherwise the single ref does.
  const peeled = lines.find((l) => l.endsWith('^{}')) ?? lines[0];
  const commit = peeled?.split('\t')[0] ?? '';
  if (!/^[0-9a-f]{40}$/.test(commit)) throw new Error(`cannot resolve ${repo} ${ref} to a commit`);
  return { module, ref, commit };
}

// computeLegKey derives a leg's key and cacheability from this checkout. The
// leg and the aggregator both call it; only `runner` differs, because the
// aggregator runs elsewhere and takes the leg's runner description.
export function computeLegKey({ root, row, runner, env = process.env }) {
  const scope = String(row.scope ?? '');
  assertSafeArg(scope, 'SCOPE');
  if (scope === '') throw new Error('phase row has no scope');
  const runnerEnv = Object.fromEntries(RUNNER_ENV_NAMES.map((n) => [n, String(env[n] ?? '')]));
  for (const [n, v] of Object.entries(runnerEnv)) if (v === '') throw new Error(`${n} is required`);
  const inputs = collectKeyInputs({
    root,
    scope,
    phaseRow: row,
    diffRef: String(row[PHASE_ROW_COMMIT_FIELD] ?? '').trim(),
    runnerEnv,
    toolchain: toolchainFingerprint(root, env),
    gremlins: gremlinsFingerprint(env),
    scripts: runnerScriptHashes(),
    runner,
  });
  const nondeterminism = rapidDeterminismProblems(root, scope, env);
  return { key: legCacheKey(inputs), inputs, nondeterminism };
}

// MUTANT_CACHE_SALT_SCHEMA names the layout of mutantCacheSalt's input.
export const MUTANT_CACHE_SALT_SCHEMA = 'cerberus-mutant-cache-salt/v1';

// mutantCacheSalt is the part of a leg's key that gremlins' per-mutant cache
// key cannot see for itself: the runner, the bounds the harness derives the
// per-mutant budget from, and every harness file, including the memory guard
// that wraps each test binary through GOFLAGS. gremlins hashes its own binary,
// the toolchain, the mutated package's dependency closure and the mutation, and
// records what the tests read at run time.
export function mutantCacheSalt({ runner, runnerEnv, runnerScripts }) {
  return sha256(canonicalJson({ schema: MUTANT_CACHE_SALT_SCHEMA, runner, runnerEnv, runnerScripts }));
}

function modeKey() {
  const row = JSON.parse(required('PHASE_ROW'));
  const runner = runnerFingerprint();
  const { key, inputs, nondeterminism } = computeLegKey({ root: process.cwd(), row, runner });
  const files = (m) => Object.values(m).reduce((n, v) => n + Object.keys(v).length, 0);
  log(`toolchain: ${inputs.toolchain.version}; ${inputs.toolchain.git}`);
  log(`gremlins: ${inputs.gremlins.module}@${inputs.gremlins.ref} (${inputs.gremlins.commit})`);
  log(`packages: ${Object.keys(inputs.packages).length} directories, ${files(inputs.packages)} files`);
  log(`data roots: ${Object.keys(inputs.dataRoots).join(', ') || '(none)'} (${files(inputs.dataRoots)} files)`);
  log(`runner scripts: ${Object.keys(inputs.runnerScripts).join(', ')}`);
  log(`scope diff: ${inputs.scopeDiff === '' ? '(full phase)' : inputs.scopeDiff}`);
  notice(`mutation leg cache key ${key}`);
  if (nondeterminism.length > 0) {
    notice(`mutation leg is not cacheable, its tests are nondeterministic: ${nondeterminism.join('; ')}`);
  }
  setOutput('key', key);
  setOutput('cacheable', String(nondeterminism.length === 0));
  setOutput('mutant_salt', mutantCacheSalt(inputs));
  writeCreating(required('RUNNER_FILE'), `${JSON.stringify(runner)}\n`);
}

// MUTATION_CACHE is the switch: only `read-write` reads or writes an entry.
// The workflow sets it on pull requests alone, and a repository variable
// turns it off there too.
export const CACHE_ON = 'read-write';

function cacheEnabled() {
  return String(process.env.MUTATION_CACHE ?? '').trim() === CACHE_ON;
}

function threshold() {
  const t = Number(required('THRESHOLD'));
  if (!Number.isFinite(t)) throw new Error('THRESHOLD is not a number');
  return t;
}

function writeCreating(path, data) {
  mkdirSync(dirname(path), { recursive: true });
  writeFileSync(path, data);
}

function readRunner() {
  return JSON.parse(readFileSync(required('RUNNER_FILE'), 'utf8'));
}

function writeProvenance(record) {
  writeCreating(required('PROVENANCE'), `${JSON.stringify(record, null, 2)}\n`);
}

async function modeCheck() {
  const key = required('KEY');
  const phase = required('PHASE');
  const entryPath = required('ENTRY');
  const report = required('REPORT');
  if (!cacheEnabled()) {
    notice(`mutation leg cache OFF for ${phase} (MUTATION_CACHE=${process.env.MUTATION_CACHE ?? ''}); running gremlins`);
    rmSync(entryPath, { force: true });
    setOutput('hit', 'false');
    return;
  }
  // Only an entry the restore step itself reported restoring on this exact
  // key is considered. A file that was already in the checkout (committed by
  // the change under test) is not a cache entry.
  if (String(process.env.RESTORED ?? '') !== 'true' || String(process.env.KEY_CACHEABLE ?? '') !== 'true') {
    const why = String(process.env.KEY_CACHEABLE ?? '') !== 'true' ? 'this leg is not cacheable' : 'the restore step reported no hit';
    notice(`mutation leg cache MISS for ${phase}: ${why}; running gremlins`);
    rmSync(entryPath, { force: true });
    setOutput('hit', 'false');
    return;
  }
  if (!existsSync(entryPath)) {
    notice(`mutation leg cache MISS for ${phase}: no entry under key ${key}; running gremlins`);
    setOutput('hit', 'false');
    return;
  }
  const verdict = validateEntry(readFileSync(entryPath, 'utf8'), { key, phase, threshold: threshold() });
  if (!verdict.ok) {
    notice(`mutation leg cache MISS for ${phase}: ${verdict.reason}; discarding the entry and running gremlins`);
    rmSync(entryPath, { force: true });
    setOutput('hit', 'false');
    return;
  }
  const { entry } = verdict;
  // The aggregator refuses a hit whose producing run fails verification, so
  // the leg verifies first and runs gremlins instead of carrying that hit.
  let runProblem;
  try {
    runProblem = await producingRunVerifier(process.cwd())(entry.sourceRunUrl);
  } catch (cause) {
    runProblem = `cannot verify it (${cause instanceof Error ? cause.message : String(cause)})`;
  }
  if (runProblem !== null) {
    notice(`mutation leg cache MISS for ${phase}: the entry's producing run fails verification: ${runProblem}; discarding the entry and running gremlins`);
    rmSync(entryPath, { force: true });
    setOutput('hit', 'false');
    return;
  }
  writeFileSync(report, JSON.stringify(entry.report));
  const lived = survivors(entry.report);
  notice(
    `mutation leg cache HIT for ${phase}: gremlins NOT run. key ${key}, verdict produced by ${entry.sourceRunUrl}; ` +
      `the stored report is re-gated by the efficacy threshold step`,
  );
  log(`stored survivors (${lived.length}):`);
  for (const s of lived) log(`  ${s}`);
  writeProvenance({ phase, source: 'cache', key, digest: entry.digest, sourceRunUrl: entry.sourceRunUrl, runner: readRunner() });
  setOutput('hit', 'true');
}

function modeStore() {
  const key = required('KEY');
  const phase = required('PHASE');
  const entryPath = required('ENTRY');
  const report = JSON.parse(readFileSync(required('REPORT'), 'utf8'));
  const sourceRunUrl = required('RUN_URL');
  const t = threshold();
  writeProvenance({ phase, source: 'run', key, runner: readRunner() });
  if (String(process.env.KEY_CACHEABLE ?? '') !== 'true') {
    notice(`mutation leg ${phase} is not cached: its tests are nondeterministic (see the key step)`);
    setOutput('cacheable', 'false');
    return;
  }
  if (!cacheEnabled()) {
    notice(`mutation leg ${phase} is not cached: MUTATION_CACHE=${process.env.MUTATION_CACHE ?? ''}`);
    setOutput('cacheable', 'false');
    return;
  }
  const stability = timingStability(report, t);
  if (!stability.stable) {
    notice(`mutation leg ${phase} is not cached: ${stability.reason}`);
    setOutput('cacheable', 'false');
    return;
  }
  const entry = buildEntry({ key, phase, threshold: t, sourceRunUrl, report });
  writeCreating(entryPath, canonicalJson(entry));
  notice(`mutation leg ${phase} verdict (${stability.pass ? 'pass' : 'fail'}) cached under key ${key}: ${stability.reason}`);
  setOutput('cacheable', 'true');
}

// PRODUCING_WORKFLOW is the only workflow whose runs may produce an entry.
export const PRODUCING_WORKFLOW = '.github/workflows/mutation.yml';

// gitBlobSha is git's object id for a file's content, the `sha` the contents
// API reports for a path at a ref.
export function gitBlobSha(content) {
  const buf = Buffer.isBuffer(content) ? content : Buffer.from(content);
  return createHash('sha1').update(`blob ${buf.length}\0`).update(buf).digest('hex');
}

// harnessBlobs maps every harness file (the runner scripts, their imports, the
// workflow and the setup-go action) to its blob id in this checkout.
export function harnessBlobs(root, dir = scriptsDir) {
  const out = {};
  for (const rel of Object.keys(runnerScriptHashes(dir))) {
    const abs = resolve(dir, rel);
    out[relative(resolve(root), abs).split(sep).join('/')] = gitBlobSha(readFileSync(abs));
  }
  return out;
}

// blobAt is the blob id of `path` at commit `ref` through the contents API,
// or null where the commit has no such path. A response that names no blob
// (a directory, a submodule) throws, so it can never pass for a match.
async function blobAt(api, repo, path, ref) {
  const content = await api(`/repos/${repo}/contents/${path}?ref=${ref}`, { notFound: NOT_FOUND_NULL });
  if (content === null) return null;
  if (typeof content?.sha !== 'string') throw new Error(`the contents API names no blob for ${path} at ${ref}`);
  return content.sha;
}

// verifyProducingRun checks, through the API, that `sourceRunUrl` names a
// completed run of PRODUCING_WORKFLOW in `repo`, for a pull_request event of
// PR `prNumber`, that ran the harness now running — so the entry was written
// by a trusted harness, not by a modified one pushed earlier. `harness` maps
// each harness path to its blob id in this checkout. `api(path, { notFound })`
// returns parsed JSON or throws; `notFound: NOT_FOUND_NULL` asks for null on
// a 404.
//
// A pull_request run checks out the merge of the PR's head into its base
// branch, not the head itself. For each harness file, the producer ran:
//
//   - the branch's version, where the branch modified the file since its
//     merge base with the base branch. It is trusted only when the head's
//     copy is byte-identical to the one running now.
//   - the base branch's copy, where it did not (git's three-way merge takes
//     the base side of a file one side left alone). That copy reached the
//     base branch only through its own review, so it is trusted even when
//     the base branch has changed it since and the copy running now differs.
//
// "The branch modified it" is read from the API alone — the merge base the
// compare endpoint reports for the base branch and the producer's head, and
// the file's blob at that merge base and at the head — never from the entry,
// which the change under test can write. Anything that cannot be read refuses
// the run.
export async function verifyProducingRun({ repo, prNumber, sourceRunUrl, harness, api }) {
  const m = String(sourceRunUrl).match(/^https:\/\/github\.com\/([^/]+\/[^/]+)\/actions\/runs\/([0-9]+)(\/attempts\/[0-9]+)?$/);
  if (m === null) return 'source run URL is malformed';
  if (m[1] !== repo) return `source run is in ${m[1]}, not ${repo}`;
  // The attempt that wrote the entry, not the run's latest attempt: a re-run
  // of the same run is the common way to hit an entry, and while it runs the
  // run as a whole is in progress.
  const run = await api(`/repos/${repo}/actions/runs/${m[2]}${m[3] ?? ''}`);
  if (run?.repository?.full_name !== repo) return 'source run belongs to another repository';
  if (run.path !== PRODUCING_WORKFLOW) return `source run is of ${run.path}, not ${PRODUCING_WORKFLOW}`;
  if (run.event !== 'pull_request') return `source run was a ${run.event} event, not pull_request`;
  if (run.status !== 'completed') return `source run is ${run.status}, not completed`;
  const pr = await api(`/repos/${repo}/pulls/${prNumber}`);
  const listed = (run.pull_requests ?? []).some((p) => p.number === prNumber);
  const sameHead = run.head_repository?.full_name === pr?.head?.repo?.full_name && run.head_branch === pr?.head?.ref;
  if (!listed && !sameHead) return `source run is not a run of pull request #${prNumber}`;
  const head = run.head_sha;
  let mergeBase;
  for (const [path, sha] of Object.entries(harness).sort()) {
    const atHead = await blobAt(api, repo, path, head);
    if (atHead === sha) continue;
    if (mergeBase === undefined) {
      const baseRef = String(pr?.base?.ref ?? '');
      if (baseRef === '') return `pull request #${prNumber} names no base branch`;
      const encoded = baseRef.split('/').map(encodeURIComponent).join('/');
      const cmp = await api(`/repos/${repo}/compare/${encoded}...${head}?per_page=1`);
      mergeBase = String(cmp?.merge_base_commit?.sha ?? '');
      if (!/^[0-9a-f]{40}$/.test(mergeBase)) return `cannot read the merge base of the source run's head with ${baseRef}`;
    }
    if ((await blobAt(api, repo, path, mergeBase)) !== atHead) {
      return `source run's ${path} differs from the harness running now, and its branch modified it`;
    }
  }
  return null;
}

// githubApi is the REST client every mode that reads the API uses:
// `api(path, { notFound })` returns parsed JSON, and a 404 throws unless
// `notFound` is NOT_FOUND_NULL.
function githubApi() {
  const token = required('GITHUB_TOKEN');
  const base = process.env.GITHUB_API_URL || DEFAULT_API_BASE;
  return (path, { notFound = NOT_FOUND_THROW } = {}) => ghJSON(`${base}${path}`, { token, what: 'mutation-cache', notFound });
}

// producingRunVerifier binds verifyProducingRun to this run's repository,
// pull request and checkout: `(sourceRunUrl) => problem`. The environment and
// the harness are read on the first call, so an event that never verifies an
// entry (a push carries no PR_NUMBER) never needs them.
function producingRunVerifier(root) {
  let bound;
  return (sourceRunUrl) => {
    bound ??= {
      repo: required('GITHUB_REPOSITORY'),
      prNumber: Number(required('PR_NUMBER')),
      api: githubApi(),
      harness: harnessBlobs(root),
    };
    return verifyProducingRun({ ...bound, sourceRunUrl });
  };
}

// aggregateProblems checks every selected phase's provenance. For a cache
// record it never uses the record's own key: `recompute(row, record)` derives
// the key from this checkout, and `verifyRun(entry)` checks who wrote the
// entry. A `cache` record is refused outright where the cache is off: a hit
// can never stand in for a run the event requires.
export async function aggregateProblems(matrix, readRecord, { cacheAllowed, recompute, verifyRun }) {
  const problems = [];
  const include = matrix?.include;
  if (!Array.isArray(include)) return ['MATRIX has no include array'];
  for (const row of include) {
    const { provenance, entry } = readRecord(row.phase);
    if (provenance === undefined) {
      problems.push(`${row.phase}: no provenance record — its verdict's source is unknown`);
      continue;
    }
    if (provenance?.source === 'cache' && !cacheAllowed) {
      problems.push(`${row.phase}: a cache hit where the cache is off — this event requires a gremlins run`);
      continue;
    }
    if (provenance?.source !== 'cache') {
      const problem = validateProvenance(provenance, { phase: row.phase, threshold: row.efficacy });
      if (problem !== null) problems.push(`${row.phase}: ${problem}`);
      continue;
    }
    try {
      const expected = await recompute(row, provenance);
      if (!expected.cacheable) {
        problems.push(`${row.phase}: a cache hit on a leg that is not cacheable (${expected.reason})`);
        continue;
      }
      const problem = validateProvenance(provenance, { phase: row.phase, threshold: row.efficacy, entry, key: expected.key });
      if (problem !== null) {
        problems.push(`${row.phase}: ${problem}`);
        continue;
      }
      const runProblem = await verifyRun(entry);
      if (runProblem !== null) problems.push(`${row.phase}: cache entry's producing run fails verification: ${runProblem}`);
    } catch (cause) {
      problems.push(`${row.phase}: cannot verify the cache hit: ${cause instanceof Error ? cause.message : String(cause)}`);
    }
  }
  return problems;
}

function readJsonIfPresent(path) {
  return existsSync(path) ? JSON.parse(readFileSync(path, 'utf8')) : undefined;
}

export const PROVENANCE_FILE = 'provenance.json';
export const ENTRY_FILE = 'entry.json';
export const PROVENANCE_ARTIFACT_PREFIX = 'mutation-provenance-';

// provenanceDir finds a phase's record inside ITS OWN artifact. Each artifact
// holds `<phase>/…`; download-artifact nests several artifacts under their
// names, and extracts a lone artifact directly. A leg that writes another
// phase's directory into its own artifact lands under its own artifact name
// and is never read for the other phase.
export function provenanceDir(dir, phase, phaseCount) {
  const own = join(dir, `${PROVENANCE_ARTIFACT_PREFIX}${phase}`, phase);
  if (existsSync(own)) return own;
  const nested = existsSync(dir) && readdirSync(dir).some((n) => n.startsWith(PROVENANCE_ARTIFACT_PREFIX));
  if (phaseCount === 1 && !nested) return join(dir, phase);
  return own;
}

async function modeAggregate() {
  const matrix = JSON.parse(required('MATRIX'));
  const dir = required('PROVENANCE_DIR');
  const root = process.cwd();
  const count = matrix?.include?.length ?? 0;
  const read = (phase) => {
    const d = provenanceDir(dir, phase, count);
    return { provenance: readJsonIfPresent(join(d, PROVENANCE_FILE)), entry: readJsonIfPresent(join(d, ENTRY_FILE)) };
  };
  const verifyRun = producingRunVerifier(root);
  const problems = await aggregateProblems(matrix, read, {
    cacheAllowed: cacheEnabled(),
    recompute: (row, record) => {
      const { key, nondeterminism } = computeLegKey({ root, row, runner: record.runner });
      return { key, cacheable: nondeterminism.length === 0, reason: nondeterminism.join('; ') };
    },
    verifyRun: (entry) => verifyRun(entry.sourceRunUrl),
  });
  if (problems.length > 0) {
    for (const p of problems) error(`mutation provenance: ${p}`);
    process.exit(1);
  }
  const hits = matrix.include.filter((row) => read(row.phase).provenance.source === 'cache');
  notice(
    `mutation provenance: ${matrix.include.length} phase(s) accounted for — ` +
      `${hits.length} from a cache entry whose key was recomputed here and whose producing run was verified, ` +
      `${matrix.include.length - hits.length} from a gremlins run`,
  );
}

// MUTANT_PROVENANCE_FILE names the run that saved a per-mutant cache
// directory. gremlins reads only `<key[:2]>/<key>.json` entries under it.
export const MUTANT_PROVENANCE_FILE = 'provenance.json';
export const MUTANT_PROVENANCE_SCHEMA = 'cerberus-mutant-cache-provenance/v1';

function emptyDir(dir) {
  rmSync(dir, { recursive: true, force: true });
  mkdirSync(dir, { recursive: true });
}

function countEntries(dir) {
  if (!existsSync(dir)) return 0;
  return readdirSync(dir, { withFileTypes: true })
    .filter((d) => d.isDirectory())
    .reduce((n, d) => n + readdirSync(join(dir, d.name)).filter((f) => f.endsWith('.json')).length, 0);
}

// MUTANT_CACHE_KEY_STEM starts every per-mutant cache key. A key is
// `<stem><phase>-<mutant_salt>-<run id>-<run attempt>`: the phase and salt
// select what the entry may serve, the run id and attempt name the run attempt
// that saved it.
export const MUTANT_CACHE_KEY_STEM = 'mutation-mutants-';

// MUTANT_CACHE_MAX_CANDIDATES bounds how many of the newest matching entries
// mutant-pick verifies before it settles for a miss. Each completed candidate
// costs one contents call per harness file, plus one compare call and one more
// contents call per file that differs from the harness running now.
export const MUTANT_CACHE_MAX_CANDIDATES = 10;

export function mutantCacheKeyPrefix(phase, salt) {
  if (!/^[0-9a-f]{64}$/.test(String(salt))) throw new Error(`MUTANT_SALT must be a sha256 hex digest, got ${JSON.stringify(salt)}`);
  return `${MUTANT_CACHE_KEY_STEM}${phase}-${salt}-`;
}

// pullRequestCacheRef is the ref actions/cache scopes a pull_request run's
// entries to.
export function pullRequestCacheRef(prNumber) {
  return `refs/pull/${prNumber}/merge`;
}

export function runAttemptUrl(repo, runId, attempt) {
  return `https://github.com/${repo}/actions/runs/${runId}/attempts/${attempt}`;
}

function escapeRegExp(s) {
  return s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

// pickMutantCacheEntry chooses the per-mutant cache entry a leg restores: the
// newest entry under `prefix` in PR `prNumber`'s own cache scope whose
// producing run attempt, named by the key, passes `verifyRun(url)`. An entry
// of another ref, a key that names no run attempt, and this run attempt's own
// entry are never candidates. A refused candidate does not end the search, so
// an entry saved by a run still in progress gives way to an older entry of a
// completed run. `api(path)` returns parsed JSON or throws. Returns
// `{ key, sourceRunUrl, refused }`; `key` is null when nothing verifies.
export async function pickMutantCacheEntry({ repo, prNumber, prefix, runId, runAttempt, api, verifyRun, maxCandidates = MUTANT_CACHE_MAX_CANDIDATES }) {
  const ref = pullRequestCacheRef(prNumber);
  const query = new URLSearchParams({ ref, key: prefix, sort: 'created_at', direction: 'desc', per_page: String(GITHUB_PER_PAGE) });
  const listing = await api(`/repos/${repo}/actions/caches?${query}`);
  if (!Array.isArray(listing?.actions_caches)) throw new Error('the cache listing has no actions_caches array');
  const keyPattern = new RegExp(`^${escapeRegExp(prefix)}([0-9]+)-([0-9]+)$`);
  const own = `${runId}-${runAttempt}`;
  const candidates = listing.actions_caches
    .filter((c) => c?.ref === ref && typeof c.key === 'string')
    .map((c) => ({ key: c.key, created: Date.parse(c.created_at), m: c.key.match(keyPattern) }))
    .filter((c) => c.m !== null && `${c.m[1]}-${c.m[2]}` !== own && Number.isFinite(c.created))
    .sort((a, b) => b.created - a.created)
    .slice(0, maxCandidates);
  const refused = [];
  for (const c of candidates) {
    const sourceRunUrl = runAttemptUrl(repo, c.m[1], c.m[2]);
    const problem = await verifyRun(sourceRunUrl);
    if (problem === null) return { key: c.key, sourceRunUrl, refused };
    refused.push(`${c.key}: ${problem}`);
  }
  return { key: null, sourceRunUrl: null, refused };
}

// mutantVerifyProblem decides whether a restored per-mutant cache directory may
// be used. null means it may; a string says why it is discarded. The restore
// must have matched exactly the key mutant-pick chose, and the directory's
// provenance must name the run attempt mutant-pick verified through
// verifyProducingRun — the check the leg and the aggregator apply to a leg
// cache hit: a completed pull_request run of mutation.yml for this PR that ran
// a trusted harness.
export function mutantVerifyProblem({ provenance, restoredKey, pickedKey, pickedSourceRunUrl }) {
  if (!pickedKey || !pickedSourceRunUrl) return 'no entry was verified before the restore';
  if (restoredKey !== pickedKey) return `the restore matched ${JSON.stringify(restoredKey)}, not the verified ${JSON.stringify(pickedKey)}`;
  if (provenance === undefined) return 'the restored directory names no producing run';
  if (provenance === null || typeof provenance !== 'object') return 'the provenance record is not an object';
  if (provenance.schema !== MUTANT_PROVENANCE_SCHEMA) return `provenance schema ${JSON.stringify(provenance.schema)}`;
  if (provenance.sourceRunUrl !== pickedSourceRunUrl) {
    return `its provenance names ${JSON.stringify(provenance.sourceRunUrl)}, not the verified ${pickedSourceRunUrl}`;
  }
  return null;
}

async function modeMutantPick() {
  const prefix = mutantCacheKeyPrefix(required('PHASE'), required('MUTANT_SALT'));
  const runId = required('GITHUB_RUN_ID');
  const runAttempt = required('GITHUB_RUN_ATTEMPT');
  setOutput('save_key', `${prefix}${runId}-${runAttempt}`);
  setOutput('key', '');
  setOutput('source_run_url', '');
  if (!cacheEnabled() || String(process.env.KEY_CACHEABLE ?? '') !== 'true') {
    notice('per-mutant verdict cache OFF: the leg cache is off here, or this leg is not cacheable');
    return;
  }
  const repo = required('GITHUB_REPOSITORY');
  const prNumber = Number(required('PR_NUMBER'));
  const api = githubApi();
  let picked;
  try {
    picked = await pickMutantCacheEntry({
      repo,
      prNumber,
      prefix,
      runId,
      runAttempt,
      api,
      verifyRun: producingRunVerifier(process.cwd()),
    });
  } catch (cause) {
    notice(`per-mutant verdict cache: cannot choose an entry (${cause instanceof Error ? cause.message : String(cause)}); every mutant runs`);
    return;
  }
  for (const r of picked.refused) log(`per-mutant verdict cache: passing over ${r}`);
  if (picked.key === null) {
    notice(`per-mutant verdict cache: no entry of this PR has a verified producing run (${picked.refused.length} refused); every mutant runs`);
    return;
  }
  setOutput('key', picked.key);
  setOutput('source_run_url', picked.sourceRunUrl);
  notice(`per-mutant verdict cache: restoring ${picked.key}, producing run ${picked.sourceRunUrl} verified`);
}

async function modeMutantVerify() {
  const dir = required('DIR');
  if (!cacheEnabled() || String(process.env.KEY_CACHEABLE ?? '') !== 'true') {
    rmSync(dir, { recursive: true, force: true });
    notice('per-mutant verdict cache OFF: the leg cache is off here, or this leg is not cacheable');
    setOutput('enabled', 'false');
    return;
  }
  const restored = String(process.env.RESTORED_KEY ?? '').trim();
  if (restored === '') {
    emptyDir(dir);
    notice('per-mutant verdict cache: nothing restored; every mutant runs');
    setOutput('enabled', 'true');
    return;
  }
  const problem = mutantVerifyProblem({
    provenance: readJsonIfPresent(join(dir, MUTANT_PROVENANCE_FILE)),
    restoredKey: restored,
    pickedKey: String(process.env.PICKED_KEY ?? '').trim(),
    pickedSourceRunUrl: String(process.env.PICKED_SOURCE_RUN_URL ?? '').trim(),
  });
  if (problem !== null) {
    emptyDir(dir);
    notice(`per-mutant verdict cache: discarding ${restored}, ${problem}; every mutant runs`);
  } else {
    notice(`per-mutant verdict cache: ${countEntries(dir)} entries restored from ${restored}, producing run verified`);
  }
  setOutput('enabled', 'true');
}

function modeMutantSeal() {
  const dir = required('DIR');
  writeCreating(
    join(dir, MUTANT_PROVENANCE_FILE),
    `${JSON.stringify({ schema: MUTANT_PROVENANCE_SCHEMA, sourceRunUrl: required('RUN_URL') })}\n`,
  );
  notice(`per-mutant verdict cache: saving ${countEntries(dir)} entries`);
}

const modes = {
  key: modeKey,
  check: modeCheck,
  store: modeStore,
  aggregate: modeAggregate,
  'mutant-pick': modeMutantPick,
  'mutant-verify': modeMutantVerify,
  'mutant-seal': modeMutantSeal,
};

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  const mode = String(process.env.MODE ?? process.argv[2] ?? '').trim();
  try {
    if (!Object.hasOwn(modes, mode)) throw new Error(`MODE must be one of ${Object.keys(modes).join(', ')}`);
    await modes[mode]();
  } catch (cause) {
    error(`mutation-cache: ${cause instanceof Error ? cause.message : String(cause)}`);
    process.exit(1);
  }
}
