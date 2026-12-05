// eslint-run.mjs — the one ESLint invocation in the repository.
//
// Lints Node ESM (`*.mjs`) files against the repo-root `eslint.config.mjs`:
// undefined names, unused imports and bindings, imports of a missing file or a
// missing named export, and the rest of `js.configs.recommended`. Every caller
// routes through this module: `just lint-js` (and so `just lint`), the `lint`
// job in ci.yml, and lefthook's `pre-commit` hook.
//
// ESLint and its plugins come from the root `package.json` / `package-lock.json`
// (`npm ci`), not from `npm exec`: the config imports its plugins, so they must
// resolve from the repository's own `node_modules`. The ESLint that loads must
// be exactly the version `package.json` pins; a stale `node_modules` is refused
// rather than trusted.
//
// Usage:
//   node .github/scripts/eslint-run.mjs           lint every `*.mjs` file git
//                                                 lists under the working
//                                                 directory (tracked, plus
//                                                 untracked and not ignored).
//   node .github/scripts/eslint-run.mjs FILE...   lint the named files
//                                                 (lefthook `pre-commit`).
//
// The working directory is ESLint's base path, so the config's `ignores` and
// `files` patterns are read relative to it.
//
// Env:
//   GITHUB_ACTIONS  when `true`, each finding is ALSO emitted as an
//                   `::error file=,line=,col=,title=<rule>::` annotation. The
//                   stylish report is printed either way.
//
// Exit: 0 when no file has a finding; 1 on any finding, or when the ESLint
// toolchain is missing or is not the pinned version.

import { readFileSync, realpathSync } from 'node:fs';
import { relative } from 'node:path';
import process from 'node:process';
import { fileURLToPath, pathToFileURL } from 'node:url';

import { error, log, lsFilesRequired } from './lib/gh.mjs';

const REPO_ROOT = fileURLToPath(new URL('../..', import.meta.url));
export const CONFIG_FILE = fileURLToPath(new URL('../../eslint.config.mjs', import.meta.url));
const PACKAGE_JSON = fileURLToPath(new URL('../../package.json', import.meta.url));

// The file set the whole-tree run lints, as a git pathspec.
export const PATHSPECS = ['*.mjs'];

// pinnedVersion — the exact ESLint version the root package.json pins.
export function pinnedVersion(packageJsonPath = PACKAGE_JSON) {
  const pkg = JSON.parse(readFileSync(packageJsonPath, 'utf8'));
  return pkg.devDependencies?.eslint ?? null;
}

// loadESLint — the ESLint class from the repository's node_modules, or an
// error string naming the fix.
async function loadESLint() {
  let mod;
  try {
    mod = await import('eslint');
  } catch (cause) {
    return { err: `cannot load ESLint (${cause.message}); run \`npm ci\` at the repository root` };
  }
  const pinned = pinnedVersion();
  if (mod.ESLint.version !== pinned) {
    return {
      err: `node_modules has ESLint ${mod.ESLint.version}, package.json pins ${pinned}; ` +
        'run `npm ci` at the repository root',
    };
  }
  return { ESLint: mod.ESLint };
}

// findings — every message in ESLint's results, flattened to one record each,
// with the file path relative to `cwd`.
export function findings(results, cwd = process.cwd()) {
  const out = [];
  for (const result of results) {
    for (const message of result.messages) {
      out.push({
        file: relative(cwd, result.filePath),
        line: message.line,
        column: message.column,
        rule: message.ruleId ?? (message.fatal ? 'parse-error' : 'eslint'),
        message: message.message,
      });
    }
  }
  return out;
}

export async function run(argv, { cwd = process.cwd(), env = process.env } = {}) {
  const loaded = await loadESLint();
  if (loaded.err) {
    error(loaded.err, { title: 'eslint' });
    return 1;
  }
  const files = argv.length > 0 ? argv : lsFilesRequired(PATHSPECS, 'eslint-run', { cwd });

  const eslint = new loaded.ESLint({ cwd, overrideConfigFile: CONFIG_FILE, warnIgnored: false });
  const results = await eslint.lintFiles(files);
  const found = findings(results, cwd);

  const formatter = await eslint.loadFormatter('stylish');
  const text = await formatter.format(results);
  if (text.trim() !== '') log(text.trimEnd());

  if (env.GITHUB_ACTIONS === 'true') {
    for (const f of found) {
      error(f.message, { title: f.rule, file: f.file, line: f.line, col: f.column });
    }
  }
  if (found.length > 0) {
    error(`eslint: ${found.length} finding(s) in ${results.filter((r) => r.messages.length > 0).length} file(s)`);
    return 1;
  }
  log(`eslint: ${results.length} file(s) clean (ESLint ${loaded.ESLint.version}, config ${relative(REPO_ROOT, CONFIG_FILE)})`);
  return 0;
}

const invokedDirectly = process.argv[1]
  && import.meta.url === pathToFileURL(realpathSync(process.argv[1])).href;
if (invokedDirectly) {
  process.exitCode = await run(process.argv.slice(2));
}
