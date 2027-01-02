# KEP-14032: Versioned task read model

- **Status:** Draft for discussion. The first decision is which measurements and
  correctness requirements justify a new read API.
- **Author:** Jeff Spahr (@jeffspahr).
- **Draft date:** 2026-11-18. Updated 2026-12-11.
- **Tracking:** [#14032](https://github.com/kubeflow/pipelines/issues/14032).
- **Target:** Optional work on `main`. Release placement depends on measured results
  and review of the selected design.
- **Source baseline:** [December 11 review at `bdd0cbda2`](https://github.com/kubeflow/pipelines/commit/bdd0cbda294590bb962dfb32cdebf3fcf454fb62).
  Source permalinks record the reviewed behavior. Relative links follow this tree.

## Contents

- [Summary](#summary)
- [Motivation](#motivation)
- [Proposal](#proposal)
  - [Decision sequence](#decision-sequence)
  - [Risks and mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [Existing APIs and compatibility](#existing-apis-and-compatibility)
  - [Summary and change APIs](#proposed-summary-and-change-apis)
  - [Storage and consistency](#storage-and-consistency)
- [Migration Strategy](#migration-strategy)
- [Frontend Considerations](#frontend-considerations)
- [Adjacent Read Models](#adjacent-read-models-with-separate-decisions)
- [KFP Local Considerations](#kfp-local-considerations)
- [Test Plan](#test-plan)
- [Graduation Criteria](#graduation-criteria)
- [Decisions Required Before Implementation](#decisions-required-before-implementation)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Implementation History](#implementation-history)

## Summary

Start by measuring Run Details and Compare against the existing task API.
Share equivalent reads and test a smaller graph response with details loaded
on selection. Keep Compare on complete task reads while it needs output artifacts
from across each run. Choose a versioned snapshot and change journal only if
simpler reads leave a measured gap or a demonstrated consistency requirement.

This proposal is independent of [API/UI separation](https://github.com/kubeflow/pipelines/pull/15489).
The [separation tracker](https://github.com/kubeflow/pipelines/issues/14668),
[artifact content](https://github.com/kubeflow/pipelines/issues/14031), log reads
and terminal task fixes can proceed on their own schedules.

## Motivation

[Run Details](https://github.com/kubeflow/pipelines/blob/bdd0cbda294590bb962dfb32cdebf3fcf454fb62/frontend/src/pages/RunDetailsV2.tsx#L198-L224)
and [Compare](https://github.com/kubeflow/pipelines/blob/bdd0cbda294590bb962dfb32cdebf3fcf454fb62/frontend/src/pages/CompareV2.tsx#L118-L154)
both walk [200-row task pages](https://github.com/kubeflow/pipelines/blob/bdd0cbda294590bb962dfb32cdebf3fcf454fb62/frontend/src/lib/v2/RunTaskUtils.ts#L19-L33).
The [synthetic benchmark](https://github.com/kubeflow/pipelines/issues/14028#issuecomment-5691130312)
used mocked transport. At 2,000 tasks per run, one three-run comparison made
30 task-page calls and read 4,571,724 bytes of uncompressed JSON. Real wire
sizes, database cost and production browser latency remain unmeasured.

A second question is whether the graph must show one revision across all pages.
A position in an ordered list cannot guarantee that earlier and later pages
reflect the same execution. Reproduce the effect of concurrent writes and retries
on the displayed graph and agree on acceptable behavior with users of the API.

### Goals

1. Measure separate costs for initial load, unchanged polls and active updates.
2. Preserve graph navigation, task details and comparison results while reducing
   redundant work and bounding bytes and requests.
3. Determine whether a graph needs a consistent snapshot, incremental refresh,
   or both. Document how clients recover after retries, deletion and expiry.
4. If versioning is justified, bound storage and contention, authorize every
   page and keep rollout safe for existing readers and writers.

### Non-Goals

- A prerequisite for UI/API separation or for all metadata correctness fixes.
- Historical full-task/I/O reads, an unbounded audit log, or indefinite cursor validity.
- A watch/SSE transport in the initial API.
- Making existing bulk task updates atomic.
- Approval of grouped artifacts, cross-run search, or a lineage-subgraph API.
  Those retain separate owners and decisions below.

## Proposal

### Decision sequence

1. **Measure and share current reads.** [#14028](https://github.com/kubeflow/pipelines/issues/14028)
   records the deployed baseline. [#14040](https://github.com/kubeflow/pipelines/issues/14040)
   shares equivalent run and task queries, cancellation and polling within an
   authorized scope. Repeat the measurements. Sharing can eliminate duplicate
   work where consumers overlap. A single active view still walks every page.
2. **Test a smaller graph read.** Compare the shared baseline with a prototype
   returning current graph fields and loading selected details on demand.
   Preserve artifact navigation and compare results against the same fixtures.
   This experiment needs neither a journal nor a new persistent revision field.
   It provides no cross-page consistency guarantee.
3. **Decide what to ship.** Before comparing candidates, record numerical budgets
   for refresh latency, transferred bytes and database write overhead, plus the
   required behavior when pages span a retry. Stop at the simplest option that
   meets those criteria. A consistency failure alone warrants evaluating a
   pinned snapshot. Require separate evidence for replayable changes, such as
   repeated full refreshes exceeding budget after graph projection. Review the
   combined design below only if both capabilities are needed.

Publish results and the decision on [#14032](https://github.com/kubeflow/pipelines/issues/14032).
If a requirement is deferred, record its owner and the evidence that would
reopen the decision. The remaining versioned API and storage sections describe
a candidate for that review.

**Execution identity review.** Before adopting persistent revisions, define how the
backend authenticates reports and rejects writes from superseded attempts using
[#15516]. Preserve unknown identity for imports. A revision orders accepted changes.
It cannot establish their origin or prove that an observation is current. This
review can use local execution evidence and simulated failures.

Define how clients see the last accepted observation time and distinguish stale or
unavailable observations from a terminal task result. Keep authorized history readable
from durable state after target removal. These decisions gate the versioned design.
Baseline measurements, graph experiments and terminal write fixes can proceed now.

### Risks and mitigations

A busy run can serialize writers on its revision lock. Measure write latency and lock waits
during capture and bootstrap before enabling the capability. A missed writer or a restored
database can create a gap in history. Retire that capture epoch and rebuild the baseline
before serving new pages. A stale browser response can expose data after a scope change.
Partition caches by authorization scope and discard pending responses when that scope ends.

## Design Details

### Existing APIs and compatibility

Existing operations in `backend/api/v2/run.proto` include the following.

| Existing operation | HTTP binding / purpose |
| --- | --- |
| `GetTask` | `GET /apis/v2/runs/{run_id}/tasks/{task_id}` |
| `ListTasks` | `GET /apis/v2/runs/{run_id}/tasks` |
| `UpdateTask` | `PATCH /apis/v2/runs/{run_id}/tasks/{task_id}` |
| `UpdateTasksBulk` | `POST /apis/v2/runs/{run_id}/tasks:batchUpdate` |
| `FindCachedTask` | `POST /apis/v2/tasks:findCached` looks up the cache by namespace and fingerprint |

`backend/api/v2/artifact.proto` provides `ListArtifacts`, `GetArtifact`, and
`ListArtifactTasks` (`GET /apis/v2/artifact_tasks`). The relationship request
accepts one `IOType`. It has no direction predicate.

Keep these operations supported. Introduce additive protobuf fields and APIs,
regenerate Go/Python/TypeScript clients, and preserve the documented v2beta1
compatibility routes and generated aliases. New definitions belong only in
`backend/api/v2`. The frozen legacy descriptor remains a compatibility fixture.
Do not replace current task reads until server capability detection and
mixed-version tests exist.

### Proposed summary and change APIs

The combined candidate uses two unary RPCs and JSON HTTP bindings. A snapshot-only
design omits the change endpoint, changes cursor and replay journal. Keep snapshot
page tokens and refresh by starting a new pinned walk. Publish the replacement only
when all pages succeed. Test expiry, concurrent writes and consistent detail revisions
for both designs. Change replay, tombstone retention and incremental polling budgets
apply only to the combined design. The initial graph experiment promises neither.

| Proposed operation | HTTP binding | Response |
| --- | --- | --- |
| `ListTaskSummaries` | `GET /apis/v2/runs/{run_id}/task_summaries` | `tasks`, `run_summary`, `snapshot_revision`, `next_page_token`, final-page `changes_cursor` |
| `ListTaskChanges` | `GET /apis/v2/runs/{run_id}/task_changes?cursor=…` | ordered `changes`, `through_revision`, `next_page_token`, final-page `changes_cursor` |

A task summary contains task/run IDs, name/display name, parent/scope/iteration,
task type/state, timestamps, a bounded diagnostic summary, current executor
references, I/O-presence markers, `task_revision`, and execution-attempt identity.
It excludes parameter values, artifact metadata, pipeline specifications, and
full state history. At revision R, `run_summary` supplies the run ID, execution
state, accepted attempt ID when known, and task-finalization state. Changes to
these fields produce a run-summary record even when no task changes.

`GetTask` gains an output-only `task_revision` covering its full current
response. Today the [task store hydrates artifact relationships](https://github.com/kubeflow/pipelines/blob/bdd0cbda294590bb962dfb32cdebf3fcf454fb62/backend/src/apiserver/storage/task_store.go#L1043-L1069)
and the [handler separately loads child tasks](https://github.com/kubeflow/pipelines/blob/bdd0cbda294590bb962dfb32cdebf3fcf454fb62/backend/src/apiserver/server/run_server.go#L676-L696).
Read the task, hydrated I/O, child list and revision in one short consistent
transaction for the revisioned response. A selected detail can be newer than the
graph. Label it as current. Refresh through changes when supported or start
a new pinned walk.

#### Snapshot pagination

For a pinned snapshot, the first summary request captures committed revision R.
Pages use deterministic task-ID keyset order at R. Mutations during pagination
cannot change membership or values in that snapshot. Initially support whole-run summaries without
mutable-state filters, avoiding ambiguous delta filter-exit semantics.

Proposed initial limits are 500 rows and 1 MiB per response, with 15-minute cursor
validity. Benchmarks must validate defaults before approval. Individual summary
fields are bounded, and diagnostic truncation is explicit, so a single row cannot
cause a zero-progress page loop. Row/byte limits apply to both summary and change
pages. Bind opaque, integrity-protected tokens to the run, authenticated caller
and namespace scope, capture epoch, projection version, ordering, revision
bounds, expiry and last key. Every request, including continuations, uses the
existing `GetTask`/`ListTasks` run access check. In multi-user mode this requires
`pipelines.kubeflow.org` `runs.get` for the resolved run and namespace. Preserve
the existing single-user behavior. Check access before disclosing readiness,
token expiry or data. Send `Cache-Control: private, no-store` on caller-specific
HTTP pages and errors, including through compatibility adapters. Keep the
client's working view inside its authorized scope.

#### Change pagination and replay

The first change request captures a fixed upper watermark U and returns changes
after R through U. Later pages remain at U. Changes contain complete replacement
summaries or deletion tombstones, plus run-summary/attempt-transition records.
Clients stage pages in `(revision, ordinal)` order and ignore replayed records.
Publish the completed view and its durable cursor together after the final page.
A page break can split one transaction's records. Keep the last complete view
visible while collecting its replacement. An unchanged run
returns an empty page and fresh cursor. A lost response can be replayed without
losing or duplicating visible state. Work scales with changed data, subject to
pagination. Arbitrarily large changes do not fit into one response.

### Storage and consistency

One feasible implementation is a bounded, transactionally maintained
summary-version table plus change journal. Every task mutation increments its
task record revision. Mutations that affect a summary update its projection and
journal in the same database transaction as the canonical state. These include
task creation, pod publication, relevant relationship changes, deletion and retry
reset. A change to hydrated I/O advances the affected task revision even if the
other summary fields stay equal. Inserting, removing, reparenting or renaming a
child can change a parent's returned `child_tasks`. Advance each affected
parent's revision and emit its replacement summary in the same transaction.
The client can then invalidate a selected parent's details.

Allocate a monotonically increasing per-run revision under the run row lock,
using one documented run-before-task lock order. Existing bulk updates remain
individually committed.

Summary versions have validity intervals, allowing reads at R without keeping a
database transaction open across HTTP requests. Retain the last version visible
at the compaction floor plus later versions. Index snapshot lookup by
run/task/revision and journal reads by run/revision/ordinal. Each page validates
its retention floor and reads under one short consistent transaction. Run status
and summaries must come from the same revision boundary. Benchmark per-run
revision allocation contention and MySQL/PostgreSQL query plans before accepting
this design.

#### Retention, expiration, and deletion

History has finite age and byte/row quotas. Compaction can invalidate old cursors
explicitly. It must never silently skip changes. Return `FAILED_PRECONDITION`
with `google.rpc.ErrorInfo.reason=SNAPSHOT_EXPIRED` or `CHANGE_CURSOR_EXPIRED`,
requiring a fresh snapshot for the still-authorized caller. Invalid tokens return
`INVALID_ARGUMENT`. Quota exhaustion returns `RESOURCE_EXHAUSTED`.
The final HTTP error mapping must preserve these machine-readable reasons.

Keep the existing [upgrade pagination contract](https://github.com/kubeflow/pipelines/blob/bdd0cbda294590bb962dfb32cdebf3fcf454fb62/docs/operator-guides/pagination-recovery.md)
for incompatible listing tokens. During a full task walk, recognize
`kubeflow.org/PAGINATION_RESTART_REQUIRED` from the structured domain and reason,
discard the incomplete result and restart from page one at most once. A second
failure surfaces to the user. An expired change cursor requires a fresh snapshot.
Never append restarted pages to an older partial view.

A cursor remains usable only while the token is valid and the required history
is available. Publish the supported replay window and whether storage
pressure may shorten it before approving the defaults. Tombstones persist through
that window, and compaction must advance the applicable retention floor before
removing records still needed by an accepted cursor. Deleting a run makes
subsequent snapshot/change requests follow normal authorized not-found behavior.
These unary APIs do not create a stream that needs termination.

#### Accepted attempts and finalization

Use the shared opaque `run_attempt_id` and `task_attempt_id` contract owned by
[#15516](https://github.com/kubeflow/pipelines/issues/15516), coordinated with
[#14322](https://github.com/kubeflow/pipelines/issues/14322). A manual run retry
establishes a new accepted execution epoch and a revisioned reset before accepting
its task writes. Automatic task retries create a new `task_attempt_id` within the
existing `run_attempt_id`. They do not reset the whole run snapshot. Earlier
run-epoch writers are fenced transactionally. An in-progress pinned walk stays at
its original revision or expires explicitly.
A change reader crossing a run reset discards staged changes and starts a new
snapshot. A valid change cursor receives a reset record even if no new tasks
exist. An expired cursor follows the normal expiration path.

A failed retry claim can advance `RetryGeneration`. Keep this private fence
separate from public attempt identity. [#14322](https://github.com/kubeflow/pipelines/issues/14322)
owns durable run and Workflow reconciliation. The
[merged cancellation fix](https://github.com/kubeflow/pipelines/pull/15988)
reissues termination on a Workflow report. It does not establish that every
task has reported a final outcome.

Review the [ordinary single and bulk write guard](https://github.com/kubeflow/pipelines/pull/15008)
independently. A terminal run may still contain a running task after a lost
report. [Recorded executor recovery](https://github.com/kubeflow/pipelines/pull/15246)
and [recovery without a recorded executor](https://github.com/kubeflow/pipelines/pull/15733)
exercise different cases of [#14989](https://github.com/kubeflow/pipelines/issues/14989).
Test both against the guard, including late reports after retry. Agree on the
ordering before enabling immutable final snapshots. Either commit the outcome
before sealing or expose pending finalization until bounded, trusted
reconciliation completes. Fence by current attempt and verify pod UID whenever
available. Missing identity requires a separate trusted ownership check.
A run can be terminal while its task snapshot is still provisional.

The shared identity work adds authoritative namespace and attempt fields to
`TaskPod`, preserving `name`, `uid`, and the existing `type` field
(`UNSPECIFIED`, `DRIVER`, `EXECUTOR`). It owns backend verification, early regular
executor publication and its failure/retry policy, and explicit unavailable
historical identities. Preserve the importer's existing early publication.
When snapshots are active, publication advances `task_revision` even if state
remains RUNNING. Do not duplicate identity ownership or require snapshots for
backend log-source discovery. Imported records must not cause clients to guess
the UI namespace.

## Migration Strategy

For the journal candidate, distinguish offline conversion from live writes.
The [MLMD upgrade guide](https://github.com/kubeflow/pipelines/blob/bdd0cbda294590bb962dfb32cdebf3fcf454fb62/backend/src/apiserver/migration/mlmd/README.md#L1-L17)
allows read-only preflight and disposable rehearsals. Production legacy cutover
remains blocked. Legacy PostgreSQL installations stay on the previous release.
In a supported rehearsal, finish and verify offline task and relationship
migration before creating the snapshot baseline. If an offline conversion
can bypass active capture, disable affected reads and retire their epoch before
conversion. Rebuild and validate before serving again. Snapshot readiness
cannot authorize a production MLMD cutover.

Install transactional capture on every live writer. Bootstrap existing runs in
bounded, restartable batches with conditional projection upserts and journal
catch-up. Use only short watermark/finalization barriers, never a whole-run scan
while holding the run lock. Captured deletion/reset tombstones must defeat stale
bootstrap upserts. Retain capture history throughout bootstrap or explicitly
restart if compaction overtakes it. Publish a completed baseline watermark and
serve only revisions at or after it. Verify continuity before serving that run.
Namespace support can be advertised before every run is ready.

Capture has a persistent epoch identifying one uninterrupted history. It is
independent of the accepted execution attempt. Disabling public snapshot reads
can preserve the epoch if every writer continues capturing. Before admitting a
writer that can bypass capture, mark affected baselines unavailable and retire
that epoch. If continuity is uncertain after rollback or restore, start a fresh
epoch, verify all writers and rebuild the affected baselines before serving.
After recovery old tokens return the corresponding snapshot/change expiry reason
even if numeric revisions overlap. Define legacy-runtime attempt handling with
[#15516] and [#14322](https://github.com/kubeflow/pipelines/issues/14322) instead of assuming an omitted execution epoch is safe.
New history in [#14981](https://github.com/kubeflow/pipelines/issues/14981) is not a
blanket prerequisite for this contract or basic backend log access.

Use an independent, operator-controlled capability, provisionally
`task_snapshots.v1`. Advertise change replay separately if implemented.
A snapshot-only client must never require a changes cursor. The optional
[namespace capability registry](https://github.com/kubeflow/pipelines/issues/15519)
advertises support, version and limits for the caller and namespace. The first
authorized summary read determines readiness for that run. An incomplete baseline
returns `FAILED_PRECONDITION` with `ErrorInfo.reason=SNAPSHOT_NOT_READY` and a
bounded retry delay. [#14032] owns this response and can ship independently of the
registry. Preserve version negotiation for older servers without the registry.
Fall back to bounded polling on the existing task API only for a known disabled
or unsupported feature, or explicit per-run unavailability. An ordinary run
lookup failure follows the existing error path. Authorization failures clear the
affected view. Review the mixed-version window before implementation.
Disabling the optional capability may restore current task reads. It must not
restore infrastructure credentials removed by API/UI separation.

Follow [nonblocking database migration guidance](../../docs/agents/database-migrations.md).
Use additive tables/fields and bounded, restartable backfills. Preserve stored
values and support old readers/writers until capture/epoch enforcement activates.
Verify explicit supported DDL algorithms, bounded lock waits, replica coordination,
and recovery on populated MySQL and PostgreSQL. No blocking table-copy or
whole-table startup backfill is an acceptable fallback. Qualify the actual
populated 2.18 upgrade baseline and publish any irreversible activation conditions.
This proposal does not require a 2.17 backport or promise unrestricted rollback.

## Frontend Considerations

**Run Details.** Prototype the graph with task identity, parentage, scope,
iteration, state and timing. Fetch details when a user selects a node.
[Artifact selection](https://github.com/kubeflow/pipelines/blob/bdd0cbda294590bb962dfb32cdebf3fcf454fb62/frontend/src/lib/v2/DynamicFlow.ts#L564-L610)
also needs input groups and may follow a DAG output to its producing child.
Test both paths and collected list members. Bound detail requests to the
selection and its producer. A graph refresh must never fetch every task detail.

**Compare.** Keep the existing paged reads and share them with other consumers
that request the same data. Compare [deduplicates propagated artifacts by ancestry](https://github.com/kubeflow/pipelines/blob/bdd0cbda294590bb962dfb32cdebf3fcf454fb62/frontend/src/pages/CompareV2.tsx#L535-L567)
and [reads scalar values from artifact metadata](https://github.com/kubeflow/pipelines/blob/bdd0cbda294590bb962dfb32cdebf3fcf454fb62/frontend/src/pages/CompareV2.tsx#L644-L657).
Presence flags cannot supply those values. If comparisons still exceed their
budget, evaluate a bounded run-output query separately. Preserve metric names,
keys, values, plugin viewers and distinct producers. Reject a design requiring
one detail request per output task. Keep full and summary responses in separate
cache entries.

| Work | Tracking | Delivery boundary |
| --- | --- | --- |
| Snapshot APIs, capture, bootstrap, retention | [#14032](https://github.com/kubeflow/pipelines/issues/14032) | Activation consumes reviewed identity/finalization and all-writer capture. Its terminal guard remains independently deliverable. |
| Shared frontend queries | [#14040](https://github.com/kubeflow/pipelines/issues/14040) | Can close against current APIs before snapshots exist. Sharing and cancellation are useful independently. |
| Snapshot adoption | [#14028](https://github.com/kubeflow/pipelines/issues/14028) | Graph adoption follows the measured decision and shared queries. Other performance/hardening slices remain independently shippable. |
| Accepted attempts and executor identity | [#15516](https://github.com/kubeflow/pipelines/issues/15516) | Shared correctness contract independent of summary storage. |
| Lifecycle/finalization | [#14322](https://github.com/kubeflow/pipelines/issues/14322), [#14989](https://github.com/kubeflow/pipelines/issues/14989), [#15008](https://github.com/kubeflow/pipelines/pull/15008) | Coordinate the relevant snapshot invariant. Do not block all lifecycle fixes on the read model. |

Scope client caches to principal, namespace, run and capture epoch. Distinguish
snapshot revision, task revision and attempt. A same-scope cursor expiry or
transient refresh failure may keep the last authorized view visible with a
freshness indicator. Authentication or authorization failure, an identity or
namespace switch, or confirmed run deletion clears affected graph, detail and
cursor caches. Cancel outstanding requests and discard late responses from the
old scope. Preserve user selection during same-scope refresh, clear stale
errors after recovery and avoid duplicate effects on remount.

## Adjacent Read Models with Separate Decisions

The following designs retain their existing owners. They are not requirements
to close [#14032] or complete UI/API separation.

### Relationship selectors and conditional lineage

[#15522](https://github.com/kubeflow/pipelines/issues/15522) owns extending
`ListArtifactTasksRequest` with `repeated IOType types` and optional
`PRODUCER|CONSUMER` direction. Preserve old `type`. Because it is a non-optional
proto3 enum, only a non-UNSPECIFIED value counts as a selected legacy filter.
Reject combinations of active legacy `type`, nonempty `types`, and explicit
`direction`. Omitted/default legacy enum values do not conflict with new
selectors. Retain artifact/task/run IDs and key filters, namespace authorization,
stable pagination, and explicit unknown-type behavior. This removes the
four-request producing-relationship lookup without requiring snapshot storage.

A purpose-built lineage-subgraph API remains separately designed. The existing
bounded neighborhood UI remains valid. Before closing [#15522], explicitly accept,
defer, or transfer its retained lineage requirements. A selector-only delivery
must not silently erase them.

### Grouped artifacts and task discovery

[#14041](https://github.com/kubeflow/pipelines/issues/14041) owns proposed
`ListArtifactGroups` and group-member reads after choosing pipeline/workspace
equivalents and multi-producer/imported/orphan semantics.
[#14301](https://github.com/kubeflow/pipelines/issues/14301) owns namespace-scoped
`SearchTasks` and, separately, an authorized legacy-execution mapping lookup.
Only legacy-link resolution consumes
[#14029](https://github.com/kubeflow/pipelines/issues/14029)'s execution mapping
scoped to the source installation. Native search does not wait for historical import.
Neither feature should scan runs/artifacts in the browser. Final routes,
selectors, authorization, bounds, and representations require their own API
review and retained tests. These names do not establish approved schemas.

## KFP Local Considerations

The summary contract describes domain tasks and accepted attempts, not mandatory
Kubernetes pods. A runtime without pods must represent that absence explicitly.
Any future local backend advertising the capability must satisfy the same
revision, pagination, and capture semantics, with storage-engine-specific tests.
This proposal does not require the current local experience to adopt new task
storage or block the separate
[KFP Local proposal](https://github.com/kubeflow/pipelines/tree/main/proposals/15214-kfp-local).

## Test Plan

- [x] The author understands component owners may require additional tests before
  implementation is accepted.

The first experiment covers query sharing, cancellation, current pagination
recovery, selected detail and comparison parity. Journal, capture and bootstrap
tests apply only if that design proceeds. Aggregate coverage remains unmeasured.

### Unit and contract tests

- Verify projection completeness, full-I/O-only revision invalidation, stable
  ordering, explicit diagnostic truncation, and progress at row/byte bounds.
- Encode/decode tokens. Reject tampering, mismatched run/caller scope, unknown
  projection versions, invalid selectors, and unsupported version combinations.
  Preserve machine-readable expiration reasons through gRPC/HTTP/client adapters.
- Split a revision across pages, drop and replay the last response, then restart
  the client. Verify both the visible view and its durable cursor advance together.
- Verify frontend query sharing, cancellation, refetch recovery, preserved user
  state, keyboard/focus behavior, and meaningful unavailable states.

### Integration and migration tests

- Race snapshot/change pages with writes, full I/O updates, deletion, compaction,
  and retry. Cover summary expiry, change expiry, authorization revocation,
  retention pressure, run deletion, and executor publication during a component.
- Add, remove or move a child and change hydrated artifact I/O during a detail
  read. Check every affected parent or task receives a changed revision and each
  returned detail matches its revision without mixing old and new fields.
- Test manual/automatic retries independently, failed retry claims, stale-epoch
  writes, pod-name reuse with different UIDs, and explicit unavailable historical
  identity. Cover the chosen terminal sealing/reconciliation ordering.
- Rehearse a disposable MLMD conversion and verify snapshot counts, links
  and selected task I/O against migrated canonical rows. Interrupt conversion
  and verify that incomplete runs never advertise readiness.
- Race bootstrap with creation/deletion/reset, interrupt and resume batches,
  overtake capture retention, and prove the published baseline is gap-free.
  Disable reads with capture active, then introduce an uncaptured write during a
  rollback. Verify a rebuilt baseline includes it and rejects the old cursor
  even when revision numbers overlap.
- Exercise two tenants, authorized read-only and write-capable principals under
  the deployed RBAC, and unauthorized callers. Cursor possession and forged
  identity/namespace fields must not grant access. Revoke access or switch
  namespace between pages and during a detail fetch. Verify the old view clears
  and a delayed success cannot repopulate the cache.
- Run populated MySQL/PostgreSQL upgrades with concurrent reads/writes, competing
  replicas, bounded lock contention, interruption and rollback. Capture actual
  generated DDL and latency during migration. Inspect query plans and verify
  stored-value preservation. SQLite/empty-schema results are insufficient.
- Test capability detection, per-run bootstrap readiness, old/new UI/API/client
  combinations, bounded-polling fallback, and disabling optional adoption.

Exercise a retry with delayed reports and two simulated targets with identical Pod names.
Reject reports from the wrong target or generation without changing the task or advancing
its revision. Disconnect the bound target during pagination. Verify that readers retain
the last accepted state with a freshness indication and never infer completion from
silence. Retire the target and repeat authorized and denied historical reads without
contacting it.

### End-to-end and scale tests

For each candidate, use a production UI build and SDK clients against the same
deployed API, database and authorized fixtures. Include nested loops, heavy
artifacts, a retry between pages and slow responses that exceed the ten-second
refresh interval. Record compressed bytes, p50/p95 latency, overlapping requests
and detail request counts. Measure
initial loads and unchanged/changing refreshes at 100/1,000/2,000/10,000 tasks and
2/5/10-run comparisons: request counts, response bytes, refresh latency, rows
scanned, per-run lock contention, browser render time, cancellation, and bounded
memory. Compare each result with the predeclared budgets. Verify task detail,
graph navigation and comparison parity, including scalar and classification
outputs. Record any page inconsistency independently of latency.

Implementation PRs retain test names and CI evidence. Regeneration follows the
[canonical v2 API guide](../../docs/agents/generation.md), including
`make -C backend/api API_VERSION=v2 generate`, SDK-owned Python client generation,
and `frontend`'s `npm run apis:all`. New HTTP representations need matching route
and error-contract tests.

## Graduation Criteria

1. **Experiment complete.** Publish baseline, shared-query and graph-projection
   results. Record the accepted consistency requirement and decision to stop,
   evaluate snapshots alone or pursue snapshots with incremental reads.
2. **Selected design ready for implementation.** Review only the schemas,
   authorization, limits and migration work needed for the chosen option.
   Both versioned options require reviewed attempt and finalization semantics.
   A journal additionally requires evidence for incremental reads and a feasible
   nonblocking capture plan.
3. **Capability enabled.** Pass the applicable isolation, consistency, upgrade,
   rollback and scale tests. Verify published limits and readiness.
4. **Frontend adoption complete.** Verify the agreed latency and resource budgets
   on Run Details and preserve comparison behavior and selected task details.

Adjacent relationships/grouping/search graduate through their own tickets. None
of these criteria redefine completion of the mandatory [#14668] separation work.

## Decisions Required Before Implementation

Use the applicable repository `OWNERS` files for review. The handles below
reflect the December source baseline. Component ownership determines who reviews
each implementation.

| Scope | Repository owner path and approvers |
| --- | --- |
| Backend API, runtime and database | [backend/OWNERS](../../backend/OWNERS): @chensun, @hbelmiro, @mprahl, @nsingla, @alyssacgoins. This covers canonical `backend/api/v2`. Root `api/OWNERS` covers a different directory. |
| Frontend queries, cache and adoption | [frontend/OWNERS](../../frontend/OWNERS): @chensun, @HumairAK, @jeffspahr, @manaswinidas, @alyssacgoins. |
| Python SDK/client compatibility | [sdk/OWNERS](../../sdk/OWNERS): @chensun, @mprahl, @alyssacgoins. |
| Deployment, RBAC and capability configuration | [manifests/OWNERS](../../manifests/OWNERS): @chensun, @HumairAK, @juliusvonkohout. |
| Proposal approval and release coordination | [OWNERS](../../OWNERS): @alyssacgoins, @chensun, @droctothorpe, @hbelmiro, @HumairAK, @jeffspahr, @mprahl, @zazulam. |

| Decision | Proposed default | Review routing |
| --- | --- | --- |
| Need for versioning | Agree on graph consistency and budgets before the experiment. Require separate evidence for snapshot pinning and change replay. | [frontend/OWNERS](../../frontend/OWNERS), [backend/OWNERS](../../backend/OWNERS). |
| Routes, RPCs, field types and clients | Canonical v2 additive operations above. Reserve field numbers and approve HTTP schemas/error mappings and compatibility fixtures. | [backend/OWNERS](../../backend/OWNERS), with [sdk/OWNERS](../../sdk/OWNERS) and [frontend/OWNERS](../../frontend/OWNERS) for generated clients. |
| Summary/detail merge behavior | Current `GetTask` plus output-only revision. Approve stale/newer detail presentation without implying historical I/O. | [backend/OWNERS](../../backend/OWNERS), [frontend/OWNERS](../../frontend/OWNERS). |
| Accepted attempt identity and legacy writers | Consume [#15516]. Coordinate retry reset, legacy epoch handling, and legal terminal/finalization writes. | [backend/OWNERS](../../backend/OWNERS). |
| Storage, write amplification and capture | If replay is justified, test a version table and journal with per-run revision allocation and validate contention, lock order and every mutation path. | [backend/OWNERS](../../backend/OWNERS). |
| Cursor, page and retention bounds | Provisional 500 rows, 1 MiB and 15 minutes. Approve lifetime versus compaction/quota guarantees and retry behavior from tests. | [backend/OWNERS](../../backend/OWNERS), [frontend/OWNERS](../../frontend/OWNERS). |
| Bootstrap and activation | Qualify conditional backfill, capture-epoch invalidation and the per-run `SNAPSHOT_NOT_READY` response with old/new clients and writers. | [backend/OWNERS](../../backend/OWNERS), [frontend/OWNERS](../../frontend/OWNERS), [manifests/OWNERS](../../manifests/OWNERS) for activation controls. |
| Authorization and scope | Recheck existing domain read authorization on every page. Approve cursor scope, revocation behavior and deployed RBAC coverage. | [backend/OWNERS](../../backend/OWNERS), [manifests/OWNERS](../../manifests/OWNERS). |
| Compatibility and rollback | Set the supported mixed-version window and activation conditions. Disable optional reads without restoring retired UI infrastructure access. | [OWNERS](../../OWNERS), [backend/OWNERS](../../backend/OWNERS), [manifests/OWNERS](../../manifests/OWNERS), with SDK/frontend compatibility review above. |
| Separate relationship/discovery designs | [#15522], [#14041](https://github.com/kubeflow/pipelines/issues/14041) and [#14301](https://github.com/kubeflow/pipelines/issues/14301) retain their own schemas and acceptance. Adoption of this proposal does not approve those APIs. | [backend/OWNERS](../../backend/OWNERS), [frontend/OWNERS](../../frontend/OWNERS), through each separate issue/design review. |

Acceptance as a draft does not declare the feature implementable or relax any
existing issue's compatibility, authorization, retention, or migration criteria.

## Drawbacks

Versioned summaries and capture add storage, cleanup, write amplification, and
coordination cost. A per-run revision lock may contend on large, active runs.
Retain the design only if measured costs are acceptable. Cursor recovery and
mixed-version activation add client and operational complexity.

## Alternatives

Current task APIs with bounded polling and independently improved query sharing
remain a valid baseline. A current-only summary could reduce bytes
but would not alone provide stable multi-page snapshots or replay. A watch/SSE
API might reduce polling, but adds transport/lifecycle questions and must still
solve finite retention and resumption. It is deferred. Holding a database
transaction across client pages or retaining an unbounded journal is not the
proposed solution.

## Implementation History

- 2026-11-10: Initial metadata API design drafted within KEP-14668.
- 2026-11-11: Reviewed capture, retry, dependency ordering and terminal-finalization
  semantics alongside implementation ownership.
- 2026-11-18: Split into this independently reviewed proposal under existing
  [#14032] and preserved optional relationship/discovery ownership and implementation
  test/decision requirements. No implementation or release graduation is claimed.
- 2026-12-11: Added baseline and graph experiments before storage selection,
  separated comparison reads and covered migration and pagination recovery.

[#14032]: https://github.com/kubeflow/pipelines/issues/14032
[#14668]: https://github.com/kubeflow/pipelines/issues/14668
[#15516]: https://github.com/kubeflow/pipelines/issues/15516
[#15522]: https://github.com/kubeflow/pipelines/issues/15522
- 2026-12-11: Added execution identity and observation freshness to the versioning decision.
