// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

import { execFile, fork } from 'node:child_process';
import { once } from 'node:events';
import { setTimeout as sleep } from 'node:timers/promises';
import assert from 'node:assert/strict';
import { promisify } from 'node:util';

const burst = process.env.BURST === '1';
const submit = process.env.SUBMIT === '1';
const submitted = new Set();
const exec = promisify(execFile);
async function usage() {
  const { stdout } = await exec(
    'kubectl',
    ['get', '--raw', '/api/v1/nodes/' + process.env.LOAD_NODE + '/proxy/stats/summary'],
    { timeout: 5000 },
  );
  return Object.fromEntries(
    JSON.parse(stdout)
      .pods.filter((p) => /^(api-|logs-db|archive|kube-apiserver)/.test(p.podRef.name))
      .map((p) => [
        p.podRef.name,
        {
          time: p.cpu.time,
          cpuNs: p.cpu.usageCoreNanoSeconds,
          rss: p.memory.rssBytes,
          rx: p.network.rxBytes,
          tx: p.network.txBytes,
        },
      ]),
  );
}

const [standalone, multi, storage, tmp] = process.argv.slice(2);
const origin = (port) => 'http://127.0.0.1:' + port;
const expected = new Map();

function logCase(i, tenant) {
  const past = i % 4 >= 2;
  const large = i % 2 === 1;
  const pod = large ? 'init-driver' : 'live-pod';
  const run = (past ? 'imported-' : 'run-') + tenant;
  const source = past ? 'past' : 'live';
  const key = [source, tenant, pod].join('-');
  if (!expected.has(key)) {
    const line = source + '-' + tenant + '-' + pod.padEnd(120) + '\n';
    expected.set(key, Buffer.from(line.repeat(large ? 2048 : 32)));
  }
  return {
    op: 'log',
    tenant,
    source,
    pod,
    key,
    path:
      '/pipeline/k8s/pod/logs?runid=' + run + '&podname=' + pod + '&podnamespace=logs-' + tenant,
  };
}

function control(op, tenant) {
  if (op === 'submit') {
    // Same inline pipeline shape as the API server's one-off run fixture.
    const data = {
      display_name: 'log-load-' + crypto.randomUUID(),
      namespace: 'logs-' + tenant,
      runtime_config: {},
      pipeline_spec: {
        pipelineInfo: { name: 'log-load' },
        schemaVersion: '2.1.0',
        root: {
          dag: {
            tasks: {
              echo: { taskInfo: { name: 'echo' }, componentRef: { name: 'comp-echo' } },
            },
          },
        },
        components: { 'comp-echo': { executorLabel: 'exec-echo' } },
        deploymentSpec: {
          executors: {
            'exec-echo': { container: { image: 'busybox:1.37', command: ['echo', 'hello'] } },
          },
        },
      },
    };
    return { op, tenant, path: '/apis/v2/runs', data };
  }
  // Keep the oldest seeded rows on page one as new runs accumulate.
  const sort = submit ? '&sort_by=created_at%20asc&page_size=4' : '';
  const path = op === 'list' ? '?namespace=logs-' + tenant + sort : '/run-' + tenant + '/tasks';
  return { op, tenant, path: '/apis/v2/runs' + path };
}

async function read(url, spec) {
  const { op, tenant, path, key, source, pod } = spec;
  const row = { op, tenant, source, pod };
  const start = performance.now();
  try {
    const res = await fetch(url + path, {
      headers: {
        'kubeflow-userid': tenant + '@example.test',
        'accept-encoding': 'identity',
        ...(spec.data && { 'content-type': 'application/json' }),
      },
      ...(spec.data && { method: 'POST', body: JSON.stringify(spec.data) }),
      signal: AbortSignal.timeout(8000),
      redirect: 'error',
    });
    row.status = res.status;
    row.retry = res.headers.get('retry-after') ?? undefined;
    const chunks = [];
    for await (const chunk of res.body) {
      row.first ??= performance.now() - start;
      chunks.push(chunk);
    }
    row.ms = performance.now() - start;
    const body = Buffer.concat(chunks);
    row.bytes = body.length;
    if (res.status !== 200) row.error = 'HTTP ' + res.status;
    else if (op === 'log') {
      if (!body.equals(expected.get(key))) row.error = 'wrong content';
    } else if (op === 'submit') {
      const run = JSON.parse(body);
      if (!run.run_id || submitted.has(run.run_id) || run.display_name !== spec.data.display_name) {
        row.error = 'invalid submission response';
      } else {
        submitted.add(run.run_id);
      }
    } else {
      const data = JSON.parse(body);
      const items = op === 'list' ? data.runs : data.tasks;
      if (!items?.some((item) => item.run_id === 'run-' + tenant)) row.error = 'missing fixture';
    }
  } catch (e) {
    row.error = e.cause?.code ?? e.name;
    row.ms = performance.now() - start;
  }
  return row;
}

async function benchmark(mode, api, reader) {
  const child = fork(new URL('./ui.mjs', import.meta.url), [api, storage, tmp, mode, reader], {
    stdio: ['ignore', 2, 2, 'ipc'],
  });
  try {
    const startup = await Promise.race([once(child, 'message'), once(child, 'exit')]);
    assert(startup[0]?.port, 'UI failed to start');
    const ui = origin(startup[0].port);
    const backend = origin(api);
    const errors = [];
    for (const tenant of ['a', 'b']) {
      for (const spec of [
        control('list', tenant),
        control('tasks', tenant),
        ...(submit ? [control('submit', tenant)] : []),
        ...[0, 1, 2, 3].map((i) => logCase(i, tenant)),
      ]) {
        const row = await read(spec.op === 'log' ? ui : backend, spec);
        if (row.error) errors.push(row);
      }
    }
    console.error(mode, reader, 'preflight', errors);
    assert.equal(errors.length, 0);
    await run({ mode, reader, child, ui, backend });
  } finally {
    child.kill();
  }
}

for (const [mode, api] of Object.entries({ standalone, multi })) {
  await benchmark(mode, api, 'direct');
  // An exhausted authorization client can stay queued after callers disconnect.
  // Keep the recovery window in the data, then let the shared API go idle.
  await sleep(mode === 'multi' ? 60000 : 3000);
  await benchmark(mode, api, 'api');
}

// Stagger independent viewers over a ten-second polling cycle. Schedule from
// the clock so a slower response cannot silently lower the offered load.
async function run({ mode, reader, child, ui, backend }) {
  const sample = async () => {
    const reply = once(child, 'message', { signal: AbortSignal.timeout(5000) });
    child.send('sample');
    const [stats] = await reply;
    assert.equal(stats.deniedReads, 0, 'Unexpected UI infrastructure reads');
    return stats;
  };
  for (const viewers of [0, 10, 50, 100, 250, 0]) {
    const pods = [await usage()];
    const before = await sample();
    const startedAt = new Date().toISOString();
    const start = performance.now();
    let active = 0;
    let peak = 0;
    const rows = [];
    const jobs = [];
    async function schedule(at, spec) {
      await sleep(Math.max(0, start + at - performance.now()));
      const sent = performance.now() - start;
      if (spec.op === 'log') peak = Math.max(peak, ++active);
      const row = await read(spec.op === 'log' ? ui : backend, spec);
      if (spec.op === 'log') active--;
      rows.push({ at, sent, ...row });
    }
    const duration = burst ? 5000 : 20000;
    // Leave room for the two namespace checks on each one-off creation.
    const interval = submit ? 250 : 200;
    for (let at = 0; at < duration; at += interval) {
      const tenant = (at / interval) % 2 ? 'a' : 'b';
      jobs.push(
        schedule(at, control('list', tenant)),
        schedule(at + 100, control('tasks', tenant)),
      );
    }
    if (submit) {
      for (let at = 150; at < duration; at += 1000) {
        jobs.push(schedule(at, control('submit', at % 2000 === 150 ? 'a' : 'b')));
      }
    }
    for (let i = 0; i < viewers * (burst ? 1 : 2); i++) {
      const at = burst ? 1000 : (i * 10000) / viewers;
      jobs.push(schedule(at, logCase(i, i % 5 === 0 ? 'b' : 'a')));
    }
    const samples = [];
    for (let i = 1; i <= duration / 1000; i++) {
      await sleep(Math.max(0, start + i * 1000 - performance.now()));
      samples.push(await sample());
      if (i % 5 === 0) pods.push(await usage());
    }
    await Promise.all(jobs);
    const after = await sample();
    const elapsed = performance.now() - start;
    const failures = rows.filter((r) => r.error).length;
    console.error(mode, reader, viewers, peak, failures);
    console.log(
      JSON.stringify({
        startedAt,
        mode,
        reader,
        burst,
        ...(submit && { submit }),
        viewers,
        peak,
        duration,
        elapsed,
        pods,
        before,
        after,
        samples,
        rows,
      }),
    );
  }
}
