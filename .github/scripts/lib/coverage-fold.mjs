// coverage-fold.mjs — the `mode: set` union fold every coverage-lane profile
// merge in the Justfile used to repeat as its own three-line awk pipeline.
//
// -coverpkg (see just/test.just's own comment on COVERAGE_RAPID_SEED and the
// coverage lanes) makes every linked test binary emit a row for every block
// it links, so a raw profile carries the same block many times over. The
// fold keeps ONE row per block — the WIDEST execution count seen for it
// anywhere — which is exactly `mode: set`'s definition and loses nothing a
// floor gate cares about.
//
// Before this module, that fold was hand-copied three times in
// just/test.just:
//   - `_coverage-fold FILE` (a single-file, in-place fold `coverage-default`
//     runs on cover.out right after writing it);
//   - `coverage-merge`'s ratchet-shard fold (cover-chdb.out plus any
//     cover-chdb-ratchet-*.out sibling shards, folded back into
//     cover-chdb.out — tsouza/cerberus#2645);
//   - `coverage-merge`'s own closing fold (cover.out + cover-chdb.out into
//     cover-merged.out).
// All three ran the identical awk one-liner over a different file list.
// `foldProfile()` is that awk, written once (issue #3095, epic #3091);
// `writeFoldedProfile()` is the read-fold-write-atomically wrapper the CLI
// below, coverage-merge.mjs and coverage-chdb.mjs call; it reads each input
// a chunk at a time (`readProfileLines()`).
//
// CLI: node .github/scripts/lib/coverage-fold.mjs <out-file> <in-file...>
// (an in-place fold, matching the replaced `_coverage-fold FILE` recipe,
// simply repeats <out-file> as the sole <in-file>.)

import { closeSync, openSync, readSync, renameSync, writeFileSync } from 'node:fs';
import process from 'node:process';
import { pathToFileURL } from 'node:url';

const PROFILE_HEADER = 'mode: set';

// PROFILE_READ_CHUNK_BYTES is how much of a profile writeFoldedProfile reads
// at a time. A raw -coverpkg profile repeats every block once per linked test
// binary, so a chDB shard's profile outgrows the longest string V8 can hold
// (about 512 MiB); the fold reads it a chunk at a time and never holds the
// whole file.
export const PROFILE_READ_CHUNK_BYTES = 16 * 1024 * 1024;

// foldLines — fold one profile's lines into `widest`, skipping its first line
// unconditionally (the "mode: set" header), matching the replaced awk's
// `FNR==1{next}` — which skips a file's first line by POSITION, not by
// checking its content.
function foldLines(widest, lines) {
  let first = true;
  for (const line of lines) {
    if (first) {
      first = false;
      continue;
    }
    if (line === '') continue;
    const fields = line.trim().split(/\s+/);
    if (fields.length < 3) continue;
    const [block, numStmt, count] = fields;
    const key = `${block} ${numStmt}`;
    const n = Number(count);
    const current = widest.get(key);
    if (current === undefined || n > current) widest.set(key, n);
  }
}

// renderFolded — the folded profile text: the header, then one row per block,
// sorted (matching the replaced pipeline's trailing `| sort`).
function renderFolded(widest) {
  const rows = [...widest.entries()].map(([key, count]) => `${key} ${count}`).sort();
  return [PROFILE_HEADER, ...rows].join('\n') + '\n';
}

// foldProfile — fold N raw profile texts (each carrying its own "mode: set"
// header) into one: one row per distinct block, the widest count kept, rows
// sorted. Pure — no I/O.
export function foldProfile(texts) {
  const widest = new Map();
  for (const text of texts) foldLines(widest, text.split('\n'));
  return renderFolded(widest);
}

// readProfileLines — yield the lines of the file at `path`, read
// `chunkBytes` at a time, so no line or chunk is ever as long as the file. A
// line split across two chunks is joined before it is yielded, and a chunk
// boundary inside a multi-byte character is decoded once the rest arrives.
export function* readProfileLines(path, chunkBytes = PROFILE_READ_CHUNK_BYTES) {
  const fd = openSync(path, 'r');
  try {
    const buf = Buffer.alloc(chunkBytes);
    const decoder = new TextDecoder('utf-8');
    let carry = '';
    for (;;) {
      const n = readSync(fd, buf, 0, chunkBytes, null);
      if (n === 0) break;
      const lines = (carry + decoder.decode(buf.subarray(0, n), { stream: true })).split('\n');
      carry = lines.pop();
      yield* lines;
    }
    carry += decoder.decode();
    yield carry;
  } finally {
    closeSync(fd);
  }
}

// writeFoldedProfile — fold every profile in `inPaths` and write the result to
// `outPath`. `outPath` may be one of the inputs (the in-place case): every
// input is read before anything is written, and the write itself lands via a
// rename from a sibling temp file, so a reader never observes a
// partially-written profile — the same guarantee the replaced
// `... > FILE.folded && mv FILE.folded FILE` gave. Only the folded rows are
// held in memory, one per distinct block, never an input's whole text.
export function writeFoldedProfile(outPath, inPaths, chunkBytes = PROFILE_READ_CHUNK_BYTES) {
  const widest = new Map();
  for (const path of inPaths) foldLines(widest, readProfileLines(path, chunkBytes));
  const tmpPath = `${outPath}.folding-${process.pid}`;
  writeFileSync(tmpPath, renderFolded(widest));
  renameSync(tmpPath, outPath);
}

function main() {
  const [outPath, ...inPaths] = process.argv.slice(2);
  if (!outPath || inPaths.length === 0) {
    console.error('coverage-fold: usage: node coverage-fold.mjs <out-file> <in-file...>');
    process.exit(1);
  }
  writeFoldedProfile(outPath, inPaths);
}

const invokedDirectly = process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href;
if (invokedDirectly) main();
