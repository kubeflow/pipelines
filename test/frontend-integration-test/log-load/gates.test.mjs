// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { createServer } from 'node:http';
import { PassThrough } from 'node:stream';
import { test } from 'node:test';
import { openFollow, refillFollows, verifyFinite } from './gates.mjs';
import { bridge, serveUI } from './isolated-ui.mjs';

test('closing the control pipe stops a UI that never reports readiness', async (t) => {
  const input = new PassThrough();
  const child = spawn(process.execPath, ['-e', 'setInterval(() => {}, 1000)']);
  t.after(() => child.kill('SIGKILL'));
  const exit = once(child, 'exit', { signal: AbortSignal.timeout(3000) });
  const stopped = assert.rejects(serveUI(child, '', input), /Isolated UI failed to start/);
  input.end();
  await exit;
  await stopped;
});

test('the bridge forwards first bytes and closes upstream when the consumer aborts', async (t) => {
  const server = createServer((req, res) => {
    res.write('live-a-growing\n');
  }).listen(0, '127.0.0.1');
  await once(server, 'listening');
  const relay = bridge({ host: '127.0.0.1', port: server.address().port }).listen(0, '127.0.0.1');
  await once(relay, 'listening');
  t.after(() => {
    relay.close();
    server.closeAllConnections();
    server.close();
  });
  const controller = new AbortController();
  const api = 'http://127.0.0.1:' + relay.address().port;
  const request = once(server, 'request');
  await openFollow(api, 'a', 'growing', controller.signal);
  const [req, res] = await request;
  const close = once(res, 'close', { signal: AbortSignal.timeout(3000) });
  controller.abort();
  await close;
  assert.equal(req.headers['kubeflow-userid'], 'a@example.test');
});

test('overload requires retry guidance and must not authorize fallback', async (t) => {
  const api = 'http://fixture';
  const follow = () => openFollow(api, 'a', 'live-pod', AbortSignal.timeout(1000), true);
  const mock = t.mock.method(globalThis, 'fetch');
  mock.mock.mockImplementation(() => new Response('busy', { status: 429 }));
  await assert.rejects(follow);
  const headers = { 'Retry-After': '2', 'X-KFP-Log-Source': 'unavailable' };
  mock.mock.mockImplementation(() => new Response('busy', { status: 429, headers }));
  await assert.rejects(follow);
  delete headers['X-KFP-Log-Source'];
  await follow();
});

test('a successful status with another tenant’s bytes fails the finite check', async (t) => {
  t.mock.method(globalThis, 'fetch', () => new Response('live-a-live-pod'));
  await assert.rejects(verifyFinite('http://api', 'http://ui', 'b'));
});

test('follow startup time includes waiting for response headers', async (t) => {
  let now = 0;
  t.mock.method(performance, 'now', () => now);
  t.mock.method(globalThis, 'fetch', () => {
    now = 8100;
    return new Response('live-a-growing');
  });
  await assert.rejects(
    openFollow('http://fixture', 'a', 'growing', AbortSignal.timeout(1000)),
    /Slow first record/,
  );
});

test('recovery detects a retained slot in the other tenant', async (t) => {
  let tenantB = 0;
  const server = createServer((req, res) => {
    const tenant = req.headers['kubeflow-userid'].split('@')[0];
    if (tenant === 'b' && ++tenantB === 4) res.statusCode = 429;
    res.end('live-' + tenant + '-live-pod');
  }).listen(0, '127.0.0.1');
  t.after(() => server.close());
  await once(server, 'listening');
  const api = 'http://127.0.0.1:' + server.address().port;
  await assert.rejects(refillFollows(api, 4, AbortSignal.timeout(5000)), /run-b/);
  assert.equal(tenantB, 4);
});

test('recovery limits tenant B to the remaining global slots', async (t) => {
  const counts = { a: 0, b: 0 };
  const server = createServer((req, res) => {
    const tenant = req.headers['kubeflow-userid'].split('@')[0];
    counts[tenant]++;
    res.end('live-' + tenant + '-live-pod');
  }).listen(0, '127.0.0.1');
  t.after(() => server.close());
  await once(server, 'listening');
  await refillFollows('http://127.0.0.1:' + server.address().port, 10, AbortSignal.timeout(5000));
  assert.deepEqual(counts, { a: 10, b: 6 });
});
