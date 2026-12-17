// Copyright 2019-2020 The Kubeflow Authors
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
import { vi, describe, it, expect, afterAll, afterEach, beforeEach } from 'vitest';
import express from 'express';

import requests from 'supertest';

import { UIServer } from './app.js';
import { loadConfigs } from './configs.js';
import { TEST_ONLY as K8S_TEST_EXPORT } from './k8s-helper.js';
import { createServer, IncomingHttpHeaders, Server } from 'http';
import { commonSetup } from './integration-tests/test-helper.js';

const mockedFetch = vi.fn();
vi.stubGlobal('fetch', mockedFetch);

// TODO: move sections of tests here to individual files in `frontend/server/integration-tests/`
// for better organization and shorter/more focused tests.

afterAll(() => {
  vi.unstubAllGlobals();
});

describe('UIServer apis', () => {
  let app: UIServer;
  const tagName = '1.0.0';
  const commitHash = 'abcdefg';
  const { argv } = commonSetup({ tagName, commitHash });

  async function waitForListening(server: Server): Promise<void> {
    if (server.listening) {
      return;
    }
    await new Promise<void>((resolve, reject) => {
      const onListening = (): void => {
        cleanup();
        resolve();
      };
      const onError = (err: Error): void => {
        cleanup();
        reject(err);
      };
      const cleanup = (): void => {
        server.off('listening', onListening);
        server.off('error', onError);
      };

      server.on('listening', onListening);
      server.on('error', onError);
    });
  }

  afterEach(async () => {
    if (app) {
      await app.close();
    }
  });

  it('allows restarting on the same port after close resolves', async () => {
    app = new UIServer(loadConfigs(argv, {}));

    const firstServer = app.start(0);
    await waitForListening(firstServer);
    const firstAddress = firstServer.address();
    if (!firstAddress || typeof firstAddress === 'string') {
      throw new Error('Expected first server to bind to a TCP port');
    }

    await app.close();

    const secondServer = app.start(firstAddress.port);
    await waitForListening(secondServer);
    const secondAddress = secondServer.address();
    if (!secondAddress || typeof secondAddress === 'string') {
      throw new Error('Expected second server to bind to a TCP port');
    }
    expect(secondAddress.port).toBe(firstAddress.port);
  });

  describe('/', () => {
    it('responds with unmodified index.html if it is not a kubeflow deployment', async () => {
      const expectedIndexHtml = `
<html>
<head>
  <script>
  window.KFP_FLAGS.DEPLOYMENT=null
  window.KFP_FLAGS.HIDE_SIDENAV=false
  </script>
  <script id="kubeflow-client-placeholder"></script>
</head>
</html>`;
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/')
        .expect('Content-Type', 'text/html; charset=utf-8')
        .expect(200, expectedIndexHtml);
    });

    it('responds with a modified index.html if it is a kubeflow deployment and sets HIDE_SIDENAV', async () => {
      const expectedIndexHtml = `
<html>
<head>
  <script>
  window.KFP_FLAGS.DEPLOYMENT="KUBEFLOW"
  window.KFP_FLAGS.HIDE_SIDENAV=true
  </script>
  <script id="kubeflow-client-placeholder" src="/dashboard_lib.bundle.js"></script>
</head>
</html>`;
      const configs = loadConfigs(argv, { DEPLOYMENT: 'kubeflow' });
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/')
        .expect('Content-Type', 'text/html; charset=utf-8')
        .expect(200, expectedIndexHtml);
    });

    it('responds with flag DEPLOYMENT=MARKETPLACE if it is a marketplace deployment', async () => {
      const expectedIndexHtml = `
<html>
<head>
  <script>
  window.KFP_FLAGS.DEPLOYMENT="MARKETPLACE"
  window.KFP_FLAGS.HIDE_SIDENAV=false
  </script>
  <script id="kubeflow-client-placeholder"></script>
</head>
</html>`;
      const configs = loadConfigs(argv, { DEPLOYMENT: 'marketplace' });
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/')
        .expect('Content-Type', 'text/html; charset=utf-8')
        .expect(200, expectedIndexHtml);
    });
  });

  it('responds with flag HIDE_SIDENAV=false even when DEPLOYMENT=KUBEFLOW', async () => {
    const expectedIndexHtml = `
<html>
<head>
  <script>
  window.KFP_FLAGS.DEPLOYMENT="KUBEFLOW"
  window.KFP_FLAGS.HIDE_SIDENAV=false
  </script>
  <script id="kubeflow-client-placeholder" src="/dashboard_lib.bundle.js"></script>
</head>
</html>`;
    const configs = loadConfigs(argv, { DEPLOYMENT: 'KUBEFLOW', HIDE_SIDENAV: 'false' });
    app = new UIServer(configs);

    const request = requests(app.app);
    await request
      .get('/')
      .expect('Content-Type', 'text/html; charset=utf-8')
      .expect(200, expectedIndexHtml);
  });

  describe('/apis/v1beta1/healthz', () => {
    it('responds with apiServerReady to be false if ml-pipeline api server is not ready.', async () => {
      (fetch as any).mockImplementationOnce((_url: string, _opt: any) => ({
        json: () => Promise.reject('Unknown error'),
      }));

      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);
      const res = await requests(app.app).get('/apis/v1beta1/healthz').expect(200);
      expect(res.body).toMatchObject({
        apiServerReady: false,
        frontendCommitHash: commitHash,
        frontendTagName: tagName,
      });
      expect(res.body).toHaveProperty('buildDate');
    });

    it('responds with both ui server and ml-pipeline api state if ml-pipeline api server is also ready.', async () => {
      (fetch as any).mockImplementationOnce((_url: string, _opt: any) => ({
        json: () =>
          Promise.resolve({
            commit_sha: 'commit_sha',
            tag_name: '1.0.0',
            multi_user: false,
          }),
      }));

      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);
      const res = await requests(app.app).get('/apis/v1beta1/healthz').expect(200);
      expect(res.body).toMatchObject({
        apiServerCommitHash: 'commit_sha',
        apiServerTagName: '1.0.0',
        apiServerMultiUser: false,
        multi_user: false,
        apiServerReady: true,
        frontendCommitHash: commitHash,
        frontendTagName: tagName,
      });
      expect(res.body).toHaveProperty('buildDate');
    });
  });

  describe('deprecated generic proxy routes', () => {
    beforeEach(() => {
      app = new UIServer(loadConfigs(argv, {}));
    });

    it('returns gone for the legacy v1 proxy endpoint', async () => {
      await requests(app.app)
        .get('/apis/v1beta1/_proxy/http%3A%2F%2Fviewer.test%2Fdata')
        .expect(410, 'The generic /_proxy/ endpoint is deprecated and no longer supported.');
    });

    it('returns gone for the legacy base-path proxy endpoint', async () => {
      await requests(app.app)
        .get('/pipeline/apis/v1beta1/_proxy/http%3A%2F%2Fviewer.test%2Fdata')
        .expect(410, 'The generic /_proxy/ endpoint is deprecated and no longer supported.');
    });
  });

  describe('metadata transfer proxy', () => {
    let upstream: Server;
    afterEach(async () => {
      if (upstream) await new Promise<void>((resolve) => upstream.close(() => resolve()));
    });

    it.each([
      ['', 'import'],
      ['/pipeline', 'import'],
      ['', 'export'],
      ['/pipeline', 'export'],
    ])(
      'preserves raw archive bytes and identity through %s transfer/%s',
      async (basePath, operation) => {
        // Exceed Express's usual 100 KiB JSON parser limit, and include an integer
        // that parsing and reserializing in JavaScript would round.
        const archive = '{"id":9007199254740993,"padding":"' + 'x'.repeat(256 * 1024) + '"}';
        const body = operation === 'import' ? archive : '{}';
        let receivedBody = '';
        let receivedURL: string | undefined;
        let receivedHeaders: IncomingHttpHeaders = {};
        upstream = createServer((req, res) => {
          receivedURL = req.url;
          receivedHeaders = req.headers;
          const chunks: Buffer[] = [];
          req.on('data', (chunk) => chunks.push(Buffer.from(chunk)));
          req.on('end', () => {
            receivedBody = Buffer.concat(chunks).toString('utf8');
            res.writeHead(200, {
              'Content-Type': 'application/json',
              'Content-Disposition': 'attachment; filename="kfp-transfer.json"',
              'Cache-Control': 'no-store',
            });
            res.end(archive);
          });
        }).listen(0);
        await waitForListening(upstream);
        const address = upstream.address();
        if (!address || typeof address === 'string')
          throw new Error('Expected upstream TCP address');
        app = new UIServer(
          loadConfigs(argv, {
            ML_PIPELINE_SERVICE_HOST: 'localhost',
            ML_PIPELINE_SERVICE_PORT: String(address.port),
          }),
        );
        const path = `/apis/v2beta1/transfer/${operation}?namespace=team&dry_run=true`;
        const response = await requests(app.app)
          .post(basePath + path)
          .set('Content-Type', 'application/json')
          .set('Kubeflow-Userid', 'test-user@example.org')
          .set('Authorization', 'Bearer test-token')
          .set('Cookie', 'authservice_session=test-session')
          .send(body)
          .expect(200);
        expect(receivedURL).toBe(path);
        expect(receivedBody).toBe(body);
        expect(receivedHeaders['kubeflow-userid']).toBe('test-user@example.org');
        expect(receivedHeaders.authorization).toBe('Bearer test-token');
        expect(receivedHeaders.cookie).toBe('authservice_session=test-session');
        expect(response.text).toBe(archive);
        expect(response.headers['content-disposition']).toBe(
          'attachment; filename="kfp-transfer.json"',
        );
        expect(response.headers['cache-control']).toBe('no-store');
      },
    );
  });

  describe('/system', () => {
    describe('/cluster-name', () => {
      it('responds with cluster name data from gke metadata', async () => {
        mockedFetch.mockImplementationOnce((url: string, _opts: any) =>
          url === 'http://metadata/computeMetadata/v1/instance/attributes/cluster-name'
            ? Promise.resolve({ ok: true, text: () => Promise.resolve('test-cluster') })
            : Promise.reject('Unexpected request'),
        );
        app = new UIServer(loadConfigs(argv, { DISABLE_GKE_METADATA: 'false' }));

        const request = requests(app.app);
        await request
          .get('/system/cluster-name')
          .expect('Content-Type', 'text/html; charset=utf-8')
          .expect(200, 'test-cluster');
      });
      it('responds with 500 status code if corresponding endpoint is not ok', async () => {
        mockedFetch.mockImplementationOnce((url: string, _opts: any) =>
          url === 'http://metadata/computeMetadata/v1/instance/attributes/cluster-name'
            ? Promise.resolve({ ok: false, text: () => Promise.resolve('404 not found') })
            : Promise.reject('Unexpected request'),
        );
        app = new UIServer(loadConfigs(argv, { DISABLE_GKE_METADATA: 'false' }));

        const request = requests(app.app);
        await request.get('/system/cluster-name').expect(500, 'Failed fetching GKE cluster name');
      });
      it('responds with endpoint disabled if DISABLE_GKE_METADATA env is true', async () => {
        const configs = loadConfigs(argv, { DISABLE_GKE_METADATA: 'true' });
        app = new UIServer(configs);

        const request = requests(app.app);
        await request
          .get('/system/cluster-name')
          .expect(500, 'GKE metadata endpoints are disabled.');
      });
    });

    describe('/project-id', () => {
      it('responds with project id data from gke metadata', async () => {
        mockedFetch.mockImplementationOnce((url: string, _opts: any) =>
          url === 'http://metadata/computeMetadata/v1/project/project-id'
            ? Promise.resolve({ ok: true, text: () => Promise.resolve('test-project') })
            : Promise.reject('Unexpected request'),
        );
        app = new UIServer(loadConfigs(argv, { DISABLE_GKE_METADATA: 'false' }));

        const request = requests(app.app);
        await request.get('/system/project-id').expect(200, 'test-project');
      });
      it('responds with 500 status code if metadata request is not ok', async () => {
        mockedFetch.mockImplementationOnce((url: string, _opts: any) =>
          url === 'http://metadata/computeMetadata/v1/project/project-id'
            ? Promise.resolve({ ok: false, text: () => Promise.resolve('404 not found') })
            : Promise.reject('Unexpected request'),
        );
        app = new UIServer(loadConfigs(argv, { DISABLE_GKE_METADATA: 'false' }));

        const request = requests(app.app);
        await request.get('/system/project-id').expect(500, 'Failed fetching GKE project id');
      });
      it('responds with endpoint disabled if DISABLE_GKE_METADATA env is true', async () => {
        app = new UIServer(loadConfigs(argv, { DISABLE_GKE_METADATA: 'true' }));

        const request = requests(app.app);
        await request.get('/system/project-id').expect(500, 'GKE metadata endpoints are disabled.');
      });
    });
  });

  describe('/k8s/pod', () => {
    let request: requests.SuperTest<requests.Test>;
    beforeEach(() => {
      app = new UIServer(loadConfigs(argv, {}));
      request = requests(app.app);
    });

    it('asks for podname if not provided', async () => {
      await request.get('/k8s/pod').expect(422, 'podname argument is required');
    });

    it('asks for podnamespace if not provided', async () => {
      await request
        .get('/k8s/pod?podname=test-pod')
        .expect(422, 'podnamespace argument is required');
    });

    it('responds with pod info in JSON', async () => {
      const readPodSpy = vi.spyOn(K8S_TEST_EXPORT.k8sV1Client, 'readNamespacedPod');
      readPodSpy.mockImplementation(() => Promise.resolve({ kind: 'Pod' } as any));
      await request
        .get('/k8s/pod?podname=test-pod&podnamespace=test-ns')
        .expect(200, '{"kind":"Pod"}');
      expect(readPodSpy).toHaveBeenCalledWith({ name: 'test-pod', namespace: 'test-ns' });
    });

    it('responds with error when failed to retrieve pod info', async () => {
      const readPodSpy = vi.spyOn(K8S_TEST_EXPORT.k8sV1Client, 'readNamespacedPod');
      readPodSpy.mockImplementation(() =>
        Promise.reject({
          body: {
            message: 'pod not found',
            code: 404,
          },
        } as any),
      );
      const spyError = vi.spyOn(console, 'error').mockImplementation(() => null);
      await request
        .get('/k8s/pod?podname=test-pod&podnamespace=test-ns')
        .expect(500, 'Could not get pod test-pod in namespace test-ns');
      expect(spyError).toHaveBeenCalledTimes(1);
    });

    it('responds with error when invalid resource name', async () => {
      const readPodSpy = vi.spyOn(K8S_TEST_EXPORT.k8sV1Client, 'readNamespacedPod');
      readPodSpy.mockImplementation(() =>
        Promise.reject({
          body: {
            message: 'pod not found',
            code: 404,
          },
        } as any),
      );
      const spyError = vi.spyOn(console, 'error').mockImplementation(() => null);
      await request
        .get(
          '/k8s/pod?podname=test-pod-name&podnamespace=test-namespace%7d%7dt93g1%3Cscript%3Ealert(1)%3C%2fscript%3Ej66h',
        )
        .expect(500, 'Invalid resource name');
      expect(spyError).toHaveBeenCalledTimes(1);
    });
  });

  describe('/k8s/pod with authorization enabled', () => {
    let authServer: Server;
    const authPort = 3002;

    beforeEach(async () => {
      authServer = await new Promise<Server>((resolve) => {
        const server = express()
          .post('/apis/v1beta1/auth', (_, res) => {
            res.status(401).send('Unauthorized');
          })
          .listen(authPort, () => resolve(server));
      });

      app = new UIServer(
        loadConfigs(argv, {
          ENABLE_AUTHZ: 'true',
          ML_PIPELINE_SERVICE_PORT: `${authPort}`,
          ML_PIPELINE_SERVICE_HOST: 'localhost',
        }),
      );
    });

    afterEach(async () => {
      if (authServer) {
        await new Promise<void>((resolve) => authServer.close(() => resolve()));
      }
    });

    it('responds with 403 when authorization is rejected', async () => {
      const authRequest = requests(app.app);
      await authRequest
        .get('/k8s/pod?podname=test-pod&podnamespace=test-ns')
        .expect(403, 'Access denied to namespace');
    });
  });

  describe('/k8s/pod/events', () => {
    let request: requests.SuperTest<requests.Test>;
    beforeEach(() => {
      app = new UIServer(loadConfigs(argv, {}));
      request = requests(app.app);
    });

    it('asks for podname if not provided', async () => {
      await request.get('/k8s/pod/events').expect(422, 'podname argument is required');
    });

    it('asks for podnamespace if not provided', async () => {
      await request
        .get('/k8s/pod/events?podname=test-pod')
        .expect(422, 'podnamespace argument is required');
    });

    it('responds with pod info in JSON', async () => {
      const listEventSpy = vi.spyOn(K8S_TEST_EXPORT.k8sV1Client, 'listNamespacedEvent');
      listEventSpy.mockImplementation(() => Promise.resolve({ kind: 'EventList' } as any));
      await request
        .get('/k8s/pod/events?podname=test-pod&podnamespace=test-ns')
        .expect(200, '{"kind":"EventList"}');
      expect(listEventSpy).toHaveBeenCalledWith({
        namespace: 'test-ns',
        fieldSelector:
          'involvedObject.namespace=test-ns,involvedObject.name=test-pod,involvedObject.kind=Pod',
      });
    });

    it('responds with error when failed to retrieve pod info', async () => {
      const listEventSpy = vi.spyOn(K8S_TEST_EXPORT.k8sV1Client, 'listNamespacedEvent');
      listEventSpy.mockImplementation(() =>
        Promise.reject({
          body: {
            message: 'no events',
            code: 404,
          },
        } as any),
      );
      const spyError = vi.spyOn(console, 'error').mockImplementation(() => null);
      await request
        .get('/k8s/pod/events?podname=test-pod&podnamespace=test-ns')
        .expect(500, 'Error when listing pod events for pod test-pod in namespace test-ns');
      expect(spyError).toHaveBeenCalledTimes(1);
    });

    it('responds with error when invalid resource name', async () => {
      const listEventSpy = vi.spyOn(K8S_TEST_EXPORT.k8sV1Client, 'listNamespacedEvent');
      listEventSpy.mockImplementation(() =>
        Promise.reject({
          body: {
            message: 'no events',
            code: 404,
          },
        } as any),
      );
      const spyError = vi.spyOn(console, 'error').mockImplementation(() => null);
      await request
        .get(
          '/k8s/pod/events?podname=test-pod-name&podnamespace=test-namespace%7d%7dt93g1%3Cscript%3Ealert(1)%3C%2fscript%3Ej66h',
        )
        .expect(500, 'Invalid resource name');
      expect(spyError).toHaveBeenCalledTimes(1);
    });
  });

  describe('/k8s/pod/events with authorization enabled', () => {
    let authServer: Server;
    const authPort = 3003;

    beforeEach(async () => {
      authServer = await new Promise<Server>((resolve) => {
        const server = express()
          .post('/apis/v1beta1/auth', (_, res) => {
            res.status(401).send('Unauthorized');
          })
          .listen(authPort, () => resolve(server));
      });

      app = new UIServer(
        loadConfigs(argv, {
          ENABLE_AUTHZ: 'true',
          ML_PIPELINE_SERVICE_PORT: `${authPort}`,
          ML_PIPELINE_SERVICE_HOST: 'localhost',
        }),
      );
    });

    afterEach(async () => {
      if (authServer) {
        await new Promise<void>((resolve) => authServer.close(() => resolve()));
      }
    });

    it('responds with 403 when authorization is rejected', async () => {
      const authRequest = requests(app.app);
      await authRequest
        .get('/k8s/pod/events?podname=test-pod&podnamespace=test-ns')
        .expect(403, 'Access denied to namespace');
    });
  });

  describe('/k8s/pod/logs', () => {
    let request: requests.SuperTest<requests.Test>;
    beforeEach(() => {
      app = new UIServer(loadConfigs(argv, {}));
      request = requests(app.app);
    });

    it('asks for podname if not provided', async () => {
      await request.get('/k8s/pod/logs').expect(400, 'podname argument is required');
    });
  });

  describe('/k8s/pod/logs read by the UI server', () => {
    let authServer: Server | undefined;

    afterEach(async () => {
      if (authServer) {
        const server = authServer;
        authServer = undefined;
        await new Promise<void>((resolve) => server.close(() => resolve()));
      }
    });

    describe.each(['', '/pipeline'])('with base path "%s"', (prefix) => {
      it('reads pod logs without a run id', async () => {
        const readPodLogSpy = vi
          .spyOn(K8S_TEST_EXPORT.k8sV1Client, 'readNamespacedPodLog')
          .mockResolvedValue('pod log line\n' as any);
        app = new UIServer(loadConfigs(argv, {}));

        const response = await requests(app.app)
          .get(`${prefix}/k8s/pod/logs?podname=test-pod&podnamespace=test-ns`)
          .expect(200, 'pod log line\n');

        expect(readPodLogSpy).toHaveBeenCalledWith({
          name: 'test-pod',
          namespace: 'test-ns',
          container: 'main',
        });
        expect(response.headers['content-type']).toBe('text/plain; charset=utf-8');
        expect(response.headers['content-disposition']).toBe('attachment');
        expect(response.headers['x-content-type-options']).toBe('nosniff');
      });

      it('rejects a denied namespace without reading logs', async () => {
        const readPodLogSpy = vi.spyOn(K8S_TEST_EXPORT.k8sV1Client, 'readNamespacedPodLog');
        authServer = express()
          .post('/apis/v1beta1/auth', (_, res) => {
            res.status(401).send('Unauthorized');
          })
          .listen(0);
        await waitForListening(authServer);
        const address = authServer.address();
        if (!address || typeof address === 'string') {
          throw new Error('Expected mock auth server to bind to a TCP port');
        }
        app = new UIServer(
          loadConfigs(argv, {
            ENABLE_AUTHZ: 'true',
            ML_PIPELINE_SERVICE_HOST: 'localhost',
            ML_PIPELINE_SERVICE_PORT: `${address.port}`,
          }),
        );

        await requests(app.app)
          .get(`${prefix}/k8s/pod/logs?podname=test-pod&podnamespace=test-ns`)
          .expect(403, 'Access denied to namespace');

        expect(readPodLogSpy).not.toHaveBeenCalled();
      });
    });
  });

  describe('/k8s/pod/logs streamed from the API server', () => {
    let kfpApiServer: Server;

    afterEach(async () => {
      if (kfpApiServer) {
        await new Promise<void>((resolve) => kfpApiServer.close(() => resolve()));
      }
    });

    describe.each(['', '/pipeline'])('with base path "%s"', (prefix) => {
      it('forces HTML log responses to download without MIME sniffing', async () => {
        kfpApiServer = express()
          .all('/*', (_, res) => {
            res
              .status(200)
              .type('text/html')
              .set('Content-Disposition', 'inline')
              .send('<script>window.top.pwned = true</script>');
          })
          .listen(0);
        await waitForListening(kfpApiServer);
        const address = kfpApiServer.address();
        if (!address || typeof address === 'string') {
          throw new Error('Expected mock API server to bind to a TCP port');
        }
        app = new UIServer(
          loadConfigs(argv, {
            ML_PIPELINE_SERVICE_HOST: 'localhost',
            ML_PIPELINE_SERVICE_PORT: `${address.port}`,
            STREAM_LOGS_FROM_SERVER_API: 'true',
          }),
        );

        const response = await requests(app.app)
          .get(`${prefix}/k8s/pod/logs?runid=test-run&podname=test-pod`)
          .expect(200);

        expect(response.headers['content-disposition']).toBe('attachment');
        expect(response.headers['x-content-type-options']).toBe('nosniff');
        expect(response.headers['content-type']).toBe('text/plain; charset=utf-8');
      });

      it.each([
        [
          'GET',
          'runid=test-run&podname=test-pod',
          200,
          '/apis/v1beta1/runs/test-run/nodes/test-pod/log',
        ],
        [
          'GET',
          'runid=test-run&podname=test-pod',
          404,
          '/apis/v1beta1/runs/test-run/nodes/test-pod/log',
        ],
        [
          'POST',
          'runid=run%3Fid&podname=pod%23name',
          200,
          '/apis/v1beta1/runs/run%3Fid/nodes/pod%23name/log',
        ],
        [
          'POST',
          'runid=r1%3AreportMetrics%3F&podname=pod',
          200,
          '/apis/v1beta1/runs/r1%3AreportMetrics%3F/nodes/pod/log',
        ],
      ])(
        'proxies %s %s as encoded log path segments and preserves identity and status %i',
        async (method, query, status, expectedPath) => {
          const upstreamRequests: Array<{
            method: string;
            path: string;
            user: string | string[] | undefined;
          }> = [];
          kfpApiServer = express()
            .all('/*', (req, res) => {
              upstreamRequests.push({
                method: req.method,
                path: req.originalUrl,
                user: req.headers['kubeflow-userid'],
              });
              res.status(status).type('text/html').send('upstream response');
            })
            .listen(0);
          await waitForListening(kfpApiServer);
          const address = kfpApiServer.address();
          if (!address || typeof address === 'string') {
            throw new Error('Expected mock API server to bind to a TCP port');
          }
          app = new UIServer(
            loadConfigs(argv, {
              ML_PIPELINE_SERVICE_HOST: 'localhost',
              ML_PIPELINE_SERVICE_PORT: `${address.port}`,
              STREAM_LOGS_FROM_SERVER_API: 'true',
            }),
          );
          const router = (app.app as any)._router || (app.app as any).router;
          expect(
            router.stack.filter((layer: any) =>
              [layer.route?.path].flat().includes('/k8s/pod/logs'),
            ),
          ).toHaveLength(1);

          const agent = requests(app.app);
          const response = await (method === 'GET' ? agent.get : agent.post)
            .call(agent, `${prefix}/k8s/pod/logs?${query}`)
            .set('kubeflow-userid', 'user@example.com')
            .expect(status);

          expect(upstreamRequests).toEqual([
            { method, path: expectedPath, user: 'user@example.com' },
          ]);
          expect(response.text).toBe('upstream response');
          expect(response.headers['content-type']).toBe('text/plain; charset=utf-8');
          expect(response.headers['content-disposition']).toBe('attachment');
          expect(response.headers['x-content-type-options']).toBe('nosniff');
        },
      );

      it.each([
        'podname=pod',
        'runid=run',
        'runid=&podname=pod',
        'runid=..&podname=pod',
        'runid=run&podname=.',
        'runid=a&runid=b&podname=pod',
        'runid=run%2Fid&podname=pod',
        'runid=run&podname=pod%2Fname',
      ])('rejects invalid proxy path parameters without proxying: %s', async (query) => {
        let upstreamRequests = 0;
        kfpApiServer = express()
          .all('/*', (_, res) => {
            upstreamRequests++;
            res.status(200).send('upstream response');
          })
          .listen(0);
        await waitForListening(kfpApiServer);
        const address = kfpApiServer.address();
        if (!address || typeof address === 'string') {
          throw new Error('Expected mock API server to bind to a TCP port');
        }
        app = new UIServer(
          loadConfigs(argv, {
            ML_PIPELINE_SERVICE_HOST: 'localhost',
            ML_PIPELINE_SERVICE_PORT: `${address.port}`,
            STREAM_LOGS_FROM_SERVER_API: 'true',
          }),
        );

        const response = await requests(app.app).get(`${prefix}/k8s/pod/logs?${query}`).expect(400);

        expect(response.headers['x-content-type-options']).toBe('nosniff');
        expect(upstreamRequests).toBe(0);
      });
    });

    it('hardens proxy errors produced before an upstream response exists', async () => {
      const unavailableServer = express().listen(0);
      await waitForListening(unavailableServer);
      const address = unavailableServer.address();
      if (!address || typeof address === 'string') {
        throw new Error('Expected temporary API server to bind to a TCP port');
      }
      await new Promise<void>((resolve) => unavailableServer.close(() => resolve()));
      app = new UIServer(
        loadConfigs(argv, {
          ML_PIPELINE_SERVICE_HOST: '127.0.0.1',
          ML_PIPELINE_SERVICE_PORT: `${address.port}`,
          STREAM_LOGS_FROM_SERVER_API: 'true',
        }),
      );

      const response = await requests(app.app).get('/k8s/pod/logs?runid=test-run&podname=test-pod');

      expect(response.status).toBeGreaterThanOrEqual(500);
      expect(response.headers['content-disposition']).toBe('attachment');
      expect(response.headers['x-content-type-options']).toBe('nosniff');
    });
  });

  describe('/k8s/pod/logs with authorization enabled', () => {
    let authServer: Server;
    const authPort = 3004;

    beforeEach(async () => {
      authServer = await new Promise<Server>((resolve) => {
        const server = express()
          .post('/apis/v1beta1/auth', (_, res) => {
            res.status(401).send('Unauthorized');
          })
          .listen(authPort, () => resolve(server));
      });

      app = new UIServer(
        loadConfigs(argv, {
          ENABLE_AUTHZ: 'true',
          ML_PIPELINE_SERVICE_PORT: `${authPort}`,
          ML_PIPELINE_SERVICE_HOST: 'localhost',
        }),
      );
    });

    afterEach(async () => {
      if (authServer) {
        await new Promise<void>((resolve) => authServer.close(() => resolve()));
      }
    });

    it('responds with 403 when authorization is rejected', async () => {
      const authRequest = requests(app.app);
      await authRequest
        .get('/k8s/pod/logs?podname=test-pod&podnamespace=test-ns')
        .expect(403, 'Access denied to namespace');
    });

    it('asks for podnamespace if not provided when authorization is enabled', async () => {
      const authRequest = requests(app.app);
      await authRequest
        .get('/k8s/pod/logs?podname=test-pod')
        .expect(422, 'podnamespace argument is required');
    });
  });

  describe('/apis/v1beta1/', () => {
    let request: requests.SuperTest<requests.Test>;
    let kfpApiServer: Server;
    let upstreamRequests: string[];

    beforeEach(() => {
      const kfpApiPort = 3001;
      upstreamRequests = [];
      kfpApiServer = express()
        .all('/*', (req, res) => {
          upstreamRequests.push(`${req.method} ${req.originalUrl}`);
          res.status(200).send('KFP API is working');
        })
        .listen(kfpApiPort);
      app = new UIServer(
        loadConfigs(argv, {
          ML_PIPELINE_SERVICE_PORT: `${kfpApiPort}`,
          ML_PIPELINE_SERVICE_HOST: 'localhost',
        }),
      );
      request = requests(app.app);
    });

    afterEach(async () => {
      if (kfpApiServer) {
        await new Promise<void>((resolve) => kfpApiServer.close(() => resolve()));
      }
    });

    it('rejects reportMetrics because it is not public kfp api', async () => {
      const runId = 'a-random-run-id';
      await request
        .post(`/apis/v1beta1/runs/${runId}:reportMetrics`)
        .expect('Content-Type', /^text\/plain\b/)
        .expect(403, 'This endpoint is for internal use only.');
    });

    it('rejects reportWorkflow because it is not public kfp api', async () => {
      const workflowId = 'a-random-workflow-id';
      await request
        .post(`/apis/v1beta1/workflows/${workflowId}`)
        .expect('Content-Type', /^text\/plain\b/)
        .expect(403, 'This endpoint is for internal use only.');
    });

    it('rejects reportScheduledWorkflow because it is not public kfp api', async () => {
      const swf = 'a-random-swf-id';
      await request
        .post(`/apis/v1beta1/scheduledworkflows/${swf}`)
        .expect('Content-Type', /^text\/plain\b/)
        .expect(403, 'This endpoint is for internal use only.');
    });

    it('does not reject similar apis', async () => {
      await request // use reportMetrics as runId to see if it can confuse route parsing
        .post(`/apis/v1beta1/runs/xxx-reportMetrics:archive`)
        .expect(200, 'KFP API is working');
    });

    it('proxies other run apis', async () => {
      await request
        .post(`/apis/v1beta1/runs/a-random-run-id:archive`)
        .expect(200, 'KFP API is working');
    });

    describe.each(['', '/pipeline'])('with base path "%s"', (prefix) => {
      it.each([
        '/apis/v1beta1/workflows?marker=private-query',
        '/apis/v2beta1/workflows?marker=private-query',
        '/apis/v1beta1/runs/a-random-run-id:reportMetrics',
        '/apis/v1beta1/runs/a-random-run-id:reportMetrics/',
        '/apis/v1beta1/workflows',
        '/apis/v1beta1/scheduledworkflows',
        '/apis/v2beta1/workflows',
        '/apis/v2beta1/scheduledworkflows',
        '/apis/v1beta1/workflows/a-random-workflow-id',
        '/apis/v1beta1/scheduledworkflows/a-random-swf-id',
        '/apis/v2beta1/workflows/a-random-workflow-id',
        '/apis/v2beta1/scheduledworkflows/a-random-swf-id',
      ])('rejects internal api %s without proxying', async (path) => {
        await request
          .post(`${prefix}${path}`)
          .expect('Content-Type', /^text\/plain\b/)
          .expect(403, 'This endpoint is for internal use only.');
        expect(upstreamRequests).toEqual([]);
      });

      it.each([
        '/apis/v1beta1/%77orkflows',
        '/apis/v2beta1/scheduled%77orkflows/a-random-swf-id',
        '/apis/v1beta1/runs/a-random-run-id%3AreportMetrics',
        '/apis/v1beta1/runs/a-random-run-id:reportMetric%73',
        '/apis/v1beta1/runs/a%2Fb:reportMetrics',
        '/apis/v1beta1/runs%2Fa-random-run-id:reportMetrics',
        '/apis/v1beta1/workflows%2Fa-random-workflow-id',
        '/apis/v1beta1/runs/x%0A:reportMetrics',
        '/apis/v1beta1/runs/x%0D:reportMetrics',
        '/apis/v1beta1/runs/x%E2%80%A8:reportMetrics',
      ])('rejects encoded internal api %s without proxying', async (path) => {
        await request
          .post(`${prefix}${path}`)
          .expect('Content-Type', /^text\/plain\b/)
          .expect(403, 'This endpoint is for internal use only.');
        expect(upstreamRequests).toEqual([]);
      });

      it.each([
        '/apis/v1beta1/runs/a%2F..%2Fworkflows',
        '/apis/v1beta1/runs/%2E%2E/workflows',
        '/apis/v1beta1/runs/%2E/a-random-run-id:archive',
        '/apis/v1beta1//workflows',
        '/apis/v1beta1/runs/%E0%A4%A',
      ])('rejects ambiguous api path %s without proxying', async (path) => {
        await request
          .post(`${prefix}${path}`)
          .expect('Content-Type', /^text\/plain\b/)
          .expect(400, 'Invalid API path.');
        expect(upstreamRequests).toEqual([]);
      });

      it.each([
        ['GET', '/apis/v1beta1/runs/a-random-run-id/nodes/step-reportmetrics/artifacts/a:read'],
        ['GET', '/apis/v1beta1/runs/a-random-run-id'],
        ['GET', '/apis/v1beta1/runs/a-random-run-id:reportMetrics'],
        ['GET', '/apis/v2beta1/runs/a%20run%20id'],
        ['GET', '/apis/v2beta1/experiments/team%2Fexperiment'],
        ['GET', '/apis/v2beta1/runs'],
        ['POST', '/apis/v2beta1/runs'],
        ['DELETE', '/apis/v2beta1/runs/a-random-run-id'],
        ['POST', '/apis/v1beta1/runs/xxx-reportMetrics:archive'],
        ['POST', '/apis/v1beta1/runs/a-random-run-id:archive'],
        ['POST', '/apis/v2beta1/runs/a-random-run-id:archive'],
      ])('proxies public api %s %s', async (method, path) => {
        const url = `${prefix}${path}`;
        const call =
          method === 'GET'
            ? request.get(url)
            : method === 'DELETE'
              ? request.delete(url)
              : request.post(url);
        await call.expect(200, 'KFP API is working');
        expect(upstreamRequests).toEqual([`${method} ${path}`]);
      });
    });
  });
});
