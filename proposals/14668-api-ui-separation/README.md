# KEP-14668: Backend API contracts and UI separation

**Proposed for review** · Jeff Spahr (@jeffspahr) · [#14668] · Target 3.0 on `main`

## Summary

**Move Kubernetes and storage access out of the KFP UI server.** Users should
still be able to read logs, preview artifacts and open TensorBoard when the UI
has no Kubernetes workload permissions, storage credentials or direct network
access to either service.

Today the [Node server][routes] can open a file or contact a Pod itself.
That gives it broad privileges and forces two components to decide which
resources a user may access. For example, permission to see a model's metadata
doesn't establish permission to download its contents.

To preview a model, the UI would send the model's artifact ID. The backend
checks access, identifies the corresponding preview file and returns its contents.

## Proposal

Keep Node for application assets, login, base paths and forwarding the caller's
requests. The browser renders results. The backend authorizes the operation,
resolves the resource and uses scoped credentials. Browser, SDK and HTTP clients
then share the same checks.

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

### Decisions for review

| Direction | What changes for the user or operator |
| --- | --- |
| **Add artifact content APIs** | A preview takes an artifact ID. The backend locates and authorizes the producer's preview file. Only historical sources without IDs need a resolution step. |
| **Add TensorBoard lifecycle and session APIs** | Users keep their viewer links. The backend selects the runtime and authorizes proxy traffic. Node holds no signing key. |
| **Reuse the run log API** | Run Details keeps its existing URLs. Switch to backend streaming by default only after both deployment modes pass qualification. |
| **Stream through the API by default** | Private storage works without browser access. Delegated downloads are optional future work. |
| **Reuse task and health data first** | Add diagnostics, events or deployment information only for supported clients that need more. Retire unused UI routes with notice. |

**Open questions for reviewers**

- How should operators [record storage ownership](#artifact-reader-placement)
  so historical reads still work after a workload disappears?
- Should the multi-user API have
  [permission to read namespace UIDs](#from-run-authorization-to-backend-log-delivery)
  to detect namespace replacement during a stream?

## API change inventory

Paths are relative to `/apis/v2`. New bindings and fields are proposals.
[Backend](../../backend/OWNERS), [frontend](../../frontend/OWNERS) and
[SDK](../../sdk/OWNERS) reviewers should confirm names, fields and generated
clients with the first consumer of each operation.
[Frontend route replacements](#frontend-route-replacement-matrix)
show how existing clients migrate.

### New content operations

[#14031] extends the [Artifact service][artifact-api]. Keep metadata access
unchanged. Require metadata access, proposed `artifacts.readArtifact` and
verified storage ownership for registered content.

| Proposed endpoint | Result and scope |
| --- | --- |
| `GET /artifacts/{artifact_id}/content:preview` | **First delivery.** Bounded Dataset or Model preview JSON from the exact producer sidecar. |
| `GET /artifacts/{artifact_id}/content` | Raw bytes for the artifact or a relative entry, with authorized ranges and validators. |
| `GET /artifacts/{artifact_id}/content:archive` | Streamed tar.gz of the authorized directory. Verify every entry. |
| `GET /artifacts/{artifact_id}/entries` | Paged relative names and metadata when a client needs directory browsing. |
| `POST /artifacts:resolveContent` | For historical data without IDs, resolve provenance, locator and operation to a caller-bound `content_ref` and expiry. |

Use the same supported read suffixes under `/artifactReferences/{content_ref}`.
Reauthorize each use. A reference grants no access by itself. Never retry a
denied artifact ID as a historical locator.

### New viewer operations

[#15518] separates managing a TensorBoard runtime from opening a session.
Check both the viewer permission and the authorized sources. Keep scoped cleanup
available after revocation without restoring data access.

| Proposed endpoint | Contract | Proposed permission |
| --- | --- | --- |
| `POST /viewers` | Namespace, approved profile, sources and request ID to viewer ID and state. | `viewers.create` |
| `GET /viewers/{viewer_id}` | State, profile, selected image and version. | `viewers.get` |
| `DELETE /viewers/{viewer_id}` | Idempotent teardown and session invalidation. | `viewers.delete` |
| `POST /viewers/{viewer_id}:createSession` | Caller-bound proxy path and expiry. | `viewers.connect` |

The backend serves authenticated HTTP and WebSocket traffic on an isolated
viewer origin. Bind each runtime to an immutable profile and source set.
Recheck access during sessions and close revoked connections.

### Existing operations

| Endpoint | Direction |
| --- | --- |
| `GET /runs/{run_id}/nodes/{node_id}/log` | Keep text and `follow`. Check `runs.readLog` and the live or archived source. [#15517] |
| `GET /runs/{run_id}/nodes/{node_id}/artifacts/{artifact_name}:read` | Keep JSON with base64 `data`. Check `runs.readArtifact` and object authority. [#14031] |
| `POST /runs` and `GET /runs/{run_id}` | Propose output-only `Run.readability_warnings[]` for outputs the backend cannot serve. Give a safe remedy without failing creation. [#14031] |
| `GET /runs/{run_id}/tasks/{task_id}` | Reuse task state and warnings for diagnostics. [#15520] |
| `GET /healthz` | Preserve build, mode and optional store information. Keep caller-specific data out of health responses. [#15519] |

### Conditional additions

| Candidate endpoint | When to add it |
| --- | --- |
| `GET /runs/{run_id}/tasks/{task_id}/diagnostics` | A retained client needs observations beyond task state. Require run access and proposed `runs.readDiagnostics`. [#15520] |
| `GET /runs/{run_id}/tasks/{task_id}/events` | Warnings cannot serve an existing consumer. Apply the same checks to every page. [#15520] |
| `GET /system/info` | Health and operator configuration cannot guide a specific client decision. Return only capabilities authorized for the caller and namespace. [#15519] |

### Transport and compatibility

Define typed controls in [canonical v2](../../backend/api/v2) and regenerate
OpenAPI and Go, Python and TypeScript clients. Use explicit HTTP handlers for
content, previews, archives and the [existing streaming routes][http-handlers].
Document binary responses and viewer upgrades separately. Keep the
[compatibility aliases][compat] under `/apis/v2beta1` equivalent without
changing the frozen descriptor.

## Design Details

### Shared identity, authorization and error contracts

Trust caller identity only from authenticated ingress. Strip untrusted identity
headers, authenticate service hops and verify the original caller at each
operation. Bind standalone access to the configured installation. Reject
ambiguous ownership. These checks address earlier failures in
[artifact access][artifact-advisory], [viewer routing][viewer-advisory] and
[run authorization][logs-advisory].

Authorize the exact target before serving bytes, ranges or conditional responses.
Renew access even when a stream is idle. On revocation or expiry, cancel upstream
work and discard buffered output. Surface interrupted transfers to clients.
Never switch sources on denial, outage, cancellation or overload. Exclude
credentials, private locations and content from logs and metrics.

### Content delivery

Always stream live logs through the API after cutover. Support API delivery of
all content with delegation disabled. Only immutable archived logs and raw
artifacts may later support an operator-enabled, client-requested download from
an approved endpoint. Require equivalent bytes, permissions, cancellation and
revocation. A signed URL checked only when opened cannot meet that requirement.

### Artifact reader placement

Use a shared backend reader with tenant-scoped credentials. Remove the
per-namespace `ml-pipeline-ui-artifact` proxy. Only a source that requires a
local mount or private network path justifies a dedicated receiver. The API and
receiver must both enforce the authorized scope.

Use the first preview in [#14031] to compare protected configuration, a database
reservation and a Kubernetes resource with [deployment reviewers](../../manifests/OWNERS).
A URI or shared root cannot prove ownership. Preserve historical access after
Pods and Workflows disappear.
A recreated namespace inherits no access. Verify recovery after loss of the
original cluster separately, and deny reads until current authority is available.

### From run authorization to backend log delivery

KFP [added log streaming][log-api-origin] for [CLI and SDK clients][log-request]
and [kept UI forwarding opt-in][log-rollout]. The first implementation
PR [#15553] [merged in December][log-merge]. Both readers now check run
access through the API.

With the current default [`STREAM_LOGS_FROM_SERVER_API=false`][log-default],
Node requests
`archive_context=true` and reads the bytes itself. With `true`, the API serves
the bytes. An API failure never reactivates the direct reader.

Verify live Pod ownership against the persisted run. Imported runs use only
their authorized archives. An attempted log read permits fallback only on a
404 marked `X-KFP-Log-Source: unavailable` before any bytes arrive. Authorize
the next source separately and label driver output. [#14031] must support
log artifact bytes before switching that part of Run Details.

The prototype in [#15517] detects namespace replacement by comparing UIDs.
This requires cluster-wide `get` on namespaces for the multi-user API service
account and a Kubernetes request at open and each renewal. Review that cost
separately from the existing permission check for `runs.readLog`.

## Frontend Considerations

### Frontend route replacement matrix

[#15520] owns browser and Node changes, including compatibility at root and
prefixed paths. Preserve login, navigation, uploads, specs and transfers.

| Current UI route | Destination or disposition |
| --- | --- |
| `/k8s/pod/logs` | Existing run/node log API with verified run and Pod identity. |
| `/artifacts/:artifactId/preview` | Registered preview by ID. |
| `/artifacts/get`, `/artifacts/:source/:bucket/*`, `/artifacts/*` | Content, bounded extraction or directory archive by ID or scoped reference. |
| `/apps/tensorboard`, `/apps/tensorboard/proxy/*` | Viewer controls and backend sessions. Preserve existing links and supported customization. |
| `/k8s/pod`, `/k8s/pod/events` | Map retained callers to an authorized task or publish a migration and retirement date. |
| `/system/cluster-name`, `/system/project-id` | Optional operator display values. Remove cloud metadata calls. |
| Versioned `/healthz` and API paths | Preserve forwarding and UI build information. Keep internal Workflow routes blocked and retired `/_proxy/*` at 410. |

## Migration Strategy

### Implementation ownership and dependencies

**Run logs demonstrate the boundary first. Other migrations can ship in
parallel.** Pair each backend operation with its UI changes in [#15520] and
deployment tests in [#15521]. Enable viewer sources individually as their
authorization checks pass. Move the signing-key Job and any local receivers
out of the frontend image before removing shared dependencies.

Deploy compatible backend support first. Confirm support explicitly, then
enable the UI per namespace. Roll back only to a version enforcing the same
checks or disable the affected operation. After rollout, retire each direct
reader and its credentials. Remove `archive_context` with the last Node log reader.

### Load testing before changing the log default

Keep API log delivery opt-in until [#15521] publishes passing results in both
modes. At supported load, require less than 10% p95 latency growth for **each**
of run listing, task reads and submission against its own no-log baseline.
Verify correct bytes, bounded overload, cancellation, tenant fairness and
recovery. Repeat after removing the direct reader.

## Test Plan

Test generated contracts, HTTP behavior and both API versions. Run the
production UI with direct Kubernetes and storage access denied in standalone
and multi-user installations. Verify allowed reads, cross-tenant denial,
revocation and failure recovery. Rehearse a populated 2.18 upgrade, mixed
versions, [viewer key continuity][rolling] and rollback. The
[database cutover restrictions][migration] still apply.

## Graduation Criteria

Close [#14668] once every supported route passes through the backend or has
a documented retirement, and the final images pass the combined tests.
Remove UI workload permissions, storage credentials and infrastructure egress.
Restrict any remaining forwarding token to the backend audience. Publish
supported versions, remaining backend permissions and recovery instructions.

## KFP Local Considerations

Local SDK execution is unchanged. A local UI connected to a remote installation
uses that installation's API and authorization rules.

## Alternatives and tradeoffs

Keeping infrastructure clients in Node preserves duplicate access checks.
Moving them to the backend concentrates traffic there, so measure capacity
before switching defaults. Requiring direct storage downloads would exclude
private installations. A dedicated transfer service can follow measured need.

## Related work

[Attempt identity][#15516], [expanded events][#10740], [task snapshots][tasks],
[run-wide logs][aggregate] and [log downloads][zip] can ship independently.
Existing run/node reads require a verified binding even when historical
attempt IDs are unknown.

[artifact-advisory]: https://github.com/kubeflow/pipelines/security/advisories/GHSA-vjhf-6c8f-qhwj
[viewer-advisory]: https://github.com/kubeflow/pipelines/security/advisories/GHSA-j429-j7xw-8j9h
[logs-advisory]: https://github.com/kubeflow/pipelines/security/advisories/GHSA-wg5q-x4j9-qm54
[http-handlers]: https://github.com/kubeflow/pipelines/blob/b1a5ba6c0207c4a186175dc42a89257f7ab79786/backend/src/apiserver/main.go#L642-L650
[artifact-api]: https://github.com/kubeflow/pipelines/blob/b1a5ba6c0207c4a186175dc42a89257f7ab79786/backend/api/v2/artifact.proto
[compat]: https://github.com/kubeflow/pipelines/blob/b1a5ba6c0207c4a186175dc42a89257f7ab79786/backend/src/apiserver/api_compat.go
[routes]: https://github.com/kubeflow/pipelines/blob/b1a5ba6c0207c4a186175dc42a89257f7ab79786/frontend/server/app.ts#L246-L407
[migration]: https://github.com/kubeflow/pipelines/blob/b1a5ba6c0207c4a186175dc42a89257f7ab79786/backend/src/apiserver/migration/mlmd/README.md#production-cutover
[rolling]: https://github.com/kubeflow/pipelines/pull/15242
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
[log-request]: https://github.com/kubeflow/pipelines/issues/4468
[log-api-origin]: https://github.com/kubeflow/pipelines/pull/4493
[log-rollout]: https://github.com/kubeflow/pipelines/pull/4493#pullrequestreview-509168011
[log-merge]: https://github.com/kubeflow/pipelines/commit/bce0a54b6f4ee0c144e9fe3c4d8c8a2be5e41659
[log-default]: https://github.com/kubeflow/pipelines/blob/bce0a54b6f4ee0c144e9fe3c4d8c8a2be5e41659/frontend/server/configs.ts#L244
[#15553]: https://github.com/kubeflow/pipelines/pull/15553
