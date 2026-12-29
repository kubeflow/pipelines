# Run Kubeflow Pipelines Locally Without Kubernetes

## Summary

The proposal is to run a standalone Kubeflow Pipelines (KFP) API server and UI locally, without
requiring Kubernetes, SeaweedFS, or a database server. Users would install the SDK with its `local`
extra, `pip install "kfp[local]"`, and run `kfp local ui`, then submit pipelines through the
existing SDK or UI.

This requires moving pipeline orchestration out of workflow-engine-specific abstractions and into a
KFP-owned runtime. The runtime would initially execute tasks through subprocess and Docker plugins,
with SQLite for metadata and local blob storage for artifacts. Existing Argo Workflows deployments
would continue to work as they do today.

## Motivation

Running KFP locally should provide a similar experience to running it on a cluster, including the
API, UI, run history, logs, and artifacts. Today, users must either deploy the distributed system or
use the Python SDK's local execution implementation, which duplicates orchestration functionality
and does not provide the full server experience.

Separating orchestration from workload execution would allow the same KFP functionality to be used
locally and with other execution backends. It would also make it possible to add backends such as
Kubernetes, AWS Lambda, or Knative without requiring them to implement pipeline semantics.

### Goals

1. Provide a local server experience using the existing pipeline IR, SDK submission APIs, and UI.
1. Share orchestration, persistence, and artifact handling rather than maintain a separate local
   pipeline engine.
1. Define workload execution and pipeline run workspace interfaces that do not depend on Kubernetes
   or Argo Workflows.

### Non-Goals

1. Removing Argo Workflows support or replacing the production Argo runtime, though the design
   should account for that future possibility.
1. Supporting scheduled workflows in deployments without the Kubernetes scheduled-workflow
   controller, including local and non-Kubernetes multi-worker deployments. Their APIs must reject
   requests explicitly, and the UI must disable the corresponding functionality.
1. Providing production multi-tenant isolation through the local subprocess or Docker executors.

## Proposal

The proposal is split into four phases so local execution can be delivered without first solving
distributed coordination. The design is inspired by MLflow's [job executor plugins RFC][mlflow-rfc]:
the framework owns scheduling and lifecycle semantics, while plugins own backend execution.

The [direct DAG management POC][poc] demonstrates the execution model and has informed the interface
and lifecycle contracts below. The proposal defines the intended architecture without requiring the
POC's exact implementation.

Runtime selection is deployment-level through Phase 3, not a per-run API option. The local commands
select the new runtime, while existing deployments default to Argo. Each worker is configured with
its executor, and the selected backend is persisted for the run so a configuration change cannot
silently reroute unfinished work.

Two API server settings make the selection. `Runtime.Engine` is `argo` (the default) or `kfp`.
`Runtime.Executor`, such as `docker`, is required with `kfp` and rejected with `argo`. The server
does not start with an unknown or contradictory combination.

### Phase 1: Local Execution

#### Architecture

The first phase adds a KFP-owned runtime with a single execution worker. The worker may be embedded
in the API server or run as an independent process on the same host. Only one worker may manage a
given installation in this phase, and neither layout requires Kubernetes services.

```mermaid
flowchart TD
    SDK[SDK] --> API[KFP API server]
    Browser[Browser] --> UI[Node.js UI backend]
    UI --> API
    API --> DB[(SQLite metadata)]
    Coordinator -->|Poll runs, keep attempt state| DB
    Coordinator -->|Record tasks and artifacts| API
    subgraph Worker[Single worker: embedded or independent]
        Coordinator[Run coordinator] -->|Ready tasks, within its capacity| Executor[Workload executor plugin]
        Coordinator --> Workspace[Workspace provisioner plugin]
    end
    Executor --> Process[Subprocess]
    Executor --> Docker[Docker]
    Workspace --> Directory[Pipeline run workspace]
    Worker -->|Artifacts and finished logs| Blobs[Local blob storage]
    UI --> Blobs
```

The diagram shows the first implementation, which starts ready tasks first come, first served. The
retry priority described under [Scheduling](#scheduling) is
[deferred](#deferred-from-the-first-implementation).

##### Execution Flow

After the API server validates and stores a pipeline run, the worker picks it up from the database.
The run coordinator checks the entire pipeline's requirements against the configured workload
executor, such as subprocess or Docker, before starting any task. It then identifies tasks whose
dependencies are satisfied, resolves their inputs, and places ready tasks in a queue for dispatch.

The executor runs each workload without interpreting the pipeline's dependencies or control flow. As
tasks complete, the framework publishes their results and updates the run's state, allowing the
coordinator to schedule downstream tasks. Conditions, iterations, caching, retries, and run
completion remain the coordinator's responsibility.

##### Scheduling

The dispatcher runs independent tasks concurrently, subject to the executor's active-task capacity
and the pipeline's parallelism settings.

Scheduling separates task eligibility, priority, and capacity admission. Blocked tasks do not
prevent other eligible tasks from progressing. Bounded scheduling passes replenish available
capacity as tasks complete, without waiting for previously dispatched tasks to finish as a group.

Eligible retries following infrastructure failures take priority over fresh attempts without
preempting running tasks or indefinitely starving new work. User-computation retries receive normal
scheduling priority. Infrastructure retries use capped exponential backoff with jitter, even when
the pipeline specifies no delay, and never retry sooner than its configured backoff allows. They
become eligible only after that delay, preventing persistent infrastructure failures from hogging
the queue. Backoff does not occupy execution capacity.

A retry policy can set a maximum duration. The clock starts when the first attempt is submitted, not
while it waits for capacity, and keeps running across worker restarts. Once the time is up, no
further retry is launched.

The database remains authoritative, so pending work and retry eligibility can be reconstructed after
a restart.

##### Local Executors

Like the KFP local experience in the SDK, this KEP proposes adding two local executors: subprocess
and Docker. Subprocess runs lightweight Python components in a local Python environment. Docker runs
components in their specified container images. The framework handles their inputs and output
publication so both use the same KFP APIs and artifact storage.

Using the same pipeline format does not mean every pipeline can run locally. For example, a local
executor cannot satisfy Kubernetes node-affinity requirements. Each executor documents the component
types and execution requirements it supports, and validation reports unsupported requirements
instead of silently ignoring them.

For supported pipelines, local execution preserves KFP's dependency, control-flow, and input/output
semantics.

#### Storage

The new runtime does not require SQLite. This proposal adds SQLite support as the default for a
self-contained local installation, while retaining MySQL and PostgreSQL as alternatives. A
production deployment can use either with a production-ready executor plugin.

With SQLite, the supported layouts are an API server with an embedded worker, or an API server and
one independent worker sharing the database on the same host. SQLite WAL (write-ahead logging) mode
and bounded busy handling must accommodate concurrent API and worker writes; sharing the database
file between hosts is unsupported.

Artifacts are stored through the existing object-store abstraction with a filesystem-backed blob
implementation and `file://` pipeline roots, including a local default pipeline root. The API
server, worker, and UI backend must resolve these locations consistently, including Docker staging
or bind mounts.

[Pipeline run workspaces](https://www.kubeflow.org/docs/components/pipelines/user-guides/data-handling/artifacts/#pipeline-run-workspaces)
remain separate from artifact storage. When requested by a pipeline, a workspace provides a shared
directory for the run's tasks. Normal artifacts are still published to the object store; shared
runtime code handles artifact staging and transfer.

In a local installation both are directories on the host, but they serve different purposes:

|                   | Pipeline run workspace                | Blob storage                                  |
| ----------------- | ------------------------------------- | --------------------------------------------- |
| Purpose           | Working directory shared by the tasks | Lasting record of what the tasks produced     |
| Holds             | Any files the tasks write             | Artifacts and the logs of finished tasks      |
| Tracked by KFP    | No                                    | Yes, with a database record, URI, and lineage |
| Visible in the UI | No                                    | Yes                                           |
| How tasks use it  | Directly, as a path                   | KFP copies files in and out                   |
| Scope             | One run, if its pipeline requests one | All runs                                      |
| Lifetime          | Removed after the run                 | Kept                                          |
| On Kubernetes     | PersistentVolumeClaim                 | Object store, such as SeaweedFS, S3, or GCS   |

##### Metadata Schema

The runtime keeps its state in two new tables and leaves the existing tables unchanged.

**`runtime_runs`** has one row per run of the new runtime. It is created and deleted in the same
transaction as the run:

| Column                 | Type                    | Purpose                                                      |
| ---------------------- | ----------------------- | ------------------------------------------------------------ |
| `RunUUID`              | UUID, primary key       | The run in `run_details`                                     |
| `ExecutorType`         | String                  | Executor, recorded when the run is first executed            |
| `WorkspaceProvisioner` | Nullable string         | Provisioner selected when the pipeline requests a workspace  |
| `WorkspaceReference`   | Nullable versioned JSON | Provisioner-owned handle for the pipeline run workspace      |

A separate table avoids altering `run_details`, which is large and busy in existing installations.

**`runtime_tasks`** is a new table and has one row per non-terminal task, combining scheduling and
current-attempt state rather than retaining execution history. Like Argo workflow CRs, it holds
durable but temporary coordination state needed for execution and recovery:

| Column               | Type                    | Purpose                                                                                                                 |
| -------------------- | ----------------------- | ----------------------------------------------------------------------------------------------------------------------- |
| `TaskUUID`           | UUID, primary key       | References `tasks.UUID`                                                                                                 |
| `RunUUID`            | UUID                    | References `run_details.UUID`; identifies the owning run                                                                |
| `AttemptUUID`        | Nullable UUID, unique   | Current execution identity, assigned before submission                                                                  |
| `State`              | Enum                    | Phase of the current attempt: `SUBMITTING`, `BACKOFF`, `RUNNING` or `RETRY_DECIDED`                                     |
| `RetryCount`         | Integer                 | Task retries used; recovery and internal executor retries do not increment it                                           |
| `NextEligibleAt`     | Nullable timestamp      | Earliest dispatch time for a scheduled retry                                                                            |
| `FirstSubmittedAt`   | Nullable timestamp      | When the task's first attempt was submitted; the retry policy's maximum duration is counted from it                     |
| `ExecutionRequest`   | Nullable versioned JSON | Resolved request, immutable within an attempt; uses credential references rather than resolved secrets or access tokens |
| `ExecutionReference` | Nullable versioned JSON | Backend-owned workload reference, absent until known                                                                    |

The states are explained under [Task and Attempt Lifecycle](#task-and-attempt-lifecycle). The task's
hierarchy, inputs, cache fingerprint, and API-visible state reuse existing `tasks` columns. Skipped
and cached tasks are finalized without launching a workload and never have a runtime row.

Executor configuration is global in this proposal. Recording the selected executor in `runtime_runs`
makes it visible to users and accommodates future per-run selection without introducing that API
now. The recorded selection remains fixed while the run has unfinished work. A worker configured
with a different executor refuses to start and lists the unfinished runs. Restarting it with the
original executor continues them.

Task outputs are provisional until the task succeeds: they are not eligible for downstream execution
or cache reuse. Publication uses attempt-scoped artifact identities so repeating it does not create
new artifact records. Artifact bytes and logs stay in blob storage.

A cached result is reused only on the executor that produced it and, for subprocess, only with the
same Python interpreter and version, because the same task can produce different results elsewhere.
Caching on Argo and user-supplied cache keys work as before.

When a task ends, its public state is recorded first. The runtime row is deleted afterward, once the
workload has terminated, its logs are durably retained, and cleanup is complete. A failed cleanup is
retried without holding back the result or downstream tasks. Results and task-linked log references
remain in the existing tables.

Reject new-runtime run deletion until the run is terminal, workloads have stopped, and required
execution and workspace cleanup is complete. Return a failed-precondition error with recovery
guidance; automated deletion skips such runs. Argo deletion is unchanged.

Neither table declares a foreign key, because creating one would lock `run_details` or `tasks`.

Only a server that runs the new runtime creates the tables. A deployment on Argo Workflows has
neither the tables nor any queries on them, and existing runs need no backfill. It only looks up
whether the tables exist when it deletes or terminates something.

If the new runtime has used the database, an Argo-backed server uses the tables to recognize its
runs. It does not delete or terminate those runs, or delete an experiment while one of them is
unfinished. This also works if the new runtime is enabled while the Argo-backed server is running.

##### Task and Attempt Lifecycle

A container task has one `runtime_tasks` row. Each retry replaces the previous attempt in that row:

```mermaid
stateDiagram-v2
    [*] --> SUBMITTING: First attempt recorded
    SUBMITTING --> RUNNING: Workload launched
    RUNNING --> RETRY_DECIDED: Failed, retry allowed
    RETRY_DECIDED --> BACKOFF: Failed attempt cleaned up
    BACKOFF --> RUNNING: Wait over, workload launched
    RUNNING --> [*]: Result recorded, row deleted
```

- `SUBMITTING`: the first attempt is recorded and waiting to launch.
- `RUNNING`: the workload is launched.
- `RETRY_DECIDED`: the attempt failed and is being cleaned up before its retry.
- `BACKOFF`: the retry is recorded and waiting to launch.

An attempt can also end without running, for example if its launch fails or its run is stopped.
Just before each launch, the coordinator checks that the run is not being stopped and, for a retry,
that the policy's maximum duration has not passed.

Each state is saved before the work that depends on it. If a worker stops, the next one uses the
saved state to continue:

| The worker stopped while the task was  | What the next worker does                                                                  |
| -------------------------------------- | ------------------------------------------------------------------------------------------ |
| Created, with no attempt recorded      | Fails the task, because its resolved inputs were not saved                                 |
| Waiting for capacity or backoff        | Keeps waiting, then launches it                                                            |
| Being launched in Docker               | Finds the container, or launches one if there is none                                      |
| Being launched as a subprocess         | Launches it, or fails the task if a process may already exist                              |
| Running in Docker                      | Finds the container and waits for it                                                       |
| Running as a subprocess                | Uses its result if it had already finished; otherwise ends it and applies the retry policy |
| Between a failed attempt and its retry | Cleans up the failed attempt, then continues with the retry                                |
| Finished, but not cleaned up           | Cleans up without changing the result                                                      |

Three other cases:

- **Unknown outcome.** If the worker cannot tell whether a workload is still running, it keeps the
  row and does not launch the workload again.
- **Stopped run.** Nothing more is launched, running workloads are stopped, and their logs are kept.
- **Importer.** It has no workload or runtime row. An interrupted import is repeated without
  duplicating its artifact.

#### Frontend and Logs

The UI renders the run graph and status from KFP task data, without requiring an Argo workflow
manifest or Pod records.

Run details expose the resolved executor and workspace provisioner. Workspace display must use a
safe description rather than expose opaque plugin data directly.

Users need to inspect component output while a task is running and after it finishes. The source
depends on the executor: subprocess captures the child process's stdout and stderr, while Docker
retrieves the container's logs. The executor plugin's `Logs` method, defined below, gives the
framework access to that output without requiring it to know how each backend stores logs. Logs are
associated with both the task and its execution attempt so retries do not mix their output.

Log sources remain available after cancellation and, where recovery is supported, worker loss until
the framework has durably retained them outside resources being cleaned up. The framework publishes
the logs to blob storage for later retrieval.

The API provides retrieval and streaming through the UI backend's API-server log proxy using task
identity, not Pod names. It distinguishes the current attempt's live logs from earlier attempts'
retained logs and works after restart without Kubernetes or an Argo archive.

Artifact previews and downloads continue through the UI backend, restricted to the configured
artifact root.

##### Deployment Capabilities API

KFP already exposes build and deployment information through `GET /apis/v2/healthz`, which the UI
reads at startup. Keep capability discovery there for consistency with existing deployment fields
such as `multi_user` and `pipeline_store`. Extend the response with a `capabilities` object,
preserving its existing fields and health-check behavior.

Each advertised feature has a `supported` boolean and, when unsupported, a `reason` explaining the
restriction. This proposal initially defines `recurring_runs`, covering recurring-run management.
For a deployment without the scheduled-workflow controller, the added response fields are:

```json
{
  "capabilities": {
    "recurring_runs": {
      "supported": false,
      "reason": "The scheduled-workflow controller is not enabled."
    }
  }
}
```

The UI disables explicitly unsupported actions and displays the reason, rather than infer support
from whether KFP is running locally or on Kubernetes. Missing capabilities on older servers mean
support is not advertised, not that every feature is disabled; clients retain their existing
behavior for those servers. Discovery does not replace API enforcement of feature restrictions or
authorization.

#### Plugin Interfaces

`ExecutionSpec` and related workflow-engine interfaces would be deprecated as general runtime
abstractions, but retained for the Argo path. Reusable driver and launcher logic should be shared
without requiring workflow objects or Argo compilation in the new runtime.

Initially, plugins are built-in Go implementations. The following interfaces describe the required
boundaries; exact type definitions and package placement may be refined during implementation.

The request types reuse pipeline-spec messages and `json.RawMessage`. Both executors receive the
component's container specification; subprocess runs its command and ignores its image. Opaque data
is versioned and backend-owned.

```go
// ExecutorCapabilities declares supported execution features and recovery guarantees.
type ExecutorCapabilities struct {
    RecoverLostTasks               bool
    SupportsLeaseTakeover          bool
    SupportsMultiUser              bool
    SupportsContainers             bool
    SupportsKubernetes             bool
    SupportedWorkspaceProvisioners []string
}

// ExecutorCapacity limits concurrent active attempts; nil means unlimited.
type ExecutorCapacity struct {
    MaxActiveTasks         *int
}

// TaskAttemptIdentity identifies one attempt of a task instance, including loop iterations.
type TaskAttemptIdentity struct {
    RunID     string
    TaskID    string
    AttemptID string
}

// TaskExecutionRequest is immutable within an attempt.
type TaskExecutionRequest struct {
    Identity             TaskAttemptIdentity
    Container            *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec
    ExecutorInput        *pipelinespec.ExecutorInput
    OutputParameterTypes map[string]pipelinespec.ParameterType_ParameterTypeEnum
    Workspace            *WorkspaceAttachment
}

// ExecutionReference locates an attempt using versioned, executor-owned data.
type ExecutionReference struct {
    Executor string
    Version  int
    Identity TaskAttemptIdentity
    Data     json.RawMessage
}

// ExecutionTarget describes where a provisioner must make a workspace accessible.
type ExecutionTarget struct {
    Executor string
    Version  int
    Data     json.RawMessage
}

// WorkspaceAttachment contains provisioner-owned access data for an execution target.
type WorkspaceAttachment struct {
    Provisioner string
    Version     int
    Data        json.RawMessage
}

// ExecutionLogSource provides attempt-scoped stdout and stderr, live or retained.
type ExecutionLogSource interface {
    Identity() TaskAttemptIdentity
    Stream(ctx context.Context, follow bool, destination io.Writer) error
}

// WorkloadExecutorPlugin manages workloads without interpreting pipeline control flow.
type WorkloadExecutorPlugin interface {
    Type() string
    Capabilities() ExecutorCapabilities
    Capacity() ExecutorCapacity
    CheckRequirements(ctx context.Context) error
    Start(ctx context.Context) error
    Shutdown(ctx context.Context) error
    Submit(ctx context.Context, request TaskExecutionRequest) (ExecutionReference, error)
    Wait(ctx context.Context, reference ExecutionReference) (TaskExecutionResult, error)
    Cancel(ctx context.Context, reference ExecutionReference) (CancellationResult, error)
    Logs(ctx context.Context, reference ExecutionReference) (ExecutionLogSource, error)
    Cleanup(ctx context.Context, reference ExecutionReference) error
}

// LostTaskRecoverer locates an existing attempt without launching replacement work.
type LostTaskRecoverer interface {
    Recover(
        ctx context.Context,
        identity TaskAttemptIdentity,
        reference *ExecutionReference,
    ) (RecoveryResult, error)
}

// WorkspaceProvisionerPlugin manages shared run storage separately from artifacts.
type WorkspaceProvisionerPlugin interface {
    Type() string
    Provision(ctx context.Context, request WorkspaceRequest) (WorkspaceReference, error)
    ResolveAttachment(
        ctx context.Context,
        reference WorkspaceReference,
        target ExecutionTarget,
    ) (WorkspaceAttachment, error)
    Cleanup(ctx context.Context, reference WorkspaceReference) error
}
```

Subprocess executes lightweight Python components as host processes. Docker executes both
lightweight Python components and container components inside their specified container images. The
coordinator determines which capabilities a pipeline needs. For example:

| Task                                                                 | Required capabilities                                                                                           |
| -------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------- |
| Lightweight Python component without container-specific dependencies | Can run through subprocess or Docker; container support is not required                                         |
| Component requiring its container image                              | `SupportsContainers`                                                                                            |
| Container with node affinity or a Kubernetes Secret mount            | `SupportsContainers` and `SupportsKubernetes`, including support for the requested settings                     |
| Task accessing a pipeline run workspace                              | Its provisioner must be in `SupportedWorkspaceProvisioners`, alongside the task's other capability requirements |

These are illustrative requirements and capabilities, not an exhaustive schema. Additional resource
or platform restrictions must be represented explicitly and checked centrally; broad container or
Kubernetes support does not establish support for every setting. The coordinator derives
requirements from the pipeline specification and run inputs.

`MaxActiveTasks` is absent for unlimited capacity; configured values must be positive. Slots cover
submission through confirmed workload termination, including cancellation, rather than only the call
to `Submit`. The limit applies per configured executor instance in each worker, not per host or
deployment. Cache hits and framework-only orchestration do not consume slots.

Boolean capabilities default to false. `SupportsMultiUser` must be explicitly enabled by an
executor, and does not replace KFP authorization. Subprocess and Docker declare
`SupportsMultiUser=false` and require single-user deployments, with embedded or independent workers.
Reject incompatible executors before execution; do not fall back to another executor.

`SupportsLeaseTakeover` requires `RecoverLostTasks` and additionally guarantees safe transfer of
in-flight attempts between workers, including handling stale submissions. Subprocess and Docker
initially disable it; Docker still supports lost-task recovery without lease takeover. Kubernetes
may enable it only after implementing this guarantee.

The plugin data contracts are:

| Contract                           | Contents                                                                                                                                                                                       |
| ---------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Task request                       | Stable run, task-instance, and attempt identities; the container specification; resolved inputs and expected outputs; environment, resources, and optional workspace attachment                |
| Execution reference                | Backend identity and versioned backend-owned data needed to locate the workload                                                                                                                |
| Task result                        | Success or a user-workload/infrastructure failure, including whether the failure is fatal, output values or durable references, and diagnostics                                                |
| Workspace request                  | Stable workspace identity                                                                                                                                                                      |
| Workspace reference and attachment | A durable storage identity and access information for the execution target, such as a directory or bind mount                                                                                  |
| Cancellation result                | Confirmed termination, termination still pending, or an unknown outcome                                                                                                                        |
| Execution log source               | Task/attempt identity and access to live or durably retained stdout and stderr                                                                                                                 |

The requested workspace size and volume settings do not apply to a host directory, so the request
omits them. A volume-backed provisioner would add them.

Requests must not contain `model.Run`, `PipelineJob`, the full DAG, upstream task collections, or
database clients. Reuse typed IR values such as `ExecutorInput` where appropriate. The framework
owns persistence and lifecycle transitions; tasks receive only the reporting and storage access they
need.

`CheckRequirements` validates installation and backend access, such as checking that the Docker CLI
is installed and the Docker daemon is reachable for the Docker executor. Run submission
synchronously validates requirements for every task, including nested DAGs, loop bodies, and all
conditional branches, against `ExecutorCapabilities`. Unsupported requirements produce an
invalid-argument API error whose message names the task, requirement, executor, and corrective
action; the SDK surfaces it and the UI displays it as input validation. The coordinator repeats this
shared validation before execution to catch configuration changes. New requirements extend this
check, not plugin-specific validators. Workspace compatibility uses the provisioner list described
below.

`SupportedWorkspaceProvisioners` lists compatible plugins by their `Type()` values; an empty list
means the executor does not support pipeline run workspaces. When a pipeline requests a workspace,
the coordinator checks the resolved provisioner against this list before provisioning or starting
any task. For example, subprocess and Docker support the host-directory provisioner, while a PVC
provisioner requires an executor capable of attaching it, such as Kubernetes.

Workspace provisioning and cleanup must be idempotent, including a crash before the provisioned
reference is recorded. Only tasks requiring the workspace receive an attachment. Cleanup follows the
pipeline's workspace lifecycle and must not occur while outstanding executions still need it. Retain
the workspace reference until cleanup succeeds so failures can be retried. Its retention afterward
is an [open question](#workspace-information-after-cleanup).

An HTTP-forwarding executor could later allow independently deployed implementations without
changing these responsibilities. Its transport protocol and authentication are outside this
proposal.

##### Built-in Executors

Subprocess uses a configurable Python interpreter, defaulting to the interpreter used to launch the
local runtime, with a separate isolated virtual environment for each task attempt, including
retries, to avoid dependency conflicts. Declared `packages_to_install` are installed there, never
into the server's environment. For lightweight Python components, `base_image` is ignored with a
user-visible warning, not an error; use Docker when the image's Python version, OS packages, or
other contents are required.

For both executors, input resolution, artifact staging, command placeholder resolution, and output
publication use shared Go logic in the worker. Docker runs the component command, including the
Python executor when applicable, without injecting a Go launcher into the container. The packaged
runtime therefore needs no Linux Go launcher binary.

#### Completion and Recovery

Durable attempts distinguish a failed workload from a lost observer. Without that distinction,
restarting a worker could repeat successful computation or lose its outputs.

Persist an attempt's identity and selected backend before submitting it, then persist its execution
reference before waiting. Execution identity distinguishes loop iterations and retry attempts,
allowing submission to be idempotent without suppressing legitimate executions. This also prevents
duplicate work when the worker crashes between launching a workload and recording its reference.

`Wait` returns a terminal task result: success, user-workload failure, or infrastructure failure. It
does not expose separate computation and publication phases. Losing contact with a backend leaves
the outcome unknown rather than imply failure. Canceling the context stops observation, not
execution. Shutdown stops admission and performs bounded draining, preserving the execution
information needed after restart.

Completion and cancellation must apply to the current attempt; late or duplicate results must not
overwrite a newer attempt or an accepted cancellation, or recreate deleted runtime state. Task and
artifact reports must identify the current attempt; stale reports are rejected, and repeated reports
are idempotent.

`Cancel` requests workload termination, is idempotent, and reports whether termination is confirmed,
pending, or unknown. Only confirmed termination releases execution capacity. Cancellation preserves
output and log sources; `Cleanup` separately releases retained backend resources, not pipeline run
workspaces. Cleanup is idempotent and occurs only after required results and logs are durably
retained outside those resources. On cleanup failure, keep the execution reference and retry
cleanup, including after a fatal task failure.

The worker invokes executor cleanup during attempt finalization and workspace cleanup when its
lifecycle permits; reconciliation retries unfinished cleanup.

Running an independent worker requires disabling the API server's embedded worker. In Phase 1,
administrators are responsible for ensuring only one worker is active. On startup, the worker
reconciles all non-terminal attempts before admitting new work. It restores queued work and retry
deadlines, recovers submitted attempts, and accounts for active executions against capacity. This
applies from Phase 1, without relying on the leases introduced in Phase 3.

Executors declaring `RecoverLostTasks` must implement `LostTaskRecoverer`. Recovery locates work by
attempt identity, even if its execution reference was never recorded, and distinguishes:

- An existing execution to reattach to.
- A completed execution with a durable result.
- A confirmed stopped execution, which the framework may retry according to policy.
- An unknown outcome, which remains unresolved rather than trigger duplicate execution.

Docker must support this recovery within its execution environment, retaining containers or durable
results until completion is recorded. For example, containers can be labeled with run, task, and
attempt UUIDs at creation so recovery can locate and verify the correct execution even if its
reference was never recorded.

Subprocess does not declare lost-task recovery; interrupted attempts are reported explicitly and are
not automatically replayed when the previous process's termination cannot be established. An orphan
may need manual cleanup. These guarantees do not provide exactly-once external side effects.

##### On-Demand Garbage Collection

Provide an on-demand garbage collection (GC) CLI command, similar to Docker's `system prune`, to
reconcile runs left with pipeline run workspaces, retained execution resources, or `runtime_tasks`
rows after failed or interrupted attempts. The command completes outstanding cleanup and deletes
failed tasks' runtime rows once termination, durable log retention, and required cleanup are
confirmed, preserving the tasks' public history and success, failure, or cancellation outcomes.

##### Artifact Handling Within Execution

Artifact transfers use shared framework-owned code rather than requiring each executor to implement
downloads and uploads. This code runs where task files are accessible: in the worker for local
execution, or through a reusable launcher in a remote execution environment. The executor arranges
its placement, filesystem attachments, and scoped access to storage and reporting endpoints.

The executor owns staging, component execution, and output publication as one task execution. Its
shared execution code handles bounded transfer retries and any durable checkpoints needed to resume
them during recovery of the same attempt. The coordinator neither schedules upload retries nor
tracks internal publication progress; it receives a task-level result and finalizes public state.
Success requires all declared outputs to be durably published.

If publication exhausts its internal retries after computation succeeds, the executor reports a
fatal infrastructure failure. The coordinator fails the task without automatically replaying it,
even when the pipeline's retry policy permits infrastructure retries. Retrying requires an explicit
user request to retry the pipeline run, which may repeat computation and its external side effects.

#### Retries

A task retry creates a new attempt and clears the task's current output parameter values and
artifact bindings, not prior attempt logs or published artifact bytes. Recovery retains the existing
attempt identity and does not consume the task retry budget.

The coordinator reads the retry policy from the run's persisted pipeline IR and applies the runtime
defaults, rather than storing another copy per task. It honors the retry budget and backoff
settings. A zero or absent retry count means no retries. A nonzero user-program exit is a failure;
environment setup, input staging, and backend execution errors are errors. Explicit `OnFailure`,
`OnError` and `Always` policies select the corresponding outcomes. An unspecified policy defaults to
`OnError`, matching KFP's bundled Argo default. `OnTransientError` behaves like `OnError`, because
executors already mark errors that a retry cannot fix as fatal, and those are never retried.

Fatal failures bypass automatic retry policies, including `Always`. They require a user-requested
pipeline-run retry.

Executor methods distinguish a known task outcome from inability to establish one, using typed
failure categories rather than interpreting message strings. Illustrative handling:

```go
switch condition {
case ObservationError, UncertainSubmission:
    // Reconcile the unknown outcome; do not resubmit.
case UserWorkloadFailure, InvalidDeclaredOutput:
    // Apply the configured task retry policy.
case RetryableInfrastructureFailure:
    // Apply the task retry policy and infrastructure backoff.
case FatalInfrastructureFailure:
    // Fail without automatic retry, e.g. the executor exhausted publication retries.
case ExecutionCleanupError:
    // Retain the execution reference and retry cleanup, not the task.
case StaleAttemptReport:
    // Reject the report without creating a new attempt.
}
```

#### Deferred From the First Implementation

The first implementation of Phase 1 leaves these parts of the design for later:

- **Retry priority.** Infrastructure retries wait out their backoff but have no priority over new
  work.
- **Strict capacity at startup.** The worker resumes interrupted runs before starting new ones, but
  does not first find every workload that is still running. More tasks than the executor's capacity
  can briefly run at once.
- **Stopping a retry at the maximum duration.** Argo Workflows stops a retry that is still running
  when the time is up. Here it runs to completion.
- **Retrying a run.** `RetryRun` is rejected and reported as unsupported through the `run_retry`
  capability. The user creates a new run instead.
- **Recovering a task before its first attempt.** If the worker stops after creating a task but
  before recording an attempt, the task fails. The user creates a new run.
- **On-demand garbage collection with an independent worker.** The API server rejects the request as
  not implemented. Restarting the worker collects garbage instead. `kfp local` is unaffected,
  because it embeds the worker.
- **Run details.** The executor and workspace provisioner are recorded but not shown yet.

### Phase 2: Package the Local Experience

Publish the server as a separate Python package, `kfp-local`, with platform-specific wheels for
Linux and macOS on amd64 and ARM64. Users install it through an SDK extra,
`pip install "kfp[local]"`, not by name. Keeping the binaries out of the SDK's own wheel means a
plain `pip install kfp` stays small and platform-independent. The SDK's `all` extra does not include
`local`.

The wheels contain the compiled Go binaries, compiled Node.js backend, and browser UI assets. Users
need Node.js for the UI and Docker for Docker execution, but do not need Go or frontend build tools.
Component images must support the Docker host's CPU architecture, or Docker must be configured to
emulate it.

Decommissioning the Node.js UI server and consolidating its functionality into the Go API server
would simplify packaging and remove the UI's Node.js runtime dependency. This would benefit the
local experience but is outside the scope of this KEP.

The SDK adds a `local` CLI command group that lazily delegates to the `kfp-local` package, with an
installation message naming the extra when it is absent. The SDK and the package are released
together under one version and pin each other exactly. The package's module is `kfp_local`, separate
from the existing `kfp.local` module.

An unrelated project for the v1 SDK previously used the name `kfp-local` on PyPI, and its owner
handed it over. Its 1.x releases are not this package.

A user can start KFP and submit an existing compiled pipeline:

```shell
pip install "kfp[local]"
kfp local ui
```

The launcher prints the API endpoint. The existing SDK client connects to the running local
instance when it is given `local` as its host:

```python
from kfp import client

api = client.Client(host="local")
api.create_run_from_pipeline_package("pipeline.yaml")
```

`KF_PIPELINES_ENDPOINT=local` and `kfp --endpoint local` do the same. With `local`, the client:

- Uses the addresses that the launcher recorded, without contacting a cluster.
- Links runs to the instance's UI.
- Ignores authentication settings in the environment, because the instance has no authentication.
- Reports an error if no instance is running, or lists the addresses if several are.

Other hosts, and clients without a host, behave as before. To reach a remote server whose hostname
is literally `local`, use `https://local`.

For tools that read the environment, `kfp local env` prints the same endpoints:

```shell
eval "$(kfp local env)"
```

It emits shell-quoted exports for `KF_PIPELINES_ENDPOINT` and `KF_PIPELINES_UI_ENDPOINT`. If the
instance has no UI, it unsets `KF_PIPELINES_UI_ENDPOINT` instead. Diagnostics go to standard error.
If no instance or several are running, it reports an error and emits no exports.

`kfp local ui` starts the API server, worker, and UI, then opens the browser after readiness unless
`--no-browser` is set. It always prints the URL; browser-opening failures produce a warning without
stopping the server. `kfp local server` starts the headless API server and worker without requiring
Node.js or opening a browser. The launcher configures the database, artifact storage, and selected
executor, reports startup failures, and manages the child processes' shutdown. The package and SDK
must declare compatible versions; minimum Python, Node.js, OS, and system-library versions must be
documented for the published wheels.

Local API, gRPC, and UI listeners bind to loopback; remote binding is unsupported initially. HTTP
endpoints enforce local `Host` and browser-origin allowlists without requiring `Origin` from SDK
clients. Other applications on the machine also use loopback addresses, so being local is not enough
to be allowed. The UI server accepts browser requests only from its own pages. The API server
accepts them from its own origin and those listed in `Runtime.AllowedOrigins`.

#### Migration

The existing SDK `local.init(...)` experience is used for unit and integration tests. Deprecation
would direct users to the local server and existing SDK submission APIs; removal is an option if the
replacement ships in KFP 3.0, with migration guidance covering those testing workflows. A headless
server-backed adapter can be considered separately; retained calls must not silently start services
or change behavior.

### Phase 3: Multi-Replica Coordination

#### Architecture

This phase allows multiple workers, embedded in API server replicas or running independently, to
coordinate through a shared metadata database. API-only replicas do not execute work.

```mermaid
flowchart TD
    API[API server replicas] --> DB[(Shared metadata database)]
    DB --> Claim[Atomic run lease acquisition]
    Claim --> A[Worker A]
    Claim --> B[Worker B]
    A --> RunA[Owned run coordinators]
    B --> RunB[Owned run coordinators]
    RunA --> DispatchA[Existing task dispatch and plugins]
    RunB --> DispatchB[Existing task dispatch and plugins]
```

Each pipeline run has one orchestration owner. Run ownership does not distribute a pipeline's local
subprocess tasks among hosts; where tasks execute remains the executor's responsibility.

#### Metadata Schema

**`run_leases`** separates ownership from execution state:

| Column       | Type               | Purpose                                          |
| ------------ | ------------------ | ------------------------------------------------ |
| `RunUUID`    | UUID, primary key  | References `run_details.UUID`                    |
| `OwnerID`    | Nullable string    | Owning worker/process incarnation                |
| `Generation` | Integer            | Increases on each lease acquisition              |
| `ExpiresAt`  | Nullable timestamp | Ownership deadline evaluated using database time |

Index `(ExpiresAt, RunUUID)` for lease takeover. Releasing a lease clears its owner and expiration
but preserves its generation. Keep the row until the run is deleted so reacquisition cannot reuse a
previous fencing token.

#### Ownership and Takeover

A worker polls for eligible runs when a compatible executor has task capacity and atomically claims
leases in bounded batches, yielding between polls even with unlimited capacity. Claims honor retry
eligibility and priority. Batching limits prefetch, not active runs, and does not guarantee equal
distribution.

Renewals run independently of task execution and waiting, retaining the generation. Every
coordinator write atomically checks the owner, generation, and expiration using database time,
rejecting stale owners. Workers check ownership before and after submission. On ownership loss,
including failure to renew before expiry, they stop dispatching, observing, and writing state.
Without `SupportsLeaseTakeover`, they also best-effort cancel their in-flight workloads, including
any returned by a late `Submit`. With it, they leave current attempts for the new owner and cancel
only confirmed superseded attempts.

After lease expiry, runs with only queued work may resume. For in-flight or uncertain attempts:

1. Without `SupportsLeaseTakeover`, the new owner fails the run without automatic retries,
   regardless of retry policy, and requests cancellation. Retain execution references for cleanup;
   failed runs with outstanding cleanup remain eligible for ownership.
2. With `SupportsLeaseTakeover`, the new owner recovers existing attempts. Unknown outcomes never
   authorize replacement execution. The executor must prevent late submission of an attempt already
   declared stopped during recovery; per-attempt idempotence alone is insufficient.

Run failure does not prove workload termination. Explicit retry requires all outstanding
submissions, including the former owner's, to be resolved and workload termination and required
cleanup confirmed.

Leases replace Phase 1's single-worker restriction. Workers reconcile only claimed runs; after lease
expiry, recovery follows the executor's takeover capability.

Workers sharing runs need access to the same executor backend and storage; an unreachable backend
means an unknown outcome, not a stopped workload. Multi-host deployments use PostgreSQL or MySQL,
not shared SQLite files. Independent workers are trusted control-plane processes and do not pass
database credentials to plugins or workloads.

### Phase 4: Additional Backends

The interfaces also allow Kubernetes execution by submitting tasks as Pods and, when requested,
provisioning pipeline run workspaces through PVCs. Normal artifacts would still use object storage.
This is a possible follow-up, not a requirement to replace Argo Workflows or complete the local
experience.

## Open Questions

### Workspace Information After Cleanup

Should the run API and UI continue to show which workspace was provisioned after it has been
deleted? Clearing `WorkspaceReference` after successful cleanup loses that information. Retaining
the handle requires distinguishing historical information from work still needing cleanup, or
preserving a separate safe workspace description. The retention model is not decided here.

### Periodic Garbage Collection

Should the [on-demand GC](#on-demand-garbage-collection) reconciliation also run periodically?
Whether automatic collection runs inside a worker or as a separate scheduled process remains open.

## Implementation Plan

### Phase 1 Milestones

Establish local blob storage, then deliver Docker execution before subprocess support. Execution
milestones support source-based startup and the existing SDK and UI; polished CLI integration and
wheels remain in Phase 2. Unsupported features are rejected synchronously, not silently degraded.

1. **Local blob storage**
   - Filesystem-backed implementation of the existing object-store abstraction with `file://`
     pipeline roots.
   - **Acceptance:** write and retrieve artifact and log blobs across restarts without an external
     object store.
2. **Single-task Docker runs**
   - SQLite, an embedded worker, and the Docker executor.
   - Retained logs in local blob storage.
   - Submission, status, parameter outputs, and live and retained logs.
   - **Acceptance:** submit a single-task pipeline and inspect its result and locally retained logs
     in the UI, without an external object store or external database.
3. **Artifact-backed DAGs**
   - Dependencies, concurrent tasks, and parallelism limits.
   - Artifact staging and publication through local blob storage with `file://` pipeline roots.
   - Artifact previews and downloads.
   - **Acceptance:** run preprocessing, training, and evaluation components in different images and
     inspect their exchanged artifacts.
4. **Full orchestration semantics**
   - Conditions, loops, nested DAGs, and exit handling.
   - Caching and retry policies.
   - **Acceptance:** run a parameter sweep with conditional evaluation and a deliberate retry, then
     verify cache reuse on a second run.
5. **Subprocess execution**
   - Isolated per-attempt Python environments.
   - **Acceptance:** run a compatible pipeline through both executors and verify common
     orchestration and artifact contracts.
6. **Shared workspaces**
   - Host-directory provisioner for both executors.
   - **Acceptance:** run tasks that exchange files through a shared workspace with each executor and
     verify workspace lifecycle and cleanup.
7. **Restart-safe local operation**
   - Docker recovery, cleanup retries, on-demand GC, and deletion guards.
   - Independent-worker layout.
   - Explicit interrupted-attempt behavior for subprocess, without unsafe replay.
   - **Acceptance:** interrupt the worker during execution, recover the same Docker attempt after
     restart, and clean up retained resources without losing logs or artifacts.

## Test Plan

### Phase 1

Exercise each [implementation milestone's](#phase-1-milestones) acceptance scenario as an end-to-end
test, in addition to the following coverage:

1. Verify both executors' pipeline semantics, caching, retries, artifacts, and logs.
2. Verify synchronous submission errors for unsupported requirements, UI display, and worker
   revalidation before execution.
3. Recover after submission crashes without duplicate execution.
4. Test cancellation/publication races, reference retention on cleanup failure, and deletion guards.
5. Verify loopback and Host/origin protections, SDK access, and Argo compatibility.
6. Verify on-demand GC removes failed tasks' runtime rows after safe cleanup, preserves history,
   artifacts, and logs, and retains unresolved references without interfering with active work or
   pending retries.

### Phase 2

1. Verify wheel installation on all supported platforms and SDK compatibility.
2. Verify headless startup without Node.js.
3. Verify explicit startup errors, browser-opening behavior, and bounded child-process shutdown.
4. Verify shell-quoted environment exports, SDK endpoint selection, and explicit errors for missing
   or ambiguous local instances.

### Phase 3

1. Verify queued-only takeover and stale-owner database fencing.
2. Without takeover support, expire a lease with a running or uncertain attempt; verify run failure
   without replacement computation, including with an `Always` retry policy.
3. Without takeover support, pause `Submit` before backend creation and expire the lease. Resume the
   stale worker and verify cancellation of its workload and rejection of stale reports.
4. With takeover support, recover existing attempts without canceling adopted workloads or
   resubmitting unknown outcomes.
5. With takeover support, pause `Submit`, expire the lease, and recover the attempt as stopped.
   Start a replacement, resume the stale submitter, and verify it cannot launch the closed attempt.
6. Verify cleanup resumes after restart and explicit retry is blocked until outstanding submissions,
   termination, and required cleanup are resolved.

### Phase 4

1. Run shared executor and workspace contract tests for each added backend.

## Drawbacks

KFP would own orchestration and recovery behavior that Argo currently supplies. Shared runtime logic
reduces duplication, but maintaining execution semantics across backends remains a significant
responsibility.

Native binaries increase wheel build and release coverage, and the UI still requires a separately
installed Node.js runtime. Local execution also remains limited by host resources and the installed
Python or Docker environment.

## Alternatives

1. **Continue extending SDK local:** this avoids a server dependency but retains a second
   orchestration implementation and cannot provide the normal API/UI experience without adding
   comparable server functionality.
1. **Run the existing deployment on local Kubernetes:** this preserves the current runtime but does
   not remove the infrastructure required to get started.
1. **Add local execution support to Argo Workflows:** this could reuse Argo's orchestration
   semantics, but requires upstream work to support execution, persistence, and recovery without
   Kubernetes. KFP would retain its Argo orchestration dependency rather than own the runtime.

[mlflow-rfc]:
  https://github.com/mlflow/rfcs/blob/main/rfcs/0002-job-executor-plugins/0002-job-executor-plugins.md
[poc]: https://github.com/kubeflow/pipelines/pull/15099
