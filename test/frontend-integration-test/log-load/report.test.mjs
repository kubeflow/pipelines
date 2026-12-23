// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

const reporter = fileURLToPath(new URL('./report.mjs', import.meta.url));
const mib = 1024 * 1024;

function benchmark(burst) {
  const trials = [];
  const duration = burst ? 5000 : 20000;
  for (const mode of ['standalone', 'multi']) {
    for (const reader of ['direct', 'api']) {
      for (const viewers of [0, 10, 50, 100, 250, 0]) {
        const rows = [];
        for (let i = 0; i < duration / 200; i++) {
          rows.push({ op: 'list', ms: viewers ? 15 : 10 }, { op: 'tasks', ms: 20 });
        }
        for (let i = 0; i < viewers * (burst ? 1 : 2); i++) {
          const live = i % 2 === 0;
          rows.push({
            op: 'log',
            source: live ? 'live' : 'past',
            pod: live ? 'live-pod' : 'archived-pod',
            tenant: i % 5 ? 'a' : 'b',
            bytes: live ? 4096 : 262144,
            first: 3,
            ms: 10,
          });
        }
        trials.push({
          mode,
          reader,
          burst,
          viewers,
          rows,
          duration,
          elapsed: duration,
          peak: viewers,
          before: { rss: 128 * mib, deniedReads: 0, cpu: { user: 0, system: 0 } },
          samples: [{ rss: 64 * mib, deniedReads: 0 }],
          after: { rss: 192 * mib, deniedReads: 0, cpu: { user: duration * 500, system: 0 } },
          pods: [0, duration].map((ms) => ({
            ['api-' + (mode === 'multi') + '-main']: {
              time: new Date(ms).toISOString(),
              cpuNs: ms * 250000,
              rss: 48 * mib,
            },
          })),
        });
      }
    }
  }
  return trials;
}

function report(trials) {
  const result = spawnSync(process.execPath, [reporter], {
    input: trials.map((trial) => JSON.stringify(trial)).join('\n'),
    encoding: 'utf8',
  });
  assert.ifError(result.error);
  return result;
}

for (const burst of [false, true]) {
  test(`complete ${burst ? 'burst' : 'polling'} series reports delivery, latency and resource peaks`, () => {
    const trials = benchmark(burst);
    trials[0].before.rss = 256 * mib;
    trials[2].samples[0].rss = 224 * mib;
    const { status, stdout, stderr } = report(trials);
    assert.equal(status, 0, stderr);
    assert.match(stdout, burst ? /Synchronized reads/ : /Staggered polling/);
    assert.equal(stdout.match(/^\| Recovery /gm).length, 4);
    const rows = stdout.split('\n').filter((line) => /^\| \d/.test(line));
    assert.match(rows[0], /\| 256\.0 \| 48\.0 /);
    assert.match(rows[2], /\| 224\.0 \| 48\.0 /);
    const half = burst ? '5/5' : '10/10';
    assert.deepEqual(rows[1].split(' | ').slice(2), [
      half,
      half,
      burst ? '8/8' : '16/16',
      burst ? '2/2' : '4/4',
      '3.0',
      '10.0',
      burst ? '0.3' : '0.1',
      '15.0 (50.0%)',
      '20.0 (0.0%)',
      '0',
      '192.0',
      '48.0',
      '0.50',
      burst ? 'n/a |' : '0.25 |',
    ]);
    assert.match(stdout, /Failed requests including controls and recovery = 0/);
  });
}

for (const [name, mutate] of [
  ['incomplete series', (trials) => trials.pop()],
  ['denied infrastructure read', (trials) => (trials[1].after.deniedReads = 1)],
  ['denied read during sampling', (trials) => (trials[1].samples[0].deniedReads = 1)],
  ['incorrect log byte count', (trials) => (trials[1].rows.at(-1).bytes = 1)],
]) {
  test(`rejects ${name}`, () => {
    const trials = benchmark(true);
    mutate(trials);
    const { status, stderr, stdout } = report(trials);
    assert.equal(status, 1);
    assert.match(stderr, /AssertionError/);
    assert.doesNotMatch(stdout, /Failed requests including controls/);
  });
}

test('reports failed recovery controls before exiting nonzero', () => {
  const trials = benchmark(true);
  trials.at(-1).rows[0].error = 'timeout';
  const { status, stdout, stderr } = report(trials);
  assert.equal(status, 1);
  assert.equal(stderr, '');
  assert.match(stdout, /- list \/ timeout \(1\)/);
  assert.match(stdout, /Failed requests including controls and recovery = 1/);
});

function submissionSeries() {
  return benchmark(true).map((trial) => ({
    ...trial,
    submit: true,
    rows: [
      ...trial.rows.slice(10),
      ...Array.from({ length: 5 }, () => ({ op: 'submit', ms: trial.viewers ? 45 : 30 })),
    ],
  }));
}

test('reports submission latency against its own baseline and counts failed writes', () => {
  const trials = submissionSeries();
  trials.at(-1).rows.at(-1).error = 'HTTP 503';
  const { status, stdout, stderr } = report(trials);
  assert.equal(status, 1);
  assert.equal(stderr, '');
  assert.match(stdout, /Submit ms \(change\)/);
  assert.match(stdout, /45\.0 \(50\.0%\)/);
  assert.match(stdout, /submit \/ HTTP 503 \(1\)/);
  assert.match(stdout, /Failed requests including controls and recovery = 1/);
});

test('rejects substitution of a read for a scheduled submission', () => {
  const trials = submissionSeries();
  trials[3].rows.at(-1).op = 'tasks';
  assert.equal(report(trials).status, 1);
});

test('flags exactly ten percent regression against the API baseline on each control', () => {
  const trials = submissionSeries();
  for (const trial of trials) {
    for (const row of trial.rows) {
      if (row.op === 'log') continue;
      row.ms = trial.reader === 'api' && trial.viewers === 50 ? 11 : 10;
    }
  }
  const { status, stdout } = report(trials);
  assert.equal(status, 0);
  assert.match(stdout, /50 viewers.*list, tasks, submit/);
  assert.doesNotMatch(stdout, /10 viewers.*list, tasks, submit/);
});
