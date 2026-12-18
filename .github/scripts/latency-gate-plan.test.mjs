import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { SHARDS, VERSION_KEYS, gateMatrix, lineImage, previousRelease } from './latency-gate-plan.mjs';
import { parseVersionsYaml, readJustImages } from './lib/clickhouse-pins.mjs';

const JUST = [
  'CH_MIN_SUPPORTED_IMAGE := "clickhouse/clickhouse-server:26.3.17.56-alpine"',
  'CH_STRICT_SCAN_IMAGE := "clickhouse/clickhouse-server:26.8-alpine"',
  'CH_OTHER_IMAGE := "clickhouse/clickhouse-server:26.8.10.6-alpine"',
  'CH_LIST_IMAGES := "clickhouse/clickhouse-server:26.3.12.3-alpine clickhouse/clickhouse-server:26.3.13.31-alpine"',
].join('\n');

test('the matrix is the floor and the deployment line, each in every slice, floor first', () => {
  const matrix = gateMatrix({ min_clickhouse: '26.3', quickstart_clickhouse: '26.8' }, JUST, 2);
  assert.deepEqual(matrix.include, [
    { clickhouse: '26.3', image: 'clickhouse/clickhouse-server:26.3.17.56-alpine', shard: 0, shards: 2 },
    { clickhouse: '26.3', image: 'clickhouse/clickhouse-server:26.3.17.56-alpine', shard: 1, shards: 2 },
    { clickhouse: '26.8', image: 'clickhouse/clickhouse-server:26.8-alpine', shard: 0, shards: 2 },
    { clickhouse: '26.8', image: 'clickhouse/clickhouse-server:26.8-alpine', shard: 1, shards: 2 },
  ]);
});

test('one line serving as both floor and deployment is measured once', () => {
  const matrix = gateMatrix({ min_clickhouse: '26.8', quickstart_clickhouse: '26.8' }, JUST, 1);
  assert.equal(matrix.include.length, 1);
});

test('a missing line is an error', () => {
  assert.throws(() => gateMatrix({ min_clickhouse: '26.3' }, JUST), /quickstart_clickhouse/);
});

test('a line with no single pinned image is an error', () => {
  const pinned = readJustImages(JUST + '\nCH_X_IMAGE := "clickhouse/clickhouse-server:26.3.77.6-alpine"');
  assert.throws(() => lineImage('26.3', pinned), /pins 2 ClickHouse 26\.3 image/);
  assert.throws(() => lineImage('25.1', pinned), /pins no ClickHouse 25\.1 image/);
});

test('the repository pins an image for every line the gate reads', () => {
  const versions = parseVersionsYaml(readFileSync('versions.yaml', 'utf8'));
  for (const key of VERSION_KEYS) assert.match(versions[key], /^\d+\.\d+$/, key);
  const matrix = gateMatrix(versions, readFileSync('just/common.just', 'utf8'));
  assert.equal(matrix.include.length % SHARDS, 0);
});

test('the previous release is the highest release tag, pre-releases and peeled refs aside', () => {
  const lsRemote = [
    'a\trefs/tags/v1.9.0',
    'b\trefs/tags/v1.25.0',
    'c\trefs/tags/v1.25.0^{}',
    'd\trefs/tags/v1.26.0-rc.1',
    'e\trefs/tags/v1.24.3',
    'f\trefs/tags/chart-0.20.0',
  ].join('\n');
  assert.equal(previousRelease(lsRemote), 'v1.25.0');
});

test('no release tag is an error', () => {
  assert.throws(() => previousRelease('a\trefs/tags/v2.0.0-rc.1\n'), /no vMAJOR/);
});
