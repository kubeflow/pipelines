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
import express from 'express';
import request from 'supertest';
import { request as httpRequest } from 'http';
import { AddressInfo } from 'net';
import { describe, expect, it } from 'vitest';
import { createCsrfGuard, normalizePublicOrigin, CsrfOptions } from './csrf.js';
import { loadConfigs } from './configs.js';

function app(options: CsrfOptions = {}) {
  const server = express();
  server.use(createCsrfGuard(options));
  server.use((_req, res) => res.status(204).end());
  return server;
}

const origin = 'https://pipelines.example';
const canonical = { publicOrigin: origin };

describe('CSRF origin boundary', () => {
  it.each(['GET', 'HEAD', 'OPTIONS'])('allows safe %s requests', async (method) => {
    await request(app(canonical)).options('/').set('Origin', 'null').expect(204);
    const server = app(canonical).listen(0);
    try {
      const status = await new Promise<number | undefined>((resolve, reject) => {
        const req = httpRequest(
          { port: (server.address() as AddressInfo).port, method, headers: { Origin: 'null' } },
          (res) => {
            res.resume();
            resolve(res.statusCode);
          },
        );
        req.on('error', reject).end();
      });
      expect(status).toBe(204);
    } finally {
      await new Promise<void>((resolve) => server.close(() => resolve()));
    }
  });

  it.each(['POST', 'PUT', 'PATCH', 'DELETE'])('checks unsafe %s requests', async (method) => {
    const server = app(canonical).listen(0);
    try {
      const status = await new Promise<number | undefined>((resolve, reject) => {
        const req = httpRequest(
          {
            port: (server.address() as AddressInfo).port,
            method,
            headers: {
              Origin: 'https://foreign.example',
              Authorization: 'Bearer synthetic',
              Cookie: 'session=synthetic',
            },
          },
          (res) => {
            res.resume();
            resolve(res.statusCode);
          },
        );
        req.on('error', reject).end();
      });
      expect(status).toBe(403);
    } finally {
      await new Promise<void>((resolve) => server.close(() => resolve()));
    }
  });

  it.each([
    'null',
    'https://foreign.example',
    'http://pipelines.example',
    'https://pipelines.example:8443',
    'https://pipelines.example/path',
    'https://pipelines.example/',
    'https://user@pipelines.example',
    'https://pipelines.example,https://foreign.example',
    'https:////pipelines.example',
  ])('rejects foreign or malformed Origin %s', async (value) => {
    await request(app(canonical))
      .post('/')
      .set('Origin', value)
      .set('Referer', origin + '/')
      .expect(403);
  });

  it('allows same-origin and canonical default-port browser writes', async () => {
    for (const value of [origin, 'https://pipelines.example:443']) {
      await request(app(canonical))
        .post('/')
        .set('Host', 'internal:3000')
        .set('Origin', value)
        .set('Sec-Fetch-Site', 'same-origin')
        .expect(204);
    }
  });

  it.each(['cross-site', 'same-site', 'unknown', 'same-origin, none'])(
    'rejects contradictory Fetch Metadata %s',
    async (value) => {
      await request(app(canonical))
        .post('/')
        .set('Origin', origin)
        .set('Sec-Fetch-Site', value)
        .expect(403);
    },
  );

  it.each(['same-origin', 'none'])(
    'allows valid Fetch Metadata %s without Origin',
    async (value) => {
      await request(app(canonical)).post('/').set('Sec-Fetch-Site', value).expect(204);
    },
  );

  it('validates Referer fallback', async () => {
    await request(app(canonical))
      .post('/')
      .set('Referer', origin + '/pipeline?x=1')
      .expect(204);
    for (const value of ['null', 'https://foreign.example/', 'http://pipelines.example/']) {
      await request(app(canonical)).post('/').set('Referer', value).expect(403);
    }
  });

  it('preserves cookie and bearer native clients without provenance', async () => {
    await request(app(canonical)).post('/').set('Cookie', 'session=synthetic').expect(204);
    await request(app(canonical)).post('/').set('Authorization', 'Bearer synthetic').expect(204);
  });

  it('ignores forwarded authority and requires explicit protocol trust', async () => {
    await request(app())
      .post('/')
      .set('Host', 'pipelines.example')
      .set('Origin', origin)
      .set('X-Forwarded-Proto', 'https')
      .expect(403);
    await request(app({ trustProxyProto: true }))
      .post('/')
      .set('Host', 'pipelines.example')
      .set('Origin', origin)
      .set('X-Forwarded-Proto', 'https')
      .expect(204);
    await request(app())
      .post('/')
      .set('Host', 'pipelines.example')
      .set('Origin', 'http://foreign.example')
      .set('X-Forwarded-Host', 'foreign.example')
      .set('Forwarded', 'host=foreign.example;proto=http')
      .expect(403);
    await request(app())
      .post('/')
      .set('Host', 'pipelines.example')
      .set('Origin', 'http://pipelines.example')
      .expect(204);
  });

  it.each<[string, CsrfOptions, string | undefined]>([
    ['a proxy that sends no protocol', {}, undefined],
    ['a gateway that reports its own HTTP hop', { trustProxyProto: true }, 'http'],
  ])('uses the browser same-origin verdict behind %s', async (_name, options, forwarded) => {
    const send = (site: string | undefined, header: string, value: string) => {
      const req = request(app(options)).post('/').set('Host', 'pipelines.example');
      if (forwarded) req.set('X-Forwarded-Proto', forwarded);
      if (site) req.set('Sec-Fetch-Site', site);
      return req.set(header, value);
    };
    await send('same-origin', 'Origin', origin).expect(204);
    await send('same-origin', 'Referer', origin + '/pipeline').expect(204);
    for (const foreign of ['https://foreign.example', origin + ':8443', 'null']) {
      await send('same-origin', 'Origin', foreign).expect(403);
    }
    for (const site of [undefined, 'none', 'same-site', 'cross-site']) {
      await send(site, 'Origin', origin).expect(403);
    }
  });

  it('keeps a configured origin exact for same-origin browser requests', async () => {
    for (const value of ['http://pipelines.example', 'https://rebound.example']) {
      await request(app(canonical))
        .post('/')
        .set('Host', new URL(value).host)
        .set('Origin', value)
        .set('Sec-Fetch-Site', 'same-origin')
        .expect(403);
    }
  });

  it.each(['https,http', 'https, https', 'invalid'])(
    'rejects malformed trusted protocol %s',
    async (value) => {
      await request(app({ trustProxyProto: true }))
        .post('/')
        .set('Host', 'pipelines.example')
        .set('Origin', origin)
        .set('X-Forwarded-Proto', value)
        .expect(403);
    },
  );

  it.each(['Origin', 'Referer', 'Sec-Fetch-Site'])(
    'rejects duplicate raw %s headers',
    async (name) => {
      const server = app(canonical).listen(0);
      try {
        const value = name === 'Sec-Fetch-Site' ? 'same-origin' : origin;
        const status = await new Promise<number | undefined>((resolve, reject) => {
          const req = httpRequest(
            {
              port: (server.address() as AddressInfo).port,
              method: 'POST',
              headers: ['Host', 'pipelines.example', name, value, name, value],
            },
            (res) => {
              res.resume();
              resolve(res.statusCode);
            },
          );
          req.on('error', reject).end();
        });
        expect(status).toBe(403);
      } finally {
        await new Promise<void>((resolve) => server.close(() => resolve()));
      }
    },
  );
});

describe('origin configuration', () => {
  it.each([
    '',
    '*',
    'null',
    'ftp://pipelines.example',
    'https://*.example.com',
    'https://pipelines.example/path',
    'https://pipelines.example?x=1',
    'https://pipelines.example#fragment',
    'https://user:pass@pipelines.example',
    'https://pipelines.example/../',
  ])('rejects invalid public origin %s', (value) => {
    expect(() => normalizePublicOrigin(value)).toThrow('UI_PUBLIC_ORIGIN');
  });
  it('normalizes exact origins and supports absent configuration', () => {
    expect(normalizePublicOrigin(undefined)).toBeUndefined();
    expect(normalizePublicOrigin('https://pipelines.example:443/')).toBe(origin);
    const config = loadConfigs(['node', 'dist/server.js', '/tmp'], {});
    expect(config.server.trustProxyProto).toBe(false);
    expect(config.server.publicOrigin).toBeUndefined();
  });
});
