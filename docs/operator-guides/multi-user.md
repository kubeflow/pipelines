# Multi-user Isolation

Multi-user isolation for Kubeflow Pipelines is part of Kubeflow's overall profile and namespace isolation strategy.

:::{tip}
Kubeflow Pipelines multi-user isolation is only supported in [Kubeflow Community Distribution](https://www.kubeflow.org/docs/started/installing-kubeflow/#kubeflow-community-distribution) deployments.
Refer to [profiles and namespaces](https://www.kubeflow.org/docs/components/central-dash/profiles/) for common operations like [managing profile contributors](https://www.kubeflow.org/docs/components/central-dash/profiles/#manage-profile-contributors).
:::

## How are resources separated?

Kubeflow Pipelines separates resources using Kubernetes namespaces that are managed by [Kubeflow Profiles](https://www.kubeflow.org/docs/components/central-dash/profiles/).
Other users cannot see resources in your Profile/Namespace without permission, because the Kubeflow Pipelines API server
rejects requests for namespaces that the current user is not authorized to access.

"Experiments" belong to namespaces directly, runs and recurring runs belong to their parent experiment's namespace.

"Pipeline Runs" are executed in user namespaces, so that users can leverage Kubernetes namespace isolation.
For example, they can configure different secrets for other services in different namespaces.

:::{warning}
Kubeflow makes no hard security guarantees about Profile isolation.
<br>
User profiles have no additional isolation beyond what is provided by Kubernetes Namespaces.
:::

## When using the UI

When you visit the Kubeflow Pipelines UI from the Kubeflow Dashboard, it only shows "experiments", "runs", and "recurring runs" in your chosen namespace.
Similarly, when you create resources from the UI, they also belong to the namespace you have chosen.

Pipeline definitions can be private to a namespace or shared across namespaces.
Private uploads use the selected namespace; shared uploads require publishing
permission in the KFP installation namespace. See the
[2.18 RBAC migration guide](rbac-migration-2.18.md) for SDK arguments, custom
roles, and private pipeline references.

## When using the SDK

How to connect Pipelines SDK to Kubeflow Pipelines will depend on __what kind__ of Kubeflow deployment you have, and __from where you are running your code__.

* [Full Kubeflow (from inside cluster)](../user-guides/core-functions/connect-api.md#kubeflow-community-distribution---inside-the-cluster)
* [Full Kubeflow (from outside cluster)](../user-guides/core-functions/connect-api.md#kubeflow-community-distribution---outside-the-cluster)
* [Standalone Kubeflow Pipelines (from inside cluster)](../user-guides/core-functions/connect-api.md#standalone-kfp---inside-the-cluster)
* [Standalone Kubeflow Pipelines (from outside cluster)](../user-guides/core-functions/connect-api.md#standalone-kfp---outside-the-cluster)

The following Python code will create an experiment (and associated run) from a Pod inside a full Kubeflow cluster.

```python
import kfp

# the namespace in which you deployed Kubeflow Pipelines
kubeflow_namespace = "kubeflow"

# the namespace of your pipelines user (where the pipeline will be executed)
user_namespace = "jane-doe"

# the KF_PIPELINES_SA_TOKEN_PATH environment variable is used when no `path` is set
# the default KF_PIPELINES_SA_TOKEN_PATH is /var/run/secrets/kubeflow/pipelines/token
credentials = kfp.client.ServiceAccountTokenVolumeCredentials(path=None)

# create a client
client = kfp.Client(host=f"http://ml-pipeline-ui.{kubeflow_namespace}", credentials=credentials)

# create an experiment
client.create_experiment(name="<YOUR_EXPERIMENT_ID>", namespace=user_namespace)
print(client.list_experiments(namespace=user_namespace))

# create a pipeline run
client.run_pipeline(
    experiment_id="<YOUR_EXPERIMENT_ID>",  # the experiment determines the namespace
    job_name="<YOUR_RUN_NAME>",
    pipeline_id="<YOUR_PIPELINE_ID>"  # the pipeline definition to run
)
print(client.list_runs(experiment_id="<YOUR_EXPERIMENT_ID>"))
print(client.list_runs(namespace=user_namespace))
```

:::{tip}
* To set a default namespace for Pipelines SDK commands, use the {py:meth}`kfp.Client().set_user_namespace() <kfp.client.Client.set_user_namespace>` method,
  this method stores your user namespace in a configuration file at `$HOME/.config/kfp/context.json`.
  Pipeline uploads still require an explicit `namespace=` argument for private pipelines.
* Detailed documentation for `kfp.Client()` can be found in the [Kubeflow Pipelines SDK Reference](../sdk/source/client.rst).
:::

## When using the REST API

When calling the [Kubeflow Pipelines REST API](../reference/api/kubeflow-pipeline-api-spec.md), a namespace argument is required for experiment APIs.
<br>
Set `namespace` when creating experiments and listing runs. Runs refer to their
parent experiment by `experiment_id` and their uploaded pipeline version by
`pipeline_version_reference`.

```python
import kfp
from kfp.server_api import V2Experiment, V2PipelineVersionReference, V2Run

user_namespace = "jane-doe"
credentials = kfp.client.ServiceAccountTokenVolumeCredentials(path=None)
client = kfp.Client(host="http://ml-pipeline-ui.kubeflow", credentials=credentials)

experiment = client._experiment_api.experiment_service_create_experiment(
    experiment=V2Experiment(display_name="My experiment", namespace=user_namespace)
)
run = client._run_api.run_service_create_run(
    run=V2Run(
        display_name="My run",
        experiment_id=experiment.experiment_id,
        pipeline_version_reference=V2PipelineVersionReference(
            pipeline_id="<YOUR_PIPELINE_ID>",
            pipeline_version_id="<YOUR_PIPELINE_VERSION_ID>",
        ),
    )
)
runs = client._run_api.run_service_list_runs(
    namespace=user_namespace, experiment_id=experiment.experiment_id
)
```

## Pipeline workload credentials

Pipeline pods record tasks and artifacts through the API server. In multi-user
mode, these writes are authorized against the owning run:

| Operation | Required permission | Namespace checked |
| --- | --- | --- |
| Create or update tasks | `update` on `runs.pipelines.kubeflow.org` | Run namespace |
| Create artifacts or artifact-task links | `create` on `artifacts.pipelines.kubeflow.org` and `update` on `runs.pipelines.kubeflow.org` | Run namespace |

The shipped `pipeline-runner` and `kubeflow-pipelines-edit` roles grant these
permissions. Custom workload roles need the same rules. KFP sends only the
username, not groups, in its SubjectAccessReview for token-authenticated callers,
so bind the role to the workload service account rather than relying on a
group-only grant.

Launcher and importer containers receive a projected service account token at
`/var/run/secrets/kfp/token` with audience
`<TOKEN_REVIEW_AUDIENCE>/runs/<run ID>`, normally
`pipelines.kubeflow.org/runs/<run ID>`. The driver requests a Pod-bound token with
the same audience through the TokenRequest API. The API server accepts such a
token only for requests bound to that run, including cache lookups in the run's
namespace; it cannot authorize requests for another run or other namespace-wide
requests. It can authorize any operation on its own run that the service
account's RBAC allows. The launcher runs in the component's main container, so
component code can read this token.

The API server checks the identity header configured by `USERID_HEADER`
(`kubeflow-userid` by default) before bearer tokens. Allow direct access to the
API server only from trusted proxies and workloads, using the deployment's network
and Istio policies, and strip caller-supplied identity headers at that trust
boundary. On an untrusted path, a forged identity header is not proof of identity.

## Current limitations

### Resources without isolation

The following resources do not currently support isolation and are shared without access control:

* Artifacts, Executions, and other metadata entities in [Machine Learning Metadata (MLMD)](https://www.tensorflow.org/tfx/guide/mlmd).

## Mirror the profile controller for air-gapped installations

Before applying the multi-user manifests, mirror
`ghcr.io/kubeflow/kfp-profile-controller` at the tag used by your installation.
Main uses `master` after the default-branch image has been published. Copy the
image index and its platform manifests if the cluster uses both AMD64 and ARM64.

An existing Kustomize image override for `docker.io/alpine/k8s` no longer
matches this controller. Add an entry for the new source name to your install
overlay. For example, if the mirror preserves the tag:

```yaml
images:
- name: ghcr.io/kubeflow/kfp-profile-controller
  newName: registry.example.com/kubeflow/kfp-profile-controller
```

For a digest-pinned installation, set `digest` on this entry to the digest
verified in your mirror. Render the overlay with `kubectl kustomize` and
check the image in the `kubeflow-pipelines-profile-controller` Deployment
before applying it. Keep the previous runtime in the mirror for rollback.

## Roll back the profile controller runtime

If profiles stop reconciling after switching to the KFP profile-controller image,
restore the previous runtime in your installation's Kustomize overlay. The
following example uses a mirrored copy of the Alpine runtime shipped immediately
before the switch. For an air-gapped cluster, substitute the repository and tag
available in your mirror, or replace `newTag` with its verified `digest`:

```yaml
images:
- name: ghcr.io/kubeflow/kfp-profile-controller
  newName: registry.example.com/alpine/k8s
  newTag: 1.37.3
```

If your cluster pulls directly from Docker Hub, use `docker.io/alpine/k8s` as
the `newName`. If you used a different runtime, use its known-good tag or digest.
Replace any existing override for this image, including its digest. Apply the
overlay through your normal deployment process. This changes the runtime while
preserving the mounted controller code, profile credentials, and stored artifacts.

```bash
kubectl -n kubeflow rollout status deployment/kubeflow-pipelines-profile-controller --timeout=360s
```

Use your installation namespace if it differs from `kubeflow`. Verify that a
profile reconciles and can read and write artifacts with its existing credentials.
To return to the KFP image, restore the original overlay, reapply it, and repeat
these checks.
