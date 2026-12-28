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
import { getPodInfoHandlers } from './handlers/pod-info.js';
import { TEST_ONLY as K8S_TEST_EXPORT } from './k8s-helper.js';
import { once } from 'node:events';
import { createServer, get, IncomingHttpHeaders, Server } from 'http';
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
  window.KFP_FLAGS.SHOW_GITHUB_STAR_PROMPT=true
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
  window.KFP_FLAGS.SHOW_GITHUB_STAR_PROMPT=true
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
  window.KFP_FLAGS.SHOW_GITHUB_STAR_PROMPT=true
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
  window.KFP_FLAGS.SHOW_GITHUB_STAR_PROMPT=true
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

  it('responds with flag SHOW_GITHUB_STAR_PROMPT=false when disabled', async () => {
    const expectedIndexHtml = `
<html>
<head>
  <script>
  window.KFP_FLAGS.DEPLOYMENT=null
  window.KFP_FLAGS.HIDE_SIDENAV=false
  window.KFP_FLAGS.SHOW_GITHUB_STAR_PROMPT=false
  </script>
  <script id="kubeflow-client-placeholder"></script>
</head>
</html>`;
    const configs = loadConfigs(argv, { SHOW_GITHUB_STAR_PROMPT: 'false' });
    app = new UIServer(configs);

    const request = requests(app.app);
    await request
      .get('/')
      .expect('Content-Type', 'text/html; charset=utf-8')
      .expect(200, expectedIndexHtml);
  });

  describe('/apis/v2/healthz', () => {
    it('responds with apiServerReady to be false if ml-pipeline api server is not ready.', async () => {
      (fetch as any).mockImplementationOnce((_url: string, _opt: any) => ({
        ok: true,
        json: () => Promise.reject('Unknown error'),
      }));

      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);
      const res = await requests(app.app).get('/apis/v2/healthz').expect(200);
      expect(res.body).toMatchObject({
        apiServerReady: false,
        frontendCommitHash: commitHash,
        frontendTagName: tagName,
      });
      expect(res.body).toHaveProperty('buildDate');
    });

    it('responds with both ui server and ml-pipeline api state if ml-pipeline api server is also ready.', async () => {
      (fetch as any).mockImplementationOnce((_url: string, _opt: any) => ({
        ok: true,
        json: () =>
          Promise.resolve({
            commit_sha: 'commit_sha',
            tag_name: '1.0.0',
            multi_user: false,
          }),
      }));

      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);
      const res = await requests(app.app).get('/apis/v2/healthz').expect(200);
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

  describe.each(['', '/pipeline'])('API compatibility under %s', (basePath) => {
    it.each(['v2', 'v2beta1'])('uses canonical health checks for %s', async (version) => {
      mockedFetch.mockResolvedValueOnce({
        ok: true,
        json: async () => ({ commit_sha: 'api-commit', tag_name: 'api-tag', multi_user: false }),
      });
      app = new UIServer(loadConfigs(argv, {}));
      const response = await requests(app.app)
        .get(`${basePath}/apis/${version}/healthz`)
        .expect(200);
      expect(response.body.apiServerReady).toBe(true);
      expect(mockedFetch.mock.calls.at(-1)?.[0]).toContain('/apis/v2/healthz');
      expect(response.headers.location).toBeUndefined();
    });

    it.each(['v2', 'v2beta1'])('does not mark a JSON 404 ready for %s', async (version) => {
      const json = vi.fn().mockResolvedValue({ code: 5, message: 'Not Found' });
      mockedFetch.mockResolvedValueOnce({ ok: false, status: 404, json });
      app = new UIServer(loadConfigs(argv, {}));
      const response = await requests(app.app)
        .get(`${basePath}/apis/${version}/healthz`)
        .expect(200);
      expect(response.body.apiServerReady).toBe(false);
      expect(json).not.toHaveBeenCalled();
    });

    it.each(['v2', 'v2beta1'])('keeps restricted routes blocked for %s', async (version) => {
      app = new UIServer(loadConfigs(argv, {}));
      for (const route of ['workflows', 'scheduledworkflows']) {
        await requests(app.app).post(`${basePath}/apis/${version}/${route}`).send({}).expect(403);
      }
      await requests(app.app).get(`${basePath}/apis/${version}/_proxy/anything`).expect(410);
    });

    it('does not accept lookalike version prefixes', async () => {
      app = new UIServer(loadConfigs(argv, {}));
      await requests(app.app).get(`${basePath}/apis/v2beta10/healthz`).expect(404);
    });
  });

  describe('deprecated generic proxy routes', () => {
    beforeEach(() => {
      app = new UIServer(loadConfigs(argv, {}));
    });

    it('returns gone for the retired generic proxy endpoint', async () => {
      await requests(app.app)
        .get('/apis/v2/_proxy/http%3A%2F%2Fviewer.test%2Fdata')
        .expect(410, 'The generic /_proxy/ endpoint is deprecated and no longer supported.');
    });

    it('returns gone for the legacy base-path proxy endpoint', async () => {
      await requests(app.app)
        .get('/pipeline/apis/v2/_proxy/http%3A%2F%2Fviewer.test%2Fdata')
        .expect(410, 'The generic /_proxy/ endpoint is deprecated and no longer supported.');
    });
  });

  describe('metadata transfer proxy', () => {
    let upstream: Server;
    afterEach(async () => {
      if (upstream) await new Promise<void>((resolve) => upstream.close(() => resolve()));
    });

    it.each(
      ['v2', 'v2beta1'].flatMap((version) => [
        ['', 'import', version],
        ['/pipeline', 'import', version],
        ['', 'export', version],
        ['/pipeline', 'export', version],
      ]),
    )(
      'preserves raw archive bytes and identity through %s transfer/%s (%s)',
      async (basePath, operation, version) => {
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
        const path = `/apis/v2/transfer/${operation}?namespace=team&dry_run=true`;
        const response = await requests(app.app)
          .post(basePath + path.replace('/apis/v2/', `/apis/${version}/`))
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
      await request
        .get('/k8s/pod')
        .expect('Content-Type', /^text\/plain\b/)
        .expect(422, 'podname argument is required');
    });

    it('rejects repeated podname query parameters with 400', async () => {
      await request
        .get('/k8s/pod?podname=a&podname=b&podnamespace=test-ns')
        .expect('Content-Type', /^text\/plain\b/)
        .expect(400, 'podname argument must be a single string');
    });

    it('asks for podnamespace if not provided', async () => {
      await request
        .get('/k8s/pod?podname=test-pod')
        .expect('Content-Type', /^text\/plain\b/)
        .expect(422, 'podnamespace argument is required');
    });

    it('rejects repeated podnamespace query parameters with 400', async () => {
      await request
        .get('/k8s/pod?podname=test-pod&podnamespace=a&podnamespace=b')
        .expect('Content-Type', /^text\/plain\b/)
        .expect(400, 'podnamespace argument must be a single string');
    });

    it('responds with pod info in JSON', async () => {
      const readPodSpy = vi.spyOn(K8S_TEST_EXPORT.k8sV1Client, 'readNamespacedPod');
      readPodSpy.mockImplementation(() => Promise.resolve({ kind: 'Pod' } as any));
      await request
        .get('/k8s/pod?podname=test-pod&podnamespace=test-ns')
        .expect('Content-Type', /^application\/json\b/)
        .expect(200, '{"kind":"Pod"}');
      expect(readPodSpy).toHaveBeenCalledWith({ name: 'test-pod', namespace: 'test-ns' });
    });

    it('does not double-decode URL-encoded podname or podnamespace', async () => {
      const readPodSpy = vi.spyOn(K8S_TEST_EXPORT.k8sV1Client, 'readNamespacedPod');
      readPodSpy.mockImplementation(() => Promise.resolve({ kind: 'Pod' } as any));
      await request
        .get('/k8s/pod?podname=test%252Dpod&podnamespace=test%252Dns')
        .expect('Content-Type', /^application\/json\b/)
        .expect(200, '{"kind":"Pod"}');
      expect(readPodSpy).toHaveBeenCalledWith({ name: 'test%2Dpod', namespace: 'test%2Dns' });
    });

    it('preserves literal percent signs in podname and podnamespace', async () => {
      const readPodSpy = vi.spyOn(K8S_TEST_EXPORT.k8sV1Client, 'readNamespacedPod');
      readPodSpy.mockImplementation(() => Promise.resolve({ kind: 'Pod' } as any));
      await request
        .get('/k8s/pod?podname=test%25pod&podnamespace=test%25ns')
        .expect('Content-Type', /^application\/json\b/)
        .expect(200, '{"kind":"Pod"}');
      expect(readPodSpy).toHaveBeenCalledWith({ name: 'test%pod', namespace: 'test%ns' });

      await request
        .get('/k8s/pod?podname=test%2&podnamespace=test%2')
        .expect('Content-Type', /^application\/json\b/)
        .expect(200, '{"kind":"Pod"}');
      expect(readPodSpy).toHaveBeenCalledWith({ name: 'test%2', namespace: 'test%2' });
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
        .expect('Content-Type', /^text\/plain\b/)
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
        .expect('Content-Type', /^text\/plain\b/)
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
          .get('/apis/v2/auth', (_, res) => {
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
        .expect('Content-Type', /^text\/plain\b/)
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
      await request
        .get('/k8s/pod/events')
        .expect('Content-Type', /^text\/plain\b/)
        .expect(422, 'podname argument is required');
    });

    it('rejects repeated podname query parameters with 400', async () => {
      await request
        .get('/k8s/pod/events?podname=a&podname=b&podnamespace=test-ns')
        .expect('Content-Type', /^text\/plain\b/)
        .expect(400, 'podname argument must be a single string');
    });

    it('asks for podnamespace if not provided', async () => {
      await request
        .get('/k8s/pod/events?podname=test-pod')
        .expect('Content-Type', /^text\/plain\b/)
        .expect(422, 'podnamespace argument is required');
    });

    it('rejects repeated podnamespace query parameters with 400', async () => {
      await request
        .get('/k8s/pod/events?podname=test-pod&podnamespace=a&podnamespace=b')
        .expect('Content-Type', /^text\/plain\b/)
        .expect(400, 'podnamespace argument must be a single string');
    });

    it('responds with pod info in JSON', async () => {
      const listEventSpy = vi.spyOn(K8S_TEST_EXPORT.k8sV1Client, 'listNamespacedEvent');
      listEventSpy.mockImplementation(() => Promise.resolve({ kind: 'EventList' } as any));
      await request
        .get('/k8s/pod/events?podname=test-pod&podnamespace=test-ns')
        .expect('Content-Type', /^application\/json\b/)
        .expect(200, '{"kind":"EventList"}');
      expect(listEventSpy).toHaveBeenCalledWith({
        namespace: 'test-ns',
        fieldSelector:
          'involvedObject.namespace=test-ns,involvedObject.name=test-pod,involvedObject.kind=Pod',
      });
    });

    it('does not double-decode URL-encoded podname or podnamespace', async () => {
      const listEventSpy = vi.spyOn(K8S_TEST_EXPORT.k8sV1Client, 'listNamespacedEvent');
      listEventSpy.mockImplementation(() => Promise.resolve({ kind: 'EventList' } as any));
      await request
        .get('/k8s/pod/events?podname=test%252Dpod&podnamespace=test%252Dns')
        .expect('Content-Type', /^application\/json\b/)
        .expect(200, '{"kind":"EventList"}');
      expect(listEventSpy).toHaveBeenCalledWith({
        namespace: 'test%2Dns',
        fieldSelector:
          'involvedObject.namespace=test%2Dns,involvedObject.name=test%2Dpod,involvedObject.kind=Pod',
      });
    });

    it('preserves literal percent signs in podname and podnamespace', async () => {
      const listEventSpy = vi.spyOn(K8S_TEST_EXPORT.k8sV1Client, 'listNamespacedEvent');
      listEventSpy.mockImplementation(() => Promise.resolve({ kind: 'EventList' } as any));
      await request
        .get('/k8s/pod/events?podname=test%25pod&podnamespace=test%25ns')
        .expect('Content-Type', /^application\/json\b/)
        .expect(200, '{"kind":"EventList"}');
      expect(listEventSpy).toHaveBeenCalledWith({
        namespace: 'test%ns',
        fieldSelector:
          'involvedObject.namespace=test%ns,involvedObject.name=test%pod,involvedObject.kind=Pod',
      });

      await request
        .get('/k8s/pod/events?podname=test%2&podnamespace=test%2')
        .expect('Content-Type', /^application\/json\b/)
        .expect(200, '{"kind":"EventList"}');
      expect(listEventSpy).toHaveBeenCalledWith({
        namespace: 'test%2',
        fieldSelector:
          'involvedObject.namespace=test%2,involvedObject.name=test%2,involvedObject.kind=Pod',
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
        .expect('Content-Type', /^text\/plain\b/)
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
        .expect('Content-Type', /^text\/plain\b/)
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
          .get('/apis/v2/auth', (_, res) => {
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
        .expect('Content-Type', /^text\/plain\b/)
        .expect(403, 'Access denied to namespace');
    });
  });

  describe('getPodInfoHandlers authorization namespace consistency', () => {
    it('passes the exact same once-decoded namespace to authorizeFn and getPod', async () => {
      const authorizedNamespaces: Array<string | undefined> = [];
      const { podInfoHandler } = getPodInfoHandlers(async (req) => {
        authorizedNamespaces.push(req.namespace);
        return undefined;
      });
      const testApp = express();
      testApp.get('/k8s/pod', podInfoHandler);

      const readPodSpy = vi.spyOn(K8S_TEST_EXPORT.k8sV1Client, 'readNamespacedPod');
      readPodSpy.mockImplementation(() => Promise.resolve({ kind: 'Pod' } as any));

      await requests(testApp)
        .get('/k8s/pod?podname=test%252Dpod&podnamespace=test%252Dns')
        .expect('Content-Type', /^application\/json\b/)
        .expect(200, '{"kind":"Pod"}');

      expect(authorizedNamespaces).toEqual(['test%2Dns']);
      expect(readPodSpy).toHaveBeenCalledWith({
        name: 'test%2Dpod',
        namespace: authorizedNamespaces[0],
      });
    });

    it('passes the exact same once-decoded namespace to authorizeFn and listPodEvents', async () => {
      const authorizedNamespaces: Array<string | undefined> = [];
      const { podEventsHandler } = getPodInfoHandlers(async (req) => {
        authorizedNamespaces.push(req.namespace);
        return undefined;
      });
      const testApp = express();
      testApp.get('/k8s/pod/events', podEventsHandler);

      const listEventSpy = vi.spyOn(K8S_TEST_EXPORT.k8sV1Client, 'listNamespacedEvent');
      listEventSpy.mockImplementation(() => Promise.resolve({ kind: 'EventList' } as any));

      await requests(testApp)
        .get('/k8s/pod/events?podname=test%252Dpod&podnamespace=test%252Dns')
        .expect('Content-Type', /^application\/json\b/)
        .expect(200, '{"kind":"EventList"}');

      expect(authorizedNamespaces).toEqual(['test%2Dns']);
      expect(listEventSpy).toHaveBeenCalledWith({
        namespace: authorizedNamespaces[0],
        fieldSelector:
          'involvedObject.namespace=test%2Dns,involvedObject.name=test%2Dpod,involvedObject.kind=Pod',
      });
    });
  });

  describe('/k8s/pod/logs', () => {
    let request: requests.SuperTest<requests.Test>;
    beforeEach(() => {
      app = new UIServer(loadConfigs(argv, {}));
      request = requests(app.app);
    });

    it('asks for podname if not provided', async () => {
      await request
        .get('/k8s/pod/logs')
        .expect('Cache-Control', 'private, no-store')
        .expect(400, 'podname argument is required');
    });
  });

  describe('/k8s/pod/logs streamed from the API server', () => {
    let kfpApiServer: Server;

    afterEach(async () => {
      if (kfpApiServer) {
        await new Promise<void>((resolve) => kfpApiServer.close(() => resolve()));
      }
    });

    async function openLogRequest() {
      kfpApiServer = createServer().listen(0);
      await waitForListening(kfpApiServer);
      const upstream = kfpApiServer.address();
      if (!upstream || typeof upstream === 'string') throw new Error('Expected API port');
      app = new UIServer(
        loadConfigs(argv, {
          ML_PIPELINE_SERVICE_HOST: '127.0.0.1',
          ML_PIPELINE_SERVICE_PORT: String(upstream.port),
          STREAM_LOGS_FROM_SERVER_API: 'true',
          ENABLE_AUTHZ: 'true',
        }),
      );
      const ui = app.start(0);
      await waitForListening(ui);
      const address = ui.address();
      if (!address || typeof address === 'string') throw new Error('Expected UI port');

      const request = once(kfpApiServer, 'request');
      const client = get(
        `http://127.0.0.1:${address.port}/pipeline/k8s/pod/logs?runid=run-a&podname=pod-a`,
      );
      return { client, request };
    }

    it.each(['before headers', 'after first bytes'])(
      'cancels the upstream log read on browser disconnect %s',
      async (phase) => {
        const { client, request } = await openLogRequest();
        // A client abort before headers emits ECONNRESET on the client socket.
        client.on('error', (error) => {
          expect(error).toMatchObject({ code: 'ECONNRESET' });
        });
        try {
          const [, upstreamResponse] = await request;
          const closed = once(upstreamResponse, 'close');
          if (phase === 'after first bytes') {
            const response = once(client, 'response');
            upstreamResponse.write('first line\n');
            const [downstream] = await response;
            const [chunk] = await once(downstream, 'data');
            expect(chunk.toString()).toBe('first line\n');
          }
          client.destroy();
          await closed;
          expect(upstreamResponse.writableEnded).toBe(false);
        } finally {
          client.destroy();
          kfpApiServer.closeAllConnections();
        }
      },
    );

    it('aborts the browser response when the API interrupts a log after the first bytes', async () => {
      const { client, request } = await openLogRequest();
      try {
        const [, upstreamResponse] = await request;
        const response = once(client, 'response');
        upstreamResponse.write('partial output');
        const [downstream] = await response;
        const [chunk] = await once(downstream, 'data');
        expect(chunk.toString()).toBe('partial output');
        const closed = new Promise<void>((resolve) => downstream.once('close', resolve));
        upstreamResponse.destroy();
        await closed;
        expect(downstream.complete).toBe(false);
      } finally {
        client.destroy();
        kfpApiServer.closeAllConnections();
      }
    });

    it('prevents caching of proxy validation errors', async () => {
      app = new UIServer(loadConfigs(argv, { STREAM_LOGS_FROM_SERVER_API: 'true' }));
      await requests(app.app)
        .get('/k8s/pod/logs?podname=pod')
        .expect('Cache-Control', 'private, no-store')
        .expect(400);
    });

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
        .get('/k8s/pod/logs?runid=test-run&podname=test-pod')
        .expect(200);

      expect(response.headers['content-disposition']).toBe('attachment');
      expect(response.headers['x-content-type-options']).toBe('nosniff');
      expect(response.headers['content-type']).toBe('text/plain; charset=utf-8');
    });

    it.each([200, 403, 404, 429, 504])(
      'proxies encoded v2 log paths and preserves identity and status %s',
      async (status) => {
        const upstreamRequests: Array<{ path: string; user: string | string[] | undefined }> = [];
        kfpApiServer = express()
          .all('/*', (req, res) => {
            upstreamRequests.push({ path: req.originalUrl, user: req.headers['kubeflow-userid'] });
            res.set('Cache-Control', 'public, max-age=86400');
            if (status === 404) res.set('X-KFP-Log-Source', 'unavailable');
            if (status === 429) res.set('Retry-After', '2');
            res.status(status).type('text/html').send('upstream response');
          })
          .listen(0);
        await waitForListening(kfpApiServer);
        const address = kfpApiServer.address();
        if (!address || typeof address === 'string') throw new Error('Expected TCP port');
        app = new UIServer(
          loadConfigs(argv, {
            ML_PIPELINE_SERVICE_HOST: 'localhost',
            ML_PIPELINE_SERVICE_PORT: `${address.port}`,
            STREAM_LOGS_FROM_SERVER_API: 'true',
          }),
        );
        const router = (app.app as any)._router || (app.app as any).router;
        expect(
          router.stack.filter(
            (layer: any) =>
              Array.isArray(layer.route?.path) && layer.route.path.includes('/k8s/pod/logs'),
          ),
        ).toHaveLength(1);
        const response = await requests(app.app)
          .get('/pipeline/k8s/pod/logs?runid=run%3Fid&podname=pod%23name')
          .set('kubeflow-userid', 'user@example.com')
          .expect(status);
        expect(upstreamRequests).toEqual([
          {
            path: '/apis/v2/runs/run%3Fid/nodes/pod%23name/log',
            user: 'user@example.com',
          },
        ]);
        expect(response.text).toBe('upstream response');
        expect(response.headers['retry-after']).toBe(status === 429 ? '2' : undefined);
        expect(response.headers['cache-control']).toBe('private, no-store');
        expect(response.headers['x-kfp-log-source']).toBe(
          status === 404 ? 'unavailable' : undefined,
        );
        expect(response.headers['content-type']).toBe('text/plain; charset=utf-8');
        expect(response.headers['content-disposition']).toBe('attachment');
        expect(response.headers['x-content-type-options']).toBe('nosniff');
      },
    );

    it.each([
      'podname=pod',
      'runid=run',
      'runid=..&podname=pod',
      'runid=a&runid=b&podname=pod',
      'runid=run%2Fid&podname=pod',
      'runid=run&podname=pod%2Fname',
    ])('rejects invalid proxy path parameters: %s', async (query) => {
      let upstreamRequests = 0;
      kfpApiServer = express()
        .all('/*', (_, res) => {
          upstreamRequests++;
          res.status(200).send('upstream response');
        })
        .listen(0);
      await waitForListening(kfpApiServer);
      const address = kfpApiServer.address();
      if (!address || typeof address === 'string') throw new Error('Expected TCP port');
      app = new UIServer(
        loadConfigs(argv, {
          ML_PIPELINE_SERVICE_HOST: 'localhost',
          ML_PIPELINE_SERVICE_PORT: `${address.port}`,
          STREAM_LOGS_FROM_SERVER_API: 'true',
        }),
      );
      const response = await requests(app.app).get(`/k8s/pod/logs?${query}`).expect(400);
      expect(response.headers['x-content-type-options']).toBe('nosniff');
      expect(upstreamRequests).toBe(0);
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
      expect(response.headers['cache-control']).toBe('private, no-store');
      expect(response.headers['content-disposition']).toBe('attachment');
      expect(response.headers['x-content-type-options']).toBe('nosniff');
    });
  });

  it.each([403, 404, 500])(
    'keeps context failure %s distinct from missing logs',
    async (status) => {
      app = new UIServer(loadConfigs(argv, { ENABLE_AUTHZ: 'true' }));
      mockedFetch.mockResolvedValue({ ok: false, status });
      const response = await requests(app.app)
        .get('/k8s/pod/logs?runid=run-a&podname=pod-a')
        .expect(status);
      expect(response.headers['x-kfp-log-source']).toBeUndefined();
      expect(response.headers['cache-control']).toBe('private, no-store');
    },
  );

  it('does not treat unconfigured imported storage as a missing live source', async () => {
    app = new UIServer(loadConfigs(argv, { ENABLE_AUTHZ: 'true', ARGO_ARCHIVE_LOGS: 'false' }));
    mockedFetch.mockResolvedValue(
      Response.json({
        runId: 'run-a',
        namespace: 'team-a',
        workflowName: 'workflow-a',
        archiveOnly: true,
      }),
    );
    const response = await requests(app.app)
      .get('/k8s/pod/logs?runid=run-a&podname=pod-a')
      .expect(403);
    expect(response.headers['x-kfp-log-source']).toBeUndefined();
  });

  it('marks only an authorized missing log source as unavailable', async () => {
    app = new UIServer(loadConfigs(argv, { ENABLE_AUTHZ: 'true', ARGO_ARCHIVE_LOGS: 'false' }));
    mockedFetch.mockResolvedValue(
      Response.json({
        runId: 'run-a',
        namespace: 'team-a',
        workflowName: 'workflow-a',
        archiveOnly: false,
      }),
    );
    const podRead = vi
      .spyOn(K8S_TEST_EXPORT.k8sV1Client, 'readNamespacedPod')
      .mockRejectedValue({ code: 404 });
    try {
      await requests(app.app)
        .get('/pipeline/k8s/pod/logs?runid=run-a&podname=pod-a')
        .expect(404)
        .expect('X-KFP-Log-Source', 'unavailable')
        .expect('Cache-Control', 'private, no-store');
    } finally {
      podRead.mockRestore();
    }
  });

  it.each([403, 404, 500])('restricts standalone run fallback after a pod %s', async (status) => {
    app = new UIServer(loadConfigs(argv, { ENABLE_AUTHZ: 'false', ARGO_ARCHIVE_LOGS: 'false' }));
    mockedFetch.mockResolvedValue(
      Response.json({
        runId: 'run-a',
        namespace: 'team-a',
        workflowName: 'workflow-a',
        archiveOnly: false,
      }),
    );
    const podRead = vi
      .spyOn(K8S_TEST_EXPORT.k8sV1Client, 'readNamespacedPodLog')
      .mockRejectedValue({
        code: status,
        body: { code: status, message: 'private provider details' },
      });
    const workflowRead = vi
      .spyOn(K8S_TEST_EXPORT.k8sV1CustomObjectClient, 'getNamespacedCustomObject')
      .mockRejectedValue({ code: 404 });
    try {
      const response = await requests(app.app)
        .get('/k8s/pod/logs?runid=run-a&podname=pod-a&podnamespace=team-a')
        .expect(status);
      expect(podRead).toHaveBeenCalledOnce();
      expect(workflowRead).toHaveBeenCalledTimes(status === 404 ? 1 : 0);
      expect(response.headers['x-kfp-log-source']).toBe(status === 404 ? 'unavailable' : undefined);
      expect(response.text).not.toContain('private provider details');
    } finally {
      podRead.mockRestore();
      workflowRead.mockRestore();
    }
  });

  it.each([false, true])(
    'preserves Retry-After on a busy log context (interrupted body: %s)',
    async (interrupted) => {
      app = new UIServer(
        loadConfigs(argv, {
          ENABLE_AUTHZ: 'true',
          STREAM_LOGS_FROM_SERVER_API: 'false',
          ML_PIPELINE_SERVICE_HOST: 'api.example',
          ML_PIPELINE_SERVICE_PORT: '8888',
        }),
      );
      const busy = new Response('busy', { status: 429, headers: { 'Retry-After': '25' } });
      if (interrupted) {
        if (!busy.body) throw new Error('Expected a response body');
        vi.spyOn(busy.body, 'cancel').mockRejectedValue(new TypeError('connection reset'));
      }
      mockedFetch.mockResolvedValue(busy);
      const response = await requests(app.app)
        .get('/k8s/pod/logs?runid=run-a&podname=pod-a')
        .expect(429);
      expect(response.headers['retry-after']).toBe('25');
      expect(response.headers['x-kfp-log-source']).toBeUndefined();
    },
  );

  it('authorizes the default multi-user log reader through the canonical log-context route', async () => {
    app = new UIServer(
      loadConfigs(argv, {
        ENABLE_AUTHZ: 'true',
        STREAM_LOGS_FROM_SERVER_API: 'false',
        ML_PIPELINE_SERVICE_HOST: 'api.example',
        ML_PIPELINE_SERVICE_PORT: '8888',
      }),
    );
    mockedFetch.mockClear();
    mockedFetch.mockResolvedValue({ ok: false, status: 403 });
    await requests(app.app)
      .get('/k8s/pod/logs?runid=run-a&podname=pod-a')
      .set('authorization', 'Bearer synthetic')
      .set('kubeflow-userid', 'alice')
      .expect(403);
    const call = mockedFetch.mock.calls.find(([url]) =>
      String(url).includes('archive_context=true'),
    );
    expect(call?.[0]).toBe(
      'http://api.example:8888/apis/v2/runs/run-a/nodes/pod-a/log?archive_context=true',
    );
    expect((call?.[1].headers as Headers).get('authorization')).toBe('Bearer synthetic');
    expect((call?.[1].headers as Headers).get('kubeflow-userid')).toBe('alice');
  });

  it.each(['true', 'false'])(
    'keeps imported requests on the context route without live Pod reads (auth=%s)',
    async (authEnabled) => {
      app = new UIServer(
        loadConfigs(argv, {
          ENABLE_AUTHZ: authEnabled,
          STREAM_LOGS_FROM_SERVER_API: 'false',
          ARGO_ARCHIVE_LOGS: 'true',
          ML_PIPELINE_SERVICE_HOST: 'api.example',
          ML_PIPELINE_SERVICE_PORT: '8888',
        }),
      );
      const podRead = vi.spyOn(K8S_TEST_EXPORT.k8sV1Client, 'readNamespacedPod');
      const logRead = vi.spyOn(K8S_TEST_EXPORT.k8sV1Client, 'readNamespacedPodLog');
      mockedFetch.mockClear();
      mockedFetch.mockResolvedValue({
        ok: true,
        headers: new Headers({ 'content-type': 'application/json' }),
        json: async () => ({
          runId: 'run-a',
          namespace: 'team-a',
          workflowName: 'workflow-a',
          archiveOnly: true,
          archiveKey: 'private-artifacts/team-b/workflow-a/2026/11/12/pod-a/main.log',
        }),
      });
      try {
        await requests(app.app)
          .get('/k8s/pod/logs?runid=run-a&podname=pod-a')
          .set('authorization', 'Bearer synthetic')
          .expect(403);
        const call = mockedFetch.mock.calls.find(([url]) =>
          String(url).includes('archive_context=true'),
        );
        expect(call?.[0]).toBe(
          'http://api.example:8888/apis/v2/runs/run-a/nodes/pod-a/log?archive_context=true',
        );
        expect((call?.[1].headers as Headers).get('authorization')).toBe('Bearer synthetic');
        expect(podRead).not.toHaveBeenCalled();
        expect(logRead).not.toHaveBeenCalled();
      } finally {
        podRead.mockRestore();
        logRead.mockRestore();
      }
    },
  );

  describe('/k8s/pod/logs with authorization enabled', () => {
    let apiServer: Server;
    const upstreamRequests: Array<{ path: string; user?: string; token?: string }> = [];
    let upstreamStatus = 200;

    beforeEach(async () => {
      upstreamRequests.length = 0;
      upstreamStatus = 200;
      apiServer = express()
        .all('/*', (req, res) => {
          upstreamRequests.push({
            path: req.originalUrl,
            user: req.get('kubeflow-userid'),
            token: req.get('authorization'),
          });
          res.status(upstreamStatus).send('run log response');
        })
        .listen(0);
      await waitForListening(apiServer);
      const address = apiServer.address();
      if (!address || typeof address === 'string') throw new Error('Expected TCP port');
      app = new UIServer(
        loadConfigs(argv, {
          ENABLE_AUTHZ: 'true',
          STREAM_LOGS_FROM_SERVER_API: 'true',
          ML_PIPELINE_SERVICE_PORT: `${address.port}`,
          ML_PIPELINE_SERVICE_HOST: 'localhost',
        }),
      );
    });

    afterEach(async () => {
      if (apiServer) {
        await new Promise<void>((resolve) => apiServer.close(() => resolve()));
      }
    });

    it.each([
      [200, '/k8s/pod/logs'],
      [403, '/k8s/pod/logs'],
      [500, '/k8s/pod/logs'],
      [200, '/pipeline/k8s/pod/logs'],
      [403, '/pipeline/k8s/pod/logs'],
      [500, '/pipeline/k8s/pod/logs'],
    ] as const)(
      'preserves API status %s through %s without a direct fallback',
      async (status, route) => {
        upstreamStatus = status;
        const response = await requests(app.app)
          .get(`${route}?runid=run-a&podname=pod-a&podnamespace=ignored`)
          .set('kubeflow-userid', 'tenant-a@example.com')
          .set('authorization', 'Bearer synthetic-test-token')
          .expect(status);
        expect(response.text).toBe('run log response');
        expect(upstreamRequests).toEqual([
          {
            path: '/apis/v2/runs/run-a/nodes/pod-a/log',
            user: 'tenant-a@example.com',
            token: 'Bearer synthetic-test-token',
          },
        ]);
      },
    );

    it.each(['podname=pod-a', 'runid=..&podname=pod-a', 'runid=a&runid=b&podname=pod-a'])(
      'rejects missing or ambiguous run identity before upstream access: %s',
      async (query) => {
        await requests(app.app).get(`/k8s/pod/logs?${query}`).expect(400);
        expect(upstreamRequests).toEqual([]);
      },
    );
  });

  describe('/apis/v2/', () => {
    let request: requests.SuperTest<requests.Test>;
    let kfpApiServer: Server;
    let upstreamRequests: string[];

    beforeEach(async () => {
      upstreamRequests = [];
      kfpApiServer = express()
        .all('/*', (req, res) => {
          upstreamRequests.push(`${req.method} ${req.originalUrl}`);
          res.status(200).send('KFP API is working');
        })
        .listen(0);
      await waitForListening(kfpApiServer);
      const address = kfpApiServer.address();
      if (!address || typeof address === 'string') throw new Error('Expected upstream TCP address');
      const kfpApiPort = address.port;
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

    it('rejects reportWorkflow because it is not public kfp api', async () => {
      const workflowId = 'a-random-workflow-id';
      await request
        .post(`/apis/v2/workflows/${workflowId}`)
        .expect('Content-Type', /^text\/plain\b/)
        .expect(403, 'This endpoint is for internal use only.');
    });

    it('rejects reportScheduledWorkflow because it is not public kfp api', async () => {
      const swf = 'a-random-swf-id';
      await request
        .post(`/apis/v2/scheduledworkflows/${swf}`)
        .expect('Content-Type', /^text\/plain\b/)
        .expect(403, 'This endpoint is for internal use only.');
    });

    it('does not reject similar apis', async () => {
      await request // use reportMetrics as runId to see if it can confuse route parsing
        .post(`/apis/v2/runs/xxx-reportMetrics:archive`)
        .expect(200, 'KFP API is working');
    });

    it('proxies other run apis', async () => {
      await request.post(`/apis/v2/runs/a-random-run-id:archive`).expect(200, 'KFP API is working');
    });

    describe.each(['', '/pipeline'])('with base path "%s"', (prefix) => {
      it.each([
        '/apis/v2/workflows',
        '/apis/v2/workflows/example?marker=private-query',
        '/apis/v2/scheduledworkflows',
        '/apis/v2/workflows/a-random-workflow-id',
        '/apis/v2/scheduledworkflows/a-random-swf-id',
        '/apis/v2beta1/workflows/a-random-workflow-id',
      ])('rejects internal api %s without proxying', async (path) => {
        await request
          .post(`${prefix}${path}`)
          .expect('Content-Type', /^text\/plain\b/)
          .expect(403, 'This endpoint is for internal use only.');
        expect(upstreamRequests).toEqual([]);
      });

      it.each([
        '/apis/v2/%77orkflows',
        '/apis/v2/scheduled%77orkflows/a-random-swf-id',
        '/apis/v2/workflows%2Fa-random-workflow-id',
        '/apis/v2beta1/%77orkflows',
      ])('rejects encoded internal api %s without proxying', async (path) => {
        await request
          .post(`${prefix}${path}`)
          .expect('Content-Type', /^text\/plain\b/)
          .expect(403, 'This endpoint is for internal use only.');
        expect(upstreamRequests).toEqual([]);
      });

      it.each([
        '/apis/v2/runs/a%2F..%2Fworkflows',
        '/apis/v2/runs/%2E%2E/workflows',
        '/apis/v2/runs/%2E/a-random-run-id:archive',
        '/apis/v2//workflows',
        '/apis/v2/runs/%E0%A4%A',
      ])('rejects ambiguous api path %s without proxying', async (path) => {
        await request
          .post(`${prefix}${path}`)
          .expect('Content-Type', /^text\/plain\b/)
          .expect(400, 'Invalid API path.');
        expect(upstreamRequests).toEqual([]);
      });

      it.each([
        ['GET', '/apis/v2/runs/a-random-run-id'],
        ['GET', '/apis/v2/runs/a%20run%20id'],
        ['GET', '/apis/v2/experiments/team%2Fexperiment'],
        ['GET', '/apis/v2/runs/a-random-run-id/nodes/node-id/artifacts/a:read'],
        ['GET', '/apis/v2/runs'],
        ['POST', '/apis/v2/runs'],
        ['DELETE', '/apis/v2/runs/a-random-run-id'],
        ['POST', '/apis/v2/runs/a-random-run-id:archive'],
        ['GET', '/apis/v2beta1/runs/a-random-run-id'],
      ])('proxies public api %s %s', async (method, path) => {
        const url = `${prefix}${path}`;
        const call =
          method === 'GET'
            ? request.get(url)
            : method === 'DELETE'
              ? request.delete(url)
              : request.post(url);
        await call.expect(200, 'KFP API is working');
        expect(upstreamRequests).toEqual([
          `${method} ${path.replace('/apis/v2beta1/', '/apis/v2/')}`,
        ]);
      });
    });
  });
});
