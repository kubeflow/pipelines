// Copyright 2019 The Kubeflow Authors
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
import { Handler } from 'express';
import { ApiException } from '@kubernetes/client-node';
import {
  createAuthorizedPodLogsReader,
  PodLogAccessError,
  PodLogSourceUnavailable,
  errorStatus,
  readRunLogArchive,
} from '../helpers/authorized-pod-logs.js';
import {
  createPodLogsArtifactReadRequest,
  composePodLogsStreamHandler,
  getPodLogsStreamFromK8s,
  createPodLogsStreamFromWorkflow,
  toGetPodLogsStream,
} from '../workflow-helper.js';
import { ArgoConfigs, MinioConfigs, AWSConfigs } from '../configs.js';
import { AuthorizeResourcesEnum, AuthorizeVerbEnum } from '../src/generated/apisv2/auth/index.js';
import { AuthorizeFn } from '../helpers/auth.js';
import { getArtifactStoreOrigin } from '../artifact-store.js';
import { ArtifactEndpointNotAllowedError } from './domain-checker.js';

/**
 * Multi-user reads authorize native run identity through the API and constrain archive keys.
 * Standalone reads retain the existing fallback order for the specific pod,
 * in the following order:
 * - retrieve with k8s api
 * - retrieve log archive location from argo workflow status, and retrieve artifact directly
 * - retrieve log archive with the provided argo archive settings
 * @param argoOptions fallback options to retrieve log archive
 * @param artifactsOptions configs and credentials for the different artifact backend
 * @param authorizeFn function to authorize namespace access
 * @param authEnabled whether namespace authorization checks are enabled
 */
export function getPodLogsHandler(
  argoOptions: ArgoConfigs,
  artifactsOptions: {
    minio: MinioConfigs;
    aws: AWSConfigs;
    allowedEndpoints?: string[];
  },
  podLogContainerName: string,
  authorizeFn: AuthorizeFn,
  authEnabled: boolean,
  apiServerAddress?: string,
  apiPrefix?: string,
): Handler {
  const {
    archiveLogs,
    archiveArtifactory,
    archiveBucketName,
    keyFormat,
    artifactRepositoriesLookup,
  } = argoOptions;

  const trustedEndpoints = [
    getArtifactStoreOrigin(artifactsOptions.minio),
    getArtifactStoreOrigin(artifactsOptions.aws),
    ...(argoOptions.artifactRepositoryEndpoints || []),
    ...(artifactsOptions.allowedEndpoints || []),
  ].filter((endpoint): endpoint is string => endpoint !== undefined);

  const getLiveLogs = (podName: string, createdAt: string, namespace?: string) =>
    getPodLogsStreamFromK8s(podName, createdAt, namespace, podLogContainerName);

  const configuredArchive = createPodLogsArtifactReadRequest(
    archiveArtifactory === 'minio' ? artifactsOptions.minio : artifactsOptions.aws,
    archiveBucketName,
    keyFormat,
    artifactRepositoriesLookup,
  );

  // The legacy standalone route without a run ID retains its existing fallback policy.
  // For a run-scoped read, only an explicitly missing source permits another lookup.
  function standaloneReader(runScoped: boolean) {
    const readObject = runScoped ? readRunLogArchive : undefined;
    const canFallBack = (error: unknown) =>
      !runScoped || (podLogContainerName === 'main' && error instanceof PodLogSourceUnavailable);
    const workflowArchive = createPodLogsStreamFromWorkflow(trustedEndpoints, readObject);
    const getArchive =
      archiveLogs && archiveBucketName
        ? composePodLogsStreamHandler(
            workflowArchive,
            toGetPodLogsStream(configuredArchive, readObject),
            canFallBack,
          )
        : workflowArchive;
    return composePodLogsStreamHandler(getLiveLogs, getArchive, canFallBack);
  }
  const getPodLogsStream = standaloneReader(false);
  const getStandaloneRunLogs = standaloneReader(true);

  const authorizedReader =
    apiServerAddress && apiPrefix
      ? createAuthorizedPodLogsReader(
          apiServerAddress,
          apiPrefix,
          argoOptions,
          artifactsOptions,
          podLogContainerName,
          authEnabled
            ? undefined
            : (req, signal) =>
                getStandaloneRunLogs(
                  decodeURIComponent(req.query.podname as string),
                  decodeURIComponent((req.query.createdat as string) || ''),
                  decodeURIComponent((req.query.podnamespace as string) || '') || undefined,
                  signal,
                ),
        )
      : undefined;

  return async (req, res) => {
    res.setHeader('Cache-Control', 'private, no-store');
    res.setHeader('X-Content-Type-Options', 'nosniff');
    res.setHeader('Content-Disposition', 'attachment');
    res.type('text/plain');

    if (!req.query.podname) {
      res.status(400).send('podname argument is required');
      return;
    }
    const requiresContext = authEnabled || req.query.runid !== undefined;
    const podName = requiresContext
      ? String(req.query.podname)
      : decodeURIComponent(req.query.podname as string);
    const createdAt = requiresContext
      ? ''
      : decodeURIComponent((req.query.createdat as string) || '');

    // This is optional.
    // Note decodeURIComponent(undefined) === 'undefined', so I cannot pass the argument directly.
    const podNamespace = requiresContext
      ? undefined
      : decodeURIComponent((req.query.podnamespace as string) || '') || undefined;

    const sendLogError = (error: unknown) => {
      if (requiresContext && error instanceof PodLogSourceUnavailable) {
        res.setHeader('X-KFP-Log-Source', 'unavailable');
      }
      if (error instanceof PodLogAccessError) {
        if (error.statusCode === 429 && error.retryAfter) {
          res.setHeader('Retry-After', error.retryAfter);
        }
        res.status(error.statusCode).send(error.message);
        return;
      }
      // A rejected artifact store endpoint is the same 400 that artifact reads return.
      if (error instanceof ArtifactEndpointNotAllowedError) {
        res.status(400).send('Could not get main container logs: ' + error);
        return;
      }
      if (requiresContext) {
        // Standalone wraps the Kubernetes error while multi-user reads return it directly.
        const cause = error instanceof Error ? (error.cause ?? error) : error;
        if (cause instanceof ApiException && cause.code === 429) {
          const retryAfter = cause.headers['retry-after'];
          if (retryAfter) res.setHeader('Retry-After', retryAfter);
          res.status(429).send('Log service busy. Retry later.');
          return;
        }
        const status = errorStatus(cause);
        res.status(status === 401 || status === 403 ? 403 : 500).send('Could not read run logs');
        return;
      }
      res.status(500).send('Could not get main container logs: ' + error);
    };

    // Check access to namespace if podNamespace is provided
    if (!requiresContext && podNamespace) {
      try {
        const authError = await authorizeFn(
          {
            verb: AuthorizeVerbEnum.GET,
            resources: AuthorizeResourcesEnum.VIEWERS,
            namespace: podNamespace,
          },
          req,
        );
        if (authError) {
          res.status(403).send('Access denied to namespace');
          return;
        }
      } catch (error) {
        console.error('Authorization error:', error);
        res.status(500).send('Authorization check failed');
        return;
      }
    }

    const controller = new AbortController();
    const cancelRead = () => controller.abort();
    if (res.destroyed || res.writableEnded) return;
    res.once('close', cancelRead);
    try {
      if (requiresContext && !authorizedReader) {
        throw new PodLogAccessError(503, 'Run log authorization is not configured');
      }
      const stream =
        requiresContext && authorizedReader
          ? await authorizedReader(req, controller.signal)
          : await getPodLogsStream(podName, createdAt, podNamespace, controller.signal);
      if (controller.signal.aborted || res.destroyed || res.writableEnded) {
        stream.destroy();
        return;
      }
      let settled = false;
      const cleanup = () => {
        stream.off('error', failOnce);
        stream.off('end', finishOnce);
        res.off('close', stopOnPrematureClose);
      };
      const failOnce = (err: Error) => {
        if (settled) {
          return;
        }
        settled = true;
        cleanup();
        stream.destroy();
        if (res.headersSent) {
          console.error('[pod-logs] aborting committed response:', err);
          res.destroy();
          return;
        }
        if (
          err?.message &&
          err.message?.indexOf('Unable to find pod log archive information') > -1
        ) {
          res.status(404).send('pod not found');
        } else {
          sendLogError(err);
        }
      };
      const finishOnce = () => {
        if (settled) {
          return;
        }
        settled = true;
        cleanup();
        res.end();
      };
      const stopOnPrematureClose = () => {
        if (settled || res.writableFinished) {
          return;
        }
        settled = true;
        cleanup();
        controller.abort();
        stream.destroy();
      };
      stream.once('error', failOnce);
      stream.once('end', finishOnce);
      res.once('close', stopOnPrematureClose);

      // getObjectStream starts its pipeline before returning. A fast storage
      // failure can therefore precede this request-specific listener; inspect
      // the terminal state after attaching it so no event can fall in between.
      if (stream.errored) {
        failOnce(stream.errored);
        return;
      }
      if (stream.destroyed) {
        failOnce(new Error('Pod log stream closed before response streaming started'));
        return;
      }
      stream.pipe(res, { end: false });
    } catch (err) {
      if (!controller.signal.aborted && !res.destroyed) sendLogError(err);
    } finally {
      res.off('close', cancelRead);
    }
  };
}
