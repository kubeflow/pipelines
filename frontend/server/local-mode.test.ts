// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
import { afterEach, describe, expect, it, vi } from 'vitest';
import { CoreV1Api, CustomObjectsApi, KubeConfig } from '@kubernetes/client-node';
import { execFileSync } from 'child_process';
import * as fs from 'fs';
import * as os from 'os';
import * as path from 'path';
import requests from 'supertest';
import * as tar from 'tar-stream';
import * as zlib from 'zlib';

import { UIServer } from './app.js';
import { loadConfigs } from './configs.js';
import { getLauncherProviderInfo } from './helpers/launcher-config.js';
import { isLoopbackHost } from './helpers/loopback.js';
import { commonSetup } from './integration-tests/test-helper.js';
import { getK8sSecret } from './k8s-helper.js';

// Stands in for another process that changes the directory tree at the worst
// moment: right after a file:// artifact has passed its containment check, and
// before the handler uses what it opened.
const afterContainmentCheck = vi.hoisted(() => ({ run: undefined as (() => void) | undefined }));
vi.mock('./utils.js', async (importOriginal) => {
  const utils = await importOriginal<typeof import('./utils.js')>();
  return {
    ...utils,
    openFileWithinRoot: async (...args: Parameters<typeof utils.openFileWithinRoot>) => {
      const result = await utils.openFileWithinRoot(...args);
      const run = afterContainmentCheck.run;
      afterContainmentCheck.run = undefined;
      run?.();
      return result;
    },
  };
});

// A UI server as "kfp local ui" runs it: no cluster, no object store, artifacts in
// a directory.
describe('UI server without Kubernetes', () => {
  const { argv } = commonSetup();
  let app: UIServer | undefined;
  const scratch: string[] = [];
  const pipes: string[] = [];

  function temporaryDirectory(): string {
    const directory = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'kfp-local-ui-')));
    scratch.push(directory);
    return directory;
  }

  // A named pipe that nothing writes to: a plain open of it for reading waits for a writer.
  function namedPipe(file: string): string {
    execFileSync('mkfifo', [file]);
    pipes.push(file);
    return file;
  }

  // Puts a file whose name is the single byte 0x80, which is not UTF-8, beside the
  // file `sibling`. Where the filesystem refuses such a name, as that of macOS
  // does, directories are listed as they would be if the file were there.
  function fileWithUndecodableNameBeside(sibling: string): void {
    const name = Buffer.from([0x80]);
    try {
      fs.writeFileSync(Buffer.concat([Buffer.from(`${path.dirname(sibling)}/`), name]), 'bytes');
      return;
    } catch {
      // Fall through to the listing.
    }
    type Listing = (
      directory: fs.PathLike,
      options?: { encoding?: string; withFileTypes?: boolean },
    ) => Promise<Array<{ name: string | Buffer }>>;
    const readdir = fs.promises.readdir.bind(fs.promises) as Listing;
    const listing: Listing = async (directory, options) => {
      const entries = await readdir(directory, options);
      const file = options?.withFileTypes
        ? entries.find((entry) => String(entry.name) === path.basename(sibling))
        : undefined;
      if (file) {
        entries.push(
          Object.assign(Object.create(Object.getPrototypeOf(file)), file, {
            name: options?.encoding === 'buffer' ? name : name.toString(),
          }),
        );
      }
      return entries;
    };
    vi.spyOn(fs.promises, 'readdir').mockImplementation(listing as typeof fs.promises.readdir);
  }

  /**
   * An installation without a cluster, or one that serves local files, listens on
   * this machine only, as "kfp local ui" starts it. A test that names neither, or its
   * own listen address, is left as it is.
   */
  function onThisMachine(env: Record<string, string>): Record<string, string> {
    const local = 'ARTIFACTS_LOCAL_ROOT' in env || 'DISABLE_KUBERNETES' in env;
    return local ? { FRONTEND_SERVER_LISTEN_HOST: '127.0.0.1', ...env } : env;
  }

  function start(env: Record<string, string>): UIServer {
    app = new UIServer(loadConfigs(argv, onThisMachine(env)));
    return app;
  }

  function artifactUrl(file: string, extra = ''): string {
    // The UI sends an absolute path without its leading slash as the key.
    return `/artifacts/get?source=file&bucket=local&key=${encodeURIComponent(file.slice(1))}${extra}`;
  }

  // The response body as bytes; supertest decodes only the types it knows.
  function binary(request: requests.Test): requests.Test {
    return request.buffer(true).parse((response, callback) => {
      const chunks: Buffer[] = [];
      response.on('data', (chunk: Buffer) => chunks.push(chunk));
      response.on('end', () => callback(null, Buffer.concat(chunks)));
      response.on('error', (error: Error) => callback(error, undefined));
    });
  }

  function readTarGz(archive: Buffer): Promise<Record<string, string>> {
    const extract = tar.extract();
    const files: Record<string, string> = {};
    return new Promise((resolve, reject) => {
      extract.on('entry', (header, stream, next) => {
        const chunks: Buffer[] = [];
        stream.on('data', (chunk: Buffer) => chunks.push(chunk));
        stream.on('end', () => {
          files[header.name] = Buffer.concat(chunks).toString();
          next();
        });
        stream.on('error', reject);
      });
      extract.on('finish', () => resolve(files));
      extract.on('error', reject);
      extract.end(zlib.gunzipSync(archive));
    });
  }

  afterEach(async () => {
    afterContainmentCheck.run = undefined;
    for (const pipe of pipes.splice(0)) {
      try {
        // Lets go of a server that is still waiting to open the pipe.
        fs.closeSync(fs.openSync(pipe, fs.constants.O_WRONLY | fs.constants.O_NONBLOCK));
      } catch {
        // Nothing was waiting.
      }
    }
    await app?.close();
    app = undefined;
    for (const directory of scratch.splice(0)) {
      fs.rmSync(directory, { recursive: true, force: true });
    }
    vi.unstubAllGlobals();
    vi.unstubAllEnvs();
    vi.restoreAllMocks();
  });

  describe('file:// artifacts', () => {
    it('serves a file inside the configured root', async () => {
      const root = temporaryDirectory();
      const log = path.join(root, 'v2', 'artifacts', 'run', 'task', 'executor-logs');
      fs.mkdirSync(path.dirname(log), { recursive: true });
      fs.writeFileSync(log, 'step 1\nstep 2\n');

      const server = start({ ARTIFACTS_LOCAL_ROOT: root }).app;
      const response = await requests(server).get(artifactUrl(log));
      expect(response.status).toBe(200);
      expect(response.text).toBe('step 1\nstep 2\n');

      const peeked = await requests(server).get(artifactUrl(log, '&peek=6'));
      expect(peeked.status).toBe(200);
      expect(peeked.text).toBe('step 1');
    });

    it('lists a directory artifact instead of failing', async () => {
      const root = temporaryDirectory();
      const model = path.join(root, 'model');
      fs.mkdirSync(path.join(model, 'weights'), { recursive: true });
      fs.writeFileSync(path.join(model, 'config.json'), '{}');

      const response = await requests(start({ ARTIFACTS_LOCAL_ROOT: root }).app).get(
        artifactUrl(model),
      );
      expect(response.status).toBe(200);
      expect(response.text).toContain('This artifact is a directory');
      expect(response.text).toContain('config.json\nweights/\n');
    });

    it('downloads a directory artifact as an archive of its files', async () => {
      const root = temporaryDirectory();
      const outside = temporaryDirectory();
      fs.writeFileSync(path.join(outside, 'secret'), 'not an artifact');
      const model = path.join(root, 'model');
      fs.mkdirSync(path.join(model, 'weights'), { recursive: true });
      fs.writeFileSync(path.join(model, 'config.json'), '{"layers": 2}');
      fs.writeFileSync(path.join(model, 'weights', 'part-0'), 'weights');
      fs.writeFileSync(path.join(model, 'weights', 'empty'), '');
      // Links are left out: what they name need not be part of the artifact.
      fs.symlinkSync(path.join(outside, 'secret'), path.join(model, 'link'));
      fs.symlinkSync(outside, path.join(model, 'linked-directory'));

      const server = start({ ARTIFACTS_LOCAL_ROOT: root }).app;
      const response = await binary(requests(server).get(artifactUrl(model, '&download=true')));
      expect(response.status).toBe(200);
      expect(response.headers['content-type']).toBe('application/gzip');
      expect(response.headers['content-disposition']).toContain('filename="model.tar.gz"');
      expect(await readTarGz(response.body)).toEqual({
        'config.json': '{"layers": 2}',
        'weights/empty': '',
        'weights/part-0': 'weights',
      });

      // A preview of the same artifact is still its listing.
      const preview = await requests(server).get(artifactUrl(model));
      expect(preview.text).toContain('This artifact is a directory');
    });

    it('archives the directory that passed the containment check, whatever replaces it', async () => {
      const root = temporaryDirectory();
      const outside = temporaryDirectory();
      fs.writeFileSync(path.join(outside, 'secret'), 'not an artifact');
      const model = path.join(root, 'model');
      fs.mkdirSync(model);
      fs.writeFileSync(path.join(model, 'config.json'), '{}');
      afterContainmentCheck.run = () => {
        fs.renameSync(model, path.join(root, 'moved'));
        fs.symlinkSync(outside, model);
      };

      const response = await binary(
        requests(start({ ARTIFACTS_LOCAL_ROOT: root }).app).get(
          artifactUrl(model, '&download=true'),
        ),
      );
      expect(fs.readdirSync(model)).toEqual(['secret']);
      expect(response.status).toBe(200);
      expect(await readTarGz(response.body)).toEqual({ 'config.json': '{}' });
    });

    it('refuses to archive a directory that holds a file whose name is not UTF-8', async () => {
      const root = temporaryDirectory();
      const model = path.join(root, 'model');
      fs.mkdirSync(model);
      fs.writeFileSync(path.join(model, 'config.json'), '{}');
      fileWithUndecodableNameBeside(path.join(model, 'config.json'));

      const response = await requests(start({ ARTIFACTS_LOCAL_ROOT: root }).app).get(
        artifactUrl(model, '&download=true'),
      );
      expect(response.status).toBe(422);
      expect(response.text).toContain('is not valid UTF-8');
      expect(response.text).toContain(`${model}/\ufffd`);
    });

    it('breaks off an archive that cannot hold a file found after it has started', async () => {
      const root = temporaryDirectory();
      const model = path.join(root, 'model');
      fs.mkdirSync(path.join(model, 'weights'), { recursive: true });
      fs.writeFileSync(path.join(model, 'config.json'), '{}');
      fs.writeFileSync(path.join(model, 'weights', 'part-0'), 'weights');
      fileWithUndecodableNameBeside(path.join(model, 'weights', 'part-0'));

      // config.json is on its way by the time the subdirectory is listed.
      await expect(
        requests(start({ ARTIFACTS_LOCAL_ROOT: root }).app).get(
          artifactUrl(model, '&download=true'),
        ),
      ).rejects.toThrow(/aborted|socket hang up/);
    });

    it('answers a download of an empty directory artifact with 404', async () => {
      const root = temporaryDirectory();
      fs.mkdirSync(path.join(root, 'model'));
      const response = await requests(start({ ARTIFACTS_LOCAL_ROOT: root }).app).get(
        artifactUrl(path.join(root, 'model'), '&download=true'),
      );
      expect(response.status).toBe(404);
      expect(response.text).toContain('No objects found');
    });

    it('lists the directory that passed the containment check, whatever replaces it', async () => {
      const root = temporaryDirectory();
      const outside = temporaryDirectory();
      fs.writeFileSync(path.join(outside, 'name-outside-the-root'), 'not an artifact');
      const model = path.join(root, 'model');
      fs.mkdirSync(model);
      fs.writeFileSync(path.join(model, 'config.json'), '{}');
      // Once the check has passed, the directory's path leads out of the root.
      afterContainmentCheck.run = () => {
        fs.renameSync(model, path.join(root, 'moved'));
        fs.symlinkSync(outside, model);
      };

      const response = await requests(start({ ARTIFACTS_LOCAL_ROOT: root }).app).get(
        artifactUrl(model),
      );
      expect(fs.readdirSync(model)).toEqual(['name-outside-the-root']);
      expect(response.text).not.toContain('name-outside-the-root');
      expect(response.status).toBe(200);
      expect(response.text).toContain('config.json\n');
    });

    it('does not read outside the root, by path or through a link', async () => {
      const root = temporaryDirectory();
      const outside = temporaryDirectory();
      const secret = path.join(outside, 'secret');
      fs.writeFileSync(secret, 'not an artifact');
      fs.symlinkSync(secret, path.join(root, 'link'));
      fs.writeFileSync(path.join(root, 'inside'), 'artifact');

      const server = start({ ARTIFACTS_LOCAL_ROOT: root }).app;
      for (const target of [
        secret,
        path.join(root, 'link'),
        `${root}/../${path.basename(outside)}/secret`,
        '/etc/hosts',
        path.join(root, 'missing'),
      ]) {
        const response = await requests(server).get(artifactUrl(target));
        // The same answer whether the file is absent or merely off limits.
        expect(response.status, target).toBe(404);
        expect(response.text, target).not.toContain('not an artifact');
      }
      expect((await requests(server).get(artifactUrl(path.join(root, 'inside')))).text).toBe(
        'artifact',
      );
    });

    it('answers a named pipe as missing instead of waiting for a writer', async () => {
      const root = temporaryDirectory();
      const pipe = namedPipe(path.join(root, 'pipe'));

      const server = start({ ARTIFACTS_LOCAL_ROOT: root }).app;
      for (const extra of ['', '&download=true']) {
        const response = await requests(server).get(artifactUrl(pipe, extra));
        expect(response.status, extra).toBe(404);
      }
    });

    it('is off unless a root is configured', async () => {
      const root = temporaryDirectory();
      fs.writeFileSync(path.join(root, 'file'), 'artifact');
      const response = await requests(start({}).app).get(artifactUrl(path.join(root, 'file')));
      expect(response.status).toBe(404);
      expect(response.text).toContain('ARTIFACTS_LOCAL_ROOT');
    });

    it('rejects a relative root at startup', () => {
      expect(() => loadConfigs(argv, { ARTIFACTS_LOCAL_ROOT: 'artifacts' })).toThrow(
        /must be an absolute directory/,
      );
    });

    // The files are served to whoever can reach the server, without authentication.
    it('does not start where other machines could read the files', () => {
      const root = temporaryDirectory();
      for (const listenHost of [undefined, '0.0.0.0', '192.168.1.10']) {
        const env: Record<string, string> = { ARTIFACTS_LOCAL_ROOT: root };
        if (listenHost !== undefined) {
          env.FRONTEND_SERVER_LISTEN_HOST = listenHost;
        }
        expect(() => loadConfigs(argv, env), String(listenHost)).toThrow(
          /FRONTEND_SERVER_LISTEN_HOST=127\.0\.0\.1/,
        );
      }
      expect(() =>
        loadConfigs(argv, { ARTIFACTS_LOCAL_ROOT: root, FRONTEND_SERVER_LISTEN_HOST: 'localhost' }),
      ).not.toThrow();
    });
  });

  describe('content previews of file:// artifacts', () => {
    const content = '{"version":1,"kind":"dataset","columns":[],"rows":[]}';

    // The artifact as the API server has it registered.
    function register(artifact: { uri: string; metadata: Record<string, unknown> }): void {
      vi.stubGlobal(
        'fetch',
        vi.fn(
          async () =>
            new Response(
              JSON.stringify({ artifact_id: 'artifact-1', type: 'Dataset', ...artifact }),
            ),
        ),
      );
    }

    function preview(root: string) {
      return requests(start({ ARTIFACTS_LOCAL_ROOT: root }).app).get(
        '/artifacts/artifact-1/preview',
      );
    }

    it('reads the preview that the SDK writes beside a local artifact', async () => {
      const root = temporaryDirectory();
      const dataset = path.join(root, 'run', 'dataset');
      fs.mkdirSync(dataset, { recursive: true });
      fs.writeFileSync(`${dataset}.kfp-preview.json`, content);
      register({
        uri: `file://${dataset}`,
        metadata: { _kfp_preview: { version: 2, storage: 'sibling' } },
      });

      const response = await preview(root);
      expect(response.status).toBe(200);
      expect(response.headers['x-kfp-artifact-preview']).toBe('1');
      expect(response.text).toBe(content);
    });

    it('reads a preview stored inside a local artifact directory', async () => {
      const root = temporaryDirectory();
      const dataset = path.join(root, 'run', 'dataset');
      fs.mkdirSync(dataset, { recursive: true });
      fs.writeFileSync(path.join(dataset, '_kfp_preview.json'), content);
      register({
        // A directory's URI may end with a slash; the preview's path does not double it.
        uri: `file://${dataset}/`,
        metadata: { _kfp_preview: { version: 1, path: '_kfp_preview.json' } },
      });

      const response = await preview(root);
      expect(response.status).toBe(200);
      expect(response.text).toBe(content);
    });

    it('reads a preview under a directory with an asterisk in its name', async () => {
      const parent = temporaryDirectory();
      const root = path.join(parent, 'kfp*demo');
      const metadata = { _kfp_preview: { version: 2, storage: 'sibling' } };
      fs.mkdirSync(path.join(root, 'run', 'dataset'), { recursive: true });
      fs.writeFileSync(path.join(root, 'run', 'dataset.kfp-preview.json'), content);
      register({ uri: `file://${path.join(root, 'run', 'dataset')}`, metadata });

      const response = await preview(root);
      await app?.close();
      expect(response.status).toBe(200);
      expect(response.text).toBe(content);

      // The asterisk is a character of the name, not a pattern for other directories.
      fs.mkdirSync(path.join(parent, 'kfp-other-demo', 'dataset'), { recursive: true });
      fs.writeFileSync(path.join(parent, 'kfp-other-demo', 'dataset.kfp-preview.json'), content);
      register({ uri: `file://${path.join(parent, 'kfp-other-demo', 'dataset')}`, metadata });
      expect((await preview(root)).status).toBe(404);
    });

    it('reports a preview that is absent, or not inside the root, as missing', async () => {
      const root = temporaryDirectory();
      const outside = temporaryDirectory();
      const metadata = { _kfp_preview: { version: 2, storage: 'sibling' } };
      fs.writeFileSync(path.join(outside, 'dataset.kfp-preview.json'), '{"secret":true}');
      fs.mkdirSync(path.join(root, 'absent'));
      fs.mkdirSync(path.join(root, 'linked'));
      fs.symlinkSync(
        path.join(outside, 'dataset.kfp-preview.json'),
        path.join(root, 'linked.kfp-preview.json'),
      );
      fs.mkdirSync(path.join(root, 'directory.kfp-preview.json'));

      for (const artifact of [
        path.join(root, 'absent'),
        path.join(root, 'linked'),
        path.join(root, 'directory'),
        path.join(outside, 'dataset'),
      ]) {
        register({ uri: `file://${artifact}`, metadata });
        const response = await preview(root);
        await app?.close();
        expect(response.status, artifact).toBe(404);
        expect(response.text, artifact).toContain('The preview file is missing');
        expect(response.text, artifact).not.toContain('secret');
      }
    });

    it('reports a preview that is a named pipe as missing, without waiting for a writer', async () => {
      const root = temporaryDirectory();
      fs.mkdirSync(path.join(root, 'dataset'));
      namedPipe(path.join(root, 'dataset.kfp-preview.json'));
      register({
        uri: `file://${path.join(root, 'dataset')}`,
        metadata: { _kfp_preview: { version: 2, storage: 'sibling' } },
      });

      const response = await preview(root);
      expect(response.status).toBe(404);
      expect(response.text).toContain('The preview file is missing');
    });

    it('refuses a preview larger than the limit', async () => {
      const root = temporaryDirectory();
      fs.mkdirSync(path.join(root, 'dataset'));
      fs.writeFileSync(path.join(root, 'dataset.kfp-preview.json'), 'a'.repeat(64 * 1024 + 1));
      register({
        uri: `file://${path.join(root, 'dataset')}`,
        metadata: { _kfp_preview: { version: 2, storage: 'sibling' } },
      });

      const response = await preview(root);
      expect(response.status).toBe(413);
    });
  });

  describe('loopback listen host', () => {
    it('refuses requests addressed to another host name', async () => {
      const server = start({ FRONTEND_SERVER_LISTEN_HOST: '127.0.0.1' }).app;
      for (const host of ['localhost:3000', '127.0.0.1:3000', '[::1]:3000', 'LOCALHOST']) {
        const response = await requests(server).get('/').set('Host', host);
        expect(response.status, host).toBe(200);
      }
      for (const host of ['attacker.example', 'localhost.attacker.example:3000', '192.168.1.10']) {
        const response = await requests(server).get('/').set('Host', host);
        expect(response.status, host).toBe(403);
      }
    });

    it('refuses requests made by a page from another site', async () => {
      const server = start({ FRONTEND_SERVER_LISTEN_HOST: '127.0.0.1' }).app;
      const get = (origin?: string) => {
        const request = requests(server).get('/').set('Host', '127.0.0.1:3000');
        return origin === undefined ? request : request.set('Origin', origin);
      };
      // The UI's own pages, a navigation and a command-line client.
      for (const origin of [undefined, 'http://127.0.0.1:3000', 'HTTP://127.0.0.1:3000']) {
        expect((await get(origin)).status, String(origin)).toBe(200);
      }
      // A page elsewhere that addresses this machine from the user's browser.
      for (const origin of [
        'https://attacker.example',
        'http://localhost.attacker.example:3000',
        'http://192.168.1.10:3000',
        'null',
      ]) {
        expect((await get(origin)).status, origin).toBe(403);
      }
    });

    // A loopback name is not enough: a notebook server, a development server, or a
    // page of either that somebody got a script into, is on this machine too.
    it('refuses requests made by a page of another application on this machine', async () => {
      const server = start({ FRONTEND_SERVER_LISTEN_HOST: '127.0.0.1' }).app;
      for (const origin of [
        'http://localhost:8888',
        'http://127.0.0.1:8888',
        'http://localhost:3000',
        'http://[::1]:3000',
      ]) {
        const response = await requests(server)
          .get('/')
          .set('Host', '127.0.0.1:3000')
          .set('Origin', origin);
        expect(response.status, origin).toBe(403);
        expect(response.text).toContain('pages it serves itself');
      }
    });

    // It would hand the API server, which runs what it is sent as the local user
    // and has no authentication, to every machine that can reach this one.
    it('does not start an installation without a cluster where other machines reach it', () => {
      for (const listenHost of [undefined, '0.0.0.0']) {
        const env: Record<string, string> = { DISABLE_KUBERNETES: 'true' };
        if (listenHost !== undefined) {
          env.FRONTEND_SERVER_LISTEN_HOST = listenHost;
        }
        expect(() => loadConfigs(argv, env), String(listenHost)).toThrow(
          /FRONTEND_SERVER_LISTEN_HOST=127\.0\.0\.1/,
        );
      }
    });

    it('leaves a server that listens everywhere unrestricted', async () => {
      const response = await requests(start({}).app)
        .get('/')
        .set('Host', 'ml-pipeline-ui.kubeflow')
        .set('Origin', 'https://dashboard.example');
      expect(response.status).toBe(200);
    });

    it('recognizes loopback names', () => {
      for (const host of ['localhost', 'LocalHost.', '127.0.0.1', '127.8.9.10', '::1']) {
        expect(isLoopbackHost(host), host).toBe(true);
      }
      for (const host of [undefined, '', '0.0.0.0', '10.0.0.1', 'localhost.example', '::']) {
        expect(isLoopbackHost(host), String(host)).toBe(false);
      }
    });
  });

  // "kfp local ui" has no cluster. The user's shell may well have one selected, in a
  // kubeconfig: that cluster is not the installation's, and nothing is asked of it.
  describe('what needs a cluster', () => {
    // Every call the server makes to a cluster. One that is reached fails the test.
    function clusterCalls() {
      const reached = () => Promise.reject(new Error('the cluster was asked'));
      return [
        vi.spyOn(CoreV1Api.prototype, 'readNamespacedPod').mockImplementation(reached),
        vi.spyOn(CoreV1Api.prototype, 'readNamespacedPodLog').mockImplementation(reached),
        vi.spyOn(CoreV1Api.prototype, 'listNamespacedEvent').mockImplementation(reached),
        vi.spyOn(CoreV1Api.prototype, 'readNamespacedConfigMap').mockImplementation(reached),
        vi.spyOn(CoreV1Api.prototype, 'readNamespacedSecret').mockImplementation(reached),
        vi
          .spyOn(CustomObjectsApi.prototype, 'getNamespacedCustomObject')
          .mockImplementation(reached),
        vi
          .spyOn(CustomObjectsApi.prototype, 'createNamespacedCustomObject')
          .mockImplementation(reached),
        vi
          .spyOn(CustomObjectsApi.prototype, 'deleteNamespacedCustomObject')
          .mockImplementation(reached),
      ];
    }

    // A kubeconfig that selects a cluster, at an address where nothing listens.
    function kubeconfig(): string {
      const file = path.join(temporaryDirectory(), 'config');
      fs.writeFileSync(
        file,
        JSON.stringify({
          apiVersion: 'v1',
          kind: 'Config',
          'current-context': 'selected',
          clusters: [{ name: 'selected', cluster: { server: 'https://127.0.0.1:1' } }],
          users: [{ name: 'selected', user: { token: 'token' } }],
          contexts: [{ name: 'selected', context: { cluster: 'selected', user: 'selected' } }],
        }),
      );
      return file;
    }

    // The server as a new process with this environment loads it: a kubeconfig is
    // read when the server's modules are.
    async function startAfresh(env: Record<string, string>): Promise<UIServer> {
      for (const [name, value] of Object.entries(env)) {
        vi.stubEnv(name, value);
      }
      vi.resetModules();
      const server = await import('./app.js');
      const configs = await import('./configs.js');
      app = new server.UIServer(configs.loadConfigs(argv, onThisMachine(env))) as UIServer;
      return app;
    }

    const logdir = encodeURIComponent('gs://bucket/logs');
    const routes: Array<['get' | 'post' | 'delete', string]> = [
      ['get', '/k8s/pod?podname=pod&podnamespace=kubeflow'],
      ['get', '/k8s/pod/events?podname=pod&podnamespace=kubeflow'],
      ['get', '/k8s/pod/logs?podname=pod&runid=run&podnamespace=kubeflow'],
      ['get', `/apps/tensorboard?logdir=${logdir}&namespace=kubeflow`],
      ['post', `/apps/tensorboard?logdir=${logdir}&namespace=kubeflow&tfversion=2.16.1`],
      ['delete', `/apps/tensorboard?logdir=${logdir}&namespace=kubeflow`],
      ['get', '/apps/tensorboard/proxy/token/'],
      ['get', '/pipeline/k8s/pod?podname=pod&podnamespace=kubeflow'],
    ];

    it('reads no kubeconfig, and starts with one that names a missing file', async () => {
      const read = vi.spyOn(KubeConfig.prototype, 'loadFromDefault');
      vi.stubEnv('KUBECONFIG', path.join(temporaryDirectory(), 'missing', 'config'));

      const server = await startAfresh({ DISABLE_KUBERNETES: 'true' });

      expect(read).not.toHaveBeenCalled();
      const response = await requests(server.app).get('/apis/v2/healthz');
      expect(response.status).toBe(200);
    });

    it('answers that pods and TensorBoard need a cluster, without asking one', async () => {
      vi.stubEnv('KUBECONFIG', kubeconfig());
      const calls = clusterCalls();
      const server = await startAfresh({ DISABLE_KUBERNETES: 'true', BASEPATH: '/pipeline' });

      for (const [method, route] of routes) {
        const response = await requests(server.app)[method](route);
        expect(response.status, `${method} ${route}: ${response.text}`).toBe(501);
        expect(response.text, `${method} ${route}`).toMatch(
          /needs? a Kubernetes cluster, and this server runs without one/,
        );
      }
      for (const call of calls) {
        expect(call).not.toHaveBeenCalled();
      }
    });

    it('reaches no cluster from anywhere else in the server either', async () => {
      vi.stubEnv('KUBECONFIG', kubeconfig());
      const calls = clusterCalls();
      start({ DISABLE_KUBERNETES: 'true' });

      await expect(
        getK8sSecret('mlpipeline-minio-artifact', 'accesskey', 'kubeflow'),
      ).rejects.toThrow(/needs a Kubernetes cluster, and this server runs without one/);
      for (const call of calls) {
        expect(call).not.toHaveBeenCalled();
      }
    });

    // Without a cluster there is no kfp-launcher ConfigMap to say where the
    // credentials of an object store are. They are the server's own, as they are in
    // a cluster that has no such ConfigMap: an S3 or GCS artifact was answered with
    // "Could not get configMap kfp-launcher in namespace kubeflow" instead.
    it('reads an object store with its own credentials, not with those of a ConfigMap', async () => {
      vi.stubEnv('KUBECONFIG', kubeconfig());
      const calls = clusterCalls();
      start({ DISABLE_KUBERNETES: 'true' });

      for (const source of ['s3', 'gcs', 'minio'] as const) {
        await expect(
          getLauncherProviderInfo({ source, bucket: 'bucket', key: 'v2/model' }, 'kubeflow'),
          source,
        ).resolves.toBeUndefined();
      }
      for (const call of calls) {
        expect(call).not.toHaveBeenCalled();
      }
    });

    it('still reads the kubeconfig of a server for a cluster as it starts', async () => {
      const read = vi.spyOn(KubeConfig.prototype, 'loadFromDefault');
      vi.stubEnv('KUBECONFIG', kubeconfig());
      const calls = clusterCalls();

      const server = await startAfresh({});

      expect(read).toHaveBeenCalledTimes(1);
      vi.spyOn(console, 'error').mockImplementation(() => undefined);
      const response = await requests(server.app).get('/k8s/pod?podname=pod&podnamespace=kubeflow');
      expect(response.status).toBe(500);
      expect(response.text).toBe('Could not get pod pod in namespace kubeflow');
      expect(calls[0]).toHaveBeenCalledWith({ name: 'pod', namespace: 'kubeflow' });

      // And does not start with a kubeconfig that cannot be read.
      vi.stubEnv('KUBECONFIG', path.join(temporaryDirectory(), 'missing', 'config'));
      await expect(startAfresh({})).rejects.toThrow(/ENOENT/);
    });
  });

  it('passes the API server capabilities through healthz', async () => {
    const capabilities = {
      recurring_runs: {
        supported: false,
        reason: 'The scheduled-workflow controller is not enabled.',
      },
    };
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({
        ok: true,
        json: async () => ({
          commit_sha: 'abc',
          tag_name: '1.0.0',
          multi_user: false,
          capabilities,
        }),
      })),
    );
    const response = await requests(start({}).app).get('/apis/v2/healthz');
    expect(response.status).toBe(200);
    expect(response.body.capabilities).toEqual(capabilities);
    expect(response.body.apiServerReady).toBe(true);
  });
});
