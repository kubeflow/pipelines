# Recurring-run prerequisite for 3.0

Multi-user installations with existing recurring runs must complete adoption into trusted
SQL scheduling state on a 2.18 build containing the legacy schedule recovery fix
before upgrading to 3.0. This includes disabled schedules. Merely starting a 2.18
API server is not evidence that SQL adoption has finished. Outstanding Kubernetes
synchronization can recover automatically during the 3.0 rollout.

The 2.18 implementation is tracked in
[PR #14741](https://github.com/kubeflow/pipelines/pull/14741). Select a build that
contains that change; this guide does not identify a released patch containing it.

This is a **scheduling prerequisite**, not confirmation that the complete 2.18 to
3.0 upgrade is ready. MLMD migration and removal of V1 execution support are
separate concerns. Adoption preserves scheduling state for supported V2 pipelines;
it does not make a V1-only pipeline executable on 3.0. The
[upgrade workflow](https://github.com/kubeflow/pipelines/blob/main/.github/workflows/upgrade-test.yml) rehearses both
CLI-first and startup-only MLMD migration. Passing those checks does not establish
that your installation has completed schedule adoption.

## Automatic startup check

Before database migrations, the multi-user API checks existing schedule state.
It rejects startup when a recurring run lacks trusted API-owned scheduling state,
including a disabled recurring run, or when an existing adoption receipt is
invalid. Earlier 2.18 native schedules can have trusted SQL state without an
adoption receipt; those schedules satisfy this prerequisite. Receipts are checked
when present. A valid receipt still awaiting Kubernetes synchronization does not
block startup. Missing SQL state always blocks startup, as do missing required
scheduling-state tables with existing schedules. A fresh
database, or a database with no recurring runs, passes this scheduling check.
Other upgrade checks may still apply.

A rejection leaves database migrations unstarted and reports the unmet
prerequisite. Continue running the fixed 2.18 installation with its complete
manifests so its normal background reconciliation can finish. If 2.18 reports a
record-specific error, resolve that error there, then retry the 3.0 rollout. There
is no separate adoption flag, migration Job, manual SQL update, or requirement to
recreate healthy schedules. Do not remove receipts or manufacture state rows to
bypass the check.

The check happens during each API startup. Completing the prerequisite on one
schedule does not excuse missing state on another schedule, and disabling a
schedule does not bypass it.

## Rolling handoff and continued recovery

Apply the complete manifests for the API server and ScheduledWorkflow controller,
including their managed-writer permissions. The 3.0 API and controller register
their current Pod and container identities in two namespaced ConfigMaps,
`ml-pipeline-schedule-writer-api` and `ml-pipeline-schedule-writer-controller`.
Each account can read both registries and update only its own. Keep their names
unchanged and leave their data to the running processes. Preserve namespace-scoped
read access to Pods, Deployments and ReplicaSets. The handoff does not grant Pod
patch access. Remove any obsolete Pod patch grants in custom overlays.

Both service accounts can get and list all Pods in the installation namespace.
Each can register claims for any Pod of its own role using that information.
The handoff detects stale or misconfigured writers. It assumes both writer
accounts are trusted and cannot protect against a compromised writer account.

Finish the 2.18 handoff before upgrading. A 3.0 process recognizes existing 2.18
Pod annotations with a matching runtime claim. A 2.18 process cannot read the
new registrations and cannot re-register after the old Pod patch grant is removed.
If a 2.18 writer restarts during the upgrade, finish replacing both writer
Deployments with the 3.0 images. Do not leave the two versions running together
indefinitely. A terminating Pod does not count toward desired replicas. Its
writer must still have a valid claim until Kubernetes reports that the writer
container has terminated. A sidecar that continues draining after the writer
exits does not block handoff.

Every counted writer Pod must report `Ready=True`. The shipped controller has
no HTTP readiness probe, so Kubernetes can mark it Ready while it waits for the
handoff. Custom readiness probes must not depend on handoff or adoption completion;
that creates a circular wait and blocks scheduling until the probe is corrected.

Each process caches its first successful handoff; a new process verifies the
handoff again. The cached result assumes legacy writers will not be reintroduced
into the running installation. A downgrade to legacy writers requires a separate
coordinated rollback plan; it is not a supported live rolling downgrade.

If a GitOps sync or a ConfigMap replacement clears the registry data, running
processes that already completed handoff do not register again. New writers
can then wait indefinitely for those peers. Stop replacing the registry data,
restore both ConfigMaps and their permissions from the manifests, and restart
both writer Deployments to repopulate the registries. For the default names:

```sh
kubectl -n kubeflow rollout restart deployment/ml-pipeline deployment/ml-pipeline-scheduledworkflow
kubectl -n kubeflow rollout status deployment/ml-pipeline
kubectl -n kubeflow rollout status deployment/ml-pipeline-scheduledworkflow
```

For custom installations, substitute the installation namespace and restart
every configured writer Deployment. Verify that both roles finish handoff
before retrying schedule writes.

Retain `POD_NAME` and `POD_NAMESPACE` from the manifest's Kubernetes downward API.
The controller exits on invalid Pod identity or denied handoff permissions rather
than waiting indefinitely for a configuration error to resolve. Correct its
configuration or RBAC and allow Kubernetes to restart it.

During an incomplete handoff, schedule creation and enable/disable operations
can return retryable `Unavailable` errors before changing
persistent state. Retry after the rollout completes. Schedule reads and ordinary
run operations remain available, subject to their normal authorization checks.

### Custom writer identities

As in 2.18, automatic discovery supports renamed Deployments with the standard
role labels and container names. It verifies Pod, ReplicaSet and Deployment
ownership in the installation namespace. For changed `app` labels or container
names, keep the same `KFP_SCHEDULE_WRITERS` JSON array on every writer. For example,

```yaml
env:
- name: KFP_SCHEDULE_WRITERS
  value: >-
    [{"role":"api","deployment":"custom-api","app":"custom-api","container":"api-server"},
     {"role":"controller","deployment":"custom-scheduler","app":"custom-scheduler","container":"scheduler"}]
```

Explicit configuration replaces automatic discovery. Include both roles and
every current and retiring writer Deployment. Keep names unique and map shared
labels to the same role and container. Keep the inventory stable during rollout
and bind each registry's Role to the correct service account. Independent writers
outside this namespace are outside the handoff.

### Recovery and restart cost

Master retains the state and receipts produced by 2.18 and reconciles outstanding
Kubernetes synchronization from trusted SQL state after the handoff. Each affected
schedule remains blocked from claiming a new execution until its synchronization
finishes. API startup must allow valid pending receipts: requiring synchronization
first would prevent the rollout from completing while the reconciler itself waits
for that rollout. It does not contain a second
legacy conversion path. Scheduling counters, pending execution identities, and
concurrency limits remain authoritative across retries; recovery must not reseed
them from editable Kubernetes status.

After handoff, each API process performs one paginated startup repair of existing
Kubernetes schedule objects from trusted SQL state, including records already
marked ready. Each attempt is bounded. Repair updates existing objects; it does
not recreate missing objects, reseed progress, or acknowledge a pending execution.
Failed records remain eligible for the ordinary reconciliation loop. Background
and submission-triggered retries share per-record capped exponential backoff, so
a persistent error does not repeatedly synchronize the same schedule on every
request or prevent other schedules from recovering.

Each startup page covers up to 100 schedules. Each ready record is marked
pending before checking its Kubernetes object, then marked ready again on success.
This can temporarily delay claims on that page. Budget one Kubernetes read and
two receipt writes per unchanged schedule per restarting API replica, plus
database reads and conflict retries. The worker polls every 15 seconds. Stagger
replica restarts for large installations.

See [scheduled service accounts](scheduled-service-accounts.md) for authorization,
revocation, and execution recovery limits.
