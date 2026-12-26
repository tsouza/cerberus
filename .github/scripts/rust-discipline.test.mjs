// rust-discipline.test.mjs — node:test guard for the rust/ discipline gate:
// each rule fires on a violating file and stays quiet on a conforming one, and
// the live tree is clean.

import { test } from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { dirname, join } from 'node:path';
import process from 'node:process';
import { fileURLToPath } from 'node:url';

import { violations } from './rust-discipline.mjs';

const HERE = dirname(fileURLToPath(import.meta.url));
const FORBID = '#![forbid(unsafe_code)]\n';

test('a crate must opt in to the workspace lints', () => {
  for (const path of ['rust/crates/x/Cargo.toml', 'rust/fuzz/Cargo.toml']) {
    assert.deepEqual(violations(path, '[package]\nname = "x"\n\n[lints]\nworkspace = true\n'), []);
    assert.match(violations(path, '[package]\nname = "x"\n')[0], /opt in/);
    assert.match(violations(path, '[lints]\nworkspace = false\n')[0], /opt in/);
  }
  assert.deepEqual(violations('rust/Cargo.toml', '[workspace]\n'), []);
});

test('every crate root but the ABI crate forbids unsafe code', () => {
  for (const file of ['src/lib.rs', 'src/main.rs', 'tests/a.rs']) {
    assert.deepEqual(violations(`rust/crates/x/${file}`, FORBID), []);
    assert.match(violations(`rust/crates/x/${file}`, '//! docs\n')[0], /forbid/);
    assert.deepEqual(violations(`rust/crates/xcerb-abi/${file}`, '//! docs\n'), []);
  }
  assert.deepEqual(violations('rust/fuzz/fuzz_targets/a.rs', FORBID), []);
  assert.match(violations('rust/fuzz/fuzz_targets/a.rs', '//! docs\n')[0], /forbid/);
  assert.deepEqual(violations('rust/crates/x/src/inner.rs', '//! docs\n'), []);
});

test('no test is ignored', () => {
  for (const attribute of ['#[ignore]', '#[ignore = "slow"]', '#[cfg_attr(miri, ignore)]']) {
    assert.match(violations('rust/crates/xcerb-abi/src/a.rs', `${attribute}\nfn t() {}\n`)[0], /#\[ignore\]d/);
  }
  assert.deepEqual(violations('rust/crates/xcerb-abi/src/a.rs', '// ignored\nfn ignore() {}\n'), []);
});

test('the live tree is clean', () => {
  const res = spawnSync(process.execPath, [join(HERE, 'rust-discipline.mjs')], {
    cwd: join(HERE, '..', '..'),
    encoding: 'utf8',
  });
  assert.equal(res.status, 0, res.stdout + res.stderr);
});
