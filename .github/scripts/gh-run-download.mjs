// gh-run-download.mjs — `gh run download` under the repository's one
// transient-retry policy (lib/registry.mjs retryCommand).
//
// A workflow downloads its own run's artifacts with `gh run download` (the
// e2e crawl slices, the golden and cardinality patches). GitHub's artifact
// store sometimes refuses a request with a 502, 503 or 504, for example
// `HTTP 503: 503 Egress is over the account limit.`, and one refused request
// used to fail a job whose every shard had passed. Such an answer is retried
// with a linear backoff. A 4xx, or a pattern no artifact matches, names a real
// problem and still fails on the first attempt, so a missing artifact is never
// hidden.
//
// A retry starts from an empty destination. `gh run download` refuses to
// extract over a file a failed attempt already wrote ("file exists"), so the
// destination directory is removed before each new attempt. For that to be
// safe the directory must not exist when the script starts: the script never
// deletes anything it did not create.
//
// USAGE
//   node .github/scripts/gh-run-download.mjs <run-id> --pattern <glob> --dir <dir> [other gh run download flags]
//
// ENV CONTRACT
//   GH_DOWNLOAD_BACKOFF_STEP_SECONDS — linear backoff step in seconds; attempt N
//                                      sleeps N × this. Default below.
//   GH_TOKEN / GITHUB_TOKEN          — read by `gh` itself.
//
// Exit: `gh run download`'s status once it has succeeded or run out of
// attempts; 1 when --dir is missing or already exists.

import { existsSync, rmSync } from 'node:fs';
import process from 'node:process';
import { pathToFileURL } from 'node:url';

import { capture, error, notice } from './lib/gh.mjs';
import { readBackoffStepSeconds, retryCommand } from './lib/registry.mjs';

// Attempt N sleeps N × this. An egress refusal is the artifact store shedding
// load for a moment, so the step is longer than a module fetch's.
export const ghDownloadBackoffStepSeconds = 10;
const ghDownloadBackoffStepEnvVar = 'GH_DOWNLOAD_BACKOFF_STEP_SECONDS';

// destinationOf — the value of `--dir` / `-D` in a `gh run download` argument
// list, in either the `--dir x` or the `--dir=x` spelling; undefined when absent.
export function destinationOf(args) {
  for (let i = 0; i < args.length; i++) {
    const arg = args[i];
    if (arg === '--dir' || arg === '-D') return args[i + 1];
    if (arg.startsWith('--dir=')) return arg.slice('--dir='.length);
  }
  return undefined;
}

// downloadWithRetry — the loop, with every collaborator injectable so the tests
// assert the attempt count and what was removed between attempts.
export function downloadWithRetry({
  args,
  backoffStepSeconds = ghDownloadBackoffStepSeconds,
  exists = existsSync,
  remove = (dir) => rmSync(dir, { recursive: true, force: true }),
  ...options
}) {
  const dir = destinationOf(args);
  if (!dir) throw new Error('gh-run-download needs --dir: a retry must start from a directory it can empty');
  if (exists(dir)) {
    throw new Error(
      `gh-run-download: ${dir} already exists. A retry empties the destination, so it must be a directory this ` +
        'script creates, never one that holds anything else.',
    );
  }
  return retryCommand({
    ...options,
    argv: ['gh', 'run', 'download', ...args],
    backoffStepSeconds,
    beforeRetry: () => remove(dir),
  });
}

function main() {
  const args = process.argv.slice(2);
  let result;
  try {
    result = downloadWithRetry({
      args,
      backoffStepSeconds: readBackoffStepSeconds(ghDownloadBackoffStepEnvVar, ghDownloadBackoffStepSeconds),
      spawn: (program, argv) => {
        const res = capture(program, argv);
        if (res.stdout) process.stdout.write(res.stdout);
        if (res.stderr) process.stderr.write(res.stderr);
        return res;
      },
    });
  } catch (e) {
    error(e.message);
    process.exit(1);
  }
  if (result.status === 0) {
    notice(`gh run download succeeded on attempt ${result.attempts}`);
    process.exit(0);
  }
  if (result.verdict === 'exhausted') {
    error(`gh run download failed ${result.attempts} times on a transient artifact-store answer (502/503/504)`);
  } else {
    error('gh run download failed for a reason that is not transient, so it was not retried; the output above is the error');
  }
  process.exit(result.status ?? 1);
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) main();
