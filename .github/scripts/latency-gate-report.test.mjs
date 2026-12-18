import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  COMMENT_MARKER,
  COMMENT_ROW_LIMIT,
  VERDICT_ORDER,
  gaps,
  joinReports,
  missingLegs,
  movedPastItsNoise,
  postComment,
  renderComment,
  renderSummary,
  verdictCounts,
} from './latency-gate-report.mjs';

const judged = (verdict, change) => ({ base_median: 100, head_median: 100 * (1 + change), change, threshold: 0.03, verdict });
const side = (over = {}) => ({ status: 200, refused: false, statements: 1, cpu_us: 1000, peak_bytes: 1048576, read_rows: 10, read_bytes: 100, wall_ms: 5, ...over });

function shape(id, verdict, over = {}) {
  return {
    id,
    source: 'fixture',
    verdict,
    cpu: judged(verdict === 'unchanged' ? 'unchanged' : verdict, verdict === 'regressed' ? 1.5 : 0),
    memory: judged('unchanged', 0),
    base: side(),
    head: side(),
    wall_change: 0,
    ...over,
  };
}

function leg(clickhouse, shapes, shard = 1) {
  return {
    clickhouse,
    shard,
    shards: 2,
    server_version: `${clickhouse}.1.1`,
    base: { ref: 'v1.25.0', sha: 'aaaaaaaaaaaa' },
    head: { ref: 'pr', sha: 'bbbbbbbbbbbb' },
    rule: { floor: 0.1, unstable_cutoff: 0.2 },
    pairs: 8,
    warmup: 1,
    shapes,
  };
}

test('the legs of one server join into one report, servers floor first, shapes by ID', () => {
  const joined = joinReports([
    leg('26.8', [shape('b', 'unchanged')]),
    leg('26.3', [shape('z', 'unchanged')]),
    leg('26.8', [shape('a', 'regressed')]),
  ]);
  assert.deepEqual(joined.map((r) => r.clickhouse), ['26.3', '26.8']);
  assert.deepEqual(joined[1].shapes.map((s) => s.id), ['a', 'b']);
});

test('the counts tally every verdict per server', () => {
  const counts = verdictCounts([leg('26.3', [shape('a', 'regressed'), shape('b', 'unchanged'), shape('c', 'unchanged')])]);
  const row = counts.split('\n').find((l) => l.startsWith('| 26.3'));
  const cells = row.split('|').map((c) => c.trim());
  const at = (verdict) => cells[2 + VERDICT_ORDER.indexOf(verdict)];
  assert.equal(at('regressed'), '1', 'regressed');
  assert.equal(at('unchanged'), '2', 'unchanged');
});

test('the comment lists the changed shapes, worst first, and none of the unchanged ones', () => {
  const body = renderComment(
    [leg('26.3', [shape('promql/x', 'improved'), shape('promql/y', 'regressed'), shape('promql/z', 'unchanged')])],
    'https://run',
  );
  assert.ok(body.startsWith(COMMENT_MARKER));
  assert.ok(body.indexOf('promql/y') < body.indexOf('promql/x'));
  assert.ok(!body.includes('promql/z'));
  assert.match(body, /\+150\.0%/);
  assert.match(body, /Report only/);
});

test('a new refusal shows both answers instead of costs', () => {
  const refused = shape('logql/r', 'new refusal', { head: side({ refused: true, status: 422 }) });
  const body = renderComment([leg('26.8', [refused])], 'https://run');
  assert.match(body, /answers → HTTP 422/);
});

test('the comment caps its table and points at the summary for the rest', () => {
  const many = Array.from({ length: COMMENT_ROW_LIMIT + 3 }, (_, i) => shape(`s${String(i).padStart(3, '0')}`, 'regressed'));
  const body = renderComment([leg('26.3', many)], 'https://run');
  assert.match(body, /3 more rows are in the run's summary/);
});

test('no report says the measurement did not finish', () => {
  assert.match(renderComment([], 'https://run'), /did not finish/);
  assert.match(renderSummary([]), /did not finish/);
});

test('the summary lists every shape that is not unchanged', () => {
  const body = renderSummary([leg('26.3', [shape('a', 'unstable'), shape('b', 'unchanged')])]);
  assert.match(body, /`a`/);
  assert.ok(!body.includes('`b`'));
});

test('the comment is edited in place when an earlier run left one', async () => {
  const requests = [];
  const fetchImpl = async (url, init = {}) => {
    requests.push(`${init.method ?? 'GET'} ${url}`);
    if (url.includes('/issues/7/comments?')) {
      return new Response(JSON.stringify([{ id: 1, body: 'other' }, { id: 42, body: `${COMMENT_MARKER}\nold` }]), { status: 200 });
    }
    return new Response(JSON.stringify({}), { status: 200 });
  };
  const how = await postComment({ repo: 'o/r', number: '7', token: 't', body: 'new', fetchImpl });
  assert.equal(how, 'edited');
  assert.ok(requests.includes('PATCH https://api.github.com/repos/o/r/issues/comments/42'));
});

test('the comment is created on the first run', async () => {
  const requests = [];
  const fetchImpl = async (url, init = {}) => {
    requests.push(`${init.method ?? 'GET'} ${url}`);
    if (url.includes('?')) return new Response('[]', { status: 200 });
    return new Response('{}', { status: 201 });
  };
  assert.equal(await postComment({ repo: 'o/r', number: 7, token: 't', body: 'new', fetchImpl }), 'created');
  assert.ok(requests.includes('POST https://api.github.com/repos/o/r/issues/7/comments'));
});

test('a leg that wrote no report and a leg that ran out of time are both named', () => {
  const reports = joinReports([
    leg('26.3', [shape('a', 'unchanged')], 1),
    { ...leg('26.3', [shape('b', 'unchanged')], 2), unmeasured: ['c', 'd'] },
    leg('26.8', [shape('a', 'unchanged')], 2),
  ]);
  const plan = { include: [1, 2].flatMap((shard) => ['26.3', '26.8'].map((clickhouse) => ({ clickhouse, shard, shards: 2 }))) };
  assert.deepEqual(missingLegs(plan, reports), ['ClickHouse 26.8 slice 1 of 2']);
  const note = gaps(plan, reports);
  assert.match(note, /26\.8 slice 1 of 2: no report/);
  assert.match(note, /26\.3: 2 shapes unmeasured/);
  assert.match(renderComment(reports, 'u', plan), /Not covered/);
  assert.equal(gaps({ include: [{ clickhouse: '26.8', shard: 2, shards: 2 }] }, reports.slice(1)), '');
});

test('an unstable shape is listed when its change passes its threshold and the floor', () => {
  const report = leg('26.8', []);
  const noisy = (change) => shape('n', 'unstable', { cpu: { ...judged('unstable', change), threshold: 0.3 } });
  assert.equal(movedPastItsNoise(report, noisy(2.6)), true);
  assert.equal(movedPastItsNoise(report, noisy(0.2)), false);
  const joined = joinReports([{ ...report, shapes: [noisy(2.6), shape('quiet', 'unstable', { cpu: { ...judged('unstable', 0.01), threshold: 0.3 } })] }]);
  const comment = renderComment(joined, 'u');
  assert.match(comment, /`n`/);
  assert.doesNotMatch(comment, /`quiet`/);
});
