// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { createServer, Server } from 'node:http';
import { once } from 'node:events';
import requests from 'supertest';
import { UIServer } from './app.js';
import { loadConfigs } from './configs.js';
import { commonSetup } from './integration-tests/test-helper.js';

describe('browser mutation protection at the UI proxy', () => {
  const { argv } = commonSetup({ tagName: 'test', commitHash: 'test' });
  let upstream: Server;
  let ui: UIServer;
  let received: { body: string; authorization?: string; cookie?: string; type?: string }[];
  beforeEach(async () => {
    received = [];
    upstream = createServer(async (req, res) => {
      const chunks: Buffer[] = [];
      for await (const chunk of req) chunks.push(Buffer.from(chunk));
      received.push({
        body: Buffer.concat(chunks).toString(),
        authorization: req.headers.authorization,
        cookie: req.headers.cookie,
        type: req.headers['content-type'],
      });
      res.end('forwarded');
    }).listen(0);
    await once(upstream, 'listening');
    const address = upstream.address();
    if (!address || typeof address === 'string') throw new Error('Expected TCP address');
    ui = new UIServer(
      loadConfigs(argv, {
        ML_PIPELINE_SERVICE_HOST: 'localhost',
        ML_PIPELINE_SERVICE_PORT: String(address.port),
        UI_PUBLIC_ORIGIN: 'https://pipelines.example',
      }),
    );
  });
  afterEach(async () => {
    await ui?.close();
    if (upstream) await new Promise<void>((resolve) => upstream.close(() => resolve()));
  });
  it.each([
    '/apis/v2beta1/runs',
    '/pipeline/apis/v2beta1/runs',
    '/apis/v1beta1/runs',
    '/pipeline/apis/v1beta1/runs',
  ])('blocks foreign form posts before forwarding %s', async (path) => {
    await requests(ui.app)
      .post(path)
      .set('Origin', 'https://attacker.example')
      .set('Authorization', 'Bearer gateway-added-identity')
      .type('text/plain')
      .send('{"run":"synthetic"}')
      .expect(403);
    expect(received).toEqual([]);
  });
  it('blocks opaque browser origins before TensorBoard creation', async () => {
    await requests(ui.app)
      .post('/apps/tensorboard')
      .set('Origin', 'null')
      .type('form')
      .send({ namespace: 'tenant' })
      .expect(403);
    expect(received).toEqual([]);
  });
  it('preserves same-origin browser mutations through a rewritten proxy host', async () => {
    await requests(ui.app)
      .post('/apis/v2beta1/runs')
      .set('Origin', 'https://pipelines.example')
      .set('Sec-Fetch-Site', 'same-origin')
      .send({ run: 'synthetic' })
      .expect(200);
    expect(received[0].body).toBe('{"run":"synthetic"}');
  });
  it.each(['cookie', 'bearer'])('preserves native SDK %s authentication and JSON', async (auth) => {
    const request = requests(ui.app).post('/apis/v2beta1/runs');
    if (auth === 'cookie') request.set('Cookie', 'authservice_session=synthetic');
    else request.set('Authorization', 'Bearer synthetic');
    await request.send({ run: 'synthetic' }).expect(200);
    expect(received[0].body).toBe('{"run":"synthetic"}');
    expect(auth === 'cookie' ? received[0].cookie : received[0].authorization).toBe(
      auth === 'cookie' ? 'authservice_session=synthetic' : 'Bearer synthetic',
    );
  });
  it('preserves SDK multipart uploads', async () => {
    await requests(ui.app)
      .post('/apis/v2beta1/pipelines/upload')
      .set('Authorization', 'Bearer synthetic')
      .attach('uploadfile', Buffer.from('pipelineSpec: synthetic\n'), 'pipeline.yaml')
      .expect(200);
    expect(received[0].type).toMatch(/^multipart\/form-data; boundary=/);
    expect(received[0].body).toContain('pipelineSpec: synthetic\n');
    expect(received[0].body).toContain('filename="pipeline.yaml"');
  });

  describe('without a configured public origin', () => {
    async function restart(env: Record<string, string> = {}) {
      const address = upstream.address();
      if (!address || typeof address === 'string') throw new Error('Expected TCP address');
      await ui.close();
      ui = new UIServer(
        loadConfigs(argv, {
          ML_PIPELINE_SERVICE_HOST: 'localhost',
          ML_PIPELINE_SERVICE_PORT: String(address.port),
          ...env,
        }),
      );
    }

    it('allows mutations through the Vite development proxy', async () => {
      await restart();
      // vite.config.mts sets changeOrigin: false, so Host keeps the Vite port.
      await requests(ui.app)
        .post('/apis/v2beta1/runs')
        .set('Host', 'localhost:3000')
        .set('Origin', 'http://localhost:3000')
        .set('Sec-Fetch-Site', 'same-origin')
        .send({ run: 'synthetic' })
        .expect(200);
      expect(received).toHaveLength(1);
    });

    it.each([
      ['https://kfp.apps.example', 200],
      ['http://kfp.apps.example', 403],
      ['https://attacker.example', 403],
    ])('checks %s behind an edge-terminated OpenShift Route', async (origin, status) => {
      await restart({ UI_TRUST_PROXY_PROTO: 'true' });
      await requests(ui.app)
        .post('/apis/v2beta1/runs')
        .set('Host', 'kfp.apps.example')
        .set('X-Forwarded-Proto', 'https')
        .set('Origin', origin)
        .send({ run: 'synthetic' })
        .expect(status);
      expect(received).toHaveLength(status === 200 ? 1 : 0);
    });
  });
});
