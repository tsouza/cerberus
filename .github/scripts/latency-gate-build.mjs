// latency-gate-build.mjs — build the two cerberus binaries a latency-gate leg
// compares.
//
// The base is built from BASE_REF (the previous release, latency-gate-plan.mjs)
// in a worktree of its own. The head is the checked-out tree, or HEAD_REF in a
// worktree when a dispatch names one: a calibration measures `main`, and a
// proof measures a past commit, with the harness of the dispatched branch.
//
// Env contract:
//   BASE_REF   the tag, branch or full commit SHA the base is built from.
//   HEAD_REF   the tag, branch or full commit SHA the head is built from;
//              empty builds the checkout.
//   OUT_DIR    where the binaries and the worktrees go.
//
// Writes OUT_DIR/cerberus-base and OUT_DIR/cerberus-head, which the
// measurement legs download.
//
// Outputs (GITHUB_OUTPUT): base_sha, head_ref and head_sha, which the
// measurement legs name the builds by in their reports.
//
// Exit codes: 0 when both binaries are built; 1 otherwise.

import { join, resolve } from 'node:path';
import process from 'node:process';
import { pathToFileURL } from 'node:url';
import { capture, error, git, notice, setOutput } from './lib/gh.mjs';
import { checkRef } from './lib/git-ref.mjs';

function run(cmd, args, opts = {}) {
  const res = cmd === 'git' ? git(args, opts) : capture(cmd, args, opts);
  if (res.status !== 0) {
    throw new Error(`${cmd} ${args.join(' ')} failed: ${(res.stderr || res.stdout).trim()}`);
  }
  return res.stdout.trim();
}

// checkout puts ref's tree in dir and returns its commit.
export function checkout(ref, dir, { runCmd = run } = {}) {
  checkRef(ref, 'ref');
  runCmd('git', ['fetch', '--no-tags', '--depth=1', 'origin', ref]);
  // A tag's FETCH_HEAD names the tag object; the build is of its commit.
  const sha = runCmd('git', ['rev-parse', 'FETCH_HEAD^{commit}']);
  runCmd('git', ['worktree', 'add', '--detach', dir, sha]);
  return sha;
}

// build compiles cerberus from the tree at dir into out.
export function build(dir, out, { runCmd = run } = {}) {
  runCmd('go', ['build', '-o', out, './cmd/cerberus'], { cwd: dir });
}

// buildBoth builds the base and the head and returns the commits they were
// built from.
export function buildBoth({ baseRef, headRef, outDir, runCmd = run }) {
  const baseDir = join(outDir, 'base');
  const baseBin = join(outDir, 'cerberus-base');
  const baseSha = checkout(baseRef, baseDir, { runCmd });
  build(baseDir, baseBin, { runCmd });

  const headBin = join(outDir, 'cerberus-head');
  let headDir = '.';
  let headSha;
  if (headRef === '') {
    headSha = runCmd('git', ['rev-parse', 'HEAD']);
  } else {
    headDir = join(outDir, 'head');
    headSha = checkout(headRef, headDir, { runCmd });
  }
  build(headDir, headBin, { runCmd });
  return {
    base_sha: baseSha,
    head_ref: headRef === '' ? process.env.GITHUB_HEAD_REF || process.env.GITHUB_REF_NAME || 'HEAD' : headRef,
    head_sha: headSha,
  };
}

function main() {
  try {
    const baseRef = (process.env.BASE_REF ?? '').trim();
    const built = buildBoth({
      baseRef,
      headRef: (process.env.HEAD_REF ?? '').trim(),
      outDir: resolve(process.env.OUT_DIR ?? 'latency-gate-builds'),
    });
    for (const [name, value] of Object.entries(built)) setOutput(name, value);
    notice(`built ${baseRef} (${built.base_sha}) and ${built.head_ref} (${built.head_sha})`);
  } catch (err) {
    error(err.message);
    process.exit(1);
  }
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) {
  main();
}
