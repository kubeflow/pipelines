// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

const trials = readFileSync(0, 'utf8')
  .trim()
  .split('\n')
  .map((line) => JSON.parse(line));
const levels = [0, 10, 50, 100, 250, 0];
const p95 = (values) => values.sort((a, b) => a - b)[Math.ceil(values.length * 0.95) - 1];
const format = (value) => (Number.isFinite(value) ? value.toFixed(1) : 'n/a');
const table = (cells) => console.log('| ' + cells.join(' | ') + ' |');
const mib = 1024 * 1024;
const burst = Boolean(trials[0].burst);
const submit = Boolean(trials[0].submit);
const controls = submit ? ['list', 'tasks', 'submit'] : ['list', 'tasks'];
const readInterval = submit ? 250 : 200;
console.log(burst ? '# Synchronized reads\n' : '# Staggered polling\n');
let failures = 0;
assert.equal(trials.length, 24, 'Incomplete benchmark');
for (const mode of ['standalone', 'multi']) {
  for (const reader of ['direct', 'api']) {
    const series = trials.filter((t) => t.mode === mode && t.reader === reader);
    assert.deepEqual(
      series.map((t) => t.viewers),
      levels,
    );
    const baseline = {};
    const errors = new Map();
    const regressions = [];
    console.log('## ' + mode + ' / ' + reader + '\n');
    table([
      'Viewers',
      'Peak in flight',
      'Live ok/total',
      'Archive ok/total',
      'Tenant A ok/total',
      'Tenant B ok/total',
      'TTFB ms',
      'Log ms',
      'MiB/s',
      'List ms (change)',
      'Tasks ms (change)',
      ...(submit ? ['Submit ms (change)'] : []),
      'Control errors',
      'UI MiB',
      'API MiB',
      'UI cores',
      'API cores',
    ]);
    table(Array(submit ? 17 : 16).fill('---'));
    for (const [index, t] of series.entries()) {
      const byOp = (op) => t.rows.filter((r) => r.op === op);
      const logs = byOp('log');
      assert.equal(Boolean(t.burst), burst);
      assert.equal(logs.length, t.viewers * (burst ? 1 : 2));
      assert.equal(t.duration, burst ? 5000 : 20000);
      assert.equal(Boolean(t.submit), submit);
      const submissions = submit ? t.duration / 1000 : 0;
      assert.equal(t.rows.length, logs.length + (2 * t.duration) / readInterval + submissions);
      const uiSamples = [t.before, ...t.samples, t.after];
      for (const sample of uiSamples) assert.equal(sample.deniedReads, 0);
      const good = logs.filter((r) => !r.error);
      const delivered = (predicate) =>
        good.filter(predicate).length + '/' + logs.filter(predicate).length;
      for (const r of good) assert.equal(r.bytes, r.pod === 'live-pod' ? 4096 : 262144);
      const overBudget = [];
      const latencies = controls.map((op) => {
        const requests = byOp(op);
        assert.equal(requests.length, op === 'submit' ? submissions : t.duration / readInterval);
        const value = p95(requests.filter((r) => !r.error).map((r) => r.ms));
        if (!index) baseline[op] = value;
        if (!value || !baseline[op]) return format(value);
        if (index && value * 10 >= baseline[op] * 11) overBudget.push(op);
        return (
          format(value) + (index ? ' (' + format(100 * (value / baseline[op] - 1)) + '%)' : '')
        );
      });
      if (overBudget.length) {
        const level = index === 5 ? 'Recovery' : t.viewers + ' viewers';
        regressions.push(level + ' at least 10% slower at p95 for ' + overBudget.join(', '));
      }
      const rejected = t.rows.filter((r) => r.error);
      const bad = rejected.length;
      for (const row of rejected) {
        const key = (row.source ?? row.op) + ' / ' + row.error;
        errors.set(key, (errors.get(key) ?? 0) + 1);
      }
      failures += bad;
      const pods = t.pods.map((s) => s['api-' + (mode === 'multi') + '-main']);
      const start = pods[0],
        end = pods.at(-1);
      const seconds = (Date.parse(end.time) - Date.parse(start.time)) / 1000;
      const cpu = (sample) => sample.cpu.user + sample.cpu.system;
      table([
        index === 5 ? 'Recovery' : t.viewers,
        t.peak,
        delivered((r) => r.source === 'live'),
        delivered((r) => r.source === 'past'),
        delivered((r) => r.tenant === 'a'),
        delivered((r) => r.tenant === 'b'),
        format(p95(good.map((r) => r.first))),
        format(p95(good.map((r) => r.ms))),
        format((good.reduce((sum, r) => sum + r.bytes, 0) * 1000) / t.elapsed / mib),
        ...latencies,
        bad - logs.length + good.length,
        format(Math.max(...uiSamples.map((s) => s.rss)) / mib),
        format(Math.max(...pods.map((p) => p.rss)) / mib),
        ((cpu(t.after) - cpu(t.before)) / t.elapsed / 1000).toFixed(2),
        seconds > 0 && !burst ? ((end.cpuNs - start.cpuNs) / 1e9 / seconds).toFixed(2) : 'n/a',
      ]);
    }
    console.log('');
    for (const [reason, count] of errors) console.log('- ' + reason + ' (' + count + ')');
    for (const message of regressions) console.log('- ' + message);
    if (errors.size || regressions.length) console.log('');
  }
}
console.log('Failed requests including controls and recovery = ' + failures);
if (failures) process.exitCode = 1;
