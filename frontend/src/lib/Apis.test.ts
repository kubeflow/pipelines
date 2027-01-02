// Copyright 2018 The Kubeflow Authors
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

import { Apis, RateLimitError } from './Apis';
import { StorageService } from './StoragePath';

const fetchSpy = (response: string) => {
  const spy = vi.fn(() =>
    Promise.resolve({
      ok: true,
      text: () => response,
    }),
  );
  window.fetch = spy;
  return spy;
};

const failedFetchSpy = (response: string) => {
  const spy = vi.fn(() =>
    Promise.resolve({
      ok: false,
      text: () => response,
    }),
  );
  window.fetch = spy;
  return spy;
};

describe('Apis', () => {
  it('hosts a singleton experimentServiceApi', () => {
    expect(Apis.experimentServiceApiV2).toBe(Apis.experimentServiceApiV2);
  });

  it('hosts a singleton recurringRunServiceApi', () => {
    expect(Apis.recurringRunServiceApi).toBe(Apis.recurringRunServiceApi);
  });

  it('hosts a singleton pipelineServiceApi', () => {
    expect(Apis.pipelineServiceApiV2).toBe(Apis.pipelineServiceApiV2);
  });

  it('hosts a singleton runServiceApi', () => {
    expect(Apis.runServiceApiV2).toBe(Apis.runServiceApiV2);
  });

  it('has no KFP v1 clients', () => {
    for (const key of [
      'experimentServiceApi',
      'pipelineServiceApi',
      'runServiceApi',
      'jobServiceApi',
    ]) {
      expect(key in Apis).toBe(false);
    }
  });

  it('getPodLogs', async () => {
    const spy = fetchSpy('http://some/address');
    expect(await Apis.getPodLogs('a-run-id', 'some-pod-name', 'ns', '')).toEqual(
      'http://some/address',
    );
    expect(spy).toHaveBeenCalledWith(
      'k8s/pod/logs?podname=some-pod-name&runid=a-run-id&podnamespace=ns',
      {
        credentials: 'same-origin',
        cache: 'no-store',
        redirect: 'error',
      },
    );
  });

  it.each(['pod', 'artifact'])(
    'preserves Retry-After when the %s 429 response body is interrupted',
    async (source) => {
      const response = new Response(null, { status: 429, headers: { 'Retry-After': '120' } });
      vi.spyOn(response, 'text').mockRejectedValue(new TypeError('interrupted'));
      window.fetch = vi.fn().mockResolvedValue(response);
      const now = vi.spyOn(Date, 'now').mockReturnValueOnce(1000);
      const result =
        source === 'pod'
          ? Apis.getPodLogs('run', 'pod', 'ns', '')
          : Apis.readFile({ path: { source: StorageService.GCS, key: 'logs', bucket: 'bucket' } });
      await expect(result).rejects.toBeInstanceOf(RateLimitError);
      await expect(result).rejects.toMatchObject({ retryAt: 121_000 });
      now.mockRestore();
    },
  );

  it('getPodLogs in a specific namespace', async () => {
    const spy = fetchSpy('http://some/address');
    expect(await Apis.getPodLogs('a-run-id', 'some-pod-name', 'some-namespace-name', '')).toEqual(
      'http://some/address',
    );
    expect(spy).toHaveBeenCalledWith(
      'k8s/pod/logs?podname=some-pod-name&runid=a-run-id&podnamespace=some-namespace-name',
      {
        credentials: 'same-origin',
        cache: 'no-store',
        redirect: 'error',
      },
    );
  });

  it('getPodLogs with createdat specified', async () => {
    const spy = fetchSpy('http://some/address');
    expect(await Apis.getPodLogs('a-run-id', 'some-pod-name', 'ns', '2024-08-13')).toEqual(
      'http://some/address',
    );
    expect(spy).toHaveBeenCalledWith(
      'k8s/pod/logs?podname=some-pod-name&runid=a-run-id&podnamespace=ns&createdat=2024-08-13',
      {
        credentials: 'same-origin',
        cache: 'no-store',
        redirect: 'error',
      },
    );
  });

  it('propagates a rejected fetch without trying another log source', async () => {
    const failure = new TypeError('Failed to fetch');
    const fetch = vi.spyOn(window, 'fetch').mockRejectedValue(failure);
    await expect(Apis.getPodLogs('a-run-id', 'some-pod-name', 'ns', '')).rejects.toBe(failure);
    expect(fetch).toHaveBeenCalledExactlyOnceWith(
      expect.any(String),
      expect.objectContaining({ redirect: 'error' }),
    );
  });

  it('getPodLogs error', async () => {
    vi.spyOn(console, 'error').mockImplementation(() => null);
    window.fetch = vi.fn(() =>
      Promise.resolve({
        ok: false,
        text: () => 'bad response',
      }),
    );
    await expect(Apis.getPodLogs('a-run-id', 'some-pod-name', 'ns')).rejects.toThrowError(
      'bad response',
    );
    await expect(
      Apis.getPodLogs('a-run-id', 'some-pod-name', 'some-namespace-name'),
    ).rejects.toThrowError('bad response');
  });

  it('getBuildInfo returns build information', async () => {
    const expectedBuildInfo = {
      apiServerCommitHash: 'd3c4add0a95e930c70a330466d0923827784eb9a',
      apiServerReady: true,
      buildDate: 'Wed Jan 9 19:40:24 UTC 2019',
      frontendCommitHash: '8efb2fcff9f666ba5b101647e909dc9c6889cecb',
    };
    const spy = fetchSpy(JSON.stringify(expectedBuildInfo));
    const actualBuildInfo = await Apis.getBuildInfo();
    expect(spy).toHaveBeenCalledWith('apis/v2/healthz', { credentials: 'same-origin' });
    expect(actualBuildInfo).toEqual(expectedBuildInfo);
  });

  it('isJupyterHubAvailable returns true if the response for the /hub/ url was ok', async () => {
    const spy = fetchSpy('{}');
    const isJupyterHubAvailable = await Apis.isJupyterHubAvailable();
    expect(spy).toHaveBeenCalledWith('/hub/', { credentials: 'same-origin' });
    expect(isJupyterHubAvailable).toEqual(true);
  });

  it('isJupyterHubAvailable returns false if the response for the /hub/ url was not ok', async () => {
    const spy = vi.fn(() => Promise.resolve({ ok: false }));
    window.fetch = spy;
    const isJupyterHubAvailable = await Apis.isJupyterHubAvailable();
    expect(spy).toHaveBeenCalledWith('/hub/', { credentials: 'same-origin' });
    expect(isJupyterHubAvailable).toEqual(false);
  });

  it('readFile', async () => {
    const spy = fetchSpy('file contents');
    expect(
      await Apis.readFile({
        path: { source: StorageService.GCS, key: 'testkey', bucket: 'testbucket' },
      }),
    ).toEqual('file contents');
    expect(spy).toHaveBeenCalledWith(
      'artifacts/get?source=gcs&bucket=testbucket&key=testkey&keyEncoding=storage',
      { credentials: 'same-origin' },
    );
  });

  it('buildReadFileUrl', () => {
    expect(
      Apis.buildReadFileUrl({
        path: {
          bucket: 'testbucket',
          key: 'testkey',
          source: StorageService.GCS,
        },
        namespace: 'testnamespace',
        peek: 255,
      }),
    ).toEqual(
      'artifacts/get?source=gcs&namespace=testnamespace&peek=255&bucket=testbucket&key=testkey&keyEncoding=storage',
    );
  });

  it('reads a structured preview by artifact ID with cancellation and no browser cache', async () => {
    const spy = fetchSpy('{"version":1,"kind":"model"}');
    const signal = new AbortController().signal;
    expect(await Apis.getArtifactContentPreview('artifact-1', 'team-a', signal)).toContain(
      '"model"',
    );
    expect(spy).toHaveBeenCalledWith('artifacts/artifact-1/preview?namespace=team-a', {
      signal,
      cache: 'no-store',
      credentials: 'same-origin',
    });
  });

  it('buildReadFileUrl for download carries providerInfo', () => {
    expect(
      Apis.buildReadFileUrl({
        path: {
          bucket: 'testbucket',
          key: 'testkey',
          source: StorageService.S3,
        },
        namespace: 'testnamespace',
        providerInfo: '{"Provider":"s3"}',
        isDownload: true,
      }),
    ).toEqual(
      'artifacts/get?source=s3&namespace=testnamespace&providerInfo=%7B%22Provider%22%3A%22s3%22%7D&bucket=testbucket&key=testkey&keyEncoding=storage&download=true',
    );
  });

  it('buildReadFileUrl keeps reserved characters and dot segments in the download query', () => {
    const url = Apis.buildReadFileUrl({
      path: {
        bucket: 'testbucket',
        key: 'reports/.././a?final#100%.csv',
        source: StorageService.S3,
      },
      isDownload: true,
    });

    expect(url).toEqual(
      'artifacts/get?source=s3&bucket=testbucket&key=reports%2F..%2F.%2Fa%3Ffinal%23100%25.csv&keyEncoding=storage&download=true',
    );
    const parsedUrl = new URL(url, 'https://example.test/pipeline/');
    expect(parsedUrl.pathname).toBe('/pipeline/artifacts/get');
    expect(parsedUrl.searchParams.get('key')).toBe('reports/.././a?final#100%.csv');
  });

  it('buildReadFileUrl carries the stored artifact URI query separately', () => {
    expect(
      Apis.buildReadFileUrl({
        path: {
          bucket: 'testbucket',
          key: 'testkey',
          source: StorageService.S3,
        },
        namespace: 'testnamespace',
        artifactUriQuery: 'endpoint=https%3A%2F%2Ftrusted.example&region=test',
      }),
    ).toEqual(
      'artifacts/get?source=s3&namespace=testnamespace&artifactUriQuery=endpoint%3Dhttps%253A%252F%252Ftrusted.example%26region%3Dtest&bucket=testbucket&key=testkey&keyEncoding=storage',
    );
  });

  it('distinguishes literal storage escapes from native URI escapes', () => {
    expect(
      Apis.buildReadFileUrl({
        path: {
          bucket: 'testbucket',
          key: 'literal%20token/model.txt',
          source: StorageService.S3,
        },
      }),
    ).toBe(
      'artifacts/get?source=s3&bucket=testbucket&key=literal%2520token%2Fmodel.txt&keyEncoding=storage',
    );
    expect(
      Apis.buildReadFileUrl({
        path: {
          bucket: 'testbucket',
          key: 'root%20dir/model.txt',
          keyEncoding: 'uri',
          source: StorageService.S3,
        },
      }),
    ).toBe(
      'artifacts/get?source=s3&bucket=testbucket&key=root%2520dir%2Fmodel.txt&keyEncoding=uri',
    );
    expect(
      Apis.buildReadFileUrl({
        path: {
          bucket: 'testbucket',
          key: 'literal%20token/model.txt',
          source: StorageService.S3,
        },
        isDownload: true,
      }),
    ).toBe(
      'artifacts/get?source=s3&bucket=testbucket&key=literal%2520token%2Fmodel.txt&keyEncoding=storage&download=true',
    );
    expect(
      Apis.buildReadFileUrl({
        path: {
          bucket: 'testbucket',
          key: 'root%20dir/model.txt',
          keyEncoding: 'uri',
          source: StorageService.S3,
        },
        isDownload: true,
      }),
    ).toBe(
      'artifacts/get?source=s3&bucket=testbucket&key=root%2520dir%2Fmodel.txt&keyEncoding=uri&download=true',
    );
  });

  it('carries exact artifact URI identity separately from its decoded storage key', () => {
    const path = {
      bucket: 'testbucket',
      key: 'rootsecret/café.txt',
      keyEncoding: 'storage' as const,
      source: StorageService.S3,
      uriKey: 'root%73ecret/caf%c3%a9.txt',
    };

    expect(Apis.buildReadFileUrl({ path })).toBe(
      'artifacts/get?source=s3&bucket=testbucket&key=rootsecret%2Fcaf%C3%A9.txt&keyEncoding=storage&uriKey=root%2573ecret%2Fcaf%25c3%25a9.txt',
    );
    expect(Apis.buildReadFileUrl({ path, isDownload: true })).toBe(
      'artifacts/get?source=s3&bucket=testbucket&key=rootsecret%2Fcaf%C3%A9.txt&keyEncoding=storage&uriKey=root%2573ecret%2Fcaf%25c3%25a9.txt&download=true',
    );
  });

  it('keeps an exact escaped HTTP identity in the download query', () => {
    expect(
      Apis.buildReadFileUrl({
        path: {
          bucket: 'files.example',
          key: 'reports/A?B#C&D.csv',
          keyEncoding: 'storage',
          source: StorageService.HTTPS,
          uriKey: 'reports/A%3FB%23C%26D.csv',
        },
        isDownload: true,
      }),
    ).toBe(
      'artifacts/get?source=https&bucket=files.example&key=reports%2FA%3FB%23C%26D.csv&keyEncoding=storage&uriKey=reports%2FA%253FB%2523C%2526D.csv&download=true',
    );
  });

  it('buildArtifactLinkText', () => {
    expect(
      Apis.buildArtifactLinkText({
        bucket: 'testbucket',
        key: 'testkey',
        source: StorageService.GCS,
      }),
    ).toEqual('gs://testbucket/testkey');
    // A local file has no bucket; the placeholder one must not appear in its URI.
    expect(
      Apis.buildArtifactLinkText({
        bucket: 'local',
        key: 'data/artifacts/run/task/model',
        source: StorageService.FILE,
      }),
    ).toEqual('file:///data/artifacts/run/task/model');
  });

  it('getTensorboardApp', async () => {
    const spy = fetchSpy(
      JSON.stringify({
        proxyPath: 'apps/tensorboard/proxy/test-token/',
        tfVersion: '1.14.0',
        image: 'tensorflow/tensorflow:1.14.0',
      }),
    );
    const tensorboardInstance = await Apis.getTensorboardApp('gs://log/dir', 'test-ns');
    expect(tensorboardInstance).toEqual({
      proxyPath: 'apps/tensorboard/proxy/test-token/',
      tfVersion: '1.14.0',
      image: 'tensorflow/tensorflow:1.14.0',
    });
    expect(spy).toHaveBeenCalledWith(
      `apps/tensorboard?logdir=${encodeURIComponent('gs://log/dir')}&namespace=test-ns`,
      { credentials: 'same-origin' },
    );
  });

  describe('startTensorboardApp', () => {
    const defaultArgs = {
      logdir: 'gs://log/dir',
      image: 'tensorflow/tensorflow:1.14.0',
      namespace: 'test-ns',
    };
    it('starts tensorboard app', async () => {
      const spy = fetchSpy('apps/tensorboard/proxy/test-token/');
      await Apis.startTensorboardApp(defaultArgs);
      expect(spy).toHaveBeenCalledWith(
        'apps/tensorboard?logdir=' +
          encodeURIComponent(defaultArgs.logdir) +
          '&namespace=' +
          defaultArgs.namespace +
          '&image=' +
          encodeURIComponent(defaultArgs.image),
        {
          credentials: 'same-origin',
          headers: { 'content-type': 'application/json' },
          method: 'POST',
        },
      );
    });
    it('encodes podTemplateSpec as JSON in arg', async () => {
      const spy = fetchSpy('http://some/address');
      const args = {
        ...defaultArgs,
        podTemplateSpec: {
          spec: {
            containers: [
              {
                env: [
                  {
                    name: 'AWS_ACCESS_KEY_ID',
                    valueFrom: {
                      secretKeyRef: {
                        name: 'mlpipeline-minio-artifact',
                        key: 'accesskey',
                      },
                    },
                  },
                  {
                    name: 'AWS_SECRET_ACCESS_KEY',
                    valueFrom: {
                      secretKeyRef: {
                        name: 'mlpipeline-minio-artifact',
                        key: 'secretkey',
                      },
                    },
                  },
                  {
                    name: 'AWS_REGION',
                    value: 'minio',
                  },
                  {
                    name: 'S3_ENDPOINT',
                    value: 'http://seaweedfs:9000',
                  },
                  {
                    name: 'S3_USE_HTTPS',
                    value: '0',
                  },
                  {
                    name: 'S3_VERIFY_SSL',
                    value: '0',
                  },
                ],
              },
            ],
          },
        },
      };
      await Apis.startTensorboardApp(args);
      expect(spy).toHaveBeenCalledWith(
        'apps/tensorboard?logdir=' +
          encodeURIComponent(args.logdir) +
          '&namespace=' +
          args.namespace +
          '&image=' +
          encodeURIComponent(args.image) +
          '&podtemplatespec=' +
          encodeURIComponent(JSON.stringify(args.podTemplateSpec)),
        expect.anything(),
      );
    });
  });

  it('deleteTensorboardApp', async () => {
    const spy = fetchSpy('http://some/address');
    await Apis.deleteTensorboardApp('gs://log/dir', 'test-ns');
    expect(spy).toHaveBeenCalledWith(
      'apps/tensorboard?logdir=' + encodeURIComponent('gs://log/dir') + '&namespace=test-ns',
      {
        credentials: 'same-origin',
        method: 'DELETE',
      },
    );
  });

  it('uploadPipeline', async () => {
    const spy = fetchSpy(JSON.stringify({ name: 'resultName' }));
    const result = await Apis.uploadPipelineV2(
      'test pipeline name',
      'test display name',
      'test description',
      new File([], 'test name'),
    );
    expect(result).toEqual({ name: 'resultName' });
    expect(spy).toHaveBeenCalledWith(
      'apis/v2/pipelines/upload?name=' +
        encodeURIComponent('test pipeline name') +
        '&display_name=' +
        encodeURIComponent('test display name') +
        '&description=' +
        encodeURIComponent('test description'),
      {
        body: expect.anything(),
        cache: 'no-cache',
        credentials: 'same-origin',
        method: 'POST',
      },
    );
  });

  it('uploadPipelineV2 sends each shared namespace as shared_namespaces', async () => {
    const spy = fetchSpy(JSON.stringify({ pipeline_id: 'new-pipeline-id' }));
    await Apis.uploadPipelineV2('name', '', '', new File([], 'test name'), 'owner-ns', undefined, [
      'team-a',
      'team-b',
    ]);
    expect(spy).toHaveBeenCalledWith(
      'apis/v2/pipelines/upload?name=name&display_name=&description=&namespace=owner-ns' +
        '&shared_namespaces=team-a&shared_namespaces=team-b',
      expect.objectContaining({ method: 'POST' }),
    );
  });

  it('uploadPipelineV2 with codeSourceUrl', async () => {
    const spy = fetchSpy(JSON.stringify({ pipeline_id: 'new-pipeline-id' }));
    await Apis.uploadPipelineV2(
      'test pipeline name',
      'test display name',
      'test description',
      new File([], 'test name'),
      'test-ns',
      'https://github.com/example/repo',
    );
    expect(spy).toHaveBeenCalledWith(
      'apis/v2/pipelines/upload?name=' +
        encodeURIComponent('test pipeline name') +
        '&display_name=' +
        encodeURIComponent('test display name') +
        '&description=' +
        encodeURIComponent('test description') +
        '&namespace=' +
        encodeURIComponent('test-ns') +
        '&code_source_url=' +
        encodeURIComponent('https://github.com/example/repo'),
      {
        body: expect.anything(),
        cache: 'no-cache',
        credentials: 'same-origin',
        method: 'POST',
      },
    );
  });

  it('uploadPipelineVersionV2 with codeSourceUrl', async () => {
    const spy = fetchSpy(JSON.stringify({ pipeline_version_id: 'new-version-id' }));
    await Apis.uploadPipelineVersionV2(
      'test version name',
      'test display name',
      'test-pipeline-id',
      new File([], 'test name'),
      'test description',
      'https://github.com/example/repo',
    );
    expect(spy).toHaveBeenCalledWith(
      'apis/v2/pipelines/upload_version?name=' +
        encodeURIComponent('test version name') +
        '&pipelineid=' +
        encodeURIComponent('test-pipeline-id') +
        '&display_name=' +
        encodeURIComponent('test display name') +
        '&description=' +
        encodeURIComponent('test description') +
        '&code_source_url=' +
        encodeURIComponent('https://github.com/example/repo'),
      {
        body: expect.anything(),
        cache: 'no-cache',
        credentials: 'same-origin',
        method: 'POST',
      },
    );
  });

  it('checks if Tensorboard pod is ready', async () => {
    const spy = fetchSpy('');
    const ready = await Apis.isTensorboardPodReady('apps/tensorboard/proxy/test-token/');
    expect(ready).toBe(true);
    expect(spy).toHaveBeenCalledWith('apps/tensorboard/proxy/test-token/', { method: 'HEAD' });
  });

  it('checks if Tensorboard pod is not ready', async () => {
    const spy = failedFetchSpy('');
    const ready = await Apis.isTensorboardPodReady('apps/tensorboard/proxy/test-token/');
    expect(ready).toBe(false);
    expect(spy).toHaveBeenCalledWith('apps/tensorboard/proxy/test-token/', { method: 'HEAD' });
  });
});
