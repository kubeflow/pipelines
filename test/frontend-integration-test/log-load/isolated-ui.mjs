// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

// Run inside the fixture's loopback-only network namespace. Two local socket
// bridges carry UI requests in and API requests out. No cluster config is mounted.
import assert from 'node:assert/strict';
import { fork } from 'node:child_process';
import { once } from 'node:events';
import { createConnection, createServer } from 'node:net';
import { networkInterfaces } from 'node:os';

export function bridge(destination) {
  return createServer((client) => {
    const upstream = createConnection(destination);
    client.on('error', () => upstream.destroy());
    upstream.on('error', () => client.destroy());
    client.on('close', () => upstream.destroy());
    upstream.on('close', () => client.destroy());
    client.pipe(upstream).pipe(client);
  });
}

async function start(tmp, mode) {
  assert.deepEqual(Object.keys(networkInterfaces()), ['lo']);
  const api = bridge({ path: tmp + '/api.sock' }).listen(0, '127.0.0.1');
  await once(api, 'listening');
  const args = [String(api.address().port), '0', tmp, mode, 'api'];
  const child = fork(new URL('./ui.mjs', import.meta.url), args, {
    stdio: ['ignore', 2, 2, 'ipc'],
    env: { PATH: process.env.PATH, HOME: tmp },
  });
  try {
    await serveUI(child, tmp, process.stdin);
  } finally {
    api.close();
  }
}

export async function serveUI(child, tmp, input) {
  let incoming;
  try {
    // The parent also closes stdin when its startup deadline expires.
    const closed = once(input, 'end');
    input.resume();
    const [ready] = await Promise.race([once(child, 'message'), once(child, 'exit'), closed]);
    assert.ok(ready?.port, 'Isolated UI failed to start');
    incoming = bridge({ host: '127.0.0.1', port: ready.port }).listen(tmp + '/ui.sock');
    await once(incoming, 'listening');
    console.log('ready');
    await closed;
    const stats = once(child, 'message', { signal: AbortSignal.timeout(5000) });
    child.send('sample');
    const [{ deniedReads }] = await stats;
    assert.equal(deniedReads, 0, 'UI attempted a direct infrastructure read');
  } finally {
    incoming?.close();
    child.kill(incoming ? 'SIGTERM' : 'SIGKILL');
  }
}

if (import.meta.main) await start(...process.argv.slice(2));
