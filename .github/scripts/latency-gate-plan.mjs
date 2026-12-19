// latency-gate-plan.mjs — what a latency-gate run compares, on which servers.
//
// The gate measures the previous release against the head on the floor and
// the latest supported ClickHouse. This step derives both from the
// repository, so neither is restated in the workflow:
//
//   - the servers are versions.yaml's min_clickhouse (the supported floor)
//     and quickstart_clickhouse (the line the deployment surface ships), each
//     booted from the image of its line just/common.just pins (the
//     `<line>-alpine` tag when one is pinned, else the line's one pinned
//     build), so every leg pulls an image the GHCR mirror holds;
//   - the previous release is the highest `vMAJOR.MINOR.PATCH` tag on origin
//     (a pre-release tag such as v1.2.0-rc.1 is not a release).
//
// Invocation:
//   node latency-gate-plan.mjs        write the outputs below.
//   node latency-gate-plan.mjs dump   print the matrix's rows as a JSON array
//                                     (test/regression's generatedMatrices).
//
// Env contract:
//   BASE_INPUT   a ref the dispatch names as the base instead of the previous
//                release. Empty: the previous release.
//
// Outputs (GITHUB_OUTPUT):
//   matrix       JSON { include: [{ clickhouse, image, shard, shards }] }:
//                every server, floor first, split into SHARDS legs; shard
//                counts from 1.
//   base         the ref the base build is built from.
//
// Exit codes: 0 on success; 1 when versions.yaml lacks a line, a line has no
// pinned image, or origin has no release tag.

import { readFileSync } from 'node:fs';
import process from 'node:process';
import { pathToFileURL } from 'node:url';
import { error, git, notice, setOutput } from './lib/gh.mjs';
import { parseVersionsYaml, readJustImages } from './lib/clickhouse-pins.mjs';

// VERSION_KEYS are the versions.yaml lines the gate runs on, in order.
export const VERSION_KEYS = ['min_clickhouse', 'quickstart_clickhouse'];

// SHARDS is how many legs measure each server's corpus, each its own slice
// (test/perf/latencygate, shard.go), so a leg's wall time stays inside the
// merge lanes' budget (ci-lane-contract.mjs MERGE_P95_SLO_MINUTES).
export const SHARDS = 8;

// lineImage is the pinned image a server line boots: its `<line>-alpine` tag
// when pinned, else the one pinned `<line>.<patch>…-alpine` build.
export function lineImage(line, pinned) {
  const repo = 'clickhouse/clickhouse-server:';
  if (pinned.has(`${repo}${line}-alpine`)) return `${repo}${line}-alpine`;
  const builds = [...pinned].filter((image) => image.startsWith(`${repo}${line}.`) && image.endsWith('-alpine')).sort();
  if (builds.length !== 1) {
    throw new Error(
      `just/common.just pins ${builds.length === 0 ? 'no' : builds.length} ClickHouse ${line} image(s) ` +
        `(${builds.join(', ') || 'none'}): the gate needs exactly one to boot`,
    );
  }
  return builds[0];
}

// gateMatrix is the legs the gate runs: each VERSION_KEYS line once, in
// SHARDS slices, booted from the image pinned in justCommon.
export function gateMatrix(versions, justCommon, shards = SHARDS) {
  const pinned = readJustImages(justCommon);
  const lines = [];
  for (const key of VERSION_KEYS) {
    const line = versions[key];
    if (!line) throw new Error(`versions.yaml has no ${key}`);
    if (!lines.includes(line)) lines.push(line);
  }
  const include = lines.flatMap((line) => {
    const image = lineImage(line, pinned);
    // Slices are 1-based, as test/spec's ShardFromEnvNames reads them.
    return Array.from({ length: shards }, (_, i) => ({ clickhouse: line, image, shard: i + 1, shards }));
  });
  return { include };
}

// RELEASE_TAG matches a release tag and captures its three numbers.
const RELEASE_TAG = /^v(\d+)\.(\d+)\.(\d+)$/;

// previousRelease is the highest release tag of `git ls-remote --tags` output.
export function previousRelease(lsRemote) {
  const tags = [];
  for (const line of lsRemote.split('\n')) {
    const ref = line.split('\t')[1] ?? '';
    const name = ref.replace(/^refs\/tags\//, '').replace(/\^\{\}$/, '');
    const m = RELEASE_TAG.exec(name);
    if (m) tags.push({ name, parts: m.slice(1).map(Number) });
  }
  if (tags.length === 0) throw new Error('origin has no vMAJOR.MINOR.PATCH release tag');
  tags.sort((a, b) => b.parts[0] - a.parts[0] || b.parts[1] - a.parts[1] || b.parts[2] - a.parts[2]);
  return tags[0].name;
}

function main() {
  try {
    const matrix = gateMatrix(
      parseVersionsYaml(readFileSync('versions.yaml', 'utf8')),
      readFileSync('just/common.just', 'utf8'),
    );
    if (process.argv[2] === 'dump') {
      process.stdout.write(JSON.stringify(matrix.include) + '\n');
      return;
    }
    let base = (process.env.BASE_INPUT ?? '').trim();
    if (base === '') {
      const res = git(['ls-remote', '--tags', 'origin']);
      if (res.status !== 0) throw new Error(`git ls-remote --tags origin failed: ${res.stderr.trim()}`);
      base = previousRelease(res.stdout);
    }
    setOutput('matrix', JSON.stringify(matrix));
    setOutput('base', base);
    const lines = [...new Set(matrix.include.map((m) => m.clickhouse))];
    notice(`latency gate: ${base} against the head on ClickHouse ${lines.join(' and ')}, ${SHARDS} legs each`);
  } catch (err) {
    error(err.message);
    process.exit(1);
  }
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) {
  main();
}
