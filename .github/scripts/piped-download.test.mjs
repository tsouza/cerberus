// piped-download.test.mjs — no workflow, composite action, just recipe, git
// hook, shell script or Dockerfile feeds a download straight into a shell.
//
// `curl … | bash` runs whatever arrived, unverified, and without `pipefail` a
// failed download is an empty script that exits 0: the step passes and the job
// breaks later. Download to a file, verify it, then run it.

import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';

import { lsFilesRequired } from './lib/gh.mjs';

const scanned = [
  '.github/workflows/*.yml',
  '.github/workflows/*.yaml',
  '.github/actions/**/*.yml',
  '.github/actions/**/*.yaml',
  'Justfile',
  '*.just',
  'lefthook.yml',
  '*.sh',
  '*Dockerfile*',
];

const download = String.raw`\b(?:curl|wget)\b`;
const shell = String.raw`(?:\S*/)?(?:ba|da|z|k)?sh\b(?![-./\w])`;
// What may stand between the pipe and the shell: sudo/env, their flags, and
// variable assignments (`| sudo -E TAG=v1 bash`).
const prefix = String.raw`(?:(?:sudo|env|exec|command|-\S+|\w+=\S*)\s+)*`;
const pipedIntoShell = [
  // curl … | bash, also through a filter (curl … | gunzip | sh). `;`, `&&` and
  // `||` end the pipeline.
  new RegExp(`${download}(?:[^;&|]|&(?!&)|\\|(?!\\|))*(?<!\\|)\\|&?\\s*${prefix}${shell}`),
  // bash <(curl …), source <(curl …), . <(curl …)
  new RegExp(`(?:${shell}|\\bsource|(?:^|\\s)\\.)\\s[^;|]*<\\(\\s*${download}`),
  // sh -c "$(curl …)", eval "$(curl …)", and their backtick spelling
  new RegExp(`(?:${shell}\\s+(?:-\\S+\\s+)*-\\w*c|\\beval)\\s+["']?(?:\\$\\(|\`)\\s*${download}`),
];

const isComment = (line) => /^\s*#/.test(line);
const opensBlockScalar = (line) => /:\s*(?:[&!]\S+\s+)?[|>][-+\d]*\s*$/.test(line);

// logicalLines — comments dropped, and a pipeline split over lines (a trailing
// backslash, a trailing `|`, or a leading `|`) joined back into one line.
function logicalLines(text) {
  const out = [];
  let open = false;
  for (const [i, line] of text.split('\n').entries()) {
    if (isComment(line)) continue;
    if (out.length > 0 && (open || /^\s*\|/.test(line))) out.at(-1).text += ` ${line.trim()}`;
    else out.push({ line: i + 1, text: line });
    const last = out.at(-1);
    open = /\\\s*$/.test(line) || (/\|&?\s*$/.test(line) && !opensBlockScalar(line));
    last.text = last.text.replace(/\\\s*$/, '');
  }
  return out;
}

function pipedDownloads(text) {
  return logicalLines(text).filter((l) => pipedIntoShell.some((re) => re.test(l.text)));
}

test('no workflow, action, recipe, hook, script or Dockerfile pipes a download into a shell', () => {
  const files = lsFilesRequired(scanned, 'piped-download');
  for (const known of ['.github/workflows/e2e.yml', '.github/actions/setup-k3d/action.yml', 'Justfile', 'just/chdb.just', 'Dockerfile']) {
    assert.ok(files.includes(known), `${known} is not scanned`);
  }
  const found = files.flatMap((f) =>
    pipedDownloads(readFileSync(f, 'utf8')).map((l) => `${f}:${l.line}: ${l.text.trim()}`),
  );
  assert.deepEqual(found, [], 'download to a file, verify its checksum, then run it (see .github/scripts/setup-k3d.mjs)');
});

test('every spelling of the pattern is caught', () => {
  for (const text of [
    '          curl -sSfL https://raw.githubusercontent.com/k3d-io/k3d/main/install.sh | TAG=v5.8.3 bash',
    'run: curl -fsSL https://x.test/i | sh',
    'wget -qO- https://x.test/i | sudo -E bash -s -- --yes',
    'curl https://x.test/i | /bin/bash',
    'curl https://x.test/i.gz | gunzip | sh',
    'curl -fsSL \\\n  https://x.test/i \\\n  | bash',
    'curl https://x.test/i |\n  bash',
    'run: >\n  curl https://x.test/i\n  | bash',
    'bash <(curl -s https://x.test/i)',
    'source <(curl -s https://x.test/i)',
    'sh -c "$(curl -fsSL https://x.test/i)"',
    'eval "$(wget -qO- https://x.test/i)"',
  ]) {
    assert.equal(pipedDownloads(text).length, 1, text);
  }
});

test('a download that no shell reads is not reported', () => {
  for (const text of [
    '# Action — no `curl | sh` installs.',
    'curl -sSfL -o install.sh https://x.test/install.sh',
    'curl -s https://x.test/a.json | jq -r .tag',
    'curl -s https://x.test/a.sh | tee a.sh',
    'curl -s https://x.test/a | grep bash',
    'curl -s https://x.test/health\nrun: |\n  bash scripts/x.sh',
    'health=$(curl -s https://x.test/health); echo ok | bash',
    'curl -o i.sh https://x.test/i && echo y | bash i.sh',
    'docker exec c wget -q --spider "$url" || sh fallback.sh',
  ]) {
    assert.deepEqual(pipedDownloads(text), [], text);
  }
});
