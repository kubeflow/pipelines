// Copyright 2020 The Kubeflow Authors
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

import { vi, describe, it, expect, afterAll, afterEach, beforeEach, Mock } from 'vitest';
import * as fs from 'fs';

import * as path from 'path';
import * as tar from 'tar-stream';
import * as zlib from 'zlib';
import { fromNodeProviderChain } from '@aws-sdk/credential-providers';
import { PassThrough, Readable } from 'stream';
import requests from 'supertest';
import { UIServer } from '../app.js';
import { Apis } from '../../src/lib/Apis';
import { parseArtifactFileLocation } from '../../src/lib/v2/ArtifactFileUtils';
import { loadConfigs } from '../configs.js';
import * as serverInfo from '../helpers/server-info.js';
import { commonSetup, mkTempDir } from './test-helper.js';
import { getConfigMap, getK8sSecret } from '../k8s-helper.js';
import { downloadGCSObjectStream, getGCSClient, listGCSObjectNames } from '../gcs-helper.js';
import { TEST_ONLY as launcherConfigTestOnly } from '../helpers/launcher-config.js';
import { TEST_ONLY as artifactStoreHelperTestOnly } from '../artifact-store.js';

import { MockS3Client, expectedS3Options } from './s3-client-test-helper.js';
vi.mock('@aws-sdk/client-s3', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@aws-sdk/client-s3')>();
  const { createS3Mock } = await import('./s3-client-test-helper.js');
  return { ...actual, S3Client: createS3Mock(actual) };
});
vi.mock('@aws-sdk/credential-providers', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@aws-sdk/credential-providers')>();
  return { ...actual, fromNodeProviderChain: vi.fn(actual.fromNodeProviderChain) };
});
vi.mock('../k8s-helper.js', () => ({
  getArgoWorkflow: vi.fn(),
  getConfigMap: vi.fn(),
  getK8sSecret: vi.fn(),
  getPod: vi.fn(),
  getPodLogs: vi.fn(),
  getServerNamespace: vi.fn(),
}));
vi.mock('../gcs-helper.js');

const mockedFetch = vi.fn();
vi.stubGlobal('fetch', mockedFetch);

/** Create a web ReadableStream from a string, matching what global fetch returns. */
function toWebStream(content: string): ReadableStream<Uint8Array> {
  const pt = new PassThrough();
  pt.end(content);
  return Readable.toWeb(pt) as ReadableStream<Uint8Array>;
}

describe('/artifacts', () => {
  let app: UIServer;
  const { argv } = commonSetup();

  afterAll(() => {
    vi.unstubAllGlobals();
  });

  let artifactContent: any = 'hello world';
  beforeEach(() => {
    launcherConfigTestOnly.clearLauncherConfigurationCache();
    artifactContent = 'hello world'; // reset
    vi.mocked(getConfigMap)
      .mockReset()
      .mockResolvedValue([undefined, { message: 'not found' }]);
    const mockedS3Client = MockS3Client as any;
    mockedS3Client.mockImplementation(function () {
      return {
        getObject: async (bucket: string, key: string) => {
          const objStream = new PassThrough();
          objStream.end(artifactContent);
          if (bucket === 'ml-pipeline' && key === 'hello/world.txt') {
            return objStream;
          } else {
            throw new Error(`Unable to retrieve ${bucket}/${key} artifact.`);
          }
        },
        listPage: vi.fn(),
        getRequestOptions: () => ({ headers: {}, host: 's3.amazonaws.com', path: '/' }),
      };
    });
  });

  afterEach(async () => {
    if (app) {
      await app.close();
    }
  });

  describe('/get', () => {
    it.each(['false', 'true'])(
      'rejects untrusted native endpoints before credentials (anonymous=%s)',
      async (anonymous) => {
        app = new UIServer(loadConfigs(argv, {}));
        const query = new URLSearchParams({
          endpoint: 'https://untrusted.example/base',
          anonymous,
        });

        const response = await requests(app.app)
          .get('/artifacts/get')
          .query({
            source: 's3',
            bucket: 'ml-pipeline',
            key: 'hello/world.txt',
            artifactUriQuery: query.toString(),
          })
          .expect(400);

        expect(response.text).toContain(
          'Artifact store endpoint is not allowed: "https://untrusted.example". ALLOWED_ARTIFACT_ENDPOINTS is an operator-managed cluster setting.',
        );
        expect(response.text).not.toContain('untrusted.example/base');

        expect(getK8sSecret).not.toHaveBeenCalled();
        expect(fromNodeProviderChain).not.toHaveBeenCalled();
        expect(MockS3Client).not.toHaveBeenCalled();
      },
    );

    it('allows native fromEnv credentials only after approving the endpoint origin and preserves its base path', async () => {
      const client = {
        getObject: async () => Readable.from([artifactContent]),
        listPage: vi.fn(),
        getRequestOptions: (_options: { bucketName?: string }) => ({
          headers: { host: 'objects.example' },
          host: 'objects.example',
          path: '/ml-pipeline/hello/world.txt',
        }),
      };
      (MockS3Client as Mock).mockImplementation(function () {
        return client;
      });
      const resolveCredentials = vi
        .fn()
        .mockResolvedValue({ accessKeyId: 'runtime-key', secretAccessKey: 'runtime-secret' });
      vi.mocked(fromNodeProviderChain).mockReturnValue(resolveCredentials);
      app = new UIServer(
        loadConfigs(argv, { ALLOWED_ARTIFACT_ENDPOINTS: 'https://objects.example' }),
      );

      await requests(app.app)
        .get('/artifacts/get')
        .query({
          source: 's3',
          bucket: 'ml-pipeline',
          key: 'hello/world.txt',
          artifactUriQuery: 'endpoint=https%3A%2F%2Fobjects.example%2Ftenant%2Fstore',
        })
        .expect(200, artifactContent);

      expect(fromNodeProviderChain).toHaveBeenCalledTimes(1);
      expect(resolveCredentials).toHaveBeenCalledTimes(2);
      expect(getK8sSecret).not.toHaveBeenCalled();
      expect(MockS3Client).toHaveBeenCalledWith(
        expectedS3Options({
          endPoint: 'objects.example',
          accessKey: 'runtime-key',
          secretKey: 'runtime-secret',
        }),
      );
      // Base-path serialization is covered by the HTTP adapter contract tests.
    });

    it('anchors native S3 provider selection on a minio route to configured S3 rather than MinIO', async () => {
      app = new UIServer(
        loadConfigs(argv, {
          AWS_S3_ENDPOINT: 'https://objects.example:9443',
          MINIO_HOST: 'seaweedfs',
          MINIO_PORT: '9000',
        }),
      );

      await requests(app.app)
        .get('/artifacts/get')
        .query({
          source: 'minio',
          bucket: 'ml-pipeline',
          key: 'hello/world.txt',
          artifactUriQuery: 'anonymous=true&endpoint=https%3A%2F%2Fobjects.example%3A9443',
        })
        .expect(200, artifactContent);

      expect(MockS3Client).toHaveBeenCalledWith(
        expectedS3Options({ endPoint: 'objects.example', port: 9443, useSSL: true }),
      );
      expect(fromNodeProviderChain).not.toHaveBeenCalled();
      expect(getK8sSecret).not.toHaveBeenCalled();
    });

    it('rejects native AWS TLS disabling before resolving credentials or constructing a client', async () => {
      app = new UIServer(loadConfigs(argv, { AWS_S3_ENDPOINT: 'https://s3.amazonaws.com' }));

      await requests(app.app)
        .get('/artifacts/get')
        .query({
          source: 's3',
          bucket: 'ml-pipeline',
          key: 'hello/world.txt',
          artifactUriQuery: 'disable_https=true',
        })
        .expect(400, /disable_https is only permitted via an admin-configured provider override/);

      expect(getK8sSecret).not.toHaveBeenCalled();
      expect(fromNodeProviderChain).not.toHaveBeenCalled();
      expect(MockS3Client).not.toHaveBeenCalled();
    });

    it('responds with a minio artifact if source=minio', async () => {
      const mockedS3Client: Mock = MockS3Client as any;

      const configs = loadConfigs(argv, {
        MINIO_ACCESS_KEY: 'minio',
        MINIO_HOST: 'seaweedfs',
        MINIO_NAMESPACE: 'kubeflow',
        MINIO_PORT: '9000',
        MINIO_SECRET_KEY: 'minio123',
        MINIO_SSL: 'false',
      });
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/artifacts/get?source=minio&bucket=ml-pipeline&key=hello%2Fworld.txt')
        .expect(200, artifactContent);
      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({
          accessKey: 'minio',
          endPoint: 'seaweedfs.kubeflow',
          port: 9000,
          secretKey: 'minio123',
          useSSL: false,
        }),
      );
    });

    it('treats download=false as preview mode', async () => {
      app = new UIServer(loadConfigs(argv, {}));

      await requests(app.app)
        .get('/artifacts/get?source=minio&bucket=ml-pipeline&key=hello%2Fworld.txt&download=false')
        .expect(200, artifactContent);
    });

    it('preserves multi-segment query-based download keys', async () => {
      const getObject = vi.fn(async () => {
        const objectStream = new PassThrough();
        objectStream.end(artifactContent);
        return objectStream;
      });
      const mockedS3Client = MockS3Client as any;
      mockedS3Client.mockImplementation(function () {
        return { getObject, listPage: vi.fn() };
      });
      app = new UIServer(loadConfigs(argv, {}));

      await requests(app.app)
        .get(
          '/artifacts/get?source=minio&bucket=ml-pipeline&key=reports%2Fdaily%2Fresult.txt&download=true',
        )
        .expect(200, artifactContent);

      expect(getObject).toHaveBeenCalledWith('ml-pipeline', 'reports/daily/result.txt');
    });

    it('returns archives byte-for-byte in query-based download mode', async () => {
      const tarGzBuffer = Buffer.from(
        'H4sIAFa7DV4AA+3PSwrCMBRG4Y5dxV1BuSGPridgwcItkTZSl++johNBJ0WE803OIHfwZ87j0fq2nmuzGVVNIcitXYqPpntXLojzSb33MToVdTG5rhHdbtLLaa55uk5ZBrMhj23ty9u7T+/rT+TZP3HozYosZbL97tdbAAAAAAAAAAAAAAAAAADfuwAyiYcHACgAAA==',
        'base64',
      );
      const mockedS3Client = MockS3Client as any;
      mockedS3Client.mockImplementation(function () {
        return {
          listPage: vi.fn(),
          getObject: async () => {
            const objectStream = new PassThrough();
            objectStream.end(tarGzBuffer);
            return objectStream;
          },
        };
      });
      app = new UIServer(loadConfigs(argv, {}));

      const response = await requests(app.app)
        .get(
          '/artifacts/get?source=minio&bucket=ml-pipeline&key=hello%2Fworld.tar.gz&download=true',
        )
        .expect(200, tarGzBuffer.toString());

      expect(response.headers['content-disposition']).toBe(
        'attachment; filename="world.tar.gz"; filename*=UTF-8\'\'world.tar.gz',
      );
    });

    it('uses native S3 resolution for a raw query-bearing MinIO artifact', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      vi.mocked(getConfigMap).mockResolvedValueOnce([
        { data: { defaultPipelineRoot: 'minio://mlpipeline/v2/artifacts' } },
        undefined,
      ]);
      app = new UIServer(
        loadConfigs(argv, {
          AWS_ACCESS_KEY_ID: 'central-aws-key',
          AWS_SECRET_ACCESS_KEY: 'central-aws-secret',
          MINIO_ACCESS_KEY: 'central-minio-key',
          MINIO_HOST: 'seaweedfs',
          MINIO_SECRET_KEY: 'central-minio-secret',
        }),
      );

      await requests(app.app)
        .get(
          '/artifacts/get?source=minio&bucket=ml-pipeline&key=hello%2Fworld.txt&artifactUriQuery=anonymous%3Dtrue',
        )
        .expect(200, artifactContent);

      expect(mockedS3Client).toHaveBeenCalledWith(
        expectedS3Options({
          endPoint: 's3.amazonaws.com',
          pathStyle: false,
          region: 'us-east-1',
          useSSL: true,
        }),
      );
    });

    it('uses native S3 resolution for a query inherited from a MinIO pipeline root', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      vi.mocked(getConfigMap).mockResolvedValueOnce([
        { data: { defaultPipelineRoot: 'minio://ml-pipeline?anonymous=true' } },
        undefined,
      ]);
      app = new UIServer(
        loadConfigs(argv, {
          AWS_ACCESS_KEY_ID: 'central-aws-key',
          AWS_SECRET_ACCESS_KEY: 'central-aws-secret',
          MINIO_ACCESS_KEY: 'central-minio-key',
          MINIO_HOST: 'seaweedfs',
          MINIO_SECRET_KEY: 'central-minio-secret',
        }),
      );

      await requests(app.app)
        .get('/artifacts/get?source=minio&bucket=ml-pipeline&key=hello%2Fworld.txt')
        .expect(200, artifactContent);

      expect(mockedS3Client).toHaveBeenCalledWith(
        expectedS3Options({
          endPoint: 's3.amazonaws.com',
          pathStyle: false,
          region: 'us-east-1',
          useSSL: true,
        }),
      );
    });

    it('distinguishes a literal storage escape from a native URI escape', async () => {
      const getObject = vi.fn(async () => {
        const objStream = new PassThrough();
        objStream.end(artifactContent);
        return objStream;
      });
      const mockedS3Client: Mock = MockS3Client as any;
      mockedS3Client.mockImplementation(function () {
        return { getObject, listPage: vi.fn() };
      });
      app = new UIServer(
        loadConfigs(argv, {
          MINIO_ACCESS_KEY: 'minio',
          MINIO_HOST: 'seaweedfs',
          MINIO_NAMESPACE: 'kubeflow',
          MINIO_PORT: '9000',
          MINIO_SECRET_KEY: 'minio123',
          MINIO_SSL: 'false',
        }),
      );

      await requests(app.app)
        .get(
          '/artifacts/get?source=minio&bucket=ml-pipeline&key=literal%2520token%2Fmodel.txt&keyEncoding=storage',
        )
        .expect(200, artifactContent);
      await requests(app.app)
        .get(
          '/artifacts/get?source=minio&bucket=ml-pipeline&key=root%2520dir%2Fmodel.txt&keyEncoding=uri',
        )
        .expect(200, artifactContent);
      await requests(app.app)
        .get('/artifacts/minio/ml-pipeline/literal%2520token/model.txt')
        .expect(200, artifactContent);
      await requests(app.app)
        .get('/artifacts/minio/ml-pipeline/root%20dir/model.txt/')
        .expect(200, artifactContent);

      expect(getObject).toHaveBeenNthCalledWith(1, 'ml-pipeline', 'literal%20token/model.txt');
      expect(getObject).toHaveBeenNthCalledWith(2, 'ml-pipeline', 'root dir/model.txt');
      expect(getObject).toHaveBeenNthCalledWith(3, 'ml-pipeline', 'literal%20token/model.txt');
      expect(getObject).toHaveBeenNthCalledWith(4, 'ml-pipeline', 'root dir/model.txt');
    });

    it('rejects artifact requests with multi-valued query parameters', async () => {
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      const request = requests(app.app);
      const response = await request
        .get('/artifacts/get?source=minio&source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt')
        .expect(400, 'source must be a single string value');
      expect(response.headers['content-type']).toMatch(/^text\/plain/);
      expect(response.headers['content-disposition']).toBe('attachment');
      expect(response.headers['x-content-type-options']).toBe('nosniff');
    });

    it('serves raw artifacts with hardening headers so they cannot render on the UI origin (security)', async () => {
      // Artifact bytes are untrusted user content. An HTML artifact opened via
      // the same-origin "View" link must download, not execute as a document in
      // the KFP UI session (stored XSS). The raw single-object response must be
      // a non-renderable type, non-sniffable, and marked as an attachment.
      const configs = loadConfigs(argv, {
        MINIO_ACCESS_KEY: 'minio',
        MINIO_HOST: 'seaweedfs',
        MINIO_NAMESPACE: 'kubeflow',
        MINIO_PORT: '9000',
        MINIO_SECRET_KEY: 'minio123',
        MINIO_SSL: 'false',
      });
      app = new UIServer(configs);

      const request = requests(app.app);
      const res = await request
        .get('/artifacts/get?source=minio&bucket=ml-pipeline&key=hello%2Fworld.txt')
        .expect(200);
      expect(res.headers['x-content-type-options']).toBe('nosniff');
      expect(res.headers['content-disposition']).toBe(
        'attachment; filename="world.txt"; filename*=UTF-8\'\'world.txt',
      );
    });

    it('does not label an extracted tar member with the source archive filename', async () => {
      artifactContent = Buffer.from(
        'H4sIAFa7DV4AA+3PSwrCMBRG4Y5dxV1BuSGPridgwcItkTZSl++johNBJ0WE803OIHfwZ87j0fq2nmuzGVVNIcitXYqPpntXLojzSb33MToVdTG5rhHdbtLLaa55uk5ZBrMhj23ty9u7T+/rT+TZP3HozYosZbL97tdbAAAAAAAAAAAAAAAAAADfuwAyiYcHACgAAA==',
        'base64',
      );
      const mockedS3Client = MockS3Client as any;
      mockedS3Client.mockImplementation(function () {
        return {
          listPage: vi.fn(),
          getObject: async () => {
            const objectStream = new PassThrough();
            objectStream.end(artifactContent);
            return objectStream;
          },
        };
      });
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      const response = await requests(app.app)
        .get('/artifacts/get?source=minio&bucket=ml-pipeline&key=hello%2Fworld.tar.gz')
        .expect(200, 'hello world\n');

      expect(response.headers['content-disposition']).toBe(
        'attachment; filename="artifact"; filename*=UTF-8\'\'artifact',
      );
      expect(response.headers['content-disposition']).not.toContain('world.tar.gz');
    });

    it('does not label an extracted uncompressed tar member with the archive filename', async () => {
      const tarGzBuffer = Buffer.from(
        'H4sIAFa7DV4AA+3PSwrCMBRG4Y5dxV1BuSGPridgwcItkTZSl++johNBJ0WE803OIHfwZ87j0fq2nmuzGVVNIcitXYqPpntXLojzSb33MToVdTG5rhHdbtLLaa55uk5ZBrMhj23ty9u7T+/rT+TZP3HozYosZbL97tdbAAAAAAAAAAAAAAAAAADfuwAyiYcHACgAAA==',
        'base64',
      );
      artifactContent = zlib.gunzipSync(tarGzBuffer);
      const mockedS3Client = MockS3Client as any;
      mockedS3Client.mockImplementation(function () {
        return {
          listPage: vi.fn(),
          getObject: async () => {
            const objectStream = new PassThrough();
            objectStream.end(artifactContent);
            return objectStream;
          },
        };
      });
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      const response = await requests(app.app)
        .get('/artifacts/get?source=minio&bucket=ml-pipeline&key=hello%2Fworld.tar')
        .expect(200, 'hello world\n');

      expect(response.headers['content-disposition']).toBe(
        'attachment; filename="artifact"; filename*=UTF-8\'\'artifact',
      );
    });

    it('responds with artifact if source is AWS S3, and creds are sourced from Env', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      process.env.AWS_ACCESS_KEY_ID = 'aws123';
      process.env.AWS_SECRET_ACCESS_KEY = 'awsSecret123';
      const request = requests(app.app);
      await request
        .get('/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt')
        .expect(200, artifactContent);
      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({
          accessKey: 'aws123',
          endPoint: 's3.amazonaws.com',
          region: 'us-east-1',
          secretKey: 'awsSecret123',
          useSSL: true,
        }),
      );
    });

    it('responds with artifact if source is AWS S3, and creds are sourced from Load Configs', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const configs = loadConfigs(argv, {
        AWS_ACCESS_KEY_ID: 'aws123',
        AWS_SECRET_ACCESS_KEY: 'awsSecret123',
      });
      app = new UIServer(configs);
      const request = requests(app.app);
      await request
        .get('/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt')
        .expect(200, artifactContent);
      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({
          accessKey: 'aws123',
          endPoint: 's3.amazonaws.com',
          region: 'us-east-1',
          secretKey: 'awsSecret123',
          useSSL: true,
        }),
      );
      expect(mockedS3Client).toBeCalledTimes(1);
    });

    it('passes a configured AWS_S3_PORT when providerInfo is absent', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const configs = loadConfigs(argv, {
        AWS_ACCESS_KEY_ID: 'aws123',
        AWS_S3_ENDPOINT: 'objects.example.com',
        AWS_S3_PORT: '9443',
        AWS_SECRET_ACCESS_KEY: 'awsSecret123',
      });
      app = new UIServer(configs);

      await requests(app.app)
        .get('/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt')
        .expect(200, artifactContent);
      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({ endPoint: 'objects.example.com', port: 9443 }),
      );
    });

    it('passes an embedded AWS endpoint port without providerInfo', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const configs = loadConfigs(argv, {
        AWS_ACCESS_KEY_ID: 'aws123',
        AWS_S3_ENDPOINT: 'https://objects.example.com:9443',
        AWS_SECRET_ACCESS_KEY: 'awsSecret123',
      });
      app = new UIServer(configs);

      await requests(app.app)
        .get('/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt')
        .expect(200, artifactContent);
      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({
          endPoint: 'objects.example.com',
          port: 9443,
          useSSL: true,
        }),
      );
    });

    it('responds with artifact if source is AWS S3, and creds are sourced from Provider Configs', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      mockedGetK8sSecret.mockResolvedValue('someSecret');
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);
      const request = requests(app.app);
      const providerInfo = {
        Params: {
          accessKeyKey: 'someSecret',
          // this not set and default is used (tls=true)
          // since aws connections are always tls secured
          disableSSL: 'false',
          endpoint: 's3.amazonaws.com',
          fromEnv: 'false',
          // this not set and default is used
          // since aws connections always have the same port
          port: '0001',
          region: 'us-east-2',
          secretKeyKey: 'someSecret',
          secretName: 'aws-s3-creds',
        },
        Provider: 's3',
      };
      // Provider Secret access is only permitted in the server's own namespace.
      const namespace = 'kubeflow';
      await request
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=${namespace}&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(200, artifactContent);
      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({
          accessKey: 'someSecret',
          endPoint: 's3.amazonaws.com',
          port: 443,
          region: 'us-east-2',
          secretKey: 'someSecret',
          useSSL: true,
        }),
      );
      expect(mockedS3Client).toBeCalledTimes(1);
      expect(mockedGetK8sSecret).toBeCalledWith('aws-s3-creds', 'someSecret', `${namespace}`);
      expect(mockedGetK8sSecret).toBeCalledTimes(2);
    });

    it('uses the server namespace for launcher config when standalone sends an empty namespace', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      mockedGetK8sSecret.mockResolvedValue('launcher-secret');
      vi.mocked(getConfigMap).mockResolvedValueOnce([
        {
          data: {
            providers: `
s3:
  default:
    endpoint: s3.amazonaws.com
    region: us-east-1
    credentials:
      fromEnv: true
  Overrides:
    - bucketName: ml-pipeline
      keyPrefix: hello
      endpoint: https://custom-s3.example.com:9443
      region: custom-region
      disableSSL: false
      credentials:
        fromEnv: false
        secretRef:
          secretName: custom-store
          accessKeyKey: access-key
          secretKeyKey: secret-key
`,
          },
        },
        undefined,
      ]);
      const configs = loadConfigs(argv, {
        ALLOWED_ARTIFACT_ENDPOINTS: 'https://custom-s3.example.com:9443',
      });
      app = new UIServer(configs);

      await requests(app.app)
        .get('/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=')
        .expect(200, artifactContent);

      expect(getConfigMap).toHaveBeenCalledWith('kfp-launcher', 'kubeflow');
      expect(mockedGetK8sSecret).toHaveBeenCalledWith('custom-store', 'access-key', 'kubeflow');
      expect(mockedGetK8sSecret).toHaveBeenCalledWith('custom-store', 'secret-key', 'kubeflow');
      expect(mockedS3Client).toHaveBeenCalledWith(
        expectedS3Options({
          accessKey: 'launcher-secret',
          endPoint: 'custom-s3.example.com',
          pathStyle: true,
          port: 9443,
          region: 'custom-region',
          secretKey: 'launcher-secret',
          useSSL: true,
        }),
      );
    });

    it('prefers trusted launcher-root settings over caller providerInfo', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      vi.mocked(getConfigMap).mockResolvedValueOnce([
        {
          data: {
            defaultPipelineRoot:
              's3://ml-pipeline/hello?endpoint=https%3A%2F%2Ftrusted.example&region=trusted',
          },
        },
        undefined,
      ]);
      const configs = loadConfigs(argv, {
        ALLOWED_ARTIFACT_ENDPOINTS: 'https://trusted.example',
        AWS_ACCESS_KEY_ID: 'aws123',
        AWS_SECRET_ACCESS_KEY: 'awsSecret123',
      });
      app = new UIServer(configs);

      await requests(app.app)
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&providerInfo=${encodeURIComponent(
            JSON.stringify({
              Provider: 's3',
              Params: { endpoint: 'https://attacker.example', fromEnv: 'true' },
            }),
          )}`,
        )
        .expect(200, artifactContent);

      expect(mockedS3Client).toHaveBeenCalledWith(
        expectedS3Options({ endPoint: 'trusted.example', region: 'trusted' }),
      );
      expect(mockedS3Client).not.toHaveBeenCalledWith(
        expectedS3Options({ endPoint: 'attacker.example' }),
      );
    });

    it('uses the same decoded launcher-root key for previews and downloads', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const getObject = vi.fn(async () => {
        const objStream = new PassThrough();
        objStream.end(artifactContent);
        return objStream;
      });
      mockedS3Client.mockImplementation(function () {
        return { getObject, listPage: vi.fn(), retryOptions: {} };
      });
      vi.mocked(getConfigMap).mockResolvedValueOnce([
        {
          data: {
            defaultPipelineRoot:
              's3://ml-pipeline/root%20dir?endpoint=https%3A%2F%2Ftrusted.example&region=trusted',
          },
        },
        undefined,
      ]);
      const configs = loadConfigs(argv, {
        ALLOWED_ARTIFACT_ENDPOINTS: 'https://trusted.example',
        AWS_ACCESS_KEY_ID: 'aws123',
        AWS_SECRET_ACCESS_KEY: 'awsSecret123',
      });
      app = new UIServer(configs);

      await requests(app.app)
        .get(
          '/artifacts/get?source=s3&bucket=ml-pipeline&key=root%2520dir%2Fartifact.txt&keyEncoding=uri',
        )
        .expect(200, artifactContent);
      await requests(app.app)
        .get('/artifacts/s3/ml-pipeline/root%20dir/artifact.txt')
        .expect(200, artifactContent);

      expect(getObject).toHaveBeenNthCalledWith(1, 'ml-pipeline', 'root dir/artifact.txt');
      expect(getObject).toHaveBeenNthCalledWith(2, 'ml-pipeline', 'root dir/artifact.txt');
      expect(mockedS3Client).toHaveBeenCalledWith(
        expectedS3Options({ endPoint: 'trusted.example', region: 'trusted' }),
      );
    });

    it('fails closed when customer provider settings cannot be resolved', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const configs = loadConfigs(argv, {
        AWS_ACCESS_KEY_ID: 'aws123',
        AWS_SECRET_ACCESS_KEY: 'awsSecret123',
        FRONTEND_SERVER_NAMESPACE: 'kubeflow',
      });
      vi.mocked(getConfigMap).mockResolvedValueOnce([
        { data: { providers: 's3: [unterminated' } },
        undefined,
      ]);
      app = new UIServer(configs);

      await requests(app.app)
        .get('/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=team-a')
        .expect(500)
        .expect(/Failed to resolve artifact storage configuration/);

      expect(getConfigMap).toHaveBeenCalledWith('kfp-launcher', 'team-a');
      expect(mockedS3Client).not.toHaveBeenCalled();
    });

    it('responds with artifact if source is AWS S3, and creds are sourced from Provider Configs, and uses default kubeflow namespace when no namespace is provided', async () => {
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      mockedGetK8sSecret.mockResolvedValue('somevalue');
      const mockedS3Client: Mock = MockS3Client as any;
      const namespace = 'kubeflow';
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);
      const request = requests(app.app);
      const providerInfo = {
        Params: {
          accessKeyKey: 'AWS_ACCESS_KEY_ID',
          disableSSL: 'false',
          endpoint: 's3.amazonaws.com',
          fromEnv: 'false',
          region: 'us-east-2',
          secretKeyKey: 'AWS_SECRET_ACCESS_KEY',
          secretName: 'aws-s3-creds',
        },
        Provider: 's3',
      };
      await request
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(200, artifactContent);
      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({
          accessKey: 'somevalue',
          endPoint: 's3.amazonaws.com',
          port: 443,
          region: 'us-east-2',
          secretKey: 'somevalue',
          useSSL: true,
        }),
      );
      expect(mockedS3Client).toBeCalledTimes(1);
      expect(mockedGetK8sSecret).toBeCalledTimes(2);
      expect(mockedGetK8sSecret).toHaveBeenNthCalledWith(
        1,
        'aws-s3-creds',
        'AWS_ACCESS_KEY_ID',
        `${namespace}`,
      );
      expect(mockedGetK8sSecret).toHaveBeenNthCalledWith(
        2,
        'aws-s3-creds',
        'AWS_SECRET_ACCESS_KEY',
        `${namespace}`,
      );
      expect(mockedGetK8sSecret).toBeCalledTimes(2);
    });

    it('responds with artifact if source is AWS S3, and creds are sourced from Provider Configs, and uses default namespace when no namespace is provided, as specified in ENV', async () => {
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      mockedGetK8sSecret.mockResolvedValue('somevalue');
      const mockedS3Client: Mock = MockS3Client as any;
      const namespace = 'notkubeflow';
      const configs = loadConfigs(argv, { FRONTEND_SERVER_NAMESPACE: namespace });
      app = new UIServer(configs);
      const request = requests(app.app);
      const providerInfo = {
        Params: {
          accessKeyKey: 'AWS_ACCESS_KEY_ID',
          disableSSL: 'false',
          endpoint: 's3.amazonaws.com',
          fromEnv: 'false',
          region: 'us-east-2',
          secretKeyKey: 'AWS_SECRET_ACCESS_KEY',
          secretName: 'aws-s3-creds',
        },
        Provider: 's3',
      };
      await request
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(200, artifactContent);
      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({
          accessKey: 'somevalue',
          endPoint: 's3.amazonaws.com',
          port: 443,
          region: 'us-east-2',
          secretKey: 'somevalue',
          useSSL: true,
        }),
      );
      expect(mockedS3Client).toBeCalledTimes(1);
      expect(mockedGetK8sSecret).toBeCalledTimes(2);
      expect(mockedGetK8sSecret).toHaveBeenNthCalledWith(
        1,
        'aws-s3-creds',
        'AWS_ACCESS_KEY_ID',
        `${namespace}`,
      );
      expect(mockedGetK8sSecret).toHaveBeenNthCalledWith(
        2,
        'aws-s3-creds',
        'AWS_SECRET_ACCESS_KEY',
        `${namespace}`,
      );
      expect(mockedGetK8sSecret).toBeCalledTimes(2);
    });

    it('responds with artifact if source is s3-compatible, and creds are sourced from Provider Configs', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      mockedGetK8sSecret.mockResolvedValue('someSecret');
      const configs = loadConfigs(argv, {
        AWS_S3_ENDPOINT: 'mys3.com',
      });
      app = new UIServer(configs);
      const request = requests(app.app);
      const providerInfo = {
        Params: {
          accessKeyKey: 'someSecret',
          disableSSL: 'false',
          endpoint: 'https://mys3.com',
          fromEnv: 'false',
          region: 'auto',
          secretKeyKey: 'someSecret',
          secretName: 'my-secret',
        },
        Provider: 's3',
      };
      // Provider Secret access is only permitted in the server's own namespace.
      const namespace = 'kubeflow';
      await request
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=${namespace}&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(200, artifactContent);
      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({
          accessKey: 'someSecret',
          endPoint: 'mys3.com',
          port: 443,
          region: 'auto',
          secretKey: 'someSecret',
          useSSL: true,
        }),
      );
      expect(mockedS3Client).toBeCalledTimes(1);
      expect(mockedGetK8sSecret).toBeCalledWith('my-secret', 'someSecret', `${namespace}`);
      expect(mockedGetK8sSecret).toBeCalledTimes(2);
    });

    it('responds with artifact if source is s3-compatible, and creds are sourced from Provider Configs, with endpoint port', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      mockedGetK8sSecret.mockResolvedValue('someSecret');
      const configs = loadConfigs(argv, {
        AWS_S3_ENDPOINT: 'mys3.ns.svc.cluster.local',
        AWS_S3_PORT: '1234',
      });
      app = new UIServer(configs);
      const request = requests(app.app);
      const providerInfo = {
        Params: {
          accessKeyKey: 'someSecret',
          disableSSL: 'false',
          endpoint: 'https://mys3.ns.svc.cluster.local:1234',
          fromEnv: 'false',
          region: 'auto',
          secretKeyKey: 'someSecret',
          secretName: 'my-secret',
        },
        Provider: 's3',
      };
      // Provider Secret access is only permitted in the server's own namespace.
      const namespace = 'kubeflow';
      await request
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=${namespace}&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(200, artifactContent);
      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({
          accessKey: 'someSecret',
          endPoint: 'mys3.ns.svc.cluster.local',
          port: 1234,
          region: 'auto',
          secretKey: 'someSecret',
          useSSL: true,
        }),
      );
      expect(mockedS3Client).toBeCalledTimes(1);
      expect(mockedGetK8sSecret).toBeCalledWith('my-secret', 'someSecret', `${namespace}`);
      expect(mockedGetK8sSecret).toBeCalledTimes(2);
    });

    it.each(['^.*$', '.*', '^.+$', '^[\\s\\S]*$'])(
      'rejects an unconfigured s3 provider endpoint despite broad domain regex %s (SSRF guard)',
      async (allowedDomain) => {
        const mockedS3Client: Mock = MockS3Client as any;
        const mockedGetK8sSecret: Mock = getK8sSecret as any;
        mockedGetK8sSecret.mockResolvedValue('someSecret');
        const configs = loadConfigs(argv, { ALLOWED_ARTIFACT_DOMAIN_REGEX: allowedDomain });
        app = new UIServer(configs);
        const request = requests(app.app);
        // Attacker points the object-store endpoint at a link-local host to
        // exfiltrate the response via the server (SSRF).
        const providerInfo = {
          Params: {
            accessKeyKey: 'someSecret',
            disableSSL: 'true',
            endpoint: 'http://169.254.169.254:80',
            fromEnv: 'false',
            region: 'auto',
            secretKeyKey: 'someSecret',
            secretName: 'my-secret',
          },
          Provider: 's3',
        };
        const namespace = 'kubeflow';
        await request
          .get(
            `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=${namespace}&providerInfo=${JSON.stringify(
              providerInfo,
            )}`,
          )
          .expect(400);
        // The outbound object-store fetch must never be constructed.
        expect(mockedS3Client).not.toBeCalled();
      },
    );

    it('rejects a non-string provider endpoint without constructing a client', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);
      const providerInfo = {
        Params: {
          endpoint: 123,
          fromEnv: 'false',
        },
        Provider: 's3',
      };

      await requests(app.app)
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(400, /endpoint must be a string/);

      expect(mockedS3Client).not.toBeCalled();
    });

    it.each([
      ['missing Params', { Provider: 's3' }],
      ['null Params', { Params: null, Provider: 's3' }],
      ['array Params', { Params: [], Provider: 's3' }],
    ])(
      'rejects provider info with %s without constructing a client',
      async (_name, providerInfo) => {
        const mockedS3Client: Mock = MockS3Client as any;
        const configs = loadConfigs(argv, {});
        app = new UIServer(configs);

        const response = await requests(app.app)
          .get(
            `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
              providerInfo,
            )}`,
          )
          .expect(400, /Invalid provider info/);

        expect(response.headers['content-type']).toMatch(/^text\/plain/);
        expect(response.headers['content-disposition']).toBe('attachment');
        expect(response.headers['x-content-type-options']).toBe('nosniff');
        expect(mockedS3Client).not.toBeCalled();
      },
    );

    it.each([undefined, null, false, 1, 'yes'])(
      'rejects invalid fromEnv value %j',
      async (fromEnv) => {
        const mockedS3Client: Mock = MockS3Client as any;
        const configs = loadConfigs(argv, {});
        app = new UIServer(configs);
        const providerInfo = { Params: { fromEnv }, Provider: 's3' };

        await requests(app.app)
          .get(
            `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
              providerInfo,
            )}`,
          )
          .expect(400, /fromEnv must be true or false/);

        expect(mockedS3Client).not.toBeCalled();
      },
    );

    it.each([
      ['http://s3.amazonaws.com', 'false'],
      ['https://s3.amazonaws.com', 'true'],
    ])(
      'rejects endpoint %s when disableSSL=%s conflicts with its scheme',
      async (endpoint, disableSSL) => {
        const mockedS3Client: Mock = MockS3Client as any;
        const configs = loadConfigs(argv, {});
        app = new UIServer(configs);
        const providerInfo = {
          Params: { endpoint, disableSSL, fromEnv: 'false' },
          Provider: 's3',
        };

        await requests(app.app)
          .get(
            `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
              providerInfo,
            )}`,
          )
          .expect(400, /AWS S3 provider endpoints must use HTTPS/);
        expect(mockedS3Client).not.toBeCalled();
      },
    );

    it('rejects disableSSL values outside Go boolean syntax before reading secrets', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      mockedGetK8sSecret.mockResolvedValue('someSecret');
      const configs = loadConfigs(argv, { AWS_S3_ENDPOINT: 'objects.example.com' });
      app = new UIServer(configs);
      const providerInfo = {
        Params: {
          accessKeyKey: 'accesskey',
          disableSSL: 'FaLsE',
          endpoint: 'HTTPS://objects.example.com',
          fromEnv: 'false',
          secretKeyKey: 'secretkey',
          secretName: 'store-credentials',
        },
        Provider: 's3',
      };

      await requests(app.app)
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(400, /Invalid boolean value for provider option disableSSL/);
      expect(mockedS3Client).not.toHaveBeenCalled();
      expect(mockedGetK8sSecret).not.toHaveBeenCalled();
    });

    it('rejects an insecure AWS endpoint even when its exact origin is allowlisted', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const configs = loadConfigs(argv, {
        ALLOWED_ARTIFACT_ENDPOINTS: 'http://s3.amazonaws.com',
      });
      app = new UIServer(configs);
      const providerInfo = {
        Params: {
          accessKeyKey: 'accesskey',
          disableSSL: 'true',
          endpoint: 'http://s3.amazonaws.com:80',
          fromEnv: 'false',
          secretKeyKey: 'secretkey',
          secretName: 'store-credentials',
        },
        Provider: 's3',
      };

      await requests(app.app)
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(400, /AWS S3 provider endpoints must use HTTPS/);

      expect(mockedS3Client).not.toBeCalled();
    });

    it.each([undefined, ''])(
      'rejects a conflicting TLS override when endpoint is %s',
      async (endpoint) => {
        const mockedS3Client: Mock = MockS3Client as any;
        const configs = loadConfigs(argv, {});
        app = new UIServer(configs);
        const providerInfo = {
          Params: { disableSSL: 'true', endpoint, fromEnv: 'false' },
          Provider: 's3',
        };

        await requests(app.app)
          .get(
            `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
              providerInfo,
            )}`,
          )
          .expect(400, /AWS S3 provider endpoints must use HTTPS/);
        expect(mockedS3Client).not.toBeCalled();
      },
    );

    it('allows an endpoint-less provider to upgrade an HTTP server endpoint to TLS', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      mockedGetK8sSecret.mockResolvedValue('someSecret');
      const configs = loadConfigs(argv, {
        AWS_S3_ENDPOINT: 'objects.example.com',
        AWS_SSL: 'false',
      });
      app = new UIServer(configs);
      const providerInfo = {
        Params: {
          accessKeyKey: 'accesskey',
          disableSSL: 'false',
          fromEnv: 'false',
          secretKeyKey: 'secretkey',
          secretName: 'store-credentials',
        },
        Provider: 's3',
      };

      await requests(app.app)
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(200, artifactContent);
      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({ endPoint: 'objects.example.com', useSSL: true }),
      );
    });

    it('rejects a minio provider endpoint that is not in the allowed domain (SSRF guard)', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      mockedGetK8sSecret.mockResolvedValue('someSecret');
      const configs = loadConfigs(argv, {
        ALLOWED_ARTIFACT_DOMAIN_REGEX: '^minio-service\\.kubeflow$',
      });
      app = new UIServer(configs);
      const request = requests(app.app);
      const providerInfo = {
        Params: {
          accessKeyKey: 'someSecret',
          disableSSL: 'true',
          endpoint: 'http://169.254.169.254:80',
          fromEnv: 'false',
          region: 'auto',
          secretKeyKey: 'someSecret',
          secretName: 'my-secret',
        },
        Provider: 'minio',
      };
      const namespace = 'kubeflow';
      await request
        .get(
          `/artifacts/get?source=minio&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=${namespace}&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(400);
      expect(mockedS3Client).not.toBeCalled();
    });

    it('allows a provider endpoint that exactly matches server configuration', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      mockedGetK8sSecret.mockResolvedValue('someSecret');
      const configs = loadConfigs(argv, {
        AWS_S3_ENDPOINT: 'mys3.ns.svc.cluster.local:1234',
      });
      app = new UIServer(configs);
      const request = requests(app.app);
      const providerInfo = {
        Params: {
          accessKeyKey: 'someSecret',
          disableSSL: 'false',
          endpoint: 'https://mys3.ns.svc.cluster.local:1234',
          fromEnv: 'false',
          region: 'auto',
          secretKeyKey: 'someSecret',
          secretName: 'my-secret',
        },
        Provider: 's3',
      };
      const namespace = 'kubeflow';
      await request
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=${namespace}&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(200, artifactContent);
      // The configured endpoint passes the guard and the client is constructed.
      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({
          accessKey: 'someSecret',
          endPoint: 'mys3.ns.svc.cluster.local',
          port: 1234,
          region: 'auto',
          secretKey: 'someSecret',
          useSSL: true,
        }),
      );
    });

    it('allows an official regional AWS S3 endpoint when AWS S3 is explicitly configured', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      mockedGetK8sSecret.mockResolvedValue('someSecret');
      const configs = loadConfigs(argv, { AWS_S3_ENDPOINT: 's3.amazonaws.com' });
      app = new UIServer(configs);
      const providerInfo = {
        Params: {
          accessKeyKey: 'accesskey',
          disableSSL: 'false',
          endpoint: 'https://s3.us-east-2.amazonaws.com',
          fromEnv: 'false',
          region: 'us-east-2',
          secretKeyKey: 'secretkey',
          secretName: 'aws-credentials',
        },
        Provider: 's3',
      };

      await requests(app.app)
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(200, artifactContent);

      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({
          endPoint: 's3.us-east-2.amazonaws.com',
          region: 'us-east-2',
        }),
      );
    });

    it('does not trust regional AWS endpoints from an implicit default', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);
      const providerInfo = {
        Params: {
          accessKeyKey: 'accesskey',
          disableSSL: 'false',
          endpoint: 'https://s3.us-east-2.amazonaws.com',
          fromEnv: 'false',
          secretKeyKey: 'secretkey',
          secretName: 'aws-credentials',
        },
        Provider: 's3',
      };

      const response = await requests(app.app)
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(400);
      expect(response.text).toContain(
        'Artifact store endpoint is not allowed: "https://s3.us-east-2.amazonaws.com". ALLOWED_ARTIFACT_ENDPOINTS is an operator-managed cluster setting.',
      );
      expect(mockedS3Client).not.toBeCalled();
    });

    it('allows an official AWS China endpoint when the China partition is configured', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      mockedGetK8sSecret.mockResolvedValue('someSecret');
      const configs = loadConfigs(argv, { AWS_S3_ENDPOINT: 's3.amazonaws.com.cn' });
      app = new UIServer(configs);
      const providerInfo = {
        Params: {
          accessKeyKey: 'accesskey',
          disableSSL: 'false',
          endpoint: 'https://s3.cn-north-1.amazonaws.com.cn',
          fromEnv: 'false',
          region: 'cn-north-1',
          secretKeyKey: 'secretkey',
          secretName: 'aws-credentials',
        },
        Provider: 's3',
      };

      await requests(app.app)
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(200, artifactContent);
      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({
          endPoint: 's3.cn-north-1.amazonaws.com.cn',
          region: 'cn-north-1',
        }),
      );
    });

    it('rejects a non-S3 AWS service hostname that contains an s3-like label', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);
      const providerInfo = {
        Params: {
          accessKeyKey: 'accesskey',
          disableSSL: 'false',
          endpoint: 'https://s3-attacker-123.us-east-1.elb.amazonaws.com',
          fromEnv: 'false',
          secretKeyKey: 'secretkey',
          secretName: 'aws-credentials',
        },
        Provider: 's3',
      };

      const response = await requests(app.app)
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(400);
      expect(response.text).toContain(
        'Artifact store endpoint is not allowed: "https://s3-attacker-123.us-east-1.elb.amazonaws.com". ALLOWED_ARTIFACT_ENDPOINTS is an operator-managed cluster setting.',
      );
      expect(mockedS3Client).not.toBeCalled();
    });

    it('requires an explicit allowlist entry for an AWS bucket-specific origin', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);
      const providerInfo = {
        Params: {
          accessKeyKey: 'accesskey',
          disableSSL: 'false',
          endpoint: 'https://tenant-bucket.s3.us-east-1.amazonaws.com',
          fromEnv: 'false',
          secretKeyKey: 'secretkey',
          secretName: 'aws-credentials',
        },
        Provider: 's3',
      };

      const response = await requests(app.app)
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(400);
      expect(response.text).toContain(
        'Artifact store endpoint is not allowed: "https://tenant-bucket.s3.us-east-1.amazonaws.com". ALLOWED_ARTIFACT_ENDPOINTS is an operator-managed cluster setting.',
      );
      expect(mockedS3Client).not.toBeCalled();
    });

    it('allows the stock SeaweedFS provider endpoint', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      mockedGetK8sSecret.mockResolvedValue('someSecret');
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);
      const providerInfo = {
        Params: {
          accessKeyKey: 'accesskey',
          disableSSL: 'true',
          endpoint: 'http://seaweedfs.kubeflow:9000',
          fromEnv: 'false',
          secretKeyKey: 'secretkey',
          secretName: 'minio-credentials',
        },
        Provider: 'minio',
      };

      await requests(app.app)
        .get(
          `/artifacts/get?source=minio&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(200, artifactContent);
      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({ endPoint: 'seaweedfs.kubeflow', port: 9000, useSSL: false }),
      );
    });

    it('allows a custom object-store origin only when the operator configured it', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      mockedGetK8sSecret.mockResolvedValue('someSecret');
      const configs = loadConfigs(argv, {
        ALLOWED_ARTIFACT_ENDPOINTS: 'https://objects.example.com:9443',
      });
      app = new UIServer(configs);
      const providerInfo = {
        Params: {
          accessKeyKey: 'accesskey',
          disableSSL: 'false',
          endpoint: 'https://objects.example.com:9443',
          fromEnv: 'false',
          region: 'auto',
          secretKeyKey: 'secretkey',
          secretName: 'store-credentials',
        },
        Provider: 's3',
      };

      await requests(app.app)
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(200, artifactContent);
      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({ endPoint: 'objects.example.com', port: 9443 }),
      );
    });

    it('rejects an endpoint with omitted disableSSL when only the HTTP origin is trusted', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      mockedGetK8sSecret.mockResolvedValue('someSecret');
      const configs = loadConfigs(argv, {
        AWS_S3_ENDPOINT: 'objects.example.com:9000',
        AWS_SSL: 'false',
      });
      app = new UIServer(configs);
      const providerInfo = {
        Params: {
          accessKeyKey: 'accesskey',
          endpoint: 'objects.example.com:9000',
          fromEnv: 'false',
          secretKeyKey: 'secretkey',
          secretName: 'store-credentials',
        },
        Provider: 's3',
      };

      const response = await requests(app.app)
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(400);
      expect(response.text).toContain(
        'Artifact store endpoint is not allowed: "https://objects.example.com:9000". ALLOWED_ARTIFACT_ENDPOINTS is an operator-managed cluster setting.',
      );
      expect(mockedS3Client).not.toBeCalled();
    });

    it('names only the origin of a rejected endpoint and directs the reader to their cluster operator', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const configs = loadConfigs(argv, {
        AWS_ACCESS_KEY_ID: 'server-key',
        AWS_SECRET_ACCESS_KEY: 'server-secret',
      });
      app = new UIServer(configs);
      const providerInfo = {
        Params: {
          disableSSL: 'false',
          endpoint: 'https://objects.example.com:9443/tenant-a/private-prefix',
          fromEnv: 'true',
        },
        Provider: 's3',
      };

      const response = await requests(app.app)
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(400);

      expect(response.text).toContain(
        'Artifact store endpoint is not allowed: "https://objects.example.com:9443". ' +
          'ALLOWED_ARTIFACT_ENDPOINTS is an operator-managed cluster setting.',
      );
      expect(response.text).toContain('ask your cluster operator to allow it');
      for (const pathSegment of ['tenant-a', 'private-prefix']) {
        expect(response.text).not.toContain(pathSegment);
      }
      expect(mockedS3Client).not.toHaveBeenCalled();
      expect(fromNodeProviderChain).not.toHaveBeenCalled();
      expect(getK8sSecret).not.toHaveBeenCalled();
    });

    it('names the requested origin, not the target of an operator endpoint rewrite', async () => {
      vi.stubEnv(
        'MINIO_ENDPOINT_REWRITE',
        'objects.example.com:9443=http://store-internal.corp:8333',
      );
      const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
      try {
        app = new UIServer(loadConfigs(argv, {}));
        const providerInfo = {
          Params: {
            disableSSL: 'false',
            endpoint: 'https://objects.example.com:9443',
            fromEnv: 'true',
          },
          Provider: 's3',
        };

        const response = await requests(app.app)
          .get(
            `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
              providerInfo,
            )}`,
          )
          .expect(400);

        expect(response.text).toContain(
          'Artifact store endpoint is not allowed: "https://objects.example.com:9443". ' +
            'ALLOWED_ARTIFACT_ENDPOINTS is an operator-managed cluster setting.',
        );
        expect(response.text).not.toContain('store-internal');
        expect(warn).toHaveBeenCalledWith(
          '[artifacts] rejected artifact store origin http://store-internal.corp:8333, rewritten from https://objects.example.com:9443',
        );
        expect(MockS3Client).not.toHaveBeenCalled();
        expect(getK8sSecret).not.toHaveBeenCalled();
      } finally {
        warn.mockRestore();
        vi.unstubAllEnvs();
      }
    });

    it('validates request TLS fields even when provider credentials come from env', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const configs = loadConfigs(argv, {
        AWS_ACCESS_KEY_ID: 'server-key',
        AWS_SECRET_ACCESS_KEY: 'server-secret',
      });
      app = new UIServer(configs);
      const providerInfo = {
        Params: {
          disableSSL: 'not-a-boolean',
          endpoint: 'http://169.254.169.254',
          fromEnv: 'true',
        },
        Provider: 's3',
      };

      await requests(app.app)
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(400, /Invalid boolean value for provider option disableSSL/);
      expect(mockedS3Client).not.toHaveBeenCalled();
      expect(fromNodeProviderChain).not.toHaveBeenCalled();
      expect(getK8sSecret).not.toHaveBeenCalled();
    });

    it('rejects an invalid secret-backed disableSSL value', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);
      const providerInfo = {
        Params: { disableSSL: 'yes', fromEnv: 'false' },
        Provider: 's3',
      };

      await requests(app.app)
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(400, /disableSSL.*(?:yes|must be a string)/);
      expect(mockedS3Client).not.toBeCalled();
    });

    it.each([true, 1, [], {}])(
      'rejects non-string secret-backed disableSSL value %j',
      async (disableSSL) => {
        const mockedS3Client: Mock = MockS3Client as any;
        const configs = loadConfigs(argv, {});
        app = new UIServer(configs);
        const providerInfo = {
          Params: { disableSSL, fromEnv: 'false' },
          Provider: 's3',
        };

        await requests(app.app)
          .get(
            `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${JSON.stringify(
              providerInfo,
            )}`,
          )
          .expect(400, /disableSSL.*(?:yes|must be a string)/);
        expect(mockedS3Client).not.toBeCalled();
      },
    );

    it('responds with artifact if source is gcs, and creds are sourced from Provider Configs', async () => {
      const artifactContent = 'hello world';
      const mockedGetGCSClient: Mock = getGCSClient as any;
      const mockedListGCSObjectNames: Mock = listGCSObjectNames as any;
      const mockedDownloadGCSObjectStream: Mock = downloadGCSObjectStream as any;
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      const client = { request: vi.fn() };
      mockedGetK8sSecret.mockResolvedValue('{"private_key":"testkey","client_email":"testemail"}');
      const stream = new PassThrough();
      stream.write(artifactContent);
      stream.end();
      mockedGetGCSClient.mockResolvedValueOnce(client);
      mockedListGCSObjectNames.mockResolvedValueOnce(['hello/world.txt']);
      mockedDownloadGCSObjectStream.mockResolvedValueOnce(stream);
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);
      const request = requests(app.app);
      const providerInfo = {
        Params: {
          fromEnv: 'false',
          secretName: 'someSecret',
          tokenKey: 'somekey',
        },
        Provider: 'gs',
      };
      // Provider Secret access is only permitted in the server's own namespace.
      const namespace = 'kubeflow';
      await request
        .get(
          `/artifacts/get?source=gcs&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=${namespace}&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(200, artifactContent + '\n');
      const expectedArg = {
        bucket: 'ml-pipeline',
        client,
        credentials: {
          client_email: 'testemail',
          private_key: 'testkey',
        },
        prefix: 'hello/world.txt',
        universeDomain: 'googleapis.com',
      };
      expect(mockedListGCSObjectNames).toBeCalledWith(expectedArg);
      expect(mockedDownloadGCSObjectStream).toBeCalledWith({
        bucket: 'ml-pipeline',
        client,
        credentials: {
          client_email: 'testemail',
          private_key: 'testkey',
        },
        objectName: 'hello/world.txt',
        universeDomain: 'googleapis.com',
      });
      expect(mockedGetGCSClient).toBeCalledWith(
        {
          client_email: 'testemail',
          private_key: 'testkey',
        },
        'googleapis.com',
      );
      expect(mockedGetK8sSecret).toBeCalledWith('someSecret', 'somekey', `${namespace}`);
      expect(mockedGetK8sSecret).toBeCalledTimes(1);
    });

    it('uses access_id=- and universe_domain GCS query settings', async () => {
      const mockedGetGCSClient: Mock = getGCSClient as any;
      const mockedListGCSObjectNames: Mock = listGCSObjectNames as any;
      const mockedDownloadGCSObjectStream: Mock = downloadGCSObjectStream as any;
      const stream = new PassThrough();
      stream.end('public artifact');
      mockedListGCSObjectNames.mockResolvedValueOnce(['hello/world.txt']);
      mockedDownloadGCSObjectStream.mockResolvedValueOnce(stream);
      app = new UIServer(
        loadConfigs(argv, { ALLOWED_GCS_UNIVERSE_DOMAINS: 'googleapis.com,example.com' }),
      );

      const providerInfo = {
        Params: { access_id: '-', fromEnv: 'true', universe_domain: 'example.com' },
        Provider: 'gs',
      };
      await requests(app.app)
        .get(
          `/artifacts/get?source=gcs&bucket=public-bucket&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${encodeURIComponent(
            JSON.stringify(providerInfo),
          )}`,
        )
        .expect(200, 'public artifact\n');

      expect(mockedGetGCSClient).not.toHaveBeenCalled();
      expect(mockedListGCSObjectNames).toHaveBeenCalledWith({
        anonymous: true,
        bucket: 'public-bucket',
        prefix: 'hello/world.txt',
        universeDomain: 'example.com',
      });
      expect(mockedDownloadGCSObjectStream).toHaveBeenCalledWith({
        anonymous: true,
        bucket: 'public-bucket',
        objectName: 'hello/world.txt',
        universeDomain: 'example.com',
      });
    });

    it('uses Go boolean syntax for anonymous GCS query settings', async () => {
      const mockedGetGCSClient: Mock = getGCSClient as any;
      const mockedListGCSObjectNames: Mock = listGCSObjectNames as any;
      const mockedDownloadGCSObjectStream: Mock = downloadGCSObjectStream as any;
      const stream = new PassThrough();
      stream.end('public artifact');
      mockedListGCSObjectNames.mockResolvedValueOnce(['hello/world.txt']);
      mockedDownloadGCSObjectStream.mockResolvedValueOnce(stream);
      app = new UIServer(
        loadConfigs(argv, { ALLOWED_GCS_UNIVERSE_DOMAINS: 'googleapis.com,example.com' }),
      );

      const providerInfo = {
        Params: { anonymous: '1', fromEnv: 'true', universe_domain: 'example.com' },
        Provider: 'gs',
      };
      await requests(app.app)
        .get(
          `/artifacts/get?source=gcs&bucket=public-bucket&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${encodeURIComponent(
            JSON.stringify(providerInfo),
          )}`,
        )
        .expect(200, 'public artifact\n');

      expect(mockedGetGCSClient).not.toHaveBeenCalled();
      expect(mockedListGCSObjectNames).toHaveBeenCalledWith({
        anonymous: true,
        bucket: 'public-bucket',
        prefix: 'hello/world.txt',
        universeDomain: 'example.com',
      });
    });

    it('rejects invalid GCS anonymous values before resolving ADC', async () => {
      const mockedGetGCSClient: Mock = getGCSClient as any;
      const mockedListGCSObjectNames: Mock = listGCSObjectNames as any;
      app = new UIServer(loadConfigs(argv, {}));

      const providerInfo = {
        Params: { anonymous: 'yes', fromEnv: 'true' },
        Provider: 'gs',
      };
      await requests(app.app)
        .get(
          `/artifacts/get?source=gcs&bucket=public-bucket&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${encodeURIComponent(
            JSON.stringify(providerInfo),
          )}`,
        )
        .expect(
          500,
          'Failed to download GCS file(s). Error: Error: Invalid boolean value for provider option anonymous: yes',
        );

      expect(mockedGetGCSClient).not.toHaveBeenCalled();
      expect(mockedListGCSObjectNames).not.toHaveBeenCalled();
    });

    it('rejects authenticated GCS access to a provider-selected universe', async () => {
      const mockedGetGCSClient: Mock = getGCSClient as any;
      const mockedListGCSObjectNames: Mock = listGCSObjectNames as any;
      const mockedDownloadGCSObjectStream: Mock = downloadGCSObjectStream as any;
      app = new UIServer(loadConfigs(argv, {}));

      const providerInfo = {
        Params: { fromEnv: 'true', universe_domain: 'attacker.example' },
        Provider: 'gs',
      };
      await requests(app.app)
        .get(
          `/artifacts/get?source=gcs&bucket=private-bucket&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${encodeURIComponent(
            JSON.stringify(providerInfo),
          )}`,
        )
        .expect(
          400,
          'GCS universe_domain "attacker.example" is not allowed. Add it to ALLOWED_GCS_UNIVERSE_DOMAINS and retry.',
        );

      expect(mockedGetGCSClient).not.toHaveBeenCalled();
      expect(mockedListGCSObjectNames).not.toHaveBeenCalled();
      expect(mockedDownloadGCSObjectStream).not.toHaveBeenCalled();
    });

    it('rejects anonymous alternate GCS universes by default before making a request', async () => {
      const mockedGetGCSClient: Mock = getGCSClient as any;
      const mockedListGCSObjectNames: Mock = listGCSObjectNames as any;
      const mockedDownloadGCSObjectStream: Mock = downloadGCSObjectStream as any;
      app = new UIServer(loadConfigs(argv, {}));

      const providerInfo = {
        Params: {
          anonymous: 'true',
          fromEnv: 'true',
          universe_domain: 'internal.svc.cluster.local',
        },
        Provider: 'gs',
      };
      await requests(app.app)
        .get(
          `/artifacts/get?source=gcs&bucket=public-bucket&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${encodeURIComponent(
            JSON.stringify(providerInfo),
          )}`,
        )
        .expect(
          400,
          'GCS universe_domain "internal.svc.cluster.local" is not allowed. Add it to ALLOWED_GCS_UNIVERSE_DOMAINS and retry.',
        );

      expect(mockedGetGCSClient).not.toHaveBeenCalled();
      expect(mockedListGCSObjectNames).not.toHaveBeenCalled();
      expect(mockedDownloadGCSObjectStream).not.toHaveBeenCalled();
    });

    it('applies the GCS universe allowlist to the implicit default universe', async () => {
      const mockedGetGCSClient: Mock = getGCSClient as any;
      const mockedListGCSObjectNames: Mock = listGCSObjectNames as any;
      app = new UIServer(loadConfigs(argv, { ALLOWED_GCS_UNIVERSE_DOMAINS: 'example.com' }));

      await requests(app.app)
        .get('/artifacts/get?source=gcs&bucket=private-bucket&key=hello%2Fworld.txt')
        .expect(
          400,
          'GCS universe_domain "googleapis.com" is not allowed. Add it to ALLOWED_GCS_UNIVERSE_DOMAINS and retry.',
        );

      expect(mockedGetGCSClient).not.toHaveBeenCalled();
      expect(mockedListGCSObjectNames).not.toHaveBeenCalled();
    });

    it('uses authenticated GCS access for an allowlisted alternate universe', async () => {
      const mockedGetGCSClient: Mock = getGCSClient as any;
      const mockedListGCSObjectNames: Mock = listGCSObjectNames as any;
      const mockedDownloadGCSObjectStream: Mock = downloadGCSObjectStream as any;
      const client = { request: vi.fn() };
      const stream = new PassThrough();
      stream.end('private artifact');
      mockedGetGCSClient.mockResolvedValueOnce(client);
      mockedListGCSObjectNames.mockResolvedValueOnce(['hello/world.txt']);
      mockedDownloadGCSObjectStream.mockResolvedValueOnce(stream);
      vi.mocked(getConfigMap).mockResolvedValueOnce([
        {
          data: {
            defaultPipelineRoot: 'gs://private-bucket?universe_domain=gdc.example',
          },
        },
        undefined,
      ]);
      app = new UIServer(
        loadConfigs(argv, { ALLOWED_GCS_UNIVERSE_DOMAINS: 'googleapis.com,gdc.example' }),
      );

      await requests(app.app)
        .get(
          '/artifacts/get?source=gcs&bucket=private-bucket&key=hello%2Fworld.txt&namespace=team-a',
        )
        .expect(200, 'private artifact\n');

      expect(mockedGetGCSClient).toHaveBeenCalledWith(undefined, 'gdc.example');
      expect(mockedListGCSObjectNames).toHaveBeenCalledWith({
        bucket: 'private-bucket',
        client,
        credentials: undefined,
        prefix: 'hello/world.txt',
        universeDomain: 'gdc.example',
      });
      expect(mockedDownloadGCSObjectStream).toHaveBeenCalledWith({
        bucket: 'private-bucket',
        client,
        credentials: undefined,
        objectName: 'hello/world.txt',
        universeDomain: 'gdc.example',
      });
    });

    it('retains anonymous GCS launcher settings for customer namespaces in direct mode', async () => {
      const mockedGetGCSClient: Mock = getGCSClient as any;
      const mockedListGCSObjectNames: Mock = listGCSObjectNames as any;
      const mockedDownloadGCSObjectStream: Mock = downloadGCSObjectStream as any;
      const stream = new PassThrough();
      stream.end('public artifact');
      mockedListGCSObjectNames.mockResolvedValueOnce(['hello/world.txt']);
      mockedDownloadGCSObjectStream.mockResolvedValueOnce(stream);
      vi.mocked(getConfigMap).mockResolvedValueOnce([
        {
          data: {
            defaultPipelineRoot: 'gs://public-bucket?anonymous=true&universe_domain=example.com',
          },
        },
        undefined,
      ]);
      app = new UIServer(
        loadConfigs(argv, { ALLOWED_GCS_UNIVERSE_DOMAINS: 'googleapis.com,example.com' }),
      );

      await requests(app.app)
        .get(
          '/artifacts/get?source=gcs&bucket=public-bucket&key=hello%2Fworld.txt&namespace=team-a',
        )
        .expect(200, 'public artifact\n');

      expect(mockedGetGCSClient).not.toHaveBeenCalled();
      expect(mockedListGCSObjectNames).toHaveBeenCalledWith({
        anonymous: true,
        bucket: 'public-bucket',
        prefix: 'hello/world.txt',
        universeDomain: 'example.com',
      });
    });

    it('rejects customer anonymous AWS TLS disabling in direct mode', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      vi.mocked(getConfigMap).mockResolvedValueOnce([
        {
          data: {
            defaultPipelineRoot: 's3://ml-pipeline?anonymous=true&disable_https=true',
          },
        },
        undefined,
      ]);
      app = new UIServer(
        loadConfigs(argv, {
          AWS_ACCESS_KEY_ID: 'central-aws-key',
          AWS_SECRET_ACCESS_KEY: 'central-aws-secret',
        }),
      );

      await requests(app.app)
        .get('/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=team-a')
        .expect(400, /AWS S3 provider endpoints must use HTTPS/);

      expect(mockedS3Client).not.toHaveBeenCalled();
      expect(getK8sSecret).not.toHaveBeenCalled();
      expect(fromNodeProviderChain).not.toHaveBeenCalled();
    });

    it('rejects customer-selected S3 endpoints instead of using the shared store', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      vi.mocked(getConfigMap).mockResolvedValueOnce([
        {
          data: {
            defaultPipelineRoot:
              's3://ml-pipeline?anonymous=true&endpoint=https%3A%2F%2Ftenant-store.example',
          },
        },
        undefined,
      ]);
      app = new UIServer(
        loadConfigs(argv, {
          AWS_ACCESS_KEY_ID: 'central-aws-key',
          AWS_SECRET_ACCESS_KEY: 'central-aws-secret',
        }),
      );

      await requests(app.app)
        .get('/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=team-a')
        .expect(400)
        .expect(/Custom S3-compatible endpoints require the namespace-isolated artifact proxy/);

      expect(mockedS3Client).not.toHaveBeenCalled();
    });

    it('rejects customer Secret policy instead of substituting shared credentials', async () => {
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      const mockedS3Client: Mock = MockS3Client as any;
      vi.mocked(getConfigMap).mockResolvedValueOnce([
        {
          data: {
            defaultPipelineRoot: 's3://ml-pipeline',
            providers: `
s3:
  default:
    credentials:
      fromEnv: false
      secretRef:
        secretName: tenant-store
        accessKeyKey: access-key
        secretKeyKey: secret-key
`,
          },
        },
        undefined,
      ]);
      app = new UIServer(
        loadConfigs(argv, {
          AWS_ACCESS_KEY_ID: 'central-aws-key',
          AWS_SECRET_ACCESS_KEY: 'central-aws-secret',
        }),
      );

      await requests(app.app)
        .get('/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=team-a')
        .expect(400)
        .expect(/Secret-backed S3 provider settings require the namespace-isolated artifact proxy/);

      expect(mockedGetK8sSecret).not.toHaveBeenCalled();
      expect(mockedS3Client).not.toHaveBeenCalled();
    });

    it('rejects malformed anonymous settings instead of using ambient credentials', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      vi.mocked(getConfigMap).mockResolvedValueOnce([
        {
          data: {
            defaultPipelineRoot: 's3://ml-pipeline?anonymous=bogus',
          },
        },
        undefined,
      ]);
      app = new UIServer(
        loadConfigs(argv, {
          AWS_ACCESS_KEY_ID: 'central-aws-key',
          AWS_SECRET_ACCESS_KEY: 'central-aws-secret',
        }),
      );

      await requests(app.app)
        .get('/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=team-a')
        .expect(400)
        .expect(/anonymous.*invalid value/i);

      expect(mockedS3Client).not.toHaveBeenCalled();
    });

    it('rejects customer authenticated AWS TLS disabling', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      vi.mocked(getConfigMap).mockResolvedValueOnce([
        {
          data: {
            defaultPipelineRoot: 's3://ml-pipeline?disable_https=true',
          },
        },
        undefined,
      ]);
      app = new UIServer(
        loadConfigs(argv, {
          AWS_ACCESS_KEY_ID: 'central-aws-key',
          AWS_SECRET_ACCESS_KEY: 'central-aws-secret',
        }),
      );

      await requests(app.app)
        .get('/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=team-a')
        .expect(400, /AWS S3 provider endpoints must use HTTPS/);

      expect(mockedS3Client).not.toHaveBeenCalled();
      expect(getK8sSecret).not.toHaveBeenCalled();
      expect(fromNodeProviderChain).not.toHaveBeenCalled();
    });

    it('rejects unsupported GCS provider options before resolving ADC', async () => {
      const mockedGetGCSClient: Mock = getGCSClient as any;
      const mockedListGCSObjectNames: Mock = listGCSObjectNames as any;
      app = new UIServer(loadConfigs(argv, {}));

      const providerInfo = {
        Params: { fromEnv: 'true', private_key_path: '/var/run/key.pem' },
        Provider: 'gs',
      };
      await requests(app.app)
        .get(
          `/artifacts/get?source=gcs&bucket=private-bucket&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${encodeURIComponent(
            JSON.stringify(providerInfo),
          )}`,
        )
        .expect(
          500,
          'Failed to download GCS file(s). Error: Error: Unsupported GCS artifact read option: private_key_path. Remove unsupported options and retry.',
        );

      expect(mockedGetGCSClient).not.toHaveBeenCalled();
      expect(mockedListGCSObjectNames).not.toHaveBeenCalled();
    });

    it('allows authenticated GCS access to the default universe', async () => {
      const mockedGetGCSClient: Mock = getGCSClient as any;
      const mockedListGCSObjectNames: Mock = listGCSObjectNames as any;
      const mockedDownloadGCSObjectStream: Mock = downloadGCSObjectStream as any;
      const client = { request: vi.fn() };
      const stream = new PassThrough();
      stream.end('private artifact');
      mockedGetGCSClient.mockResolvedValueOnce(client);
      mockedListGCSObjectNames.mockResolvedValueOnce(['hello/world.txt']);
      mockedDownloadGCSObjectStream.mockResolvedValueOnce(stream);
      app = new UIServer(loadConfigs(argv, {}));

      const providerInfo = {
        Params: { fromEnv: 'true', universe_domain: 'googleapis.com' },
        Provider: 'gs',
      };
      await requests(app.app)
        .get(
          `/artifacts/get?source=gcs&bucket=private-bucket&key=hello%2Fworld.txt&namespace=kubeflow&providerInfo=${encodeURIComponent(
            JSON.stringify(providerInfo),
          )}`,
        )
        .expect(200, 'private artifact\n');

      expect(mockedGetGCSClient).toHaveBeenCalledWith(undefined, 'googleapis.com');
      expect(mockedListGCSObjectNames).toHaveBeenCalledWith({
        bucket: 'private-bucket',
        client,
        credentials: undefined,
        prefix: 'hello/world.txt',
        universeDomain: 'googleapis.com',
      });
      expect(mockedDownloadGCSObjectStream).toHaveBeenCalledWith({
        bucket: 'private-bucket',
        client,
        credentials: undefined,
        objectName: 'hello/world.txt',
        universeDomain: 'googleapis.com',
      });
    });

    it('rejects browser-provided S3 Secret policy for a customer namespace (security)', async () => {
      // When the requested namespace is not the server's own namespace, the
      // UI must neither read the Secret nor substitute its central credentials.
      // See: https://github.com/kubeflow/pipelines/pull/12860
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      const configs = loadConfigs(argv, {
        AWS_ACCESS_KEY_ID: 'server-key',
        AWS_SECRET_ACCESS_KEY: 'server-secret',
      });
      app = new UIServer(configs);
      const request = requests(app.app);
      const providerInfo = {
        Params: {
          accessKeyKey: 'accesskey',
          disableSSL: 'false',
          endpoint: 'https://tenant-store.example.com',
          fromEnv: 'false',
          region: 'auto',
          secretKeyKey: 'secretkey',
          secretName: 'tenant-s3-creds',
        },
        Provider: 's3',
      };
      const namespace = 'my-user-namespace';
      await request
        .get(
          `/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=${namespace}&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(400)
        .expect(/namespace-isolated artifact proxy/);
      expect(mockedGetK8sSecret).not.toBeCalled();
    });

    it('rejects browser-provided GCS Secret policy for a customer namespace (security)', async () => {
      const mockedGetGCSClient: Mock = getGCSClient as any;
      const mockedListGCSObjectNames: Mock = listGCSObjectNames as any;
      const mockedDownloadGCSObjectStream: Mock = downloadGCSObjectStream as any;
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      const client = { request: vi.fn() };
      const stream = new PassThrough();
      stream.write('hello world');
      stream.end();
      mockedGetGCSClient.mockResolvedValueOnce(client);
      mockedListGCSObjectNames.mockResolvedValueOnce(['hello/world.txt']);
      mockedDownloadGCSObjectStream.mockResolvedValueOnce(stream);
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);
      const request = requests(app.app);
      const providerInfo = {
        Params: {
          fromEnv: 'false',
          secretName: 'tenant-gcs-creds',
          tokenKey: 'somekey',
        },
        Provider: 'gs',
      };
      const namespace = 'my-user-namespace';
      await request
        .get(
          `/artifacts/get?source=gcs&bucket=ml-pipeline&key=hello%2Fworld.txt&namespace=${namespace}&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(400)
        .expect(/namespace-isolated artifact proxy/);
      expect(mockedGetK8sSecret).not.toBeCalled();
      expect(mockedGetGCSClient).not.toBeCalled();
    });

    it('responds with partial s3 artifact if peek=5 flag is set', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const configs = loadConfigs(argv, {
        AWS_ACCESS_KEY_ID: 'aws123',
        AWS_SECRET_ACCESS_KEY: 'awsSecret123',
      });
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt&peek=5')
        .expect(200, artifactContent.slice(0, 5));
      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({
          accessKey: 'aws123',
          endPoint: 's3.amazonaws.com',
          region: 'us-east-1',
          secretKey: 'awsSecret123',
          useSSL: true,
        }),
      );
      expect(mockedS3Client).toBeCalledTimes(1);
    });

    it('responds with a s3 artifact from bucket in non-default region if source=s3', async () => {
      const mockedS3Client: Mock = MockS3Client as any;
      const configs = loadConfigs(argv, {
        AWS_ACCESS_KEY_ID: 'aws123',
        AWS_SECRET_ACCESS_KEY: 'awsSecret123',
        AWS_REGION: 'eu-central-1',
      });
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/artifacts/get?source=s3&bucket=ml-pipeline&key=hello%2Fworld.txt')
        .expect(200, artifactContent);
      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({
          accessKey: 'aws123',
          endPoint: 's3.amazonaws.com',
          region: 'eu-central-1',
          secretKey: 'awsSecret123',
          useSSL: true,
        }),
      );
    });

    it.each([
      ['https://files.example/reports/', 'https://files.example/reports/report.txt'],
      ['https://files.example/', 'https://files.example/reports/report.txt'],
      ['https://files.example/reports', 'https://files.example/reports/report.txt'],
      ['https://files.example/reports//', 'https://files.example/reports//report.txt'],
      ['https://files.example/reports///', 'https://files.example/reports///report.txt'],
      ['https://files.example//', 'https://files.example//report.txt'],
      ['  https://files.example/reports/  ', 'https://files.example/reports/report.txt'],
      [
        'https://files.example/caf%C3%A9%20reports/',
        'https://files.example/caf%C3%A9%20reports/report.txt',
      ],
      ['https://files.example/100%25/', 'https://files.example/100%25/report.txt'],
      ['https://files.example/A%26B%3FC%23D/', 'https://files.example/A%26B%3FC%23D/report.txt'],
      ['https://files.example/%252e%252e/', 'https://files.example/%252e%252e/report.txt'],
      ['https://files.example/%250A/', 'https://files.example/%250A/report.txt'],
      ['http://files.example:8080/reports/', 'http://files.example:8080/reports/report.txt'],
      ['https://files.example/reports/', 'https://files.example/reports/A%26B%3FC%23D.csv'],
      ['https://files.example/reports/', 'https://files.example/reports/caf%C3%A9%20report.txt'],
    ])('reads persisted HTTP URI within %s: %s', async (base, uri) => {
      const content = 'migrated HTTP artifact';
      mockedFetch.mockResolvedValueOnce({ body: toWebStream(content) });
      app = new UIServer(loadConfigs(argv, { HTTP_BASE_URL: base }));
      const location = parseArtifactFileLocation(uri);
      const route = Apis.buildReadFileUrl({ path: location.path, isDownload: true });
      await requests(app.app).get(`/${route}`).expect(200, content);
      expect(mockedFetch).toHaveBeenCalledWith(uri, { headers: {}, redirect: 'manual' });
    });

    it.each([
      ['http', 'files.example', 'reports/report.txt'],
      ['https', 'other.example', 'reports/report.txt'],
      ['https', 'files.example:444', 'reports/report.txt'],
      ['https', 'files.example', 'reports-other/report.txt'],
      ['https', 'files.example', 'private/report.txt'],
      ['https', 'files.example', 'reports/../private/report.txt'],
      ['https', 'files.example@other.example', 'reports/report.txt'],
      ['https', 'files.example/path', 'reports/report.txt'],
      ['https', 'files.example', 'reports/..\\private/report.txt'],
    ])(
      'rejects HTTP origin/path outside the configured base: %s %s %s',
      async (source, bucket, key) => {
        mockedFetch.mockClear();
        app = new UIServer(loadConfigs(argv, { HTTP_BASE_URL: 'https://files.example/reports/' }));
        await requests(app.app).get('/artifacts/get').query({ source, bucket, key }).expect(400);
        expect(mockedFetch).not.toHaveBeenCalled();
      },
    );

    it.each([
      ['https://files.example/reports//', 'reports/report.txt'],
      ['https://files.example/reports///', 'reports//report.txt'],
      ['https://files.example//', 'report.txt'],
    ])('preserves repeated trailing slashes in the HTTP base: %s', async (base, key) => {
      app = new UIServer(loadConfigs(argv, { HTTP_BASE_URL: base }));
      await requests(app.app)
        .get('/artifacts/get')
        .query({ source: 'https', bucket: 'files.example', key })
        .expect(400);
      expect(mockedFetch).not.toHaveBeenCalled();
    });

    it.each([
      'https://user:password@files.example/reports/',
      'https://files.example/reports/?token=secret',
      'https://files.example/reports/#fragment',
      'file://files.example/reports/',
      '//https://files.example/reports/',
      'https:///files.example/reports/',
      'https:////files.example/reports/',
    ])('rejects invalid HTTP base configuration without fetching: %s', async (base) => {
      mockedFetch.mockClear();
      app = new UIServer(loadConfigs(argv, { HTTP_BASE_URL: base }));
      const response = await requests(app.app)
        .get('/artifacts/get')
        .query({ source: 'https', bucket: 'files.example', key: 'reports/report.txt' })
        .expect(400);
      expect(response.text).toContain('HTTP_BASE_URL');
      expect(response.text).not.toContain(base);
      expect(mockedFetch).not.toHaveBeenCalled();
    });

    describe.each([
      ['absolute', 'https://files.example/', 'files.example'],
      ['gateway', 'files.example/', 'dataset'],
    ])('invalid original %s HTTP base paths', (form, prefix, bucket) => {
      it.each([
        'archive/../reports/',
        'archive/%2e%2e/reports/',
        'archive/%2E%2E/reports/',
        'archive/..%2freports/',
        'reports/./',
        'reports/%2e/',
        'archive\\..\\reports/',
        'archive/%5c../reports/',
        'reports/%invalid/',
        're\tports/',
        're\nports/',
        're\rports/',
        'reports/?',
        'reports/#',
      ])('rejects %j without fetching', async (path) => {
        app = new UIServer(loadConfigs(argv, { HTTP_BASE_URL: `${prefix}${path}` }));
        await requests(app.app)
          .get('/artifacts/get')
          .query({ source: 'https', bucket, key: 'reports/report.txt' })
          .expect(400);
        expect(mockedFetch).not.toHaveBeenCalled();
      });

      it.each(['%00', '%09', '%0A', '%0D', '%1F', '%7F'])(
        'rejects the decoded ASCII control in %s before fetching',
        async (encodedControl) => {
          const basePath = `reports/${encodedControl}/`;
          app = new UIServer(loadConfigs(argv, { HTTP_BASE_URL: `${prefix}${basePath}` }));
          const uriKey = form === 'absolute' ? `${basePath}report.txt` : 'report.txt';
          await requests(app.app)
            .get('/artifacts/get')
            .query({ source: 'https', bucket, key: decodeURIComponent(uriKey), uriKey })
            .expect(
              400,
              form === 'absolute'
                ? 'Invalid HTTP artifact URL. Check HTTP_BASE_URL and the artifact origin/path.'
                : 'Invalid HTTP artifact path',
            );
          expect(mockedFetch).not.toHaveBeenCalled();
        },
      );
    });

    it.each([
      [
        'files.example/caf%C3%A9%20reports/',
        'https://files.example/caf%C3%A9%20reports/dataset/report.txt',
      ],
      ['files.example/100%25/', 'https://files.example/100%25/dataset/report.txt'],
      ['files.example/A%26B%3FC%23D/', 'https://files.example/A%26B%3FC%23D/dataset/report.txt'],
      ['files.example/%252e%252e/', 'https://files.example/%252e%252e/dataset/report.txt'],
      ['files.example/%250A/', 'https://files.example/%250A/dataset/report.txt'],
      [
        ' /files.example/archive//reports/ ',
        'https://files.example/archive//reports/dataset/report.txt',
      ],
    ])('preserves the configured gateway path in %s', async (base, uri) => {
      mockedFetch.mockResolvedValueOnce({ body: toWebStream('gateway artifact') });
      app = new UIServer(loadConfigs(argv, { HTTP_BASE_URL: base }));
      await requests(app.app)
        .get('/artifacts/get')
        .query({ source: 'https', bucket: 'dataset', key: 'report.txt' })
        .expect(200, 'gateway artifact');
      expect(mockedFetch).toHaveBeenCalledWith(uri, { headers: {}, redirect: 'manual' });
    });

    it.each([
      'https://other.example/reports/file',
      'https://files.example/private/file',
      'https://files.example/reports/%2e%2e%2fprivate/file',
    ])('rejects redirects outside an absolute HTTP base: %s', async (destination) => {
      mockedFetch.mockResolvedValueOnce({
        status: 302,
        headers: new Map([['location', destination]]),
        body: toWebStream(''),
      });
      app = new UIServer(loadConfigs(argv, { HTTP_BASE_URL: 'https://files.example/reports/' }));
      await requests(app.app)
        .get('/artifacts/get')
        .query({ source: 'https', bucket: 'files.example', key: 'reports/report.txt' })
        .expect(400, 'HTTP artifact URL or redirect is outside the HTTP_BASE_URL origin/path.');
      expect(mockedFetch).toHaveBeenCalledTimes(1);
    });

    it.each([
      'https://other.example/reports/file',
      'https://files.example/private/file',
      'https://files.example/reports/%2e%2e%2fprivate/file',
    ])('rejects scheme-less gateway redirects outside the base: %s', async (destination) => {
      mockedFetch.mockResolvedValueOnce({
        status: 302,
        headers: new Map([['location', destination]]),
        body: toWebStream(''),
      });
      app = new UIServer(loadConfigs(argv, { HTTP_BASE_URL: 'files.example/reports/' }));
      await requests(app.app)
        .get('/artifacts/get')
        .query({ source: 'https', bucket: 'dataset', key: 'report.txt' })
        .expect(400, 'HTTP artifact URL or redirect is outside the HTTP_BASE_URL origin/path.');
      expect(mockedFetch).toHaveBeenCalledTimes(1);
    });

    it.each([
      ['http', 'https://files.example/private/file'],
      ['https', 'https://files.example/private/file'],
      ['https', 'http://files.example/reports/file'],
      ['http', 'https://files.example:8443/reports/file'],
      ['http', 'https://files.example./private/file'],
    ])('keeps the gateway boundary for source=%s and redirect=%s', async (source, destination) => {
      mockedFetch.mockResolvedValueOnce({
        status: 302,
        headers: new Map([['location', destination]]),
        body: toWebStream(''),
      });
      mockedFetch.mockResolvedValueOnce({ body: toWebStream('unexpected artifact') });
      app = new UIServer(
        loadConfigs(argv, {
          HTTP_BASE_URL: 'files.example/reports/',
          ALLOWED_ARTIFACT_REDIRECT_ORIGINS: new URL(destination).origin,
        }),
      );
      await requests(app.app)
        .get('/artifacts/get')
        .query({ source, bucket: 'dataset', key: 'file' })
        .expect(400, 'HTTP artifact URL or redirect is outside the HTTP_BASE_URL origin/path.');
      expect(mockedFetch).toHaveBeenCalledTimes(1);
    });

    it('allows an in-base TLS upgrade and strips origin-bound headers', async () => {
      const destination = 'https://files.example/reports/signed/file';
      mockedFetch.mockResolvedValueOnce({
        status: 302,
        headers: new Map([['location', destination]]),
        body: toWebStream(''),
      });
      mockedFetch.mockResolvedValueOnce({ body: toWebStream('signed artifact') });
      app = new UIServer(
        loadConfigs(argv, {
          HTTP_BASE_URL: 'files.example/reports/',
          HTTP_AUTHORIZATION_KEY: 'Authorization',
          HTTP_AUTHORIZATION_DEFAULT_VALUE: 'gateway-token',
        }),
      );
      await requests(app.app)
        .get('/artifacts/get')
        .query({ source: 'http', bucket: 'dataset', key: 'file' })
        .expect(200, 'signed artifact');
      expect(mockedFetch).toHaveBeenLastCalledWith(destination, {
        headers: {},
        redirect: 'manual',
      });
    });

    it('preserves the exact origin of an absolute HTTP base on redirects', async () => {
      mockedFetch.mockResolvedValueOnce({
        status: 302,
        headers: new Map([['location', 'https://files.example/reports/file']]),
        body: toWebStream(''),
      });
      mockedFetch.mockResolvedValueOnce({ body: toWebStream('unexpected artifact') });
      app = new UIServer(loadConfigs(argv, { HTTP_BASE_URL: 'http://files.example/reports/' }));
      await requests(app.app)
        .get('/artifacts/get')
        .query({ source: 'http', bucket: 'files.example', key: 'reports/file' })
        .expect(400, 'HTTP artifact URL or redirect is outside the HTTP_BASE_URL origin/path.');
      expect(mockedFetch).toHaveBeenCalledTimes(1);
    });

    it('rejects a downgrade after the gateway upgrades to HTTPS', async () => {
      for (const scheme of ['https', 'http']) {
        mockedFetch.mockResolvedValueOnce({
          status: 302,
          headers: new Map([['location', `${scheme}://files.example/reports/file`]]),
          body: toWebStream(''),
        });
      }
      mockedFetch.mockResolvedValueOnce({ body: toWebStream('unexpected artifact') });
      app = new UIServer(loadConfigs(argv, { HTTP_BASE_URL: 'files.example/reports/' }));
      await requests(app.app)
        .get('/artifacts/get')
        .query({ source: 'http', bucket: 'dataset', key: 'file' })
        .expect(400, 'HTTP artifact URL or redirect is outside the HTTP_BASE_URL origin/path.');
      expect(mockedFetch).toHaveBeenCalledTimes(2);
    });

    it('does not treat a domain regex as permission for cross-origin redirects', async () => {
      mockedFetch.mockResolvedValueOnce({
        status: 302,
        headers: new Map([['location', 'https://cdn.host/signed/file']]),
        body: toWebStream(''),
      });
      app = new UIServer(
        loadConfigs(argv, {
          HTTP_BASE_URL: 'allowed.host/',
          ALLOWED_ARTIFACT_DOMAIN_REGEX: '^(allowed|cdn)\\.host$',
        }),
      );
      await requests(app.app)
        .get('/artifacts/get')
        .query({ source: 'https', bucket: 'dataset', key: 'file' })
        .expect(400, 'HTTP artifact URL or redirect is outside the HTTP_BASE_URL origin/path.');
      expect(mockedFetch).toHaveBeenCalledTimes(1);
    });

    it('follows a redirect inside a scheme-less gateway base path', async () => {
      mockedFetch.mockResolvedValueOnce({
        status: 302,
        headers: new Map([['location', '/reports/signed/file']]),
        body: toWebStream(''),
      });
      mockedFetch.mockResolvedValueOnce({ body: toWebStream('signed artifact') });
      app = new UIServer(loadConfigs(argv, { HTTP_BASE_URL: 'files.example/reports/' }));
      await requests(app.app)
        .get('/artifacts/get')
        .query({ source: 'https', bucket: 'dataset', key: 'file' })
        .expect(200, 'signed artifact');
      expect(mockedFetch).toHaveBeenLastCalledWith('https://files.example/reports/signed/file', {
        headers: {},
        redirect: 'manual',
      });
    });

    it.each([
      ['files.example/reports//', 'https://files.example/reports//dataset/file'],
      ['files.example//', 'https://files.example//dataset/file'],
    ])('preserves a scheme-less base with repeated trailing slashes: %s', async (base, uri) => {
      mockedFetch.mockResolvedValueOnce({ body: toWebStream('gateway artifact') });
      app = new UIServer(loadConfigs(argv, { HTTP_BASE_URL: base }));
      await requests(app.app)
        .get('/artifacts/get')
        .query({ source: 'https', bucket: 'dataset', key: 'file' })
        .expect(200, 'gateway artifact');
      expect(mockedFetch).toHaveBeenCalledWith(uri, { headers: {}, redirect: 'manual' });
    });

    it.each([
      ['https://files.example/reports//', 'reports//report.txt', '/reports/redirected.txt'],
      ['https://files.example/reports///', 'reports///report.txt', '/reports//redirected.txt'],
      ['https://files.example//', '/report.txt', '/redirected.txt'],
    ])(
      'rejects redirects that collapse repeated base slashes: %s',
      async (base, key, destination) => {
        mockedFetch.mockResolvedValueOnce({
          status: 302,
          headers: new Map([['location', destination]]),
          body: toWebStream(''),
        });
        app = new UIServer(loadConfigs(argv, { HTTP_BASE_URL: base }));
        await requests(app.app)
          .get('/artifacts/get')
          .query({ source: 'https', bucket: 'files.example', key })
          .expect(400, 'HTTP artifact URL or redirect is outside the HTTP_BASE_URL origin/path.');
        expect(mockedFetch).toHaveBeenCalledTimes(1);
      },
    );

    it('rejects credentials in an HTTP redirect before fetching it', async () => {
      mockedFetch.mockResolvedValueOnce({
        status: 302,
        headers: new Map([['location', 'https://user:password@files.example/reports/file']]),
        body: toWebStream(''),
      });
      app = new UIServer(loadConfigs(argv, { HTTP_BASE_URL: 'https://files.example/reports/' }));
      await requests(app.app)
        .get('/artifacts/get')
        .query({ source: 'https', bucket: 'files.example', key: 'reports/file' })
        .expect(400, 'HTTP artifact URL or redirect is outside the HTTP_BASE_URL origin/path.');
      expect(mockedFetch).toHaveBeenCalledTimes(1);
    });

    it('keeps domain-regex enforcement with a matching absolute HTTP base', async () => {
      mockedFetch.mockClear();
      app = new UIServer(
        loadConfigs(argv, {
          HTTP_BASE_URL: 'https://files.example/reports/',
          ALLOWED_ARTIFACT_DOMAIN_REGEX: '^other$',
        }),
      );
      await requests(app.app)
        .get('/artifacts/get')
        .query({ source: 'https', bucket: 'files.example', key: 'reports/file' })
        .expect(500, 'Domain not allowed.');
      expect(mockedFetch).not.toHaveBeenCalled();
    });

    it('supports the HTTP path download route within an absolute base', async () => {
      mockedFetch.mockResolvedValueOnce({ body: toWebStream('path download') });
      app = new UIServer(loadConfigs(argv, { HTTP_BASE_URL: 'https://files.example/reports/' }));
      await requests(app.app)
        .get('/artifacts/https/files.example/reports/file.txt')
        .expect(200, 'path download');
      expect(mockedFetch).toHaveBeenCalledWith('https://files.example/reports/file.txt', {
        headers: {},
        redirect: 'manual',
      });
    });

    it.each([
      ['https://files.example/reports/', 'reports/report.txt', '/reports/redirected.txt'],
      ['https://files.example/reports//', 'reports//report.txt', '/reports//redirected.txt'],
      ['https://files.example//', '/report.txt', 'https://files.example//redirected.txt'],
    ])(
      'follows an in-base HTTP redirect with an additional domain restriction: %s',
      async (base, key, destination) => {
        mockedFetch.mockResolvedValueOnce({
          status: 302,
          headers: new Map([['location', destination]]),
          body: toWebStream(''),
        });
        mockedFetch.mockResolvedValueOnce({ body: toWebStream('redirected') });
        app = new UIServer(
          loadConfigs(argv, {
            HTTP_BASE_URL: base,
            ALLOWED_ARTIFACT_DOMAIN_REGEX: '^files\\.example$',
          }),
        );
        await requests(app.app)
          .get('/artifacts/get')
          .query({ source: 'https', bucket: 'files.example', key })
          .expect(200, 'redirected');
        expect(mockedFetch).toHaveBeenCalledTimes(2);
        expect(mockedFetch).toHaveBeenLastCalledWith(new URL(destination, base).toString(), {
          headers: {},
          redirect: 'manual',
        });
      },
    );

    it('responds with a http artifact if source=http', async () => {
      const artifactContent = 'hello world';
      mockedFetch.mockImplementationOnce((url: string, opts: any) =>
        url === 'http://foo.bar/ml-pipeline/hello/world.txt'
          ? Promise.resolve({
              buffer: () => Promise.resolve(artifactContent),
              body: toWebStream(artifactContent),
            })
          : Promise.reject('Unable to retrieve http artifact.'),
      );
      const configs = loadConfigs(argv, {
        HTTP_BASE_URL: 'foo.bar/',
      });
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/artifacts/get?source=http&bucket=ml-pipeline&key=hello%2Fworld.txt')
        .expect(200, artifactContent);
      expect(mockedFetch).toBeCalledWith('http://foo.bar/ml-pipeline/hello/world.txt', {
        headers: {},
        redirect: 'manual',
      });
    });

    it('preserves a raw HTTP archive filename because HTTP responses are not extracted', async () => {
      mockedFetch.mockImplementationOnce(() =>
        Promise.resolve({
          body: toWebStream('raw archive bytes'),
        }),
      );
      const configs = loadConfigs(argv, {
        HTTP_BASE_URL: 'foo.bar/',
      });
      app = new UIServer(configs);

      const response = await requests(app.app)
        .get('/artifacts/get?source=http&bucket=ml-pipeline&key=hello%2Fworld.gz')
        .expect(200, 'raw archive bytes');

      expect(response.headers['content-disposition']).toBe(
        'attachment; filename="world.gz"; filename*=UTF-8\'\'world.gz',
      );
    });

    it.each(['metadata', 'files.example'])(
      'rejects http artifact host %s without a configured base',
      async (bucket) => {
        mockedFetch.mockClear();
        const configs = loadConfigs(argv, {});
        app = new UIServer(configs);

        const request = requests(app.app);
        await request
          .get(`/artifacts/get?source=http&bucket=${bucket}&key=latest%2Fmeta-data`)
          .expect(
            400,
            'HTTP artifact base URL is not configured. Set HTTP_BASE_URL to an approved artifact base.',
          );
        expect(mockedFetch).not.toHaveBeenCalled();
      },
    );

    it('treats http artifact key metacharacters as path data', async () => {
      const artifactContent = 'hello world';
      mockedFetch.mockImplementationOnce((url: string, opts: any) =>
        url === 'http://foo.bar/ml-pipeline/hello%3Ftoken=secret%23frag'
          ? Promise.resolve({
              buffer: () => Promise.resolve(artifactContent),
              body: toWebStream(artifactContent),
            })
          : Promise.reject('Unable to retrieve http artifact.'),
      );
      const configs = loadConfigs(argv, {
        HTTP_BASE_URL: 'foo.bar/',
      });
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get(
          '/artifacts/get?source=http&bucket=ml-pipeline&key=hello%3Ftoken%3Dsecret%23frag&uriKey=hello%253Ftoken%3Dsecret%2523frag',
        )
        .expect(200, artifactContent);
      expect(mockedFetch).toBeCalledWith('http://foo.bar/ml-pipeline/hello%3Ftoken=secret%23frag', {
        headers: {},
        redirect: 'manual',
      });
    });

    it('rejects markerless HTTP keys containing decoded query or fragment delimiters', async () => {
      mockedFetch.mockClear();
      app = new UIServer(loadConfigs(argv, { HTTP_BASE_URL: 'foo.bar/' }));

      await requests(app.app)
        .get('/artifacts/get?source=http&bucket=ml-pipeline&key=hello%3Ftoken')
        .expect(
          400,
          'Artifact path has malformed or noncanonical URI encoding. Use the canonical artifact URI and retry.',
        );
      await requests(app.app)
        .get('/artifacts/get?source=http&bucket=ml-pipeline&key=hello%23fragment')
        .expect(
          400,
          'Artifact path has malformed or noncanonical URI encoding. Use the canonical artifact URI and retry.',
        );
      expect(mockedFetch).not.toHaveBeenCalled();
    });

    it('fetches the exact escaped HTTP artifact identity that was authorized', async () => {
      const artifactContent = 'escaped path identity';
      mockedFetch.mockImplementationOnce((url: string, opts: any) =>
        url === 'http://foo.bar/ml-pipeline/reports/A%26B%3FC%23D.csv'
          ? Promise.resolve({
              buffer: () => Promise.resolve(artifactContent),
              body: toWebStream(artifactContent),
            })
          : Promise.reject(`Unexpected HTTP artifact URL: ${url}`),
      );
      app = new UIServer(loadConfigs(argv, { HTTP_BASE_URL: 'foo.bar/' }));

      await requests(app.app)
        .get(
          '/artifacts/get?source=http&bucket=ml-pipeline&key=reports%2FA%26B%3FC%23D.csv&uriKey=reports%2FA%2526B%253FC%2523D.csv',
        )
        .expect(200, artifactContent);
      expect(mockedFetch).toHaveBeenCalledWith(
        'http://foo.bar/ml-pipeline/reports/A%26B%3FC%23D.csv',
        { headers: {}, redirect: 'manual' },
      );
    });

    it.each([
      ['parent directory segments', '..%2F..%2Fadmin'],
      ['backslash directory segments', '..%5C..%5Cadmin'],
    ])('rejects http artifact keys with %s', async (_description, key) => {
      mockedFetch.mockClear();
      const configs = loadConfigs(argv, {
        HTTP_BASE_URL: 'internal.example/artifacts/',
      });
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get(`/artifacts/get?source=http&bucket=ml-pipeline&key=${key}`)
        .expect(400, 'Invalid HTTP artifact path');
      expect(mockedFetch).not.toHaveBeenCalled();
    });

    it('keeps double-encoded path navigation inside the artifact root', async () => {
      const artifactContent = 'encoded path data';
      const safeUrl =
        'http://internal.example/artifacts/ml-pipeline/%252e%252e%252f%252e%252e%252fadmin';
      mockedFetch.mockImplementationOnce((url: string) =>
        url === safeUrl
          ? Promise.resolve({ body: toWebStream(artifactContent) })
          : Promise.reject(`unexpected fetch to ${url}`),
      );
      app = new UIServer(
        loadConfigs(argv, {
          HTTP_BASE_URL: 'internal.example/artifacts/',
        }),
      );

      await requests(app.app)
        .get(
          '/artifacts/get?source=http&bucket=ml-pipeline&key=%252e%252e%252f%252e%252e%252fadmin',
        )
        .expect(200, artifactContent);
      expect(mockedFetch).toHaveBeenCalledWith(safeUrl, {
        headers: {},
        redirect: 'manual',
      });
    });

    it('responds with partial http artifact if peek=5 flag is set', async () => {
      const artifactContent = 'hello world';
      const mockedFetch: Mock = fetch as any;
      mockedFetch.mockImplementationOnce((url: string, opts: any) =>
        url === 'http://foo.bar/ml-pipeline/hello/world.txt'
          ? Promise.resolve({
              buffer: () => Promise.resolve(artifactContent),
              body: toWebStream(artifactContent),
            })
          : Promise.reject('Unable to retrieve http artifact.'),
      );
      const configs = loadConfigs(argv, {
        HTTP_BASE_URL: 'foo.bar/',
      });
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/artifacts/get?source=http&bucket=ml-pipeline&key=hello%2Fworld.txt&peek=5')
        .expect(200, artifactContent.slice(0, 5));
      expect(mockedFetch).toBeCalledWith('http://foo.bar/ml-pipeline/hello/world.txt', {
        headers: {},
        redirect: 'manual',
      });
    });

    it('does not follow an http redirect that leaves the allowlist', async () => {
      // The allowed host answers with a 3xx pointing at the link-local
      // metadata service. fetch auto-follows redirects, so without per-hop
      // re-validation the handler would fetch the internal target and stream
      // its response back. Model real fetch semantics: a non-manual call
      // follows the redirect, a manual call surfaces the 3xx instead.
      const allowedUrl = 'http://allowed.host/ml-pipeline/hello/world.txt';
      const internalUrl = 'http://169.254.169.254/latest/meta-data/';
      mockedFetch.mockImplementation((url: string, opts: any) => {
        if (url === allowedUrl) {
          if (opts?.redirect === 'manual') {
            return Promise.resolve({
              status: 302,
              headers: new Map([['location', internalUrl]]),
              body: toWebStream(''),
            });
          }
          // Auto-follow: real fetch would end up at the internal target.
          return Promise.resolve({ status: 200, headers: new Map(), body: toWebStream('SECRET') });
        }
        return Promise.resolve({ status: 200, headers: new Map(), body: toWebStream('SECRET') });
      });
      const configs = loadConfigs(argv, {
        ALLOWED_ARTIFACT_DOMAIN_REGEX: '^allowed\\.host$',
        HTTP_BASE_URL: 'allowed.host/',
      });
      app = new UIServer(configs);

      const request = requests(app.app);
      const res = await request
        .get('/artifacts/get?source=http&bucket=ml-pipeline&key=hello%2Fworld.txt')
        .expect(500);
      expect(res.text).toBe('Domain not allowed.');
      expect(res.headers['content-type']).toMatch(/^text\/plain/);
      expect(res.headers['content-disposition']).toBe('attachment');
      expect(res.headers['x-content-type-options']).toBe('nosniff');
      expect(res.text).not.toContain('SECRET');
      // The internal target is never fetched.
      expect(mockedFetch).not.toHaveBeenCalledWith(internalUrl, expect.anything());
    });

    it('follows an http redirect that stays within the allowlist', async () => {
      // Artifact stores that hand out signed URLs / CDN links rely on 3xx. A
      // redirect whose target is still on an allowed host must be followed and
      // its body streamed back.
      mockedFetch.mockClear();
      const firstUrl = 'http://allowed.host/ml-pipeline/hello/world.txt';
      const redirectedUrl = 'http://allowed.host/signed/hello/world.txt';
      const artifactContent = 'redirected body';
      mockedFetch.mockImplementation((url: string) => {
        if (url === firstUrl) {
          return Promise.resolve({
            status: 302,
            headers: new Map([['location', redirectedUrl]]),
            body: toWebStream(''),
          });
        }
        if (url === redirectedUrl) {
          return Promise.resolve({
            status: 200,
            headers: new Map(),
            body: toWebStream(artifactContent),
          });
        }
        return Promise.reject(`unexpected fetch to ${url}`);
      });
      const configs = loadConfigs(argv, {
        ALLOWED_ARTIFACT_DOMAIN_REGEX: '^allowed\\.host$',
        HTTP_AUTHORIZATION_DEFAULT_VALUE: 'same-origin-token',
        HTTP_AUTHORIZATION_KEY: 'Authorization',
        HTTP_BASE_URL: 'allowed.host/',
      });
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/artifacts/get?source=http&bucket=ml-pipeline&key=hello%2Fworld.txt')
        .expect(200, artifactContent);
      expect(mockedFetch).toHaveBeenCalledWith(redirectedUrl, {
        headers: { Authorization: 'same-origin-token' },
        redirect: 'manual',
      });
    });

    it('strips configured authorization when an http redirect changes origin', async () => {
      mockedFetch.mockClear();
      const firstUrl = 'https://allowed.host/ml-pipeline/hello/world.txt';
      const redirectedUrl = 'https://cdn.host/signed/hello/world.txt';
      const artifactContent = 'redirected body';
      mockedFetch.mockImplementation((url: string) => {
        if (url === firstUrl) {
          return Promise.resolve({
            status: 302,
            headers: new Map([['location', redirectedUrl]]),
            body: toWebStream(''),
          });
        }
        if (url === redirectedUrl) {
          return Promise.resolve({
            status: 200,
            headers: new Map(),
            body: toWebStream(artifactContent),
          });
        }
        return Promise.reject(`unexpected fetch to ${url}`);
      });
      const configs = loadConfigs(argv, {
        ALLOWED_ARTIFACT_DOMAIN_REGEX: '^(allowed|cdn)\\.host$',
        ALLOWED_ARTIFACT_REDIRECT_ORIGINS: 'https://cdn.host',
        HTTP_AUTHORIZATION_DEFAULT_VALUE: 'cross-origin-secret',
        HTTP_AUTHORIZATION_KEY: 'Authorization',
        HTTP_BASE_URL: 'allowed.host/',
      });
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/artifacts/get?source=https&bucket=ml-pipeline&key=hello%2Fworld.txt')
        .expect(200, artifactContent);
      expect(mockedFetch).toHaveBeenNthCalledWith(1, firstUrl, {
        headers: { Authorization: 'cross-origin-secret' },
        redirect: 'manual',
      });
      expect(mockedFetch).toHaveBeenNthCalledWith(2, redirectedUrl, {
        headers: {},
        redirect: 'manual',
      });
    });

    it('stops after too many http redirects within the allowlist', async () => {
      // Redirect loop that never leaves the allowlist must still be bounded.
      mockedFetch.mockClear();
      mockedFetch.mockImplementation(() =>
        Promise.resolve({
          status: 302,
          headers: new Map([['location', 'http://allowed.host/loop/next']]),
          body: toWebStream(''),
        }),
      );
      const configs = loadConfigs(argv, {
        ALLOWED_ARTIFACT_DOMAIN_REGEX: '^allowed\\.host$',
        HTTP_BASE_URL: 'allowed.host/',
      });
      app = new UIServer(configs);

      const request = requests(app.app);
      const res = await request
        .get('/artifacts/get?source=http&bucket=ml-pipeline&key=hello%2Fworld.txt')
        .expect(500);
      expect(res.text).toBe('Too many redirects while retrieving artifact');
    });

    it('returns a controlled error when a redirect location is malformed', async () => {
      // An allowed host can answer with an unparseable Location header; that
      // must surface as a 500, not an unhandled exception.
      mockedFetch.mockClear();
      const firstUrl = 'http://allowed.host/ml-pipeline/hello/world.txt';
      mockedFetch.mockImplementation((url: string) => {
        if (url === firstUrl) {
          return Promise.resolve({
            status: 302,
            headers: new Map([['location', 'http://[']]),
            body: toWebStream(''),
          });
        }
        return Promise.reject(`unexpected fetch to ${url}`);
      });
      const configs = loadConfigs(argv, {
        ALLOWED_ARTIFACT_DOMAIN_REGEX: '^allowed\\.host$',
        HTTP_BASE_URL: 'allowed.host/',
      });
      app = new UIServer(configs);

      const request = requests(app.app);
      const res = await request
        .get('/artifacts/get?source=http&bucket=ml-pipeline&key=hello%2Fworld.txt')
        .expect(500);
      expect(res.text).toBe('Invalid redirect location while retrieving artifact');
    });

    it('responds with a https artifact if source=https', async () => {
      const artifactContent = 'hello world';
      mockedFetch.mockImplementationOnce((url: string, opts: any) =>
        url === 'https://foo.bar/ml-pipeline/hello/world.txt' &&
        opts.headers.Authorization === 'someToken'
          ? Promise.resolve({
              buffer: () => Promise.resolve(artifactContent),
              body: toWebStream(artifactContent),
            })
          : Promise.reject('Unable to retrieve http artifact.'),
      );
      const configs = loadConfigs(argv, {
        HTTP_AUTHORIZATION_DEFAULT_VALUE: 'someToken',
        HTTP_AUTHORIZATION_KEY: 'Authorization',
        HTTP_BASE_URL: 'foo.bar/',
      });
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/artifacts/get?source=https&bucket=ml-pipeline&key=hello%2Fworld.txt')
        .expect(200, artifactContent);
      expect(mockedFetch).toBeCalledWith('https://foo.bar/ml-pipeline/hello/world.txt', {
        headers: {
          Authorization: 'someToken',
        },
        redirect: 'manual',
      });
    });

    it('responds with a https artifact using the inherited header if source=https and http authorization key is provided.', async () => {
      const artifactContent = 'hello world';
      mockedFetch.mockImplementationOnce((url: string, _opts: any) =>
        url === 'https://foo.bar/ml-pipeline/hello/world.txt'
          ? Promise.resolve({
              buffer: () => Promise.resolve(artifactContent),
              body: toWebStream(artifactContent),
            })
          : Promise.reject('Unable to retrieve http artifact.'),
      );
      const configs = loadConfigs(argv, {
        HTTP_AUTHORIZATION_KEY: 'Authorization',
        HTTP_BASE_URL: 'foo.bar/',
      });
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/artifacts/get?source=https&bucket=ml-pipeline&key=hello%2Fworld.txt')
        .set('Authorization', 'inheritedToken')
        .expect(200, artifactContent);
      expect(mockedFetch).toBeCalledWith('https://foo.bar/ml-pipeline/hello/world.txt', {
        headers: {
          Authorization: 'inheritedToken',
        },
        redirect: 'manual',
      });
    });

    it('responds with a gcs artifact if source=gcs', async () => {
      const artifactContent = 'hello world';
      const mockedGetGCSClient: Mock = getGCSClient as any;
      const mockedListGCSObjectNames: Mock = listGCSObjectNames as any;
      const mockedDownloadGCSObjectStream: Mock = downloadGCSObjectStream as any;
      const client = { request: vi.fn() };
      const stream = new PassThrough();
      stream.write(artifactContent);
      stream.end();
      mockedGetGCSClient.mockResolvedValueOnce(client);
      mockedListGCSObjectNames.mockResolvedValueOnce(['hello/world.txt']);
      mockedDownloadGCSObjectStream.mockResolvedValueOnce(stream);
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/artifacts/get?source=gcs&bucket=ml-pipeline&key=hello%2Fworld.txt')
        .expect(200, artifactContent + '\n');
      expect(mockedGetGCSClient).toBeCalledWith(undefined, 'googleapis.com');
      expect(mockedListGCSObjectNames).toBeCalledWith({
        bucket: 'ml-pipeline',
        client,
        credentials: undefined,
        prefix: 'hello/world.txt',
        universeDomain: 'googleapis.com',
      });
      expect(mockedDownloadGCSObjectStream).toBeCalledWith({
        bucket: 'ml-pipeline',
        client,
        credentials: undefined,
        objectName: 'hello/world.txt',
        universeDomain: 'googleapis.com',
      });
    });

    it('preserves binary path-based GCS downloads and leaves them untyped', async () => {
      const mockedGetGCSClient: Mock = getGCSClient as any;
      const mockedListGCSObjectNames: Mock = listGCSObjectNames as any;
      const mockedDownloadGCSObjectStream: Mock = downloadGCSObjectStream as any;
      const client = { request: vi.fn() };
      const stream = new PassThrough();
      const artifactContent = Buffer.from([0x20, 0x00, 0xff, 0x0a]);
      stream.end(artifactContent);
      mockedGetGCSClient.mockResolvedValueOnce(client);
      mockedListGCSObjectNames.mockResolvedValueOnce(['hello/world.txt']);
      mockedDownloadGCSObjectStream.mockResolvedValueOnce(stream);
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      const response = await requests(app.app)
        .get('/artifacts/gcs/ml-pipeline/hello/world.txt')
        .buffer(true)
        .parse((incoming, callback) => {
          const chunks: Buffer[] = [];
          incoming.on('data', (chunk) => chunks.push(Buffer.from(chunk)));
          incoming.on('end', () => callback(null, Buffer.concat(chunks)));
          incoming.on('error', callback);
        })
        .expect(200);

      expect(response.body).toEqual(artifactContent);
      expect(response.headers['content-type']).toBeUndefined();
      expect(response.headers['content-disposition']).toBe(
        'attachment; filename="world.txt"; filename*=UTF-8\'\'world.txt',
      );
      expect(response.headers['x-content-type-options']).toBe('nosniff');
    });

    it('responds with a partial gcs artifact if peek=5 is set', async () => {
      const artifactContent = 'hello world';
      const mockedGetGCSClient: Mock = getGCSClient as any;
      const mockedListGCSObjectNames: Mock = listGCSObjectNames as any;
      const mockedDownloadGCSObjectStream: Mock = downloadGCSObjectStream as any;
      const client = { request: vi.fn() };
      const stream = new PassThrough();
      stream.end(artifactContent);
      mockedGetGCSClient.mockResolvedValueOnce(client);
      mockedListGCSObjectNames.mockResolvedValueOnce(['hello/world.txt']);
      mockedDownloadGCSObjectStream.mockResolvedValueOnce(stream);
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/artifacts/get?source=gcs&bucket=ml-pipeline&key=hello%2Fworld.txt&peek=5')
        .expect(200, artifactContent.slice(0, 5));
      expect(mockedGetGCSClient).toBeCalledWith(undefined, 'googleapis.com');
      expect(mockedListGCSObjectNames).toBeCalledWith({
        bucket: 'ml-pipeline',
        client,
        credentials: undefined,
        prefix: 'hello/world.txt',
        universeDomain: 'googleapis.com',
      });
      expect(mockedDownloadGCSObjectStream).toBeCalledWith({
        bucket: 'ml-pipeline',
        client,
        credentials: undefined,
        objectName: 'hello/world.txt',
        universeDomain: 'googleapis.com',
      });
    });

    it('returns a controlled error when a GCS preview stream fails', async () => {
      const mockedGetGCSClient: Mock = getGCSClient as any;
      const mockedListGCSObjectNames: Mock = listGCSObjectNames as any;
      const mockedDownloadGCSObjectStream: Mock = downloadGCSObjectStream as any;
      const client = { request: vi.fn() };
      mockedGetGCSClient.mockResolvedValueOnce(client);
      mockedListGCSObjectNames.mockResolvedValueOnce(['hello/world.txt']);
      mockedDownloadGCSObjectStream.mockImplementationOnce(async () => {
        const stream = new PassThrough();
        setImmediate(() => stream.destroy(new Error('storage connection reset')));
        return stream;
      });
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      await requests(app.app)
        .get('/artifacts/get?source=gcs&bucket=ml-pipeline&key=hello%2Fworld.txt&peek=5')
        .expect(500, 'Failed to download GCS file(s). Error: Error: storage connection reset');
    });

    it('responds with concatenated gcs artifacts for wildcard keys and reuses one auth client', async () => {
      const mockedGetGCSClient: Mock = getGCSClient as any;
      const mockedListGCSObjectNames: Mock = listGCSObjectNames as any;
      const mockedDownloadGCSObjectStream: Mock = downloadGCSObjectStream as any;
      const client = { request: vi.fn() };
      const streamA = new PassThrough();
      const streamB = new PassThrough();
      streamA.end('hello');
      streamB.end('world');
      mockedGetGCSClient.mockResolvedValueOnce(client);
      mockedListGCSObjectNames.mockResolvedValueOnce([
        'hello/world-1.txt',
        'hello/world-2.txt',
        'hello/not-a-match.log',
      ]);
      mockedDownloadGCSObjectStream.mockResolvedValueOnce(streamA);
      mockedDownloadGCSObjectStream.mockResolvedValueOnce(streamB);
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/artifacts/get?source=gcs&bucket=ml-pipeline&key=hello%2Fworld-*.txt')
        .expect(200, 'hello\nworld\n');
      expect(mockedGetGCSClient).toBeCalledTimes(1);
      expect(mockedListGCSObjectNames).toBeCalledWith({
        bucket: 'ml-pipeline',
        client,
        credentials: undefined,
        prefix: 'hello/world-',
        universeDomain: 'googleapis.com',
      });
      expect(mockedDownloadGCSObjectStream).toHaveBeenNthCalledWith(1, {
        bucket: 'ml-pipeline',
        client,
        credentials: undefined,
        objectName: 'hello/world-1.txt',
        universeDomain: 'googleapis.com',
      });
      expect(mockedDownloadGCSObjectStream).toHaveBeenNthCalledWith(2, {
        bucket: 'ml-pipeline',
        client,
        credentials: undefined,
        objectName: 'hello/world-2.txt',
        universeDomain: 'googleapis.com',
      });
    });

    it('responds with a volume artifact if source=volume', async () => {
      const artifactContent = 'hello world';
      const tempPath = path.join(mkTempDir(), 'content');
      fs.writeFileSync(tempPath, artifactContent);

      vi.spyOn(serverInfo, 'getHostPod').mockImplementation(() =>
        Promise.resolve([
          {
            spec: {
              containers: [
                {
                  volumeMounts: [
                    {
                      name: 'artifact',
                      mountPath: path.dirname(tempPath),
                      subPath: 'subartifact',
                    },
                  ],
                  name: 'ml-pipeline-ui',
                },
              ],
              volumes: [
                {
                  name: 'artifact',
                  persistentVolumeClaim: {
                    claimName: 'artifact_pvc',
                  },
                },
              ],
            },
          } as any,
          undefined,
        ]),
      );

      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/artifacts/get?source=volume&bucket=artifact&key=subartifact/content')
        .expect(200, artifactContent);
    });

    it('responds with a partial volume artifact if peek=5 is set', async () => {
      const artifactContent = 'hello world';
      const tempPath = path.join(mkTempDir(), 'content');
      fs.writeFileSync(tempPath, artifactContent);

      vi.spyOn(serverInfo, 'getHostPod').mockImplementation(() =>
        Promise.resolve([
          {
            spec: {
              containers: [
                {
                  volumeMounts: [
                    {
                      name: 'artifact',
                      mountPath: path.dirname(tempPath),
                    },
                  ],
                  name: 'ml-pipeline-ui',
                },
              ],
              volumes: [
                {
                  name: 'artifact',
                  persistentVolumeClaim: {
                    claimName: 'artifact_pvc',
                  },
                },
              ],
            },
          } as any,
          undefined,
        ]),
      );

      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get(`/artifacts/get?source=volume&bucket=artifact&key=content&peek=5`)
        .expect(200, artifactContent.slice(0, 5));
    });

    it('rejects volume artifact paths that leave the mounted volume', async () => {
      vi.spyOn(serverInfo, 'getHostPod').mockImplementation(() =>
        Promise.resolve([
          {
            spec: {
              containers: [
                {
                  volumeMounts: [
                    {
                      name: 'artifact',
                      mountPath: mkTempDir(),
                    },
                  ],
                  name: 'ml-pipeline-ui',
                },
              ],
              volumes: [
                {
                  name: 'artifact',
                  persistentVolumeClaim: {
                    claimName: 'artifact_pvc',
                  },
                },
              ],
            },
          } as any,
          undefined,
        ]),
      );

      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/artifacts/get?source=volume&bucket=artifact&key=..%2Fsecret')
        .expect(404, 'Failed to open volume.');
    });

    it('rejects volume artifacts that are symlinks outside the mounted volume', async () => {
      const volumePath = mkTempDir();
      const outsidePath = path.join(mkTempDir(), 'secret');
      fs.writeFileSync(outsidePath, 'outside secret');
      fs.symlinkSync(outsidePath, path.join(volumePath, 'leak'));
      vi.spyOn(serverInfo, 'getHostPod').mockResolvedValue([
        {
          spec: {
            containers: [
              {
                volumeMounts: [{ name: 'artifact', mountPath: volumePath }],
                name: 'ml-pipeline-ui',
              },
            ],
            volumes: [{ name: 'artifact', persistentVolumeClaim: { claimName: 'artifact_pvc' } }],
          },
        } as any,
        undefined,
      ]);

      app = new UIServer(loadConfigs(argv, {}));
      await requests(app.app)
        .get('/artifacts/get?source=volume&bucket=artifact&key=leak')
        .expect(404, 'Failed to open volume.');
    });

    it('rejects volume artifacts below a symlinked directory outside the mount', async () => {
      const volumePath = mkTempDir();
      const outsideDirectory = mkTempDir();
      fs.writeFileSync(path.join(outsideDirectory, 'secret'), 'outside secret');
      fs.symlinkSync(outsideDirectory, path.join(volumePath, 'escape'));
      vi.spyOn(serverInfo, 'getHostPod').mockResolvedValue([
        {
          spec: {
            containers: [
              {
                volumeMounts: [{ name: 'artifact', mountPath: volumePath }],
                name: 'ml-pipeline-ui',
              },
            ],
            volumes: [{ name: 'artifact', persistentVolumeClaim: { claimName: 'artifact_pvc' } }],
          },
        } as any,
        undefined,
      ]);

      app = new UIServer(loadConfigs(argv, {}));
      await requests(app.app)
        .get('/artifacts/get?source=volume&bucket=artifact&key=escape%2Fsecret')
        .expect(404, 'Failed to open volume.');
    });

    it('allows volume artifact symlinks whose targets remain inside the mount', async () => {
      const volumePath = mkTempDir();
      const targetPath = path.join(volumePath, 'content');
      fs.writeFileSync(targetPath, 'inside content');
      fs.symlinkSync(targetPath, path.join(volumePath, 'link'));
      vi.spyOn(serverInfo, 'getHostPod').mockResolvedValue([
        {
          spec: {
            containers: [
              {
                volumeMounts: [{ name: 'artifact', mountPath: volumePath }],
                name: 'ml-pipeline-ui',
              },
            ],
            volumes: [{ name: 'artifact', persistentVolumeClaim: { claimName: 'artifact_pvc' } }],
          },
        } as any,
        undefined,
      ]);

      app = new UIServer(loadConfigs(argv, {}));
      await requests(app.app)
        .get('/artifacts/get?source=volume&bucket=artifact&key=link')
        .expect(200, 'inside content');
    });

    it('responds error with a not exist volume', async () => {
      vi.spyOn(serverInfo, 'getHostPod').mockImplementation(() =>
        Promise.resolve([
          {
            metadata: {
              name: 'ml-pipeline-ui',
            },
            spec: {
              containers: [
                {
                  volumeMounts: [
                    {
                      name: 'artifact',
                      mountPath: '/foo/bar/path',
                    },
                  ],
                  name: 'ml-pipeline-ui',
                },
              ],
              volumes: [
                {
                  name: 'artifact',
                  persistentVolumeClaim: {
                    claimName: 'artifact_pvc',
                  },
                },
              ],
            },
          } as any,
          undefined,
        ]),
      );

      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get(`/artifacts/get?source=volume&bucket=notexist&key=content`)
        .expect(404, 'Failed to open volume.');
    });

    it('responds error with a not exist volume mount path if source=volume', async () => {
      vi.spyOn(serverInfo, 'getHostPod').mockImplementation(() =>
        Promise.resolve([
          {
            metadata: {
              name: 'ml-pipeline-ui',
            },
            spec: {
              containers: [
                {
                  volumeMounts: [
                    {
                      name: 'artifact',
                      mountPath: '/foo/bar/path',
                      subPath: 'subartifact',
                    },
                  ],
                  name: 'ml-pipeline-ui',
                },
              ],
              volumes: [
                {
                  name: 'artifact',
                  persistentVolumeClaim: {
                    claimName: 'artifact_pvc',
                  },
                },
              ],
            },
          } as any,
          undefined,
        ]),
      );

      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get(`/artifacts/get?source=volume&bucket=artifact&key=notexist/config`)
        .expect(404, 'Failed to open volume.');
    });

    it('responds error with a not exist volume mount artifact if source=volume', async () => {
      vi.spyOn(serverInfo, 'getHostPod').mockImplementation(() =>
        Promise.resolve([
          {
            spec: {
              containers: [
                {
                  volumeMounts: [
                    {
                      name: 'artifact',
                      mountPath: '/foo/bar',
                      subPath: 'subartifact',
                    },
                  ],
                  name: 'ml-pipeline-ui',
                },
              ],
              volumes: [
                {
                  name: 'artifact',
                  persistentVolumeClaim: {
                    claimName: 'artifact_pvc',
                  },
                },
              ],
            },
          } as any,
          undefined,
        ]),
      );

      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      const request = requests(app.app);
      const response = await request
        .get(`/artifacts/get?source=volume&bucket=artifact&key=subartifact/notxist.csv`)
        .expect(500, 'Failed to open volume.');
      expect(response.headers['content-type']).toMatch(/^text\/plain/);
      expect(response.headers['content-disposition']).toBe('attachment');
      expect(response.headers['x-content-type-options']).toBe('nosniff');
    });

    it('rejects keys longer than 1024 characters', async () => {
      const configs = loadConfigs(argv, {
        AWS_ACCESS_KEY_ID: 'aws123',
        AWS_SECRET_ACCESS_KEY: 'awsSecret123',
      });
      app = new UIServer(configs);
      const request = requests(app.start());
      const response = await request
        .get(
          '/artifacts/get?source=s3&namespace=test&peek=256&bucket=ml-pipeline&key=' +
            'a'.repeat(1025),
        )
        .expect(500, 'Object key too long');
      expect(response.headers['content-type']).toMatch(/^text\/plain/);
      expect(response.headers['content-disposition']).toBe('attachment');
      expect(response.headers['x-content-type-options']).toBe('nosniff');
    });

    // KFP v2 stores some output artifacts as object-store directories
    // (prefixes) instead of single objects. When the user clicks download on
    // one, getObject fails with NoSuchKey and the handler falls back to
    // packaging the contents of the prefix as a .tar.gz. See
    // https://github.com/kubeflow/pipelines/issues/7809.
    describe('directory artifact fallback', () => {
      const minioConfigEnv = {
        MINIO_ACCESS_KEY: 'minio',
        MINIO_HOST: 'seaweedfs',
        MINIO_NAMESPACE: 'kubeflow',
        MINIO_PORT: '9000',
        MINIO_SECRET_KEY: 'minio123',
        MINIO_SSL: 'false',
      };

      function makeNoSuchKeyError(): Error {
        return Object.assign(new Error('The specified key does not exist.'), {
          code: 'NoSuchKey',
        });
      }

      function mockS3ForDirectory(fileContents: Record<string, string>) {
        const mockedS3Client = MockS3Client as any;
        mockedS3Client.mockImplementation(function () {
          return {
            getObject: async (bucket: string, key: string) => {
              if (bucket !== 'ml-pipeline') {
                throw new Error(`unexpected bucket ${bucket}`);
              }
              if (key in fileContents) {
                const objStream = new PassThrough();
                objStream.end(fileContents[key]);
                return objStream;
              }
              throw makeNoSuchKeyError();
            },
            listPage: async (_bucket: string, prefix: string) => ({
              objects: Object.entries(fileContents)
                .filter(([key]) => key.startsWith(prefix))
                .map(([name, content]) => ({ name, size: content.length })),
              isTruncated: false,
              nextContinuationToken: '',
            }),
          };
        });
      }

      async function readTarGzEntries(buffer: Buffer): Promise<Map<string, Buffer>> {
        const extract = tar.extract();
        const entries = new Map<string, Buffer>();
        return new Promise((resolve, reject) => {
          extract.on('entry', (header, stream, next) => {
            const chunks: Uint8Array[] = [];
            stream.on('data', (chunk: Uint8Array) => chunks.push(chunk));
            stream.on('end', () => {
              entries.set(header.name, Buffer.concat(chunks));
              next();
            });
            stream.on('error', reject);
            stream.resume();
          });
          extract.on('finish', () => resolve(entries));
          extract.on('error', reject);
          // Write the gunzipped tar bytes directly into the extract stream
          // rather than piping through a PassThrough — newer @types/node and
          // older @types/tar-stream disagree on the WritableStream shape, and
          // pipe() trips that mismatch.
          extract.end(zlib.gunzipSync(buffer));
        });
      }

      function captureBinaryResponse(req: requests.Test): requests.Test {
        return req.buffer(true).parse((response: any, callback: any) => {
          const chunks: Uint8Array[] = [];
          let settled = false;
          const complete = (error: Error | null, body?: Buffer) => {
            if (settled) return;
            settled = true;
            callback(error, body);
          };
          response.on('data', (chunk: Uint8Array) => chunks.push(chunk));
          response.on('end', () => complete(null, Buffer.concat(chunks)));
          response.on('aborted', () => complete(new Error('Artifact response was aborted.')));
          response.on('close', () => complete(new Error('Artifact response closed early.')));
          response.on('error', (error: Error) => complete(error));
        });
      }

      it.each([
        ['directory preview', '&peek=256'],
        ['directory download', ''],
      ])('serves an empty %s 404 as plain text', async (_name, querySuffix) => {
        mockS3ForDirectory({});
        const configs = loadConfigs(argv, minioConfigEnv);
        app = new UIServer(configs);

        const request = requests(app.app);
        const response = await request
          .get(
            `/artifacts/get?source=minio&bucket=ml-pipeline&key=%3Cscript%3Ealert(1)%3C%2Fscript%3E${querySuffix}`,
          )
          .expect(404);

        expect(response.headers['content-type']).toMatch(/^text\/plain/);
        expect(response.headers['x-content-type-options']).toBe('nosniff');
        expect(response.text).toContain('<script>alert(1)</script>');
      });

      it('packages the prefix as a tar.gz when getObject returns NoSuchKey', async () => {
        mockS3ForDirectory({
          'directory/file1.txt': 'first file contents',
          'directory/sub/file2.txt': 'second file contents',
        });

        const configs = loadConfigs(argv, minioConfigEnv);
        app = new UIServer(configs);

        const request = requests(app.app);
        const res = await captureBinaryResponse(
          request.get('/artifacts/get?source=minio&bucket=ml-pipeline&key=directory'),
        ).expect(200);

        expect(res.headers['content-type']).toBe('application/gzip');
        expect(res.headers['content-disposition']).toContain('filename="directory.tar.gz"');

        const entries = await readTarGzEntries(res.body as Buffer);
        expect(Array.from(entries.keys()).sort()).toEqual(['file1.txt', 'sub/file2.txt']);
        expect(entries.get('file1.txt')!.toString()).toBe('first file contents');
        expect(entries.get('sub/file2.txt')!.toString()).toBe('second file contents');
      });

      it('packages the prefix when NoSuchKey is emitted by the object stream', async () => {
        const files = {
          'directory/file.txt': 'stream fallback contents',
        };
        const getObject = vi.fn(async (_bucket: string, key: string) => {
          const stream = new PassThrough();
          if (key === 'directory') {
            setImmediate(() => stream.destroy(makeNoSuchKeyError()));
          } else {
            stream.end(files[key as keyof typeof files]);
          }
          return stream;
        });
        const listPage = vi.fn(async (_bucket: string, prefix: string) => ({
          objects: Object.entries(files)
            .filter(([name]) => name.startsWith(prefix))
            .map(([name, content]) => ({ name, size: content.length })),
          isTruncated: false,
          nextContinuationToken: '',
        }));
        const mockedS3Client = MockS3Client as any;
        mockedS3Client.mockImplementation(function () {
          return { getObject, listPage };
        });
        const configs = loadConfigs(argv, minioConfigEnv);
        app = new UIServer(configs);

        const res = await captureBinaryResponse(
          requests(app.app).get('/artifacts/get?source=minio&bucket=ml-pipeline&key=directory'),
        ).expect(200);
        const entries = await readTarGzEntries(res.body as Buffer);
        expect(entries.get('file.txt')?.toString()).toBe('stream fallback contents');
      });

      it('returns a 500 when the first object in a directory cannot be fetched', async () => {
        const getObject = vi.fn(async (_bucket: string, key: string) => {
          if (key === 'directory') {
            throw makeNoSuchKeyError();
          }
          throw new Error('first directory object unavailable');
        });
        const listPage = vi.fn(async () => ({
          objects: [{ name: 'directory/file.txt', size: 4 }],
          isTruncated: false,
          nextContinuationToken: '',
        }));
        const mockedS3Client = MockS3Client as any;
        mockedS3Client.mockImplementation(function () {
          return { getObject, listPage };
        });
        const configs = loadConfigs(argv, minioConfigEnv);
        app = new UIServer(configs);

        const response = await requests(app.app)
          .get('/artifacts/get?source=minio&bucket=ml-pipeline&key=directory')
          .expect(500);

        expect(response.headers['content-type']).toMatch(/^text\/plain/);
        expect(response.headers['content-disposition']).toBe('attachment');
        expect(response.text).toContain('first directory object unavailable');
      });

      it('packages directories with more than eight children without truncating the archive', async () => {
        const fileContents = Object.fromEntries(
          Array.from({ length: 12 }, (_, index) => [
            `directory/file-${index}.txt`,
            `contents-${index}`,
          ]),
        );
        mockS3ForDirectory(fileContents);

        app = new UIServer(loadConfigs(argv, minioConfigEnv));
        const res = await captureBinaryResponse(
          requests(app.app).get('/artifacts/get?source=minio&bucket=ml-pipeline&key=directory'),
        ).expect(200);

        const entries = await readTarGzEntries(res.body as Buffer);
        expect(entries.size).toBe(12);
        Object.entries(fileContents).forEach(([name, contents]) => {
          expect(entries.get(name.slice('directory/'.length))?.toString()).toBe(contents);
        });
      });

      it('aborts a directory download when a later child exhausts the retry allowance', async () => {
        const childAttempts = new Map<string, number>();
        const mockedS3Client = MockS3Client as any;
        mockedS3Client.mockImplementation(function () {
          return {
            getObject: async (bucket: string, key: string) => {
              if (bucket !== 'ml-pipeline') throw new Error(`unexpected bucket ${bucket}`);
              if (key === 'directory') throw makeNoSuchKeyError();
              const attempt = (childAttempts.get(key) || 0) + 1;
              childAttempts.set(key, attempt);
              if (attempt === 1) {
                throw artifactStoreHelperTestOnly.markS3TransportError(
                  Object.assign(new Error('transient read failure'), {
                    code: 'ECONNRESET',
                    errno: -104,
                    syscall: 'read',
                  }),
                );
              }
              const objStream = new PassThrough();
              objStream.end(`contents for ${key}`);
              return objStream;
            },
            listPage: async () => ({
              isTruncated: false,
              nextContinuationToken: '',
              objects: Array.from({ length: 11 }, (_, index) => ({
                name: `directory/file-${index}.txt`,
                size: `contents for directory/file-${index}.txt`.length,
              })),
            }),
          };
        });

        app = new UIServer(loadConfigs(argv, minioConfigEnv));
        const consoleSpy = vi.spyOn(console, 'error').mockImplementation(() => undefined);
        const randomSpy = vi.spyOn(Math, 'random').mockReturnValue(0);
        try {
          await expect(
            captureBinaryResponse(
              requests(app.app).get('/artifacts/get?source=minio&bucket=ml-pipeline&key=directory'),
            ),
          ).rejects.toThrow();
        } finally {
          randomSpy.mockRestore();
          consoleSpy.mockRestore();
        }

        expect(childAttempts.get('directory/file-9.txt')).toBe(2);
        expect(childAttempts.get('directory/file-10.txt')).toBe(1);
      });

      it('uses plain-text error headers when the first directory child cannot be opened', async () => {
        const mockedS3Client = MockS3Client as any;
        mockedS3Client.mockImplementation(function () {
          return {
            getObject: async (_bucket: string, key: string) => {
              if (key === 'directory') throw makeNoSuchKeyError();
              throw Object.assign(new Error('access denied'), { code: 'AccessDenied' });
            },
            listPage: async () => ({
              isTruncated: false,
              nextContinuationToken: '',
              objects: [{ name: 'directory/file.txt', size: 8 }],
            }),
          };
        });

        app = new UIServer(loadConfigs(argv, minioConfigEnv));
        const consoleSpy = vi.spyOn(console, 'error').mockImplementation(() => undefined);
        try {
          const response = await captureBinaryResponse(
            requests(app.app).get('/artifacts/get?source=minio&bucket=ml-pipeline&key=directory'),
          ).expect(500);
          expect(response.headers['content-type']).toMatch(/^text\/plain/);
          expect(response.headers['content-disposition']).toBe('attachment');
          expect((response.body as Buffer).toString()).toContain('access denied');
        } finally {
          consoleSpy.mockRestore();
        }
      });

      it('returns a small text summary for preview requests instead of streaming the archive', async () => {
        // The run details panel calls Apis.readFile with peek=N to render a
        // small inline preview. Falling through to the tar fallback would
        // list every object under the prefix and stream the whole gzip just
        // to render a few KB. The preview path must instead answer with a
        // bounded summary: exactly one capped listPage call (no
        // pagination), no per-child getObject fetches, small text body.
        const listPage = vi.fn(
          async (
            _bucket: string,
            _prefix: string,
            _continuationToken: string,
            _delimiter: string,
            _maxKeys: number,
          ) => ({
            objects: Array.from({ length: 5 }, (_, i) => ({
              name: `some-directory/file-${i}.txt`,
              size: 10,
            })),
            isTruncated: false,
            nextContinuationToken: '',
          }),
        );
        const getObject = vi.fn(async (bucket: string, key: string) => {
          if (bucket === 'ml-pipeline' && key === 'some-directory') {
            throw makeNoSuchKeyError();
          }
          throw new Error(`unexpected getObject(${bucket}, ${key})`);
        });
        const mockedS3Client = MockS3Client as any;
        mockedS3Client.mockImplementation(function () {
          return { getObject, listPage };
        });

        const configs = loadConfigs(argv, minioConfigEnv);
        app = new UIServer(configs);

        const request = requests(app.app);
        const res = await request
          .get('/artifacts/get?source=minio&bucket=ml-pipeline&key=some-directory&peek=256')
          .expect(200);

        // Response is small text, not a gzip archive.
        expect(res.headers['content-type']).toMatch(/^text\/plain/);
        expect(res.headers['content-type']).not.toMatch(/gzip/);
        expect(res.text.length).toBeLessThan(512);
        expect(res.text).toContain('Directory artifact');
        expect(res.text).toContain('some-directory');
        expect(res.text).toContain('5');

        // Exactly one listing call; no pagination loop.
        expect(listPage).toHaveBeenCalledTimes(1);
        // Only the original single-object lookup was attempted; no per-file
        // fetches under the prefix.
        expect(getObject).toHaveBeenCalledTimes(1);
        expect(getObject).toHaveBeenCalledWith('ml-pipeline', 'some-directory');
      });

      it('marks the file count as truncated when more listing pages exist', async () => {
        // For very large directories the single capped list call only sees
        // the first page; surface that to the user as "N+" rather than a
        // misleading exact count.
        const listPage = vi.fn(async () => ({
          objects: Array.from({ length: 50 }, (_, i) => ({
            name: `huge-dir/file-${i}.txt`,
            size: 1,
          })),
          isTruncated: true,
          nextContinuationToken: 'next-page-token',
        }));
        const getObject = vi.fn(async () => {
          throw makeNoSuchKeyError();
        });
        const mockedS3Client = MockS3Client as any;
        mockedS3Client.mockImplementation(function () {
          return { getObject, listPage };
        });

        const configs = loadConfigs(argv, minioConfigEnv);
        app = new UIServer(configs);

        const request = requests(app.app);
        const res = await request
          .get('/artifacts/get?source=minio&bucket=ml-pipeline&key=huge-dir&peek=256')
          .expect(200);

        expect(res.text).toContain('50+');
        // Reads only one additional entry to establish the lower bound.
        expect(listPage).toHaveBeenCalledTimes(2);
      });

      it('returns 404 for preview requests on an empty prefix', async () => {
        const listPage = vi.fn(async () => ({
          objects: [],
          isTruncated: false,
          nextContinuationToken: '',
        }));
        const getObject = vi.fn(async () => {
          throw makeNoSuchKeyError();
        });
        const mockedS3Client = MockS3Client as any;
        mockedS3Client.mockImplementation(function () {
          return { getObject, listPage };
        });

        const configs = loadConfigs(argv, minioConfigEnv);
        app = new UIServer(configs);

        const request = requests(app.app);
        await request
          .get('/artifacts/get?source=minio&bucket=ml-pipeline&key=missing-dir&peek=256')
          .expect(404);
      });

      it('returns 404 when the prefix has no objects', async () => {
        mockS3ForDirectory({});

        const configs = loadConfigs(argv, minioConfigEnv);
        app = new UIServer(configs);

        const request = requests(app.app);
        await request
          .get('/artifacts/get?source=minio&bucket=ml-pipeline&key=missing-directory')
          .expect(404);
      });

      it('produces a safe Content-Disposition for keys with non-ASCII or quoting characters', async () => {
        const trickyKey = 'weird name "with quotes" 中文';
        mockS3ForDirectory({
          [`${trickyKey}/file.txt`]: 'payload',
        });

        const configs = loadConfigs(argv, minioConfigEnv);
        app = new UIServer(configs);

        const request = requests(app.app);
        const res = await captureBinaryResponse(
          request.get(
            `/artifacts/get?source=minio&bucket=ml-pipeline&key=${encodeURIComponent(trickyKey)}`,
          ),
        ).expect(200);

        const disposition = res.headers['content-disposition'] as string;
        expect(disposition).toMatch(/^attachment;/);

        // The legacy `filename=` parameter must be ASCII-only and quote-safe.
        const fallback = disposition.match(/filename="([^"]+)"/);
        expect(fallback).not.toBeNull();
        expect(fallback![1]).toMatch(/^[A-Za-z0-9._-]+$/);

        // The `filename*` parameter carries the real name via RFC 5987.
        expect(disposition).toContain("filename*=UTF-8''");
        // Spaces, quotes, and the Chinese characters must all be percent-encoded.
        expect(disposition).toContain(encodeURIComponent(`${trickyKey}.tar.gz`));
      });

      it('strips path-traversal segments from tar entry names (tar-slip protection)', async () => {
        // listPage under prefix "directory/" returning a key whose
        // relative path begins with ".." would, without sanitization, write
        // outside the user's extraction target.
        mockS3ForDirectory({
          'directory/../etc/passwd': 'malicious payload',
          'directory/legit.txt': 'real payload',
        });

        const configs = loadConfigs(argv, minioConfigEnv);
        app = new UIServer(configs);

        const request = requests(app.app);
        const res = await captureBinaryResponse(
          request.get('/artifacts/get?source=minio&bucket=ml-pipeline&key=directory'),
        ).expect(200);

        const entries = await readTarGzEntries(res.body as Buffer);
        const names = Array.from(entries.keys());
        expect(names).toContain('legit.txt');
        // No entry whose path traverses out of the extraction root.
        for (const name of names) {
          expect(name.startsWith('/')).toBe(false);
          expect(name.split('/')).not.toContain('..');
        }
      });
    });
  });

  describe('/:source/:bucket/:key', () => {
    it('downloads a minio artifact', async () => {
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/artifacts/minio/ml-pipeline/hello/world.txt') // url
        .expect(200, artifactContent);
    });

    it('downloads a tar gzipped artifact as is', async () => {
      // base64 encoding for tar gzipped 'hello-world'
      const tarGzBase64 =
        'H4sIAFa7DV4AA+3PSwrCMBRG4Y5dxV1BuSGPridgwcItkTZSl++johNBJ0WE803OIHfwZ87j0fq2nmuzGVVNIcitXYqPpntXLojzSb33MToVdTG5rhHdbtLLaa55uk5ZBrMhj23ty9u7T+/rT+TZP3HozYosZbL97tdbAAAAAAAAAAAAAAAAAADfuwAyiYcHACgAAA==';
      const tarGzBuffer = Buffer.from(tarGzBase64, 'base64');
      artifactContent = tarGzBuffer;
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      const request = requests(app.app);
      await request
        .get('/artifacts/minio/ml-pipeline/hello/world.txt') // url
        .expect(200, tarGzBuffer.toString());
    });

    it('downloads an S3 tarball as-is with its archive filename', async () => {
      const tarGzBuffer = Buffer.from(
        'H4sIAFa7DV4AA+3PSwrCMBRG4Y5dxV1BuSGPridgwcItkTZSl++johNBJ0WE803OIHfwZ87j0fq2nmuzGVVNIcitXYqPpntXLojzSb33MToVdTG5rhHdbtLLaa55uk5ZBrMhj23ty9u7T+/rT+TZP3HozYosZbL97tdbAAAAAAAAAAAAAAAAAADfuwAyiYcHACgAAA==',
        'base64',
      );
      const mockedS3Client = MockS3Client as any;
      mockedS3Client.mockImplementation(function () {
        return {
          listPage: vi.fn(),
          getObject: async () => {
            const objectStream = new PassThrough();
            objectStream.end(tarGzBuffer);
            return objectStream;
          },
        };
      });
      const configs = loadConfigs(argv, {});
      app = new UIServer(configs);

      const response = await requests(app.app)
        .get('/artifacts/s3/ml-pipeline/hello/world.tar.gz')
        .expect(200, tarGzBuffer.toString());

      expect(response.headers['content-disposition']).toBe(
        'attachment; filename="world.tar.gz"; filename*=UTF-8\'\'world.tar.gz',
      );
    });

    it('downloads an s3-compatible artifact using secret-backed providerInfo from the query string', async () => {
      // The download link (path-based route) must honor providerInfo so that
      // secret-backed S3-compatible credentials are used instead of falling
      // through to the AWS instance-profile chain.
      const mockedS3Client: Mock = MockS3Client as any;
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      mockedGetK8sSecret.mockResolvedValue('someSecret');
      const configs = loadConfigs(argv, {
        AWS_S3_ENDPOINT: 'seaweedfs.kubeflow.svc.cluster.local:9000',
        AWS_S3_PORT: '9000',
        AWS_SSL: 'false',
        FRONTEND_SERVER_NAMESPACE: 'kubeflow',
        ALLOWED_ARTIFACT_ENDPOINTS: 'https://seaweedfs.kubeflow.svc.cluster.local:9000',
      });
      app = new UIServer(configs);
      const request = requests(app.app);
      const providerInfo = {
        Params: {
          accessKeyKey: 'accesskey',
          // No admin kfp-launcher provider config exists in this test, so
          // this providerInfo is resolved on the unmanaged-query path, which
          // never permits disableSSL: see the next test.
          disableSSL: 'false',
          endpoint: 'seaweedfs.kubeflow.svc.cluster.local:9000',
          fromEnv: 'false',
          region: 'us-east-1',
          secretKeyKey: 'secretkey',
          secretName: 'mlpipeline-minio-artifact',
        },
        Provider: 's3',
      };
      // Provider Secret access is only permitted in the server's own namespace.
      const namespace = 'kubeflow';
      await request
        .get(
          `/artifacts/s3/ml-pipeline/hello/world.txt?namespace=${namespace}&providerInfo=${JSON.stringify(
            providerInfo,
          )}`,
        )
        .expect(200, artifactContent);
      expect(mockedS3Client).toBeCalledWith(
        expectedS3Options({
          accessKey: 'someSecret',
          endPoint: 'seaweedfs.kubeflow.svc.cluster.local',
          port: 9000,
          region: 'us-east-1',
          secretKey: 'someSecret',
          useSSL: true,
        }),
      );
      expect(mockedS3Client).toBeCalledTimes(1);
      expect(mockedGetK8sSecret).toBeCalledWith(
        'mlpipeline-minio-artifact',
        'accesskey',
        namespace,
      );
      expect(mockedGetK8sSecret).toBeCalledTimes(2);
    });

    it('rejects disable_https=true from artifactUriQuery when no admin provider config permits it (kubeflow/pipelines#14046)', async () => {
      // Independent enforcement of the same policy backend/src/v2/config/s3.go
      // applies: TLS downgrade options are only ever honored via an admin-configured
      // provider override or trusted defaultPipelineRoot, never from an unmanaged URI query.
      const mockedGetK8sSecret: Mock = getK8sSecret as any;
      mockedGetK8sSecret.mockResolvedValue('someSecret');
      const configs = loadConfigs(argv, {
        FRONTEND_SERVER_NAMESPACE: 'kubeflow',
        ALLOWED_ARTIFACT_ENDPOINTS:
          'http://seaweedfs.kubeflow.svc.cluster.local:9000,https://seaweedfs.kubeflow.svc.cluster.local:9000',
      });
      app = new UIServer(configs);
      const request = requests(app.app);
      const response = await request
        .get('/artifacts/s3/ml-pipeline/hello/world.txt')
        .query({
          namespace: 'kubeflow',
          artifactUriQuery:
            'endpoint=https%3A%2F%2Fseaweedfs.kubeflow.svc.cluster.local%3A9000&region=us-east-1&disable_https=true',
        })
        .expect(400);
      expect(response.text).toContain(
        'disable_https is only permitted via an admin-configured provider override',
      );
      expect(mockedGetK8sSecret).not.toHaveBeenCalled();
    });

    it('rejects unmanaged artifactUriQuery when allowUnmanagedProviderQueries is false in kfp-launcher YAML', async () => {
      vi.mocked(getConfigMap).mockResolvedValueOnce([
        {
          data: {
            defaultPipelineRoot: 's3://ml-pipeline/root',
            providers: `
s3:
  allowUnmanagedProviderQueries: false
`,
          },
        },
        undefined,
      ]);
      const configs = loadConfigs(argv, {
        FRONTEND_SERVER_NAMESPACE: 'kubeflow',
        ALLOWED_ARTIFACT_ENDPOINTS: 'https://objects.example.com',
      });
      app = new UIServer(configs);
      const response = await requests(app.app)
        .get('/artifacts/get')
        .query({
          source: 's3',
          bucket: 'external-bucket',
          key: 'hello/world.txt',
          namespace: 'kubeflow',
          artifactUriQuery: 'endpoint=https%3A%2F%2Fobjects.example.com',
        })
        .expect(400);
      expect(response.text).toContain('allowUnmanagedProviderQueries');
    });
  });
});
