// latency-gate-report.mjs — render the latency gate's reports and post them.
//
// Each latency-gate-measure leg writes one report (test/perf/latencygate,
// report.go): the two builds it compared on one ClickHouse server, the rule it
// judged with, and every shape's medians, changes, thresholds and verdict. The
// Go harness is the single source of every verdict; this script renders them
// and never re-derives one.
//
// Modes (MODE):
//   summary   render REPORTS' shapes into $GITHUB_STEP_SUMMARY: the verdict
//             counts and every shape whose verdict is not `unchanged`.
//   comment   render the same counts and the shapes whose verdict is a
//             change (regressed, improved, a refusal that appeared or was
//             lifted) and post them on PR_NUMBER as one comment, edited in
//             place on later runs. With no PR_NUMBER (a dispatch), the
//             comment's text goes to the step summary only.
//
// Env contract:
//   MODE          summary | comment.
//   REPORTS       a report file, or a directory searched for *.json reports;
//                 the legs of one server are joined into one report.
//   MERGED_DIR    where the joined reports are written, one per server
//                 (optional).
//   PR_NUMBER     the pull request to comment on (comment mode).
//   GITHUB_TOKEN  a token that may write the pull request's comments.
//   REPO          owner/name.
//   RUN_URL       this run's URL, linked from the comment.
//   PLAN          the plan's matrix ({ include: [...] }, latency-gate-plan.mjs),
//                 against which the comment names every leg that wrote no
//                 report (comment mode; optional).
//
// Exit codes: always 0. The gate reports and never fails a run: a leg that
// wrote no report, and a report that cannot be read, are named in the
// comment; a refused comment, and any other failure to render, is a notice.

import { mkdirSync, readFileSync, readdirSync, writeFileSync } from 'node:fs';
import { basename, join } from 'node:path';
import process from 'node:process';
import { pathToFileURL } from 'node:url';
import { appendStepSummary, notice } from './lib/gh.mjs';
import { DEFAULT_API_BASE, NOT_FOUND_THROW, ghJSON, ghPaginate, issueNumber } from './lib/gh-api.mjs';

// COMMENT_MARKER identifies the gate's comment among a pull request's, and
// COMMENT_AUTHOR the account that posts it (the workflow's GITHUB_TOKEN):
// a comment carrying the marker from anyone else is not the gate's to edit.
export const COMMENT_MARKER = '<!-- latency-gate -->';
export const COMMENT_AUTHOR = 'github-actions[bot]';

// VERDICT_ORDER lists the verdicts worst first, as the tables sort them.
export const VERDICT_ORDER = [
  'new refusal',
  'refusal changed',
  'new work',
  'regressed',
  'unstable',
  'refusal lifted',
  'improved',
  'both refuse',
  'unjudged',
  'unchanged',
];

// CHANGE_VERDICTS are the verdicts the comment lists shape by shape.
const CHANGE_VERDICTS = new Set(['new refusal', 'refusal changed', 'new work', 'regressed', 'refusal lifted', 'improved']);

// listed is whether the comment lists a shape row by row: a change verdict,
// or an unstable shape whose CPU or memory change the Go report marks past
// both its threshold and the floor (past_bar), so a large change on a noisy
// shape is in front of the reader.
export function listed(_report, shape) {
  return CHANGE_VERDICTS.has(shape.verdict) || (shape.verdict === 'unstable' && (shape.cpu.past_bar || shape.memory.past_bar));
}

// COMMENT_ROW_LIMIT caps the comment's table; the step summary lists every
// row, and the run's artifacts carry every report.
export const COMMENT_ROW_LIMIT = 60;

// validReport is whether a parsed file has the shape of a gate report
// (report.go) as far as this script reads it.
function validReport(r) {
  const judgment = (j) => j !== null && typeof j === 'object' && typeof j.verdict === 'string';
  const side = (s) => s !== null && typeof s === 'object' && typeof s.refused === 'boolean';
  return (
    r !== null &&
    typeof r === 'object' &&
    typeof r.clickhouse === 'string' &&
    r.rule !== null &&
    typeof r.rule === 'object' &&
    typeof r.rule.floor === 'number' &&
    typeof r.rule.unstable_cutoff === 'number' &&
    Array.isArray(r.shapes) &&
    r.shapes.every(
      (s) => typeof s?.id === 'string' && typeof s.verdict === 'string' && judgment(s.cpu) && judgment(s.memory) && side(s.base) && side(s.head),
    )
  );
}

// readFiles reads one report file, or every *.json file under a directory,
// into legs and the files that are not a readable report (malformed, with
// the reason). A path that does not exist holds no report. The file is read
// without a prior existence or type check, so nothing can change between a
// check and the read.
export function readFiles(path, out = { legs: [], malformed: [] }) {
  let text;
  try {
    text = readFileSync(path, 'utf8');
  } catch (err) {
    if (err.code === 'ENOENT') return out;
    if (err.code !== 'EISDIR') {
      out.malformed.push({ path, reason: err.message });
      return out;
    }
    for (const entry of readdirSync(path, { recursive: true })) {
      if (String(entry).endsWith('.json')) readFiles(join(path, String(entry)), out);
    }
    return out;
  }
  try {
    const report = JSON.parse(text);
    if (validReport(report)) out.legs.push(report);
    else out.malformed.push({ path, reason: 'not a latency gate report' });
  } catch (err) {
    out.malformed.push({ path, reason: err.message });
  }
  return out;
}

// joinReports joins the legs' reports of each server into one: the legs of a
// server measured the same builds with the same rule, each its own slice of
// the corpus. A joined report lists the slices it holds and every shape a
// leg left unmeasured. Servers come floor first, shapes by ID.
export function joinReports(legs) {
  const byLine = new Map();
  for (const leg of legs) {
    const joined = byLine.get(leg.clickhouse);
    if (joined) {
      joined.shapes.push(...leg.shapes);
      joined.slices.push(leg.shard);
      joined.unmeasured.push(...(leg.unmeasured ?? []));
      joined.unmeasurable.push(...(leg.unmeasurable ?? []));
    } else {
      const { shard, ...rest } = leg;
      byLine.set(leg.clickhouse, {
        ...rest,
        shapes: [...leg.shapes],
        slices: [shard],
        unmeasured: [...(leg.unmeasured ?? [])],
        unmeasurable: [...(leg.unmeasurable ?? [])],
      });
    }
  }
  const reports = [...byLine.values()].sort((a, b) => compareLines(a.clickhouse, b.clickhouse));
  for (const r of reports) {
    r.shapes.sort((a, b) => a.id.localeCompare(b.id));
    r.slices.sort((a, b) => a - b);
    r.unmeasured.sort();
    r.unmeasurable.sort((a, b) => a.id.localeCompare(b.id));
  }
  return reports;
}

// missingLegs is every leg of the plan's matrix ({ include: [{ clickhouse,
// shard }] }) whose report is not among the joined reports.
export function missingLegs(plan, reports) {
  const have = new Set(reports.flatMap((r) => (r.slices ?? []).map((slice) => `${r.clickhouse}/${slice}`)));
  return (plan?.include ?? [])
    .filter((leg) => !have.has(`${leg.clickhouse}/${leg.shard}`))
    .map((leg) => `ClickHouse ${leg.clickhouse} slice ${leg.shard} of ${leg.shards}`);
}

// gaps is the note on what the reports do not cover: report files that could
// not be read, legs that wrote no report, fixtures the gate could not request
// or seed, and shapes a leg left unmeasured at its deadline.
export function gaps(plan, reports, malformed = []) {
  const lines = malformed.map(({ path, reason }) => `- \`${basename(path)}\`: not a readable report (${reason}), so none of its shapes is judged.`);
  lines.push(...missingLegs(plan, reports).map((leg) => `- ${leg}: no report, so none of its shapes is judged.`));
  for (const r of reports) {
    for (const u of r.unmeasurable ?? []) {
      lines.push(`- ClickHouse ${r.clickhouse}: \`${u.id}\` is unmeasurable (${u.reason}).`);
    }
    if ((r.unmeasured ?? []).length > 0) {
      lines.push(`- ClickHouse ${r.clickhouse}: ${r.unmeasured.length} shapes unmeasured at the leg's deadline (${r.unmeasured.slice(0, GAP_SHAPE_LIMIT).map((id) => `\`${id}\``).join(', ')}${r.unmeasured.length > GAP_SHAPE_LIMIT ? ', …' : ''}).`);
    }
  }
  return lines.length === 0 ? '' : '**Not covered:**\n\n' + lines.join('\n') + '\n\n';
}

// GAP_SHAPE_LIMIT is how many unmeasured shapes a gap line names.
const GAP_SHAPE_LIMIT = 10;

// readReports reads every leg's report under path and joins them by server,
// with the files that are not a readable report.
export function readReports(path) {
  const { legs, malformed } = readFiles(path);
  return { reports: joinReports(legs), malformed };
}

function compareLines(a, b) {
  const [am, an] = a.split('.').map(Number);
  const [bm, bn] = b.split('.').map(Number);
  return am - bm || an - bn;
}

// rate renders a rule's relative value as a percentage at the precision it
// is committed with: 0.098 is 9.8%, 0.0664 is 6.64%.
export function rate(x) {
  return `${Number((100 * x).toFixed(4))}%`;
}

function pct(x) {
  return `${x >= 0 ? '+' : ''}${(100 * x).toFixed(1)}%`;
}

function ms(micros) {
  return `${(micros / 1000).toFixed(micros < 10000 ? 2 : 0)} ms`;
}

function mib(bytes) {
  return `${(bytes / (1024 * 1024)).toFixed(1)} MiB`;
}

function metric(judgment, base, head, unit) {
  if (judgment.verdict === 'unjudged') return '—';
  return `${unit(base)} → ${unit(head)} (${pct(judgment.change)} ±${(100 * judgment.threshold).toFixed(1)}%)`;
}

// shapeRow is one shape's table row.
export function shapeRow(report, shape) {
  const refusal = (side) => (side.refused ? `HTTP ${side.status}` : 'answers');
  const answered = !shape.base.refused && !shape.head.refused;
  return [
    `\`${shape.id}\``,
    report.clickhouse,
    `**${shape.verdict}**${shape.unsteady ? ' (query log incomplete)' : ''}`,
    answered ? metric(shape.cpu, shape.base.cpu_us, shape.head.cpu_us, ms) : `${refusal(shape.base)} → ${refusal(shape.head)}`,
    answered ? metric(shape.memory, shape.base.peak_bytes, shape.head.peak_bytes, mib) : '—',
    answered ? `${shape.base.read_rows} → ${shape.head.read_rows}` : '—',
    answered ? pct(shape.wall_change) : '—',
  ];
}

const TABLE_HEADER =
  '| Shape | ClickHouse | Verdict | CPU (base → head, change ± threshold) | Peak memory | Rows read | Wall |\n' +
  '| --- | --- | --- | --- | --- | --- | --- |\n';

// verdictCounts is how many shapes carry each verdict, per report.
export function verdictCounts(reports) {
  const lines = ['| ClickHouse | ' + VERDICT_ORDER.join(' | ') + ' |', '| --- |' + ' ---: |'.repeat(VERDICT_ORDER.length)];
  for (const r of reports) {
    const counts = Object.fromEntries(VERDICT_ORDER.map((v) => [v, 0]));
    for (const s of r.shapes) counts[s.verdict] = (counts[s.verdict] ?? 0) + 1;
    lines.push(`| ${r.clickhouse} (${r.server_version}) | ` + VERDICT_ORDER.map((v) => counts[v]).join(' | ') + ' |');
  }
  return lines.join('\n') + '\n';
}

// rowsWhere is every shape of every report that keep(report, shape) passes,
// worst verdict first, then by shape and server.
export function rowsWhere(reports, keep) {
  const rows = [];
  for (const r of reports) {
    for (const s of r.shapes) if (keep(r, s)) rows.push({ report: r, shape: s });
  }
  rows.sort(
    (a, b) =>
      VERDICT_ORDER.indexOf(a.shape.verdict) - VERDICT_ORDER.indexOf(b.shape.verdict) ||
      a.shape.id.localeCompare(b.shape.id) ||
      compareLines(a.report.clickhouse, b.report.clickhouse),
  );
  return rows;
}

function header(reports) {
  const r = reports[0];
  const short = (sha) => (sha ? sha.slice(0, 9) : '?');
  return (
    `Base \`${r.base.ref}\` (${short(r.base.sha)}) against head \`${r.head.ref}\` (${short(r.head.sha)}), ` +
    `${r.pairs} interleaved pairs per shape after ${r.warmup} warm-up. A change counts above both its ` +
    `bootstrap threshold and the ${rate(r.rule.floor)} floor; a threshold above ` +
    `${rate(r.rule.unstable_cutoff)} is unstable and not judged. Report only: no verdict fails ` +
    'the run.\n\n'
  );
}

// renderSummary is the step summary: counts and every shape not unchanged.
export function renderSummary(reports, plan, malformed = []) {
  if (reports.length === 0) {
    return '## Latency gate\n\nNo report was written: the measurement did not finish.\n\n' + gaps(plan, reports, malformed);
  }
  const rows = rowsWhere(reports, (_, s) => s.verdict !== 'unchanged');
  let out = '## Latency gate\n\n' + header(reports) + verdictCounts(reports) + '\n' + gaps(plan, reports, malformed);
  if (rows.length > 0) {
    out += TABLE_HEADER + rows.map(({ report, shape }) => '| ' + shapeRow(report, shape).join(' | ') + ' |').join('\n') + '\n';
  }
  return out;
}

// renderComment is the pull request comment: counts and every changed shape,
// up to COMMENT_ROW_LIMIT rows.
export function renderComment(reports, runUrl, plan, malformed = []) {
  let out = COMMENT_MARKER + '\n## Latency gate\n\n';
  if (reports.length === 0) {
    return out + `No report was written: the measurement did not finish ([run](${runUrl})).\n\n` + gaps(plan, reports, malformed);
  }
  out += header(reports) + verdictCounts(reports) + '\n' + gaps(plan, reports, malformed);
  const rows = rowsWhere(reports, listed);
  if (rows.length === 0) {
    out += 'No measured shape changed beyond its threshold and the floor.\n';
  } else {
    out += TABLE_HEADER;
    out += rows
      .slice(0, COMMENT_ROW_LIMIT)
      .map(({ report, shape }) => '| ' + shapeRow(report, shape).join(' | ') + ' |')
      .join('\n');
    out += '\n';
    if (rows.length > COMMENT_ROW_LIMIT) {
      out += `\n${rows.length - COMMENT_ROW_LIMIT} more rows are in the run's summary.\n`;
    }
  }
  return out + `\n[Run, summary and reports](${runUrl})\n`;
}

// postComment creates the gate's comment on the pull request, or edits the
// one an earlier run left.
export async function postComment({ repo, number, token, body, fetchImpl = globalThis.fetch }) {
  const issues = `${DEFAULT_API_BASE}/repos/${repo}/issues`;
  const comments = await ghPaginate({
    url: `${issues}/${issueNumber(number)}/comments`,
    token,
    what: 'list the pull request comments',
    fetchImpl,
  });
  const ours = comments.find(
    (c) => c.user?.login === COMMENT_AUTHOR && typeof c.body === 'string' && c.body.startsWith(COMMENT_MARKER),
  );
  const init = { method: ours ? 'PATCH' : 'POST', body: JSON.stringify({ body }) };
  const url = ours ? `${issues}/comments/${ours.id}` : `${issues}/${issueNumber(number)}/comments`;
  await ghJSON(url, { token, what: 'post the latency gate comment', notFound: NOT_FOUND_THROW, init, fetchImpl });
  return ours ? 'edited' : 'created';
}

// writeJoined writes each server's joined report into dir, which the workflow
// uploads as the latency-gate-reports artifact: every shape's verdict and
// measurements, machine-readable.
function writeJoined(reports, dir) {
  mkdirSync(dir, { recursive: true });
  for (const r of reports) {
    writeFileSync(join(dir, `latency-gate-report-${r.clickhouse}.json`), JSON.stringify(r, null, 2) + '\n');
  }
}

// readPlan parses PLAN; a plan that does not parse is reported as malformed
// input and treated as absent.
function readPlan(text, malformed) {
  if (!text) return undefined;
  try {
    return JSON.parse(text);
  } catch (err) {
    malformed.push({ path: 'PLAN', reason: err.message });
    return undefined;
  }
}

export async function main(env = process.env) {
  const { reports, malformed } = readReports(env.REPORTS ?? '');
  const plan = readPlan(env.PLAN, malformed);
  if (env.MERGED_DIR) writeJoined(reports, env.MERGED_DIR);
  if (env.MODE === 'summary') {
    appendStepSummary(renderSummary(reports, plan, malformed));
    return;
  }
  const body = renderComment(reports, env.RUN_URL ?? '', plan, malformed);
  const number = env.PR_NUMBER ?? '';
  if (number === '') {
    appendStepSummary(body);
    return;
  }
  try {
    const how = await postComment({ repo: env.REPO, number, token: env.GITHUB_TOKEN, body });
    notice(`latency gate comment ${how} on #${number}`);
  } catch (err) {
    notice(`the latency gate comment was not posted (${err.message}); the summary carries it`);
    appendStepSummary(body);
  }
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    await main();
  } catch (err) {
    notice(`the latency gate's reports could not be rendered (${err.message})`);
  }
  process.exit(0);
}
