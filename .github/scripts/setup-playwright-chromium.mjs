// setup-playwright-chromium.mjs — put Playwright's chromium browser and the OS
// packages it needs on an e2e runner, for
// .github/actions/setup-playwright-browsers.
//
// The OS packages never need a remote apt source when they are already on
// hand. `install` mode works through these steps, stopping at the first that
// leaves every package installed:
//
//   1. Read Playwright's own package list for this host (packagesFromAptArgs:
//      `install-deps --dry-run` with an `apt-get` shim that records its
//      arguments) and drop every package dpkg already has installed. Nothing
//      left means no apt command runs at all.
//   2. Install what is left from the staged .debs, by path, with every apt
//      source switched off for that one command (offlineAptOptions): apt
//      resolves against the installed packages and the files it is given,
//      and fails rather than fetch.
//   3. Only when the staged .debs cannot finish the job: `apt-get update`,
//      whose failure is reported and tolerated, then `apt-get install` of the
//      missing names, each under an attempt timeout, retried with backoff.
//
// After an install, the .deb of every package that install added or changed,
// at its installed version, is copied from apt's archive cache into the
// staging directory, which actions/cache saves when its key missed.
//
// `plan` mode computes the missing set alone and derives the staging cache
// key from it, so the staged set is keyed on exactly the packages this runner
// image lacks.
//
// USAGE
//   node .github/scripts/setup-playwright-chromium.mjs plan
//   node .github/scripts/setup-playwright-chromium.mjs install
//
// ENV CONTRACT
//   PLAYWRIGHT_DIR    — directory holding the installed Playwright npm
//                       package (`npx playwright` runs there). Default: cwd.
//   APT_STAGING_DIR   — directory of staged .deb files. Default
//                       ~/.cache/apt-archives-chromium, the path the action
//                       caches.
//   BROWSER_CACHE_HIT — `true` when the browser binaries were restored from
//                       cache; anything else downloads chromium (install).
//   APT_ARCHIVES_DIR  — apt's download cache. Default /var/cache/apt/archives.
//   GITHUB_OUTPUT     — plan mode writes `apt_cache_key` (empty when nothing
//                       is missing).
//
// Exit: 0 once chromium and every OS package it needs are installed (install)
// or the plan is written (plan); 1 otherwise.

import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { chmodSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import { homedir, tmpdir } from 'node:os';
import { join } from 'node:path';
import process from 'node:process';
import { pathToFileURL } from 'node:url';

import { error, log, notice, setOutput, warning } from './lib/gh.mjs';
import { sleepSeconds } from './lib/registry.mjs';

export const browser = 'chromium';

// One apt command's deadline. apt can stall rather than fail (`Ign:` lines
// for 20+ minutes against a stuck mirror), so a hung attempt has to be killed
// before it can be retried.
export const aptAttemptTimeoutSeconds = 240;
export const aptAttempts = 3;
// Attempt N of either loop sleeps N × this before the next attempt.
export const backoffStepSeconds = 10;
// The browser download is itself normally ~15 minutes from the Microsoft CDN,
// so a shorter deadline would kill a slow-but-healthy first download.
export const browserAttemptTimeoutSeconds = 1200;
export const browserAttempts = 2;
// GNU timeout's exit status when the deadline killed the command.
const timedOutStatus = 124;
const cacheKeyHashChars = 16;
const defaultArchivesDir = '/var/cache/apt/archives';
const osReleasePath = '/etc/os-release';
const shimArgsFileEnv = 'PLAYWRIGHT_APT_GET_ARGS_FILE';
const stdoutMaxBuffer = 64 * 1024 * 1024;

// realRunner — run a command; `capture` returns its stdout instead of
// streaming it. Every collaborator below takes the runner as a parameter so
// the suite drives them against a fake apt and dpkg.
export function realRunner(cmd, args, { capture = false, cwd, env } = {}) {
  const res = spawnSync(cmd, args, {
    cwd,
    env: env ?? process.env,
    encoding: 'utf8',
    maxBuffer: stdoutMaxBuffer,
    stdio: capture ? ['ignore', 'pipe', 'inherit'] : 'inherit',
  });
  if (res.error) return { status: 127, stdout: '' };
  return { status: res.status ?? 1, stdout: res.stdout ?? '' };
}

// The `apt-get` Playwright's dry run finds first on PATH: it writes its
// arguments, one per line, to the file named by shimArgsFileEnv, and prints
// nothing, so Playwright reports nothing missing and exits 0.
export const aptGetShim = `#!/bin/sh\nprintf '%s\\n' "$@" > "$${shimArgsFileEnv}"\n`;

// packagesFromAptArgs — the package names in an `apt-get install …` argv as
// Playwright's dry run passes it (`install -s --no-install-recommends <pkg>…`).
// Any other argv yields none, which the caller treats as an unknown list.
export function packagesFromAptArgs(args) {
  const words = args.filter((a) => a !== '');
  if (words[0] !== 'install') return [];
  return words.slice(1).filter((a) => !a.startsWith('-'));
}

// playwrightPackages — the OS packages the pinned Playwright requires for
// chromium on this host, as Playwright itself selects them (its own platform
// detection and per-distribution table). Throws when the list cannot be read:
// an unknown list must stop the step, never read as "nothing required".
export function playwrightPackages({ runner, playwrightDir }) {
  const dir = mkdtempSync(join(tmpdir(), 'pw-apt-shim-'));
  try {
    writeFileSync(join(dir, 'apt-get'), aptGetShim);
    chmodSync(join(dir, 'apt-get'), 0o755);
    const argsFile = join(dir, 'args');
    const res = runner('npx', ['playwright', 'install-deps', '--dry-run', browser], {
      capture: true,
      cwd: playwrightDir,
      env: { ...process.env, PATH: `${dir}:${process.env.PATH ?? ''}`, [shimArgsFileEnv]: argsFile },
    });
    const packages = existsSync(argsFile) ? packagesFromAptArgs(readFileSync(argsFile, 'utf8').split('\n')) : [];
    if (res.status !== 0 || packages.length === 0) {
      throw new Error(
        `could not read Playwright's ${browser} OS package list: \`npx playwright install-deps --dry-run ${browser}\` ` +
          `exited ${res.status} and passed apt-get ${packages.length} package(s). Playwright either has no package ` +
          'table for this host or no longer runs apt-get for its dry run.',
      );
    }
    return packages;
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

// parseDpkgStatus — `dpkg-query -W -f '${Package}\t${Architecture}\t${Version}\t${db:Status-Abbrev}\n'`
// output as a Map from package name to its entries. An entry is installed
// when the status abbreviation's second letter (the package state) is `i`.
export function parseDpkgStatus(text) {
  const byName = new Map();
  for (const line of text.split('\n')) {
    const [name, arch, version, status] = line.split('\t');
    if (!name || !status) continue;
    const entry = { name, arch, version, installed: status[1] === 'i' };
    byName.set(name, [...(byName.get(name) ?? []), entry]);
  }
  return byName;
}

export const dpkgQueryFormat = '${Package}\t${Architecture}\t${Version}\t${db:Status-Abbrev}\n';

export function dpkgStatus(runner) {
  const res = runner('dpkg-query', ['-W', '-f', dpkgQueryFormat], { capture: true });
  if (res.status !== 0) throw new Error(`dpkg-query exited ${res.status}`);
  return parseDpkgStatus(res.stdout);
}

function isInstalled(status, name) {
  return (status.get(name) ?? []).some((e) => e.installed);
}

export function missingPackages(required, status) {
  return required.filter((name) => !isInstalled(status, name));
}

// debFileName — the name apt gives a downloaded archive: `<name>_<version>_<arch>.deb`
// with the version's epoch colon escaped as `%3a`. The `<arch>` apt writes can
// be an architecture variant of the one dpkg records (`amd64v3` for `amd64`
// on a runner image that enables the variant), so a lookup goes through
// debMatches rather than this name.
export function debFileName(name, version, arch) {
  return `${name}_${version.replaceAll(':', '%3a')}_${arch}.deb`;
}

// parseDebFileName — the inverse of debFileName, or null for a name that is
// not one. A package name never contains `_`, so the split is unambiguous.
export function parseDebFileName(file) {
  const m = /^([^_]+)_([^_]+)_([^_]+)\.deb$/.exec(file);
  if (!m) return null;
  return { name: m[1], version: m[2].replaceAll('%3a', ':'), arch: m[3], file };
}

export function listDebs(dir) {
  if (!existsSync(dir)) return [];
  return readdirSync(dir)
    .map(parseDebFileName)
    .filter((d) => d !== null)
    .map((d) => ({ ...d, path: join(dir, d.file) }));
}

// archMatches — whether a .deb named for fileArch is the build of a package
// dpkg records as dpkgArch: the same architecture, or a variant of it.
export function archMatches(dpkgArch, fileArch) {
  return fileArch === dpkgArch || fileArch.startsWith(dpkgArch);
}

function debMatches(deb, name, version, arch) {
  return deb.name === name && deb.version === version && archMatches(arch, deb.arch);
}

function versionGreater(runner, a, b) {
  return runner('dpkg', ['--compare-versions', a, 'gt', b], { capture: true }).status === 0;
}

// offlineInstallSet — the staged .debs to hand apt: one per package, for a
// package that is not installed or is installed at a lower version than the
// staged one. A staged .deb at or below the installed version is left out
// (apt would refuse the downgrade). A package staged at more than one version
// is left out too: apt has no basis to choose between them, and the network
// path installs it instead.
export function offlineInstallSet({ runner, staged, status, missing }) {
  const byName = new Map();
  for (const deb of staged) byName.set(deb.name, [...(byName.get(deb.name) ?? []), deb]);
  const paths = [];
  const ambiguous = [];
  for (const [name, debs] of byName) {
    if (debs.length > 1) {
      ambiguous.push(name);
      continue;
    }
    const [deb] = debs;
    const installed = (status.get(name) ?? []).filter((e) => e.installed && archMatches(e.arch, deb.arch));
    if (installed.length === 0 || installed.every((e) => versionGreater(runner, deb.version, e.version))) {
      paths.push(deb.path);
    }
  }
  const stagedNames = new Set(staged.filter((d) => !ambiguous.includes(d.name)).map((d) => d.name));
  return { paths, ambiguous, uncovered: missing.filter((name) => !stagedNames.has(name)) };
}

// stageChangedPackages — copy into the staging directory the .deb of every
// package an install added or changed, at its installed version, so the next
// run can install the same set offline. A .deb already staged is left alone.
// The copy reads apt's world-readable archive cache as the runner user, so the
// staged files stay readable to actions/cache's unprivileged save step.
export function stageChangedPackages({ before, after, archivesDir, stagingDir }) {
  mkdirSync(stagingDir, { recursive: true });
  const staged = listDebs(stagingDir);
  const archived = listDebs(archivesDir);
  const copied = [];
  const unstaged = [];
  for (const [name, entries] of after) {
    for (const entry of entries) {
      if (!entry.installed) continue;
      const prior = (before.get(name) ?? []).find((e) => e.installed && e.arch === entry.arch);
      if (prior && prior.version === entry.version) continue;
      if (staged.some((d) => debMatches(d, name, entry.version, entry.arch))) continue;
      const deb = archived.find((d) => debMatches(d, name, entry.version, entry.arch));
      if (deb) {
        copyFileSync(deb.path, join(stagingDir, deb.file));
        copied.push(deb.file);
      } else {
        unstaged.push(debFileName(name, entry.version, entry.arch));
      }
    }
  }
  return { copied, unstaged };
}

// cleanAptState — undo what a killed apt attempt leaves behind. `timeout`
// signals its own process group, but sudo runs apt-get on a fresh pty, so a
// killed attempt can leave apt-get running and holding /var/lib/apt's locks;
// the next attempt then fails at once with "Could not get lock" instead of
// getting a clean retry. Kill the survivors, drop the locks, and let dpkg
// finish configuring whatever the killed attempt half-installed. The
// bracketed patterns keep pkill from matching its own sudo parent.
export function cleanAptState(runner) {
  runner('sudo', ['pkill', '-9', '-f', '[a]pt-get|/usr/lib/[a]pt/methods'], { capture: true });
  runner('sudo', ['rm', '-f', '/var/lib/apt/lists/lock', '/var/cache/apt/archives/lock', '/var/lib/dpkg/lock', '/var/lib/dpkg/lock-frontend'], {
    capture: true,
  });
  runner('sudo', ['dpkg', '--configure', '-a'], { capture: true });
}

function aptGet(runner, args) {
  return runner('timeout', [String(aptAttemptTimeoutSeconds), 'sudo', 'apt-get', ...args]);
}

// offlineAptOptions — apt options that leave apt no source to fetch from: no
// sources.list, and an empty sources.list.d. `--no-download` cannot do this
// job: apt 3 rejects every local .deb under it ("Internal Error, Pathname to
// install is not absolute").
export function offlineAptOptions(emptyDir) {
  return ['-o', 'Dir::Etc::SourceList=/dev/null', '-o', `Dir::Etc::SourceParts=${emptyDir}`];
}

function offlineInstall(runner, paths) {
  const emptyDir = mkdtempSync(join(tmpdir(), 'apt-no-sources-'));
  try {
    return aptGet(runner, ['install', '-y', '--no-install-recommends', ...offlineAptOptions(emptyDir), ...paths]);
  } finally {
    rmSync(emptyDir, { recursive: true, force: true });
  }
}

function describeExit(status, seconds) {
  return status === timedOutStatus ? `timed out after ${seconds}s` : `exited ${status}`;
}

// networkInstall — `apt-get update` then `apt-get install` of the missing
// names, retried. The update and the install each get their own deadline, and
// an update that fails or is killed by its deadline does not end the attempt:
// apt keeps the indexes that did refresh and the image's own for the sources
// that did not, so one dead or stalled source only matters if a missing
// package is reachable through it alone, which the install then reports.
function networkInstall({ runner, sleep, missing }) {
  for (let attempt = 1; attempt <= aptAttempts; attempt++) {
    const update = aptGet(runner, ['update']);
    if (update.status !== 0) {
      warning(
        `apt-get update ${describeExit(update.status, aptAttemptTimeoutSeconds)}: at least one apt source did not refresh. ` +
          'Installing from the indexes that did, and the image’s own for the rest.',
      );
      cleanAptState(runner);
    }
    const install = aptGet(runner, [
      'install',
      '-y',
      '--no-install-recommends',
      '-o',
      'APT::Keep-Downloaded-Packages=true',
      ...missing,
    ]);
    if (install.status === 0) return true;
    log(`apt-get install attempt ${attempt}/${aptAttempts} ${describeExit(install.status, aptAttemptTimeoutSeconds)}`);
    cleanAptState(runner);
    if (attempt < aptAttempts) sleep(attempt * backoffStepSeconds);
  }
  return false;
}

// installOsDeps — make every OS package Playwright requires for chromium
// installed, by the cheapest route that works (see the header). Returns
// { ok, route } with route `installed`, `offline` or `network`.
export function installOsDeps({ runner, sleep = sleepSeconds, playwrightDir, stagingDir, archivesDir = defaultArchivesDir }) {
  const required = playwrightPackages({ runner, playwrightDir });
  const before = dpkgStatus(runner);
  const missing = missingPackages(required, before);
  if (missing.length === 0) {
    notice(`Every ${browser} OS package Playwright requires is already installed; no apt source contacted.`);
    return { ok: true, route: 'installed' };
  }
  log(`Missing ${browser} OS packages (${missing.length}): ${missing.join(' ')}`);

  const finish = (route) => {
    const after = dpkgStatus(runner);
    const still = missingPackages(required, after);
    if (still.length > 0) return { ok: false, route, still };
    const { copied, unstaged } = stageChangedPackages({ before, after, archivesDir, stagingDir });
    if (copied.length > 0) log(`Staged ${copied.length} .deb(s) for the next run.`);
    if (unstaged.length > 0) {
      warning(`Installed packages with no .deb in apt's archive cache to stage; the next run fetches them: ${unstaged.join(' ')}`);
    }
    return { ok: true, route };
  };

  const offline = offlineInstallSet({ runner, staged: listDebs(stagingDir), status: before, missing });
  if (offline.ambiguous.length > 0) {
    warning(`Staged at more than one version, so not installed offline: ${offline.ambiguous.join(' ')}`);
  }
  if (offline.uncovered.length === 0 && offline.paths.length > 0) {
    const res = offlineInstall(runner, offline.paths);
    if (res.status === 0) {
      const done = finish('offline');
      if (done.ok) {
        notice(`Installed ${missing.length} missing ${browser} OS package(s) from ${offline.paths.length} staged .deb(s); no apt source contacted.`);
        return done;
      }
    }
    warning(
      `Installing from the staged .debs ${describeExit(res.status, aptAttemptTimeoutSeconds)} or left packages missing; ` +
        'falling back to the apt sources.',
    );
    cleanAptState(runner);
  } else {
    log(`Not staged: ${offline.uncovered.join(' ') || '(nothing usable)'}; installing from the apt sources.`);
  }

  if (!networkInstall({ runner, sleep, missing })) {
    error(`apt-get install of the missing ${browser} OS packages failed ${aptAttempts} times: ${missing.join(' ')}`);
    return { ok: false, route: 'network' };
  }
  const done = finish('network');
  if (!done.ok) error(`apt-get install succeeded but these ${browser} OS packages are still not installed: ${done.still.join(' ')}`);
  return done;
}

// installBrowser — download the chromium build Playwright pins, retried. No
// `--with-deps`: the OS packages are installOsDeps's job.
export function installBrowser({ runner, sleep = sleepSeconds, playwrightDir }) {
  for (let attempt = 1; attempt <= browserAttempts; attempt++) {
    const res = runner('timeout', [String(browserAttemptTimeoutSeconds), 'npx', 'playwright', 'install', browser], { cwd: playwrightDir });
    if (res.status === 0) return true;
    log(`npx playwright install ${browser} attempt ${attempt}/${browserAttempts} ${describeExit(res.status, browserAttemptTimeoutSeconds)}`);
    if (attempt < browserAttempts) sleep(attempt * backoffStepSeconds);
  }
  error(`npx playwright install ${browser} failed ${browserAttempts} times`);
  return false;
}

// osReleaseId — `<ID>-<VERSION_ID>` from an os-release file's text, the part
// of the cache key that keeps one Ubuntu release's .debs from being offered to
// another.
export function osReleaseId(text) {
  const field = (key) => new RegExp(`^${key}="?([^"\\n]*)"?$`, 'm').exec(text)?.[1] ?? 'unknown';
  return `${field('ID')}-${field('VERSION_ID')}`;
}

// aptArchitectureVariants — apt's `APT::Architecture-Variants` setting, as
// `apt-config dump` prints it ('' when unset). A runner image that enables a
// variant (`amd64v3`) fetches builds for it, which a host without that
// variant must never be offered.
export function aptArchitectureVariants(runner) {
  const res = runner('apt-config', ['dump'], { capture: true });
  if (res.status !== 0) throw new Error(`apt-config dump exited ${res.status}`);
  return res.stdout
    .split('\n')
    .filter((line) => line.startsWith('APT::Architecture-Variants'))
    .join('\n');
}

// plan — the missing package set and the staging cache key derived from it:
// the OS release plus a hash of the sorted missing names and apt's
// architecture variants, or '' when nothing is missing (there is then nothing
// to stage or restore).
export function plan({ runner, playwrightDir, osRelease }) {
  const missing = missingPackages(playwrightPackages({ runner, playwrightDir }), dpkgStatus(runner));
  if (missing.length === 0) return { missing, key: '' };
  const digest = createHash('sha256')
    .update([...missing].sort().join('\n'))
    .update(`\n${aptArchitectureVariants(runner)}`)
    .digest('hex')
    .slice(0, cacheKeyHashChars);
  return { missing, key: `${osReleaseId(osRelease)}-${digest}` };
}

function main() {
  const mode = process.argv[2];
  const playwrightDir = process.env.PLAYWRIGHT_DIR || process.cwd();
  const stagingDir = process.env.APT_STAGING_DIR || join(homedir(), '.cache', 'apt-archives-chromium');
  try {
    if (mode === 'plan') {
      const { missing, key } = plan({ runner: realRunner, playwrightDir, osRelease: readFileSync(osReleasePath, 'utf8') });
      log(missing.length === 0 ? `Every ${browser} OS package is installed.` : `Missing ${browser} OS packages: ${missing.join(' ')}`);
      setOutput('apt_cache_key', key);
      return;
    }
    if (mode === 'install') {
      if (process.env.BROWSER_CACHE_HIT !== 'true' && !installBrowser({ runner: realRunner, playwrightDir })) process.exit(1);
      const result = installOsDeps({
        runner: realRunner,
        playwrightDir,
        stagingDir,
        archivesDir: process.env.APT_ARCHIVES_DIR || defaultArchivesDir,
      });
      if (!result.ok) process.exit(1);
      return;
    }
  } catch (e) {
    error(e.message);
    process.exit(1);
  }
  error(`usage: setup-playwright-chromium.mjs plan|install (got ${mode ?? 'nothing'})`);
  process.exit(1);
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) main();
