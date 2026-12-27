// rust-module.test.mjs — node:test guard for the xcerb module build: the
// environment it isolates the compiler in, and what it reports as a mismatch.
// The build itself runs in rust.yml.

import { test } from 'node:test';
import assert from 'node:assert/strict';

import { buildEnv, manifestOf, mismatch } from './rust-module.mjs';

const dirs = { workspace: '/w', cargoHome: '/c', targetDir: '/t' };

test('buildEnv drops every variable that could change the compiled module', () => {
  const env = buildEnv(
    {
      PATH: '/bin',
      RUSTUP_HOME: '/rustup',
      RUSTFLAGS: '-C opt-level=0',
      RUSTC_WRAPPER: 'sccache',
      CARGO_BUILD_TARGET: 'x',
      CARGO_PROFILE_RELEASE_LTO: 'off',
      CARGO_HOME: '/home/me/.cargo',
    },
    dirs,
  );
  assert.deepEqual(env, {
    PATH: '/bin',
    RUSTUP_HOME: '/rustup',
    CARGO_HOME: '/c',
    CARGO_TARGET_DIR: '/t',
    CARGO_ENCODED_RUSTFLAGS: '--remap-path-prefix=/w=/xcerb\x1f--remap-path-prefix=/c=/cargo',
  });
});

test('manifestOf is sha256sum output', () => {
  assert.equal(
    manifestOf(Buffer.from('')),
    'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855  xcerb.wasm\n',
  );
});

test('mismatch names a stale module and a stale manifest, and passes a match', () => {
  const built = Buffer.from('new');
  const manifest = manifestOf(built);
  assert.equal(mismatch({ built, committed: built, manifest }), null);
  assert.match(mismatch({ built, committed: Buffer.from('old'), manifest }), /is not what rust\/ builds/);
  assert.match(mismatch({ built, committed: built, manifest: manifest.replace(/^./, 'x') }), /does not name the SHA-256/);
});
