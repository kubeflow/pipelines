# Installation

As an alternative to deploying Kubeflow Pipelines (KFP) as part of the [Community distribution](https://www.kubeflow.org/docs/started/installing-kubeflow),
you can also choose to deploy only Kubeflow Pipelines standalone.

You should be familiar with [Kubernetes](https://kubernetes.io/docs/home/),
[kubectl](https://kubernetes.io/docs/reference/kubectl/overview/), and [kustomize](https://kustomize.io/).

Check [supported platforms](supported-platforms.md) for architecture support by
release, shared image tags, and pipeline component image requirements. ARM64
support begins with 3.0; the 2.x examples below retain the 2.x support policy.

Starting with 3.0, the GCP and development overlays no longer install the GCP
inverse-proxy agent. See [replacement access and cleanup guidance](gcp-inverse-proxy-removal.md)
if you use that integration. Existing 2.x releases are unchanged.

> **Note:** Replace `2.17.0` with the Kubeflow Pipelines release you want to
> install. See the [releases page](https://github.com/kubeflow/pipelines/releases)
> for available versions.

## Upgrading existing installations

Existing installations must upgrade through **2.18** before moving to 3.0 or the `main` development branch.
Complete the [2.18 upgrade and verification steps](https://github.com/kubeflow/pipelines/blob/release-2.18/docs/operator-guides/upgrade-2.18.md),
including recurring-run adoption where applicable and the UI shared signing-key
rollout. Do not apply manifests from `main` directly to an older installation.

> **Warning:** KFP 3.0 stops installing the legacy Application controller and CRD.
> Before upgrading, pause reconciliation and protect the shared
> `applications.app.k8s.io` CRD from pruning. Deleting it removes Applications
> across all namespaces. The legacy KFP Application sets `addOwnerRef: true`,
> so pruning it can also delete KFP workloads.
>
> If the controller manages other Applications, **stop the upgrade** and coordinate
> migration with their owners. Keep the shared controller and its resources protected
> from pruning. Do not resume reconciliation or pruning until the KFP Application
> has been safely orphaned or protected from deletion and you have verified its workloads.
>
> If the controller manages only KFP, stop it and delete only the verified KFP
> Application with `--cascade=orphan`. Verify the workloads before removing the
> old controller resources and resuming reconciliation. Applying the new manifests
> alone leaves the old controller running.

Before upgrading a multi-user installation, verify the
[3.0 recurring-run prerequisite](upgrade-3.0-schedules.md) on 2.18. This check
does not establish readiness for the separate MLMD migration or restore
support for V1 pipelines.

The 2.18 UI uses `Recreate` for first signing-key adoption. After that rollout
completes, the 3.0 manifests use rolling UI updates with the same Secret. Preserve the
Secret across the upgrade and allow capacity for one additional UI Pod; see
[UI signing-key configuration](server-config.md#tensorboard-proxy-signing-secret).
Fresh installations do not need to install 2.18 first.

## Deploying Kubeflow Pipelines

### 1. Deploy the Kubeflow Pipelines development flavor standalone and non-production for first experiments:

```bash
export PIPELINE_VERSION=2.17.0
kubectl apply -k "github.com/kubeflow/pipelines/manifests/kustomize/cluster-scoped-resources?ref=$PIPELINE_VERSION"
kubectl wait --for condition=established --timeout=60s crd/workflows.argoproj.io
case "$PIPELINE_VERSION" in
  2.*|v2.*|release-2.*)
    kubectl wait --for condition=established --timeout=60s crd/applications.app.k8s.io
    ;;
esac
kubectl apply -k "github.com/kubeflow/pipelines/manifests/kustomize/env/dev?ref=$PIPELINE_VERSION"
```

### 2. Deploy Kubeflow Pipelines as part of the community distribution for production ready environments:

This includes proper RBAC and security settings for multi-tenant enterprise environments.

- [Install just KFP](https://github.com/kubeflow/manifests#kubeflow-pipelines)
- [Reproducible GHA workflow](https://github.com/kubeflow/manifests/blob/master/.github/workflows/pipeline_test.yaml)
- [Install with a single command](https://github.com/kubeflow/manifests#install-with-a-single-command)

### 3. Deploying Kubeflow Pipelines in Kubernetes Native API Mode for non-production experiments:

Kubeflow Pipelines can be deployed in Kubernetes native API mode, which stores pipeline definitions as Kubernetes Custom Resources instead of using external database storage. This mode provides better integration with Kubernetes native tooling and GitOps workflows.

```bash
export PIPELINE_VERSION=2.17.0
kubectl apply -k "github.com/kubeflow/pipelines/manifests/kustomize/cluster-scoped-resources?ref=$PIPELINE_VERSION"
kubectl wait --for condition=established --timeout=60s crd/workflows.argoproj.io
kubectl apply -f https://github.com/cert-manager/cert-manager/releases/download/v1.18.2/cert-manager.yaml
kubectl wait --for=condition=Ready pod -l app.kubernetes.io/instance=cert-manager -n cert-manager --timeout=300s
kubectl apply -k "github.com/kubeflow/pipelines/manifests/kustomize/env/cert-manager/platform-agnostic-k8s-native?ref=$PIPELINE_VERSION"
# Alternatively, for multi-user environments with multiple teams or users requiring isolation and RBAC controls on who can access which pipelines (still not production-ready like the community distribution), you can use the multi-user Kubernetes native mode (requires Istio to be installed, so we strongly recommend using the community distribution instead):
# kubectl apply -k "github.com/kubeflow/pipelines/manifests/kustomize/env/cert-manager/platform-agnostic-multi-user-k8s-native?ref=$PIPELINE_VERSION"
```

> 💡 **Migration Note**: If you are upgrading from a previous version not deployed in Kubernetes native API mode, consider leveraging the [migration script](https://github.com/kubeflow/pipelines/tree/master/tools/k8s-native) to export all existing pipelines and pipeline versions as Kubernetes manifests which can be applied after upgrading Kubeflow Pipelines.

## Deploying Kubeflow Pipelines with Pod-to-Pod TLS Enabled

Kubeflow Pipelines can be deployed with pod-to-pod TLS enabled. The API server serves over TLS, and all connecting deployments are mounted with CA certificates. This mode provides enhanced security.

Deploy KFP on a KinD cluster with pod-to-pod TLS enabled using the Makefile target [here](https://github.com/kubeflow/pipelines/blob/master/backend/Makefile). The corresponding manifests can be manually accessed [here](https://github.com/kubeflow/pipelines/tree/master/manifests/kustomize/env/cert-manager/platform-agnostic-standalone-tls).

## Accessing the Kubeflow Pipelines UI

The Kubeflow Pipelines deployment requires approximately 3 minutes to complete.

### Standalone / non-production

```bash
kubectl port-forward -n kubeflow svc/ml-pipeline-ui 8080:80
```

Open http://localhost:8080 on your browser to see the Kubeflow Pipelines UI.

### Community Distribution

[Port-Forward / LoadBalancer / Ingress](https://github.com/kubeflow/manifests#port-forward)
