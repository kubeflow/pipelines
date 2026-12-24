# KEP-16593: Server-Side Dry Run for Run Creation

- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [The Shared Unit and Where Dry Run Stops](#the-shared-unit-and-where-dry-run-stops)
  - [Shared Checks With Normal Submission](#shared-checks-with-normal-submission)
  - [What the Server Checks Up Front](#what-the-server-checks-up-front)
  - [API Design](#api-design)
  - [SDK Changes](#sdk-changes)
  - [CLI Changes](#cli-changes)
  - [Fixing Normal Submission First](#fixing-normal-submission-first)
  - [Phasing](#phasing)
- [Open Questions](#open-questions)
- [Test Plan](#test-plan)
- [Migration Strategy](#migration-strategy)
- [Frontend Considerations](#frontend-considerations)
- [KFP Local Considerations](#kfp-local-considerations)
- [Future Work](#future-work)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)

## Summary

Some mistakes in a pipeline run can be spotted at submission time, but today they only show up after the run has started, sometimes after expensive upstream tasks have already finished. This proposal adds a server-side dry run for run creation.

The API server follows the normal submission path, stops before anything is persisted or any plugin is called, and returns the problems it found along with the task and field each one belongs to. The response also says which checks were deferred (because they can't be known before the run executes) and which steps were skipped, so a pass is never mistaken for a guarantee.

It is exposed as a new `POST /apis/v2/runs:validate` method, a validation method in the SDK client, and a `--dry-run` flag on `kfp run create`. The CLI exits non-zero when there are errors, so it works as a CI check.

## Motivation

Two kinds of mistakes get through submission today and only fail once the run is going:

1. **A task display name or artifact output name longer than 128 characters.** `CreateRun` accepts it and creates the Workflow. The failure comes later, when the task or artifact row is inserted and the database rejects the value. A task key over 128 characters is already rejected at submission by Argo validation, so the gaps are the display name (from `taskInfo.name`) and the artifact name (the output key).
2. **A literal PVC size that isn't a valid Kubernetes quantity, such as `10gb`.** `CreateRun` accepts it. The value is only parsed when the driver for the task that creates the PVC runs.

A dry run also returns everything the server already rejects at submission, such as Argo workflow validation errors, a disallowed service account, or a caller who isn't allowed to create runs in the namespace, and it does so without creating a run. That makes it useful on its own as a CI check on pull requests, since nothing is created on a shared cluster and no plugins are called.

Checking this in the SDK isn't enough. The workflow is generated on the server using server settings, and the permission checks depend on the caller's access in the target namespace. A client can reproduce neither.

The workarounds today are poor. Submitting a small test run creates a real run and calls any configured plugins. Reading the compiled YAML by hand doesn't scale. `kubectl apply --dry-run=server` doesn't help because the server generates the workflow when the run is created. Dry-run validation was requested before in [#2621](https://github.com/kubeflow/pipelines/issues/2621) and [#2588](https://github.com/kubeflow/pipelines/issues/2588), both closed by the stale bot in 2020.

A prototype of the early return on a kind cluster wrote no run rows and left no Workflows behind after dry runs.

### Goals

1. Provide a dry run for run creation that runs the same validation and authorization as normal submission, up to a clear stop point, and persists nothing.
2. Return the problems about the pipeline's content in one response, each with task, field, a stable code and a message. The new spec checks and the compiler's PVC diagnostics are all collected. Validators that stop at their first error (Argo's, and workflow generation itself) appear as one entry each.
3. Be upfront about what wasn't checked. The response lists deferred checks (with the reason) and skipped steps.
4. Expose the dry run in the SDK and CLI, with an exit status that works in CI.

### Non-Goals

1. Dry-running plugin hooks. Plugins can create external resources (for example MLflow runs) and have no dry run mode today. The first slice skips them and says so in the response.
2. Predicting runtime conditions such as image pulls, quota or node capacity, which can change between the dry run and the real run.
3. Recurring runs. A validate request that carries a `recurring_run_id` is rejected with `InvalidArgument`. The schedule fields of a recurring run (cron expression and similar) are out of scope. The pipeline spec of a recurring run can be validated with this method like any other.
4. A new permission for the dry run create itself. Kubernetes authorizes a server-side dry run create the same way as a normal create.
5. A client-side-only validator in the SDK.

## Proposal

Add a validate path to the API server that calls the same preparation code as `CreateRun` and returns early, plus a separate API method that returns a structured result.

The main design rule is that dry run returns from one clear place, before any code that persists anything. We don't pass a "dry run" flag down through the write code. That keeps the no-write guarantee easy to audit and easy to test.

The two submission bugs behind motivation items 1 and 2 are prerequisites, not part of this feature. They are fixed in normal submission first (see [Fixing Normal Submission First](#fixing-normal-submission-first)).

### User Stories

#### Story 1: Catch problems before an expensive run

I have a pipeline that trains for hours, and a final task that creates a PVC for the results with `size: 10gb`. A reporting task near the end also has a very long display name. Neither mistake shows up until the run reaches those tasks. I run:

```
$ kfp run create -e my-exp -f pipeline.yaml --dry-run
ERROR  task=publish_report  field=task_info.name  code=name_too_long  141 characters, the limit is 128
ERROR  task=save_results    field=inputs.size     code=invalid_quantity  '10gb' is not a valid Kubernetes quantity
2 errors, nothing was created
```

I fix both before spending hours on the upstream tasks.

#### Story 2: CI check on a pull request

My CI runs the dry run against a shared cluster on every pull request. It exits non-zero on errors. No runs, experiments or workflows are created, and no plugins are called.

#### Story 3: Know what a pass doesn't cover

My PVC size comes from an upstream task output. The dry run passes, and the response lists the PVC size check as deferred, because the value isn't known until the run executes. It also lists plugin hooks as skipped.

### Risks and Mitigations

| Risk | Mitigation |
|---|---|
| Dry run persists something by accident | One early return after the shared preparation, a read-only experiment lookup, and tests that fail on any write (see [Test Plan](#test-plan)) |
| The shared refactor changes normal submission or scheduled runs | The refactor ships first as its own change with no behavior change, covered by the existing tests (see [Phasing](#phasing)) |
| The new submission checks reject runs that work today | They log a warning for one release before they reject, and dry run reports them as errors from the start (see [Migration Strategy](#migration-strategy)) |
| A pass is read as a guarantee | The response always lists deferred checks and skipped steps |
| A new SDK talks to an old server | The SDK raises a clear "server does not support dry run" error (see [API Design](#api-design)) |

## Design Details

### The Shared Unit and Where Dry Run Stops

Run creation is split across two layers, and both matter. The gRPC handler does a lot before `ResourceManager.CreateRun` is called:

1. Reject a client-set `plugins_output`, convert the request to the run model, blank the client-supplied run ID, and fall back to the request-level namespace.
2. Check the run name is not empty and prepare the recurring run parent, if any.
3. In multi-user mode, authorize the namespace before resolving an empty experiment.
4. Resolve the experiment and namespace pair, and check the namespace is not empty in multi-user mode.
5. Check the caller can create runs in the namespace.
6. Resolve a pipeline referenced by name, validate the recurring run namespace, look up a recurring run replay, and check access to the referenced pipeline.

`ResourceManager.CreateRun` then continues:

7. Check a caller-supplied run ID against imported history, and handle the existing-scheduled-run branch.
8. Resolve the pipeline spec, generate the Workflow, validate the pipeline parameters and run Argo's validator.
9. Resolve the Kubernetes namespace and authorize the Workflow's service accounts.
10. **Stop point.**
11. Claim the recurring run tick, if there is one.
12. Run the plugin hooks, which can create external resources. When plugins are registered, service accounts are authorized a second time afterwards, because plugins can modify the Workflow.
13. Create the Workflow in the cluster and write the run row.

Dry run needs steps 1 to 9. To make sure both paths run exactly the same code, steps 1 to 9 move into one shared unit, `prepareRun`, which both the real `createRun` and the new `validateRun` call. `prepareRun` returns the validated Workflow, the namespace and whatever else the write path needs. That refactor crosses the handler and the resource manager, and `ResourceManager.CreateRun` is also the scheduled run path, so it ships as its own change with no behavior change.

Two steps need a validate-specific mode:

- **Experiment resolution (step 4).** Resolving an empty experiment normally creates the namespace's default experiment, and that creation requires the `create` permission on `experiments`. In validate mode the lookup is read-only, but the same permission check still runs, so a caller who can create runs but not experiments gets the same denial as a real create. If the default experiment doesn't exist yet, validation continues with the namespace only, and the response lists `default_experiment_creation` under skipped. A `run.experiment_id` in the request is honored as in the real path, including the `InvalidInput` error when it belongs to a different namespace than the one requested.
- **Recurring runs (steps 2 and 6).** A validate request that carries `recurring_run_id` is rejected with `InvalidArgument`, so none of the replay branches run.

At the stop point the server also asks the cluster to validate the Workflow with the Kubernetes server-side dry run option. That runs API server admission and webhooks and keeps nothing. Two details:

- **Webhooks are safe.** Kubernetes only accepts admission webhooks that declare `sideEffects` as `None` or `NoneOnDryRun`, so every webhook that sees the request either has no side effects or knows it's a dry run. A webhook that rejects the Workflow rejects the real create too, so that is reported as an error.
- **Infrastructure failures are not errors.** If the cluster dry run times out or the cluster is unavailable, the dry run reports it as a skipped step with the reason.

How the result of the cluster dry run is reported:

| Cluster response | Reported as |
|---|---|
| Rejected by admission or a webhook, or invalid object | `errors`, code `cluster_rejected`, with the cluster's message. The real create fails the same way. |
| Rejected because of a resource quota | `deferred`, code `quota_now`. Quota can change before the real run, and the response says so. |
| Namespace missing, or the caller or API server not permitted | Normal gRPC error, as in the real path. |
| Timeout, throttling or the cluster being unavailable | `skipped`, code `cluster_dry_run_unavailable` |

The cluster dry run is issued with the API server's own credentials, so Kubernetes does not evaluate the caller's RBAC. The KFP permission check in step 5 is the only caller check, as it is for a normal create.

Argo validation and the cluster dry run see the Workflow as it is before the plugins run. The real path changes it afterwards: plugins can inject environment variables and record plugin parents, and recurring runs get deterministic names. Validation of that later version is listed as skipped. The run ID and creation time are assigned before generation and feed macros such as `[[RunUUID]]` and `[[CurrentTime]]`, so validate mode assigns throwaway values that are discarded.

**Plugins.** The plugin hooks themselves are skipped. Plugin input is parsed today inside the plugin dispatcher's pre-creation hook, which is after the stop point, so this is a new step and not a shared one. The dispatcher gets a small resolve-only method that calls each handler's input parse and nothing else. That parse takes only the input string, so it can't reach any outside system. A malformed `plugins_input` is reported as an `invalid_plugin_input` entry in `errors` where the real path returns a bad-request error. Both reject the run. The response lists each registered plugin by name along with whether it would be enabled for this run. Plugins can later opt in to a side-effect-free validation hook, and any plugin that doesn't is listed as skipped.

The response lists the plugin hooks, the post-plugin service account authorization, validation of the post-plugin Workflow and the recurring run tick as skipped.

The SDK and CLI only call the server, so the server decides what gets written. The CLI has its own rule for experiments (see [CLI Changes](#cli-changes)).

### Shared Checks With Normal Submission

Everything in steps 1 to 9 is shared, because it is the same function. That covers the permission checks, pipeline reference and access checks, parameter validation, Workflow generation, Argo validation and the service account authorization. This is what keeps the two paths from drifting apart, and it makes sure the same caller and namespace permissions are enforced.

The only things dry run skips are the steps below the stop point, and the response lists them.

### What the Server Checks Up Front

The server checks anything that is fixed in the pipeline spec and the run parameters. Checks run in this order:

1. **Spec-only checks** that don't need a generated Workflow. These always run.
2. **Workflow generation**, which includes parameter validation and the compiler's PVC diagnostics. If it fails, the failure is reported as one entry with the code `generation_failed`.
3. **Workflow checks**, which only run if generation succeeded: Argo validation (code `workflow_validation_failed` on failure) and the cluster dry run.

Every finding about the pipeline's content goes into `errors`. Failures that stop the server from evaluating the request at all (authentication, permission denied, a malformed request or a pipeline reference that doesn't exist) stay as normal gRPC status errors. That rule decides where each error goes.

The name length checks are spec-only and always run, so all of their findings come back together. The PVC findings are produced during generation. If generation fails for another reason, they are not reported until that failure is fixed. Argo's validator and `RunWorkflow` report their first error only, so each appears as one entry. Once the user fixes it, a second dry run shows anything it was hiding. Rewriting those validators is out of scope.

| Check | Status | Enforced in normal submission | In dry run | If not checkable |
|---|---|---|---|---|
| Permissions, pipeline reference, parameter types | Existing | Yes | Yes | n/a |
| Argo workflow validation | Existing | Yes | Yes | n/a |
| Service account authorization | Existing | Yes | Yes | Same behavior as normal submission, including the audit and enforce mode switches |
| Task key length | Existing (Argo) | Yes | Yes | n/a |
| Task display name and artifact name length | New | Yes, after [#16763](https://github.com/kubeflow/pipelines/issues/16763) | Yes | n/a |
| Literal PVC size | New | Yes, after [#16764](https://github.com/kubeflow/pipelines/issues/16764) | Yes | Deferred (see below) |
| `plugins_input` parse | Existing, but run after the stop point today | Yes | Yes, through a new resolve-only dispatcher method (new, not shared) | n/a |
| Cluster server-side dry run | New | No | Yes | Skipped if the cluster is unavailable |

**Name length.** Add the task display name and the output artifact keys to the length checks, and run them against the spec at submission. Task keys need nothing new. Loop iterations share the task key and carry the iteration index in a separate field, not in the name, so loops don't change the name length.

**Literal PVC size.** The check lives in the compiler, as a diagnostic produced while the Workflow is generated. The compiler already receives the resolved runtime config and the platform spec, and already validates the workspace PVC size and storage class. Putting the check there means normal submission and dry run get it from the same code, and no second copy of input resolution is added to the API server. The size is parsed with `resource.ParseQuantity`, the same function the driver uses. Today the compiler returns its first error as one wrapped error, so this needs a small compiler change: an optional diagnostics collector that records findings without stopping generation. Normal submission fails if the collector holds errors once generation finishes (after the warning period, see [Migration Strategy](#migration-strategy)), and validate returns all of them. The check follows the pipeline spec in these cases:

- a constant in the task is checked directly,
- a value that comes from a pipeline parameter is followed up through plain input passing to the root, and checked against the value in the run request, or the parameter's default if none was passed.

Anything else is reported as deferred, with the reason: values from an upstream task output, loop items, expressions, and anything else the compiler can't resolve with certainty. A prototype of this resolution against pipelines compiled with the real SDK behaved as described for constants, parameters (passed and default), nested pipelines, task outputs and loops.

**Deferred checks.** The response also lists these, because they can't be known at submission:

- Image pulls, quota and node capacity.
- Caching overrides, `pipeline_root`, the `kfp-launcher` ConfigMap and access to the object store.
- Anything that can change between the dry run and the real run.

**Not added: schema validation of the generated Workflow inside the API server.** `CreateRun` already runs Argo's validator on the generated Workflow, and KFP generates that Workflow itself, so a schema error would mean a KFP bug. The cluster can't do this check either, because the minimal Argo CRDs that KFP installs accept unknown fields in the Workflow spec.

### API Design

`CreateRun` returns a `Run`, and a list of errors doesn't fit in that. So this proposal adds a separate method:

```
POST /apis/v2/runs:validate
```

It takes a `ValidateRunRequest` with a `run` and a `namespace` (not the deprecated `experiment_id`), and needs the same create permission as `CreateRun`. The route uses `body: "*"`, like the existing `tasks:findCached`, since the request has more than one field. Custom verbs such as `:archive` and `:findCached` already exist, so this fits the current API style.

The messages (field numbers are illustrative):

```proto
message ValidateRunRequest {
  Run run = 1;
  string namespace = 2;
}

message ValidateRunResponse {
  repeated Finding errors = 1;
  repeated Finding deferred = 2;
  repeated PluginValidation plugins = 3;
  repeated Finding skipped = 4;
}

message Finding {
  string code = 1;     // stable string from the catalog below
  string task = 2;     // canonical task key, empty when not task specific
  string field = 3;    // dotted path into the task as written in the spec
  string message = 4;  // human readable, not for matching
}

message PluginValidation {
  string name = 1;
  bool enabled = 2;
  string validation = 3;
}
```

Sketch of the response:

```json
{
  "errors": [
    {
      "code": "name_too_long",
      "task": "publish_report",
      "field": "task_info.name",
      "message": "name is 141 characters, the limit is 128"
    },
    {
      "code": "invalid_quantity",
      "task": "save_results",
      "field": "inputs.size",
      "message": "'10gb' is not a valid Kubernetes quantity"
    }
  ],
  "deferred": [
    {
      "code": "value_from_task_output",
      "task": "train",
      "field": "inputs.size",
      "message": "value comes from an upstream task output and is not known until the run executes"
    }
  ],
  "plugins": [
    {
      "name": "mlflow",
      "enabled": true,
      "validation": "input parsed; hooks skipped because they can create external resources"
    }
  ],
  "skipped": [
    {
      "code": "plugin_hooks",
      "message": "plugin hooks can create external resources and have no dry run mode"
    },
    {
      "code": "post_plugin_service_account_authorization",
      "message": "only runs when plugins are registered, after plugins may modify the workflow"
    }
  ]
}
```

How to read it:

| Field | Meaning |
|---|---|
| `errors` | Problems with the pipeline or its parameters. Any entry means the real create would fail or the run would fail later. |
| `deferred` | Checks that can't be known before the run executes, with the reason. Not a failure. |
| `plugins` | Each registered plugin and whether it would be enabled for this run. |
| `skipped` | Steps that were not run, each with a stable code and the reason. |

- `code` is a stable, documented string, so tools can match on it. The catalog below is closed for a given server version. Clients must treat a code they don't know by the list it appears in (an unknown error code is still an error).
- `task` is the canonical task key from the pipeline spec, not the display name. The display name can appear in the message.
- `field` is a dotted path into the task as written in the spec, such as `task_info.name` or `inputs.size`.

Code catalog:

| List | Code | Meaning |
|---|---|---|
| `errors` | `name_too_long` | Task display name or artifact name over the database limit |
| `errors` | `invalid_quantity` | Literal PVC size is not a valid Kubernetes quantity |
| `errors` | `invalid_plugin_input` | `plugins_input` could not be parsed |
| `errors` | `generation_failed` | The Workflow could not be generated (parameters or compile error). Only the first error is reported |
| `errors` | `workflow_validation_failed` | Argo's validator rejected the generated Workflow. Only the first error is reported |
| `errors` | `cluster_rejected` | The cluster dry run rejected the Workflow |
| `deferred` | `value_from_task_output`, `value_from_loop_item`, `value_from_expression`, `value_unresolved` | A value that is only known when the run executes |
| `deferred` | `quota_now` | The cluster rejected the Workflow for quota, which can change |
| `skipped` | `plugin_hooks`, `post_plugin_service_account_authorization`, `post_plugin_workflow_validation`, `recurring_run_tick` | Steps below the stop point |
| `skipped` | `default_experiment_creation` | The default experiment would be created by a real run |
| `skipped` | `cluster_dry_run_unavailable` | The cluster dry run could not be performed |

Authentication failures, permission denials, a malformed request and a missing pipeline stay as normal gRPC errors instead of entries in `errors`, since nothing can be evaluated.

**Version skew**

| Client | Server | Result |
|---|---|---|
| New SDK or CLI | Old server without `:validate` | The server answers 501, or a 404 that carries no KFP error body. The SDK turns that into a clear error: "this server does not support dry run, upgrade the API server". A missing pipeline also returns 404, but with a KFP error body, so the two can be told apart. A test against an old server pins this down. |
| Old SDK or CLI | New server | No change. The new method is simply not called. |

The recommended shape is a separate `:validate` method. A new field on `CreateRunRequest` is the other option (see [Alternatives](#alternatives)); it is listed under [Open Questions](#open-questions).

### SDK Changes

The method is generated from the proto into the `kfp-server-api` package. That package has to be regenerated and released before the `kfp` SDK can pin it, so the release order is server and API package first, then the SDK and CLI. The SDK client gets a separate method, for example `validate_run(...)`, that calls the validate method and always returns a result object with `ok`, `errors`, `deferred` and `skipped`. It does not raise on validation errors by default, and takes `raise_on_error=True` for callers who want one exception carrying every error. The existing `run_pipeline` is unchanged. A `dry_run` flag on `run_pipeline` would change its return type from `Run` to a validation result, and would give callers two failure channels.

### CLI Changes

`kfp run create --dry-run` calls the SDK method and prints one line per error plus a summary line. Exit codes:

- `0` if there are no errors,
- `1` if there are validation errors,
- `2` if the dry run could not be performed (cannot connect, not authenticated, or the server doesn't support dry run).

Deferred and skipped entries are printed as information and don't change the exit status.

The CLI normally creates a missing experiment before it creates the run. In dry-run mode it must not. It looks the experiment up by name without creating it. If the experiment doesn't exist, it prints a note that a real run would create it and validates with the namespace only.

### Fixing Normal Submission First

Name length and literal PVC size are bugs in normal submission. They should be fixed there so every caller benefits, and dry run picks them up for free.

- The validation package already has a field length mechanism, and it is applied to the run model when a run is created. Task display names and artifact names live inside the pipeline spec, not on the run model, so they aren't covered. They need to be checked against the spec when a run is created.
- The PVC fix is the compiler check described above.

Both fixes are independent of the dry run and ship first. They are tracked as separate issues:

- Task display name and artifact name length: [#16763](https://github.com/kubeflow/pipelines/issues/16763)
- Literal PVC size: [#16764](https://github.com/kubeflow/pipelines/issues/16764)

### Phasing

1. Fix name length and literal PVC size in normal submission (the two issues above).
2. Move steps 1 to 9 into a shared `prepareRun` across the handler and the resource manager, with no behavior change.
3. Add the validate rpc and generated clients, the server handler with the stop point, the cluster dry run and the spec checks, plus tests. This needs no new permissions.
4. Release the regenerated `kfp-server-api` package, then add the SDK method and the CLI `--dry-run` flag.

## Open Questions

1. **Separate method or a field on `CreateRun`?** The proposal recommends the separate `:validate` method, because the result doesn't fit in a `Run`. Reviewers may prefer a request field.
2. **How long is the warning period** before the new submission checks start rejecting? The proposal says one release.
3. **Release target.** Which release should each phase aim for? This is for the maintainers to set.

## Test Plan

**Unit**

- `server` and `resource` packages: stores that fail on any write, a plugin mock that asserts zero calls, row counts for runs, experiments and tasks before and after, and a test that validate mode never creates the default experiment.
- Error classification: findings go into `errors`, request-level failures stay gRPC errors, and an Argo or generation error appears alongside the new spec findings.
- `compiler` and `template` packages: PVC size resolution (constants, parameters with and without a passed value, nested pipelines, deferred cases) and the name length checks.
- Plugin input parsing, including a malformed `plugins_input`.
- The experiment permission: a caller who can create runs but not experiments gets the same denial from validate and from a real create when the default experiment is missing.
- The cluster dry run result mapping table, one case per row, and the resolve-only plugin dispatcher method (including the no-op dispatcher).

**Integration**

- A parity corpus: the same inputs go through the real create and validate paths and must give the same accept or reject, including permission denials. This runs in the API server test jobs.
- Cluster dry run against a kind cluster with the Argo CRDs: no Workflow exists afterwards, a rejecting webhook is an error, and an unavailable webhook is reported as skipped.
- Version skew: a new SDK against a server without the method gets the clear "not supported" error.

**SDK and CLI**

- The SDK method returns a result object, and raises one exception carrying every error only when asked.
- The CLI exit codes (0, 1, 2), and a test that `--dry-run` with a missing experiment makes no create-experiment call.

**End to end**

- A pipeline with a long display name and a bad literal PVC size is rejected at submission by the e2e job, and reported by the dry run.

## Migration Strategy

The change is additive. A new API method is added and no existing method or field changes. There is no database schema change. Existing clients are unaffected, and rollback means reverting the API server, SDK and CLI versions.

The submission fixes (phase 1) are behavior changes, so they roll out in two steps. For one release the new checks only log a warning in normal submission, and dry run already reports them as errors. After that they reject the run. Two cases make the warning period worth having:

- **Name length.** With the default MySQL setup (strict mode) and PostgreSQL, an over-long name is already rejected when the task row is written, so the user just gets the error sooner. With a non-strict MySQL `sql_mode`, an over-long value is silently truncated today and the run succeeds, so for those installs the check turns a working run into a rejected one.
- **PVC size.** A PVC task whose creation is a cache hit, or that sits on a branch that is never taken, never parses its size today. A bad literal size in such a task works at the moment, so rejecting it at submission changes behavior on every install.

Scheduled runs go through the same creation path, so the warning period also keeps a recurring run from suddenly failing at creation. Both changes are called out in the release notes.

## Frontend Considerations

None in the first slice. The dry run is exposed through the API, SDK and CLI. A UI "validate" action could call the same method later.

## KFP Local Considerations

This proposal only changes the remote SDK client. KFP local execution doesn't go through the API server, so the validate method applies to the remote client and the local runners are unaffected.

## Future Work

- Existence checks for service accounts and storage classes. A Kubernetes dry run of the Workflow accepts a missing service account (the real run then fails in Argo with `serviceaccount not found`) and a PVC that names a missing storage class (it stays pending). Catching these needs read access the API server doesn't have today, a cluster-wide grant for storage classes, and care about who is allowed to learn what exists. That deserves its own proposal.
- Dry-run support in plugin hooks, so they can be part of the dry run.
- A UI action that calls the validate method.
- More read-only environment checks, such as secrets or config maps referenced by tasks.

## Implementation History

- 2026-12: Feature request opened as [#16593](https://github.com/kubeflow/pipelines/issues/16593).
- 2026-12: KEP drafted following maintainer feedback from [@alyssacgoins](https://github.com/alyssacgoins) on the issue.

## Drawbacks

1. A new API method and response shape become part of the public API and have to be maintained.
2. A pass doesn't guarantee a successful run. Deferred checks and runtime conditions remain, and users have to read the deferred and skipped lists.
3. The shared `prepareRun` refactor touches the main run creation path and the scheduled run path, so it needs careful review.

## Alternatives

### Alternative 1: New field on `CreateRunRequest`

Add a `dry_run` field to `CreateRunRequest` instead of a separate method. Not chosen as the first option because `CreateRun` returns a `Run`, which can't carry a list of errors, deferred checks and skipped steps. A request field is still an API change. Open to reviewer preference.

### Alternative 2: Validate only in the SDK

Check names and sizes in the SDK compiler or client. Rejected because the workflow is generated on the server with server settings, and permission checks depend on the caller's access in the namespace. A client-side check would miss both.

### Alternative 3: Pass a dry run flag through the write path

Thread a flag through the existing creation code so each write is skipped. Rejected because one missed write breaks the guarantee, and plugin hooks can't honor the flag today. A single early return before any write is simpler to audit and test.

### Alternative 4: Rely on a Kubernetes server-side dry run alone

Rejected. The cluster accepts a Workflow with unknown fields, because the minimal Argo CRDs allow them. It also can't see the display name or PVC size problems, which only show up in the pipeline spec, and it can't tell the user which task is at fault.

### Alternative 5: Submit a small test run

The current workaround. Rejected as a solution because it creates a real run and experiment and calls any configured plugins, which is exactly what a dry run should avoid.
