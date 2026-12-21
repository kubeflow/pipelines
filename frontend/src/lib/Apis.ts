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

import { FetchAPI } from 'src/generated/openapi/runtime';
import {
  Configuration as ExperimentConfigurationV2,
  ExperimentServiceApi as ExperimentServiceApiV2,
} from 'src/apisv2/experiment';
import {
  ArtifactServiceApi as ArtifactServiceApiV2,
  Configuration as ArtifactConfigurationV2,
} from 'src/apisv2/artifact';
import {
  Configuration as RecurringRunConfiguration,
  RecurringRunServiceApi,
} from 'src/apisv2/recurringrun';
import {
  Configuration as PipelineConfigurationV2,
  V2Pipeline,
  V2PipelineVersion,
  PipelineServiceApi as PipelineServiceApiV2,
} from 'src/apisv2/pipeline';
import {
  Configuration as RunConfigurationV2,
  RunServiceApi as RunServiceApiV2,
} from 'src/apisv2/run';
import * as Utils from './Utils';
import { buildQuery } from './Utils';
import { StoragePath, StorageService } from './StoragePath';

const v2Prefix = 'apis/v2';

export interface ListRequest {
  /** Whether this request may still update its table after asynchronous work. */
  isCurrent?: () => boolean;
  /** Signal a handled request error without confusing it with an empty successful page. */
  onFailure?: () => void;
  filter?: string;
  orderAscending?: boolean;
  pageSize?: number;
  pageToken?: string;
  sortBy?: string;
}

export interface BuildInfo {
  apiServerCommitHash?: string;
  apiServerTagName?: string;
  apiServerReady?: boolean;
  apiServerMultiUser?: boolean;
  buildDate?: string;
  frontendCommitHash?: string;
  frontendTagName?: string;
  pipelineStore?: string;
  /** Supported features by name. Absent on older API servers. */
  capabilities?: { [name: string]: Capability };
}

export interface Capability {
  supported: boolean;
  /** Why the feature is unavailable; shown to the user. */
  reason?: string;
}

// Hack types from https://github.com/microsoft/TypeScript/issues/1897#issuecomment-557057387
export type JSONPrimitive = string | number | boolean | null;
export type JSONValue = JSONPrimitive | JSONObject | JSONArray;
export type JSONObject = { [member: string]: JSONValue };
export type JSONArray = JSONValue[];

// For cross browser support, fetch should use 'same-origin' as default. This fixes firefox auth issues.
// Refrence: https://github.com/github/fetch#sending-cookies
const crossBrowserFetch: FetchAPI = (url, init) =>
  fetch(url, { credentials: 'same-origin', ...init });

export class LogAccessDeniedError extends Error {}

/** The run was authorized, but the requested log source was absent. */
export class LogSourceUnavailableError extends Error {}

export class RateLimitError extends Error {
  readonly retryAt: number;

  constructor(
    message: string,
    retryAfter: string | null,
    readonly sharedArtifacts = false,
  ) {
    super(message || 'Too many requests. Retry later.');
    const now = Date.now();
    const value = retryAfter?.trim() || '';
    const until = /^\d+$/.test(value) ? now + Number(value) * 1000 : Date.parse(value);
    this.retryAt = Number.isFinite(until)
      ? Math.min(now + 300_000, Math.max(until, now))
      : now + 10_000;
  }
}

async function readResponseText(response: Response): Promise<string> {
  // The status and retry delay remain authoritative even if the error body is interrupted.
  if (response.status === 401 || response.status === 403) {
    const fallback =
      response.status === 401 ? 'Authentication required. Sign in and retry.' : 'Forbidden';
    throw new LogAccessDeniedError(await response.text().catch(() => fallback));
  }
  if (response.status === 429) {
    const message = await response.text().catch(() => '');
    throw new RateLimitError(
      message,
      response.headers.get('Retry-After'),
      response.headers.get('X-KFP-Artifact-Limit') === 'shared',
    );
  }
  return response.text();
}

export class Apis {
  /**
   * Get pod logs
   */
  public static async getPodLogs(
    runId: string,
    podName: string,
    podNamespace: string,
    createdAt: string,
    signal?: AbortSignal,
  ): Promise<string> {
    let query = `k8s/pod/logs?podname=${encodeURIComponent(podName)}&runid=${encodeURIComponent(
      runId,
    )}`;
    if (podNamespace) {
      query += `&podnamespace=${encodeURIComponent(podNamespace)}`;
    }
    if (createdAt) {
      query += `&createdat=${encodeURIComponent(createdAt)}`;
    }
    // Fetch rejects redirects before returning a response. Keep that failure terminal.
    const response = await crossBrowserFetch(query, {
      cache: 'no-store',
      redirect: 'error',
      signal,
    });
    const text = await readResponseText(response);
    if (response.ok) {
      return text;
    }
    // A missing route or a concealed authorization failure can also return 404.
    if (response.status === 404 && response.headers.get('X-KFP-Log-Source') === 'unavailable') {
      throw new LogSourceUnavailableError(text);
    }
    throw new Error(text);
  }

  /**
   * Follows the log of a running task, passing its text to onText as it arrives. Resolves when the
   * task's current attempt ends.
   */
  public static async followTaskLog(
    runId: string,
    taskId: string,
    onText: (text: string) => void,
    signal: AbortSignal,
  ): Promise<void> {
    const response = await crossBrowserFetch(
      `${v2Prefix}/runs/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(taskId)}/log?follow=true`,
      { cache: 'no-store', redirect: 'error', signal },
    );
    if (!response.ok || !response.body) {
      const text = await readResponseText(response);
      if (response.status === 404 && response.headers.get('X-KFP-Log-Source') === 'unavailable') {
        throw new LogSourceUnavailableError(text);
      }
      throw new Error(text);
    }
    const reader = response.body.getReader();
    const decoder = new TextDecoder();
    for (;;) {
      const { done, value } = await reader.read();
      if (done) return;
      onText(decoder.decode(value, { stream: true }));
    }
  }

  /**
   * Get pod info
   */
  public static async getPodInfo(podName: string, podNamespace: string): Promise<JSONObject> {
    const query = `k8s/pod?podname=${encodeURIComponent(podName)}&podnamespace=${encodeURIComponent(
      podNamespace,
    )}`;
    const podInfo = await this._fetch(query);
    return JSON.parse(podInfo);
  }

  /**
   * Get pod events
   */
  public static async getPodEvents(podName: string, podNamespace: string): Promise<JSONObject> {
    const query = `k8s/pod/events?podname=${encodeURIComponent(
      podName,
    )}&podnamespace=${encodeURIComponent(podNamespace)}`;
    const eventList = await this._fetch(query);
    return JSON.parse(eventList);
  }

  public static get basePath(): string {
    const path = window.location.protocol + '//' + window.location.host + window.location.pathname;
    // Trim trailing '/' if exists
    return path.endsWith('/') ? path.substr(0, path.length - 1) : path;
  }

  public static get experimentServiceApiV2(): ExperimentServiceApiV2 {
    if (!this._experimentServiceApiV2) {
      this._experimentServiceApiV2 = new ExperimentServiceApiV2(
        new ExperimentConfigurationV2({
          basePath: this.basePath,
          fetchApi: crossBrowserFetch,
        }),
      );
    }
    return this._experimentServiceApiV2;
  }

  public static get artifactServiceApiV2(): ArtifactServiceApiV2 {
    if (!this._artifactServiceApiV2) {
      this._artifactServiceApiV2 = new ArtifactServiceApiV2(
        new ArtifactConfigurationV2({
          basePath: this.basePath,
          fetchApi: crossBrowserFetch,
        }),
      );
    }
    return this._artifactServiceApiV2;
  }

  public static get recurringRunServiceApi(): RecurringRunServiceApi {
    if (!this._recurringRunServiceApi) {
      this._recurringRunServiceApi = new RecurringRunServiceApi(
        new RecurringRunConfiguration({
          basePath: this.basePath,
          fetchApi: crossBrowserFetch,
        }),
      );
    }
    return this._recurringRunServiceApi;
  }

  public static get pipelineServiceApiV2(): PipelineServiceApiV2 {
    if (!this._pipelineServiceApiV2) {
      this._pipelineServiceApiV2 = new PipelineServiceApiV2(
        new PipelineConfigurationV2({
          basePath: this.basePath,
          fetchApi: crossBrowserFetch,
        }),
      );
    }
    return this._pipelineServiceApiV2;
  }

  public static get runServiceApiV2(): RunServiceApiV2 {
    if (!this._runServiceApiV2) {
      this._runServiceApiV2 = new RunServiceApiV2(
        new RunConfigurationV2({
          basePath: this.basePath,
          fetchApi: crossBrowserFetch,
        }),
      );
    }
    return this._runServiceApiV2;
  }

  /**
   * Retrieve various information about the build.
   */
  public static async getBuildInfo(): Promise<BuildInfo> {
    return await this._fetchAndParse<BuildInfo>('/healthz', v2Prefix);
  }

  /**
   * Verifies that Jupyter Hub is reachable.
   */
  public static async isJupyterHubAvailable(): Promise<boolean> {
    const response = await fetch('/hub/', { credentials: 'same-origin' });
    return response ? response.ok : false;
  }

  /**
   * Reads file from storage using server.
   */
  public static readFile({
    path,
    artifactUriQuery,
    providerInfo,
    namespace,
    peek,
    signal,
  }: {
    path: StoragePath;
    artifactUriQuery?: string;
    namespace?: string;
    providerInfo?: string;
    peek?: number;
    signal?: AbortSignal;
  }): Promise<string> {
    let query = this.buildReadFileUrl({
      path,
      namespace,
      artifactUriQuery,
      providerInfo,
      peek,
      isDownload: false,
    });
    return this._fetch(query, undefined, undefined, { signal }, true);
  }

  /** Reads only the registered artifact's bounded, producer-generated preview. */
  public static getArtifactContentPreview(
    artifactId: string,
    namespace?: string,
    signal?: AbortSignal,
  ): Promise<string> {
    return this._fetch(
      `artifacts/${encodeURIComponent(artifactId)}/preview${buildQuery({ namespace })}`,
      undefined,
      undefined,
      { signal, cache: 'no-store' },
    );
  }

  /**
   * Builds an url for the readFile API to retrieve a workflow artifact.
   * @param path object describing the artifact (e.g. source, bucket, and key)
   * @param namespace the experiment namespace
   * @param providerInfo non default provider info to build session for the object store where the artifact is stored
   * @param peek the amount used to be read
   * @param isDownload whether we download the artifact as is (e.g. skip extracting from *.tar.gz)
   */
  public static buildReadFileUrl({
    path,
    artifactUriQuery,
    namespace,
    providerInfo,
    peek,
    isDownload,
  }: {
    path: StoragePath;
    artifactUriQuery?: string;
    namespace?: string;
    providerInfo?: string;
    peek?: number;
    isDownload?: boolean;
  }) {
    const { source, bucket, key, uriKey } = path;
    const keyEncoding = path.keyEncoding ?? 'storage';
    if (isDownload) {
      // Keep object keys in the query so browsers do not normalize standalone dot path segments.
      return `artifacts/get${buildQuery({
        source,
        namespace,
        artifactUriQuery,
        providerInfo,
        peek,
        bucket,
        key,
        keyEncoding,
        uriKey,
        download: 'true',
      })}`;
    } else {
      return `artifacts/get${buildQuery({
        source,
        namespace,
        artifactUriQuery,
        providerInfo,
        peek,
        bucket,
        key,
        keyEncoding,
        uriKey,
      })}`;
    }
  }

  /**
   * Builds an url to visually represents a workflow artifact location.
   * @param param.source source of the artifact (e.g. minio, gcs, s3, http, or https)
   * @param param.bucket name of the bucket with the artifact (or host for http/https)
   * @param param.key key (i.e. path) of the artifact in the bucket
   */
  public static buildArtifactLinkText({ source, bucket, key }: StoragePath) {
    if (source === StorageService.FILE) {
      // A file URI has no bucket: the key is the absolute path.
      return `file:///${key}`;
    }
    // TODO see https://github.com/kubeflow/pipelines/pull/3725
    let platform: string = source;
    if (source === StorageService.GCS) {
      platform = 'gs'; // GCS link starts with gs://
    }
    return `${platform}://${bucket}/${key}`;
  }

  /**
   * Gets the scoped proxy path for a TensorBoard service given the logdir.
   */
  public static getTensorboardApp(
    logdir: string,
    namespace: string,
  ): Promise<{ proxyPath: string; tfVersion: string; image: string }> {
    return this._fetchAndParse<{ proxyPath: string; tfVersion: string; image: string }>(
      `apps/tensorboard${buildQuery({ logdir, namespace })}`,
    );
  }

  /**
   * Starts a deployment and service for TensorBoard given the logdir.
   */
  public static startTensorboardApp({
    logdir,
    namespace,
    image,
    podTemplateSpec,
  }: {
    logdir: string;
    namespace: string;
    image?: string;
    podTemplateSpec?: any;
  }): Promise<string> {
    return this._fetch(
      `apps/tensorboard${buildQuery({
        logdir,
        namespace,
        image,
        podtemplatespec: podTemplateSpec && JSON.stringify(podTemplateSpec),
      })}`,
      undefined,
      undefined,
      { headers: { 'content-type': 'application/json' }, method: 'POST' },
    );
  }

  /**
   * Checks if the scoped TensorBoard proxy path is ready.
   */
  public static async isTensorboardPodReady(proxyPath: string): Promise<boolean> {
    const resp = await fetch(proxyPath, { method: 'HEAD' });
    return resp.ok;
  }

  /**
   * Delete a deployment and its service of the Tensorboard given the URL
   */
  public static deleteTensorboardApp(logdir: string, namespace: string): Promise<string> {
    return this._fetch(
      `apps/tensorboard?logdir=${encodeURIComponent(logdir)}&namespace=${encodeURIComponent(
        namespace,
      )}`,
      undefined,
      undefined,
      { method: 'DELETE' },
    );
  }

  /**
   * Uploads the given pipeline file to the backend, and gets back a Pipeline
   * object with its metadata parsed.
   */
  public static async uploadPipelineV2(
    pipelineName: string,
    pipelineDisplayName: string,
    pipelineDescription: string,
    pipelineData: File,
    namespace?: string,
    codeSourceUrl?: string,
    sharedNamespaces: string[] = [],
  ): Promise<V2Pipeline> {
    const fd = new FormData();
    fd.append('uploadfile', pipelineData, pipelineData.name);
    let query = `name=${encodeURIComponent(pipelineName)}&display_name=${encodeURIComponent(
      pipelineDisplayName,
    )}&description=${encodeURIComponent(pipelineDescription)}`;

    if (namespace) {
      query = `${query}&namespace=${encodeURIComponent(namespace)}`;
    }
    if (codeSourceUrl) {
      query = `${query}&code_source_url=${encodeURIComponent(codeSourceUrl)}`;
    }
    for (const sharedNamespace of sharedNamespaces) {
      query = `${query}&shared_namespaces=${encodeURIComponent(sharedNamespace)}`;
    }

    return await this._fetchAndParse<V2Pipeline>('/pipelines/upload', v2Prefix, query, {
      body: fd,
      cache: 'no-cache',
      method: 'POST',
    });
  }

  public static async uploadPipelineVersionV2(
    versionName: string,
    versionDisplayName: string,
    pipelineId: string,
    versionData: File,
    description?: string,
    codeSourceUrl?: string,
  ): Promise<V2PipelineVersion> {
    const fd = new FormData();
    fd.append('uploadfile', versionData, versionData.name);
    return await this._fetchAndParse<V2PipelineVersion>(
      '/pipelines/upload_version',
      v2Prefix,
      `name=${encodeURIComponent(versionName)}&pipelineid=${encodeURIComponent(pipelineId)}` +
        `&display_name=${encodeURIComponent(versionDisplayName)}` +
        (description ? `&description=${encodeURIComponent(description)}` : '') +
        (codeSourceUrl ? `&code_source_url=${encodeURIComponent(codeSourceUrl)}` : ''),
      {
        body: fd,
        cache: 'no-cache',
        method: 'POST',
      },
    );
  }

  /*
   * Retrieves the name of the Kubernetes cluster if it is running in GKE, otherwise returns an error.
   */
  public static async getClusterName(): Promise<string> {
    return this._fetch('system/cluster-name');
  }

  /*
   * Retrieves the project ID in which this cluster is running if using GKE, otherwise returns an error.
   */
  public static async getProjectId(): Promise<string> {
    return this._fetch('system/project-id');
  }

  private static _experimentServiceApiV2?: ExperimentServiceApiV2;
  private static _artifactServiceApiV2?: ArtifactServiceApiV2;
  private static _recurringRunServiceApi?: RecurringRunServiceApi;
  private static _pipelineServiceApiV2?: PipelineServiceApiV2;
  private static _runServiceApiV2?: RunServiceApiV2;

  /**
   * This function will call this._fetch() and parse the resulting JSON into an object of type T.
   */
  private static async _fetchAndParse<T>(
    path: string,
    apisPrefix?: string,
    query?: string,
    init?: RequestInit,
  ): Promise<T> {
    const responseText = await this._fetch(path, apisPrefix, query, init);
    try {
      return JSON.parse(responseText) as T;
    } catch (err) {
      throw new Error(
        `Error parsing response for path: ${path}\n\n` +
          `Response was: ${responseText}\n\nError was: ${JSON.stringify(err)}`,
        { cause: err },
      );
    }
  }

  /**
   * Makes an HTTP request and returns the response as a string.
   *
   * Use this._fetchAndParse() if you intend to parse the response as JSON into an object.
   */
  private static async _fetch(
    path: string,
    apisPrefix?: string,
    query?: string,
    init?: RequestInit,
    detectThrottle = false,
  ): Promise<string> {
    init = Object.assign(init || {}, { credentials: 'same-origin' });
    const response = await fetch((apisPrefix || '') + path + (query ? '?' + query : ''), init);
    const responseText = await (detectThrottle ? readResponseText(response) : response.text());
    if (response.ok) {
      return responseText;
    } else {
      Utils.logger.error(
        `Response for path: ${path} was not 'ok'\n\nResponse was: ${responseText}`,
      );
      throw new Error(responseText);
    }
  }
}

// Valid sortKeys as specified by the backend.
// Note that '' and 'created_at' are considered equivalent.
export enum RunSortKeys {
  CREATED_AT = 'created_at',
  NAME = 'name',
}

// Valid sortKeys as specified by the backend.
export enum PipelineSortKeys {
  AUTHOR = 'id',
  CREATED_AT = 'created_at',
  ID = 'id',
  NAME = 'name',
  DISPLAY_NAME = 'display_name',
}

// Valid sortKeys as specified by the backend.
export enum JobSortKeys {
  CREATED_AT = 'created_at',
  ID = 'id',
  NAME = 'name',
  PIPELINE_ID = 'pipeline_id',
}

// Valid sortKeys as specified by the backend.
export enum ExperimentSortKeys {
  CREATED_AT = 'created_at',
  ID = 'id',
  NAME = 'name',
  LAST_RUN_CREATED_AT = 'last_run_created_at',
}

// Valid sortKeys as specified by the backend.
export enum PipelineVersionSortKeys {
  CREATED_AT = 'created_at',
  NAME = 'name',
  DISPLAY_NAME = 'display_name',
}
