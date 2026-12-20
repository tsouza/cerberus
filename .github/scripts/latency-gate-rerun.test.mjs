import assert from 'node:assert/strict';
import { test } from 'node:test';
import { rerun } from './latency-gate-rerun.mjs';

function api(run) {
  const requests = [];
  const fetchImpl = async (url, init = {}) => {
    requests.push(`${init.method ?? 'GET'} ${url}`);
    if (url.includes('/runs?')) return new Response(JSON.stringify({ workflow_runs: run ? [run] : [] }), { status: 200 });
    return new Response(null, { status: 201 });
  };
  return { requests, fetchImpl };
}

test("a failed run of the pull request's head has its failed jobs re-run", async () => {
  const { requests, fetchImpl } = api({ id: 7, status: 'completed', conclusion: 'failure' });
  assert.match(await rerun({ repo: 'o/r', headSha: 'abc', token: 't', fetchImpl }), /re-ran the failed jobs of run 7/);
  assert.ok(requests[0].includes('/workflows/latency-gate.yml/runs?event=pull_request&head_sha=abc'));
  assert.equal(requests[1], 'POST https://api.github.com/repos/o/r/actions/runs/7/rerun-failed-jobs');
});

test('a run in progress, a run that passed and no run at all are left alone', async () => {
  for (const run of [{ id: 1, status: 'in_progress' }, { id: 2, status: 'completed', conclusion: 'success' }, undefined]) {
    const { requests, fetchImpl } = api(run);
    await rerun({ repo: 'o/r', headSha: 'abc', token: 't', fetchImpl });
    assert.equal(requests.length, 1, JSON.stringify(run));
  }
});
