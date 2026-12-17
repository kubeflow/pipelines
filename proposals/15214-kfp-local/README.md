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

Two settings of the API server make the selection. `Runtime.Engine` names what executes runs:
`argo`, which is also what an unset value means, or `kfp` for the new runtime. `Runtime.Executor`
names the executor of the new runtime, such as `docker`. It is required with `kfp` and refused
without it, so that one setting never says two things. A server does not start on an engine or an
executor it does not know, or on a combination that contradicts itself.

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
    Coordinator -->|Poll pending runs| DB
    subgraph Worker[Single worker: embedded or independent]
        Coordinator[Run coordinator] --> Queue[Ready-task priority queue]
        Queue --> Tasks[Task dispatcher]
        Tasks --> Executor[Workload executor plugin]
        Coordinator --> Workspace[Workspace provisioner plugin]
    end
    Executor --> Process[Subprocess]
    Executor --> Docker[Docker]
    Workspace --> Directory[Pipeline run workspace]
    Executor --> Publication[Result and artifact publication]
    Publication --> DB
    Publication --> Blobs[Local blob storage]
    UI --> Blobs
```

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

The maximum duration of a retry policy is counted from the submission of the task's first attempt,
once capacity was available, as Argo Workflows counts it from the start of the first attempt's node,
and across restarts. A retry whose wait would end after it is not made, and one that can be launched
only after it, because it waited for capacity or for the cleanup of the attempt before it, is not
launched.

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
one independent worker sharing the database on the same host. SQLite WAL mode and bounded busy
handling must accommodate concurrent API and worker writes; sharing the database file between hosts
is unsupported.

Artifacts are stored through the existing object-store abstraction with a filesystem-backed blob
implementation and `file://` pipeline roots, including a local default pipeline root. The API
server, worker, and UI backend must resolve these locations consistently, including Docker staging
or bind mounts.

[Pipeline run workspaces](https://www.kubeflow.org/docs/components/pipelines/user-guides/data-handling/artifacts/#pipeline-run-workspaces)
remain separate from artifact storage. When requested by a pipeline, a workspace provides a shared
directory for the run's tasks. Normal artifacts are still published to the object store; shared
runtime code handles artifact staging and transfer.

##### Metadata Schema

The proposal is to keep the runtime's execution metadata and its temporary coordination state in
two runtime-specific tables, and to leave the existing tables as they are.

**`runtime_runs`** is a new table with one row per run of the new runtime, for as long as the run
exists, so executor and workspace information belongs to the run and can be exposed through its API
and UI:

| Column                 | Type                    | Purpose                                                      |
| ---------------------- | ----------------------- | ------------------------------------------------------------ |
| `RunUUID`              | UUID, primary key       | The run in `run_details`; its presence makes the run the new runtime's |
| `ExecutorType`         | String                  | Resolved executor selection, recorded when the run is first executed |
| `WorkspaceProvisioner` | Nullable string         | Provisioner selected when the pipeline requests a workspace  |
| `WorkspaceReference`   | Nullable versioned JSON | Provisioner-owned handle for the pipeline run workspace      |

These were first proposed as nullable columns of `run_details`. That table is large and busy in
existing installations, and a change to it runs on every one of them at upgrade, also where the new
runtime is never used. A new table changes nothing about an existing one. The row is written and
deleted in the same transaction as the run.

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

`State` is `SUBMITTING` from when an attempt is recorded until its workload's reference is, or
`BACKOFF` for an attempt that may not be launched before `NextEligibleAt`; `RUNNING` once the
reference is recorded; and `RETRY_DECIDED` from when a retry is decided until the retry's attempt
replaces the failed one. The task's hierarchy, inputs, cache fingerprint, and API-visible state
reuse existing `tasks` columns. Skipped and cached tasks are finalized without launching a workload,
removing any existing runtime row in the same transaction.

Executor configuration is global in this proposal. Recording the selected executor in `runtime_runs`
makes it visible to users and accommodates future per-run selection without introducing that API
now. The recorded selection remains fixed while the run has unfinished work. On restart, if the
configured executor differs from an unfinished run's recorded executor, the worker does not start:
it reports an explicit executor-mismatch error that names the runs, and changes nothing about them.
It neither resumes them through the new executor nor fails them, since a run that is failed cannot
be continued by the executor it belongs to.

Task outputs are provisional until the task succeeds: they are not eligible for downstream execution
or cache reuse. Publication uses attempt-scoped artifact identities so repeating it does not create
new artifact records. Artifact bytes and logs stay in blob storage.

After success or failure, retain the runtime row until workload termination, durable log retention,
and required cleanup are confirmed. Then finalize the task's public state and delete its
`runtime_tasks` row in one transaction. Results and task-linked log references remain in the
existing tables. An attempt finishing does not trigger this deletion if the task will retry or still
needs recovery or cleanup.

Reject new-runtime run deletion until the run is terminal, workloads have stopped, and required
execution and workspace cleanup is complete. Return a failed-precondition error with recovery
guidance; automated deletion skips such runs. For a run that has finished these conditions only
ever become true: nothing dispatches or retries its tasks, and cleanup only removes what it holds.
They are therefore checked before the deletion, and the run and its `runtime_runs` row are deleted
in one transaction, preserving recovery references until safe. Argo deletion is unchanged.

Neither table declares a foreign key to `run_details` or `tasks`. Creating one takes a lock on the
referenced table, which the upgrade of an existing installation must not wait for. The rows that
belong together are written and deleted in the same transactions instead.

Phase 1 adds `runtime_runs` and `runtime_tasks` in all deployments, including Argo-backed
deployments. Only the new runtime writes to them; Argo runs have no rows in either and need no
backfill. A server on Argo Workflows reads them to leave alone what a server on the new runtime owns
in the same database: it does not delete or terminate such a run, nor delete the experiment of one
that is unfinished.

##### Task and Attempt Lifecycle

A container task has one `runtime_tasks` row from its first attempt until its result is recorded and
what its last attempt held is released. A retry replaces the attempt in the same row. Each write is
made before the step that depends on it, so a worker that stops at any point leaves a record that
the next worker continues from. That worker walks the run's DAG again and continues each task from
its row.

Whether an attempt is launched is decided in one place, `attempt` in the coordinator, once the
attempt holds a unit of executor capacity and immediately before `Submit`. Nothing is launched for a
run that is being stopped, and no retry is launched after the retry policy's maximum duration,
counted from the task's first submission. Every path that submits a workload goes through it: a
task's first attempt, a retry after its backoff, and an attempt that a worker taking over finds
recorded and not launched. A retry that is too late gives its capacity back, and its task fails with
the reason.

Recovering a workload that already exists is not a launch. A worker that takes over first asks the
executor for the attempt's workload (`adopt`), and only an attempt that has none goes to the launch
rule. A workload that is found is waited for and counted against capacity, and a Docker container
whose launch stopped between create and start is started, since the decision to launch it was made
before.

The table below names, for each transition, what is written and by which code, and what the worker
that takes over does when the worker stops immediately before or after the write. Waiting for
capacity, waiting for a backoff and learning a result write nothing; for these, the table says what
happens when the worker stops during them. Docker finds a workload by its attempt's labels.
Subprocess cannot find, or wait for, a process that another worker started.

| Transition | Durable record | Written by | The worker stops just before | The worker stops just after |
| --- | --- | --- | --- | --- |
| Task created | `tasks` row, running; no `runtime_tasks` row | The driver, from `executeContainer` | Nothing of the task exists. It is created when the DAG is walked again. | The task has no attempt, and its resolved inputs were not kept. It is failed as prepared but not started (`resumeTask`). |
| Attempt recorded | Row `SUBMITTING`: attempt ID, retry count 0, execution request | `StartAttempt`, in `runContainer` | As after the task was created. | `adopt` finds no workload, and the same attempt goes to the launch rule. |
| Waiting for executor capacity | Nothing; the row is `SUBMITTING`, or `BACKOFF` for a retry | `acquire`, in `attempt` | | As after the attempt or the retry's attempt was recorded. A first attempt has no first submission yet, so the time for its retries has not started. |
| First submission | `FirstSubmittedAt`, to the second, unless it is set; only for a task whose retry policy allows retries, since nothing else reads it | `SetFirstSubmission`, in `attempt`, once the launch rule let the first attempt go | As while waiting for capacity. | The same attempt is submitted again, and the time for retries is counted from the recorded time. A write that failed is logged, the attempt is submitted all the same, and a worker that takes over counts from the task's creation. |
| Workload submitted, reference recorded | The workload; then row `RUNNING` with `ExecutionReference` | `Submit`, in `submitAndObserve`; then `SetAttemptReference`, in `observe`, tried three times. A workload whose reference cannot be written is waited for all the same. | Row `SUBMITTING`. Docker finds the container, starts one that was only created and waits for it; when there is none, the attempt goes to the launch rule again. Subprocess starts the process if nothing was staged for the attempt; otherwise `Submit` reports an uncertain submission, and the task fails with the row and its capacity kept. | Docker waits for the container again. A finished one is collected and published again, with the same result, and one that is gone is a retryable infrastructure failure. Subprocess reads the process's outcome if it ended while its worker ran. Otherwise the process is ended: once that is confirmed, it is a retryable infrastructure failure, and if not, the task fails with its outcome unknown and the row kept. |
| Result known | Nothing in the row; the attempt's log is copied to its artifact | `observe` and `resultOf` | | As after the reference was recorded: the result is collected again, and `retryAfter` decides again, counting from the recorded first submission. |
| Retry decided | Row `RETRY_DECIDED`: the retry's count and `NextEligibleAt`; the failed attempt's ID and reference are kept | `DecideRetry`, in `runContainer`, once `retryAfter` allows a retry and the failed attempt's log is retained | As when the result was known. | The decision is not made again. The failed attempt's workload is found by its reference, or by its attempt when none was recorded, and cleaned up, and the retry's attempt is recorded. A reference found by the attempt is recorded before the cleanup, and the row stays `RETRY_DECIDED`: a cleanup that removes the container and then fails leaves the reference to find what was staged for it. While the executor cannot tell whether that workload exists, the run is left for a later start. |
| Failed attempt cleaned up | Nothing; the workload and its staged files are removed | `cleanUpEventually`, tried again with growing pauses | As after the retry was decided. | As after the retry was decided. Cleanup can be repeated. |
| Retry's attempt recorded | Row replaced in place: `BACKOFF`, new attempt ID, `NextEligibleAt`, no reference; `FirstSubmittedAt` is kept | `StartAttempt`, in `runContainer` | As after the retry was decided. | `adopt` finds no workload, waits until `NextEligibleAt`, and the attempt goes to the launch rule. |
| Waiting for backoff | Nothing; the row is `BACKOFF` | `sleep`, in `runContainer`, or `adopt` after a restart | | As after the retry's attempt was recorded. |
| Result recorded | The task's final state, outputs and log artifact | `record`, through the launcher's `RecordExecution`, on a context of its own that the worker's stop does not cancel | As when the result was known. A stop waits for a record that has begun, for up to 30 seconds, and nothing is written after that: a record that is not over by then does not store the task as failed. When the record is cut short, or neither the task's final state nor its failure can be written, the row is kept and the run is left unfinished. When the final state cannot be written and the failure can, the task is stored as failed with that reason. The record made again gets back the artifacts an earlier record of the same attempt created, through operation IDs made from the attempt's ID. | The task is over and is not continued. At the end of the run, `settleLeftAttempts` stops its workload if one is found, copies the log, cleans up and deletes the row. For a run that is over, garbage collection does the same through `Settle`. |
| Attempt released | The workload's resources are removed and the row is deleted; capacity the attempt kept is returned | `release`, after `record`. The row is kept while the workload's log is not retained or its fate is unknown. | As after the result was recorded. | Nothing of the task is left in `runtime_tasks`. |
| Run stopped | The run's state `CANCELING`, then `CANCELED` | The API, on the user's request; `watchForCancel` notices it, and `Execute` records `CANCELED` | The run goes on. | Nothing more is launched. Workloads are stopped and their logs kept, an attempt that waited ends as terminated with the log of the attempt before it, and what the run holds is released, where it can be, before it is recorded as canceled. A worker that takes over looks for the run's workloads without resuming them, and stops what it finds. |

A task's log artifact is that of the last attempt that was launched. A retry that ends before it is
launched, however that happens, leaves the log of the attempt before it.

A worker that takes over a run it cannot execute, because the executor no longer supports its
pipeline or its workspace cannot be provided, settles what the run holds before it records the run
as failed, as at the end of every run. What cannot be released is kept for a later settlement. An
error of the database while the workspace is prepared is not one of these: the run is left as it
is, with its workloads running, and is tried again.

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
      "reason": "Recurring runs need the scheduled-workflow controller of a Kubernetes deployment, which the KFP runtime does not have. Create one-off runs here, or schedule them on a deployment on Kubernetes."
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

The request types reuse pipeline-spec messages and `json.RawMessage`. A request sets exactly one of
`Process` or `Container`. Opaque data is versioned and backend-owned.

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

// TaskExecutionRequest is immutable within an attempt and sets exactly one execution spec.
type TaskExecutionRequest struct {
    Identity             TaskAttemptIdentity
    Process              *ProcessSpec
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

// ProcessSpec describes a host process without requiring a container image.
type ProcessSpec struct {
    Command   []string
    Args      []string
    Env       map[string]string
    Resources *pipelinespec.PipelineDeploymentConfig_PipelineContainerSpec_ResourceSpec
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
| Task request                       | Stable run, task-instance, and attempt identities; a typed process or container specification; resolved inputs and expected outputs; environment, resources, and optional workspace attachment |
| Execution reference                | Backend identity and versioned backend-owned data needed to locate the workload                                                                                                                |
| Task result                        | Success or a user-workload/infrastructure failure, including whether the failure is fatal, output values or durable references, and diagnostics                                                |
| Workspace request                  | Stable workspace identity and pipeline run storage requirements                                                                                                                                |
| Workspace reference and attachment | A durable storage identity and access information for the execution target, such as a directory or bind mount                                                                                  |
| Cancellation result                | Confirmed termination, termination still pending, or an unknown outcome                                                                                                                        |
| Execution log source               | Task/attempt identity and access to live or durably retained stdout and stderr                                                                                                                 |

Requests must not contain `model.Run`, `PipelineJob`, the full DAG, upstream task collections, or
database clients. Reuse typed IR values such as `ExecutorInput` where appropriate. The framework
owns persistence and lifecycle transitions; tasks receive only the reporting and storage access they
need.

`CheckRequirements` validates installation and backend access, such as checking that the Docker CLI
is installed and the Docker daemon is reachable for the Docker executor. Run submission
synchronously validates requirements for every task, including nested DAGs, loop bodies, and all
conditional branches, against `ExecutorCapabilities`. Unsupported requirements produce an
invalid-argument API error whose message names the task, requirement, executor, and corrective
action; the SDK surfaces it
and the UI displays it as input validation. The coordinator repeats this shared validation before
execution to catch configuration changes. New requirements extend this check, not plugin-specific
validators. Workspace compatibility uses the provisioner list described below.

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
`OnError`, `Always`, and `OnTransientError` policies select the corresponding outcomes, with the
last limited to errors known to be transient. An unspecified policy defaults to `OnError`, matching
KFP's bundled Argo default.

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

The first implementation of Phase 1 leaves these parts of the design above for later, and says so
where a user meets them:

- **Retry priority.** Retries and fresh attempts are admitted to the executor's capacity in the
  order they ask for it. Retries after infrastructure failures still wait out their backoff, but
  have no priority over new work.
- **Admission at startup.** The worker takes up every interrupted run before it starts a pending
  one, and each of those reconciles its attempts as its first step. It does not wait for all of them
  to finish reconciling, so until the workloads that are still running have been found and counted,
  capacity can be exceeded by at most their number.
- **Ending a retry at the policy's maximum duration.** Argo Workflows ends a retry that is still
  running when the policy's maximum duration is over. Here a retry that started in time runs to its
  end.
- **Retrying a run.** `RetryRun` is rejected and reported as unsupported through the `run_retry`
  capability. After a fatal failure the user creates a new run.
- **Logs.** Each attempt's log is retained in blob storage and shown as the task's log artifact.
  Retrieval and streaming of a running task's log through an API keyed by task identity are not
  implemented.
- **Run details.** The executor and workspace provisioner are recorded with the run but not shown
  in run details yet.

### Phase 2: Package the Local Experience

Publish the server as a separate Python package, `kfp-local`, with platform-specific wheels for
Linux and macOS on amd64 and ARM64, and install it through an SDK extra: `pip install "kfp[local]"`.
Users never install the package by name. An extra can only add packages, it cannot add files to the
SDK's own wheel, so the binaries need a package of their own; putting them into the SDK would make
every `pip install kfp` a platform-specific download of tens of megabytes. A plain `pip install kfp`
is unchanged, and the SDK's `all` extra does not include `local`. The wheels contain the compiled Go
binaries, compiled Node.js backend, and browser UI assets. Users need Node.js for the UI and Docker for Docker execution, but do not need Go
or frontend build tools. Component images must support the Docker host's CPU architecture, or Docker
must be configured to emulate it.

Decommissioning the Node.js UI server and consolidating its functionality into the Go API server
would simplify packaging and remove the UI's Node.js runtime dependency. This would benefit the
local experience but is outside the scope of this KEP.

The SDK adds a `local` CLI command group that lazily delegates to the `kfp-local` package, with
an installation message naming the extra when it is absent. The SDK and the package are released
together under one version and pin each other exactly: the extra installs the package of the SDK's
version, and the package requires the SDK of its own. The package uses its own Python module
namespace, `kfp_local`, separate from the existing `kfp.local` module, and installs no command
of its own. Its documentation is part of the Kubeflow Pipelines documentation, not a site of its own.

The name `kfp-local` was first used on PyPI by an unrelated project for the v1 SDK, whose owner handed
it over for this package. That project's releases, 1.x, are not this package; releases of this package
carry the SDK's version.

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

The client reads the endpoints the launcher recorded when it started; it asks nothing of the
network and no cluster. `KF_PIPELINES_ENDPOINT=local` and `kfp --endpoint local` name the same
instance. Run links go to the instance's UI, or to its API when it was started without one, and not
to a `KF_PIPELINES_UI_ENDPOINT` left in the environment. The Identity-Aware Proxy and OAuth client
settings of the environment belong to another deployment as well and are not used: the local
instance has no authentication to ask a token for. Missing or ambiguous instances produce an
explicit error that says how to start one or lists the addresses to choose from. A client that is
given no host, or any other host, behaves as before.

For tools that read the environment, `kfp local env` prints the same endpoints:

```shell
eval "$(kfp local env)"
```

`kfp local env` emits shell-quoted exports for `KF_PIPELINES_ENDPOINT` and
`KF_PIPELINES_UI_ENDPOINT` for the running local instance. Standard output contains only those
exports; diagnostics go to standard error. Missing or ambiguous instances produce an explicit error
and no exports, without starting a server.

`kfp local ui` starts the API server, worker, and UI, then opens the browser after readiness unless
`--no-browser` is set. It always prints the URL; browser-opening failures produce a warning without
stopping the server. `kfp local server` starts the headless API server and worker without requiring
Node.js or opening a browser. The launcher configures the database, artifact storage, and selected
executor, reports startup failures, and manages the child processes' shutdown. The package and SDK
must declare compatible versions; minimum Python, Node.js, OS, and system-library versions must be
documented for the published wheels.

Local API, gRPC, and UI listeners bind to loopback; remote binding is unsupported initially. HTTP
endpoints enforce local `Host` and browser-origin allowlists without requiring `Origin` from SDK
clients. A loopback name is not enough for an origin: another application on the machine, or a page
of one that an attacker got a script into, is local too. The UI server accepts only its own origin,
and the API server its own and those listed in `Runtime.AllowedOrigins`, which the launcher sets to
the UI's. A UI server without a cluster, or with a local artifact root, does not start unless it
listens on loopback.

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
