// @vitest-environment node

/*
 * Copyright 2026 The Kubeflow Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 * https://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

import fs from 'node:fs';
import os from 'node:os';
import { spawnSync } from 'node:child_process';
import { URL as NodeURL, fileURLToPath, pathToFileURL } from 'node:url';
import { PNG } from 'pngjs';
import path from 'node:path';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { assertNodeVersion, captureInventory, parseCliOptions } from './visual-compare.mjs';

let root;

beforeEach(() => {
  root = fs.mkdtempSync(path.join(os.tmpdir(), 'kfp-visual-compare-cli-'));
});

afterEach(() => {
  vi.restoreAllMocks();
  fs.rmSync(root, { recursive: true, force: true });
});

it('runs the CLI through a symlink, and importing it does not run the CLI', () => {
  const script = fileURLToPath(new NodeURL('./visual-compare.mjs', import.meta.url));
  const link = path.join(root, 'capture.mjs');
  fs.symlinkSync(script, link);
  for (const entry of [script, link]) {
    const result = spawnSync(process.execPath, [entry], { encoding: 'utf8' });
    expect(result.status).toBe(1);
    expect(result.stdout).toContain('Usage:');
    const invalid = spawnSync(process.execPath, [entry, '--unknown-option'], {
      encoding: 'utf8',
    });
    expect(invalid.status).toBe(1);
  }
  const imported = spawnSync(
    process.execPath,
    ['--input-type=module', '-e', `import ${JSON.stringify(pathToFileURL(script).href)}`],
    { encoding: 'utf8' },
  );
  expect(imported.status).toBe(0);
  expect(imported.stdout).toBe('');
}, 15000);

it('imports the capture module even when argv[1] names a nonexistent entrypoint', () => {
  const script = pathToFileURL(
    fileURLToPath(new NodeURL('./visual-compare.mjs', import.meta.url)),
  ).href;
  const result = spawnSync(
    process.execPath,
    [
      '--input-type=module',
      '-e',
      `process.argv[1] = ${JSON.stringify(path.join(root, 'missing.mjs'))}; await import(${JSON.stringify(script)});`,
    ],
    { encoding: 'utf8' },
  );
  expect(result.status, result.stderr).toBe(0);
  expect(result.stdout).toBe('');
});

it('terminates the CLI if browser cleanup rejects with live handles', () => {
  const routesPath = path.join(root, 'routes.json');
  fs.writeFileSync(routesPath, JSON.stringify([{ name: 'ready', path: '/ready' }]));
  const script = fileURLToPath(new NodeURL('./visual-compare.mjs', import.meta.url));
  const code = `
    import { createRequire } from 'node:module';
    const { chromium } = createRequire(${JSON.stringify(script)})('playwright');
    chromium.launch = async () => {
      setInterval(() => {}, 1000);
      return {
        version: () => 'fake',
        newPage: async () => { throw new Error('fake page failure'); },
        close: async () => { throw new Error('cleanup failed'); },
      };
    };
  `;
  const bootstrap = path.join(root, 'cleanup-failure.mjs');
  fs.writeFileSync(bootstrap, code);
  const result = spawnSync(
    process.execPath,
    [
      '--import',
      bootstrap,
      script,
      'capture',
      '--routes',
      routesPath,
      '--out-dir',
      path.join(root, 'capture'),
    ],
    { encoding: 'utf8', timeout: 10000 },
  );
  expect(result.error).toBeUndefined();
  expect(result.status).toBe(1);
  expect(result.stderr).toContain('cleanup failed');
  expect(() => captureInventory(path.join(root, 'capture'))).toThrow('cleanup failed');
}, 15000);

it.each(['frontend', 'repository'])(
  'uses npm package cwd regardless of the invoking %s shell',
  (location) => {
    const frontend = fileURLToPath(new NodeURL('../', import.meta.url)).replace(/\/$/, '');
    const caller = location === 'frontend' ? frontend : path.dirname(frontend);
    vi.stubEnv('INIT_CWD', caller);
    vi.stubEnv('npm_lifecycle_event', 'visual:current');
    vi.spyOn(process, 'cwd').mockReturnValue(frontend); // npm --prefix executes scripts in the package.
    try {
      const scripts = JSON.parse(
        fs.readFileSync(path.join(frontend, 'package.json'), 'utf8'),
      ).scripts;
      for (const [script, expected] of [
        ['visual:baseline', 'baseline'],
        ['visual:current', 'current'],
      ]) {
        expect(parseCliOptions(scripts[script].split(' ').slice(2)).values['out-dir']).toBe(
          path.join(frontend, '.visual', expected),
        );
      }
      expect(parseCliOptions(scripts['visual:diff'].split(' ').slice(2)).values.report).toBe(
        path.join(frontend, '.visual/report.html'),
      );
      expect(parseCliOptions(['capture', '--out-dir', 'custom']).values['out-dir']).toBe(
        path.join(frontend, 'custom'),
      );
    } finally {
      vi.unstubAllEnvs();
    }
  },
);

it('uses process.cwd for explicit paths regardless of npm environment', () => {
  vi.stubEnv('INIT_CWD', '/unrelated/outer/npm');
  vi.stubEnv('npm_lifecycle_event', 'outer-task');
  try {
    expect(parseCliOptions(['capture', '--out-dir', 'custom']).values['out-dir']).toBe(
      path.resolve('custom'),
    );
  } finally {
    vi.unstubAllEnvs();
  }
});

it.each(['22.18.0', '24.1.0', 'invalid'])(
  'rejects unsupported Node %s before CLI entrypoint selection',
  (version) => {
    expect(() => assertNodeVersion(version)).toThrow('requires Node >=24.2.0');
  },
);
it.each(['24.2.0', '24.14.0', '25.0.0'])('accepts supported Node %s', (version) => {
  expect(() => assertNodeVersion(version)).not.toThrow();
});

it('diffs only manifest captures and rejects failed captures even if a stale PNG exists', () => {
  const baseline = path.join(root, 'baseline');
  const current = path.join(root, 'current');
  const png = PNG.sync.write(new PNG({ width: 1, height: 1 }));
  for (const directory of [baseline, current]) {
    fs.mkdirSync(directory);
    fs.writeFileSync(path.join(directory, 'kept.png'), png);
    fs.writeFileSync(path.join(directory, 'removed.png'), 'stale invalid PNG');
    fs.writeFileSync(
      path.join(directory, 'capture-results.json'),
      JSON.stringify({ results: [{ filePath: 'kept.png', status: 'ok' }] }),
    );
  }
  const report = path.join(root, 'report.html');
  const args = [
    fileURLToPath(new NodeURL('./visual-compare.mjs', import.meta.url)),
    'diff',
    '--baseline-dir',
    baseline,
    '--current-dir',
    current,
    '--diff-dir',
    path.join(root, 'diff'),
    '--side-by-side-dir',
    path.join(root, 'side'),
    '--report',
    report,
    '--fail-on-diff',
  ];
  let result = spawnSync(process.execPath, args, { encoding: 'utf8' });
  expect(result.status, result.stderr).toBe(0);
  expect(fs.readFileSync(report, 'utf8')).not.toContain('removed.png');
  fs.writeFileSync(
    path.join(current, 'capture-results.json'),
    JSON.stringify({ results: [{ filePath: 'kept.png', status: 'error' }] }),
  );
  result = spawnSync(process.execPath, args, { encoding: 'utf8' });
  expect(result.status).toBe(1);
  expect(fs.readFileSync(report, 'utf8')).toContain('Missing or failed current capture');
});

it.each([
  [[{ filePath: 'image.jpg', status: 'ok' }], 'entry 1: filePath must name a PNG'],
  [[{ filePath: 'image.png', status: 'pending' }], 'entry 1: status must be ok or error'],
  [
    [
      { filePath: 'image.png', status: 'ok' },
      { filePath: 'image.png', status: 'ok' },
    ],
    'entry 2: duplicate filename',
  ],
])('identifies malformed inventory entries', (results, reason) => {
  fs.writeFileSync(path.join(root, 'capture-results.json'), JSON.stringify({ results }));
  expect(() => captureInventory(root)).toThrow(reason);
});

it('writes an error report when both capture directories are missing', () => {
  const report = path.join(root, 'report.html');
  const result = spawnSync(
    process.execPath,
    [
      fileURLToPath(new NodeURL('./visual-compare.mjs', import.meta.url)),
      'diff',
      '--baseline-dir',
      path.join(root, 'missing-baseline'),
      '--current-dir',
      path.join(root, 'missing-current'),
      '--diff-dir',
      path.join(root, 'diff'),
      '--side-by-side-dir',
      path.join(root, 'side'),
      '--report',
      report,
      '--fail-on-diff',
    ],
    { encoding: 'utf8' },
  );
  expect(result.status, result.stderr).toBe(1);
  const html = fs.readFileSync(report, 'utf8');
  expect(html).toContain('Cannot read baseline captures');
  expect(html).toContain('Cannot read current captures');
});

it('requires a manifest even when a directory contains PNG files', () => {
  fs.writeFileSync(path.join(root, 'stray.png'), 'not a capture');
  expect(() => captureInventory(root)).toThrow('Missing capture manifest');
});

it('rejects case-insensitive manifest filename collisions', () => {
  fs.writeFileSync(
    path.join(root, 'capture-results.json'),
    JSON.stringify({
      results: [
        { filePath: 'Run.png', status: 'ok' },
        { filePath: 'run.png', status: 'ok' },
      ],
    }),
  );
  expect(() => captureInventory(root)).toThrow('duplicate filename');
});
