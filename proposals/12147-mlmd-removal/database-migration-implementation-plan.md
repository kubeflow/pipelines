# MLMD database migration implementation plan

This plan covers upgrades from KFP 2.18 to KFP 3.0. The
[migration design](database-migration-design.md#implementation-plan) describes
how 2.18 metadata moves into the [MLMD-free runtime](design-details.md).

A KFP administrator initiates the upgrade during a planned maintenance window
by running the migration CLI or deploying the upgraded API server.
For both paths, drain active runs, verify their final reports are stored, and stop
the KFP API service before migration. Keep the service offline until migration
and validation succeed or rollback is complete.

## PR 1 — Capture legacy data and define the expected result

PR 1 captures the KFP 2.18.0 database, reproduces the startup failure, and
defines initial migration expectations and cutover checks.

- **Fixture contract**
  - **Capture.** Use [KFP 2.18.0](../../backend/src/apiserver/migration/mlmd/testdata/release_218/README.md)
    to capture `run_details`, legacy tasks, the MLMD graph, and submitted
    Workflows. Include sparse IDs, long values, and representative states and
    pipeline sources. Capture numeric loop fan-in, its cached rerun, a failed
    conditional fan-in, and standalone metric output in the same installation.
  - **Assertions.** Check identities, joined fields, hierarchy, state, metrics,
    cache lineage, and event links.
  - **Legacy rows.** The 359 Workflow reports add no task rows. Saved manifests
    preserve Workflow history at snapshot granularity. The 20 cache rows resolve
    to existing execution identities.
  - **Expected counts.** 66 tasks, 35 artifacts after metric splits, and 45 links,
    including five dataset inputs.
  - **Cache fingerprints.** Preserve the captured hashes for `COMPLETE` and
    `CACHED` executions in `StatusMetadata.customProperties.legacy_cache_fingerprint`.
    Recover the inputs for successful producers, recompute and verify their 2.18
    hashes, and derive the expected native keys with the native driver algorithm.
    Make the verification and key calculation reusable by PR 2. Keep
    `tasks.Fingerprint` empty in the initial expected task rows and record
    candidate keys and skip reasons in the fixture's cache backfill expectations.
  - **Artifact types.** Use the [v2 artifact enum](../../backend/api/v2/artifact.proto)
    and [native schema mapping](../../backend/src/v2/component/util.go).
    Preserve the artifact ID, metadata, and task links for each supported type.
    Cover the type mappings with focused cases alongside the release capture.

    | Value | v2 enum | MLMD schema |
    | ---: | --- | --- |
    | 0 | `TYPE_UNSPECIFIED` | Unset sentinel |
    | 1 | `Artifact` | `system.Artifact` |
    | 2 | `Model` | `system.Model` |
    | 3 | `Dataset` | `system.Dataset` |
    | 4 | `HTML` | `system.HTML` |
    | 5 | `Markdown` | `system.Markdown` |
    | 6 | `Metric` | `system.Metrics` |
    | 7 | `ClassificationMetric` | `system.ClassificationMetrics` |
    | 8 | `SlicedClassificationMetric` | `system.SlicedClassificationMetrics` |
- **API expectations.** Use legacy `GetRun` responses and the captured MLMD graph
  to define expected reads for `ListRuns`, `GetRun`, `ListTasks`, `GetTask`,
  `ListArtifacts`, `GetArtifact`, and `ListArtifactTasks`. Reuse one fixture and
  cover distinct filters, projections, and relationship hydration. PRs 2 and 3
  exercise the endpoints on migrated data.
  PR 1 captures the `Default` experiment and its 11 runs in the SQL fixture.
  PR 2 owns the experiment-listing smoke check on the upgraded database.
- **Startup reproducer.** Replay the populated 2.18.0 database, reproduce the old
  `tasks` schema’s `AutoMigrate` failure, and verify the source rows stay intact.
- **Administrator handoff.** Document writer ownership and shutdown evidence. Match
  Workflows to the installation by run ID and namespace. Ordinary container cache
  hits publish `CACHED` to MLMD. Some PVC driver operations write cache rows.
  [Shutdown procedure](database-migration-design.md#handling-in-flight-runs) ·
  [Drain checker](../../backend/src/apiserver/migration/mlmd/check_workflow_drain.py)

**Exit gate.** Source inventory, contract, and startup reproducer pass in CI.
Initial API expectations and the shutdown runbook are ready. Migration stays
disabled.

## PR 2 — Build the migration engine and CLI

- **Schema parity.** Use the original [schema SQL](schema_changes.sql) as the
  baseline. Select the target task definition explicitly and create lineage
  after its dependencies. Apply the documented missing-column index exception.
  Compare the upgraded and fresh-install MySQL catalogs against the
  [schema contract](database-migration-design.md#migration-phases).
- **Engine and CLI.** Read from the installation's MLMD store. Validate run
  ownership against `run_details` and reject legacy PostgreSQL before writes.
  Use one worker and follow the
  [resume and validation rules](database-migration-design.md#idempotency).
  Use the installation's deployment mode when mapping the verified artifact namespace.
  Record each execution's verified run before transforming it into a task.
  Use those run IDs to identify cross-run parent references before checking
  whether the parent was retained. Keep the eligible child with
  `ParentTaskUUID` set to `NULL` and warn with both MLMD execution IDs.
- **Fixture expectations.** Keep the captured PR 1 source evidence. Update
  projected rows and API assertions for the
  [final mappings](database-migration-design.md#mlmd-entity-transformations).
  Verify that migration reports and skips unnamed scalar metrics while named
  siblings remain visible through native task outputs. If no named metrics
  remain, verify that migration skips the artifact and its dependent events.
  Verify that long metric names fit the native column while original metadata
  keys, metric values, distinct IDs, and lineage are preserved.
  Verify exact URI lookup against migrated rows in single-user and multi-user modes.
  Verify the PR 1 artifact type mappings and task links against the migrated rows.
- **Skip reporting.** Warn with the entity type, source ID, and reason for each
  unsupported record. Report aggregate counts and leave skipped records in
  MLMD. Fail on schema errors or unrecoverable infrastructure errors.
  Use the MLMD execution ID for skipped executions and log final copied and
  skipped counts. Keep resume and completion independent of logs and persistent
  skip records.
- **Migration measurements.** Add phase timing and outcome logs to the shared engine.
- **Typed cache provenance.** Add optional `PipelineTask.cached_task_id` and
  nullable `tasks.CachedTaskUUID`. Populate it during migration and native cache
  hits. Update API conversions, generated clients, and fixture expectations.
  Test both writers.
- **Cache backfill.** Reuse PR 1's verification and key calculation on the live
  migration inputs. Apply the 90-day producer cutoff using the persisted
  migration start time. Write verified native keys in bounded, resumable batches
  once native reads can return the producer's outputs, and report skipped
  candidates using the [fingerprint rules](database-migration-design.md#cache-fingerprints).
  Resolve each producer in its owning run and DAG. Verify the cache row's run,
  namespace, pipeline, and hash. Use verified input lineage to resolve MLMD IDs
  and native UUIDs. Skip only the affected producer when inputs are unverified.
  On resume, accept matching keys, fill missing keys, and fail final validation
  on conflicts.
- **Disposable upgrade tests.** Replay the fixture and verify native API reads.
  Compare `ListExperiments` before migration and after migration and resume to
  verify that the captured `Default` experiment retains its ID, display name,
  and namespace. Verify that `ListRuns` filtered by that experiment ID returns
  exactly the 11 captured runs.
  Compare clean and resumed results with sparse IDs, metric splits, and missing
  parents. Check interior gaps, conflicting fields, skip reports, fatal errors,
  lock contention, legacy PostgreSQL rejection before writes, and
  `CANCELED` → `SKIPPED` for untaken branches and `FAILED` for verified imported
  roots of canceled runs. Verify cache cutoff reuse, native key parity, and
  backfill skips.
  Verify native lookup and output reuse for an artifact-consuming producer
  alongside an unsupported task in the same run. Cover hash mismatches,
  missing outputs, and interrupted key writes.
  Resume with one correct parent link already committed and another still `NULL`,
  and compare the result with a clean migration. Verify that a conflicting
  parent UUID blocks completion and reports the child and both parent values.
  Verify that a cross-run parent with an unsupported execution type still leaves
  the child in its owning run with a `NULL` parent and its eligible artifact
  links. Verify the existing skip behavior for missing same-run parents.

**Exit gate.** The CLI migrates and resumes a disposable upgrade, both MySQL
catalogs satisfy the schema checks, and migrated fingerprints follow the
approved lookup rules. Production CLI and startup migration wait for PR 3.

## PR 3 — Enable production migration through the CLI and API startup

- **Startup.** Classify the database before schema reconciliation. Reject legacy
  PostgreSQL before writes. Verify fresh and already-native PostgreSQL start
  normally without MLMD. Verify incomplete MySQL upgrades still require MLMD.
- **Enforcement.** Apply the writer checks to both entry points before
  Phase 2/3. Verify that the API service is offline before migration starts
  and stays offline through validation. Start historical backfill only after the
  API service has stopped.
  A force-deleted Pod can disappear from the API before its process stops.
  Verify that both entry points refuse migration until the old process is
  confirmed stopped, even if the Deployment reports zero replicas.
  Both entry points must use the same advisory lock for each destination MySQL database.
- **Maintenance response.** Implement the [offline API response](database-migration-design.md#maintenance-mode) for both entry points. Update the cutover probe to require HTTP `503` and the agreed message. Verify `ListRuns` returns that response with the API replicas stopped and succeeds after traffic is restored.
- **Preflight CLI.** Add the read-only `validate` command for administrators to
  run before scaling down the old API. Reuse the PR 2 connectivity and schema
  checks. Test active-run and Workflow output and nonzero exits.
- **Cache evidence.** Fetch Workflow manifests in bounded batches only for runs
  with eligible cache producers. Release the manifests after extracting driver
  evidence. Load pipeline specs and runtime parameters independently for lineage.
- **Upgrade CI.** Test CLI-first and startup-only upgrades from the same 2.18.0
  capture. For CLI-first, restore both schemas from that dump and run the built
  CLI against the restored KFP schema and live 2.18.0 MLMD endpoint. In both
  paths, verify run, task, artifact, and lineage reads. Test contention,
  restarts, skips, final reports, active-run refusal, writer shutdown, and cache.
- **Offline scale evidence.** Collect and publish the [offline measurements](database-migration-design.md#scale-and-duration-tests)
  for both paths before enabling migration. Summarize the results in the administrator guide.
  Verify bounded Workflow loading and measure restart time and SQL round trips at
  scale. Test transaction row and byte limits with wide records and oversized
  metric splits. Verify resume repairs gaps, rejects conflicts, and matches a
  clean run after interruption.
- **Rollback test.** For both entry points, roll back before reopening the API.
  Stop any upgraded API process and restore the pre-upgrade KFP backup. Start the
  2.18.0 API server with the preserved MLMD source and verify run and task reads
  before restoring traffic.
- **Administrator guide.** Package the CLI and document maintenance, backup,
  and recovery. Reuse the installation's MLMD endpoint on retry and review
  skip diagnostics before removing MLMD.
  Document that restoring the backup after reopening is disaster recovery and
  can discard writes accepted since the backup.

**Exit gate.** Both paths pass upgrade and API checks, rollback works, and a
completed installation restarts without MLMD.

### Additional work for production cutover

PR 3 includes the qualification required to lift the production legacy cutover
hold. Keep the hold in place until qualification covers the complete API startup
sequence and writes to tables related by foreign keys at increasing history sizes.
[PR review comment 58](https://github.com/kubeflow/pipelines/pull/15418#pullrequestreview-6116310517)

## Design feasibility checks before implementation

| Check | Required proof |
|---|---|
| Resume and idempotency | Verify which event IDs the MLMD read path exposes and how equivalent links replay. Prove ordered commits leave a complete prefix for binary search, including atomic metric splits. |
| Schema | Qualify copy and rename under the [nonblocking database policy](../../docs/agents/database-migrations.md) or agree on a nonblocking design before production use. |
| Drain | Prove both entry points reject active KFP runs, matching Workflows, missing final reports, and reachable old writers. The capture includes `RUNNING` MLMD DAG executions in completed runs. |
| Cache | Reproduce the 2.18 hash from captured inputs and verify the backfilled key matches native lookup. |
