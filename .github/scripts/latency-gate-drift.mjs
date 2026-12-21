// latency-gate-drift.mjs — screen main's latency-gate numbers for slow drift.
//
// Every latency-gate run on a push to `main` measures the new commit against
// the previous release. A pull request is judged only against its merge base,
// so a run of pull requests each under the gate's bar can still add up. This
// script keeps each `main` run's per-shape numbers in a series, finds the
// change points in it (lib/change-point.mjs: E-Divisive means with Welch's
// t-test, as Apache Otava does), and opens an issue for each upward step,
// naming the commit range and the shapes.
//
// The series lives in the `latency-gate-series` artifact: each run reads the
// one the previous `main` run left, adds its own point, and uploads the
// result. A point is one commit: for every ClickHouse line, shape and metric
// (CPU, peak memory), the log of the head's change against the release, the
// paired measure the gate reports, which a slower or faster runner moves for
// both builds alike. A new release is a new base, so only the points measured
// against the newest point's release are screened.
//
// Modes (MODE):
//   locate   write the ID of the latest earlier `main` run that left a series
//            (GITHUB_OUTPUT run_id; empty when none is left).
//   screen   add REPORTS' point to SERIES_IN (absent: a new series), screen
//            it, open an issue for each new upward step, and write SERIES_OUT.
//
// Env contract:
//   REPO          owner/name.
//   GITHUB_TOKEN  a token that may read artifacts and write issues.
//   RUN_ID        this run.
//   SERIES_IN     the previous series file (screen; optional).
//   SERIES_OUT    where the series is written (screen).
//   REPORTS       this run's joined reports (screen).
//
// Exit codes: 0 when the series was written (and any issue opened); 1 when
// the reports or the series cannot be read, or an API call fails.

import { existsSync, readFileSync, writeFileSync } from 'node:fs';
import process from 'node:process';
import { pathToFileURL } from 'node:url';
import { changePoints } from './lib/change-point.mjs';
import { error, notice, setOutput } from './lib/gh.mjs';
import { DEFAULT_API_BASE, NOT_FOUND_THROW, ghJSON } from './lib/gh-api.mjs';
import { readReports } from './latency-gate-report.mjs';

// SERIES_ARTIFACT is the artifact the series is kept in.
export const SERIES_ARTIFACT = 'latency-gate-series';

// MAX_POINTS is how many commits the series keeps: past it the oldest point
// is dropped. Every point is a full gate run on main, so this is months of
// history.
export const MAX_POINTS = 200;

// MIN_SEGMENT is the fewest points on either side of a change point: fewer
// cannot tell a step from one noisy run.
export const MIN_SEGMENT = 5;

// MIN_STEP is the smallest step, as a relative change, the screen reports:
// half the floor a single pull request is judged at (GateRule.Floor, 9.8%),
// since the screen is there for steps each pull request's bar let through.
export const MIN_STEP = 0.05;

// FALSE_ALARM is the chance, across every series of one screen, of reporting
// a step where there is none: the p-value one series' split has to reach is
// FALSE_ALARM divided by the number of series screened.
export const FALSE_ALARM = 0.01;

// METRICS are the per-shape numbers a point keeps, in order.
const METRICS = ['cpu', 'memory'];

// ISSUE_MARKER opens the line an issue the screen opened carries, with the
// steps it reported, so a later screen does not report them again.
export const ISSUE_MARKER = '<!-- latency-drift ';

// pointFrom is the series point of one run's joined reports: the commit, the
// release it was measured against, and per key (line|shape|metric) the log of
// the head's change against the release, absent where the shape was not
// judged.
export function pointFrom(reports, run) {
  const values = {};
  for (const r of reports) {
    for (const s of r.shapes) {
      for (const m of METRICS) {
        const j = s[m];
        if (s.base.refused || s.head.refused || j.verdict === 'unjudged' || j.verdict === 'new work') continue;
        values[`${r.clickhouse}|${s.id}|${m}`] = Math.log1p(j.change);
      }
    }
  }
  const head = reports[0]?.head ?? {};
  return { sha: head.sha, run: String(run), base: reports[0]?.base?.sha, values };
}

// append adds point to series, once per commit, and drops the oldest points
// past MAX_POINTS.
export function append(series, point) {
  const points = series.points.filter((p) => p.sha !== point.sha);
  points.push(point);
  return { version: 1, points: points.slice(-MAX_POINTS) };
}

// screen finds the upward steps of the trailing points measured against the
// newest point's release: [{ key, before, after, step, pvalue }], before and
// after being the commits on each side of the change.
export function screen(series) {
  const newest = series.points.at(-1);
  if (!newest) return [];
  let start = series.points.length - 1;
  while (start > 0 && series.points[start - 1].base === newest.base) start--;
  const points = series.points.slice(start);
  const keys = new Set(points.flatMap((p) => Object.keys(p.values)));
  const maxPvalue = FALSE_ALARM / Math.max(keys.size, 1);
  const steps = [];
  for (const key of keys) {
    // A key's series is the points that measured it, in commit order.
    const measured = points.filter((p) => Number.isFinite(p.values[key]));
    const xs = measured.map((p) => p.values[key]);
    for (const cp of changePoints(xs, { minSegment: MIN_SEGMENT, maxPvalue, minMagnitude: Math.log1p(MIN_STEP) })) {
      if (cp.after <= cp.before) continue;
      steps.push({
        key,
        before: measured[cp.index - 1].sha,
        after: measured[cp.index].sha,
        step: Math.expm1(cp.after - cp.before),
        pvalue: cp.pvalue,
      });
    }
  }
  return steps.sort((a, b) => a.after.localeCompare(b.after) || a.key.localeCompare(b.key));
}

// reported is the steps earlier issues carry: { after, keys }.
export function reportedSteps(bodies) {
  const out = [];
  for (const body of bodies) {
    const start = (body ?? '').indexOf(ISSUE_MARKER);
    if (start < 0) continue;
    const end = body.indexOf(' -->', start);
    try {
      const marker = JSON.parse(body.slice(start + ISSUE_MARKER.length, end));
      if (typeof marker.after === 'string' && Array.isArray(marker.keys)) out.push(marker);
    } catch {
      // Not a marker this script wrote.
    }
  }
  return out;
}

// fresh is the steps no earlier issue reported: a step is the same as an
// earlier one on the same key whose commit is within MIN_SEGMENT points of
// it, since a change point's estimate moves as points are added.
export function fresh(steps, earlier, series) {
  const position = new Map(series.points.map((p, i) => [p.sha, i]));
  return steps.filter((s) => {
    const at = position.get(s.after);
    return !earlier.some((e) => e.keys.includes(s.key) && position.has(e.after) && Math.abs(position.get(e.after) - at) <= MIN_SEGMENT);
  });
}

// issueFor is the issue for the steps found at one commit range.
export function issueFor(repo, steps) {
  const { before, after } = steps[0];
  const short = (sha) => sha.slice(0, 9);
  const rows = steps.map((s) => {
    const [line, shape, metric] = s.key.split('|');
    return `| \`${shape}\` | ${line} | ${metric === 'cpu' ? 'CPU' : 'peak memory'} | +${(100 * s.step).toFixed(1)}% | ${s.pvalue.toExponential(1)} |`;
  });
  const body =
    `${ISSUE_MARKER}${JSON.stringify({ after, keys: steps.map((s) => s.key) })} -->\n` +
    `The latency gate's drift screen found a sustained step in main's cost against the previous release between ` +
    `${short(before)} and ${short(after)} ([compare](https://github.com/${repo}/compare/${before}...${after})).\n\n` +
    'Each row is a shape whose change against the release moved up at this commit range and stayed there ' +
    '(E-Divisive means over the main series, Welch\'s t-test; `.github/scripts/latency-gate-drift.mjs`).\n\n' +
    '| Shape | ClickHouse | Metric | Step | p-value |\n| --- | --- | --- | ---: | ---: |\n' +
    rows.join('\n') +
    '\n';
  return { title: `perf: main's cost stepped up between ${short(before)} and ${short(after)} on ${steps.length} shape metrics`, body, labels: ['performance'] };
}

async function earlierBodies(repo, token, fetchImpl) {
  const q = encodeURIComponent(`repo:${repo} is:issue in:body "latency-drift"`);
  const { items = [] } = await ghJSON(`${DEFAULT_API_BASE}/search/issues?q=${q}&per_page=100`, {
    token,
    what: 'search the drift issues',
    notFound: NOT_FOUND_THROW,
    fetchImpl,
  });
  return items.map((i) => i.body);
}

// openIssues opens one issue per commit range of the fresh steps, and
// returns their titles.
export async function openIssues({ repo, token, series, steps, fetchImpl = globalThis.fetch }) {
  const news = fresh(steps, reportedSteps(await earlierBodies(repo, token, fetchImpl)), series);
  const byRange = new Map();
  for (const s of news) byRange.set(`${s.before}...${s.after}`, [...(byRange.get(`${s.before}...${s.after}`) ?? []), s]);
  const titles = [];
  for (const group of byRange.values()) {
    const issue = issueFor(repo, group);
    await ghJSON(`${DEFAULT_API_BASE}/repos/${repo}/issues`, {
      token,
      what: 'open a drift issue',
      notFound: NOT_FOUND_THROW,
      init: { method: 'POST', body: JSON.stringify(issue) },
      fetchImpl,
    });
    titles.push(issue.title);
  }
  return titles;
}

// locate is the ID of the latest earlier main run that left a series.
export async function locate({ repo, token, runId, fetchImpl = globalThis.fetch }) {
  const { artifacts = [] } = await ghJSON(`${DEFAULT_API_BASE}/repos/${repo}/actions/artifacts?name=${SERIES_ARTIFACT}&per_page=100`, {
    token,
    what: 'list the series artifacts',
    notFound: NOT_FOUND_THROW,
    fetchImpl,
  });
  const found = artifacts.find((a) => !a.expired && a.workflow_run?.head_branch === 'main' && String(a.workflow_run?.id) !== String(runId));
  return found ? String(found.workflow_run.id) : '';
}

async function main(env = process.env) {
  if (env.MODE === 'locate') {
    const run = await locate({ repo: env.REPO, token: env.GITHUB_TOKEN, runId: env.RUN_ID });
    setOutput('run_id', run);
    notice(run ? `the series continues from run ${run}` : 'no earlier series: a new one starts');
    return;
  }
  const { reports, malformed } = readReports(env.REPORTS ?? '');
  if (reports.length === 0 || malformed.length > 0) throw new Error(`the run's reports cannot be read (${malformed.map((m) => m.path).join(', ') || 'none written'})`);
  const series = env.SERIES_IN && existsSync(env.SERIES_IN) ? JSON.parse(readFileSync(env.SERIES_IN, 'utf8')) : { version: 1, points: [] };
  const next = append(series, pointFrom(reports, env.RUN_ID));
  writeFileSync(env.SERIES_OUT, JSON.stringify(next) + '\n');
  const steps = screen(next);
  const titles = await openIssues({ repo: env.REPO, token: env.GITHUB_TOKEN, series: next, steps });
  notice(`drift screen over ${next.points.length} points: ${steps.length} upward steps, ${titles.length} new issues`);
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    await main();
  } catch (err) {
    error(`latency gate drift screen: ${err.message}`);
    process.exit(1);
  }
}
