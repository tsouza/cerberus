// setup-playwright-chromium.test.mjs — node:test guard for
// setup-playwright-chromium.mjs.
//
// The suite runs the script against a fake host: a dpkg database, apt sources
// that are up or down, a package archive, apt's archive cache and the staged
// .deb directory (real files in a temp dir). The fake `npx playwright
// install-deps --dry-run` executes the script's real apt-get shim through
// PATH, so Playwright's package list reaches the script the way it does on a
// runner.
//
// The outage under test is an apt source that stalls or refuses connections
// while the packages are already on hand. The control test runs the step this
// script replaced (`npx playwright install-deps chromium`, which is
// `apt-get update && apt-get install`) in the same fake host and shows it
// fails, so the passing cases below are not passing for want of an outage.

import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { existsSync, mkdirSync, mkdtempSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';

import {
  aptAttempts,
  backoffStepSeconds,
  browserAttemptTimeoutSeconds,
  debFileName,
  installBrowser,
  installOsDeps,
  osReleaseId,
  packagesFromAptArgs,
  parseDebFileName,
  parseDpkgStatus,
  plan,
  playwrightPackages,
} from './setup-playwright-chromium.mjs';

const arch = 'amd64';

// Playwright's list in these tests: one package the image already has, two
// fonts it lacks. xfonts-scalable pulls in xfonts-utils, which the image lacks
// too — the transitive package an offline install also has to find staged.
const required = ['libnss3', 'fonts-unifont', 'xfonts-scalable'];

function baseArchive() {
  return {
    libnss3: { version: '3.0', source: 'archive', deps: [] },
    'fonts-unifont': { version: '16.0', source: 'archive', deps: [] },
    'xfonts-scalable': { version: '1.0', source: 'archive', deps: ['xfonts-utils'] },
    'xfonts-utils': { version: '7.7', source: 'archive', deps: [] },
  };
}

function compareVersions(a, b) {
  return a.localeCompare(b, 'en', { numeric: true });
}

// fakeHost — the world the runner below answers from. `installed` maps a
// package to its installed version; `archive` maps it to the version a source
// offers and its dependencies; `down` names the sources refusing connections.
// `fileArch` is the architecture apt writes into a fetched .deb's file name,
// which an architecture-variant image (`amd64v3`) makes differ from dpkg's.
function fakeHost({
  installed = { libnss3: '3.0' },
  archive = baseArchive(),
  down = [],
  staged = [],
  stagingDir,
  archivesDir,
  fileArch = arch,
  aptConfig = '',
} = {}) {
  const root = mkdtempSync(join(tmpdir(), 'pw-chromium-test-'));
  const host = {
    root,
    installed: new Map(Object.entries(installed)),
    archive,
    down: new Set(down),
    stagingDir: stagingDir ?? join(root, 'staging'),
    archivesDir: archivesDir ?? join(root, 'archives'),
    fileArch,
    aptConfig,
    calls: [],
    sleeps: [],
    fetched: [],
  };
  mkdirSync(host.stagingDir, { recursive: true });
  mkdirSync(host.archivesDir, { recursive: true });
  for (const name of staged) {
    const pkg = host.archive[name];
    writeFileSync(join(host.stagingDir, debFileName(name, pkg.version, fileArch)), `${name}\n`);
  }
  host.runner = (cmd, args, opts = {}) => {
    host.calls.push([cmd, ...args].join(' '));
    return run(host, cmd, args, opts);
  };
  host.sleep = (s) => host.sleeps.push(s);
  return host;
}

// aptUpdate — a down source stalls the refresh until the attempt deadline
// kills it, which `timeout` reports as 124: the shape of the 2026-12-06
// incident, where archive.ubuntu.com answered slowly and security.ubuntu.com
// refused connections, and the refresh outlasted each 240-second attempt.
function aptUpdate(host) {
  return { status: host.down.size > 0 ? 124 : 0, stdout: '' };
}

// aptInstall — enough of apt-get install to tell the routes apart: local
// .deb paths are installable without a fetch, a package named or depended on
// that is neither installed nor given as a file has to be fetched from its
// source, an install with sources.list pointed at /dev/null has no source to
// fetch from, and a fetch from a down source fails. A fetched .deb lands in
// apt's archive cache.
function aptInstall(host, args) {
  let noSources = false;
  const operands = [];
  for (let i = 0; i < args.length; i++) {
    if (args[i] === '-o') {
      if (args[i + 1] === 'Dir::Etc::SourceList=/dev/null') noSources = true;
      i++;
    } else if (!args[i].startsWith('-')) {
      operands.push(args[i]);
    }
  }
  const local = new Map();
  const wanted = [];
  for (const op of operands) {
    if (op.includes('/')) {
      const deb = parseDebFileName(op.split('/').pop());
      assert.ok(existsSync(op), `apt-get was handed a missing file ${op}`);
      local.set(deb.name, deb.version);
      wanted.push(deb.name);
    } else {
      wanted.push(op);
    }
  }
  const plan = new Map();
  const visit = (name) => {
    if (plan.has(name)) return true;
    if (local.has(name)) {
      plan.set(name, { version: local.get(name), fetch: false });
    } else if (host.installed.has(name) && !wanted.includes(name)) {
      return true;
    } else if (host.installed.has(name) && compareVersions(host.installed.get(name), host.archive[name].version) >= 0) {
      return true;
    } else {
      if (noSources || host.down.has(host.archive[name].source)) return false;
      plan.set(name, { version: host.archive[name].version, fetch: true });
    }
    return host.archive[name].deps.every(visit);
  };
  if (!wanted.every(visit)) return { status: 100, stdout: '' };
  for (const [name, { version, fetch }] of plan) {
    host.installed.set(name, version);
    if (fetch) {
      host.fetched.push(name);
      writeFileSync(join(host.archivesDir, debFileName(name, version, host.fileArch)), `${name}\n`);
    }
  }
  return { status: 0, stdout: '' };
}

function apt(host, args) {
  if (args[0] === 'update') return aptUpdate(host);
  if (args[0] === 'install') return aptInstall(host, args.slice(1));
  throw new Error(`unexpected apt-get ${args.join(' ')}`);
}

function run(host, cmd, args, opts) {
  if (cmd === 'timeout') return run(host, args[1], args.slice(2), opts);
  if (cmd === 'sudo' && args[0] === 'apt-get') return apt(host, args.slice(1));
  if (cmd === 'sudo') return { status: 0, stdout: '' };
  if (cmd === 'npx' && args.join(' ') === 'playwright install-deps --dry-run chromium') {
    // Playwright's dry run hands its list to whatever apt-get is first on PATH.
    const res = spawnSync('apt-get', ['install', '-s', '--no-install-recommends', ...required], { env: opts.env });
    return { status: res.status ?? 1, stdout: '' };
  }
  if (cmd === 'npx' && args.join(' ') === 'playwright install-deps chromium') {
    // The command this script replaced: refresh every source, then install.
    if (aptUpdate(host).status !== 0) return { status: 1, stdout: '' };
    return { status: aptInstall(host, ['-y', '--no-install-recommends', ...required]).status === 0 ? 0 : 1, stdout: '' };
  }
  if (cmd === 'dpkg-query') {
    const lines = [...host.installed].map(([name, version]) => `${name}\t${arch}\t${version}\tii \n`);
    return { status: 0, stdout: lines.join('') };
  }
  if (cmd === 'apt-config' && args[0] === 'dump') {
    return { status: 0, stdout: `APT "";\nAPT::Architecture "amd64";\n${host.aptConfig}` };
  }
  if (cmd === 'dpkg' && args[0] === '--compare-versions') {
    return { status: compareVersions(args[1], args[3]) > 0 ? 0 : 1, stdout: '' };
  }
  throw new Error(`unexpected command ${cmd} ${args.join(' ')}`);
}

function install(host) {
  return installOsDeps({ runner: host.runner, sleep: host.sleep, playwrightDir: host.root, stagingDir: host.stagingDir, archivesDir: host.archivesDir });
}

function aptCalls(host) {
  return host.calls.filter((c) => c.includes('apt-get'));
}

test('control: the replaced install-deps step fails in this fake host while security.ubuntu.com is down', (t) => {
  const host = fakeHost({ down: ['security'], staged: ['fonts-unifont', 'xfonts-scalable', 'xfonts-utils'] });
  t.after(() => rmSync(host.root, { recursive: true, force: true }));
  assert.notEqual(host.runner('npx', ['playwright', 'install-deps', 'chromium']).status, 0);
});

test('cache hit, security.ubuntu.com down: installs from the staged .debs with no apt source contacted', (t) => {
  const host = fakeHost({ down: ['security', 'archive'], staged: ['fonts-unifont', 'xfonts-scalable', 'xfonts-utils'] });
  t.after(() => rmSync(host.root, { recursive: true, force: true }));
  const result = install(host);
  assert.deepEqual(result, { ok: true, route: 'offline' });
  for (const name of ['fonts-unifont', 'xfonts-scalable', 'xfonts-utils']) assert.ok(host.installed.has(name), name);
  assert.deepEqual(host.fetched, []);
  const calls = aptCalls(host);
  assert.equal(calls.length, 1, calls.join('\n'));
  assert.match(calls[0], /apt-get install -y --no-install-recommends -o Dir::Etc::SourceList=\/dev\/null -o Dir::Etc::SourceParts=\S+ \//);
  assert.ok(!calls[0].includes('libnss3'), 'an installed package is not handed to apt');
  assert.deepEqual(host.sleeps, []);
});

test('every package already installed: no apt-get and no sudo at all', (t) => {
  const host = fakeHost({
    installed: { libnss3: '3.0', 'fonts-unifont': '16.0', 'xfonts-scalable': '1.0', 'xfonts-utils': '7.7' },
    down: ['security', 'archive'],
  });
  t.after(() => rmSync(host.root, { recursive: true, force: true }));
  assert.deepEqual(install(host), { ok: true, route: 'installed' });
  assert.deepEqual(host.calls.filter((c) => c.startsWith('sudo') || c.startsWith('timeout')), []);
});

test('cold cache, security.ubuntu.com down: a failed apt-get update does not stop the install, and every package it added is staged', (t) => {
  const first = fakeHost({ down: ['security'] });
  t.after(() => rmSync(first.root, { recursive: true, force: true }));
  assert.deepEqual(install(first), { ok: true, route: 'network' });
  assert.deepEqual(aptCalls(first).map((c) => c.split(' ').slice(3, 5).join(' ')), ['apt-get update', 'apt-get install']);
  assert.match(aptCalls(first)[1], /-o APT::Keep-Downloaded-Packages=true fonts-unifont xfonts-scalable$/);
  assert.deepEqual(readdirSync(first.stagingDir).sort(), [
    'fonts-unifont_16.0_amd64.deb',
    'xfonts-scalable_1.0_amd64.deb',
    'xfonts-utils_7.7_amd64.deb',
  ]);

  // The next run, on a fresh runner of the same image, restores that staging
  // directory and installs from it with every source down.
  const second = fakeHost({ down: ['security', 'archive'], stagingDir: first.stagingDir });
  t.after(() => rmSync(second.root, { recursive: true, force: true }));
  assert.deepEqual(install(second), { ok: true, route: 'offline' });
  assert.deepEqual(second.fetched, []);
});

test('a missing package with no staged .deb and only a dead source fails after the attempt budget, cleaning apt state between attempts', (t) => {
  const archive = baseArchive();
  archive['xfonts-utils'].source = 'security';
  const host = fakeHost({ archive, down: ['security'] });
  t.after(() => rmSync(host.root, { recursive: true, force: true }));
  const result = install(host);
  assert.equal(result.ok, false);
  assert.equal(aptCalls(host).filter((c) => c.includes('apt-get install')).length, aptAttempts);
  // Once after each stalled update and once after each failed install.
  assert.equal(host.calls.filter((c) => c.startsWith('sudo dpkg --configure -a')).length, 2 * aptAttempts);
  assert.deepEqual(host.sleeps, [backoffStepSeconds, 2 * backoffStepSeconds]);
});

test('staged .debs that cannot install offline fall back to the apt sources', (t) => {
  // xfonts-utils is not staged, so the staged set does not close offline.
  const host = fakeHost({ down: ['security'], staged: ['fonts-unifont', 'xfonts-scalable'] });
  t.after(() => rmSync(host.root, { recursive: true, force: true }));
  assert.deepEqual(install(host), { ok: true, route: 'network' });
  assert.ok(host.fetched.includes('xfonts-utils'));
  assert.ok(existsSync(join(host.stagingDir, 'xfonts-utils_7.7_amd64.deb')), 'the fetched package is staged for next time');
});

test('an architecture-variant .deb (amd64v3 for dpkg amd64) is staged after a network install and installed offline the next run', (t) => {
  const first = fakeHost({ down: ['security'], fileArch: 'amd64v3' });
  t.after(() => rmSync(first.root, { recursive: true, force: true }));
  assert.deepEqual(install(first), { ok: true, route: 'network' });
  assert.deepEqual(readdirSync(first.stagingDir).sort(), [
    'fonts-unifont_16.0_amd64v3.deb',
    'xfonts-scalable_1.0_amd64v3.deb',
    'xfonts-utils_7.7_amd64v3.deb',
  ]);
  const second = fakeHost({ down: ['security', 'archive'], stagingDir: first.stagingDir, fileArch: 'amd64v3' });
  t.after(() => rmSync(second.root, { recursive: true, force: true }));
  assert.deepEqual(install(second), { ok: true, route: 'offline' });
});

test('a direct package missing from the staging directory skips the offline attempt', (t) => {
  const host = fakeHost({ down: ['security'], staged: ['xfonts-scalable', 'xfonts-utils'] });
  t.after(() => rmSync(host.root, { recursive: true, force: true }));
  assert.deepEqual(install(host), { ok: true, route: 'network' });
  assert.ok(!aptCalls(host).some((c) => c.includes('SourceList=/dev/null')));
});

test('a staged .deb at or below the installed version is not handed to apt', (t) => {
  const host = fakeHost({
    installed: { libnss3: '3.5' },
    down: ['security', 'archive'],
    staged: ['libnss3', 'fonts-unifont', 'xfonts-scalable', 'xfonts-utils'],
  });
  t.after(() => rmSync(host.root, { recursive: true, force: true }));
  assert.deepEqual(install(host), { ok: true, route: 'offline' });
  const [offline] = aptCalls(host);
  assert.match(offline, /SourceList=\/dev\/null/);
  assert.ok(!offline.includes('libnss3_'), offline);
  assert.equal(host.installed.get('libnss3'), '3.5');
});

test('a package staged at two versions is not installed offline', (t) => {
  const host = fakeHost({ down: ['security'], staged: ['fonts-unifont', 'xfonts-scalable', 'xfonts-utils'] });
  t.after(() => rmSync(host.root, { recursive: true, force: true }));
  writeFileSync(join(host.stagingDir, debFileName('fonts-unifont', '15.0', arch)), 'old\n');
  assert.deepEqual(install(host), { ok: true, route: 'network' });
  assert.ok(!aptCalls(host).some((c) => c.includes('SourceList=/dev/null')));
  assert.equal(host.installed.get('fonts-unifont'), '16.0');
});

test('playwrightPackages reads the list through the apt-get shim and fails closed when no list arrives', (t) => {
  const host = fakeHost();
  t.after(() => rmSync(host.root, { recursive: true, force: true }));
  assert.deepEqual(playwrightPackages({ runner: host.runner, playwrightDir: host.root }), required);
  const silent = () => ({ status: 0, stdout: '' });
  assert.throws(() => playwrightPackages({ runner: silent, playwrightDir: host.root }), /could not read Playwright's chromium OS package list/);
});

test('packagesFromAptArgs keeps the package operands of an install argv only', () => {
  assert.deepEqual(packagesFromAptArgs(['install', '-s', '--no-install-recommends', 'a', 'b', '']), ['a', 'b']);
  assert.deepEqual(packagesFromAptArgs(['update']), []);
  assert.deepEqual(packagesFromAptArgs([]), []);
});

test('debFileName escapes the epoch colon the way apt names its archives, and parseDebFileName reverses it', () => {
  assert.equal(debFileName('libnspr4', '2:4.38.2-1ubuntu1', 'amd64'), 'libnspr4_2%3a4.38.2-1ubuntu1_amd64.deb');
  assert.deepEqual(parseDebFileName('libnspr4_2%3a4.38.2-1ubuntu1_amd64.deb'), {
    name: 'libnspr4',
    version: '2:4.38.2-1ubuntu1',
    arch: 'amd64',
    file: 'libnspr4_2%3a4.38.2-1ubuntu1_amd64.deb',
  });
  assert.equal(parseDebFileName('partial'), null);
  assert.equal(parseDebFileName('lock'), null);
});

test('parseDpkgStatus treats only the installed state as installed', () => {
  const status = parseDpkgStatus('a\tamd64\t1.0\tii \nb\tamd64\t2.0\trc \nc\tall\t3.0\thi \n');
  assert.equal(status.get('a')[0].installed, true);
  assert.equal(status.get('b')[0].installed, false);
  assert.equal(status.get('c')[0].installed, true);
});

test('osReleaseId reads ID and VERSION_ID, quoted or not', () => {
  assert.equal(osReleaseId('NAME="Ubuntu"\nVERSION_ID="26.04"\nID=ubuntu\n'), 'ubuntu-26.04');
  assert.equal(osReleaseId(''), 'unknown-unknown');
});

test('plan keys the staging cache on the OS release, the missing set and apt\'s architecture variants, and is empty when nothing is missing', (t) => {
  const osRelease = 'ID=ubuntu\nVERSION_ID="26.04"\n';
  const host = fakeHost();
  t.after(() => rmSync(host.root, { recursive: true, force: true }));
  const first = plan({ runner: host.runner, playwrightDir: host.root, osRelease });
  assert.deepEqual(first.missing, ['fonts-unifont', 'xfonts-scalable']);
  assert.match(first.key, /^ubuntu-26\.04-[0-9a-f]{16}$/);
  assert.equal(plan({ runner: host.runner, playwrightDir: host.root, osRelease }).key, first.key);
  assert.notEqual(plan({ runner: host.runner, playwrightDir: host.root, osRelease: 'ID=ubuntu\nVERSION_ID=24.04\n' }).key, first.key);
  host.aptConfig = 'APT::Architecture-Variants "amd64v3";\n';
  assert.notEqual(plan({ runner: host.runner, playwrightDir: host.root, osRelease }).key, first.key);
  host.aptConfig = '';
  host.installed.set('fonts-unifont', '16.0');
  assert.notEqual(plan({ runner: host.runner, playwrightDir: host.root, osRelease }).key, first.key);
  host.installed.set('xfonts-scalable', '1.0');
  assert.deepEqual(plan({ runner: host.runner, playwrightDir: host.root, osRelease }), { missing: [], key: '' });
});

test('installBrowser downloads chromium without --with-deps, retrying once', () => {
  const calls = [];
  const sleeps = [];
  const failing = (cmd, args) => {
    calls.push([cmd, ...args].join(' '));
    return { status: 124, stdout: '' };
  };
  assert.equal(installBrowser({ runner: failing, sleep: (s) => sleeps.push(s), playwrightDir: '.' }), false);
  assert.deepEqual(calls, Array(2).fill(`timeout ${browserAttemptTimeoutSeconds} npx playwright install chromium`));
  assert.deepEqual(sleeps, [backoffStepSeconds]);
});
