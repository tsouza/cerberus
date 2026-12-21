import assert from 'node:assert/strict';
import { test } from 'node:test';
import { acceptingReview, names, uncovered, verdict } from './latency-gate-verdict.mjs';

const OWNER = 'tsouza';
const REVIEWER = 'perf-reviewer';
const HEAD = 'h'.repeat(40);
const OLDER = 'o'.repeat(40);

const side = { status: 200, refused: false };
const comparison = (v) => ({ verdict: v, cpu: { verdict: v }, memory: { verdict: 'unchanged' }, base: side });

function report(clickhouse, shapes, extra = {}) {
  return { clickhouse, slices: [1], shapes, ...extra };
}

function shape(id, gateVerdict) {
  return { id, ...comparison('unchanged'), head: side, merge_base: comparison(gateVerdict), fails: ['regressed', 'new work', 'new refusal', 'refusal changed'].includes(gateVerdict) };
}

const plan = { include: [{ clickhouse: '26.3', shard: 1, shards: 1 }, { clickhouse: '26.8', shard: 1, shards: 1 }] };
const slow = [report('26.3', [shape('promql/slow', 'regressed'), shape('promql/ok', 'unchanged')]), report('26.8', [shape('promql/slow', 'regressed')])];

function review(over = {}) {
  return { user: { login: REVIEWER }, state: 'APPROVED', commit_id: HEAD, author_association: 'COLLABORATOR', body: 'Accepting `promql/slow`: the cost buys the fix.', ...over };
}

function decide(reviews, { reviewer = REVIEWER, reports = slow, eventName = 'pull_request' } = {}) {
  const { review: accepting, reason } = acceptingReview({ reviews, reviewer, owner: OWNER, headSha: HEAD });
  return verdict({ reports, plan, malformed: [], eventName, review: accepting, reviewReason: reason });
}

test('a pull request whose shapes all hold against the merge base passes', () => {
  const v = decide([], { reports: [report('26.3', [shape('a', 'unchanged'), shape('b', 'improved')]), report('26.8', [shape('a', 'unstable')])] });
  assert.equal(v.passes, true);
});

test('a regression against the merge base fails without an accepting review', () => {
  const v = decide([]);
  assert.equal(v.passes, false);
  assert.equal(v.unaccepted.length, 2);
  assert.ok(v.lines.some((l) => /has not approved/.test(l)));
});

test('every failing merge-base verdict fails: new work and a new or changed refusal too', () => {
  for (const gateVerdict of ['new work', 'new refusal', 'refusal changed']) {
    const v = decide([], { reports: [report('26.3', [shape('x', gateVerdict)]), report('26.8', [])] });
    assert.equal(v.passes, false, gateVerdict);
  }
});

test("the second account's approval on the measured head, naming the shape, accepts it", () => {
  const v = decide([review()]);
  assert.equal(v.passes, true);
  assert.ok(v.lines.every((l) => !/promql\/slow/.test(l) || /accepted by the approving review/.test(l)));
});

test("an approval from the owner's account, the one agents act through, does not accept a cost", () => {
  assert.equal(decide([review({ user: { login: OWNER }, author_association: 'OWNER' })]).passes, false);
  // Nor does configuring the owner as the accepting account.
  const owned = decide([review({ user: { login: OWNER }, author_association: 'OWNER' })], { reviewer: OWNER });
  assert.equal(owned.passes, false);
  assert.ok(owned.lines.some((l) => /names the repository owner/.test(l)));
});

test('an approval older than the latest push does not accept a cost', () => {
  const v = decide([review({ commit_id: OLDER })]);
  assert.equal(v.passes, false);
  assert.ok(v.lines.some((l) => /a push after an approval needs a new one/.test(l)));
});

test('an approval that does not name a failing shape leaves it failing', () => {
  const v = decide([review({ body: 'LGTM, accepting `promql/slow_range`.' })]);
  assert.equal(v.passes, false);
  assert.equal(v.unaccepted.length, 2);
});

test('a later request for changes withdraws an approval, and a later comment does not', () => {
  assert.equal(decide([review(), review({ state: 'CHANGES_REQUESTED' })]).passes, false);
  assert.equal(decide([review(), review({ state: 'COMMENTED', body: 'note' })]).passes, true);
  assert.equal(decide([review(), review({ state: 'DISMISSED' })]).passes, false);
});

test("a review from an account without triage or write access does not count", () => {
  assert.equal(decide([review({ author_association: 'CONTRIBUTOR' })]).passes, false);
});

test('no configured account accepts nothing', () => {
  const v = decide([review()], { reviewer: '' });
  assert.equal(v.passes, false);
  assert.ok(v.lines.some((l) => /no PERF_ACCEPT_REVIEWER/.test(l)));
});

test('a leg with no report, an unmeasured shape and a shape without a merge base each fail the gate', () => {
  assert.equal(decide([], { reports: [report('26.3', [shape('a', 'unchanged')])] }).passes, false);
  const unmeasured = [report('26.3', [shape('a', 'unchanged')], { unmeasured: ['b'] }), report('26.8', [])];
  assert.equal(decide([], { reports: unmeasured }).passes, false);
  const old = { id: 'a', ...comparison('unchanged'), head: side };
  assert.deepEqual(uncovered([report('26.3', [old]), report('26.8', [])], plan), ['ClickHouse 26.3: 1 shapes measured without a merge base']);
  assert.deepEqual(uncovered([], undefined), ['no report was written']);
});

test('a push records the verdicts without failing the run', () => {
  assert.equal(decide([], { eventName: 'push' }).passes, true);
  assert.equal(decide([], { eventName: 'workflow_dispatch' }).passes, false);
});

test('a shape is named only as a whole ID', () => {
  assert.equal(names('accept `promql/a`', 'promql/a'), true);
  assert.equal(names('Accepting promql/a.', 'promql/a'), true);
  assert.equal(names('promql/a, promql/b', 'promql/a'), true);
  assert.equal(names('promql/a_range', 'promql/a'), false);
  assert.equal(names('x/promql/a', 'promql/a'), false);
  assert.equal(names(null, 'promql/a'), false);
});

test('the joined reports the workflow writes and reads back cover the plan', async () => {
  const { mkdtempSync, writeFileSync } = await import('node:fs');
  const { tmpdir } = await import('node:os');
  const { join } = await import('node:path');
  const { joinReports, readReports } = await import('./latency-gate-report.mjs');
  const leg = (clickhouse, shard) => ({
    clickhouse, shard, shards: 1, server_version: clickhouse, base: { ref: 'v', sha: 'a' }, head: { ref: 'h', sha: 'b' },
    rule: { floor: 0.1, unstable_cutoff: 0.2 }, pairs: 8, warmup: 1, shapes: [shape(`s-${clickhouse}`, 'unchanged')],
  });
  const dir = mkdtempSync(join(tmpdir(), 'latency-gate-verdict-'));
  for (const r of joinReports([leg('26.3', 1), leg('26.8', 1)])) writeFileSync(join(dir, `latency-gate-report-${r.clickhouse}.json`), JSON.stringify(r));
  const { reports, malformed } = readReports(dir);
  assert.deepEqual(uncovered(reports, plan, malformed), []);
});
