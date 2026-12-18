import assert from 'node:assert/strict';
import { test } from 'node:test';
import { SENTINEL_FILES, measureRef } from './perf-nightly-measure-ref.mjs';

function fakeGit(failOn = '') {
  const calls = [];
  const runGit = (args) => {
    calls.push(args.join(' '));
    if (failOn && args[0] === failOn) return { status: 128, stdout: '', stderr: `fatal: ${failOn}` };
    if (args[0] === 'rev-parse') return { status: 0, stdout: 'abc123\n', stderr: '' };
    return { status: 0, stdout: '', stderr: '' };
  };
  return { calls, runGit };
}

test('an empty ref leaves the checkout alone', () => {
  const { calls, runGit } = fakeGit();
  assert.deepEqual(measureRef('', { runGit }), { switched: false });
  assert.deepEqual(calls, []);
});

test('a ref switches the checkout and writes the branch sentinel files back over it', () => {
  const { calls, runGit } = fakeGit();
  const written = [];
  const result = measureRef('v1.25.0', {
    runGit,
    readFile: (path) => `branch:${path}`,
    writeFile: (path, body) => written.push([path, body]),
  });
  assert.deepEqual(result, { switched: true, sha: 'abc123' });
  assert.deepEqual(calls, [
    'fetch --no-tags --depth=1 origin v1.25.0',
    'checkout --force --detach FETCH_HEAD',
    'rev-parse HEAD',
  ]);
  assert.deepEqual(
    written,
    SENTINEL_FILES.map((path) => [path, `branch:${path}`]),
  );
});

test('the branch files are read before the switch replaces them', () => {
  const order = [];
  const runGit = (args) => {
    order.push(`git ${args[0]}`);
    return { status: 0, stdout: 'sha\n', stderr: '' };
  };
  measureRef('00cd08110', {
    runGit,
    readFile: (path) => {
      order.push(`read ${path}`);
      return '';
    },
    writeFile: (path) => order.push(`write ${path}`),
  });
  assert.equal(order.indexOf('git checkout') > order.lastIndexOf(`read ${SENTINEL_FILES.at(-1)}`), true);
  assert.equal(order.indexOf(`write ${SENTINEL_FILES[0]}`) > order.indexOf('git checkout'), true);
});

test('a failed fetch is an error and writes nothing', () => {
  const { runGit } = fakeGit('fetch');
  const written = [];
  assert.throws(
    () => measureRef('v9.9.9', { runGit, readFile: () => '', writeFile: (p) => written.push(p) }),
    /git fetch .* failed: fatal: fetch/,
  );
  assert.deepEqual(written, []);
});

test('an option or a refspec is refused before git runs', () => {
  for (const ref of ['--upload-pack=x', 'a:b', 'v1 v2', '../x;rm']) {
    const { calls, runGit } = fakeGit();
    assert.throws(() => measureRef(ref, { runGit, readFile: () => '', writeFile: () => {} }));
    assert.deepEqual(calls, [], ref);
  }
});
