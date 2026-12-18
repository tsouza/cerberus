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
//
// Exit codes: always 0. The gate reports and never fails a run: a missing
// report (a leg that died before writing one) or a refused comment is a
// notice.

import { existsSync, mkdirSync, readFileSync, readdirSync, statSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import process from 'node:process';
import { pathToFileURL } from 'node:url';
import { appendStepSummary, notice } from './lib/gh.mjs';
import { DEFAULT_API_BASE, NOT_FOUND_THROW, ghJSON, ghPaginate, issueNumber } from './lib/gh-api.mjs';

// COMMENT_MARKER identifies the gate's comment among a pull request's.
export const COMMENT_MARKER = '<!-- latency-gate -->';

// VERDICT_ORDER lists the verdicts worst first, as the tables sort them.
export const VERDICT_ORDER = [
  'new refusal',
  'regressed',
  'unstable',
  'refusal lifted',
  'improved',
  'both refuse',
  'unjudged',
  'unchanged',
];

// CHANGE_VERDICTS are the verdicts the comment lists shape by shape.
const CHANGE_VERDICTS = new Set(['new refusal', 'regressed', 'refusal lifted', 'improved']);

// COMMENT_ROW_LIMIT caps the comment's table; the step summary lists every
// row, and the run's artifacts carry every report.
export const COMMENT_ROW_LIMIT = 60;

// readFiles reads one report file, or every *.json file under a directory.
function readFiles(path) {
  if (!existsSync(path)) return [];
  if (!statSync(path).isDirectory()) return [JSON.parse(readFileSync(path, 'utf8'))];
  const out = [];
  for (const entry of readdirSync(path, { recursive: true })) {
    if (String(entry).endsWith('.json')) out.push(...readFiles(join(path, String(entry))));
  }
  return out;
}

// joinReports joins the legs' reports of each server into one: the legs of a
// server measured the same builds with the same rule, each its own slice of
// the corpus. Servers come floor first, shapes by ID.
export function joinReports(legs) {
  const byLine = new Map();
  for (const leg of legs) {
    const joined = byLine.get(leg.clickhouse);
    if (joined) {
      joined.shapes.push(...leg.shapes);
    } else {
      byLine.set(leg.clickhouse, { ...leg, shapes: [...leg.shapes] });
    }
  }
  const reports = [...byLine.values()].sort((a, b) => compareLines(a.clickhouse, b.clickhouse));
  for (const r of reports) r.shapes.sort((a, b) => a.id.localeCompare(b.id));
  return reports;
}

// readReports reads every leg's report under path and joins them by server.
export function readReports(path) {
  return joinReports(readFiles(path));
}

function compareLines(a, b) {
  const [am, an] = a.split('.').map(Number);
  const [bm, bn] = b.split('.').map(Number);
  return am - bm || an - bn;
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
    `**${shape.verdict}**`,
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

// rowsWhere is every shape of every report whose verdict passes keep, worst
// verdict first, then by shape and server.
export function rowsWhere(reports, keep) {
  const rows = [];
  for (const r of reports) {
    for (const s of r.shapes) if (keep(s.verdict)) rows.push({ report: r, shape: s });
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
    `bootstrap threshold and the ${(100 * r.rule.floor).toFixed(0)}% floor; a threshold above ` +
    `${(100 * r.rule.unstable_cutoff).toFixed(0)}% is unstable and not judged. Report only: no verdict fails ` +
    'the run.\n\n'
  );
}

// renderSummary is the step summary: counts and every shape not unchanged.
export function renderSummary(reports) {
  if (reports.length === 0) return '## Latency gate\n\nNo report was written: the measurement did not finish.\n';
  const rows = rowsWhere(reports, (v) => v !== 'unchanged');
  let out = '## Latency gate\n\n' + header(reports) + verdictCounts(reports) + '\n';
  if (rows.length > 0) {
    out += TABLE_HEADER + rows.map(({ report, shape }) => '| ' + shapeRow(report, shape).join(' | ') + ' |').join('\n') + '\n';
  }
  return out;
}

// renderComment is the pull request comment: counts and every changed shape,
// up to COMMENT_ROW_LIMIT rows.
export function renderComment(reports, runUrl) {
  let out = COMMENT_MARKER + '\n## Latency gate\n\n';
  if (reports.length === 0) {
    return out + `No report was written: the measurement did not finish ([run](${runUrl})).\n`;
  }
  out += header(reports) + verdictCounts(reports) + '\n';
  const rows = rowsWhere(reports, (v) => CHANGE_VERDICTS.has(v));
  if (rows.length === 0) {
    out += 'No shape changed beyond its threshold and the floor.\n';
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
  const ours = comments.find((c) => typeof c.body === 'string' && c.body.startsWith(COMMENT_MARKER));
  const init = { method: ours ? 'PATCH' : 'POST', body: JSON.stringify({ body }) };
  const url = ours ? `${issues}/comments/${ours.id}` : `${issues}/${issueNumber(number)}/comments`;
  await ghJSON(url, { token, what: 'post the latency gate comment', notFound: NOT_FOUND_THROW, init, fetchImpl });
  return ours ? 'edited' : 'created';
}

// writeJoined writes each server's joined report into dir, the machine-readable
// verdicts a later step (the required gate) reads.
function writeJoined(reports, dir) {
  mkdirSync(dir, { recursive: true });
  for (const r of reports) {
    writeFileSync(join(dir, `latency-gate-report-${r.clickhouse}.json`), JSON.stringify(r, null, 2) + '\n');
  }
}

async function main() {
  const reports = readReports(process.env.REPORTS ?? '');
  if (process.env.MERGED_DIR) writeJoined(reports, process.env.MERGED_DIR);
  if (process.env.MODE === 'summary') {
    appendStepSummary(renderSummary(reports));
    return;
  }
  const body = renderComment(reports, process.env.RUN_URL ?? '');
  const number = process.env.PR_NUMBER ?? '';
  if (number === '') {
    appendStepSummary(body);
    return;
  }
  try {
    const how = await postComment({ repo: process.env.REPO, number, token: process.env.GITHUB_TOKEN, body });
    notice(`latency gate comment ${how} on #${number}`);
  } catch (err) {
    notice(`the latency gate comment was not posted (${err.message}); the summary carries it`);
    appendStepSummary(body);
  }
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) {
  await main();
}
