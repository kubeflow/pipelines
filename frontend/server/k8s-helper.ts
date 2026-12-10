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

import {
  CoreV1Api,
  CustomObjectsApi,
  KubeConfig,
  V1Pod,
  V1ConfigMap,
} from '@kubernetes/client-node';
import { createHash } from 'node:crypto';
import * as fs from 'fs';
import { KubernetesDisabledError, kubernetesEnabled } from './helpers/kubernetes-mode.js';
import { PartialArgoWorkflow } from './workflow-helper.js';
import { findFileOnPodVolume, isAllowedResourceName } from './utils.js';

// If this is running inside a k8s Pod, its namespace should be written at this
// path, this is also how we can tell whether we're running in the cluster.
const namespaceFilePath = '/var/run/secrets/kubernetes.io/serviceaccount/namespace';
let serverNamespace: string | undefined = undefined;

// Constants for creating customer resource Viewer.
const viewerGroup = 'kubeflow.org';
const viewerVersion = 'v1beta1';
const viewerPlural = 'viewers';

// Constants for argo workflow
const workflowGroup = 'argoproj.io';
const workflowVersion = 'v1alpha1';
const workflowPlural = 'workflows';

/** Default pod template spec used to create tensorboard viewer. */
export const defaultPodTemplateSpec = {
  spec: {
    containers: [{}],
  },
};

// The file path contains pod namespace when in Kubernetes cluster.
if (fs.existsSync(namespaceFilePath)) {
  serverNamespace = fs.readFileSync(namespaceFilePath, 'utf-8').trim();
}

interface KubernetesClients {
  core: CoreV1Api;
  customObjects: CustomObjectsApi;
}
let kubernetesClients: KubernetesClients | undefined;

/**
 * The clients of the cluster that the kubeconfig selects, or that this server runs
 * in. A server that runs without a cluster has none, and reads no kubeconfig:
 * neither one that selects a cluster which is not its own, nor one that cannot be
 * read. What asks for a client there is refused.
 */
function clients(): KubernetesClients {
  if (!kubernetesEnabled()) {
    throw new KubernetesDisabledError();
  }
  if (!kubernetesClients) {
    const kc = new KubeConfig();
    // This loads kubectl config when not in cluster.
    kc.loadFromDefault();
    kubernetesClients = {
      core: kc.makeApiClient(CoreV1Api),
      customObjects: kc.makeApiClient(CustomObjectsApi),
    };
  }
  return kubernetesClients;
}
// A server with a cluster reads its kubeconfig as it starts: one that cannot be
// read stops it then, not at the first request that needs the cluster.
if (kubernetesEnabled()) {
  clients();
}

function getConfiguredServerNamespace(): string | undefined {
  return serverNamespace || process.env.FRONTEND_SERVER_NAMESPACE?.trim() || undefined;
}

/**
 * Returns the namespace the frontend server itself runs in (read from the
 * mounted service account when in-cluster, or from FRONTEND_SERVER_NAMESPACE
 * otherwise).
 *
 * Security: This is the only namespace the ml-pipeline-ui service account is
 * permitted to read Secrets from. Callers use it to ensure the UI never reads
 * Secrets from a customer/user namespace. See:
 * https://github.com/kubeflow/pipelines/pull/12860
 */
export function getServerNamespace(): string | undefined {
  return getConfiguredServerNamespace();
}

function resolveNamespace(providedNamespace?: string): string | undefined {
  return providedNamespace || getConfiguredServerNamespace();
}

function getNameOfViewerResource(logdir: string): string {
  return 'viewer-' + createHash('sha1').update(logdir, 'utf8').digest('hex');
}

function unwrapCustomObject<T>(resource: T | { body?: T } | undefined | null): T | undefined {
  if (!resource) {
    return undefined;
  }
  return (resource as { body?: T }).body ?? (resource as T);
}

/**
 * Parse logdir to Support volume:// url in logdir,
 * otherwise, there's no need to parse logdir, we can just use them.
 */
function parseTensorboardLogDir(logdir: string, podTemplateSpec: object): string {
  const urls: string[] = [];
  const seriesParts = logdir.split(',');
  for (const seriesPart of seriesParts) {
    const strPath = seriesPart.replace(/Series\d+:/g, '');
    if (!strPath.startsWith('volume://')) {
      urls.push(strPath);
      continue;
    }
    // volume storage: parse real local mount path
    const pathParts = strPath.substr('volume://'.length).split('/');
    const bucket = pathParts[0];
    const key = pathParts.slice(1).join('/');

    const [filePath, err] = findFileOnPodVolume(podTemplateSpec, {
      volumeMountName: bucket,
      filePathInVolume: key,
      containerNames: undefined,
    });
    if (err) {
      throw new Error(err);
    }
    urls.push(filePath);
  }
  return urls.length === 1 ? urls[0] : urls.map((c, i) => `Series${i + 1}:` + c).join(',');
}

/**
 * Create Tensorboard instance via CRD with the given logdir if there is no
 * existing Tensorboard instance.
 */
export async function newTensorboardInstance(
  logdir: string,
  namespace: string,
  tfImageName: string,
  tfversion: string,
  podTemplateSpec: object = defaultPodTemplateSpec,
): Promise<void> {
  const currentPod = await getTensorboardInstance(logdir, namespace);
  if (currentPod.viewerName) {
    if (tfversion === currentPod.tfVersion) {
      return;
    } else {
      throw new Error(
        `There's already an existing tensorboard instance with a different version ${currentPod.tfVersion}`,
      );
    }
  }
  const tensorboardImage = tfImageName + (tfversion ? `:${tfversion}` : '');
  const body = {
    apiVersion: viewerGroup + '/' + viewerVersion,
    kind: 'Viewer',
    metadata: {
      name: getNameOfViewerResource(logdir),
      namespace,
    },
    spec: {
      podTemplateSpec,
      tensorboardSpec: {
        logDir: parseTensorboardLogDir(logdir, podTemplateSpec),
        tensorflowImage: tensorboardImage,
      },
      type: 'tensorboard',
    },
  };
  await clients().customObjects.createNamespacedCustomObject({
    group: viewerGroup,
    version: viewerVersion,
    namespace,
    plural: viewerPlural,
    body,
  });
}

/**
 * Finds a running TensorBoard instance created via CRD with the given logdir
 * and returns the viewer resource name together with its image metadata.
 */
export async function getTensorboardInstance(
  logdir: string,
  namespace: string,
): Promise<{ viewerName: string; tfVersion: string; image: string }> {
  return await clients()
    .customObjects.getNamespacedCustomObject({
      group: viewerGroup,
      version: viewerVersion,
      namespace,
      plural: viewerPlural,
      name: getNameOfViewerResource(logdir),
    })
    .then(
      // remove to check viewer.body.spec.tensorboardSpec.logDir===logdir
      // actually getNameOfViewerResource(logdir) may have hash collision
      // but if there is a hash collision, not check logdir will return error tensorboard link
      // if check logdir and then create Viewer CRD with same name will break anyway.
      // TODO fix hash collision
      (viewer: any) => {
        const viewerResource = unwrapCustomObject<any>(viewer);
        if (
          viewerResource &&
          viewerResource.metadata &&
          viewerResource.spec &&
          viewerResource.spec.type === 'tensorboard'
        ) {
          const image = viewerResource.spec.tensorboardSpec.tensorflowImage;
          const tfImageParts = image.split(':', 2);
          const tfVersion = tfImageParts.length === 2 ? tfImageParts[1] : '';
          return { viewerName: viewerResource.metadata.name, tfVersion: tfVersion, image };
        } else {
          return { viewerName: '', tfVersion: '', image: '' };
        }
      },
      // No existing custom object with the given name, i.e., no existing
      // tensorboard instance.
      (err) => {
        // This is often expected, so only use debug level for logging.
        console.debug(
          `Failed getting viewer custom object for logdir=${logdir} in ${namespace} namespace, err: `,
          err?.body || err,
        );
        return { viewerName: '', tfVersion: '', image: '' };
      },
    );
}

/**
 * Finds a running TensorBoard instance with the given logdir and deletes it.
 */

export async function deleteTensorboardInstance(logdir: string, namespace: string): Promise<void> {
  const currentPod = await getTensorboardInstance(logdir, namespace);
  if (!currentPod.viewerName) {
    return;
  }

  const viewerName = getNameOfViewerResource(logdir);

  await clients().customObjects.deleteNamespacedCustomObject({
    group: viewerGroup,
    version: viewerVersion,
    namespace,
    plural: viewerPlural,
    name: viewerName,
  });
}

/**
 * Polls every second for a running TensorBoard instance with the given logdir
 * and resolves with the viewer resource name once it appears, or rejects if a
 * timeout expires.
 */
export function waitForTensorboardInstance(
  logdir: string,
  namespace: string,
  timeout: number,
): Promise<string> {
  const start = Date.now();
  return new Promise((resolve, reject) => {
    const poll = async () => {
      if (Date.now() - start > timeout) {
        reject('Timed out waiting for tensorboard');
        return;
      }

      try {
        const tensorboardInstance = await getTensorboardInstance(logdir, namespace);
        if (tensorboardInstance.viewerName) {
          resolve(tensorboardInstance.viewerName);
          return;
        }
      } catch (error) {
        reject(error);
        return;
      }

      setTimeout(poll, 1000);
    };

    setTimeout(poll, 1000);
  });
}

export function getPodLogs(
  podName: string,
  podNamespace?: string,
  containerName: string = 'main',
): Promise<string> {
  podNamespace = resolveNamespace(podNamespace);
  if (!podNamespace) {
    throw new Error(
      `podNamespace is not specified and cannot get namespace from ${namespaceFilePath}.`,
    );
  }
  return clients()
    .core.readNamespacedPodLog({ name: podName, namespace: podNamespace, container: containerName })
    .then(
      (response: string) => response || '',
      (error: any) => {
        throw new Error(JSON.stringify(error.body), { cause: error });
      },
    );
}

export interface K8sError {
  message: string;
  additionalInfo?: any;
  statusCode?: number;
}
/** Preserve Kubernetes status codes so log fallback is limited to genuine 404s. */
export function getPodForLogAuthorization(podName: string, namespace: string) {
  return clients().core.readNamespacedPod({ name: podName, namespace });
}

export function getAuthorizedPodLogs(
  podName: string,
  namespace: string,
  container: string,
): Promise<string> {
  return clients().core.readNamespacedPodLog({ name: podName, namespace, container });
}

export async function getPod(
  podName: string,
  podNamespace: string,
): Promise<[V1Pod, undefined] | [undefined, K8sError]> {
  try {
    const pod = await clients().core.readNamespacedPod({ name: podName, namespace: podNamespace });
    return [pod, undefined];
  } catch (error) {
    if (error instanceof KubernetesDisabledError) {
      return [undefined, { message: error.message }];
    }
    let userMessage = `Could not get pod ${podName} in namespace ${podNamespace}`;
    if (!isAllowedResourceName(podName) || !isAllowedResourceName(podNamespace)) {
      userMessage = `Invalid resource name`;
    }
    return [undefined, { message: userMessage }];
  }
}

/**
 * Retrieves a configmap.
 * @param configMapName name of the configmap
 * @param configMapNamespace namespace of the configmap
 */
export async function getConfigMap(
  configMapName: string,
  configMapNamespace: string,
): Promise<[V1ConfigMap, undefined] | [undefined, K8sError]> {
  try {
    const configMap = await clients().core.readNamespacedConfigMap({
      name: configMapName,
      namespace: configMapNamespace,
    });
    return [configMap, undefined];
  } catch (error) {
    if (error instanceof KubernetesDisabledError) {
      return [undefined, { message: error.message }];
    }
    let userMessage = `Could not get configMap ${configMapName} in namespace ${configMapNamespace}`;
    if (!isAllowedResourceName(configMapName) || !isAllowedResourceName(configMapNamespace)) {
      return [undefined, { message: 'Invalid resource name' }];
    }
    const apiError = error as { body?: unknown; code?: number };
    return [
      undefined,
      {
        message: userMessage,
        additionalInfo: apiError?.body || error,
        statusCode: apiError?.code,
      },
    ];
  }
}

// Golang style result type including an error.
export type Result<T, E = K8sError> = [T, undefined] | [undefined, E];
export async function listPodEvents(podName: string, podNamespace: string): Promise<Result<any>> {
  try {
    const events = await clients().core.listNamespacedEvent({
      namespace: podNamespace,
      fieldSelector: `involvedObject.namespace=${podNamespace},involvedObject.name=${podName},involvedObject.kind=Pod`,
    });
    return [events, undefined];
  } catch (error) {
    if (error instanceof KubernetesDisabledError) {
      return [undefined, { message: error.message }];
    }
    let userMessage = `Error when listing pod events for pod ${podName} in namespace ${podNamespace}`;
    if (!isAllowedResourceName(podName) || !isAllowedResourceName(podNamespace)) {
      userMessage = `Invalid resource name`;
    }
    return [undefined, { message: userMessage }];
  }
}

/**
 * Retrieves the argo workflow CRD.
 * @param workflowName name of the argo workflow
 * @param providedNamespace use this namespace when provided, otherwise default to server's namespace
 */
export async function getArgoWorkflow(
  workflowName: string,
  providedNamespace?: string,
): Promise<PartialArgoWorkflow> {
  const namespace = resolveNamespace(providedNamespace);
  if (!namespace) {
    throw new Error(`Cannot get namespace from ${namespaceFilePath}`);
  }

  const res = await clients().customObjects.getNamespacedCustomObject({
    group: workflowGroup,
    version: workflowVersion,
    namespace,
    plural: workflowPlural,
    name: workflowName,
  });

  return unwrapCustomObject<PartialArgoWorkflow>(res) as PartialArgoWorkflow;
}

/**
 * Retrieves k8s secret by key and decode from base64.
 * @param name name of the secret
 * @param key key in the secret
 * @param providedNamespace use this namespace when provided, otherwise default to server's namespace
 */
export async function getK8sSecret(name: string, key: string, providedNamespace?: string) {
  const namespace = resolveNamespace(providedNamespace);

  if (!namespace) {
    throw new Error(`Cannot get namespace from ${namespaceFilePath}`);
  }

  const k8sSecret = await clients().core.readNamespacedSecret({ name, namespace });
  const secretb64 = k8sSecret.data?.[key] || '';
  const buff = Buffer.from(secretb64, 'base64');
  return buff.toString('ascii');
}

export const TEST_ONLY = {
  get k8sV1Client(): CoreV1Api {
    return clients().core;
  },
  get k8sV1CustomObjectClient(): CustomObjectsApi {
    return clients().customObjects;
  },
  parseTensorboardLogDir,
  resolveNamespace,
};
