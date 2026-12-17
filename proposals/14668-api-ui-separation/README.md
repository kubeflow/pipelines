# KEP-14668: Backend API contracts and UI separation

- **Status:** Proposed for architectural review. Implementation decisions are tracked per operation.
- **Author:** Jeff Spahr (@jeffspahr)
- **Tracking issue:** [#14668]
- **Target:** Incremental delivery on `main` for 3.0

## Summary

The KFP UI server calls Kubernetes and object storage directly to inspect Pods,
retrieve artifacts and manage TensorBoard viewers. Operators must grant the UI
infrastructure access, and developers must keep authorization rules consistent
across the UI and API server.

Move these operations behind authenticated KFP APIs. Users should still be able
to inspect runs, preview artifacts, launch viewers and read logs when the UI has
no Kubernetes workload permissions, storage credentials or direct network access
to Kubernetes or object storage.

**API streaming is the default delivery design.** After cutover, live logs always
stream through the API.
Archived logs and artifact downloads may support [optional delegation](#content-delivery)
later. Every installation must work with storage unreachable from the browser.
The existing log reader switch stays opt-in until the rollout checks pass.

## Contents

<details>
<summary>Jump to a section</summary>

- [Motivation](#motivation) · [Security examples](#recent-security-examples) ·
  [Proposal](#proposal) · [Design details](#design-details)
- [API changes](#api-change-inventory) · [Compatibility](#transport-and-compatibility) ·
  [Content delivery](#content-delivery) ·
  [Permissions](#shared-identity-authorization-and-error-contracts) ·
  [Diagnostics](#task-diagnostics-and-events) ·
  [Artifacts](#artifact-content-api-and-storage-authority) ·
  [Viewers](#viewer-lifecycle-and-proxy-sessions) · [Logs](#logs-and-source-identity) ·
  [Deployment](#bootstrap-capabilities-and-rollout)
- [Ownership and dependencies](#implementation-ownership-and-dependencies) ·
  [Migration](#migration-strategy) · [Frontend](#frontend-considerations) ·
  [Route replacements](#frontend-route-replacement-matrix) · [KFP Local](#kfp-local-considerations)
- [Tests](#test-plan) · [Log load tests](#load-testing-before-changing-the-log-default) ·
  [Graduation](#graduation-criteria) · [Decisions](#decisions-required-before-implementation) ·
  [History](#implementation-history) · [Drawbacks](#drawbacks) ·
  [Alternatives](#alternatives) · [Related work](#related-work)

</details>

## Motivation

A user wants to preview a model. The API can decide whether the user may see
the artifact's metadata, but the [UI server][routes] can fetch the file itself.
The component opening the file must also establish that the caller may read its
contents and that the object belongs to that artifact. A storage location alone
cannot answer either question.

The same distinction applies to a viewer session or a Pod read. Each operation
needs a backend that checks the caller's permission against the exact resource
it will use, regardless of which client made the request.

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

The browser renders results. Node serves the application and forwards requests
with the caller's identity. The backend authorizes the operation, resolves the
resource and uses its own scoped credentials to reach Kubernetes or storage.
The UI, SDK and HTTP clients use the same backend policy.

For a registered preview, the UI sends an artifact ID. The backend checks content
access, verifies which preview file belongs to the artifact and returns the
preview. Node never needs the storage key or credentials.

```mermaid
flowchart LR
  subgraph before["Before"]
    direction TB
    B1[Browser] --> UI1[Node UI server]
    UI1 -->|Forward| API1[KFP API]
    SDK1[SDK] --> API1
    UI1 -->|Pod and viewer operations| K1[Kubernetes]
    UI1 -->|Artifact and archive reads| S1[Object storage]
    API1 --> K1
    API1 --> S1
  end
  subgraph target["Target with default API streaming"]
    direction TB
    B2[Browser] --> UI2[Node UI server]
    UI2 -->|Forward| API2[KFP API]
    SDK2[SDK] --> API2
    API2 -->|Diagnostics, viewers and live logs| K2[Kubernetes]
    API2 -->|Artifacts and archived logs| S2[Object storage]
  end
  before ~~~ target
```

The target removes the per-namespace `ml-pipeline-ui-artifact` proxy. Only storage
that requires [namespace-local access](#artifact-reader-placement) needs a local reader.

The [API inventory](#api-change-inventory) describes which operations to reuse,
extend or add. The [route matrix](#frontend-route-replacement-matrix) maps each
UI route to its replacement.

### User Stories

- A pipeline author can preview and download an authorized output without storage credentials.
- A user can open TensorBoard for permitted sources and loses access when permission expires.
- A run viewer can inspect task warnings, read executor logs and recognize driver output.
- An operator can remove UI privileges as each route migrates and verify the feature still works.

### Risks and Mitigations

A backend with broad credentials can still expose unrelated resources. Check the
exact target, scope each service account and test a second tenant with similar
resource names. During a mixed-version rollout, verify the same decision on
legacy and current routes. A failed request must never reactivate a direct UI path.

### Recent security examples

KFP advisories from October and November 2026 show what can go wrong when
different components decide who may access a resource and which resource to serve.

- **Artifact content.** [CVE-2026-118760][artifact-advisory] documented cross-tenant
  reads because frontend artifact routes omitted namespace authorization. In a
  [separate case][path-advisory], the frontend checked one path and the HTTP
  client fetched another. Authorize the same canonical object that the reader opens.
- **Shared metadata.** In KFP 2.18.0, the [frontend proxy and gateway][metadata-advisory]
  exposed shared ML Metadata operations without tenant checks. Tenants could read
  or change another profile's metadata. Blocking both routes also broke UI views,
  so [2.18.2 reverted that restriction][metadata-revert].
  A replacement must preserve authorized views while enforcing tenant scope.
- **TensorBoard.** [CVE-2026-88979][viewer-advisory] documented a proxy signing flaw
  that allowed requests to reach unintended services. Bind each session to the
  authenticated caller and an authorized viewer selected by the backend.
- **Run logs.** [CVE-2026-118759][logs-advisory] affected the older API server
  handler itself. It omitted run authorization and did not verify that a live Pod
  belonged to the run. The backend must check both before reading live logs.

Moving a handler into the API server only helps if the backend checks the
original caller and the exact target on every supported path.

## Design Details

### API change inventory

Extend artifact reads, add viewer lifecycle and session operations and reuse
the existing run log API. Add diagnostics or deployment information only when
existing APIs cannot serve a supported client.

Paths are relative to `/apis/v2`. New names and field sketches are provisional.

#### Existing operations

| Binding | Proposed change | Authorization and owner |
| --- | --- | --- |
| `GET /runs/{run_id}/nodes/{node_id}/log` | Keep streaming text and `follow`. Bind live and archived reads to the run. Preserve the explicit missing-source result. | `runs.readLog` plus source membership [#15517] |
| `GET /runs/{run_id}/nodes/{node_id}/artifacts/{artifact_name}:read` | Preserve streamed JSON with base64 `data`. Apply the content policy and protected headers before sending bytes. | `runs.readArtifact` plus object authority [#14031] |
| `POST /runs` and `GET /runs/{run_id}` | Add output-only `Run.readability_warnings[]` for a known output the shared reader cannot serve. | Existing create/get checks and safe disclosure [#14031] |
| `GET /runs/{run_id}/tasks/{task_id}` | Reuse current task state and warnings before proposing more diagnostics. | Existing run read permission [#15520] |
| `GET /healthz` | Keep build, mode and optional store information compatible. Preserve UI build metadata. | Existing health policy, no caller-specific hints [#15519] |

The [HTTP handlers][http-handlers] already serve log and legacy artifact bytes.
The [Artifact service][artifact-api] exposes metadata and relationships. Adding content
reads leaves `GetArtifact` and its access rules intact. Moving archive checks, credential
selection, volume discovery, signature verification and key initialization into backend
components requires no separate public credential or configuration API.

#### New content operations

| Proposed binding | Input and result | Required check |
| --- | --- | --- |
| `GET /artifacts/{artifact_id}/content:preview` | ID to bounded producer-sidecar JSON. First delivery. | Registered content and exact sidecar |
| `GET /artifacts/{artifact_id}/content` | ID and optional relative entry to raw bytes. Support authorized ranges. | Registered content and selected object |
| `GET /artifacts/{artifact_id}/entries` | Relative directory, page size and token to bounded entries and next token. | Registered content and directory membership |
| `GET /artifacts/{artifact_id}/content:archive` | Authorized directory to streamed tar.gz attachment. | Registered content and every included entry |
| `POST /artifacts:resolveContent` | Historical context, locator and requested operation to `content_ref` and `expires_at`. Only for sources without IDs. | Current content permission and verified allocation |

[#14031] owns these operations. Registered content requires metadata access, proposed
`artifacts.readArtifact` and the storage checks below. For historical data, bind the
reference to caller, scope, canonical source and operation. Use the same supported read suffixes
under `/artifactReferences/{content_ref}` and reauthorize every request. A reference
is an opaque lookup key. Possession grants no access. Redact it from logs. Reject
expired references and require fresh resolution. Never retry a denied ID as a locator.

#### New viewer operations

| Proposed binding | Input and result | Proposed viewer permission |
| --- | --- | --- |
| `POST /viewers` | Namespace, source set, approved profile and request ID to viewer ID and status. | `viewers.create` |
| `GET /viewers/{viewer_id}` | ID to status, profile, selected image and version. | `viewers.get` |
| `DELETE /viewers/{viewer_id}` | ID to idempotent teardown. Invalidate active sessions. | `viewers.delete` |
| `POST /viewers/{viewer_id}:createSession` | ID to a caller-bound proxy path and expiry. | `viewers.connect` |

[#15518] owns the controls and the separate HTTP and WebSocket proxy. Check source
permissions on creation and access. Keep cleanup available to an authorized operator
after source revocation without granting data access. Authorize session traffic on the
backend. Node forwards upgrades and never signs a URL or selects an upstream Pod.

#### Conditional additions

| Candidate binding | Add only when | Required check and owner |
| --- | --- | --- |
| `GET /runs/{run_id}/tasks/{task_id}/diagnostics` | A supported caller needs status beyond `GetTask`. | Run access and `runs.readDiagnostics` [#15520] |
| `GET /runs/{run_id}/tasks/{task_id}/events` | Existing warnings cannot meet a retained event consumer's needs. | Same task and diagnostics checks [#15520] |
| `GET /system/info` | A concrete client choice requires information absent from health and operator configuration. | Authenticated caller and authorized namespace [#15519] |

Inventory callers before adding these RPCs. Document retirement and notice for unused
routes. Neither an expanded events UI nor a general discovery registry gates separation.

### Transport and compatibility

- Define typed controls in [canonical v2](../../backend/api/v2). Use protobuf and
  grpc-gateway for viewer lifecycle and session creation, reference resolution, paged
  entries and approved diagnostics or discovery. Regenerate OpenAPI and Go, Python
  and TypeScript clients for changed definitions, including additive Run fields.
- Serve log text, legacy base64 JSON, raw content, bounded preview JSON and archives
  with explicit HTTP handlers. Publish media types, limits, error bodies and client
  examples. Preserve cancellation, backpressure and safe response headers through Node.
  Test `Range`, `If-Range`, `ETag`, `Content-Range`, 206 and 416 for raw bytes.
  A generated archive cannot promise resumable offsets. Document viewer cookies,
  origin checks, upgrade handling and session expiry separately from the typed RPCs.
- Use the [existing compatibility layer][compat] for the `/apis/v2beta1` HTTP prefix
  and registered gRPC aliases. Exercise the same authorization, status, body and
  cancellation behavior on both prefixes. Keep the frozen descriptor unchanged.
  An old client need not understand added fields. A new UI must establish backend
  support before switching a route. An arbitrary 404 cannot establish lack of support.

### Content delivery

The backend authenticates the original caller, authorizes the operation and resolves
the exact source before choosing how to deliver bytes. On the default path Node forwards
the request and response. Node never redeems a delegated grant or contacts storage
on behalf of a delegated client.

| Operation | Required delivery | Eligible for future delegation |
| --- | --- | --- |
| Live Pod logs, including follows | API stream with cancellation and admission limits | Never |
| Archived log text | API stream with the requested decoding, formatting and source checks | Only an equivalent, immutable representation |
| Raw artifact downloads | API stream with authorized ranges and validators | Only an authorized object version with equivalent HTTP behavior |
| Previews, listings, generated archives and legacy JSON/base64 reads | Backend produces the contracted response | No direct object substitution |

**Default path.** Keep existing HTTP bindings, media types, response bodies and error
semantics. Existing clients receive content without a redirect or an extra resolution
step. Cluster-internal storage works without public endpoints, browser storage access
or CORS configuration. The default transport for backend reads is distinct from
turning on `STREAM_LOGS_FROM_SERVER_API` in the UI. That change still requires
[rollout qualification](#load-testing-before-changing-the-log-default).

**Optional path.** A future extension could let a client request a short-lived
download from an approved storage endpoint or transfer service. Require explicit
operator enablement and client opt-in. Review the separate grant operation with its
first consumer. A client must confirm support before requesting a grant. Do not
interpret an error on the normal read route as support for another transport.
Neither delegation nor a transfer service is required for 3.0,
UI separation or retirement of the direct Node reader.

- The backend selects the destination and representation. Verify the caller, tenant,
  resource ownership, operation and applicable storage grant before each issuance.
  Scope access to one immutable object version, read method and permitted range.
  A locator or historical `content_ref` cannot itself authorize a download.
- Treat a signed URL as a bearer secret. Use HTTPS, approved origins and narrowly
  scoped CORS where needed. Never forward KFP credentials to storage, follow arbitrary
  redirects or persist grants in logs, telemetry, referrers or caches. Audit issuance
  separately from delivery. Require equivalent transfer accounting and limits.
- Expiring a URL may leave an active transfer running. Require the same caller binding,
  lease renewal, revocation, cancellation and response controls as API streaming.
  A provider that checks a reusable URL only at open cannot satisfy those guarantees
  alone. A backend-managed transfer service could enforce them.
- Select streaming up front when delegation is disabled, unsupported or unsuitable.
  For example, a compressed archive or container log wrapper needs backend processing
  unless an equivalent authorized representation already exists. Never switch paths
  to bypass denial, expiry or overload, or splice a new source into a partial response.
  A new request must pass authorization again.

### Shared identity, authorization and error contracts

Derive user identity from a trusted ingress. Authenticate service hops separately, strip
untrusted identity headers and check the caller on each operation. Resolve namespace,
run, source and object membership from trusted evidence. Reject ambiguous ownership.
In standalone mode bind the local principal to the configured installation. A caller
cannot select this principal by sending a header.

A backend service can run inside the API server or behind an authenticated
internal call. If a namespace-local receiver is required, it must authenticate
the calling service and enforce the original caller's authorized operation and resource scope.
Moving the receiver to a separate image alone does not enforce these checks.

For each operation, determine what the caller may do and which resource the
backend will access. Verify the relevant bindings before using service credentials.

- **Caller.** Authenticate the caller and check current tenant and resource permissions.
- **Storage.** Check access to the exact object within an authorized allocation.
  Recheck current access even when the original execution infrastructure is gone.
- **Viewers.** Bind each session to the caller, viewer and permitted sources.
  A viewer ID alone grants no access.
- **Execution.** Verify namespace, workflow and Pod membership from the persisted
  run and trusted execution evidence. Require a verified attempt for attempt-specific
  reads. A client-supplied name cannot establish ownership. Never redirect a failed
  read to another installation.

#### Caller permissions

| Operation | Required check |
| --- | --- |
| Logs and legacy run artifacts | Existing `runs.readLog` or `runs.readArtifact` plus resource binding. |
| Registered content | Artifact metadata access and proposed `artifacts.readArtifact` plus object authority. |
| Historical content | Check current content permission and object authority when resolving and reading. |
| Retained diagnostics | Check run access and proposed `runs.readDiagnostics` for both status and events. |
| Viewer | Check the viewer verb and source set on creation, inspection, open and renewal. Allow scoped cleanup after revocation. |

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

### Task diagnostics and events

Check the live status and event use cases in [#10740] before retiring either route.
Preserve existing warnings. Report missing or stale data separately from a failed
task. Include observation time when known. A failed lookup cannot establish a task
outcome. Keep Kubernetes details optional on new interfaces.

If retained, accept `run_id`, `task_id` and optional `task_attempt_id`. An explicit
attempt must match verified evidence. Without a filter, select the current accepted
attempt or report unavailable identity. Never guess from a Pod name.

| Response | Proposed fields |
| --- | --- |
| Diagnostics | Task and attempt IDs when known, execution state, availability, optional `observed_at`, bounded conditions with reason and safe message |
| Events | Bounded events with time, type, reason and safe message, plus `next_page_token` |

Distinguish current, stale and unavailable observations. Bind page tokens to caller,
task, attempt and filters. Verify access on every page. An empty event list means
the authorized query succeeded. Report a failed query separately.

### Artifact content API and storage authority

Use the following shapes to review [#14031] before selecting a storage mechanism.
Field names describe the proposed wire contract.

| Operation | Request | Result |
| --- | --- | --- |
| Preview | `artifact_id` | Existing Dataset or Model preview JSON. Select the exact producer sidecar on the backend. |
| Resolve historical content | Authorized namespace and available run or producer context, locator, requested operation | Opaque `content_ref` and expiry, with no storage credentials or signed URL |
| List entries | ID or reference, relative directory, `page_size`, `page_token` | Relative names, kinds, sizes when known and `next_page_token` |
| Read content | ID or reference, optional relative entry and supported HTTP headers | Bytes, media type and validators when available |
| Run warning | No caller-supplied fields | Safe reason, affected output when known and operator remedy. Clear on recovery. |

Validate entry paths inside the allocation after decoding. Bind listing tokens to
scope, directory and caller. A readability warning does not fail run creation or
grant content access. Do not reveal credentials or private locations in warnings.

Start with [the existing registered preview][preview]. Under [#14031], use the artifact ID
to authorize the exact producer sidecar on the backend. Test both producer layouts,
bounded decoding, fresh standalone and profile installs and a denied second tenant.
Prove the UI can display it without storage credentials or Kubernetes access and
without deploying an artifact proxy in either tenant namespace.

#### Artifact reader placement

Prefer a shared backend reader. Use a tenant-scoped workload identity or short-lived
storage credentials for the approved allocation. Keep the API in the data path.
Removing a proxy must never require broadening storage permissions.

Allow an operator to enable a dedicated receiver only for a source that requires
namespace-local access, such as a private endpoint reachable only from that namespace
or a volume that can only be mounted there. Bind that choice to the namespace UID
and source in trusted configuration. The API authorizes the request before forwarding
it. The receiver enforces the same scope. A denial or outage cannot trigger a retry
through another identity or route.

#### Storage allocation and grants

Prefer a durable allocation managed by the backend. A grant records operator
approval for that allocation. Its representation remains open. Retain enough evidence to
authorize historical reads after the original workload disappears. Resolve current
credentials independently of the original Pod and its mounted Secrets.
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

With the original Pods and Workflow gone, verify authorized historical reads through
the backend using durable evidence. Keep the installation's authorization services
available. A replacement namespace inherits no access. Test explicit historical
authorization and subsequent revocation. Deny any read whose scope cannot be proven.

Review loss of the entire original cluster separately. Inventory which run records,
allocation evidence, identity services and grant revocations survive outside it.
With the original cluster offline, verify that missing authorization dependencies
stop reads. After restoring current authority and durable evidence, repeat the allowed
and revoked historical reads without contacting the old cluster. Record unsupported
recovery cases. Review remote placement separately before enabling it. Local recovery
does not establish support for remote execution.

#### Serving behavior and proposed bounds

Authorize the canonical key and actual endpoint, including redirects. Preserve
[redirect constraints][redirects]. Test preview output, decompressed input, deadlines and
admission independently of bulk transfers. [#14031] owns the proposed limits, range
semantics, legacy JSON/base64 reads, raw and tar.gz downloads, supported volumes and
historical locators. Use short-lived caller-bound references only where IDs are absent.
Add paged browsing when a consumer needs it. Preserve existing directory downloads
without requiring a new browser. Additional archive formats can ship separately.

### Viewer lifecycle and proxy sessions

For creation, supply `namespace`, `profile_id`, `request_id` and `sources[]`.
Each source identifies authorized run/task, artifact or experiment context, or a
verified historical reference. Resolve the exact permitted subset before launch.
Persist stable bindings so expiry of an input reference cannot widen access.
A retry with the same caller, scope, request ID and inputs returns the same viewer
after reauthorization. Reject conflicting reuse.

Return `viewer_id`, lifecycle state, profile and safe runtime details. A restart uses
teardown and a fresh create request. Preserve the selected approved image. A session
returns `proxy_path` and `expires_at`. Bind it to the authenticated caller and
viewer. Reject stale sessions after replacement.

For legacy lookup or deletion by `logdir`, resolve the permitted source and
namespace to one viewer on the backend. Reject ambiguity. Preserve `proxyPath`,
`tfVersion` and `image` for legacy lookup. The path opens the authenticated viewer
flow. A GET must not implicitly perform a privileged mutation.

Move supported create, inspect, delete and proxy operations to [#15518]. Bind each runtime
to an immutable profile and exact authorized source set. Replace the runtime when inputs
or profile change. Isolate viewer origins, cookies and WebSockets, protect mutations
against CSRF, and close revoked sessions within a tested bound. Retain supported
non-run contexts and customization through reviewed profiles.

Check viewer support for the requested runtime and source before launch. Document
legacy-only combinations and return an explicit unsupported result elsewhere.
Never silently substitute a different viewer profile or data source.

[The rolling upgrade policy][rolling] requires existing installations to complete shared-key
adoption through 2.18. Fresh installations are exempt. Preserve the Secret and verify
rollback, rotation and mixed replicas. Move the signing-key Job and its scoped permissions
out of the frontend image before pruning dependencies.

### Logs and source identity

#### From run authorization to backend log delivery

KFP added the [run log API in 2020][log-api-origin] for [CLI and SDK clients][log-request].
The [Go reader][reader] already served live and archived logs. The [rollout plan][log-rollout]
kept UI forwarding opt-in until the API could replace the direct reader.

Run Details sends a run ID and Pod name to `/k8s/pod/logs`. With
[`STREAM_LOGS_FROM_SERVER_API=false`][log-default] (the default), Node reads the
source directly. With `true`, Node forwards the request to
`GET /apis/v2/runs/{run_id}/nodes/{node_id}/log`. A failed API request never
switches back to the direct reader.

**[#15553] unified authorization.** Previously, namespace access alone could let
the direct reader open logs without checking the run. Both readers now use the
API's run authorization. In direct mode Node requests verified run context with
`archive_context=true` and still reads the bytes itself. The [browser][browser-logs]
also distinguishes an authorized missing source from a denial.

To complete [Milestone 1](#implementation-ownership-and-dependencies), the backend
must serve live and archived logs with direct UI access denied. Retire the
temporary context exchange with the last Node reader.

#### Source checks and fallback

Keep the run/node route for existing clients. Prefer run, task and optional attempt
IDs for new APIs. No new task log route, public attempt ID or source discovery API
is required to migrate existing reads.

In multi-user mode, check `runs.readLog` against the run's persisted namespace
and workflow. A live Pod must carry the run's `pipeline/runid` label. Imported
history goes straight to its authorized archive, even if a local Pod has the
same name.

Keep `node_id` compatible with the verified Pod name. Retain plain text and
`follow=false` by default. Preserve configured container selection and timestamps.
A non-main stream cannot fall back to the main archive. Inventory callers without
`runid` and migrate them to a verified binding or document retirement. A namespace
and Pod name alone cannot authorize an alternate log path.

For multi-user and imported reads without a recorded key, [#16476] uses the
persisted Workflow creation time in UTC to reconstruct dated paths. A browser
timestamp cannot replace it. Native standalone readers still differ. The direct
reader consults the live Workflow, while the API uses the saved manifest.
Test the standalone archive prefix separately from the dated namespace layout.
Verify both fallbacks after Workflow deletion before switching custom layouts.

In multi-user mode, a missing run or missing workflow name fails closed before
the access review. With a healthy authorizer, missing and denied runs both
return 403. A review outage can return 500 or 503 for a run that reached the
authorizer. Keep the response generic and never treat an outage as permission
to try another source.

1. Verify the original caller's `runs.readLog`, persisted workflow and namespace, and
   trusted live Pod identity. Bind archive keys to the operator-approved run scope.
   Imported history must never resolve a live Pod in the destination cluster. Exercise
   remapped IDs, reused names, missing Pods and custom archive layouts in two tenants.
2. Treat the archive-context response and direct Node reader as transitional.
   Have the backend serve bytes through the existing run/node route. Keep archive policy
   in one backend implementation. Test standalone and multi-user modes, configured
   container names, Workflow and configured archive fallback, and legacy URL prefixes.
3. For an attempted Pod read, return HTTP 404 with
   `X-KFP-Log-Source: unavailable` for an authorized miss. Preserve that marker through
   the proxy. An unmarked 404, denial, outage, cancellation or partial transfer stops
   the sequence. If the executor has no Pod or its source is explicitly missing, try
   an independently authorized log artifact. If no artifact is recorded or the content
   API confirms an authorized object miss before sending bytes, authorize the driver
   separately and label its logs. Require the same explicit unavailable marker on the
   log artifact response. Stop on every other artifact error, including an unknown
   bucket or an unmarked 404. Test both outcomes with direct UI access denied.
4. Deny direct UI Pod, Workflow and archive access for this flow. Prove successful
   live and archived reads, denied cross-tenant reads and cancellation from the browser.
   Record any shared privileges still needed elsewhere. Follow the
   [rollout order](#implementation-ownership-and-dependencies) before removal.

The first milestone covers the live and archived run/node route, including the
browser checks that failures stop the sequence. Test successful log-artifact fallback
with [#14031] and [#15520] when the content reader serves those bytes. A registered
preview alone cannot satisfy that test. Keep alternatives present in denial tests
so an unexpected request fails the test. Require parity before switching the complete
Run Details flow.

Keep [archived JSON handling][json-fix] and backpressure tests.
If trusted execution evidence is insufficient, restrict that path until the required
binding exists. [#15516] owns accepted attempt identity and early executor publication.
New source discovery, history and tail-and-follow can follow the existing read path.
Never infer an accepted attempt from a retry claim. Imported history may lack attempt IDs.

For runs still active during a 2.18 upgrade, [#15516] must reconcile the persisted
run and task with trusted execution records before adopting an attempt. Do not assume
an attempt ID exists. Keep the verified run/node read available where the existing
binding suffices. If the binding is ambiguous, report live logs unavailable and do
not treat that result as a source miss. If the run finishes before reconciliation,
allow only independently verified archive reads. Rehearse both outcomes before cutover.

#### Protect API capacity

Run Details [staggers active task reads][log-poll] at intervals of 10 to 12 seconds.
The browser [reads the full response][log-text]. Each [query client][log-scheduler]
allows four active and 16 pending reads. Separate tabs can still open together.
At the benchmark rate of 100 viewers each fetching 10 MiB every
ten seconds, the API would send about 100 MiB/s before compression. A follow
avoids repeated downloads but holds an upstream connection even while idle.

[#16518] introduced [per-replica admission limits][log-admission] shared by
both API versions. By default, 32 requests can be active, including up to 16
follows. Multi-user mode also limits each caller to eight requests with four
follows and each namespace to 16 requests with eight follows. Keep headroom
for finite reads when follows are saturated.

The [existing handler][log-handler] authorizes at open and applies a 30-minute
deadline. The proposed 15-second authorization lease is a separate requirement.
Under [#15517], recheck permission, namespace identity and source binding after
ten seconds. Cancel stalled reads and writes on denial or expiry. Verify that
an already open follow ends even when no new log lines arrive. A 403 on a new
request alone cannot demonstrate revocation of an existing stream.

Exercise 10 MiB decoded reads and larger compatibility cases. The 10 MiB
workload is not an enforced cap on the current endpoint. Any future limit must
make an incomplete response visible to the caller.

Apply admission limits before expensive run lookups, access reviews and Pod reads.
Bound pending work as well as active transfers. Preserve capacity for other API calls
in the Kubernetes clients and database pool. Propagate cancellation through queued
work and measure how long it takes to drain. Keep authorization mandatory. Distinguish
a dependency outage from an actual denial without exposing resource existence.
Neither condition permits another source.

Reject excess requests promptly with HTTP 429 and `Retry-After`. Under [#15520],
respect that delay with jitter, cancel abandoned reads and avoid overlapping
refreshes. A 429 never permits fallback. Track active reads by type, time to first
byte, duration, bytes, rejected requests and cancellations per replica. Evaluate
scaling against active streams and latency as well as CPU. Keep the API contract
stable if measurements justify routing log traffic to separate replicas.

### Bootstrap, capabilities and rollout

Reuse `commit_sha`, `tag_name`, `multi_user` and optional `pipeline_store` from
the current health response where sufficient. If approved, `GetSystemInfo` takes
a namespace and requested operation names. Return only the authorized operation
versions, effective limits and safe availability reasons. Treat an absent capability
as unknown. Use explicit deployment configuration for a compatible older server
or disable the feature.

Replace optional cluster and project metadata with operator-supplied display values.
Omit unavailable values. Expose backend version, mode and only the capability information
a client needs to choose a supported path. Scope hints to the caller and namespace.
Enforce access at the operation. Keep process liveness separate from feature availability.
Allow configuration or an authenticated backend response to supply these values
without cluster-local DNS, metadata services or Kubernetes discovery.

## Implementation ownership and dependencies

Each capability can migrate independently. Pair its backend operation with the
browser and Node changes in [#15520] and denied-access tests in [#15521]. Verify
standalone and multi-user installations before removing each direct dependency.
Artifact, viewer, diagnostics and deployment work can start alongside log delivery.

**Milestone 1. Demonstrate the boundary with run logs.** Use the
[existing API](#from-run-authorization-to-backend-log-delivery) without requiring
a discovery service. Preserve [#15553] authorization and fallback rules in the
backend ([#15517]) and Run Details ([#15520]).
Use [#15521] to deny the UI direct access to Pods, Workflows and archive storage.
Verify live and archived bytes and cancellation in both deployment modes, plus
cross-tenant denial in multi-user mode. [#15521] must also publish passing
[load-test results](#load-testing-before-changing-the-log-default) before [#15520]
changes the default. After the switch, verify the rollout, remove the direct Node
log reader and `archive_context` exchange, then repeat the checks.

**Milestone 2. Migrate the other UI routes in parallel.**

- [#14031] starts with a registered preview and expands to supported reads and downloads,
  including log artifacts. Test the fallback paths before enabling them.
- [#15518] can develop viewer lifecycle and sessions immediately. Activate each source
  when its own authorization checks pass.
- [#15519] replaces infrastructure discovery as its consumers migrate.
- [#15520] migrates retained diagnostics and events or documents retirement. Record
  the disposition and remaining privileges of every route.

**Milestone 3. Remove infrastructure dependencies.** Complete [#15520] once
artifact, viewer, deployment information and log migrations are complete and all
diagnostic routes have a replacement or documented retirement. Run [#15521]
tests throughout the migration. After the last consumer moves, remove shared
privileges, credentials, libraries and infrastructure egress. Repeat the combined
tests on the final images and meet the graduation criteria before closing [#14668].

## Migration Strategy

Capture existing behavior first. Deploy compatible backend support, compare allowed and
denied outcomes, then enable the client per namespace. Validate older clients, partial
deployment and failed backend requests. Roll back only to a version enforcing the same
boundary, or disable the affected operation. Document unsupported configurations.

Rehearse a populated 2.18 MySQL upgrade on a disposable installation. Follow the
[migration qualification rules][migration] before production activation. The rolling
UI policy and the database cutover have separate requirements.

## Frontend Considerations

### Frontend route replacement matrix

[#15520] owns the [Node routes][routes] and browser cutover. Test each supported
path at the root and under a configured base path. Keep thin adapters for supported
legacy callers until their migration or documented retirement.

| Current entry point | Backend destination or disposition | Evidence before removing direct access |
| --- | --- | --- |
| `GET /k8s/pod/logs` | Map `runid` and `podname` to the run/node log route. Forward supported stream options. | Live, deleted Pod and imported reads work. A denied read causes no alternate request. |
| `GET /artifacts/:artifactId/preview` | Registered `content:preview`. | Both producer layouts work with UI storage access denied. |
| `GET /artifacts/get` | Content by ID or scoped historical reference. Preserve bounded text extraction and peek behavior in the backend. | Compare bytes, limits, encoding and errors on legacy inputs. |
| `GET /artifacts/:source/:bucket/*` and `/artifacts/*` proxy | Content or archive operation through the backend with a local receiver only where required. | Verify downloads, directory archives and cross-tenant denial on each supported path. |
| `GET`, `POST`, `DELETE /apps/tensorboard` | Map authorized source context to viewer lookup, creation or deletion. | Existing launch, lookup, restart and cleanup work with approved customization. |
| `/apps/tensorboard/proxy/*` | Backend session proxy on the isolated viewer origin. | Existing links, HTTP, WebSocket and revocation work without a UI signing key. |
| `GET /k8s/pod` and `GET /k8s/pod/events` | Use task state or scoped diagnostics and events for retained consumers. Otherwise retire with notice. | Inventory external users. Verify warnings and reject ambiguous Pod ownership. |
| `GET /system/cluster-name` and `GET /system/project-id` | Optional operator values. Use scoped information only for a demonstrated client need. | Startup and navigation work with no metadata service or configured display values. |
| Versioned `/healthz`, ordinary API traffic, uploads, specs and transfers | Preserve existing forwarding and UI build information. | Test multipart and streamed bodies, errors, cancellation and login. |
| Workflow and scheduled-workflow paths, versioned `/_proxy/*` | Keep internal paths blocked and the retired proxy at 410. | Test encoded and prefixed paths without upstream traffic. |

Pod endpoints currently return Kubernetes objects. A task summary has a different
shape. For each retained adapter, prove the namespace and Pod map to one authorized
run and task, and document the supported response fields. If parity is impossible,
publish a migration path and retirement date before removing the old response.

### Deployment changes without new public APIs

Keep static assets, rendering, navigation, login and authenticated transport in the
UI. Start it without infrastructure clients. Move storage SDKs, launcher parsing,
credential selection and volume host-Pod lookup into backend readers. Give the signing-key
Job its own image, configuration and scoped service account.

Under [#14031], have the profile controller omit the artifact Deployment and Service
by default. For upgrades with `ARTIFACTS_PROXY_ENABLED=true`, inventory each source
and verify equivalent reads and denials before retiring the old proxy. Where local
access is required, replace the frontend image with a dedicated receiver image,
configuration and scoped service account. [#15521] verifies the final deployment
after the last consumer leaves each shared dependency.

## KFP Local Considerations

Local SDK execution needs no cluster, receiver or viewer service. Keep local files and
local execution behavior intact. Running the UI locally against a remote KFP installation
uses the remote API and follows the same authorization checks.

## Test Plan

For every supported operation, compare the UI and direct API responses for the
same caller and resource. Then deny the UI direct Kubernetes and storage access
and repeat the test. Verify both the user-visible result and the absence of
direct infrastructure requests. A successful log read covers only that route.

### Prerequisite testing updates

Capture a route matrix with the caller, namespace, expected response, fallback and
privileges used. Include direct and proxied modes, legacy aliases and non-root base paths.

### Unit and contract tests

Cover identity forwarding, state and source binding, canonical object selection, error
mapping, cache headers, cancellation and bounded reads. Verify legacy clients and
generated controls against reviewed schemas.

### Integration tests

Use the [security examples](#recent-security-examples) to choose regression cases.
Verify that a tenant cannot read another tenant's artifact or metadata, a viewer
session cannot reach a different viewer and a Pod outside the run cannot supply
its logs. Confirm that legitimate requests still work in every case.

Run two namespaces with similar resource names. Test revoked access, recreated namespaces,
missing sources, forged metadata, stale credentials and failed renewals. Verify previews
and downloads with no proxy Deployment or Service. Then enable a local-only source
in one namespace. Verify only that namespace gets a receiver, both hops enforce
tenant isolation and stopping the receiver fails closed. Exercise signing-key
rotation and interrupted upgrades.

### End-to-end and scale tests

Drive the production browser and direct API clients through the same fixtures. Inspect
requests after denial, test slow consumers and concurrent previews, and record peak
memory, latency and limits. Verify the deployed service account, mounts, image contents
and denied egress in both installation modes.

Run the required suite with delegation disabled and browser access to storage
blocked. If delegation is offered, test it separately against the same allowed and
denied resources. Compare bytes, formatting, ranges, validators and cancellation.
Test grant replay across callers, expiry, mid-transfer revocation, destination and
header restrictions, audit redaction and rollback to streaming for new requests.
Delegated results cannot replace the API streaming report.

### Load testing before changing the log default

**Require a passing report from [#15521] before making
`STREAM_LOGS_FROM_SERVER_API=true` the default in code or manifests, or removing
the direct reader.** This applies to the existing run/node route. Opt-in testing
and independent work can proceed while the report is pending.

#### Current rollout status

**Keep API delivery opt-in.** [#15521] owns the [candidate report][qualification].
The [browser scheduler][log-scheduler] ([#16516]), timeout recovery ([#16549]),
diagnostics ([#16517], [#16553]), admission controls ([#16518]) and qualification
harness ([#16519]) have merged.

The December 17 candidate included [#16562]. All 17,280 paired log reads
matched, and the 100 MiB archive tests completed faster through the API in
both modes. The isolated UI passed rendered log checks and a two-replica
rollout with rollback. Two findings still block the switch.

- At 50 staggered viewers, the API missed the background p95 budget in 19 of
  40 comparisons across both modes. The direct reader missed 13. Compare each
  reader to its own no-log baseline and investigate the shared costs.
- In all four multi-user trials, fresh reads returned 403 after revocation but
  an idle follow stayed open for the full 20-second observation. Verify the
  15-second lease under [#15517] even when the source produces no new bytes.

Repeat on the exact rollout images with deployment identity and upstream
cancellation verified before changing the default in [#15520].

The [initial load test][log-load], [paired comparison][reader-results] and
[large transfers][large-logs] exposed separate constraints. Evaluate each on
its own terms.

- **Archive delivery.** JSON decoding, prefix matching and small response writes
  dominated large plain-text transfers. The [structured prototype][structured-logs]
  reduced median completion time by 85–90% on the synthetic mixed-record workload.
  Keep byte parity, cancellation and write error handling in the acceptance tests.
- **Authorization.** In the [two-tenant rate sweep][log-cycles], at ten reviews
  per second the log client's median token wait was about 860 ms. The Kubernetes
  request took about 1.4 ms. At 50 reviews per second the token wait was negligible,
  but some reads were rejected. Size the [separate Pod and review clients][log-clients]
  against the cluster budget across replicas. Preserve per-request authorization.
  These experiments do not change defaults or establish a supported request rate.
- **Memory.** [Sustained reads][log-soak] and [four load and idle cycles][log-cycles]
  showed stable idle JavaScript heap usage. Trimming the native allocator reclaimed
  resident pages after the final cycle. Measure both processes under load and after
  drain. No production allocator changes are required by this proposal.

#### Evidence required for the switch

1. **Establish the baseline.** Before testing, declare the supported reader count,
   log sizes, request rates and resource budgets for each deployment mode. Hold
   replica counts, resource limits, data and background traffic fixed. Measure
   run listing, task metadata reads and run submission without logs. Repeat with
   the same log workload through the direct and API paths to quantify the change.
2. **Exercise the candidate.** In standalone and multi-user installations, deny
   the UI direct access during the API runs. Step through 10, 50, 100 and 250
   concurrent readers and the declared capacity. Mix small and large live and
   archived logs, ten-second full reads and long-lived API follows. Include slow
   consumers, disconnects, idle streams, a busy tenant and sustained overload.
   Drive past the admission limit even if all four steps fit.
3. **Check the supported load.** For each unrelated operation, require p95 latency
   to increase by **less than 10%** over its no-log baseline at the same offered
   rate. Require successful throughput and error rates to stay within agreed
   budgets so rejections cannot hide latency. Require correct log delivery,
   no starvation and stable memory within budget during a sustained run.
4. **Check overload and recovery.** Reject excess reads with 429 and a retry delay,
   keep other tenants and ordinary API operations responsive and verify finite
   reads still progress. Confirm upstream connections and stream slots are released
   after disconnects. Verify latency and active counts recover when load subsides.

Repeat the ramp with isolated trials at each level. Drain queues and verify the
no-log baseline before switching readers. Vary background traffic, Kubernetes client
budgets and database pool limits independently. Compare staggered polling with
synchronized starts. Report offered load, peak in-flight requests, queue waits,
connection refusals and failed requests alongside successful-read latency.

Publish the commands, revisions, configuration, run durations, repeated measurements
and pass/fail results by mode and load level. Include API and Node CPU, memory,
connections, stream metrics and Kubernetes, database and object-store demand.
Link the report from the default-change PR. Missing or failing evidence keeps the
current default in place. Rerun after material changes to the serving path or limits.

## Graduation Criteria

- API streaming works in both modes without delegation or browser access to storage.
- Each supported operation passes equivalent allow, deny and recovery tests through
  both the UI and backend. Retired routes have a documented disposition.
- The production UI server has no Kubernetes workload privileges, mounted storage secrets,
  unnecessary service-account token or direct infrastructure egress. Any projected
  forwarding token is restricted to the backend audience.
- Both installation modes pass denied-access tests, upgrade rehearsal and rollback.
  Publish supported versions, residual service permissions and recovery instructions.
- The log default changed only after both deployment modes passed the published
  [capacity checks](#load-testing-before-changing-the-log-default).

## Decisions Required Before Implementation

| Reviewers | Decision |
| --- | --- |
| [Backend](../../backend/OWNERS) and [frontend](../../frontend/OWNERS) | Agree on the backend owner for each operation, the exact resource it authorizes and which results permit fallback. |
| Backend, frontend and [SDK](../../sdk/OWNERS) | Review the proposed bindings, response shapes, transport tests and generated clients with the first consumer of each operation. |
| Backend and [manifests](../../manifests/OWNERS) | Evaluate grant representations using the preview and approve per-operation permissions before deployment. |
| Frontend and deployment owners | Confirm route consumers, retirement notices, supported versions and upgrade evidence before each cutover. |

## Implementation History

- 2026-11-10: Proposed the initial inventory and API boundary.
- 2026-11-11: Added frontend server and shared image responsibilities.
- 2026-11-18: Separated [versioned task reads][tasks] and documented compatibility constraints.
- 2026-12-11: Selected [#15553] as the first implementation PR for run-bound log
  authorization. Its temporary Node reader still needs direct infrastructure access.
- 2026-12-11: Separated core read tests from final deployment qualification.
- 2026-12-12: Added operation contracts, compatibility checks and route replacements.
- 2026-12-12: Defined the first milestone by backend log delivery with UI access denied.
- 2026-12-13: [#15553] [merged on `main`][log-merge], aligning run authorization
  and fallback across the existing log API and direct reader.
- 2026-12-13: Required load testing before changing the log default and recorded
  the [first comparison][log-load].
- 2026-12-14: [#16479] added the load harness. [#16476] aligned archive dates and
  distinguished lookup outages from access denials. [#16475] cancels pending reads
  when users leave Run Details. [#16478] lets users retry failed saved task log reads.
- 2026-12-15: Documented authorization failures across UI, gateway and API routes.
- 2026-12-16: [#16516], [#16517] and [#16519] merged. Recorded the
  [paired reader results][reader-results] and remaining rollout checks.
- 2026-12-17: Recorded [#16518] and the [large-log tests][large-logs]. Made API
  streaming the required baseline and delegated downloads optional.
- 2026-12-17: Updated the log rollout criteria and [candidate evidence][qualification]
  after archive, authorization and memory measurements.

## Drawbacks

Backend services take on storage traffic, viewer sessions and streaming load.
During migration each adapter adds a compatibility path to test. Define when
each adapter can be retired and measure the cost of each operation before rollout.

## Alternatives

Requiring signed downloads would exclude installations with internal storage and
could weaken revocation or change log formatting. Requiring a dedicated transfer
service adds an operational dependency before its benefit is established.

Keeping infrastructure access in Node preserves two authorization implementations.
Removing every handler at once makes mixed-version recovery difficult. Designing all
new APIs up front ties existing users to features they do not yet use. Incremental
migration lets each operation prove parity before its old path is removed.

## Related Work

Pinned source links describe the [December 11 baseline](https://github.com/kubeflow/pipelines/commit/b1a5ba6c0207c4a186175dc42a89257f7ab79786)
and subsequent log changes through December 14. Relative links open the proposal tree.

[Task snapshots][tasks], [run-wide logs][aggregate] and [log archives][zip] have separate
delivery schedules. The [November design notes][notes] retain candidate schemas and
numerical defaults for comparison. The current issue for each operation owns its
implementation decisions.

[path-advisory]: https://github.com/kubeflow/pipelines/security/advisories/GHSA-9gj7-33j5-r3v3
[artifact-advisory]: https://github.com/kubeflow/pipelines/security/advisories/GHSA-vjhf-6c8f-qhwj
[metadata-advisory]: https://github.com/kubeflow/pipelines/security/advisories/GHSA-j53r-x5f5-j4hr
[metadata-revert]: https://github.com/kubeflow/pipelines/releases/tag/2.18.2
[viewer-advisory]: https://github.com/kubeflow/pipelines/security/advisories/GHSA-j429-j7xw-8j9h
[logs-advisory]: https://github.com/kubeflow/pipelines/security/advisories/GHSA-wg5q-x4j9-qm54
[http-handlers]: https://github.com/kubeflow/pipelines/blob/b1a5ba6c0207c4a186175dc42a89257f7ab79786/backend/src/apiserver/main.go#L642-L650
[artifact-api]: https://github.com/kubeflow/pipelines/blob/b1a5ba6c0207c4a186175dc42a89257f7ab79786/backend/api/v2/artifact.proto
[compat]: https://github.com/kubeflow/pipelines/blob/b1a5ba6c0207c4a186175dc42a89257f7ab79786/backend/src/apiserver/api_compat.go
[routes]: https://github.com/kubeflow/pipelines/blob/b1a5ba6c0207c4a186175dc42a89257f7ab79786/frontend/server/app.ts#L246-L407
[reader]: https://github.com/kubeflow/pipelines/blob/b1a5ba6c0207c4a186175dc42a89257f7ab79786/backend/src/apiserver/resource/resource_manager.go#L1709-L1778
[browser-logs]: https://github.com/kubeflow/pipelines/blob/bce0a54b6f4ee0c144e9fe3c4d8c8a2be5e41659/frontend/src/components/tabs/RuntimeNodeDetailsV2.tsx#L635-L703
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
[qualification]: https://github.com/jeffspahr/jeffspahr-pipelines/blob/8c6d91813078511533b07cad1ce494404ec57243/test/frontend-integration-test/log-load/results/2026-12-17-candidate/README.md
[log-admission]: https://github.com/kubeflow/pipelines/blob/e141d3697dd66d631f04b24ce40e89ad54151532/backend/src/apiserver/server/log_admission.go#L28-L147
[log-handler]: https://github.com/kubeflow/pipelines/blob/e141d3697dd66d631f04b24ce40e89ad54151532/backend/src/apiserver/server/run_log_server.go#L78-L171
[log-clients]: https://github.com/kubeflow/pipelines/blob/e141d3697dd66d631f04b24ce40e89ad54151532/backend/src/apiserver/client_manager/client_manager.go#L387-L435
[structured-logs]: https://github.com/jeffspahr/jeffspahr-pipelines/blob/3d4da521ff94be840b7c0705ea9e49726a5a0002/test/frontend-integration-test/log-load/results/2026-12-17-structured/README.md
[log-soak]: https://github.com/jeffspahr/jeffspahr-pipelines/blob/22c6fe648a8be4fcbb308c33aa3517fd6178d225/test/frontend-integration-test/log-load/results/2026-12-17-soak/README.md
[log-cycles]: https://github.com/jeffspahr/jeffspahr-pipelines/blob/0bb58d00ec73fa2733fa0282f7b6b19a50307c17/test/frontend-integration-test/log-load/results/2026-12-17-cycles/README.md
[large-logs]: https://github.com/jeffspahr/jeffspahr-pipelines/blob/58fa89553e1a92df995581ae2e3ab6954f5ac5f3/test/frontend-integration-test/log-load/results/2026-12-17/README.md
[reader-results]: https://github.com/jeffspahr/jeffspahr-pipelines/blob/2f4ceb407257a23fff10b346d50a9646e7d4daf9/test/frontend-integration-test/log-load/results/2026-12-16/README.md
[log-load]: https://github.com/kubeflow/pipelines/pull/16479#baseline-results
[#15517]: https://github.com/kubeflow/pipelines/issues/15517
[#15518]: https://github.com/kubeflow/pipelines/issues/15518
[#15519]: https://github.com/kubeflow/pipelines/issues/15519
[#15520]: https://github.com/kubeflow/pipelines/issues/15520
[#15521]: https://github.com/kubeflow/pipelines/issues/15521
[log-request]: https://github.com/kubeflow/pipelines/issues/4468
[log-api-origin]: https://github.com/kubeflow/pipelines/pull/4493
[log-rollout]: https://github.com/kubeflow/pipelines/pull/4493#pullrequestreview-509168011
[log-merge]: https://github.com/kubeflow/pipelines/commit/bce0a54b6f4ee0c144e9fe3c4d8c8a2be5e41659
[log-scheduler]: https://github.com/kubeflow/pipelines/blob/b5179097a76de2ce8b0985044272741fe34f62c9/frontend/src/lib/LogReadScheduler.ts#L20-L45
[log-poll]: https://github.com/kubeflow/pipelines/blob/b5179097a76de2ce8b0985044272741fe34f62c9/frontend/src/components/tabs/RuntimeNodeDetailsV2.tsx#L236-L247
[log-text]: https://github.com/kubeflow/pipelines/blob/bce0a54b6f4ee0c144e9fe3c4d8c8a2be5e41659/frontend/src/lib/Apis.ts#L85-L108
[log-default]: https://github.com/kubeflow/pipelines/blob/bce0a54b6f4ee0c144e9fe3c4d8c8a2be5e41659/frontend/server/configs.ts#L244
[#16475]: https://github.com/kubeflow/pipelines/pull/16475
[#16476]: https://github.com/kubeflow/pipelines/pull/16476
[#16478]: https://github.com/kubeflow/pipelines/pull/16478
[#16479]: https://github.com/kubeflow/pipelines/pull/16479
[#15553]: https://github.com/kubeflow/pipelines/pull/15553
[#16516]: https://github.com/kubeflow/pipelines/pull/16516
[#16517]: https://github.com/kubeflow/pipelines/pull/16517
[#16518]: https://github.com/kubeflow/pipelines/pull/16518
[#16519]: https://github.com/kubeflow/pipelines/pull/16519
[#16562]: https://github.com/kubeflow/pipelines/pull/16562
[#16553]: https://github.com/kubeflow/pipelines/pull/16553
[#16549]: https://github.com/kubeflow/pipelines/pull/16549
