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
import requests from 'supertest';
import { describe, expect, it, vi } from 'vitest';
import { ErrorDetails } from '../utils.js';

let capturedPathRewrite: ((path: string, req: any) => string) | undefined;
vi.mock('http-proxy-middleware', async (importOriginal) => {
  const actual = await importOriginal<typeof import('http-proxy-middleware')>();
  return {
    ...actual,
    createProxyMiddleware: (options: any) => {
      capturedPathRewrite = options.pathRewrite;
      return (req: express.Request, res: express.Response) => {
        const rewritten = options.pathRewrite(req.url, req);
        res.status(200).type('text/plain').send(rewritten);
      };
    },
  };
});

import registerTensorboardProxy, {
  buildTensorboardProxyTarget,
  buildTensorboardProxyUpstreamPath,
  createTensorboardProxyPath,
  getTensorboardProxyBasePath,
  parseTensorboardProxyPayload,
  parseTensorboardProxyRequest,
} from './tensorboard-proxy.js';

const TENSORBOARD_PROXY_PREFIX = '/apps/tensorboard/proxy/';
const TENSORBOARD_PROXY_SIGNING_SECRET = 'tensorboard-proxy-test-secret';

describe('tensorboard-proxy', () => {
  it('creates scoped proxy paths that round-trip through the parser', () => {
    const proxyPath = createTensorboardProxyPath(
      'test-ns',
      'viewer-abcdefg',
      TENSORBOARD_PROXY_SIGNING_SECRET,
    );
    expect(proxyPath.startsWith('apps/tensorboard/proxy/')).toBe(true);

    const parsedRequest = parseTensorboardProxyRequest(TENSORBOARD_PROXY_PREFIX, `/${proxyPath}`);
    expect(parsedRequest).toBeDefined();
    expect(parsedRequest?.proxyPath).toBe('/');

    const parsedPayload = parseTensorboardProxyPayload(
      parsedRequest!.token,
      TENSORBOARD_PROXY_SIGNING_SECRET,
    );
    expect(parsedPayload).toEqual({
      namespace: 'test-ns',
      viewerName: 'viewer-abcdefg',
    });
  });

  it('normalizes custom cluster domains when building proxy targets', () => {
    expect(buildTensorboardProxyTarget('test-ns', 'viewer-abcdefg', 'cluster.test')).toBe(
      'http://viewer-abcdefg-service.test-ns.cluster.test:80',
    );
    expect(buildTensorboardProxyTarget('test-ns', 'viewer-abcdefg', '.svc.cluster.local')).toBe(
      'http://viewer-abcdefg-service.test-ns.svc.cluster.local:80',
    );
  });

  it('rewrites upstream TensorBoard paths without exposing the service host', () => {
    expect(buildTensorboardProxyUpstreamPath('viewer-abcdefg', '/', '')).toBe(
      '/tensorboard/viewer-abcdefg/',
    );
    expect(
      buildTensorboardProxyUpstreamPath('viewer-abcdefg', '/data/logdir', 'experiment=1'),
    ).toBe('/tensorboard/viewer-abcdefg/data/logdir?experiment=1');
  });

  it('extracts the scoped proxy base path from a referer', () => {
    const proxyPath = createTensorboardProxyPath(
      'test-ns',
      'viewer-abcdefg',
      TENSORBOARD_PROXY_SIGNING_SECRET,
    );
    expect(
      getTensorboardProxyBasePath(
        TENSORBOARD_PROXY_PREFIX,
        `http://kfp.example/pipeline/${proxyPath}data/logdir`,
      ),
    ).toBe(`/pipeline/${proxyPath.slice(0, -1)}`);
  });

  it('treats malformed percent-encoding as an invalid proxy token', () => {
    expect(
      parseTensorboardProxyPayload('%E0%A4%A', TENSORBOARD_PROXY_SIGNING_SECRET),
    ).toBeUndefined();
  });

  it('rejects non-base64url signatures without throwing', async () => {
    const encodedPayload = Buffer.from(
      JSON.stringify({ namespace: 'test-ns', viewerName: 'viewer-abcdefg' }),
    ).toString('base64url');
    const invalidSignature = encodeURIComponent('é'.repeat(43));
    const invalidToken = `${encodedPayload}.${invalidSignature}`;

    expect(
      parseTensorboardProxyPayload(invalidToken, TENSORBOARD_PROXY_SIGNING_SECRET),
    ).toBeUndefined();

    const app = express();
    const authorizeFn = vi.fn(async () => undefined);
    registerTensorboardProxy(
      app,
      '/pipeline',
      {
        clusterDomain: '.svc.cluster.local',
        proxySigningSecret: TENSORBOARD_PROXY_SIGNING_SECRET,
        tfImageName: 'tensorflow/tensorflow',
      },
      authorizeFn,
    );

    await requests(app)
      .get(`/apps/tensorboard/proxy/${invalidToken}/`)
      .expect(403, 'Invalid TensorBoard proxy target');
    expect(authorizeFn).not.toHaveBeenCalled();
  });

  it.each([42, 44, 64 * 1024])(
    'rejects a %i-character signature before allocating its buffer',
    (signatureLength) => {
      const encodedPayload = Buffer.from(
        JSON.stringify({ namespace: 'test-ns', viewerName: 'viewer-abcdefg' }),
      ).toString('base64url');
      const signature = 'a'.repeat(signatureLength);
      const bufferFromSpy = vi.spyOn(Buffer, 'from');

      try {
        expect(
          parseTensorboardProxyPayload(
            `${encodedPayload}.${signature}`,
            TENSORBOARD_PROXY_SIGNING_SECRET,
          ),
        ).toBeUndefined();
        expect(bufferFromSpy).not.toHaveBeenCalledWith(signature, 'ascii');
      } finally {
        bufferFromSpy.mockRestore();
      }
    },
  );

  it('rejects Unicode signatures that truncate to valid signature bytes', () => {
    const proxyPath = createTensorboardProxyPath(
      'test-ns',
      'viewer-abcdefg',
      TENSORBOARD_PROXY_SIGNING_SECRET,
    );
    const parsedRequest = parseTensorboardProxyRequest(TENSORBOARD_PROXY_PREFIX, `/${proxyPath}`);
    const [encodedPayload, signature] = parsedRequest!.token.split('.');
    const unicodeSignature = Array.from(signature, (character) =>
      String.fromCharCode(character.charCodeAt(0) + 256),
    ).join('');

    expect(
      parseTensorboardProxyPayload(
        `${encodedPayload}.${encodeURIComponent(unicodeSignature)}`,
        TENSORBOARD_PROXY_SIGNING_SECRET,
      ),
    ).toBeUndefined();
  });

  it('rejects invalid proxy tokens before proxying upstream traffic', async () => {
    const app = express();
    registerTensorboardProxy(
      app,
      '/pipeline',
      {
        clusterDomain: '.svc.cluster.local',
        proxySigningSecret: TENSORBOARD_PROXY_SIGNING_SECRET,
        tfImageName: 'tensorflow/tensorflow',
      },
      vi.fn(async () => undefined),
    );

    await requests(app).get('/apps/tensorboard/proxy/not-a-valid-token/').expect(403);
  });

  it('rejects proxy path traversal before authorizing the request', async () => {
    const app = express();
    const authorizeFn = vi.fn(async () => undefined);
    const proxyPath = createTensorboardProxyPath(
      'test-ns',
      'viewer-abcdefg',
      TENSORBOARD_PROXY_SIGNING_SECRET,
    );

    registerTensorboardProxy(
      app,
      '/pipeline',
      {
        clusterDomain: '.svc.cluster.local',
        proxySigningSecret: TENSORBOARD_PROXY_SIGNING_SECRET,
        tfImageName: 'tensorflow/tensorflow',
      },
      authorizeFn,
    );

    await requests(app)
      .get(`/${proxyPath}../data/plugin/scalars/scalars`)
      .expect(400, 'Invalid TensorBoard proxy path');

    expect(authorizeFn).not.toHaveBeenCalled();
  });

  it('does not rewrite normal UI navigations from a stale TensorBoard referer', async () => {
    const app = express();
    const authorizeFn = vi.fn(async () => undefined);
    const proxyPath = createTensorboardProxyPath(
      'test-ns',
      'viewer-abcdefg',
      TENSORBOARD_PROXY_SIGNING_SECRET,
    );

    registerTensorboardProxy(
      app,
      '/pipeline',
      {
        clusterDomain: '.svc.cluster.local',
        proxySigningSecret: TENSORBOARD_PROXY_SIGNING_SECRET,
        tfImageName: 'tensorflow/tensorflow',
      },
      authorizeFn,
    );

    app.get('/pipeline/', (_req, res) => {
      res.status(200).send('ui-root');
    });

    await requests(app)
      .get('/pipeline/')
      .set('Accept', 'text/html,application/xhtml+xml')
      .set('Referer', `http://127.0.0.1/pipeline/${proxyPath}`)
      .set('Sec-Fetch-Dest', 'document')
      .set('Sec-Fetch-Mode', 'navigate')
      .expect(200, 'ui-root');

    expect(authorizeFn).not.toHaveBeenCalled();
  });

  it('rewrites absolute TensorBoard subrequests using the referer-scoped token', async () => {
    const app = express();
    const authorizeFn = vi.fn(async (): Promise<ErrorDetails | undefined> => ({
      message: 'denied',
      additionalInfo: '',
    }));
    const proxyPath = createTensorboardProxyPath(
      'test-ns',
      'viewer-abcdefg',
      TENSORBOARD_PROXY_SIGNING_SECRET,
    );
    registerTensorboardProxy(
      app,
      '/pipeline',
      {
        clusterDomain: '.svc.cluster.local',
        proxySigningSecret: TENSORBOARD_PROXY_SIGNING_SECRET,
        tfImageName: 'tensorflow/tensorflow',
      },
      authorizeFn,
    );

    await requests(app)
      .get('/data/plugin/scalars/scalars')
      .set('Referer', `http://127.0.0.1/pipeline/${proxyPath}`)
      .expect(403, 'Access denied to namespace');

    expect(authorizeFn).toHaveBeenCalledWith(
      expect.objectContaining({
        namespace: 'test-ns',
      }),
      expect.objectContaining({
        url: expect.stringContaining('/pipeline/apps/tensorboard/proxy/'),
      }),
    );
  });

  it('preserves repeated and raw query parameters in proxy pathRewrite', async () => {
    const app = express();
    const authorizeFn = vi.fn(async (): Promise<ErrorDetails | undefined> => undefined);
    const proxyPath = createTensorboardProxyPath(
      'test-ns',
      'viewer-abcdefg',
      TENSORBOARD_PROXY_SIGNING_SECRET,
    );
    registerTensorboardProxy(
      app,
      '/pipeline',
      {
        clusterDomain: '.svc.cluster.local',
        proxySigningSecret: TENSORBOARD_PROXY_SIGNING_SECRET,
        tfImageName: 'tensorflow/tensorflow',
      },
      authorizeFn,
    );

    await requests(app)
      .get(`/pipeline/${proxyPath}data/plugin/scalars/scalars?tag=loss&tag=acc&run=train`)
      .expect(
        200,
        '/tensorboard/viewer-abcdefg/data/plugin/scalars/scalars?tag=loss&tag=acc&run=train',
      );

    await requests(app)
      .get(`/pipeline/${proxyPath}data/logdir`)
      .expect(200, '/tensorboard/viewer-abcdefg/data/logdir');

    expect(capturedPathRewrite).toBeDefined();
    expect(
      capturedPathRewrite!('/pipeline/foo?a=1?b=2', {
        tensorboardProxy: { proxyPath: '/foo', viewerName: 'viewer-abcdefg' },
      }),
    ).toBe('/tensorboard/viewer-abcdefg/foo?a=1%3Fb%3D2');
  });
});
