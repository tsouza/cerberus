import assert from 'node:assert/strict';
import { test } from 'node:test';
import { ACCEPT_LABEL, acceptance, names, uncovered, verdict } from './latency-gate-verdict.mjs';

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
const NAMING = '## Accepted cost\n\nAccepting `promql/slow`: the cost buys the fix.';

function decide({ labels = [], body = '', reports = slow, eventName = 'pull_request' } = {}) {
  const { review, reason } = acceptance({ labels, body });
  return verdict({ reports, plan, malformed: [], eventName, review, reviewReason: reason });
}

test('a pull request whose shapes all hold against the merge base passes', () => {
  const v = decide({ reports: [report('26.3', [shape('a', 'unchanged'), shape('b', 'improved')]), report('26.8', [shape('a', 'unstable')])] });
  assert.equal(v.passes, true);
});

test('a regression against the merge base fails without the accept label', () => {
  const v = decide({ body: NAMING });
  assert.equal(v.passes, false);
  assert.equal(v.unaccepted.length, 2);
  assert.ok(v.lines.some((l) => /does not carry the perf-accepted label/.test(l)));
});

test('every failing merge-base verdict fails: new work and a new or changed refusal too', () => {
  for (const gateVerdict of ['new work', 'new refusal', 'refusal changed']) {
    const v = decide({ reports: [report('26.3', [shape('x', gateVerdict)]), report('26.8', [])] });
    assert.equal(v.passes, false, gateVerdict);
  }
});

test('the accept label with a body naming the shape accepts it', () => {
  const v = decide({ labels: [ACCEPT_LABEL], body: NAMING });
  assert.equal(v.passes, true);
  assert.ok(v.lines.every((l) => !/promql\/slow/.test(l) || /accepted by the perf-accepted label/.test(l)));
});

test('the accept label does not accept a shape the body does not name', () => {
  const v = decide({ labels: [ACCEPT_LABEL], body: 'Accepting `promql/slow_range`.' });
  assert.equal(v.passes, false);
  assert.equal(v.unaccepted.length, 2);
});

test('another label does not accept a cost', () => {
  assert.equal(decide({ labels: ['performance'], body: NAMING }).passes, false);
});

test('the accept label passes no coverage gap', () => {
  assert.equal(decide({ labels: [ACCEPT_LABEL], body: NAMING, reports: [report('26.3', [shape('promql/slow', 'regressed')])] }).passes, false);
});

test('a leg with no report, an unmeasured shape and a shape without a merge base each fail the gate', () => {
  assert.equal(decide({ reports: [report('26.3', [shape('a', 'unchanged')])] }).passes, false);
  const unmeasured = [report('26.3', [shape('a', 'unchanged')], { unmeasured: ['b'] }), report('26.8', [])];
  assert.equal(decide({ reports: unmeasured }).passes, false);
  const old = { id: 'a', ...comparison('unchanged'), head: side };
  assert.deepEqual(uncovered([report('26.3', [old]), report('26.8', [])], plan), ['ClickHouse 26.3: 1 shapes measured without a merge base']);
  assert.deepEqual(uncovered([], undefined), ['no report was written']);
});

test('a push records the verdicts without failing the run', () => {
  assert.equal(decide({ eventName: 'push' }).passes, true);
  assert.equal(decide({ eventName: 'workflow_dispatch' }).passes, false);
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
