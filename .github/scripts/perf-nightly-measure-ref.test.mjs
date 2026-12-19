import assert from 'node:assert/strict';
import { test } from 'node:test';
import { HARNESS_DIR, LANE_TEST_FILES, SHARED_FILES, harnessFiles, measureRef } from './perf-nightly-measure-ref.mjs';

const BRANCH_DIR = [
  'sentinels.go',
  'stand_in.go',
  'sentinels_test.go',
  'realch_perfnightly_integration_test.go',
  'realch_classic_dashboard_integration_test.go',
  'testmain_test.go',
  'testdata',
  'calibrate',
];
const REF_DIR = ['sentinels.go', 'loader.go', 'histogram_report_oracle_integration_test.go', 'testdata', 'calibrate'];

function fakeFs() {
  const log = [];
  let switched = false;
  const runGit = (args) => {
    log.push(`git ${args.join(' ')}`);
    if (args[0] === 'checkout') switched = true;
    if (args[0] === 'rev-parse') return { status: 0, stdout: 'abc123\n', stderr: '' };
    return { status: 0, stdout: '', stderr: '' };
  };
  return {
    log,
    runGit,
    listDir: () => (switched ? REF_DIR : BRANCH_DIR),
    readFile: (path) => {
      log.push(`read ${path}`);
      return `branch:${path}`;
    },
    writeFile: (path, body) => log.push(`write ${path} ${body}`),
    removeFile: (path) => log.push(`remove ${path}`),
  };
}

test('an empty ref leaves the checkout alone', () => {
  const fs = fakeFs();
  assert.deepEqual(measureRef('', fs), { switched: false });
  assert.deepEqual(fs.log, []);
});

test('the harness is the package code, the lane test files and the shared files', () => {
  assert.deepEqual(harnessFiles(BRANCH_DIR), [
    `${HARNESS_DIR}/sentinels.go`,
    `${HARNESS_DIR}/stand_in.go`,
    ...LANE_TEST_FILES.map((name) => `${HARNESS_DIR}/${name}`),
  ]);
});

test('a ref switches the checkout, drops its own package files and writes the branch harness over them', () => {
  const fs = fakeFs();
  const result = measureRef('v1.25.0', fs);
  const harness = [...harnessFiles(BRANCH_DIR), ...SHARED_FILES];
  assert.deepEqual(result, { switched: true, sha: 'abc123', files: harness });
  assert.deepEqual(fs.log, [
    ...harness.map((path) => `read ${path}`),
    'git fetch --no-tags --depth=1 origin v1.25.0',
    'git checkout --force --detach FETCH_HEAD',
    `remove ${HARNESS_DIR}/sentinels.go`,
    `remove ${HARNESS_DIR}/loader.go`,
    `remove ${HARNESS_DIR}/histogram_report_oracle_integration_test.go`,
    ...harness.map((path) => `write ${path} branch:${path}`),
    'git rev-parse HEAD',
  ]);
});

test('a failed fetch is an error and writes nothing', () => {
  const fs = fakeFs();
  fs.runGit = (args) => (args[0] === 'fetch' ? { status: 128, stdout: '', stderr: 'fatal: fetch' } : { status: 0, stdout: '', stderr: '' });
  assert.throws(() => measureRef('v9.9.9', fs), /git fetch .* failed: fatal: fetch/);
  assert.equal(fs.log.some((l) => l.startsWith('write') || l.startsWith('remove')), false);
});

test('an option or a refspec is refused before git runs', () => {
  for (const ref of ['--upload-pack=x', 'a:b', 'v1 v2', '../x;rm']) {
    const fs = fakeFs();
    assert.throws(() => measureRef(ref, fs));
    assert.equal(fs.log.some((l) => l.startsWith('git')), false, ref);
  }
});
