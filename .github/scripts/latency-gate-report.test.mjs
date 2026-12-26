import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdtempSync, readFileSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import {
  COMMENT_AUTHOR,
  COMMENT_MARKER,
  COMMENT_ROW_LIMIT,
  VERDICT_ORDER,
  gaps,
  joinReports,
  listed,
  missingLegs,
  postComment,
  rate,
  readReports,
  renderComment,
  renderSummary,
  verdictCounts,
} from './latency-gate-report.mjs';

const SCRIPT = fileURLToPath(new URL('./latency-gate-report.mjs', import.meta.url));

const judged = (verdict, change, pastBar = verdict === 'regressed' || verdict === 'improved') => ({
  base_median: 100,
  head_median: 100 * (1 + change),
  change,
  threshold: 0.03,
  verdict,
  past_bar: pastBar,
});
const side = (over = {}) => ({ status: 200, refused: false, statements: 1, cpu_us: 1000, peak_bytes: 1048576, read_rows: 10, read_bytes: 100, wall_ms: 5, ...over });

function comparison(verdict) {
  return {
    verdict,
    cpu: judged(verdict === 'unchanged' ? 'unchanged' : verdict, verdict === 'regressed' ? 1.5 : 0),
    memory: judged('unchanged', 0),
    base: side(),
    wall_change: 0,
  };
}

// shape is a shape whose verdict against the release is verdict and whose
// merge-base comparison is unchanged, unless over says otherwise.
function shape(id, verdict, over = {}) {
  return {
    id,
    source: 'fixture',
    ...comparison(verdict),
    head: side(),
    merge_base: comparison('unchanged'),
    fails: false,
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
  assert.match(body, /The gate fails on a shape the head regresses/);
});

test('a changed shape shows its planning time by phase where the server records it, a dash where it does not', () => {
  const at = (analysis) => side({ planning_us: { QueryAnalysisMicroseconds: analysis, QueryParseMicroseconds: 2000 } });
  const recorded = shape('promql/x', 'regressed', { base: at(75000), head: at(480000) });
  const row = (body) => body.split('\n').find((l) => l.startsWith('| `promql/x`'));
  assert.match(row(renderComment([leg('26.8', [recorded])], 'https://run')), /\| Analysis 75 ms → 480 ms, Parse 2\.00 ms → 2\.00 ms \|/);
  const cells = row(renderComment([leg('26.3', [shape('promql/x', 'regressed')])], 'https://run')).split(' | ');
  assert.equal(cells[4], '—');
});

test('a new refusal shows both answers instead of costs', () => {
  const refused = shape('logql/r', 'new refusal', { head: side({ refused: true, status: 422 }) });
  const body = renderComment([leg('26.8', [refused])], 'https://run');
  assert.match(body, /answers → HTTP 422/);
});

test('a cost over the merge base\'s own statements is listed as not failing', () => {
  const noise = shape('logql/noise', 'unchanged', { merge_base: { ...comparison('regressed'), same_statements: true } });
  const cost = shape('logql/cost', 'unchanged', { merge_base: { ...comparison('regressed'), same_statements: false }, fails: true });
  const quiet = shape('logql/quiet', 'unchanged', { merge_base: { ...comparison('unchanged'), same_statements: true } });
  for (const body of [renderComment([leg('26.8', [noise, cost, quiet])], 'https://run'), renderSummary([leg('26.8', [noise, cost, quiet])])]) {
    const [failing, notFailing] = body.split('### Against the previous release')[0].split('Measured past the bar, but not failing');
    assert.match(failing, /logql\/cost/);
    assert.doesNotMatch(failing, /logql\/noise/);
    assert.match(notFailing, /logql\/noise.*\*\*regressed\*\*.*\+150\.0%/);
    assert.doesNotMatch(notFailing, /logql\/(cost|quiet)/);
  }
  assert.doesNotMatch(renderComment([leg('26.8', [quiet])], 'https://run'), /not failing/);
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
      return new Response(
        JSON.stringify([
          { id: 1, body: 'other', user: { login: COMMENT_AUTHOR } },
          { id: 42, body: `${COMMENT_MARKER}\nold`, user: { login: COMMENT_AUTHOR } },
        ]),
        { status: 200 },
      );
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

test('an unstable shape is listed when the report marks its change past its bar', () => {
  const noisy = (pastBar) => shape('n', 'unstable', { cpu: { ...judged('unstable', 2.6, pastBar), threshold: 0.3 } });
  assert.equal(listed(undefined, noisy(true)), true);
  assert.equal(listed(undefined, noisy(false)), false);
  const joined = joinReports([
    leg('26.8', [noisy(true), shape('quiet', 'unstable', { memory: { ...judged('unstable', 0.5, false), threshold: 0.6 } })]),
  ]);
  const comment = renderComment(joined, 'u');
  assert.match(comment, /`n`/);
  assert.doesNotMatch(comment, /`quiet`/);
});

test("the header renders the rule's committed values, not rounded ones", () => {
  assert.equal(rate(0.098), '9.8%');
  assert.equal(rate(0.0664), '6.64%');
  const body = renderComment([{ ...leg('26.3', []), rule: { floor: 0.098, unstable_cutoff: 0.0664 } }], 'u');
  assert.match(body, /the 9\.8% floor; a shape whose threshold is above 6\.64% is noisy/);
});

test('a comment carrying the marker from another account is not edited', async () => {
  const requests = [];
  const fetchImpl = async (url, init = {}) => {
    requests.push(`${init.method ?? 'GET'} ${url}`);
    if (url.includes('?')) {
      return new Response(JSON.stringify([{ id: 9, body: `${COMMENT_MARKER}\nquoted`, user: { login: 'someone' } }]), { status: 200 });
    }
    return new Response('{}', { status: 201 });
  };
  assert.equal(await postComment({ repo: 'o/r', number: 7, token: 't', body: 'new', fetchImpl }), 'created');
  assert.ok(!requests.some((r) => r.startsWith('PATCH')));
});

test('a malformed report is named and the readable ones still render', () => {
  const dir = mkdtempSync(join(tmpdir(), 'latency-gate-report-'));
  writeFileSync(join(dir, 'good.json'), JSON.stringify(leg('26.3', [shape('promql/y', 'regressed')])));
  writeFileSync(join(dir, 'truncated.json'), '{"clickhouse": "26.8", "shapes": [');
  writeFileSync(join(dir, 'other.json'), JSON.stringify({ clickhouse: '26.8', shapes: 'none' }));
  const { reports, malformed } = readReports(dir);
  assert.deepEqual(reports.map((r) => r.clickhouse), ['26.3']);
  assert.deepEqual(malformed.map((m) => m.path.split('/').pop()).sort(), ['other.json', 'truncated.json']);
  const body = renderComment(reports, 'u', undefined, malformed);
  assert.match(body, /`truncated\.json`: not a readable report/);
  assert.match(body, /`other\.json`: not a readable report \(not a latency gate report\)/);
  assert.match(body, /promql\/y/);
});

test('the script exits 0 on malformed input and reports it', () => {
  const dir = mkdtempSync(join(tmpdir(), 'latency-gate-report-'));
  writeFileSync(join(dir, 'broken.json'), 'not json');
  const summary = join(dir, 'summary.md');
  writeFileSync(summary, '');
  for (const env of [
    { MODE: 'summary', REPORTS: dir },
    { MODE: 'comment', REPORTS: dir, PLAN: '{not json' },
  ]) {
    const result = spawnSync(process.execPath, [SCRIPT], { env: { PATH: process.env.PATH, GITHUB_STEP_SUMMARY: summary, ...env }, encoding: 'utf8' });
    assert.equal(result.status, 0, `${env.MODE}: ${result.stderr}`);
  }
  const written = readFileSync(summary, 'utf8');
  assert.match(written, /`broken\.json`: not a readable report/);
  assert.match(written, /`PLAN`: not a readable report/);
});

test('an unmeasurable fixture is named with its reason', () => {
  const reports = joinReports([
    { ...leg('26.3', [shape('a', 'unchanged')], 1), unmeasurable: [{ id: 'promql/bad', reason: 'range_step: invalid duration' }] },
    leg('26.3', [shape('b', 'unchanged')], 2),
  ]);
  assert.deepEqual(reports[0].unmeasurable.map((u) => u.id), ['promql/bad']);
  assert.match(renderComment(reports, 'u'), /`promql\/bad` is unmeasurable \(range_step: invalid duration\)/);
});

test('the gate section lists the shapes that fail against the merge base, with the merge-base figures', () => {
  const failingShape = shape('promql/slow', 'regressed', {
    merge_base: { ...comparison('regressed'), base: side({ cpu_us: 4000 }) },
    fails: true,
  });
  const reports = [leg('26.8', [failingShape, shape('promql/old', 'regressed')])];
  const body = renderComment(reports, 'u');
  const gate = body.slice(body.indexOf('### Against the merge base'), body.indexOf('### Against the previous release'));
  assert.match(gate, /`promql\/slow`/);
  assert.match(gate, /4\.00 ms → 1\.00 ms/);
  assert.doesNotMatch(gate, /promql\/old/);
  const release = body.slice(body.indexOf('### Against the previous release'));
  assert.match(release, /promql\/old/);
  assert.match(renderComment([leg('26.8', [shape('promql/old', 'regressed')])], 'u'), /No shape fails the gate/);
});

test('a report without merge-base comparisons still reads, its gate counts unjudged', () => {
  const old = shape('promql/a', 'unchanged');
  delete old.merge_base;
  delete old.fails;
  const dir = mkdtempSync(join(tmpdir(), 'latency-gate-report-'));
  writeFileSync(join(dir, 'old.json'), JSON.stringify(leg('26.3', [old])));
  const { reports, malformed } = readReports(dir);
  assert.equal(malformed.length, 0);
  assert.match(verdictCounts(reports, (s) => s.merge_base), /\| 26\.3 \(26\.3\.1\.1\) \| 0 \| 0 \| 0 \| 0 \| 0 \| 0 \| 0 \| 0 \| 1 \| 0 \|/);
});

test('joined reports read back keep the slices they hold, so no planned leg reads as missing', () => {
  const plan = { include: [1, 2].flatMap((shard) => ['26.3', '26.8'].map((clickhouse) => ({ clickhouse, shard, shards: 2 }))) };
  const joined = joinReports([
    leg('26.3', [shape('a', 'unchanged')], 1),
    leg('26.3', [shape('b', 'unchanged')], 2),
    leg('26.8', [shape('a', 'unchanged')], 1),
    leg('26.8', [shape('b', 'unchanged')], 2),
  ]);
  const dir = mkdtempSync(join(tmpdir(), 'latency-gate-report-'));
  for (const r of joined) writeFileSync(join(dir, `latency-gate-report-${r.clickhouse}.json`), JSON.stringify(r));
  const { reports } = readReports(dir);
  assert.deepEqual(reports.map((r) => r.slices), [[1, 2], [1, 2]]);
  assert.deepEqual(missingLegs(plan, reports), []);
  assert.equal(reports[0].shapes.length, 2);
});
