// setup-k3d.mjs — install the pinned k3d release binary, for the
// `.github/actions/setup-k3d` composite every k3d-backed e2e job uses.
//
// The binary is downloaded with curl under the repository's one
// transient-retry policy (lib/registry.mjs retryCommand) and compared with the
// SHA-256 pinned below before it becomes executable. A 502/503/504 or a
// transport fault is retried; any other HTTP answer fails on the first
// attempt. A checksum mismatch is never retried: other bytes under a pinned
// version are a changed release or a tampered download, not a blip.
//
// This file is the only place the k3d version is pinned. To bump it, change
// k3dVersion and take k3dSha256 from the `k3d-linux-amd64` line of that
// release's `checksums.txt`.
//
// ENV CONTRACT
//   K3D_INSTALL_DIR — directory the `k3d` binary is written to; created when
//                     missing. Required.
//
// Exit: 0 with a verified, executable `$K3D_INSTALL_DIR/k3d`; 1 otherwise,
// with an `::error::` naming the cause and no `k3d` left behind.

import { createHash } from 'node:crypto';
import { chmodSync, mkdirSync, readFileSync, renameSync, rmSync } from 'node:fs';
import { join } from 'node:path';
import process from 'node:process';
import { pathToFileURL } from 'node:url';

import { capture, error, notice } from './lib/gh.mjs';
import { retryCommand } from './lib/registry.mjs';

export const k3dVersion = 'v5.8.3';
export const k3dSha256 = 'dbaa79a76ace7f4ca230a1ff41dc7d8a5036a8ad0309e9c54f9bf3836dbe853e';
export const k3dUrl = `https://github.com/k3d-io/k3d/releases/download/${k3dVersion}/k3d-linux-amd64`;

// Attempt N sleeps N × this before the next one.
const downloadBackoffStepSeconds = 3;
// Bounds on one attempt, so a stalled connection is a retry and not a hung job.
const connectTimeoutSeconds = 10;
const attemptTimeoutSeconds = 120;
const executableMode = 0o755;

function captureAndPrint(program, args) {
  const res = capture(program, args);
  if (res.stdout) process.stdout.write(res.stdout);
  if (res.stderr) process.stderr.write(res.stderr);
  return res;
}

// installK3d — download, verify, then move into place. Returns the installed
// path and the attempts used; throws an Error naming the cause otherwise.
export function installK3d({
  dir,
  url = k3dUrl,
  sha256 = k3dSha256,
  backoffStepSeconds = downloadBackoffStepSeconds,
  spawn = captureAndPrint,
}) {
  mkdirSync(dir, { recursive: true });
  const target = join(dir, 'k3d');
  const partial = `${target}.download`;
  try {
    const result = retryCommand({
      argv: [
        'curl', '-sSfL',
        '--connect-timeout', String(connectTimeoutSeconds),
        '--max-time', String(attemptTimeoutSeconds),
        // Prints the status in the spelling the retry policy classifies.
        '--write-out', 'HTTP %{http_code}\\n',
        '-o', partial,
        url,
      ],
      backoffStepSeconds,
      spawn,
    });
    if (result.status !== 0) {
      const why = result.verdict === 'exhausted' ? 'every attempt hit a transient fault' : 'the failure is not transient';
      throw new Error(
        `k3d download failed after ${result.attempts} attempt(s): ${why}. curl exited ${result.status} for ${url}; ` +
          'its message is in the log above.',
      );
    }
    const actual = createHash('sha256').update(readFileSync(partial)).digest('hex');
    if (actual !== sha256) {
      throw new Error(`k3d checksum mismatch for ${url}: expected SHA-256 ${sha256}, got ${actual}. Nothing was installed.`);
    }
    chmodSync(partial, executableMode);
    renameSync(partial, target);
    return { path: target, attempts: result.attempts };
  } finally {
    rmSync(partial, { force: true });
  }
}

function main() {
  const dir = process.env.K3D_INSTALL_DIR;
  if (!dir) {
    error('setup-k3d: K3D_INSTALL_DIR must be set');
    process.exit(1);
  }
  try {
    const { path, attempts } = installK3d({ dir });
    notice(`k3d ${k3dVersion} installed to ${path} on attempt ${attempts}`);
  } catch (e) {
    error(`setup-k3d: ${e.message}`);
    process.exit(1);
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) main();
