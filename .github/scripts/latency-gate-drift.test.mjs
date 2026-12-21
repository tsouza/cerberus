import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  ISSUE_MARKER,
  MAX_POINTS,
  append,
  fresh,
  issueFor,
  locate,
  openIssues,
  pointFrom,
  reportedSteps,
  screen,
} from './latency-gate-drift.mjs';
import { changePoints, welch } from './lib/change-point.mjs';

// noise is a seeded generator of uniform noise in [-amplitude/2,
// amplitude/2): the same series on every run.
function noise(seed, amplitude) {
  let s = seed;
  return () => {
    s = (s * 1103515245 + 12345) % 2147483648;
    return amplitude * (s / 2147483648 - 0.5);
  };
}

const sha = (i) => String(i).padStart(40, '0');

// storedSeries is a series of `points` main commits measured against one
// release: `keys` CPU series of 4% noise around no change, and, from point
// `stepAt` on, a step of `step` (relative) on the first one.
function storedSeries({ points = 30, keys = 50, stepAt = -1, step = 0 } = {}) {
  const draw = noise(7, 0.04);
  const series = { version: 1, points: [] };
  for (let i = 0; i < points; i++) {
    const values = {};
    for (let k = 0; k < keys; k++) values[`26.8|promql/s${k}|cpu`] = draw() + (k === 0 && stepAt >= 0 && i >= stepAt ? Math.log1p(step) : 0);
    series.points.push({ sha: sha(i), run: String(i), base: 'release', values });
  }
  return series;
}

test('a synthetic step injected into the stored main series is reported at the commit it was injected at', () => {
  const steps = screen(storedSeries({ stepAt: 18, step: 0.12 }));
  assert.equal(steps.length, 1);
  assert.equal(steps[0].key, '26.8|promql/s0|cpu');
  assert.equal(steps[0].before, sha(17));
  assert.equal(steps[0].after, sha(18));
  assert.ok(steps[0].step > 0.1 && steps[0].step < 0.14, String(steps[0].step));
});

test('the same series without the step, and with a step down, report nothing', () => {
  assert.deepEqual(screen(storedSeries()), []);
  assert.deepEqual(screen(storedSeries({ stepAt: 18, step: -0.2 })), []);
});

test('a step smaller than MIN_STEP is not reported however steady', () => {
  assert.deepEqual(screen(storedSeries({ stepAt: 15, step: 0.03 })), []);
});

test('only the points measured against the newest release are screened', () => {
  const series = storedSeries({ stepAt: 18, step: 0.12 });
  // A release cut at point 20: the step now sits before the new base.
  for (const p of series.points.slice(20)) p.base = 'next-release';
  assert.deepEqual(screen(series), []);
});

test('the series keeps one point per commit and at most MAX_POINTS', () => {
  let series = { version: 1, points: [] };
  for (let i = 0; i < MAX_POINTS + 5; i++) series = append(series, { sha: sha(i), values: {} });
  series = append(series, { sha: sha(MAX_POINTS + 4), values: { again: 1 } });
  assert.equal(series.points.length, MAX_POINTS);
  assert.equal(series.points[0].sha, sha(5));
  assert.deepEqual(series.points.at(-1).values, { again: 1 });
});

test("a run's point is each judged shape metric's log change against the release", () => {
  const side = { refused: false };
  const j = (verdict, change) => ({ verdict, change });
  const reports = [
    {
      clickhouse: '26.3',
      base: { sha: 'r' },
      head: { sha: 'h' },
      shapes: [
        { id: 'a', base: side, head: side, cpu: j('regressed', 0.5), memory: j('unjudged', 0) },
        { id: 'b', base: { refused: true }, head: side, cpu: j('unjudged', 0), memory: j('unjudged', 0) },
      ],
    },
  ];
  const p = pointFrom(reports, 9);
  assert.deepEqual(p, { sha: 'h', run: '9', base: 'r', values: { '26.3|a|cpu': Math.log1p(0.5) } });
});

test('a step an earlier issue reported, at or near the same commit, is not reported again', () => {
  const series = storedSeries({ stepAt: 18, step: 0.12 });
  const steps = screen(series);
  const earlier = reportedSteps([issueFor('o/r', steps).body, 'unrelated body', `${ISSUE_MARKER}not json -->`]);
  assert.deepEqual(earlier, [{ after: sha(18), keys: ['26.8|promql/s0|cpu'] }]);
  assert.deepEqual(fresh(steps, earlier, series), []);
  assert.deepEqual(fresh(steps, [{ after: sha(16), keys: ['26.8|promql/s0|cpu'] }], series), []);
  assert.equal(fresh(steps, [{ after: sha(2), keys: ['26.8|promql/s0|cpu'] }], series).length, 1);
  assert.equal(fresh(steps, [{ after: sha(18), keys: ['26.8|promql/s1|cpu'] }], series).length, 1);
});

test('the issue names the commit range and every shape that stepped up', () => {
  const { title, body, labels } = issueFor('o/r', screen(storedSeries({ stepAt: 18, step: 0.12 })));
  assert.match(title, /^perf: main's cost stepped up between 000000000 and 000000000 on 1 shape metrics$/);
  assert.match(body, new RegExp(`compare/${sha(17)}\\.\\.\\.${sha(18)}`));
  assert.match(body, /\| `promql\/s0` \| 26\.8 \| CPU \| \+1[0-3]\.\d% \|/);
  assert.deepEqual(labels, ['performance']);
});

test('the screen opens one issue per new commit range and none for one already reported', async () => {
  const series = storedSeries({ stepAt: 18, step: 0.12 });
  const steps = screen(series);
  for (const [bodies, opened] of [
    [[], 1],
    [[issueFor('o/r', steps).body], 0],
  ]) {
    const requests = [];
    const fetchImpl = async (url, init = {}) => {
      requests.push(`${init.method ?? 'GET'} ${url}`);
      if (url.includes('/search/issues')) return new Response(JSON.stringify({ items: bodies.map((body) => ({ body })) }), { status: 200 });
      return new Response('{}', { status: 201 });
    };
    const titles = await openIssues({ repo: 'o/r', token: 't', series, steps, fetchImpl });
    assert.equal(titles.length, opened);
    assert.equal(requests.filter((r) => r.startsWith('POST https://api.github.com/repos/o/r/issues')).length, opened);
  }
});

test("the series continues from the latest earlier main run's unexpired artifact", async () => {
  const artifacts = [
    { expired: false, workflow_run: { id: 30, head_branch: 'main' } },
    { expired: false, workflow_run: { id: 29, head_branch: 'perf/x' } },
    { expired: true, workflow_run: { id: 28, head_branch: 'main' } },
    { expired: false, workflow_run: { id: 27, head_branch: 'main' } },
  ];
  const fetchImpl = async () => new Response(JSON.stringify({ artifacts }), { status: 200 });
  assert.equal(await locate({ repo: 'o/r', token: 't', runId: '30', fetchImpl }), '27');
  assert.equal(await locate({ repo: 'o/r', token: 't', runId: '31', fetchImpl }), '30');
  const none = async () => new Response(JSON.stringify({ artifacts: [] }), { status: 200 });
  assert.equal(await locate({ repo: 'o/r', token: 't', runId: '1', fetchImpl: none }), '');
});

test("Welch's test gives the textbook p-value, and E-Divisive splits a series where its mean moves", () => {
  // scipy.stats.ttest_ind([1..6], [3..8], equal_var=False): p = 0.09379.
  assert.ok(Math.abs(welch([1, 2, 3, 4, 5, 6], [3, 4, 5, 6, 7, 8]) - 0.09379) < 1e-4);
  const xs = [0, 0.01, -0.01, 0, 0.01, 0, -0.01, 1, 1.01, 0.99, 1, 1.01, 0.99, 1];
  assert.deepEqual(changePoints(xs, { minSegment: 3, maxPvalue: 1e-3, minMagnitude: 0.5 }).map((c) => c.index), [7]);
  assert.deepEqual(changePoints(xs, { minSegment: 3, maxPvalue: 1e-3, minMagnitude: 2 }), []);
  assert.deepEqual(changePoints(xs.slice(0, 5), { minSegment: 3, maxPvalue: 1, minMagnitude: 0 }), []);
});
