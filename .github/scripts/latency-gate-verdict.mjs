// latency-gate-verdict.mjs — pass or fail a latency-gate run.
//
// The gate fails a pull request when its joined reports (latency-gate-report.mjs
// joins them; test/perf/latencygate writes them) cover less than the plan, or
// when a shape fails against the merge base (`fails`: regressed, new work, a
// new or changed refusal, on a shape whose statements or settings the head
// changed) and no accepted-cost review names it.
//
// An accepted cost is the maintainer's: the pull request carries the
// `perf-accepted` label (ACCEPT_LABEL) and its body names each accepted
// shape by its ID. Nothing is stored in the tree.
//
// On a push (a `main` run) nothing fails the run: the verdicts are the
// record the drift screen (latency-gate-drift.mjs) reads, and a cost its pull
// request had accepted would otherwise fail `main`.
//
// Env contract:
//   REPORTS          the directory of joined reports (latency-gate-reports).
//   PLAN             the plan's matrix ({ include: [...] }, latency-gate-plan.mjs).
//   EVENT_NAME       the triggering event (pull_request, push, workflow_dispatch).
//   PR_NUMBER        the pull request (pull_request only).
//   HEAD_SHA         the pull request's head commit the gate measured.
//   REPO             owner/name.
//   GITHUB_TOKEN     a token that may read the pull request.
//
// Exit codes: 0 when the gate passes or the run is a push; 1 otherwise.

import process from 'node:process';
import { pathToFileURL } from 'node:url';
import { appendStepSummary, error, notice } from './lib/gh.mjs';
import { DEFAULT_API_BASE, NOT_FOUND_THROW, ghJSON, issueNumber } from './lib/gh-api.mjs';
import { missingLegs, readReports } from './latency-gate-report.mjs';

// ACCEPT_LABEL is the label that marks a pull request's accepted costs; the
// shapes it accepts are the ones its body names.
export const ACCEPT_LABEL = 'perf-accepted';

// uncovered is every reason the reports do not cover the plan: a report that
// cannot be read, a leg with no report, a shape left unmeasured, and a shape
// measured without a merge base. A gate that has not measured a shape cannot
// pass it.
export function uncovered(reports, plan, malformed = []) {
  const reasons = malformed.map(({ path, reason }) => `${path}: not a readable report (${reason})`);
  reasons.push(...missingLegs(plan, reports).map((leg) => `${leg}: no report`));
  if (reports.length === 0) reasons.push('no report was written');
  for (const r of reports) {
    if ((r.unmeasured ?? []).length > 0) reasons.push(`ClickHouse ${r.clickhouse}: ${r.unmeasured.length} shapes unmeasured`);
    const unjudged = r.shapes.filter((s) => s.merge_base === undefined).length;
    if (unjudged > 0) reasons.push(`ClickHouse ${r.clickhouse}: ${unjudged} shapes measured without a merge base`);
  }
  return reasons;
}

// failures is every shape that fails the gate, one entry per server.
export function failures(reports) {
  return reports.flatMap((r) => r.shapes.filter((s) => s.fails === true).map((s) => ({ clickhouse: r.clickhouse, id: s.id, verdict: s.merge_base.verdict })));
}

// acceptance is the pull request's accepted-cost record, or null with the
// reason it has none: its body when it carries ACCEPT_LABEL.
export function acceptance({ labels, body }) {
  if (!(labels ?? []).includes(ACCEPT_LABEL)) return { review: null, reason: `the pull request does not carry the ${ACCEPT_LABEL} label` };
  return { review: { body: body ?? '' }, reason: '' };
}

// SHAPE_ID_CHAR is a character a shape ID can hold (a fixture's directory
// and name, test/perf/latencygate's Corpus): the boundary a named ID
// must have on both sides, so `promql/a` is not named by `promql/a_range`.
const SHAPE_ID_CHAR = '[A-Za-z0-9_/-]';

// names reports whether body names the shape id as a whole token.
export function names(body, id) {
  const escaped = id.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  return new RegExp(`(?<!${SHAPE_ID_CHAR})${escaped}(?!${SHAPE_ID_CHAR})`).test(body ?? '');
}

// verdict is the gate's decision: whether it passes, and the lines that say
// why.
export function verdict({ reports, plan, malformed, eventName, review, reviewReason }) {
  const lines = [];
  const gaps = uncovered(reports, plan, malformed);
  const failing = failures(reports);
  const unaccepted = failing.filter((f) => !(review && names(review.body, f.id)));
  for (const gap of gaps) lines.push(`- not covered: ${gap}`);
  for (const f of failing) {
    const accepted = !unaccepted.includes(f);
    lines.push(`- \`${f.id}\` on ClickHouse ${f.clickhouse}: ${f.verdict} against the merge base${accepted ? `, accepted by the ${ACCEPT_LABEL} label` : ''}`);
  }
  if (failing.length > 0 && unaccepted.length > 0 && reviewReason) lines.push(`- no accepted cost: ${reviewReason}`);
  const passes = eventName === 'push' || (gaps.length === 0 && unaccepted.length === 0);
  return { passes, lines, gaps, failing, unaccepted };
}

async function main(env = process.env) {
  const { reports, malformed } = readReports(env.REPORTS ?? '');
  let plan;
  try {
    plan = env.PLAN ? JSON.parse(env.PLAN) : undefined;
  } catch (err) {
    malformed.push({ path: 'PLAN', reason: err.message });
  }
  let review = null;
  let reviewReason = '';
  if (env.EVENT_NAME === 'pull_request' && failures(reports).length > 0) {
    const pr = await ghJSON(`${DEFAULT_API_BASE}/repos/${env.REPO}/pulls/${issueNumber(env.PR_NUMBER, 'PR_NUMBER')}`, {
      token: env.GITHUB_TOKEN,
      what: 'read the pull request',
      notFound: NOT_FOUND_THROW,
    });
    ({ review, reason: reviewReason } = acceptance({ labels: (pr?.labels ?? []).map((l) => l.name), body: pr?.body }));
  }
  const v = verdict({ reports, plan, malformed, eventName: env.EVENT_NAME, review, reviewReason });
  const title = v.passes ? 'passes' : 'fails';
  appendStepSummary(`## Latency gate verdict: ${title}\n\n${v.lines.length > 0 ? v.lines.join('\n') : 'Every planned shape was measured, and none fails against the merge base.'}\n`);
  if (v.passes) {
    notice(`latency gate passes${v.failing.length > 0 ? ` (${v.failing.length} shapes fail against the merge base, ${env.EVENT_NAME === 'push' ? 'recorded on a push' : 'all accepted'})` : ''}`);
    return 0;
  }
  error(`latency gate fails: ${v.gaps.length} coverage gaps, ${v.unaccepted.length} shapes failing against the merge base without an accepted cost`);
  return 1;
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    process.exit(await main());
  } catch (err) {
    error(`latency gate verdict: ${err.message}`);
    process.exit(1);
  }
}
