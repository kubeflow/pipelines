# KEP-14668: Backend API contracts and UI separation

- **Status:** Proposed for architectural review. Implementation decisions are tracked per operation.
- **Author:** Jeff Spahr (@jeffspahr)
- **Tracking issue:** [#14668]
- **Target:** Incremental delivery on `main` for 3.0
- **Baseline:** [December 11 source](https://github.com/kubeflow/pipelines/commit/b1a5ba6c0207c4a186175dc42a89257f7ab79786).
  Pinned links identify reviewed behavior. Relative links open the proposal tree.

## Contents

- [Summary](#summary)
- [Motivation](#motivation)
- [Proposal](#proposal)
- [Design Details](#design-details)
  - [API change inventory](#api-change-inventory)
  - [First milestone](#logs-and-source-identity)
  - [Artifacts](#artifact-content-api-and-storage-authority)
  - [Viewers](#viewer-lifecycle-and-proxy-sessions)
  - [Deployment information](#bootstrap-capabilities-and-rollout)
- [Ownership and dependencies](#implementation-ownership-and-dependencies)
- [Migration](#migration-strategy)
- [Frontend](#frontend-considerations)
- [KFP Local](#kfp-local-considerations)
- [Tests](#test-plan)
- [Graduation](#graduation-criteria)
- [Decisions](#decisions-required-before-implementation)
- [History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Related work](#related-work)

## Summary

A user should be able to open a run, read logs, inspect artifacts and launch a viewer
when the production UI has no Kubernetes permissions, storage credentials or direct
network path to those services. The browser and Node/Express server use authenticated
KFP APIs. Backend services authorize each operation and resolve the resources it needs.

The first milestone is run-bound log access in [#15553]. Test the entire path from
Run Details to the returned bytes. Use the result to retire the UI log reader and
repeat that process for other operations. Each migration includes its UI changes,
compatibility tests and a record of privileges still needed by other consumers.

The [control plane proposal][control] describes how runs can outlive their execution
clusters. This KEP implements its proposed Phase 1 for core reads and goes on to remove
the UI's remaining infrastructure access. Both steps can ship on a single cluster.

## Motivation

The [UI server][routes] can use a Pod name, an artifact location or a viewer request
to reach infrastructure. The API server already has the run and caller context needed
to evaluate many of those requests. Maintaining both readers makes it possible for an
authorization failure, an archive fallback or a configuration change to behave differently
depending on the route a client chose.

### Goals

- Give the browser, SDK and HTTP clients the same authorization and resource identity
  checks for equivalent operations, including legacy routes.
- Preserve supported standalone, multi-user and historical reads, base paths and viewer URLs.
- Make removal of each direct dependency observable in deployed tests.

### Non-Goals

A new event browser, a public retry-history API, aggregate log downloads, a universal
capability registry and a versioned task read model can ship independently. This proposal
keeps the existing UI framework and leaves multi-cluster orchestration out of scope.

## Proposal

A frontend request can identify a KFP resource. Only an authenticated backend operation
may turn that request into infrastructure access.
The UI can serve assets, render results and forward requests. Each backend operation
owns its policy, credentials, limits and compatibility behavior.

```mermaid
flowchart LR
  Browser --> UI[UI assets and authenticated forwarding]
  UI --> API[KFP API]
  SDK --> API
  API --> Logs[Run log reader]
  API --> Content[Artifact content service]
  API --> Viewers[Viewer service]
  Logs --> K8s[Kubernetes]
  Logs --> Store[Object storage]
  Content --> Store
  Viewers --> K8s
```

A service may run inside the API server or behind an authenticated internal hop. A
namespace-local receiver must authenticate the calling service and enforce the original
caller's authorized operation and resource scope. Moving a receiver to a new image
alone does not establish that boundary.

### User Stories

- A run viewer can read available executor logs and tell when only driver logs remain.
- An artifact reader can preview an authorized output without learning storage credentials.
- An operator can upgrade one capability, test it with the UI's access denied and recover
  from a failed rollout without reopening an unauthorized path.

### Risks and Mitigations

An API with broad credentials can expose unrelated resources. Check the actual target,
limit each service account and credential, and test a second tenant with similar names.
A mixed-version rollout can restore an old reader. Switch explicitly per deployment or
namespace, preserve the previous configuration for recovery and fail closed after activation.

## Design Details

### API change inventory

| Existing operation | First change | Completion evidence |
| --- | --- | --- |
| Run/node logs | Qualify [#15553] under [#15517] using the existing log route. | Authorized bytes flow through the backend with direct UI log access denied. |
| Artifact reads | Serve a registered producer preview by ID under [#14031]. | Both the API and receiver deny foreign objects. Repeat for every supported read. |
| TensorBoard | Move existing operations, proxy and signing bootstrap under [#15518]. | Existing sessions and supported launch paths work without UI Kubernetes or signing privileges. |
| Pod info and events | Inventory callers and decide each route under [#15520]. | Migrate supported callers or complete documented retirement. The new view in [#10740] is independent. |
| Deployment metadata | Replace UI metadata lookups under [#15519]. | The UI starts with optional display values absent and no infrastructure lookup. |

Use existing APIs where they meet these tests. For additions, review canonical v2
bindings, compatibility for v2beta1 and generated clients with the first consumer.
Document byte streams, cancellation and WebSocket behavior separately from typed controls.

### Shared identity, authorization and error contracts

Derive user identity from a trusted ingress. Authenticate service hops separately, strip
untrusted identity headers and check the caller on each operation. Resolve namespace,
run, source and object membership from trusted evidence. Reject ambiguous ownership.
In standalone mode bind the local principal to the configured installation. A caller
cannot select this principal by sending a header.

Resolve three facts independently on the backend.

- **Ownership.** Authenticate the caller and check current tenant and resource permissions.
- **Execution.** For live reads, resolve the run's immutable execution binding and verify
  the task attempt and resource identity within that target. Existing local runs retain
  their original installation. A missing or unreachable target never selects another
  cluster. Target placement at submission conveys no read authority.
- **Storage.** Resolve durable outputs through a separately authorized allocation.
  Recheck current access even when the original execution infrastructure is gone.

Prefer run, task and optional attempt IDs for new operations. For example,
`GET /apis/v2/runs/{run_id}/tasks/{task_id}/logs` could expose task logs without
requiring a Pod name. Retain the existing run/node route as a checked adapter. The
backend resolves the source for both routes. A target outage alone cannot trigger
fallback. The caller can still request an independently authorized archive directly.

For retained diagnostics, expose task state, events and the last observation time.
Distinguish a failed task from stale observations, an unreachable target and retired
infrastructure. Keep Kubernetes details optional. Preserve existing warnings and
apply the same checks to legacy routes. These rules require no new placement API.

#### Caller permissions

| Operation | Required check |
| --- | --- |
| Logs and legacy run artifacts | Existing `runs.readLog` or `runs.readArtifact` plus resource binding. |
| Registered content | Artifact metadata access and proposed `artifacts.readArtifact` plus object authority. |
| Historical content | Check current content permission and object authority when resolving and reading. |
| Retained diagnostics | Check run access and proposed `runs.readDiagnostics` for both status and events. |
| Viewer | Check the corresponding viewer verb and every input on creation, open and renewal. |

Qualify read access for view, edit and admin roles and mutations for edit and admin.
Map existing custom roles explicitly with opt-in bindings. Test metadata-only users and
revoked permissions before enabling new verbs. Retain equivalent protection on aliases.

#### Service account permissions

Give the log service only the Pod and log reads and archive access it uses. Grant the
content resolver access to named configuration and scoped credentials. Restrict viewer
management and key initialization to their own service accounts. Review any additional
cluster-level access separately. Remove obsolete permissions from the UI as consumers move.

#### Audit and metrics

Record operation, actor, authorized resource, decision, bytes, duration and completion
reason in protected audit records. Count denials, incomplete responses, cancellations and
renewal failures using bounded metric labels. Exclude content, credentials, signed URLs,
private endpoints and raw storage keys from diagnostics and metrics.

#### Shared error vocabulary

Before sending bytes, distinguish denial, missing data, expiry, unsupported operations,
invalid input, temporary failure and rate limiting without disclosing foreign resources.
After streaming begins, signal interruption and stop. A client must never append a second
source to a partial result. Preserve request cancellation through every hop.

Set `Cache-Control: private, no-store` before validation in Go and again after response
header filtering in Node, including local errors. Authorize before range, conditional
and cache responses. Bound time, bytes, concurrency and buffering. For active content
and log reads, test renewal at ten seconds against a 15-second authorization lease.
Cancel stalled I/O and discard queued data on denial or expiry.

### Logs and source identity

**Milestone 1: qualify [#15553].** The existing [Go reader][reader] checks the live
Pod's run label, sends imported history directly to the archive and guards against
fallback after writing bytes. The [Node server][routes] also has a direct reader and
a `STREAM_LOGS_FROM_SERVER_API` proxy. The [browser][browser-logs] can try an executor
log artifact and driver logs after a failed Pod request.

1. Verify the original caller's `runs.readLog`, persisted workflow and namespace, and
   trusted live Pod identity. Bind archive keys to the operator-approved run scope.
   Imported history must never resolve a live Pod in the destination cluster. Exercise
   remapped IDs, reused names, missing Pods and custom archive layouts in two tenants.
2. Treat the PR's archive-context response and Node reader as transitional.
   Have the backend serve bytes through the existing run/node route. Keep archive policy
   in one backend implementation. Test standalone and multi-user modes, configured
   container names, Workflow and configured archive fallback, and legacy URL prefixes.
3. In Run Details, permit an independently authorized alternate source only on an
   explicit availability result before any bytes arrive. Denial, failed authorization,
   cancellation and partial delivery stop the sequence. Label driver output distinctly.
   Verify the artifact and driver paths as well as the primary request.
4. Deny direct UI Pod, Workflow and archive access for this flow. Prove successful
   live and archived reads, denied cross-tenant reads and cancellation from the browser.
   Remove the direct reader and record any shared privileges still needed elsewhere.

The first step establishes the authorization baseline. Completing the log cutover
requires all four steps. Keep [archived JSON handling][json-fix] and backpressure tests.
If trusted execution evidence is insufficient, restrict that path until the required
binding exists. [#15516] owns accepted attempt identity and early executor publication.
New source discovery, history and tail-and-follow can follow the existing read path.
Never infer an accepted attempt from a retry claim. Imported history may lack attempt IDs.

### Artifact content API and storage authority

Start with [the existing registered preview][preview]. Under [#14031], use the artifact ID
to authorize the exact producer sidecar on the backend. Test both producer layouts,
bounded decoding, fresh standalone and profile installs and a denied second tenant.
Prove the UI can display it without storage credentials or Kubernetes access.

Prefer a durable allocation owned by the control plane. A grant records operator
approval for that allocation. Its representation remains open. Kubernetes resources
may supply configuration, but retiring an execution cluster must leave the evidence
and access path available independently of its Secrets, namespace and API server.
Compare protected configuration, a durable database reservation and a Kubernetes resource
using the same preview tests. Evaluate concurrent allocation, overlap, revocation,
recovery, auditability and standalone privileges. If using a CRD, compare an operator
namespace and cluster scope before adding permissions.

- Bind installation and namespace UIDs, approved audience, endpoint, bucket, exact object
  or delimited prefix, operations and credential. Intersect caller, grant and storage
  permissions. Metadata, a URI, a writable ConfigMap or a shared key cannot prove ownership.
- On fresh installs reserve the dedicated standalone root or private profile prefix before
  activation. Map the standalone empty namespace to the installation. Shared roots need
  explicit policy. For existing installations, inventory and shadow-check historical
  scopes, adopt verified allocations in place and keep unresolved reads denied.
- On namespace recreation allocate a disjoint prefix. Reconcile launcher and Argo writer
  paths, credentials and listing policies together. Revoke the previous grant, preserve
  old objects under retention and require separate authority for historical access.

Qualify the design by archiving a log and artifact, removing access to the execution
cluster and reading both through the backend. Preserve original allocation evidence
and check current permissions. A new namespace with the same name inherits no access.
Repeat after revocation. Use a simulated retirement in single-cluster tests.

#### Serving behavior and proposed bounds

Authorize the canonical key and actual endpoint, including redirects. Preserve
[redirect constraints][redirects]. Test preview output, decompressed input, deadlines and
admission independently of bulk transfers. [#14031] owns the proposed limits, range
semantics, legacy JSON/base64 reads, raw and tar.gz downloads, supported volumes and
historical locators. Use short-lived caller-bound references only where IDs are absent.
Directory browsing and new archive formats can follow existing client needs.

### Viewer lifecycle and proxy sessions

Move supported create, inspect, delete and proxy operations to [#15518]. Bind each runtime
to an immutable profile and exact authorized source set. Replace the runtime when inputs
or profile change. Isolate viewer origins, cookies and WebSockets, protect mutations
against CSRF, and close revoked sessions within a tested bound. Retain supported
non-run contexts and customization through reviewed profiles.

Check viewer support for the requested runtime and source before launch. Document
legacy-only combinations and return an explicit unsupported result elsewhere.
Never redirect a launch to the local cluster to compensate for missing support.

[The rolling upgrade policy][rolling] requires existing installations to complete shared-key
adoption through 2.18. Fresh installations are exempt. Preserve the Secret and verify
rollback, rotation and mixed replicas. Move the signing-key Job and its scoped permissions
out of the frontend image before pruning dependencies.

### Bootstrap, capabilities and rollout

Replace optional cluster and project metadata with operator-supplied display values.
Omit unavailable values. Expose backend version, mode and only the capability information
a client needs to choose a supported path. Scope hints to the caller and namespace.
Enforce access at the operation. Keep process liveness separate from feature availability.
Allow configuration or an authenticated backend response to supply these values
without cluster-local DNS, metadata services or Kubernetes discovery. The first log
test needs no registry.

## Implementation ownership and dependencies

**Milestone 1. Run-bound authorization.** Qualify [#15553] under [#15517] and [#15520].
Begin the denied-access harness in [#15521].

**Milestone 2. Core reads (control plane Phase 1).** Finish backend log delivery and
browser cutover. Start [#14031] with a registered preview and expand to supported reads.
Use [#15520] and [#15521] to demonstrate run details, logs, artifacts and retained
diagnostics with direct UI Kubernetes and storage access denied for those flows.
Record any isolated legacy paths. Passing this test leaves [#14668] open.

**Milestone 3. Complete separation.** [#15518] can proceed in parallel once each viewer
source has reviewed authority. [#15519] replaces infrastructure discovery as consumers
migrate. [#15520] accounts for every route and consumer. [#15521] removes remaining
shared dependencies and verifies the graduation criteria below.

**Later multi-target qualification** belongs to Phase 3 of the [control plane proposal][control].
Repeat reads with identical namespace, Workflow and Pod names on two targets. Disconnect
one and verify no read crosses targets. This test does not gate single-cluster graduation.

Blockers on GitHub govern completion. A team can ship each browser and server change
with its backend operation. A feature still using the same credential must be recorded
before the deployment removes it.

## Migration Strategy

Capture existing behavior first. Deploy compatible backend support, compare allowed and
denied outcomes, then enable the client per namespace. Validate older clients, partial
deployment and failed backend requests. Roll back only to a version enforcing the same
boundary, or disable the affected operation. Document unsupported configurations.

Test a populated 2.18 upgrade in a disposable rehearsal. Follow the
[migration qualification rules][migration] before production activation. The rolling
UI policy and the database cutover have separate requirements.

## Frontend Considerations

### Frontend server responsibility inventory

| Surface | Required outcome |
| --- | --- |
| Browser and Node | Keep rendering, static/index serving, base paths, navigation, login, health, version and authenticated transport. Start without initializing infrastructure clients. |
| Forwarding | Preserve CRUD, multipart uploads, remote URLs, pipeline specs and transfer bytes. Keep workflow routes denied and `/_proxy/*` returning 410, including decoded and prefixed paths. |
| Log and artifact handlers | Forward protected responses. Remove Kubernetes access, storage SDKs, launcher parsing, credential selection and volume host-Pod lookup as backend readers take over. |
| Pod info and events | Check external consumers of `/k8s/pod` and `/k8s/pod/events`. Preserve existing warnings. Migrate supported routes with run-bound checks or document deprecation, notice and retirement. |
| Viewers and metadata | Forward viewer requests to the backend and remove metadata-service calls. |
| Other image consumers | Relocate the profile controller's namespace receivers and the signing-key Job with separate images, configuration and scoped service accounts. |

## KFP Local Considerations

Local SDK execution needs no cluster, receiver or viewer service. Keep local files and
local execution behavior intact. Running the UI locally against a remote KFP installation
uses the remote API and follows the same authorization checks.

## Test Plan

### Prerequisite testing updates

Capture a route matrix with the caller, namespace, expected response, fallback and
privileges used. Include direct and proxied modes, legacy aliases and non-root base paths.

### Unit and contract tests

Cover identity forwarding, state and source binding, canonical object selection, error
mapping, cache headers, cancellation and bounded reads. Verify legacy clients and
generated controls against reviewed schemas.

### Integration tests

Run two namespaces with similar resource names. Test revoked access, recreated namespaces,
missing sources, forged metadata, stale credentials and failed renewals. Verify backend
and receiver decisions agree. Exercise signing-key rotation and interrupted upgrades.

### End-to-end and scale tests

Drive the production browser and direct API clients through the same fixtures. Inspect
requests after denial, test slow consumers and concurrent previews, and record peak
memory, latency and limits. Verify the deployed service account, mounts, image contents
and denied egress in both installation modes.

## Graduation Criteria

- Each supported operation passes equivalent allow, deny and recovery tests through
  both the UI and backend. Retired routes have a documented disposition.
- The production UI has no Kubernetes workload privileges, mounted storage secrets,
  unnecessary service-account token or direct infrastructure egress. Any projected
  forwarding token is restricted to the backend audience.
- Both installation modes pass denied-access tests, upgrade rehearsal and rollback.
  Publish supported versions, residual service permissions and recovery instructions.

## Decisions Required Before Implementation

| Reviewers | Decision |
| --- | --- |
| [Backend](../../backend/OWNERS) and [frontend](../../frontend/OWNERS) | Agree on backend ownership, the log milestone and the availability results that allow fallback. |
| Backend and [manifests](../../manifests/OWNERS) | Evaluate grant representations using the preview and approve per-operation permissions before deployment. |
| Frontend and deployment owners | Confirm route consumers, retirement notices, supported versions and upgrade evidence before each cutover. |

## Implementation History

- 2026-11-10: Proposed the initial inventory and API boundary.
- 2026-11-11: Added frontend server and shared image responsibilities.
- 2026-11-18: Separated [versioned task reads][tasks] and documented compatibility constraints.
- 2026-12-11: Selected run-bound logs as the first milestone and narrowed the required work
  to existing operations, route disposition and privilege removal.
- 2026-12-11: Distinguished core reads, complete separation and later target qualification.

## Drawbacks

Backend services take on streaming load and deployment complexity. Parallel readers
temporarily increase the test surface. Put a retirement condition on each adapter
and measure backend resource use before enabling it widely.

## Alternatives

Keeping infrastructure access in Node preserves two authorization implementations.
Removing every handler at once makes mixed-version recovery difficult. Designing all
new APIs up front ties existing users to features they do not yet use. Incremental
migration lets each operation prove parity before its old path is removed.

## Related Work

[Task snapshots][tasks], [run-wide logs][aggregate] and [log archives][zip] have separate
delivery schedules. The [November design notes][notes] retain candidate schemas and
numerical defaults for comparison. The current issue for each operation owns its
implementation decisions.

[control]: https://github.com/jeffspahr/jeffspahr-pipelines/pull/1

[routes]: https://github.com/kubeflow/pipelines/blob/b1a5ba6c0207c4a186175dc42a89257f7ab79786/frontend/server/app.ts#L246-L407
[reader]: https://github.com/kubeflow/pipelines/blob/b1a5ba6c0207c4a186175dc42a89257f7ab79786/backend/src/apiserver/resource/resource_manager.go#L1709-L1778
[browser-logs]: https://github.com/kubeflow/pipelines/blob/b1a5ba6c0207c4a186175dc42a89257f7ab79786/frontend/src/components/tabs/RuntimeNodeDetailsV2.tsx#L617-L699
[preview]: https://github.com/kubeflow/pipelines/blob/b1a5ba6c0207c4a186175dc42a89257f7ab79786/frontend/server/handlers/artifact-preview.ts
[migration]: https://github.com/kubeflow/pipelines/blob/b1a5ba6c0207c4a186175dc42a89257f7ab79786/backend/src/apiserver/migration/mlmd/README.md#production-cutover
[notes]: https://github.com/jeffspahr/jeffspahr-pipelines/blob/a1f73ab8a8cfff3af0e743bf6ed59f3d1067bc62/proposals/14668-api-ui-separation/README.md
[rolling]: https://github.com/kubeflow/pipelines/pull/15242
[redirects]: https://github.com/kubeflow/pipelines/pull/15959
[json-fix]: https://github.com/kubeflow/pipelines/pull/15506
[tasks]: https://github.com/kubeflow/pipelines/pull/15774
[aggregate]: https://github.com/kubeflow/pipelines/issues/14987
[zip]: https://github.com/kubeflow/pipelines/issues/14986
[#10740]: https://github.com/kubeflow/pipelines/issues/10740
[#14031]: https://github.com/kubeflow/pipelines/issues/14031
[#14668]: https://github.com/kubeflow/pipelines/issues/14668
[#15516]: https://github.com/kubeflow/pipelines/issues/15516
[#15517]: https://github.com/kubeflow/pipelines/issues/15517
[#15518]: https://github.com/kubeflow/pipelines/issues/15518
[#15519]: https://github.com/kubeflow/pipelines/issues/15519
[#15520]: https://github.com/kubeflow/pipelines/issues/15520
[#15521]: https://github.com/kubeflow/pipelines/issues/15521
[#15553]: https://github.com/kubeflow/pipelines/pull/15553
