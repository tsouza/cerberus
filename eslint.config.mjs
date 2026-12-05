// ESLint flat config for the repository's Node ESM (`*.mjs`) scripts.
//
// `.github/scripts/eslint-run.mjs` is the entry point: it lints every tracked
// `*.mjs` file against this config, for `just lint-js`, `just lint` and the
// `lint` job in ci.yml.

import js from '@eslint/js';
import { createNodeResolver, importX } from 'eslint-plugin-import-x';
import { defineConfig } from 'eslint/config';
import globals from 'globals';

export default defineConfig([
  {
    ignores: ['compatibility/prometheus/upstream/**'],
  },
  {
    files: ['**/*.mjs'],
    extends: [js.configs.recommended, importX.flatConfigs.errors],
    languageOptions: {
      ecmaVersion: 'latest',
      sourceType: 'module',
      globals: globals.node,
    },
    settings: {
      'import-x/resolver-next': [createNodeResolver()],
    },
    linterOptions: {
      reportUnusedDisableDirectives: 'error',
    },
    rules: {
      // A destructured name beside a `...rest` is how a property is omitted from a copy.
      'no-unused-vars': ['error', { argsIgnorePattern: '^_', ignoreRestSiblings: true }],
    },
  },
]);
