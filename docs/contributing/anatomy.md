# Pipeline Anatomy

A task can finish without an executor pod. A run can still be in progress
after its last component returns. To see why, follow one task through the
Argo Workflows backend, then look at how Kubeflow Pipelines (KFP) learns
that the workflow has finished.

## What runs where?

In this multi-user example, the platform runs in `kubeflow` and the run
belongs to `team-a`. Namespace names depend on the installation. In a
single-user deployment the two can be the same.

```mermaid
flowchart TB
    ui["Frontend<br/>Browser and KFP UI server"]
    api["KFP control plane · kubeflow<br/>API server and persistence agent"]
    wf["Kubernetes execution<br/>Argo controller in kubeflow<br/>Workflow resource in team-a"]
    pods["Task execution · team-a<br/>Driver plugin in the Argo agent pod<br/>Executor pod when work is needed"]
    ui <-->|"Run requests and results"| api
    api -->|"Create Workflow"| wf
    wf -.->|"Workflow events"| api
    wf -->|"Schedule pods"| pods
    pods -->|"Task state and artifact metadata"| api
    pods <-->|"Artifact files"| store[("Object storage")]
```

The UI server runs in `kubeflow` and serves the frontend to your browser.
The Argo controller and the persistence agent are long-running processes.
The **Argo agent pod** hosts the driver plugin for a workflow. The
**KFP persistence agent** watches workflows across runs. The two agents
have different jobs even when they share a namespace.

The driver and launcher use the API server's native [task API][tasks] and
[artifact API][artifacts]. For a dataset, the API stores its URI, metadata
and links to tasks. The launcher transfers the file itself to and from
[object storage](../concepts/pipeline-root.md).

## Follow one task

This pipeline has one task and one output file.

```python
from kfp import dsl


@dsl.component
def write_dataset(data: dsl.Output[dsl.Dataset]):
    with open(data.path, 'w') as f:
        f.write('score\n42\n')


@dsl.pipeline
def example():
    write_dataset()
```

The SDK compiles the pipeline to [IR YAML](../concepts/ir-yaml.md).
When you submit a run, the API server
[compiles the pipeline into an Argo Workflow][compile] and creates it in
the run namespace. The root driver records the pipeline's root task.
Argo watches the Workflow through the Kubernetes API. The diagram omits
the root task and shows the successful paths for `write_dataset`.

```mermaid
sequenceDiagram
    participant UI as Frontend
    participant API as KFP API
    participant W as Argo
    participant D as Driver
    participant E as Executor pod
    participant P as Persistence<br/>agent
    UI->>API: CreateRun
    API->>W: Create Workflow
    API-->>UI: Run ID
    W->>D: Resolve task inputs
    D->>API: FindCachedTask (if enabled)
    alt Cache hit
        D->>API: Record CACHED and reuse outputs
        D-->>W: Skip executor
    else Cache miss or caching disabled
        D->>API: Create task
        D-->>W: Return pod configuration
        W->>E: Start launcher
        E->>E: Run component<br/>Upload dataset
        E->>API: Record artifact and task result
        E-->>W: Pod completes
    end
    W-->>P: Final Workflow event
    P->>API: ReportWorkflow
    UI->>API: GetRun(view=FULL)
    API-->>UI: Run state and task details
```

- **Cache hit.** The [driver][driver] reuses a matching successful task in
  the same namespace. It copies output parameters and links existing
  artifacts to the new task. Argo evaluates the driver's
  [`cached-decision`][executor-condition] and skips the executor pod.
- **Cache miss or caching disabled.** The [launcher][launcher] runs the
  component command in the executor pod. For a lightweight Python component,
  the Python executor calls the user function. The launcher uploads the
  dataset and reports the task's outputs and final state through the API.

In a larger pipeline, other tasks or exit handlers may still be running. The
persistence agent reports workflow changes throughout the run. The diagram
shows its final report so you can distinguish it from task completion.

If you inspect the generated Workflow for this example, look for these
templates. Several templates can contribute to one task.

| Argo template | Role in the example |
| --- | --- |
| `system-dag-driver` | The driver plugin initializes the root task. |
| `system-container-driver` | The plugin resolves inputs, checks the cache and prepares the pod specification patch. |
| `system-container-executor` | This wrapper checks the cache decision before starting the implementation. |
| `system-container-impl` | The launcher runs the component in the executor pod on a miss. |

## How a controller handles change

A controller reacts to an event by reading the latest state and reconciling
it with the desired state. For example, the persistence agent keeps KFP's
run record in sync with the Workflow that Argo updates.

```mermaid
flowchart TD
    watch["Informer observes a Workflow change"] --> queue["Queue the namespace/name key"]
    queue --> read["Worker reads the latest Workflow"]
    read --> sync["Reconcile the run via ReportWorkflow"]
    sync --> result{"Result"}
    result -->|Transient error| retry["Requeue with backoff"]
    retry --> queue
    result -->|Success or permanent error| done["Clear retry history for this key"]
```

If a workflow changes twice before the worker runs, both events can share
one queue entry. The [worker][worker] queues a key so the [saver][saver]
can read the latest object from the informer cache. A temporary API failure
schedules a retry. A permanent error ends that attempt until a new event
or resync makes the key eligible again.

[tasks]: https://github.com/kubeflow/pipelines/blob/main/backend/api/v2/run.proto
[artifacts]: https://github.com/kubeflow/pipelines/blob/main/backend/api/v2/artifact.proto
[compile]: https://github.com/kubeflow/pipelines/blob/main/backend/src/apiserver/template/v2_template.go
[driver]: https://github.com/kubeflow/pipelines/blob/main/backend/src/v2/driver/container.go
[executor-condition]: https://github.com/kubeflow/pipelines/blob/main/backend/src/v2/compiler/argocompiler/container.go
[launcher]: https://github.com/kubeflow/pipelines/blob/main/backend/src/v2/component/launcher_v2.go
[worker]: https://github.com/kubeflow/pipelines/blob/main/backend/src/agent/persistence/worker/persistence_worker.go
[saver]: https://github.com/kubeflow/pipelines/blob/main/backend/src/agent/persistence/worker/workflow_saver.go
