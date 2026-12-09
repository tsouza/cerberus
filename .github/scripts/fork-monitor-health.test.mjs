import assert from 'node:assert/strict';
import { test } from 'node:test';

import { MONITOR_STALENESS_DAYS, assessMonitor, parserTagFor, tagsRelease } from './fork-monitor-health.mjs';

const DAY_MS = 24 * 60 * 60 * 1000;
const NOW = new Date('2026-12-08T12:00:00Z');
const daysAgo = (d) => new Date(NOW.getTime() - d * DAY_MS);

// A live chain: active workflow, a success yesterday, and the latest release
// tagged on the fork.
const ALIVE = {
  workflowState: 'active',
  lastSuccessAt: daysAgo(1),
  release: { tag: 'v3.16.0', publishedAt: daysAgo(30) },
  forkTags: ['v0.315.0-cerberus-parser', 'v0.316.0-cerberus-parser'],
  now: NOW,
};

test('parserTagFor maps a release to its library-version fork tag', () => {
  assert.equal(parserTagFor('v3.16.0'), 'v0.316.0-cerberus-parser');
  assert.equal(parserTagFor('v3.15.1'), 'v0.315.1-cerberus-parser');
  assert.equal(parserTagFor('v4.0.2'), 'v0.400.2-cerberus-parser');
  assert.equal(parserTagFor('v3.16.0-rc.0'), null);
});

test('tagsRelease accepts the release tag with or without a .N revision, and nothing else', () => {
  const want = 'v0.316.0-cerberus-parser';
  assert.equal(tagsRelease([want], want), true);
  assert.equal(tagsRelease(['v0.316.0-cerberus-parser.1'], want), true);
  assert.equal(tagsRelease(['v0.316.0-cerberus-parser.12'], want), true);
  assert.equal(tagsRelease(['v0.316.0-cerberus-parser.x', 'v0.316.0-cerberus-parsers', 'v0.316.1-cerberus-parser'], want), false);
  assert.equal(tagsRelease(['v0.315.0-cerberus-parser.1'], want), false);
});

test('a release tagged with the .N revision the monitor carries is not reported', () => {
  assert.deepEqual(assessMonitor({ ...ALIVE, forkTags: ['v0.316.0-cerberus-parser.1', 'v0.317.0-cerberus-parser.1'], release: { tag: 'v3.17.0', publishedAt: daysAgo(30) } }), []);
});

test('a live chain has no problems', () => {
  assert.deepEqual(assessMonitor(ALIVE), []);
});

test('a workflow disabled for inactivity is reported', () => {
  const problems = assessMonitor({ ...ALIVE, workflowState: 'disabled_inactivity' });
  assert.equal(problems.length, 1);
  assert.match(problems[0], /`disabled_inactivity`, not `active`/);
});

test('a last success older than the bound is reported, one inside it is not', () => {
  assert.deepEqual(assessMonitor({ ...ALIVE, lastSuccessAt: daysAgo(MONITOR_STALENESS_DAYS - 0.5) }), []);
  const problems = assessMonitor({ ...ALIVE, lastSuccessAt: daysAgo(MONITOR_STALENESS_DAYS + 0.5) });
  assert.equal(problems.length, 1);
  assert.match(problems[0], /last successful daily\.yml run was .* more than 3 days ago/);
});

test('a monitor with no successful run is reported', () => {
  const problems = assessMonitor({ ...ALIVE, lastSuccessAt: null });
  assert.deepEqual(problems, ['tsouza/cerberus-forks-monitor\'s daily.yml has no successful run.']);
});

test('an untagged release is reported once it is older than the bound', () => {
  const untagged = { ...ALIVE, forkTags: ['v0.315.0-cerberus-parser'] };
  assert.deepEqual(assessMonitor({ ...untagged, release: { tag: 'v3.16.0', publishedAt: daysAgo(1) } }), []);
  const problems = assessMonitor(untagged);
  assert.equal(problems.length, 1);
  assert.match(problems[0], /v3\.16\.0 was published .* tsouza\/prometheus has no `v0\.316\.0-cerberus-parser` tag/);
});

// The state #4194 was filed on: the workflow disabled since 2026-09-28, and
// v3.16.0 (published 2026-11-04) untagged. Every check fires.
test('the 2026-12 outage trips all three checks', () => {
  const problems = assessMonitor({
    workflowState: 'disabled_inactivity',
    lastSuccessAt: new Date('2026-09-28T18:09:24Z'),
    release: { tag: 'v3.16.0', publishedAt: new Date('2026-11-04T16:06:52Z') },
    forkTags: ['v0.0.41-cerberus-parser', 'v0.315.0-cerberus-parser'],
    now: NOW,
  });
  assert.equal(problems.length, 3);
});

test('a non-semver latest release is reported rather than ignored', () => {
  const problems = assessMonitor({ ...ALIVE, release: { tag: 'nightly', publishedAt: daysAgo(1) } });
  assert.equal(problems.length, 1);
  assert.match(problems[0], /`nightly` is not a vMAJOR\.MINOR\.PATCH tag/);
});
