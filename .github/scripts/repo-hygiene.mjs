// repo-hygiene.mjs — the committed-artefact discipline gate.
//
// Two scans that together close one class: a build/scratch artefact gets
// `git add`-ed by accident and nobody notices, because nothing in CI ever
// looks at what the tree CONTAINS — only at whether it compiles and passes.
// A 2.3 MB compiled ELF binary and a generated release-PR-body scratch file
// both survived at the repository root that way.
//
//   CHECK=binary          No tracked blob may be a compiled binary /
//                         executable. Detection is by CONTENT, never by
//                         extension — the motivating artefact had no
//                         extension at all. A blob is rejected when its
//                         leading bytes carry a known executable magic
//                         (ELF / Mach-O / PE / WebAssembly / ar archive)
//                         or when the sniff window contains a NUL byte
//                         (the same heuristic git itself uses to classify
//                         a blob as binary). A path tracked through Git LFS
//                         is exempt in the only way that stays honest: the
//                         working-tree copy is SMUDGED back into real binary
//                         content whenever the local git-lfs filter is
//                         active, so a blob that reads as binary is
//                         re-checked against the object store (never
//                         smudged) and cleared only if that copy is itself a
//                         valid LFS pointer — a binary blob nobody routed
//                         through LFS still fails exactly as before.
//
//   CHECK=root-allowlist  The repository root is a curated surface. Every
//                         top-level tracked entry must appear in
//                         ROOT_ALLOWLIST below, and every ROOT_ALLOWLIST
//                         entry must still be tracked. The list is
//                         deliberately exhaustive rather than pattern-based
//                         (no blanket "dotfiles are fine" rule), so a stray
//                         `.perf-profile` is caught exactly like a stray
//                         `perf-profile`, and a root file that is deleted
//                         cannot leave a rotting entry behind.
//
//   CHECK=registry-login  No workflow step may `uses: docker/login-action`.
//                         That Action has no retry input, so a login that
//                         loses one handshake fails the job before it pulls
//                         anything — and because a mirror miss falls back to
//                         Docker Hub, a failed GHCR login is invisible to
//                         every consuming step. Registry logins go through
//                         `.github/scripts/registry-login.mjs`, which retries
//                         transport faults and refuses to retry a spent quota
//                         or a rejected credential. The scan matches the
//                         `uses:` form only, so prose that NAMES the Action
//                         (this comment included) stays legal.
//
//   CHECK=step-logic      Step logic is Node ESM (CLAUDE.md invariant 15):
//                         no file in scope may be a Python or shell script
//                         outside the places shell legitimately lives. A
//                         file is a script by its extension (`.py`, `.sh`,
//                         `.bash`) or, whatever its name, by a `#!` line
//                         naming a Python or POSIX-shell interpreter.
//                         Python is rejected everywhere. Shell is accepted
//                         only under `test/` and `bench/`, where a script is
//                         a helper of the harness it sits beside, and in
//                         `.envrc`, whose language direnv fixes. A top-level
//                         `scripts/` directory is rejected by root-allowlist.
//
// All four scans read their file set from `git ls-files`, restricted to the
// tracked INDEX plus every untracked-but-NOT-ignored working-tree path
// (`pathsInScope()` / `blobsInScope()` below) — so a `.gitignore`d path stays
// out of scope by construction (the companion fix for an artefact this gate
// catches is usually a `git rm` PLUS a .gitignore rule, and the ignore rule
// alone is what keeps it from coming back), but a file that merely has not
// been `git add`-ed yet does not. Reading the INDEX alone would miss exactly
// that case: a generator writes a new file and nobody has staged it, which is
// sound on CI (the runner checks out a committed tree) but a real gap for
// `node .github/scripts/repo-hygiene.mjs` run directly against a local
// working tree mid-edit (issue #1938).
//
// The gate fails CLOSED. A tracked blob whose content cannot be read is an
// error, not a pass: we retry it out of the object store via `git cat-file`
// and, failing that, exit non-zero rather than assume it is text.
//
// Env contract:
//   CHECK      one of: binary | root-allowlist | registry-login | step-logic
//              (required)
//   REPO_ROOT  optional; directory to scan (default: the process cwd, which
//              on a runner is the checkout root). The self-test points this
//              at a synthetic fixture repo to prove the gate FIRES.
//
// Exit codes: 0 = clean, 1 = a violation was found (or bad $CHECK).

import { closeSync, lstatSync, openSync, readFileSync, readSync } from 'node:fs';
import process from 'node:process';

import { capture, error, git, log, notice } from './lib/gh.mjs';
import { MODULE_PATH } from './rust-module.mjs';

// git classifies a blob as binary when a NUL byte appears in the leading
// block it sniffs (FIRST_FEW_BYTES in git's buffer_is_binary). Matching that
// window keeps this gate's verdict aligned with what `git diff` already
// reports as "Binary files differ", so the two never disagree.
export const gitBinarySniffBytes = 8000;

// Executable container magics, longest-first matching is unnecessary because
// no signature here is a prefix of another. Values are byte sequences at
// offset 0. `0xCAFEBABE` is shared by the Mach-O universal (fat) header and
// the Java class format — both are compiled output, so one label covers it.
const wasmFormat = 'WebAssembly module';
const executableMagics = [
  { name: 'ELF', bytes: [0x7f, 0x45, 0x4c, 0x46] },
  // Named by the Mach-O constant each on-disk byte order corresponds to;
  // "32/64-bit" alone would not say which of the two layouts is meant, and
  // MH_CIGAM_64 is the layout an ordinary arm64/x86_64 macOS binary has.
  { name: 'Mach-O (MH_MAGIC)', bytes: [0xfe, 0xed, 0xfa, 0xce] },
  { name: 'Mach-O (MH_MAGIC_64)', bytes: [0xfe, 0xed, 0xfa, 0xcf] },
  { name: 'Mach-O (MH_CIGAM)', bytes: [0xce, 0xfa, 0xed, 0xfe] },
  { name: 'Mach-O (MH_CIGAM_64)', bytes: [0xcf, 0xfa, 0xed, 0xfe] },
  { name: 'Mach-O universal / Java class', bytes: [0xca, 0xfe, 0xba, 0xbe] },
  { name: 'PE / DOS executable', bytes: [0x4d, 0x5a] },
  { name: wasmFormat, bytes: [0x00, 0x61, 0x73, 0x6d] },
  { name: 'ar archive / static library', bytes: [0x21, 0x3c, 0x61, 0x72, 0x63, 0x68, 0x3e] },
];

// Git index modes. Only regular blobs carry content this gate can sniff:
// a gitlink (160000) is a submodule pin with no blob in THIS repository,
// and a symlink (120000) stores its target path, not file content.
const modeRegularFile = '100644';
const modeExecutableFile = '100755';

// The complete set of tracked top-level entries. Adding a file or directory
// to the repository root is a deliberate act — it widens the surface every
// contributor sees first — so it goes through this list and a reviewer.
export const ROOT_ALLOWLIST = [
  // Dotfiles and dotdirs: tool configuration, enumerated rather than
  // wildcarded so a scratch artefact cannot hide behind a leading dot.
  '.claude',
  '.commitlintrc.json',
  '.dockerignore',
  '.editorconfig',
  '.envrc',
  '.gitattributes',
  '.github',
  '.gitignore',
  '.gitmodules',
  '.go-arch-lint.yml',
  '.golangci.yml',
  '.goreleaser.yml',
  '.gremlins.yaml',
  '.markdownlint.yaml',
  '.markdownlintignore',
  '.serena',
  // Project prose and policy.
  'ADOPTERS.md',
  'AGENTS.md',
  'CHANGELOG.md',
  'CLAUDE.md',
  'CODE_OF_CONDUCT.md',
  'CONTRIBUTING.md',
  'CONTRIBUTOR_LADDER.md',
  'GOVERNANCE.md',
  'LICENSE',
  'MAINTAINERS.md',
  'NOTICE',
  'README.md',
  'ROADMAP.md',
  'SECURITY.md',
  // Build, packaging, and task-runner entrypoints.
  'Dockerfile',
  'Dockerfile.local',
  'Justfile',
  'docker-compose.yml',
  'go.mod',
  'go.sum',
  'just',
  'lefthook.yml',
  // The pinned root npm toolchain: commitlint, which sits beside
  // .commitlintrc.json because commitlint resolves that config's `extends`
  // from the config's own directory, and ESLint with its flat config.
  'eslint.config.mjs',
  'package-lock.json',
  'package.json',
  'versions.yaml',
  // Source trees.
  'bench',
  'cmd',
  'compatibility',
  'deploy',
  'docs',
  'internal',
  'rust',
  'test',
];

// lfsPointerPattern — the exact three-line body of every valid Git LFS
// pointer file, in order, and nothing else
// (https://github.com/git-lfs/git-lfs/blob/main/docs/spec.md): the version
// preamble, an `oid sha256:<64 lowercase hex chars>` line, and a
// `size <digits>` line. A checked-out LFS-tracked path is SMUDGED back into
// real binary content in the working tree whenever the local git-lfs filter
// is active, but the git OBJECT itself always holds this pointer text — so
// scanBinary re-checks a working-tree read that looks binary against the
// object store before calling it a violation, and only an object that is
// genuinely not a valid pointer stays one.
//
// Matching all three lines (not just the version preamble) matters: a blob
// committed directly to the object store — bypassing the LFS filter
// entirely — whose first line happens to equal the preamble would otherwise
// be silently exempted from the binary-artefact gate by that first line
// alone, with everything after it ignored. Requiring a well-formed
// `oid`/`size` pair too, and requiring the pointer body to be the object's
// ENTIRE content (the trailing `$` anchor, unanchored by any flag, matches
// end-of-string only), narrows the forgeable surface to "reproduce a
// plausible-looking real pointer file", which a real `git lfs track` always
// does honestly anyway.
const lfsPointerPattern =
  /^version https:\/\/git-lfs\.github\.com\/spec\/v1\noid sha256:[0-9a-f]{64}\nsize [0-9]+\n$/;

// isLfsPointer — true when `head` is (up to the sniff window) exactly a
// valid LFS pointer body. A real pointer file is a little over 100 bytes,
// far under gitBinarySniffBytes, so `head` holds its true, untruncated
// content whenever it really is one. Exported for the self-test.
export function isLfsPointer(head) {
  return lfsPointerPattern.test(head.toString('utf8'));
}

// classifyBlob — decide whether a sniffed leading block is binary content.
// Returns { binary, format }: `format` names the magic when one matched and
// is null for the generic NUL-byte verdict. Exported for the self-test.
export function classifyBlob(head) {
  for (const magic of executableMagics) {
    if (head.length < magic.bytes.length) continue;
    let hit = true;
    for (let i = 0; i < magic.bytes.length; i++) {
      if (head[i] !== magic.bytes[i]) {
        hit = false;
        break;
      }
    }
    if (hit) return { binary: true, format: magic.name };
  }
  const window = head.subarray(0, gitBinarySniffBytes);
  if (window.includes(0x00)) return { binary: true, format: null };
  return { binary: false, format: null };
}

// rootEntriesOf — collapse tracked paths to their top-level component.
// Exported for the self-test.
export function rootEntriesOf(paths) {
  return new Set(paths.map((p) => p.split('/')[0]).filter((p) => p.length > 0));
}

// diffAllowlist — compare the live root against the curated list, in BOTH
// directions. `unexpected` is a stray entry nobody sanctioned; `stale` is an
// allow-list entry the tree no longer has, which would otherwise rot into a
// silent pre-approval for a future file of the same name. Exported for the
// self-test.
export function diffAllowlist(entries, allowlist) {
  const allowed = new Set(allowlist);
  const unexpected = [...entries].filter((e) => !allowed.has(e)).sort();
  const stale = [...allowed].filter((e) => !entries.has(e)).sort();
  return { unexpected, stale };
}

// loginActionUses — the `uses: docker/login-action` step declarations in one
// workflow's text, as [{ line, text }]. Anchored on `uses:` so that a comment
// or a doc paragraph naming the Action is not a violation: the gate is about
// what the workflow RUNS, not about what it is allowed to talk about. A gate
// that policed the word instead of the step would make its own rationale
// unwritable. Exported for the self-test.
export function loginActionUses(source) {
  const hits = [];
  const lines = source.split('\n');
  for (let i = 0; i < lines.length; i++) {
    if (/^\s*-?\s*uses:\s*['"]?docker\/login-action\b/.test(lines[i])) {
      hits.push({ line: i + 1, text: lines[i].trim() });
    }
  }
  return hits;
}

// Script file extensions, by language.
const scriptExtensions = { '.py': 'Python', '.sh': 'shell', '.bash': 'shell' };

// Interpreter names (the basename a `#!` line runs) by language.
const pythonInterpreter = /^python[\d.]*$/;
const shellInterpreter = /^(?:ba|da|k|z)?sh$/;

// shebangInterpreter — the basename of the program a `#!` line runs, looking
// through `env` (`#!/usr/bin/env -S python3` -> `python3`); null without one.
function shebangInterpreter(firstLine) {
  if (!firstLine.startsWith('#!')) return null;
  const words = firstLine.slice(2).trim().split(/\s+/);
  const base = (w) => w.slice(w.lastIndexOf('/') + 1);
  if (base(words[0]) !== 'env') return base(words[0]);
  return words.slice(1).find((w) => !w.startsWith('-')) ?? null;
}

// Where shell is accepted: the directory trees whose scripts are helpers of
// the harness they sit beside, and the one file whose language its tool fixes.
const shellTrees = ['test/', 'bench/'];
const shellFiles = ['.envrc'];

// scriptLanguage — 'Python', 'shell', or null for a file that is neither,
// judged by extension first and by the `#!` line of `head` otherwise.
// Exported for the self-test.
export function scriptLanguage(path, head) {
  const dot = path.lastIndexOf('.');
  const slash = path.lastIndexOf('/');
  if (dot > slash + 1) {
    const byExtension = scriptExtensions[path.slice(dot)];
    if (byExtension) return byExtension;
  }
  const interpreter = shebangInterpreter(head.toString('utf8').split('\n', 1)[0]);
  if (interpreter === null) return null;
  if (pythonInterpreter.test(interpreter)) return 'Python';
  if (shellInterpreter.test(interpreter)) return 'shell';
  return null;
}

// stepLogicViolation — the language of a script at `path` that is not
// allowed there, or null. Exported for the self-test.
export function stepLogicViolation(path, head) {
  const language = scriptLanguage(path, head);
  if (language === 'shell' && (shellFiles.includes(path) || shellTrees.some((t) => path.startsWith(t)))) {
    return null;
  }
  return language;
}

// pathsInScope — `git ls-files` restricted to CONTENT this gate should ever
// see: every tracked path (the git INDEX) PLUS every untracked path git
// itself would not ignore (`--others --exclude-standard`). `--exclude-standard`
// keeps `.gitignore`d paths out of scope exactly as before; only the
// untracked-but-NOT-ignored subset is newly in scope (issue #1938). Shared by
// the root-allowlist and registry-login scans, which only need paths.
function pathsInScope(pathspecs = []) {
  const res = git(['ls-files', '-z', '--cached', '--others', '--exclude-standard', '--', ...pathspecs]);
  if (res.status !== 0) {
    error(`git ls-files failed: ${res.stderr.trim()}`);
    process.exit(res.status);
  }
  return res.stdout.split('\0').filter((p) => p.length > 0);
}

// untrackedPaths — the `--others` half of pathsInScope() in isolation, as
// bare paths with no mode/sha (untracked paths carry no index record).
// blobsInScope() below is the only caller: it needs the tracked and
// untracked halves separately, because only the tracked half has a blob SHA
// to fall back on.
function untrackedPaths() {
  const res = git(['ls-files', '-z', '--others', '--exclude-standard']);
  if (res.status !== 0) {
    error(`git ls-files failed: ${res.stderr.trim()}`);
    process.exit(res.status);
  }
  return res.stdout.split('\0').filter((p) => p.length > 0);
}

// blobsInScope — [{ mode, sha, path }] for every entry that carries
// sniffable content: every tracked blob (`git ls-files -s`, mode + blob SHA)
// PLUS every untracked-but-not-ignored working-tree file (`sha: null` — the
// working tree is the ONLY source of its content, since it was never
// written to the object store). Submodule gitlinks and symlinks are dropped
// for the tracked half (they have no blob in this repository / store a
// path, not content); an untracked symlink is dropped the same way, by
// `lstat`ing it directly since it carries no index mode to read.
function blobsInScope() {
  const res = git(['ls-files', '-s', '-z']);
  if (res.status !== 0) {
    error(`git ls-files failed: ${res.stderr.trim()}`);
    process.exit(res.status);
  }
  const out = [];
  const tracked = new Set();
  for (const record of res.stdout.split('\0')) {
    if (record.length === 0) continue;
    // Format: `<mode> <sha> <stage>\t<path>`
    const tab = record.indexOf('\t');
    if (tab < 0) {
      error(`git ls-files produced an unparseable record: ${JSON.stringify(record)}`);
      process.exit(1);
    }
    const [mode, sha] = record.slice(0, tab).split(/\s+/);
    const path = record.slice(tab + 1);
    tracked.add(path);
    out.push({ mode, sha, path });
  }
  for (const path of untrackedPaths()) {
    if (tracked.has(path)) continue; // defensive; --others never reports a tracked path
    let stat;
    try {
      stat = lstatSync(path);
    } catch {
      continue; // vanished between the listing and the stat — nothing left to scan
    }
    if (!stat.isFile()) continue; // symlink (or anything else that isn't a plain file)
    out.push({ mode: modeRegularFile, sha: null, path });
  }
  return out;
}

// readHead — the leading sniff block of a blob in scope. Prefers the working
// tree (one bounded read, no subprocess) and falls back to the object store
// when the file is absent or unreadable there AND a blob SHA exists to read
// it from — an untracked entry (`sha: null`) has no object-store copy at
// all, so the working tree is its only possible source. Exits non-zero if no
// route yields content: an unreadable entry is a gate failure, never an
// implicit pass.
function readHead({ sha, path }) {
  const buf = Buffer.alloc(gitBinarySniffBytes);
  try {
    const fd = openSync(path, 'r');
    try {
      const n = readSync(fd, buf, 0, gitBinarySniffBytes, 0);
      return buf.subarray(0, n);
    } finally {
      closeSync(fd);
    }
  } catch {
    // Fall through to the object store: a tracked path can legitimately be
    // missing from the working tree (sparse checkout, mid-rebase).
  }
  if (!sha) {
    error(`repo-hygiene: cannot read untracked file ${path} from the working tree — refusing to classify it as text`);
    process.exit(1);
  }
  const res = capture('git', ['cat-file', 'blob', sha], { encoding: 'buffer' });
  if (res.status !== 0) {
    error(
      `repo-hygiene: cannot read tracked blob ${path} (${sha}) from the working tree or the object store — ` +
        `refusing to classify it as text`,
    );
    process.exit(1);
  }
  return res.stdout.subarray(0, gitBinarySniffBytes);
}

// readObjectStore — the same bounded read readHead() falls back to, exposed
// directly so scanBinary can re-check a blob that read as binary from a
// (possibly LFS-smudged) working tree against what git actually tracks.
function readObjectStore(sha) {
  const res = capture('git', ['cat-file', 'blob', sha], { encoding: 'buffer' });
  if (res.status !== 0) {
    error(`repo-hygiene: cannot read tracked blob (${sha}) from the object store — refusing to classify it as text`);
    process.exit(1);
  }
  return res.stdout.subarray(0, gitBinarySniffBytes);
}

// FUZZ_CORPUS — the seeds of rust/fuzz's targets, which are encoded blocks of
// rows: input data, so only an executable among them is build output.
const FUZZ_CORPUS = 'rust/fuzz/corpus/';

// isSanctionedBinary — whether a tracked binary belongs in the tree: a fuzzing
// seed, or the one build product that is committed, the module internal/xcerb
// embeds, which rust-module.mjs rebuilds from rust/ in CI and compares.
function isSanctionedBinary(path, format) {
  return (path === MODULE_PATH && format === wasmFormat) || (path.startsWith(FUZZ_CORPUS) && format === null);
}

function scanBinary() {
  const violations = [];
  for (const entry of blobsInScope()) {
    if (entry.mode !== modeRegularFile && entry.mode !== modeExecutableFile) continue;
    let { binary, format } = classifyBlob(readHead(entry));
    // A working-tree read that looks binary might be an LFS-smudged file —
    // re-check what git actually tracks (the object store, never smudged)
    // before calling it a violation. Untracked entries have no object store
    // copy (`sha: null`) and cannot be LFS-smudged in the first place.
    if (binary && entry.sha && isLfsPointer(readObjectStore(entry.sha))) {
      binary = false;
    }
    if (binary && !isSanctionedBinary(entry.path, format)) violations.push({ path: entry.path, format });
  }
  if (violations.length > 0) {
    for (const v of violations) {
      log(`${v.path}: ${v.format ? `${v.format} executable` : 'binary content (NUL byte in the leading block)'}`);
    }
    error(
      `${violations.length} compiled binary / binary artefact is tracked in git. Build output is never committed: ` +
        `\`git rm --cached\` the file, add the path to .gitignore so it cannot come back, and build it from source ` +
        `via the Justfile recipe that produces it.`,
    );
    process.exit(1);
  }
  notice('repo-hygiene: no tracked binary artefacts');
}

function scanRootAllowlist() {
  const entries = rootEntriesOf(pathsInScope());
  const { unexpected, stale } = diffAllowlist(entries, ROOT_ALLOWLIST);
  for (const e of unexpected) log(`${e}: untracked-by-policy entry at the repository root`);
  for (const e of stale) log(`${e}: allow-listed root entry that is no longer tracked`);
  if (unexpected.length > 0 || stale.length > 0) {
    const parts = [];
    if (unexpected.length > 0) {
      parts.push(
        `${unexpected.length} entry/entries at the repository root are not on the allow-list (${unexpected.join(', ')}). ` +
          `The root is a curated surface: if this is build/scratch output, delete it and add a .gitignore rule; ` +
          `if it genuinely belongs at the root, add it to ROOT_ALLOWLIST in .github/scripts/repo-hygiene.mjs.`,
      );
    }
    if (stale.length > 0) {
      parts.push(
        `${stale.length} ROOT_ALLOWLIST entry/entries no longer exist (${stale.join(', ')}); ` +
          `drop them from the list so it cannot pre-approve a future file of the same name.`,
      );
    }
    error(parts.join(' '));
    process.exit(1);
  }
  notice(`repo-hygiene: repository root matches the allow-list (${ROOT_ALLOWLIST.length} entries)`);
}

function scanRegistryLogin() {
  const workflows = pathsInScope(['.github/workflows'])
    .filter((p) => p.endsWith('.yml') || p.endsWith('.yaml'))
    .sort();
  const violations = [];
  for (const path of workflows) {
    for (const hit of loginActionUses(readFileSync(path, 'utf8'))) {
      violations.push({ path, ...hit });
    }
  }
  if (violations.length > 0) {
    for (const v of violations) log(`${v.path}:${v.line}: ${v.text}`);
    error(
      `${violations.length} workflow step(s) use docker/login-action, which has no retry input. A login that loses ` +
        `one handshake fails the job before it pulls anything, and a failed GHCR login is silent at the point of ` +
        `use because a mirror miss falls back to Docker Hub. Replace the step with ` +
        `\`run: node .github/scripts/registry-login.mjs\`, passing REGISTRY (blank for Docker Hub), USERNAME and ` +
        `PASSWORD as env.`,
    );
    process.exit(1);
  }
  notice(`repo-hygiene: no workflow uses docker/login-action (${workflows.length} workflows scanned)`);
}

function scanStepLogic() {
  const violations = [];
  let scanned = 0;
  for (const entry of blobsInScope()) {
    if (entry.mode !== modeRegularFile && entry.mode !== modeExecutableFile) continue;
    scanned++;
    const language = stepLogicViolation(entry.path, readHead(entry));
    if (language) violations.push({ path: entry.path, language });
  }
  if (violations.length > 0) {
    for (const v of violations) log(`${v.path}: ${v.language} script`);
    error(
      `${violations.length} Python / shell script(s) outside the places shell is accepted (test/, bench/, .envrc). ` +
        `Step logic — a workflow step or a Justfile recipe body — is dependency-light Node ESM in ` +
        `.github/scripts/*.mjs (CLAUDE.md invariant 15, .github/scripts/README.md); port the script there and ` +
        `run it with \`node .github/scripts/<name>.mjs\`.`,
    );
    process.exit(1);
  }
  notice(`repo-hygiene: no Python / shell step logic outside test/, bench/ and .envrc (${scanned} files scanned)`);
}

function isMain() {
  const invoked = process.argv[1] || '';
  return invoked.endsWith('repo-hygiene.mjs');
}

if (isMain()) {
  const root = process.env.REPO_ROOT;
  if (root) process.chdir(root);
  const CHECK = process.env.CHECK || '';
  switch (CHECK) {
    case 'binary':
      scanBinary();
      break;
    case 'root-allowlist':
      scanRootAllowlist();
      break;
    case 'registry-login':
      scanRegistryLogin();
      break;
    case 'step-logic':
      scanStepLogic();
      break;
    default:
      error(
        `repo-hygiene.mjs: unknown CHECK="${CHECK}" (expected one of: binary, root-allowlist, registry-login, step-logic)`,
      );
      process.exit(1);
  }
  process.exit(0);
}
