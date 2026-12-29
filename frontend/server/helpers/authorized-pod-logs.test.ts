// Copyright 2026 The Kubeflow Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
// http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
import express, { type Request, type Response as ExpressResponse } from 'express';
import requests from 'supertest';
import { ApiException } from '@kubernetes/client-node';
import { getPodLogsHandler } from '../handlers/pod-logs.js';
import { PassThrough } from 'node:stream';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  getArgoWorkflow,
  getPodLogs,
  getAuthorizedPodLogs,
  getPodForLogAuthorization,
} from '../k8s-helper.js';
import { createS3ArtifactStore, getObjectStream } from '../artifact-store.js';
import { createAuthorizedPodLogsReader } from './authorized-pod-logs.js';

vi.mock('../k8s-helper.js', () => ({
  getArgoWorkflow: vi.fn(),
  getServerNamespace: vi.fn(),
  getPodLogs: vi.fn(),
  getAuthorizedPodLogs: vi.fn(),
  getPodForLogAuthorization: vi.fn(),
}));
vi.mock('../artifact-store.js', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../artifact-store.js')>()),
  createS3ArtifactStore: vi.fn(),
  getObjectStream: vi.fn(),
}));

const context = {
  archiveOnly: false,
  runId: 'run-a',
  namespace: 'team-a',
  workflowName: 'workflow-a',
  archiveKey: 'private-artifacts/team-a/workflow-a/2026/11/12/pod-a/main.log',
};
const options = {
  endPoint: 'store.example',
  port: 9000,
  useSSL: false,
  accessKey: 'synthetic',
  secretKey: 'synthetic',
};
const reader = (
  containerName = 'main',
  nativeStandaloneReader?: (req: Request) => Promise<PassThrough>,
) =>
  createAuthorizedPodLogsReader(
    'http://api.example',
    'apis/v2',
    {
      archiveLogs: true,
      archiveBucketName: 'logs',
      archiveArtifactory: 'minio',
      keyFormat: '',
      artifactRepositoriesLookup: false,
      artifactRepositoryEndpoints: ['http://store-alias.example:9000'],
    },
    {
      minio: options,
      aws: {
        endPoint: 's3.amazonaws.com',
        region: 'test',
        accessKey: 'synthetic',
        secretKey: 'synthetic',
        useSSL: true,
      },
    },
    containerName,
    nativeStandaloneReader,
  );
const request = () =>
  ({
    query: { runid: 'run-a', podname: 'pod-a', podnamespace: 'untrusted' },
    headers: { authorization: 'Bearer synthetic', 'kubeflow-userid': 'alice', host: 'ui.example' },
  }) as unknown as Request;
const api = vi.fn();
let archive: PassThrough;

beforeEach(() => {
  vi.clearAllMocks();
  archive = new PassThrough();
  archive.end('SYNTHETIC_HISTORICAL_LOG\n');
  vi.stubGlobal('fetch', async (...args: unknown[]) => {
    const response = await api(...args);
    return { headers: new Headers({ 'content-type': 'application/json' }), ...response };
  });
  api.mockResolvedValue({ ok: true, json: async () => ({ ...context }) });
  vi.mocked(getPodForLogAuthorization).mockRejectedValue({ code: 404 });
  vi.mocked(getObjectStream).mockResolvedValue(archive);
});
afterEach(() => vi.unstubAllGlobals());

describe('authorized pod logs', () => {
  it('rejects JSON-looking plain text logs returned by a backend without context support', async () => {
    api.mockResolvedValue({
      ok: true,
      headers: new Headers({ 'content-type': 'text/plain; charset=utf-8' }),
      json: async () => ({ ...context }),
    });
    await expect(reader()(request())).rejects.toMatchObject({ statusCode: 502 });
    expect(getPodForLogAuthorization).not.toHaveBeenCalled();
    expect(createS3ArtifactStore).not.toHaveBeenCalled();
  });

  it('retains native standalone readers only after an explicit matching native context', async () => {
    api.mockResolvedValue({
      ok: true,
      json: async () => ({
        runId: 'run-a',
        namespace: '',
        workflowName: '',
        archiveOnly: false,
      }),
    });
    const native = new PassThrough();
    native.end('NATIVE_STANDALONE_LOG');
    const fallback = vi.fn().mockResolvedValue(native);
    const req = request();
    const { signal } = new AbortController();
    const stream = await reader('main', fallback)(req, signal);
    let content = '';
    for await (const chunk of stream) content += chunk.toString();
    expect(content).toBe('NATIVE_STANDALONE_LOG');
    expect(fallback).toHaveBeenCalledWith(req, signal);
    expect(api).toHaveBeenCalled();
    expect(getPodForLogAuthorization).not.toHaveBeenCalled();
    expect(getObjectStream).not.toHaveBeenCalled();
  });

  it('reads standalone imported archives without invoking the native callback', async () => {
    api.mockResolvedValue({ ok: true, json: async () => ({ ...context, archiveOnly: true }) });
    const fallback = vi.fn();
    const stream = await reader('main', fallback)(request());
    let content = '';
    for await (const chunk of stream) content += chunk.toString();
    expect(content).toBe('SYNTHETIC_HISTORICAL_LOG\n');
    expect(fallback).not.toHaveBeenCalled();
    expect(getPodForLogAuthorization).not.toHaveBeenCalled();
    expect(getAuthorizedPodLogs).not.toHaveBeenCalled();
  });

  it.each([
    { ...context, archiveOnly: undefined },
    { ...context, runId: 'different-run', archiveOnly: false },
    { ...context, archiveOnly: 'false' },
  ])('does not restore standalone fallback for an invalid context %j', async (body) => {
    api.mockResolvedValue({ ok: true, json: async () => body });
    const fallback = vi.fn();
    await expect(reader('main', fallback)(request())).rejects.toThrow();
    expect(fallback).not.toHaveBeenCalled();
    expect(getPodForLogAuthorization).not.toHaveBeenCalled();
    expect(getObjectStream).not.toHaveBeenCalled();
  });

  it('does not restore standalone fallback after API authorization failure', async () => {
    api.mockResolvedValue({ ok: false, status: 403 });
    const fallback = vi.fn();
    await expect(reader('main', fallback)(request())).rejects.toMatchObject({ statusCode: 403 });
    expect(fallback).not.toHaveBeenCalled();
    expect(getPodForLogAuthorization).not.toHaveBeenCalled();
    expect(getObjectStream).not.toHaveBeenCalled();
  });

  it('reads imported archives without touching a colliding live Pod', async () => {
    api.mockResolvedValue({ ok: true, json: async () => ({ ...context, archiveOnly: true }) });
    vi.mocked(getPodForLogAuthorization).mockResolvedValue({
      metadata: {
        namespace: 'team-a',
        labels: { 'pipeline/runid': 'run-a' },
      },
    });
    vi.mocked(getAuthorizedPodLogs).mockResolvedValue('UNRELATED_LIVE_POD_LOG');
    const stream = await reader()(request());
    let content = '';
    for await (const chunk of stream) content += chunk.toString();
    expect(content).toBe('SYNTHETIC_HISTORICAL_LOG\n');
    expect(getPodForLogAuthorization).not.toHaveBeenCalled();
    expect(getAuthorizedPodLogs).not.toHaveBeenCalled();
    expect(getObjectStream).toHaveBeenCalledWith(
      expect.objectContaining({ key: context.archiveKey }),
    );
  });

  it.each([
    { archiveKey: context.archiveKey.replace('/team-a/', '/team-b/') },
    { archiveKey: context.archiveKey.replace('/workflow-a/', '/workflow-b/') },
    { archiveBucket: 'foreign-bucket' },
    { archiveEndpoint: 'foreign.example:9000', archiveInsecure: true },
    { namespace: '' },
    { workflowName: '' },
  ])('denies imported storage or identity mismatch %j before any I/O', async (override) => {
    api.mockResolvedValue({
      ok: true,
      json: async () => ({ ...context, archiveOnly: true, ...override }),
    });
    await expect(reader()(request())).rejects.toMatchObject({ statusCode: 403 });
    expect(getPodForLogAuthorization).not.toHaveBeenCalled();
    expect(getAuthorizedPodLogs).not.toHaveBeenCalled();
    expect(createS3ArtifactStore).not.toHaveBeenCalled();
    expect(getObjectStream).not.toHaveBeenCalled();
  });

  it.each(['true', 1, null, {}, undefined])(
    'rejects invalid archiveOnly flag %j',
    async (archiveOnly) => {
      api.mockResolvedValue({ ok: true, json: async () => ({ ...context, archiveOnly }) });
      await expect(reader()(request())).rejects.toMatchObject({ statusCode: 502 });
      expect(getPodForLogAuthorization).not.toHaveBeenCalled();
      expect(getObjectStream).not.toHaveBeenCalled();
    },
  );

  it('retains live behavior for an explicit false archiveOnly flag', async () => {
    api.mockResolvedValue({ ok: true, json: async () => ({ ...context, archiveOnly: false }) });
    vi.mocked(getPodForLogAuthorization).mockResolvedValue({
      metadata: {
        namespace: 'team-a',
        labels: { 'pipeline/runid': 'run-a' },
      },
    });
    vi.mocked(getAuthorizedPodLogs).mockResolvedValue('NATIVE_LIVE_LOG');
    const stream = await reader()(request());
    let content = '';
    for await (const chunk of stream) content += chunk.toString();
    expect(content).toBe('NATIVE_LIVE_LOG');
    expect(getObjectStream).not.toHaveBeenCalled();
  });

  it('authorizes historical logs with original credentials and operator store configuration', async () => {
    const stream = await reader()(request());
    let content = '';
    for await (const chunk of stream) content += chunk.toString();
    expect(content).toBe('SYNTHETIC_HISTORICAL_LOG\n');
    expect(api.mock.calls[0][0]).toBe(
      'http://api.example/apis/v2/runs/run-a/nodes/pod-a/log?archive_context=true',
    );
    const headers = api.mock.calls[0][1].headers as Headers;
    expect(headers.get('authorization')).toBe('Bearer synthetic');
    expect(headers.get('kubeflow-userid')).toBe('alice');
    expect(headers.has('host')).toBe(false);
    expect(getPodForLogAuthorization).toHaveBeenCalledWith('pod-a', 'team-a');
    expect(createS3ArtifactStore).toHaveBeenCalledWith(options, 's3', 'logs');
    expect(getObjectStream).toHaveBeenCalledWith(
      expect.objectContaining({ key: context.archiveKey }),
    );
  });

  it('reads a bound live main container without touching storage', async () => {
    vi.mocked(getPodForLogAuthorization).mockResolvedValue({
      metadata: { namespace: 'team-a', labels: { 'pipeline/runid': 'run-a' } },
    });
    vi.mocked(getAuthorizedPodLogs).mockResolvedValue('live log');
    const stream = await reader()(request());
    expect(getAuthorizedPodLogs).toHaveBeenCalledWith('pod-a', 'team-a', 'main');
    expect(createS3ArtifactStore).not.toHaveBeenCalled();
    stream.destroy();
  });

  it('preserves custom live containers but does not substitute main archives', async () => {
    vi.mocked(getPodForLogAuthorization).mockResolvedValue({
      metadata: { namespace: 'team-a', labels: { 'pipeline/runid': 'run-a' } },
    });
    vi.mocked(getAuthorizedPodLogs).mockResolvedValue('custom live log');
    const stream = await reader('sidecar')(request());
    expect(getAuthorizedPodLogs).toHaveBeenCalledWith('pod-a', 'team-a', 'sidecar');
    stream.destroy();
    vi.mocked(getPodForLogAuthorization).mockRejectedValue({ code: 404 });
    await expect(reader('sidecar')(request())).rejects.toMatchObject({ statusCode: 404 });
    expect(getObjectStream).not.toHaveBeenCalled();
  });

  it.each([500, 503])(
    'reports an unavailable context separately from denial (%s)',
    async (status) => {
      api.mockResolvedValue({ ok: false, status });
      await expect(reader()(request())).rejects.toMatchObject({
        statusCode: status,
        message: 'Run log context is unavailable. Retry later.',
      });
      expect(getPodForLogAuthorization).not.toHaveBeenCalled();
      expect(createS3ArtifactStore).not.toHaveBeenCalled();
    },
  );

  it.each([401, 403, 404, 500])('does not fall back after API status %s', async (status) => {
    api.mockResolvedValue({ ok: false, status });
    await expect(reader()(request())).rejects.toMatchObject({ statusCode: status });
    expect(getPodForLogAuthorization).not.toHaveBeenCalled();
    expect(createS3ArtifactStore).not.toHaveBeenCalled();
  });

  it.each([403, 429, 500])('does not fall back after Kubernetes status %s', async (code) => {
    vi.mocked(getPodForLogAuthorization).mockRejectedValue({ code });
    await expect(reader()(request())).rejects.toMatchObject({ code });
    expect(createS3ArtifactStore).not.toHaveBeenCalled();
  });

  it.each([404, 403])('allows only a missing live-log response to fall back: %s', async (code) => {
    vi.mocked(getPodForLogAuthorization).mockResolvedValue({
      metadata: { namespace: 'team-a', labels: { 'pipeline/runid': 'run-a' } },
    });
    vi.mocked(getAuthorizedPodLogs).mockRejectedValue({ code });
    if (code === 404) {
      expect(await reader()(request())).toBe(archive);
      expect(getObjectStream).toHaveBeenCalled();
    } else {
      await expect(reader()(request())).rejects.toMatchObject({ code });
      expect(getObjectStream).not.toHaveBeenCalled();
    }
  });

  it('distinguishes a missing archived object from a storage denial', async () => {
    const missing = Object.assign(new Error('missing'), {
      name: 'NoSuchKey',
      $metadata: { httpStatusCode: 404 },
    });
    vi.mocked(getObjectStream).mockRejectedValueOnce(missing);
    await expect(reader()(request())).rejects.toMatchObject({ statusCode: 404 });
    const denied = Object.assign(new Error('NoSuchKey'), {
      name: 'AccessDenied',
      $metadata: { httpStatusCode: 403 },
    });
    vi.mocked(getObjectStream).mockRejectedValueOnce(denied);
    await expect(reader()(request())).rejects.toBe(denied);
  });

  it('rejects a pod belonging to another run without reading any logs', async () => {
    vi.mocked(getPodForLogAuthorization).mockResolvedValue({
      metadata: { namespace: 'team-a', labels: { 'pipeline/runid': 'run-b' } },
    });
    await expect(reader()(request())).rejects.toMatchObject({ statusCode: 403 });
    expect(getAuthorizedPodLogs).not.toHaveBeenCalled();
    expect(createS3ArtifactStore).not.toHaveBeenCalled();
  });

  it.each([
    { archiveKey: context.archiveKey.replace('/team-a/', '/team-b/') },
    { archiveKey: context.archiveKey.replace('/workflow-a/', '/workflow-b/') },
    { archiveBucket: 'victim-bucket' },
    { archiveEndpoint: 'attacker.example:9000', archiveInsecure: true },
    { archiveKey: context.archiveKey.replace('/main.log', '/secret.bin') },
    { runId: 'different-run' },
    { namespace: '' },
  ])('rejects untrusted archive hints or invalid identity %j', async (override) => {
    api.mockResolvedValue({ ok: true, json: async () => ({ ...context, ...override }) });
    await expect(reader()(request())).rejects.toMatchObject({ statusCode: 403 });
    expect(createS3ArtifactStore).not.toHaveBeenCalled();
    expect(getObjectStream).not.toHaveBeenCalled();
  });

  it('accepts the configured store alias without routing to it', async () => {
    api.mockResolvedValue({
      ok: true,
      json: async () => ({
        ...context,
        archiveBucket: 'logs',
        archiveEndpoint: 'store-alias.example:9000',
        archiveInsecure: true,
      }),
    });
    await reader()(request());
    expect(createS3ArtifactStore).toHaveBeenCalledWith(options, 's3', 'logs');
  });

  it('uses stored workflow date hints only inside the authorized layout', async () => {
    api.mockResolvedValue({
      ok: true,
      json: async () => ({
        ...context,
        archiveKey: undefined,
        workflowCreationTimestamp: '2026-11-13T00:00:01Z',
      }),
    });
    await reader()(request());
    expect(getObjectStream).toHaveBeenCalledWith(
      expect.objectContaining({ key: context.archiveKey.replace('/12/', '/13/') }),
    );
  });

  it.each([null, [], 'not a context', { runId: 'run-a' }])(
    'rejects malformed context %j',
    async (body) => {
      api.mockResolvedValue({ ok: true, json: async () => body });
      await expect(reader()(request())).rejects.toMatchObject({ statusCode: 502 });
      expect(getPodForLogAuthorization).not.toHaveBeenCalled();
    },
  );

  it.each([false, true])(
    'rejects a caller date when the Workflow date is missing (archiveOnly=%s)',
    async (archiveOnly) => {
      api.mockResolvedValue({
        ok: true,
        json: async () => ({ ...context, archiveOnly, archiveKey: undefined }),
      });
      const req = request();
      req.query.createdat = '2026-11-13';
      await expect(reader()(req)).rejects.toMatchObject({ statusCode: 403 });
      expect(createS3ArtifactStore).not.toHaveBeenCalled();
      expect(getObjectStream).not.toHaveBeenCalled();
    },
  );

  it('requires a run id before any upstream request', async () => {
    const req = request();
    delete req.query.runid;
    await expect(reader()(req)).rejects.toMatchObject({ statusCode: 400 });
    expect(api).not.toHaveBeenCalled();
  });
});

describe('run-scoped log requests', () => {
  const handler = (multiUser = false) =>
    getPodLogsHandler(
      {
        archiveLogs: true,
        archiveBucketName: 'logs',
        archiveArtifactory: 'minio',
        keyFormat: 'configured/{{pod.name}}',
        artifactRepositoriesLookup: false,
      },
      { minio: options, aws: { ...options, region: 'test' } },
      'main',
      vi.fn(),
      multiUser,
      'http://api.example',
      'apis/v2',
    );

  const missing = Object.assign(new Error('missing'), {
    name: 'NoSuchKey',
    $metadata: { httpStatusCode: 404 },
  });
  beforeEach(() => {
    vi.mocked(getPodLogs).mockRejectedValue({ code: 404 });
    vi.mocked(getArgoWorkflow).mockResolvedValue({
      status: {
        artifactRepositoryRef: {
          artifactRepository: {
            archiveLogs: true,
            s3: { bucket: 'logs', endpoint: 'store.example:9000', insecure: true, key: '' },
          },
        },
        nodes: {
          'pod-a': {
            outputs: { artifacts: [{ name: 'main-logs', s3: { key: 'workflow/main.log' } }] },
          },
        },
      },
    });
  });

  it.each([
    ['pod lookup', '17'],
    ['pod logs', undefined],
    ['standalone logs', '2'],
  ] as const)(
    'preserves Kubernetes throttling on %s without falling back',
    async (stage, delay) => {
      const busy = new ApiException(
        429,
        'busy',
        'internal details',
        delay ? { 'retry-after': delay } : {},
      );
      if (stage === 'pod lookup') {
        vi.mocked(getPodForLogAuthorization).mockRejectedValueOnce(busy);
      } else if (stage === 'pod logs') {
        vi.mocked(getPodForLogAuthorization).mockResolvedValueOnce({
          metadata: { namespace: context.namespace, labels: { 'pipeline/runid': context.runId } },
        });
        vi.mocked(getAuthorizedPodLogs).mockRejectedValueOnce(busy);
      } else {
        vi.mocked(getPodLogs).mockRejectedValueOnce(new Error('wrapped', { cause: busy }));
      }

      const response = await requests(express().get('/', handler(stage !== 'standalone logs')))
        .get('/?runid=run-a&podname=pod-a')
        .expect(429, 'Log service busy. Retry later.');
      expect(response.headers['retry-after']).toBe(delay);
      expect(response.headers['x-kfp-log-source']).toBeUndefined();
      expect(getAuthorizedPodLogs).toHaveBeenCalledTimes(stage === 'pod logs' ? 1 : 0);
      expect(getArgoWorkflow).not.toHaveBeenCalled();
      expect(getObjectStream).not.toHaveBeenCalled();
    },
  );

  it('uses the configured standalone archive after a missing Workflow object', async () => {
    vi.mocked(getObjectStream).mockRejectedValueOnce(missing);
    await requests(express().get('/', handler()))
      .get('/?runid=run-a&podname=pod-a')
      .expect(200, 'SYNTHETIC_HISTORICAL_LOG\n');
    expect(vi.mocked(getObjectStream).mock.calls.map(([r]) => r.key)).toEqual([
      'workflow/main.log',
      'configured/pod-a/main.log',
    ]);
  });

  it.each([
    ['NoSuchKey', 404, 404],
    ['NoSuchKey', 403, 403],
    ['NoSuchBucket', 404, 500],
    ['ServiceUnavailable', 503, 500],
  ] as const)('classifies standalone %s/%s before fallback', async (name, status, expected) => {
    const error = Object.assign(new Error('storage'), {
      name,
      $metadata: { httpStatusCode: status },
    });
    vi.mocked(getObjectStream).mockRejectedValue(error);
    const response = await requests(express().get('/', handler()))
      .get('/?runid=run-a&podname=pod-a')
      .expect(expected);
    expect(getObjectStream).toHaveBeenCalledTimes(expected === 404 ? 2 : 1);
    expect(response.headers['x-kfp-log-source']).toBe(expected === 404 ? 'unavailable' : undefined);
  });

  it('leaves legacy standalone archive misses unmarked without a run ID', async () => {
    vi.mocked(getObjectStream).mockRejectedValue(missing);
    const response = await requests(express().get('/', handler()))
      .get('/?podname=pod-a')
      .expect(500);
    expect(response.headers['x-kfp-log-source']).toBeUndefined();
    expect(api).not.toHaveBeenCalled();
  });

  function responseMock() {
    const res = new PassThrough() as PassThrough & ExpressResponse;
    res.setHeader = vi.fn();
    res.type = vi.fn(() => res);
    res.status = vi.fn(() => res);
    res.send = vi.fn(() => res);
    return res;
  }

  it('aborts context fetch before a disconnected caller can start a Pod read', async () => {
    const res = responseMock();
    api.mockImplementationOnce(async () => {
      res.emit('close');
      return { ok: true, json: async () => context };
    });
    await handler(true)(request(), res, vi.fn());
    expect(api.mock.calls[0][1].signal.aborted).toBe(true);
    expect(getPodForLogAuthorization).not.toHaveBeenCalled();
    expect(getObjectStream).not.toHaveBeenCalled();
    expect(res.send).not.toHaveBeenCalled();
  });

  it.each([true, false])(
    'stops after a disconnected Pod miss (multiUser=%s)',
    async (multiUser) => {
      const res = responseMock();
      const disconnect = async () => {
        res.emit('close');
        throw Object.assign(new Error('missing pod'), { code: 404 });
      };
      if (multiUser) vi.mocked(getPodForLogAuthorization).mockImplementationOnce(disconnect);
      else vi.mocked(getPodLogs).mockImplementationOnce(disconnect);
      await handler(multiUser)(request(), res, vi.fn());
      expect(getArgoWorkflow).not.toHaveBeenCalled();
      expect(getObjectStream).not.toHaveBeenCalled();
      expect(res.send).not.toHaveBeenCalled();
    },
  );

  it.each([true, false])(
    'aborts pending storage reads without retrying (multiUser=%s)',
    async (multiUser) => {
      const res = responseMock();
      vi.mocked(getObjectStream).mockImplementationOnce(async () => {
        res.emit('close');
        throw missing;
      });
      await handler(multiUser)(request(), res, vi.fn());
      expect(getObjectStream).toHaveBeenCalledOnce();
      expect(vi.mocked(getObjectStream).mock.calls[0][0].signal?.aborted).toBe(true);
      expect(res.send).not.toHaveBeenCalled();
    },
  );
});
