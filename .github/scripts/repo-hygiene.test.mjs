// repo-hygiene.test.mjs — node:test guard for the committed-artefact gate.
//
// Runs on the CHEAP forbid-skip lane (`node --test`) — no setup-node, no
// deps, no substrate — alongside the other discipline self-tests.
//
// A gate that has never been shown to FAIL is indistinguishable from a gate
// that does nothing, so the end-to-end tests below build a real throwaway git
// repository, plant the exact artefacts this gate exists to catch, and run
// the real CLI against it as a subprocess:
//
//   1. classifyBlob detects executables by magic and text by absence of NUL,
//      and honours the sniff-window bound.
//   2. diffAllowlist reports a stray root entry AND a rotted allow-list entry.
//   3. the CLI exits 0 on a clean fixture tree (both scans).
//   4. the CLI exits non-zero, with an ::error:: naming the offender, on a
//      fixture carrying a synthetic ELF blob.
//   5. the CLI exits non-zero, with an ::error:: naming the offender, on a
//      fixture carrying a stray root file.
//   6. loginActionUses matches the `uses:` step form and NOT prose naming the
//      Action, so the gate's own rationale stays writable.
//   7. the CLI exits non-zero, naming file:line, on a fixture workflow that
//      uses docker/login-action.
//   8. the CLI exits 0 on a fixture workflow that runs registry-login.mjs.
//   9. the root allow-list rejects a top-level `scripts/` directory.
//  10. scriptLanguage / stepLogicViolation classify Python and shell by
//      extension and by `#!` line, and accept shell only under test/,
//      bench/ and in .envrc.
//  11. the CLI exits non-zero, naming each offender, on a fixture carrying
//      Python and shell step logic, and exits 0 on the accepted places.
//
// The live tree is deliberately NOT asserted here: the workflow runs the real
// CLI against it in the two steps that follow this one, so duplicating that
// assertion would report one violation as three red steps and make a genuine
// artefact look like broken test infrastructure.
//
// Every byte sequence below is built from numeric literals rather than
// written as a raw character: a source file containing a literal NUL is
// itself a blob this gate rejects.

import { test } from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

import {
  ROOT_ALLOWLIST,
  classifyBlob,
  diffAllowlist,
  gitBinarySniffBytes,
  isLfsPointer,
  loginActionUses,
  rootEntriesOf,
  scriptLanguage,
  stepLogicViolation,
} from './repo-hygiene.mjs';

const HERE = dirname(fileURLToPath(import.meta.url));
const CLI = join(HERE, 'repo-hygiene.mjs');

// Every fixture file gets comment-shaped content: harmless as prose, and
// harmless when the fixture's allow-listed `.gitignore` / `.gitmodules`
// entries are parsed by git as the config files they are named after.
const fixtureContent = '# repo-hygiene fixture\n';

// A minimal ELF header — the exact shape of the artefact that motivated this
// gate (a compiled Go binary committed at the repository root).
function syntheticElf() {
  return Buffer.concat([Buffer.from([0x7f, 0x45, 0x4c, 0x46, 0x02, 0x01, 0x01]), Buffer.alloc(64)]);
}

// newFixtureRepo — a throwaway git repo whose root satisfies ROOT_ALLOWLIST
// exactly. Each allow-list entry is created as a plain file: the gate reduces
// tracked paths to their first path component, so a file named `internal`
// yields the same root entry a directory named `internal` would.
function newFixtureRepo() {
  const dir = mkdtempSync(join(tmpdir(), 'repo-hygiene-'));
  const run = (args) => {
    const res = spawnSync('git', args, { cwd: dir, encoding: 'utf8' });
    assert.equal(res.status, 0, `git ${args.join(' ')} failed: ${res.stderr}`);
  };
  run(['init', '--quiet']);
  for (const entry of ROOT_ALLOWLIST) writeFileSync(join(dir, entry), fixtureContent);
  run(['add', '-A']);
  return { dir, stage: () => run(['add', '-A']) };
}

function runGate(check, cwd) {
  const res = spawnSync(process.execPath, [CLI], {
    encoding: 'utf8',
    env: { ...process.env, CHECK: check, REPO_ROOT: cwd },
  });
  return { status: res.status, out: `${res.stdout}${res.stderr}` };
}

test('classifyBlob flags executables by magic, not by extension', () => {
  assert.deepEqual(classifyBlob(syntheticElf()), { binary: true, format: 'ELF' });
  assert.equal(classifyBlob(Buffer.from([0x4d, 0x5a, 0x90, 0x00])).format, 'PE / DOS executable');
  assert.equal(
    classifyBlob(Buffer.from([0xcf, 0xfa, 0xed, 0xfe, 0x0c])).format,
    'Mach-O (MH_CIGAM_64)',
  );
  assert.equal(
    classifyBlob(Buffer.from([0x00, 0x61, 0x73, 0x6d, 0x01])).format,
    'WebAssembly module',
  );
});

test('classifyBlob flags a magic-less blob carrying a NUL byte, and passes text', () => {
  // 'ab' NUL 'c' — no executable magic, but binary by git's own heuristic.
  assert.deepEqual(classifyBlob(Buffer.from([0x61, 0x62, 0x00, 0x63])), {
    binary: true,
    format: null,
  });
  assert.deepEqual(classifyBlob(Buffer.from('package main\n\n// ordinary source\n')), {
    binary: false,
    format: null,
  });
});

test('classifyBlob only sniffs the leading window (the bound is real)', () => {
  const beyond = Buffer.concat([Buffer.alloc(gitBinarySniffBytes, 0x61), Buffer.from([0x00])]);
  assert.equal(classifyBlob(beyond).binary, false, 'a NUL past the sniff window must not be read');
  const inside = Buffer.concat([Buffer.alloc(gitBinarySniffBytes - 1, 0x61), Buffer.from([0x00])]);
  assert.equal(classifyBlob(inside).binary, true, 'a NUL at the last sniffed byte must be read');
});

// A real oid: 64 lowercase hex characters, matching the spec's sha256 format.
const validOid = 'a'.repeat(64);
const validPointer = `version https://git-lfs.github.com/spec/v1\noid sha256:${validOid}\nsize 4\n`;

test('isLfsPointer accepts a well-formed three-line pointer body', () => {
  assert.equal(isLfsPointer(Buffer.from(validPointer)), true);
});

test('isLfsPointer rejects non-pointer content', () => {
  assert.equal(isLfsPointer(syntheticElf()), false);
  assert.equal(isLfsPointer(Buffer.from('version https://git-lfs.github.com/spec/v2\n')), false);
  assert.equal(isLfsPointer(Buffer.from('')), false);
});

test('isLfsPointer rejects a blob with just the version line and garbage after it', () => {
  // Finding: the old check only compared the FIRST line against the
  // preamble, so a blob committed directly (bypassing LFS) whose first line
  // happened to match was silently exempted regardless of what followed.
  assert.equal(
    isLfsPointer(Buffer.from('version https://git-lfs.github.com/spec/v1\nnot an oid line at all\n')),
    false,
  );
  assert.equal(
    isLfsPointer(Buffer.from('version https://git-lfs.github.com/spec/v1\n' + 'x'.repeat(500))),
    false,
  );
});

test('isLfsPointer rejects a malformed oid (wrong length, uppercase, or non-hex)', () => {
  assert.equal(
    isLfsPointer(Buffer.from('version https://git-lfs.github.com/spec/v1\noid sha256:abc\nsize 4\n')),
    false,
  );
  assert.equal(
    isLfsPointer(Buffer.from(`version https://git-lfs.github.com/spec/v1\noid sha256:${'A'.repeat(64)}\nsize 4\n`)),
    false,
  );
  assert.equal(
    isLfsPointer(
      Buffer.from(`version https://git-lfs.github.com/spec/v1\noid sha256:${'g'.repeat(64)}\nsize 4\n`),
    ),
    false,
  );
});

test('isLfsPointer rejects a malformed size line', () => {
  assert.equal(
    isLfsPointer(Buffer.from(`version https://git-lfs.github.com/spec/v1\noid sha256:${validOid}\nsize four\n`)),
    false,
  );
  assert.equal(
    isLfsPointer(Buffer.from(`version https://git-lfs.github.com/spec/v1\noid sha256:${validOid}\n`)),
    false,
  );
});

test('isLfsPointer rejects a valid-looking pointer with trailing content appended', () => {
  // The pointer body must be the object's ENTIRE content, not merely a
  // prefix of it — otherwise a forged blob could pad a real pointer with
  // extra bytes and still slip through.
  assert.equal(isLfsPointer(Buffer.from(validPointer + 'extra trailing content\n')), false);
});

test('diffAllowlist reports a stray root entry and a rotted allow-list entry', () => {
  const entries = rootEntriesOf(['internal/promql/lower.go', 'docs/engine.md', 'perf-profile']);
  const { unexpected, stale } = diffAllowlist(entries, ['internal', 'docs', 'Justfile']);
  assert.deepEqual(unexpected, ['perf-profile']);
  assert.deepEqual(stale, ['Justfile']);
});

test('diffAllowlist is silent on an exact match', () => {
  const entries = rootEntriesOf(['internal/a.go', 'docs/b.md']);
  assert.deepEqual(diffAllowlist(entries, ['internal', 'docs']), { unexpected: [], stale: [] });
});

test('the CLI passes on a clean fixture tree (both scans)', () => {
  const { dir } = newFixtureRepo();
  for (const check of ['binary', 'root-allowlist']) {
    const { status, out } = runGate(check, dir);
    assert.equal(status, 0, `CHECK=${check} must pass on a clean tree; got:\n${out}`);
    assert.match(out, /::notice::/, `CHECK=${check} must annotate the pass`);
  }
});

test('the CLI FAILS on a committed binary, naming the file and the format', () => {
  const { dir, stage } = newFixtureRepo();
  writeFileSync(join(dir, 'perf-profile'), syntheticElf());
  stage();
  const { status, out } = runGate('binary', dir);
  assert.notEqual(status, 0, `the binary scan must fail; got:\n${out}`);
  assert.match(out, /::error::/);
  assert.match(out, /perf-profile: ELF executable/);
});

test('the CLI admits the embedded WebAssembly module, fuzzing seeds and no other binary', () => {
  const wasm = Buffer.from([0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00]);
  const module = 'internal/xcerb/xcerb.wasm';
  const run = (path, content) => {
    const { dir, stage } = newFixtureRepo();
    rmSync(join(dir, path.split('/')[0]));
    mkdirSync(join(dir, dirname(path)), { recursive: true });
    writeFileSync(join(dir, path), content);
    stage();
    return runGate('binary', dir);
  };
  const seed = 'rust/fuzz/corpus/reader/seed';
  const data = Buffer.from([0x01, 0x00, 0x00]);
  for (const [path, content] of [[module, wasm], [seed, data]]) {
    const { status, out } = run(path, content);
    assert.equal(status, 0, `${path} must be admitted; got:\n${out}`);
  }
  const refused = [['internal/xcerb/other.wasm', wasm], [module, syntheticElf()], [seed, syntheticElf()], ['rust/data', data]];
  for (const [path, content] of refused) {
    const { status, out } = run(path, content);
    assert.notEqual(status, 0, `${path} must be refused`);
    assert.ok(out.includes(path), out);
  }
});

// An LFS-tracked path is SMUDGED back into real binary content in the
// working tree whenever the local git-lfs filter is active — the commit
// itself still holds the pointer text, only the checked-out copy on disk
// changes. Simulated here without git-lfs installed: stage and commit the
// pointer text (so the tracked OBJECT is the pointer), then overwrite the
// working-tree file with binary content afterwards, exactly matching what a
// real smudge filter produces relative to the object store.
test('the CLI PASSES on a working-tree-smudged LFS pointer (object store holds the pointer)', () => {
  const { dir, stage } = newFixtureRepo();
  const lfsPath = join(dir, 'perf-profile');
  writeFileSync(lfsPath, validPointer);
  stage();
  writeFileSync(lfsPath, syntheticElf());
  const { status, out } = runGate('binary', dir);
  assert.equal(status, 0, `an LFS pointer smudged to binary in the working tree must still pass; got:\n${out}`);
});

// A blob committed directly (bypassing the LFS filter entirely) whose first
// line happens to equal the pointer preamble, but whose object-store content
// is not a well-formed pointer, must still be caught by the binary gate —
// the whole point of finding #4's fix.
test('the CLI FAILS on a forged LFS-preamble blob that is not a real pointer', () => {
  const { dir, stage } = newFixtureRepo();
  const forgedPath = join(dir, 'perf-profile');
  writeFileSync(forgedPath, 'version https://git-lfs.github.com/spec/v1\nnot a real pointer body\n');
  stage();
  writeFileSync(forgedPath, syntheticElf());
  const { status, out } = runGate('binary', dir);
  assert.equal(status, 1, `a forged non-pointer blob must not be exempted; got:\n${out}`);
  assert.match(out, /perf-profile/);
});

// #1938: every scan used to read the tracked INDEX only (`git ls-files`),
// so a file present in the working tree but never `git add`-ed was invisible
// — the gate reported clean on content it would reject the instant the file
// was staged. Deliberately NOT calling stage() here is the point: these two
// cases pin that an UNTRACKED violation is still caught.
test('the CLI FAILS on an UNTRACKED binary, naming the file and the format (#1938)', () => {
  const { dir } = newFixtureRepo();
  writeFileSync(join(dir, 'perf-profile'), syntheticElf());
  const { status, out } = runGate('binary', dir);
  assert.notEqual(
    status,
    0,
    `the binary scan must fail on an untracked binary; a tracked-only regression would exit 0 here:\n${out}`,
  );
  assert.match(out, /::error::/);
  assert.match(out, /perf-profile: ELF executable/);
});

test('the CLI FAILS on a stray root file, naming it', () => {
  const { dir, stage } = newFixtureRepo();
  writeFileSync(join(dir, 'release-pr-body.md'), fixtureContent);
  stage();
  const { status, out } = runGate('root-allowlist', dir);
  assert.notEqual(status, 0, `the root scan must fail; got:\n${out}`);
  assert.match(out, /::error::/);
  assert.match(out, /release-pr-body\.md/);
});

test('the CLI FAILS on an UNTRACKED stray root file, naming it (#1938)', () => {
  const { dir } = newFixtureRepo();
  writeFileSync(join(dir, 'release-pr-body.md'), fixtureContent);
  const { status, out } = runGate('root-allowlist', dir);
  assert.notEqual(
    status,
    0,
    `the root scan must fail on an untracked stray file; a tracked-only regression would exit 0 here:\n${out}`,
  );
  assert.match(out, /::error::/);
  assert.match(out, /release-pr-body\.md/);
});

test('the CLI rejects an unknown CHECK rather than passing silently', () => {
  const { dir } = newFixtureRepo();
  const { status, out } = runGate('', dir);
  assert.notEqual(status, 0);
  assert.match(out, /unknown CHECK/);
});

// newWorkflowFixtureRepo — a throwaway repo carrying one workflow, tracked by
// default. Deliberately NOT newFixtureRepo(): that helper materialises every
// ROOT_ALLOWLIST entry as a plain FILE, so `.github` there is a file and
// could never hold `.github/workflows/*.yml`. The registry-login scan reads
// the workflow set in scope and ignores the rest of the root, so a minimal
// repo is both sufficient and honest about what the scan actually looks at.
// Pass `stage: false` to leave the workflow file untracked (#1938 case).
function newWorkflowFixtureRepo(workflowYaml, { stage = true } = {}) {
  const dir = mkdtempSync(join(tmpdir(), 'repo-hygiene-wf-'));
  const run = (args) => {
    const res = spawnSync('git', args, { cwd: dir, encoding: 'utf8' });
    assert.equal(res.status, 0, `git ${args.join(' ')} failed: ${res.stderr}`);
  };
  run(['init', '--quiet']);
  mkdirSync(join(dir, '.github', 'workflows'), { recursive: true });
  writeFileSync(join(dir, '.github', 'workflows', 'probe.yml'), workflowYaml);
  if (stage) run(['add', '-A']);
  return dir;
}

test('loginActionUses matches the step form and not prose naming the Action', () => {
  const source = [
    '# docker/login-action@v4 is banned here; this comment must stay legal.',
    '#   uses: docker/login-action@v4   <- indented inside a comment',
    'jobs:',
    '  a:',
    '    steps:',
    '      - uses: docker/login-action@v4',
    "      - uses: 'docker/login-action@v4'",
    '      - run: node .github/scripts/registry-login.mjs',
  ].join('\n');
  const hits = loginActionUses(source);
  assert.deepEqual(
    hits.map((h) => h.line),
    [6, 7],
    `only the two real step declarations are violations; got ${JSON.stringify(hits)}`,
  );
});

test('the CLI FAILS on a workflow that uses docker/login-action, naming file:line', () => {
  const dir = newWorkflowFixtureRepo(
    ['jobs:', '  a:', '    steps:', '      - uses: docker/login-action@v4', ''].join('\n'),
  );
  const { status, out } = runGate('registry-login', dir);
  assert.notEqual(status, 0, `the registry-login scan must fail; got:\n${out}`);
  assert.match(out, /::error::/);
  assert.match(out, /\.github\/workflows\/probe\.yml:4/);
  assert.match(out, /registry-login\.mjs/);
});

test('the CLI FAILS on an UNTRACKED workflow that uses docker/login-action (#1938)', () => {
  const dir = newWorkflowFixtureRepo(
    ['jobs:', '  a:', '    steps:', '      - uses: docker/login-action@v4', ''].join('\n'),
    { stage: false },
  );
  const { status, out } = runGate('registry-login', dir);
  assert.notEqual(
    status,
    0,
    `the registry-login scan must fail on an untracked workflow; a tracked-only regression would exit 0 here:\n${out}`,
  );
  assert.match(out, /::error::/);
  assert.match(out, /\.github\/workflows\/probe\.yml:4/);
});

test('the CLI PASSES on a workflow that runs the retrying login script', () => {
  const dir = newWorkflowFixtureRepo(
    [
      'jobs:',
      '  a:',
      '    steps:',
      '      - name: Log in to the image mirror (GHCR)',
      '        env:',
      '          REGISTRY: ghcr.io',
      '        run: node .github/scripts/registry-login.mjs',
      '',
    ].join('\n'),
  );
  const { status, out } = runGate('registry-login', dir);
  assert.equal(status, 0, `the registry-login scan must pass; got:\n${out}`);
});

// --- top-level scripts/ and CHECK=step-logic --------------------------------

test('the CLI FAILS on a top-level scripts/ directory, naming it', () => {
  const { dir, stage } = newFixtureRepo();
  rmSync(join(dir, 'scripts'), { force: true });
  mkdirSync(join(dir, 'scripts'));
  writeFileSync(join(dir, 'scripts', 'tool.mjs'), fixtureContent);
  stage();
  const { status, out } = runGate('root-allowlist', dir);
  assert.notEqual(status, 0, `a top-level scripts/ directory must fail the root scan; got:\n${out}`);
  assert.match(out, /::error::/);
  assert.match(out, /\(scripts\)/);
});

const shebang = (line) => Buffer.from(`${line}\necho hi\n`);
const noShebang = Buffer.from('plain text\n');

test('scriptLanguage recognises Python and shell by extension and by #! line', () => {
  assert.equal(scriptLanguage('a/tool.py', noShebang), 'Python');
  assert.equal(scriptLanguage('a/tool.sh', noShebang), 'shell');
  assert.equal(scriptLanguage('a/tool.bash', noShebang), 'shell');
  assert.equal(scriptLanguage('a/tool', shebang('#!/usr/bin/env python3')), 'Python');
  assert.equal(scriptLanguage('a/tool', shebang('#!/usr/bin/env -S python3.12 -u')), 'Python');
  assert.equal(scriptLanguage('a/tool', shebang('#!/bin/bash -eu')), 'shell');
  assert.equal(scriptLanguage('a/tool', shebang('#!/bin/sh')), 'shell');
  assert.equal(scriptLanguage('a/tool', shebang('#!/usr/bin/env zsh')), 'shell');
  assert.equal(scriptLanguage('a/tool.mjs', shebang('#!/usr/bin/env node')), null);
  assert.equal(scriptLanguage('a/.shellcheckrc', noShebang), null);
  assert.equal(scriptLanguage('a/doc.md', shebang('# not a shebang: #!/bin/sh')), null);
});

test('stepLogicViolation accepts shell only under test/, bench/ and in .envrc, and Python nowhere', () => {
  assert.equal(stepLogicViolation('test/e2e/seed/helper.sh', noShebang), null);
  assert.equal(stepLogicViolation('bench/histogram/run.sh', noShebang), null);
  assert.equal(stepLogicViolation('.envrc', shebang('#!/usr/bin/env bash')), null);
  assert.equal(stepLogicViolation('.github/scripts/tool.sh', noShebang), 'shell');
  assert.equal(stepLogicViolation('just/helper.sh', noShebang), 'shell');
  assert.equal(stepLogicViolation('internal/x/gen', shebang('#!/bin/bash')), 'shell');
  assert.equal(stepLogicViolation('testdata/helper.sh', noShebang), 'shell');
  assert.equal(stepLogicViolation('test/fixture/gen.py', noShebang), 'Python');
  assert.equal(stepLogicViolation('bench/x/plot.py', noShebang), 'Python');
  assert.equal(stepLogicViolation('.github/scripts/tool.mjs', noShebang), null);
});

// newTreeFixtureRepo — a throwaway repo holding exactly `files` (path ->
// content), tracked unless `stage` is false. The step-logic scan reads every
// file in scope and ignores the root allow-list, so a minimal tree is enough.
function newTreeFixtureRepo(files, { stage = true } = {}) {
  const dir = mkdtempSync(join(tmpdir(), 'repo-hygiene-step-'));
  const run = (args) => {
    const res = spawnSync('git', args, { cwd: dir, encoding: 'utf8' });
    assert.equal(res.status, 0, `git ${args.join(' ')} failed: ${res.stderr}`);
  };
  run(['init', '--quiet']);
  for (const [path, content] of Object.entries(files)) {
    mkdirSync(dirname(join(dir, path)), { recursive: true });
    writeFileSync(join(dir, path), content);
  }
  if (stage) run(['add', '-A']);
  return dir;
}

const acceptedShell = {
  '.envrc': '#!/usr/bin/env bash\nexport X=1\n',
  'bench/histogram/run.sh': '#!/usr/bin/env bash\necho bench\n',
  'test/e2e/seed/supervisor.sh': '#!/usr/bin/env bash\necho supervise\n',
  '.github/scripts/tool.mjs': '#!/usr/bin/env node\nconsole.log(1);\n',
};

test('the CLI passes step-logic on shell in the accepted places', () => {
  const { status, out } = runGate('step-logic', newTreeFixtureRepo(acceptedShell));
  assert.equal(status, 0, `accepted shell must pass; got:\n${out}`);
  assert.match(out, /::notice::/);
});

test('the CLI FAILS step-logic on Python and shell step logic, naming each file', () => {
  const dir = newTreeFixtureRepo({
    ...acceptedShell,
    'scripts/gen-coverage.py': 'print(1)\n',
    'just/helper.sh': 'echo hi\n',
    '.github/scripts/run-thing': '#!/bin/bash\necho hi\n',
  });
  const { status, out } = runGate('step-logic', dir);
  assert.notEqual(status, 0, `step logic in Python / shell must fail; got:\n${out}`);
  assert.match(out, /::error::3 Python \/ shell script/);
  assert.match(out, /scripts\/gen-coverage\.py: Python script/);
  assert.match(out, /just\/helper\.sh: shell script/);
  assert.match(out, /\.github\/scripts\/run-thing: shell script/);
  assert.doesNotMatch(out, /^(?:bench\/histogram\/run\.sh|test\/e2e\/seed\/supervisor\.sh|\.envrc):/m);
});

test('the CLI FAILS step-logic on an UNTRACKED Python script', () => {
  const dir = newTreeFixtureRepo({ 'tools/align.py': 'print(1)\n' }, { stage: false });
  const { status, out } = runGate('step-logic', dir);
  assert.notEqual(status, 0, `an untracked Python script must fail; got:\n${out}`);
  assert.match(out, /tools\/align\.py: Python script/);
});
