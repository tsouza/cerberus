// latency-gate-rerun.mjs — judge a pull request's latency gate again once an
// accepted-cost review is submitted.
//
// latency-gate-verdict.mjs reads the accepting review when the gate's last
// job runs, and a review submitted after a failed run would otherwise wait for
// the next push, which an approval older than that push no longer covers.
// This script finds the latest latency-gate run of the pull request's head and,
// when it failed, re-runs its failed jobs: the measurement legs that
// succeeded keep their reports, and the verdict is read again with the review
// in place. A run still in progress reads the review when its verdict job
// starts, and a run that passed needs nothing.
//
// Env contract:
//   REPO          owner/name.
//   HEAD_SHA      the pull request's head commit.
//   GITHUB_TOKEN  a token with actions: write.
//
// Exit codes: 0 when the run was re-run or needs nothing; 1 on an API failure.

import process from 'node:process';
import { pathToFileURL } from 'node:url';
import { error, notice } from './lib/gh.mjs';
import { DEFAULT_API_BASE, NOT_FOUND_THROW, ghHeaders, ghJSON } from './lib/gh-api.mjs';

// GATE_WORKFLOW is the workflow file whose run is judged again.
export const GATE_WORKFLOW = 'latency-gate.yml';

// rerun re-runs the failed jobs of the latest pull_request run of the gate on
// headSha, and returns what it did.
export async function rerun({ repo, headSha, token, fetchImpl = globalThis.fetch }) {
  const api = `${DEFAULT_API_BASE}/repos/${repo}/actions`;
  const { workflow_runs: runs = [] } = await ghJSON(
    `${api}/workflows/${GATE_WORKFLOW}/runs?event=pull_request&head_sha=${encodeURIComponent(headSha)}&per_page=1`,
    { token, what: 'list the latency gate runs', notFound: NOT_FOUND_THROW, fetchImpl },
  );
  const latest = runs[0];
  if (!latest) return `no ${GATE_WORKFLOW} run on ${headSha}`;
  if (latest.status !== 'completed') return `run ${latest.id} is ${latest.status}: its verdict reads the review when it runs`;
  if (latest.conclusion !== 'failure') return `run ${latest.id} concluded ${latest.conclusion}: nothing to judge again`;
  // The re-run answers 201 with no body, which ghJSON would parse as JSON.
  const res = await fetchImpl(`${api}/runs/${latest.id}/rerun-failed-jobs`, { method: 'POST', headers: ghHeaders(token) });
  if (!res.ok) throw new Error(`re-run the latency gate: HTTP ${res.status} ${res.statusText}`);
  return `re-ran the failed jobs of run ${latest.id}`;
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    notice(await rerun({ repo: process.env.REPO, headSha: process.env.HEAD_SHA ?? '', token: process.env.GITHUB_TOKEN }));
  } catch (err) {
    error(`latency gate re-run: ${err.message}`);
    process.exit(1);
  }
}
