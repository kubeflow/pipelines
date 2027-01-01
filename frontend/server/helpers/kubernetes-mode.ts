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

// Whether this server has a cluster. With DISABLE_KUBERNETES=true the user's kubeconfig is ignored.
//
// Read at module load, when the kubeconfig would be read. The server's configuration confirms it
// later.
let disabled = ['true', '1'].includes((process.env.DISABLE_KUBERNETES ?? '').toLowerCase());

/** Says whether this server runs without a cluster. */
export function setKubernetesDisabled(value: boolean): void {
  disabled = value;
}

/** Reports whether this server has a cluster to ask. */
export function kubernetesEnabled(): boolean {
  return !disabled;
}

/** Says that what `what` names is not to be had from a server that runs without a cluster. */
export function needsClusterMessage(what: string): string {
  return (
    `${what} a Kubernetes cluster, and this server runs without one ` +
    '(DISABLE_KUBERNETES=true). Run Kubeflow Pipelines on a cluster to use it.'
  );
}

/** Thrown instead of asking a cluster, on a server that runs without one. */
export class KubernetesDisabledError extends Error {
  constructor() {
    super(needsClusterMessage('This needs'));
    this.name = 'KubernetesDisabledError';
  }
}
