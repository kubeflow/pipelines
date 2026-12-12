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
import { PassThrough, Stream } from 'stream';
import {
  getK8sSecret,
  getArgoWorkflow,
  getPodLogs,
  getConfigMap,
  getServerNamespace,
} from './k8s-helper.js';
import {
  createS3ArtifactStore,
  ArtifactReadRequest,
  ArtifactStoreOptions,
  getObjectStream,
  parseArtifactStoreEndpoint,
} from './artifact-store.js';
import { PodLogSourceUnavailable, errorStatus } from './helpers/authorized-pod-logs.js';
import { isTrustedArtifactEndpoint } from './handlers/domain-checker.js';
import { CORE_SCHEMA, load as jsYamlLoad, mergeTag } from 'js-yaml';

export interface PartialArgoWorkflow {
  status: {
    artifactRepositoryRef?: ArtifactRepositoryRef;
    nodes?: ArgoWorkflowStatusNode;
  };
}

export interface ArtifactRepositoryRef {
  artifactRepository?: ArtifactRepository;
}

export interface ArtifactRepository {
  archiveLogs?: boolean;
  s3?: S3Artifact;
}

export interface ArgoWorkflowStatusNode {
  [key: string]: ArgoWorkflowStatusNodeInfo;
}

export interface ArgoWorkflowStatusNodeInfo {
  outputs?: {
    artifacts?: ArtifactRecord[];
  };
}

export interface ArtifactRecord {
  name?: string;
  s3: S3Key;
}

export interface S3Key {
  key: string;
}

export interface S3Artifact {
  accessKeySecret?: SecretSelector;
  bucket: string;
  endpoint: string;
  insecure: boolean;
  key: string;
  secretKeySecret?: SecretSelector;
}

export interface SecretSelector {
  key: string;
  name: string;
}

type PodLogArgs = [podName: string, createdAt: string, namespace?: string, signal?: AbortSignal];

/**
 * Compose a pod logs stream handler - i.e. a stream handler returns a stream
 * containing the pod logs.
 * @param handler a function that returns a stream.
 * @param fallback a fallback function that returns a stream if the initial handler
 * fails.
 */
export function composePodLogsStreamHandler<T = Stream>(
  handler: (...args: PodLogArgs) => Promise<T>,
  fallback?: (...args: PodLogArgs) => Promise<T>,
  canFallBack: (error: unknown) => boolean = () => true,
) {
  return async (...args: PodLogArgs) => {
    try {
      return await handler(...args);
    } catch (err) {
      const [, , , signal] = args;
      signal?.throwIfAborted();
      if (fallback && canFallBack(err)) {
        return fallback(...args);
      }
      throw err;
    }
  };
}

/**
 * Returns a stream containing the pod logs using kubernetes api.
 * @param podName name of the pod.
 * @param createdAt YYYY-MM-DD run was created. Not used.
 * @param namespace namespace of the pod (uses the same namespace as the server if not provided).
 * @param containerName container's name of the pod, the default value is 'main'.
 */
export async function getPodLogsStreamFromK8s(
  podName: string,
  createdAt: string,
  namespace?: string,
  containerName: string = 'main',
) {
  const stream = new PassThrough();
  try {
    stream.end(await getPodLogs(podName, namespace, containerName));
  } catch (error) {
    const cause = error instanceof Error ? (error.cause ?? error) : error;
    if (errorStatus(cause) === 404) throw new PodLogSourceUnavailable('Pod logs not found');
    throw error;
  }
  console.log(
    `Getting logs for pod, ${podName}, in namespace, ${namespace}, by calling the Kubernetes API.`,
  );
  return stream;
}

/**
 * Creates a pod-log stream handler using the information provided in the
 * workflow status (uses k8s api to retrieve the workflow and secrets).
 * @param trustedEndpoints object-store origins configured by the server operator.
 */
export function createPodLogsStreamFromWorkflow(
  trustedEndpoints: string[],
  readObject = getObjectStream,
) {
  const configuredEndpoints = [...trustedEndpoints];
  return toGetPodLogsStream(
    (podName, createdAt, namespace, signal) =>
      getPodLogsArtifactReadRequestFromWorkflow(
        podName,
        createdAt,
        namespace,
        configuredEndpoints,
        signal,
      ),
    readObject,
  );
}

/**
 * Returns a function that retrieves the pod log streams using the provided
 * getArtifactReadRequest function (an ArtifactReadRequest object specifies the
 * artifact bucket and key, with the corresponding artifact store).
 * @param getArtifactReadRequest function that returns an ArtifactReadRequest based
 * on the provided pod name and namespace (optional).
 */
export function toGetPodLogsStream(
  getArtifactReadRequest: (
    ...args: PodLogArgs
  ) => Promise<ArtifactReadRequest & { bucket: string }>,
  readObject = getObjectStream,
) {
  return async (podName: string, createdAt: string, namespace?: string, signal?: AbortSignal) => {
    const request = await getArtifactReadRequest(podName, createdAt, namespace, signal);
    signal?.throwIfAborted();
    console.log(`Getting logs for pod, ${podName}, from ${request.bucket}/${request.key}.`);
    return readObject({ ...request, signal });
  };
}

/** PartialArtifactRepositoriesValue is used to deserialize the contents of the
 * artifact-repositories configmap.
 */
interface PartialArtifactRepositoriesValue {
  s3?: {
    keyFormat: string;
  };
  gcs?: {
    keyFormat: string;
  };
  oss?: {
    keyFormat: string;
  };
  artifactory?: {
    keyFormat: string;
  };
}

/**
 * getKeyFormatFromArtifactRepositories attempts to retrieve an
 * artifact-repositories configmap from a specified namespace. It then parses
 * the configmap and returns a keyFormat value in its data field.
 * @param namespace namespace of the configmap
 */
export async function getKeyFormatFromArtifactRepositories(
  namespace: string,
): Promise<string | undefined> {
  try {
    const [configMap, k8sError] = await getConfigMap('artifact-repositories', namespace);
    if (configMap === undefined) {
      throw k8sError;
    }
    const artifactRepositories = configMap?.data?.['artifact-repositories'];
    if (artifactRepositories === undefined) {
      throw new Error(
        `artifact-repositories configmap in ${namespace} namespace is missing an artifact-repositories field.`,
      );
    }
    // js-yaml 5 resolves merge keys only when mergeTag is in the schema. The
    // configmap is user supplied and commonly shares fields between providers
    // through anchors, so without this an inherited keyFormat is lost.
    const artifactRepositoriesValue = jsYamlLoad(artifactRepositories, {
      schema: CORE_SCHEMA.withTags(mergeTag),
    }) as PartialArtifactRepositoriesValue;
    if ('s3' in artifactRepositoriesValue) {
      return artifactRepositoriesValue.s3?.keyFormat;
    } else if ('gcs' in artifactRepositoriesValue) {
      return artifactRepositoriesValue.gcs?.keyFormat;
    } else if ('oss' in artifactRepositoriesValue) {
      return artifactRepositoriesValue.oss?.keyFormat;
    } else if ('artifactory' in artifactRepositoriesValue) {
      return artifactRepositoriesValue.artifactory?.keyFormat;
    } else {
      throw new Error(
        'artifact-repositories configmap missing one of [s3|gcs|oss|artifactory] fields.',
      );
    }
  } catch (error) {
    console.log(error);
    return undefined;
  }
}

/**
 * Returns an ArtifactReadRequest with the provided storage options (an
 * ArtifactReadRequest object contains the artifact bucket and keys, with the
 * corresponding artifact store).
 * @param storeOptions Storage options to create an S3-compatible store.
 * @param bucket bucket containing the pod logs artifacts.
 * @param keyFormatDefault the default keyFormat for pod logs artifacts stored
 * in the bucket. This is overriden if there's an "artifact-repositories"
 * configmap in the target namespace with a keyFormat field.
 */
export function createPodLogsArtifactReadRequest(
  storeOptions: ArtifactStoreOptions,
  bucket: string,
  keyFormatDefault: string,
  artifactRepositoriesLookup: boolean,
) {
  return async (
    podName: string,
    createdAt: string,
    namespace: string = '',
    signal?: AbortSignal,
  ): Promise<ArtifactReadRequest & { bucket: string }> => {
    // Resolve a fresh store for each archive request.
    const store = await createS3ArtifactStore(storeOptions, 's3', bucket);
    signal?.throwIfAborted();
    const createdAtArray = createdAt.split('-');

    // If artifactRepositoriesLookup is enabled, try to extract they keyformat
    // from the configmap. Otherwise, just used the default keyFormat specified
    // in configs.ts.
    let keyFormatFromConfigMap = undefined;
    if (artifactRepositoriesLookup) {
      keyFormatFromConfigMap = await getKeyFormatFromArtifactRepositories(namespace);
    }
    let key: string;
    if (keyFormatFromConfigMap !== undefined) {
      key = keyFormatFromConfigMap;
    } else {
      key = keyFormatDefault;
    }

    key = key
      .replace(/\s+/g, '') // Remove all whitespace.
      .replace('{{workflow.name}}', podName.replace(/-system-container-impl-.*/, ''))
      .replace('{{workflow.creationTimestamp.Y}}', createdAtArray[0])
      .replace('{{workflow.creationTimestamp.m}}', createdAtArray[1])
      .replace('{{workflow.creationTimestamp.d}}', createdAtArray[2])
      .replace('{{pod.name}}', podName)
      .replace('{{workflow.namespace}}', namespace);

    if (!key.endsWith('/')) {
      key = key + '/';
    }
    key = key + 'main.log';

    // If there are unresolved template tags in the keyFormat, throw an error
    // that surfaces in the frontend's console log.
    if (key.includes('{') || key.includes('}')) {
      throw new Error(
        `keyFormat, which is defined in config.ts or through the ARGO_KEYFORMAT env var, appears to include template tags that are not supported. ` +
          `The resulting log key, ${key}, includes unresolved template tags and is therefore invalid.`,
      );
    }

    const regex = /^[a-zA-Z0-9\-._/]+$/; // Allow letters, numbers, -, ., _, /
    if (!regex.test(key)) {
      throw new Error(
        `The log key, ${key}, which is derived from keyFormat in config.ts or through the ARGO_KEYFORMAT env var, is an invalid path. ` +
          `Supported characters include: letters, numbers, -, ., _, and /.`,
      );
    }

    return { bucket, store, key };
  };
}

/**
 * Retrieves the bucket and pod log artifact key (as well as the
 * artifact store needed to retrieve them) from the corresponding argo workflow status.
 *
 * @param podName name of the pod to retrieve the logs.
 * @param trustedEndpoints object-store origins configured by the server operator.
 */
export async function getPodLogsArtifactReadRequestFromWorkflow(
  podName: string,
  _createdAt?: string,
  namespace?: string,
  trustedEndpoints: string[] = [],
  signal?: AbortSignal,
): Promise<ArtifactReadRequest & { bucket: string }> {
  let workflow: PartialArgoWorkflow;
  // We should probably parameterize this replace statement. It's brittle to
  // changes in implementation. But brittle is better than completely broken.
  let workflowName = podName.replace(/-system-container-impl-.*/, '');
  try {
    workflow = await getArgoWorkflow(workflowName, namespace);
  } catch (err) {
    if (errorStatus(err) === 404) throw new PodLogSourceUnavailable('Workflow not found');
    throw new Error(`Unable to retrieve workflow status: ${err}.`, { cause: err });
  }

  signal?.throwIfAborted();
  // archiveLogs can be set globally for the workflow as a whole and / or for
  // each individual task. The compiler sets it globally so we look for it in
  // the global field, which is documented here:
  // https://argo-workflows.readthedocs.io/en/release-3.4/fields/#workflow
  if (!workflow.status.artifactRepositoryRef?.artifactRepository?.archiveLogs) {
    throw new PodLogSourceUnavailable(
      'Unable to retrieve logs from artifact store; archiveLogs is disabled.',
    );
  }

  let artifacts: ArtifactRecord[] | undefined;
  if (workflow.status && workflow.status.nodes) {
    const nodeName = podName.replace('-system-container-impl', '');
    const node = workflow.status.nodes[nodeName];
    artifacts = node?.outputs?.artifacts || undefined;
  }
  if (!artifacts) {
    throw new PodLogSourceUnavailable('Unable to find corresponding log artifact in node.');
  }

  const logKey =
    artifacts.find((artifact: ArtifactRecord) => artifact.name === 'main-logs')?.s3.key || false;
  if (!logKey) {
    throw new PodLogSourceUnavailable('No artifact named "main-logs" for node.');
  }

  const s3Artifact = workflow.status.artifactRepositoryRef.artifactRepository.s3 || false;
  if (!s3Artifact) {
    throw new Error('Unable to find artifact repository information from workflow status.');
  }

  if (
    typeof s3Artifact.endpoint !== 'string' ||
    (s3Artifact.insecure !== undefined && typeof s3Artifact.insecure !== 'boolean')
  ) {
    throw new Error(
      'Artifact store endpoint must be a valid HTTP(S) origin consistent with insecure',
    );
  }
  const endpoint = parseArtifactStoreEndpoint(s3Artifact.endpoint, s3Artifact.insecure === true);
  if (!endpoint) {
    throw new Error(
      'Artifact store endpoint must be a valid HTTP(S) origin consistent with insecure',
    );
  }
  if (!isTrustedArtifactEndpoint(endpoint.origin, trustedEndpoints)) {
    throw new Error(
      'Artifact store endpoint is not allowed; add its exact origin to ALLOWED_ARTIFACT_ENDPOINTS',
    );
  }
  // Security: Only read the object-store credential Secret from the server's own
  // namespace. In multi-user deployments the run namespace is a customer/user
  // namespace, and the ml-pipeline-ui service account may not read Secrets there;
  // for those runs we instead use the frontend server's own configured
  // object-store credentials (MINIO_ACCESS_KEY / MINIO_SECRET_KEY, with the same
  // defaults as configs.ts). Those credentials own the shared bucket (SeaweedFS
  // in the kubeflow namespace), so the workflow-status log path works for user
  // namespaces against the shared store instead of building a doomed anonymous
  // client. See: https://github.com/kubeflow/pipelines/pull/12860
  //
  // Multi-user mode always supplies an explicit namespace (the pod-logs handler
  // rejects requests without one), so an omitted namespace only occurs in
  // standalone mode, where the run is effectively in the server namespace. We
  // therefore treat a missing namespace as the server namespace and read the
  // workflow-referenced Secret so custom object-store credentials are honored,
  // while still refusing to read Secrets from any user namespace.
  const serverNamespace = getServerNamespace();
  let accessKey: string | undefined;
  let secretKey: string | undefined;
  if (namespace && namespace === serverNamespace) {
    // Explicit server-namespace run (including multi-user runs whose namespace is
    // the server namespace): read the Secret and use whatever it yields, exactly
    // as before.
    ({ accessKey, secretKey } = await getArtifactStoreSecrets(s3Artifact, namespace, signal));
  } else if (!namespace && serverNamespace) {
    // Standalone run with an omitted namespace: read the workflow-referenced
    // Secret from the server namespace, falling back to the frontend's configured
    // env credentials only when the artifact repository does not reference a
    // Secret (getArtifactStoreSecrets returns no credentials).
    const { accessKey: readAccessKey = undefined, secretKey: readSecretKey = undefined } =
      await getArtifactStoreSecrets(s3Artifact, serverNamespace, signal);
    accessKey = readAccessKey || process.env.MINIO_ACCESS_KEY || 'minio';
    secretKey = readSecretKey || process.env.MINIO_SECRET_KEY || 'minio123';
  } else {
    // Cross-namespace (user-namespace) run, or an unknown server namespace: never
    // read a user-namespace Secret; use the frontend's own configured credentials.
    accessKey = process.env.MINIO_ACCESS_KEY || 'minio';
    secretKey = process.env.MINIO_SECRET_KEY || 'minio123';
  }

  signal?.throwIfAborted();
  const store = await createS3ArtifactStore(
    {
      accessKey,
      endPoint: endpoint.endPoint,
      port: endpoint.port ?? (endpoint.useSSL ? 443 : 80),
      secretKey,
      useSSL: endpoint.useSSL,
    },
    's3',
    s3Artifact.bucket,
  );
  return {
    bucket: s3Artifact.bucket,
    store,
    key: logKey,
  };
}

/**
 * Returns the k8s access key and secret used to connect to the s3 artifactory.
 * @param s3artifact s3artifact object describing the s3 artifactory config for argo workflow.
 */
async function getArtifactStoreSecrets(
  { accessKeySecret, secretKeySecret }: S3Artifact,
  namespace?: string,
  signal?: AbortSignal,
) {
  if (!accessKeySecret || !secretKeySecret) {
    return {};
  }
  const accessKey = await getK8sSecret(accessKeySecret.name, accessKeySecret.key, namespace);
  signal?.throwIfAborted();
  const secretKey = await getK8sSecret(secretKeySecret.name, secretKeySecret.key, namespace);
  return { accessKey, secretKey };
}
