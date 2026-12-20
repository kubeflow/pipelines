// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

import assert from 'node:assert/strict';
import { fork, spawn } from 'node:child_process';
import { once } from 'node:events';
import { mkdtemp, symlink } from 'node:fs/promises';
import { fileURLToPath } from 'node:url';
import { setTimeout as sleep } from 'node:timers/promises';
import { bridge } from './isolated-ui.mjs';

const headers = (tenant) => ({
  'kubeflow-userid': tenant + '@example.test',
  'accept-encoding': 'identity',
});

async function isolatedUI(api, tmp, mode, run) {
  const dir = await mkdtemp(tmp + '/gates-');
  await symlink(tmp + '/static', dir + '/static');
  const backend = bridge({ host: '127.0.0.1', port: Number(api) }).listen(dir + '/api.sock');
  await once(backend, 'listening');
  const child = spawn(
    'sudo',
    [
      '-n',
      'unshare',
      '--net',
      'sh',
      '-ec',
      'ip link set lo up; exec setpriv --reuid="$1" --regid="$2" --clear-groups --no-new-privs "$3" "$4" "$5" "$6"',
      'isolate',
      String(process.getuid()),
      String(process.getgid()),
      process.execPath,
      fileURLToPath(new URL('./isolated-ui.mjs', import.meta.url)),
      dir,
      mode,
    ],
    { stdio: ['pipe', 'pipe', 'inherit'] },
  );
  const exit = once(child, 'exit');
  let exitCode;
  const ui = bridge({ path: dir + '/ui.sock' });
  try {
    const [ready] = await Promise.race([
      once(child.stdout, 'data', { signal: AbortSignal.timeout(30000) }),
      exit,
    ]);
    assert.equal(ready?.toString().trim(), 'ready');
    ui.listen(0, '127.0.0.1');
    await once(ui, 'listening');
    await run('http://127.0.0.1:' + ui.address().port);
  } finally {
    ui.close();
    child.stdin.end();
    backend.close();
    [exitCode] = await exit;
  }
  assert.equal(exitCode, 0, 'Isolated UI failed or contacted infrastructure');
}

async function read(url, tenant, status = 200) {
  const response = await fetch(url, {
    headers: headers(tenant),
    redirect: 'error',
    signal: AbortSignal.timeout(8000),
  });
  const body = await response.text();
  assert.equal(response.status, status, url);
  return body;
}

export async function verifyFinite(api, ui, tenant) {
  for (const [run, source] of [
    ['run-', 'live'],
    ['imported-', 'past'],
  ]) {
    const url =
      ui +
      '/pipeline/k8s/pod/logs?podname=live-pod&podnamespace=logs-' +
      tenant +
      '&runid=' +
      run +
      tenant;
    const line = source + '-' + tenant + '-' + 'live-pod'.padEnd(120) + '\n';
    assert.equal(await read(url, tenant), line.repeat(32));
  }
  const list = await read(api + '/apis/v2/runs?namespace=logs-' + tenant, tenant);
  assert.ok(JSON.parse(list).runs.some((run) => run.run_id === 'run-' + tenant));
  const tasks = await read(api + '/apis/v2/runs/run-' + tenant + '/tasks', tenant);
  assert.ok(JSON.parse(tasks).tasks.length > 0);
}

export async function openFollow(api, tenant, pod, signal, reject = false) {
  const url = api + '/apis/v2/runs/run-' + tenant + '/nodes/' + pod + '/log?follow=true';
  const started = performance.now();
  const response = await fetch(url, { signal, headers: headers(tenant), redirect: 'error' });
  if (reject) {
    await response.body.cancel();
    assert.equal(response.status, 429);
    assert.equal(response.headers.get('retry-after'), '2');
    assert.equal(response.headers.has('x-kfp-log-source'), false);
    return;
  }
  assert.equal(response.status, 200, url);
  const reader = response.body.getReader();
  const prefix = 'live-' + tenant + '-' + pod;
  let text = '';
  while (text.length < prefix.length) {
    const { done, value } = await reader.read();
    assert.ok(!done, 'Stream closed before first record');
    text += Buffer.from(value).toString();
  }
  assert.ok(text.startsWith(prefix));
  assert.ok(performance.now() - started < 8000, 'Slow first record');
  return reader;
}

async function direct(mode, port, tmp, storage) {
  const child = fork(new URL('./ui.mjs', import.meta.url), [port, storage, tmp, mode, 'direct'], {
    stdio: ['ignore', 2, 2, 'ipc'],
  });
  try {
    const [ready] = await Promise.race([
      once(child, 'message', { signal: AbortSignal.timeout(30000) }),
      once(child, 'exit'),
    ]);
    assert.ok(ready?.port, 'Direct UI failed to start');
    const ui = 'http://127.0.0.1:' + ready.port;
    await verifyFinite('http://127.0.0.1:' + port, ui, 'a');
    if (mode === 'multi') {
      await read(ui + '/k8s/pod/logs?runid=run-b&podname=live-pod&podnamespace=logs-b', 'a', 403);
    }
  } finally {
    child.kill();
  }
}

export async function refillFollows(api, limit, signal) {
  for (const tenant of ['a', 'b']) {
    const count = tenant === 'a' ? limit : Math.min(limit, 16 - limit);
    for (let i = 0; i < count; i++) {
      await openFollow(api, tenant, 'live-pod', signal);
    }
  }
}

async function probe(mode, port, tmp, storage) {
  const api = 'http://127.0.0.1:' + port;
  const limit = mode === 'multi' ? Number(process.env.LOG_FOLLOW_LIMIT ?? 16) : 16;
  assert.ok(Number.isInteger(limit) && limit > 0 && limit <= 16);
  await direct(mode, port, tmp, storage);
  await isolatedUI(port, tmp, mode, async (ui) => {
    await verifyFinite(api, ui, 'a');
    if (mode === 'multi') {
      await read(ui + '/k8s/pod/logs?runid=run-b&podname=live-pod&podnamespace=logs-b', 'a', 403);
    }
    const deadline = AbortSignal.timeout(80000);
    const controller = new AbortController();
    const signal = AbortSignal.any([deadline, controller.signal]);
    try {
      // Hold one active, one slow, and the remaining idle requests.
      const readers = [];
      for (let i = 0; i < limit; i++) {
        readers.push(await openFollow(api, 'a', i < 2 ? 'growing' : 'live-pod', signal));
      }
      await openFollow(api, 'a', 'live-pod', signal, true);
      await verifyFinite(api, ui, 'a');
      if (limit < 16) await openFollow(api, 'b', 'live-pod', signal);
      for (let i = 0; i < 5; i++) {
        await verifyFinite(api, ui, 'b');
        assert.equal((await readers[0].read()).done, false);
        await sleep(2000, undefined, { signal });
      }
      await openFollow(api, 'a', 'live-pod', signal, true);
    } finally {
      controller.abort();
    }
    const start = performance.now();
    const recovery = new AbortController();
    try {
      // Refill both tenants to catch leaks in either caller's allowance.
      await sleep(1000);
      const refill = AbortSignal.any([deadline, recovery.signal]);
      await refillFollows(api, limit, refill);
      await verifyFinite(api, ui, 'b');
    } finally {
      recovery.abort();
    }
    console.log(JSON.stringify({ mode, limit, recoveryMs: performance.now() - start }));
  });
  await direct(mode, port, tmp, storage);
  console.log(JSON.stringify({ mode, rollback: 'passed' }));
}

if (import.meta.main) {
  const [standalone, multi, tmp, storage] = process.argv.slice(2);
  await probe('standalone', standalone, tmp, storage);
  await probe('multi', multi, tmp, storage);
}
