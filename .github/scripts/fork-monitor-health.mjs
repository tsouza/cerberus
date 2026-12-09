// fork-monitor-health — fail when tsouza/cerberus-forks-monitor has stopped
// cutting fork tags.
//
// The monitor's daily workflow is what mints a `cerberus-parser` tag for each
// upstream Prometheus release. GitHub disables a scheduled workflow after a
// stretch with no repository activity, and a disabled monitor looks exactly
// like an upstream with no new release: fork-tag-drift.mjs finds no newer tag
// and reports nothing. This script reports each of the three ways the chain
// can be stopped:
//
//   1. the monitor's workflow is not `active` (for example
//      `disabled_inactivity`);
//   2. its last successful run is older than MONITOR_STALENESS_DAYS, or it
//      has none;
//   3. the newest upstream Prometheus release was published more than
//      MONITOR_STALENESS_DAYS ago and tsouza/prometheus carries no
//      `v0.(100*MAJOR+MINOR).PATCH-cerberus-parser[.N]` tag for it. The
//      monitor carries the `.N` revision of the fork's last tag onto each
//      release tag it mints, so a fork that carries a patch is tagged
//      `-cerberus-parser.N` on every release.
//
// ENV CONTRACT
//   GH_TOKEN   token `gh` reads the monitor's workflow and runs with. The
//              monitor repository is public, so any token works.
//   FORK_HOST  base URL the fork tags are listed from. Default
//              `https://github.com`.
//
// The pure assessment functions are exported for fork-monitor-health.test.mjs.
//
// Exit: 0 when the chain is alive, 1 when any of the three checks fails or a
// gh / git call fails.
import process from 'node:process';
import { pathToFileURL } from 'node:url';

import { parseTagRefs } from './fork-tag-drift.mjs';
import { appendStepSummary, capture, error, git, log } from './lib/gh.mjs';

const MONITOR_REPO = 'tsouza/cerberus-forks-monitor';
const MONITOR_WORKFLOW = 'daily.yml';
const UPSTREAM_REPO = 'prometheus/prometheus';
const PARSER_FORK = 'tsouza/prometheus';

// The monitor runs once a day. Three days tolerates two consecutive missed or
// failed runs (a runner outage, one upstream conflict fixed by hand the next
// day) and still reports a stopped chain within the same week.
export const MONITOR_STALENESS_DAYS = 3;
const DAY_MS = 24 * 60 * 60 * 1000;
// Prometheus publishes its Go library as v0.(100*MAJOR+MINOR).PATCH: v3.16.0
// is v0.316.0.
const LIBRARY_MAJOR_STRIDE = 100;
const RELEASE_RE = /^v(\d+)\.(\d+)\.(\d+)$/;

// parserTagFor maps an upstream release tag to the fork tag the monitor cuts
// for it: `v3.16.0` -> `v0.316.0-cerberus-parser`. null for a pre-release or
// anything that is not `vMAJOR.MINOR.PATCH`.
export function parserTagFor(release) {
  const m = RELEASE_RE.exec(release);
  if (!m) return null;
  const [major, minor, patch] = [Number(m[1]), Number(m[2]), Number(m[3])];
  return `v0.${major * LIBRARY_MAJOR_STRIDE + minor}.${patch}-cerberus-parser`;
}

// tagsRelease reports whether forkTags holds want, the tag parserTagFor names
// for a release, either as it is or with a `.N` revision suffix.
export function tagsRelease(forkTags, want) {
  return forkTags.some((t) => t === want || (t.startsWith(`${want}.`) && /^\d+$/.test(t.slice(want.length + 1))));
}

// assessMonitor returns one problem string per way the chain is stopped; an
// empty list means it is alive. `lastSuccessAt` is null when the monitor has
// no successful run at all. Times are Date objects.
export function assessMonitor({ workflowState, lastSuccessAt, release, forkTags, now }) {
  const problems = [];
  const bound = MONITOR_STALENESS_DAYS * DAY_MS;
  if (workflowState !== 'active') {
    problems.push(
      `${MONITOR_REPO}'s ${MONITOR_WORKFLOW} is \`${workflowState}\`, not \`active\`: no fork tag is being cut. Re-enable it with \`gh workflow enable ${MONITOR_WORKFLOW} -R ${MONITOR_REPO}\`.`,
    );
  }
  if (lastSuccessAt === null) {
    problems.push(`${MONITOR_REPO}'s ${MONITOR_WORKFLOW} has no successful run.`);
  } else if (now - lastSuccessAt > bound) {
    problems.push(
      `${MONITOR_REPO}'s last successful ${MONITOR_WORKFLOW} run was ${lastSuccessAt.toISOString()}, more than ${MONITOR_STALENESS_DAYS} days ago. Its open \`monitor-failure\` issues name what is failing.`,
    );
  }
  const want = parserTagFor(release.tag);
  if (want === null) {
    problems.push(`${UPSTREAM_REPO}'s latest release \`${release.tag}\` is not a vMAJOR.MINOR.PATCH tag.`);
  } else if (now - release.publishedAt > bound && !tagsRelease(forkTags, want)) {
    problems.push(
      `${UPSTREAM_REPO} ${release.tag} was published ${release.publishedAt.toISOString()}, more than ${MONITOR_STALENESS_DAYS} days ago, and ${PARSER_FORK} has no \`${want}\` tag.`,
    );
  }
  return problems;
}

function ghJSON(args) {
  const res = capture('gh', ['api', ...args]);
  if (res.status !== 0) throw new Error(`gh api ${args.join(' ')} failed (exit ${res.status}): ${res.stderr.trim()}`);
  return JSON.parse(res.stdout);
}

export function main(env = process.env, now = new Date()) {
  const host = env.FORK_HOST || 'https://github.com';
  try {
    const workflow = ghJSON([`repos/${MONITOR_REPO}/actions/workflows/${MONITOR_WORKFLOW}`]);
    const runs = ghJSON([`repos/${MONITOR_REPO}/actions/workflows/${MONITOR_WORKFLOW}/runs?status=success&per_page=1`]);
    const latest = ghJSON([`repos/${UPSTREAM_REPO}/releases/latest`]);
    const ls = git(['ls-remote', '--tags', `${host}/${PARSER_FORK}.git`]);
    if (ls.status !== 0) throw new Error(`ls-remote ${PARSER_FORK} failed (exit ${ls.status}): ${ls.stderr.trim()}`);

    const lastRun = runs.workflow_runs?.[0];
    const problems = assessMonitor({
      workflowState: workflow.state,
      lastSuccessAt: lastRun ? new Date(lastRun.created_at) : null,
      release: { tag: latest.tag_name, publishedAt: new Date(latest.published_at) },
      forkTags: parseTagRefs(ls.stdout),
      now,
    });
    if (problems.length === 0) {
      log(`forks-monitor alive: ${MONITOR_WORKFLOW} active, last success ${lastRun.created_at}, ${latest.tag_name} tagged.`);
      return 0;
    }
    for (const p of problems) error(p);
    appendStepSummary(['## forks-monitor is stopped', '', ...problems.map((p) => `- ${p}`), ''].join('\n'));
    return 1;
  } catch (e) {
    error(String(e.message ?? e));
    return 1;
  }
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) {
  process.exit(main());
}
