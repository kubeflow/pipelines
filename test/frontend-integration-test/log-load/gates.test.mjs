// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

import assert from 'node:assert/strict';
import { once } from 'node:events';
import { createServer } from 'node:http';
import { test } from 'node:test';
import { openFollow, verifyFinite } from './gates.mjs';
import { bridge } from './isolated-ui.mjs';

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
