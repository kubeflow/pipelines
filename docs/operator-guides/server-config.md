# Server Configuration

By default, you can use Kubeflow Pipelines deployment manifests as provided,
which aim to offer a standard configuration for most use cases. At the meantime,
customizations are available for more advanced usage.

When deploying Kubeflow Pipelines servers, you can pass various environment variables
to customize the behavior of servers.

## Browser request origin protection

The UI server rejects state-changing browser requests from another origin, including
another port or subdomain. The check runs before UI handlers and API proxies and
requires no token or request-body changes. Normal same-origin UI use and SDK clients
using cookie or bearer authentication continue to work. Native API clients that do
not send `Origin`, `Referer`, or `Sec-Fetch-Site` headers remain supported, including
multipart pipeline uploads. Custom browser integrations must use the same origin;
adding an Authorization header does not exempt a browser request.

By default the expected origin uses the request Host and direct HTTP/TLS connection.
When the browser sends `Sec-Fetch-Site: same-origin`, only the host and port must
match Host, because a proxy may end TLS before the request reaches the UI server.
Current browsers send that header to HTTPS sites. To support browsers that do not
send it when a load balancer ends TLS, configure the external origin as described
below.

For custom reverse proxies, set `UI_PUBLIC_ORIGIN` to the exact externally visible
origin, for example `https://pipelines.example.com` (no path, query, or fragment).
This also supports proxies that rewrite Host. Invalid configuration fails startup.

Alternatively, a proxy that preserves Host and **overwrites** `X-Forwarded-Proto`
with the external `http` or `https` scheme can set `UI_TRUST_PROXY_PROTO=true`.
Only enable this behind a trusted gateway that sanitizes that header; otherwise use
`UI_PUBLIC_ORIGIN`. The shipped multi-user overlay enables this for the Istio
gateway. The OpenShift overlay enables it for its edge-terminated Route, which is
annotated to replace forwarded headers; keep that annotation if you customize the
Route. Forwarded host headers are never used. An explicit public origin takes
precedence over proxy headers. This setting does not enable Express's general proxy
trust behavior.

Custom deployments exposing a cookie-authenticated API server directly must apply
equivalent origin protection at that ingress: the UI guard only covers requests
that pass through the UI server. Safe `GET`, `HEAD`, and `OPTIONS` requests are
unchanged. A rejected mutation returns HTTP 403 with a same-origin guidance message.

## Automatic artifact preview generation

Automatic artifact preview generation is **enabled by default** for supported
Python-component Dataset and Model outputs. It is controlled by pipeline authors,
not by deployment configuration. Use
`@dsl.pipeline(pipeline_config=dsl.PipelineConfig(artifact_previews=False))`
to disable generation throughout a pipeline, or
`@dsl.component(artifact_previews=False)` for a particular component. A pipeline
opt-out also applies to nested pipelines and exit handlers and cannot be
overridden by enabling previews on a component.

These settings are compiled into the pipeline. Recompile and use the updated
pipeline definition when changing them. No preview-specific ConfigMap, mounted
configuration file, profile reconciliation, or API-server/driver setting is
required. Because generation is on by default, set pipeline or component
opt-outs before upgrading sensitive workloads to a supporting SDK.

Dataset previews can contain up to ten rows and twenty columns. Review row
samples and model configuration for sensitive data; pipeline authors can keep
only dataset schema with `@dsl.component(artifact_preview_rows=False)`.
Disabling generation does not remove or hide previously generated, cached,
imported, or manually written previews, and does not change ordinary artifact
production, downloads, or access controls.

The profile controller also propagates `pipeline-install-config`'s
`USERID_HEADER` into namespace artifact servers as `KUBEFLOW_USERID_HEADER`.
This preserves the shared UI's authenticated identity for preview metadata
lookups. If the installation key is absent, both services retain their common
server default. Reload the shared UI's configuration and restart the profile
controller, then wait for its artifact-server Deployment rollouts after changing
that installation setting.

See [Dataset and Model previews](../user-guides/data-handling/artifacts.md#dataset-and-model-previews)
for supported formats, pipeline/component privacy settings, and the file contract.

## Run retention and index preparation

Retention is disabled unless `RUNS_RETENTION_TIME` (archive) or
`ARCHIVED_RUNS_RETENTION_TIME` (delete) is configured. When enabled, the API server
prepares the required database indexes in the background before collection;
API startup does not wait for these builds. If retention was already configured
but paused because indexes were missing, upgrading can now start preparation and
subsequent archival/deletion automatically. Use prepare-only across all replicas
to review that backlog before allowing catch-up.

| Setting | Default | Behavior |
| --- | --- | --- |
| `RUNS_GC_INDEX_BUILD_TIMEOUT` | `12h` | Positive Go duration for each sequential online build attempt; metadata-lock waits stay bounded at five seconds. Server cleanup may continue after cancellation. |
| `RUNS_GC_INDEX_PREPARE_ONLY` | `false` | When true, prepare indexes but never archive/delete runs. Works with retention disabled so indexes can be prepared ahead of activation. |
| `RUNS_GC_INTERVAL` | `6h` | Collection interval; a new leader, completed build or recovery waits a full interval before catch-up. |
| `RUNS_GC_BATCH_SIZE` | `100` | Maximum rows per existing collection batch; catch-up may drain many batches. |

On PostgreSQL, the five-second lock timeout also applies while a concurrent
index build waits for older snapshots, including a long-running transaction
on an unrelated table. Repeated timeouts can leave an invalid index that the
next attempt must rebuild. Check for long-lived snapshots before retrying.

A leadership change or a failed index check restarts the full collection
interval once both indexes are ready. Frequent leadership changes or repeated
readiness failures can postpone collection indefinitely, even with existing
indexes. Check leader stability and database connectivity if the backlog grows.

Use prepare-only consistently across all API replicas and installations sharing
the database. It cannot pause an old leader before its configuration is updated.
For first adoption, leave retention disabled, prepare the indexes, then enable
the desired windows and clear prepare-only when ready for catch-up. Invalid
prepare-only/timeout values fail configuration validation.

Build failures pause GC, not API availability, and retry with bounded backoff.
Interrupted PostgreSQL builds with the exact managed index definition recover
automatically using concurrent drop/rebuild. Active DDL defers recovery; conflicting
definitions require inspection. Coordinate manual changes to managed indexes by
stopping preparation across all replicas first.
Online DDL can still consume substantial resources and briefly delay writes at
metadata locks. Review the [preparation and recovery procedure](https://github.com/kubeflow/pipelines/blob/master/docs/agents/development.md#run-garbage-collection-database-migration)
for capacity planning, PostgreSQL invalid-index recovery and staged activation.

### Run GC metrics

The API server exports these metrics on `/metrics` on every replica, at zero
until that replica collects. Only the lease holder collects. Aggregate gauges
(`kfp_run_gc_leader`, `kfp_run_gc_last_success_timestamp_seconds`) with `max`,
and counters with `sum`, since each replica counts only its own leadership terms.

| Metric | Type | Meaning |
| --- | --- | --- |
| `kfp_run_gc_runs_archived_total` | counter | Runs archived by the archive pass. |
| `kfp_run_gc_runs_deleted_total` | counter | Archived runs deleted by the delete pass. |
| `kfp_run_gc_pass_errors_total{pass}` | counter | Failed batches; `pass` is `archive` or `delete`. The next interval retries. |
| `kfp_run_gc_skipped_passes_total{reason}` | counter | Passes not run or stopped between batches: `config_error`, `prepare_only`, `index_preparation_failed` or `index_unavailable`. |
| `kfp_run_gc_pass_duration_seconds` | histogram | Duration of passes that ran to completion, including passes with failed batches. |
| `kfp_run_gc_last_success_timestamp_seconds` | gauge | Unix time of the last pass on this replica in which every enabled batch succeeded. |
| `kfp_run_gc_leader` | gauge | 1 while the replica holds the `kfp-apiserver-gc` lease and collects; set to 0 as soon as the lease is lost, even if a batch is still finishing. |

The wait after index preparation or a leadership change, and retention cleared
at runtime, are not skips. `kfp_run_gc_last_success_timestamp_seconds` keeps its
value when a replica loses the lease, and is 0 only on replicas that have not
completed a pass since they started. A new leader can wait a full
`RUNS_GC_INTERVAL` before its first pass, so alert only once some replica has
succeeded.

Retention has not completed a pass on any replica in a day:

```promql
max(kfp_run_gc_leader) == 1
  and max(kfp_run_gc_last_success_timestamp_seconds) > 0
  and time() - max(kfp_run_gc_last_success_timestamp_seconds) > 86400
```

The leader keeps reporting 1 while `RUNS_GC_INDEX_PREPARE_ONLY` is set, or after
both retention values are cleared without a restart, but no pass completes, so
this alert fires after a day. Silence it while staging indexes with prepare-only,
and restart the API server after disabling retention.

Batches keep failing:

```promql
sum by (pass) (increase(kfp_run_gc_pass_errors_total[12h])) > 0
```

Collection keeps being skipped:

```promql
sum by (reason) (increase(kfp_run_gc_skipped_passes_total{reason!="prepare_only"}[12h])) > 0
```

With retention enabled, no replica is collecting (use `for: 30m` in the alert
rule):

```promql
max(kfp_run_gc_leader) == 0
```

Keep the stale-success threshold above `RUNS_GC_INTERVAL`, and the `increase`
windows at about twice it, so a failure that repeats once per interval stays in
the window. The values above assume the default six-hour interval.

## API Server workflow service-account checks

By default, the API server enforces the service-account policy for all identities
it finds in a workflow before creating a run or recurring run, retrying a run, or
re-enabling an embedded recurring workflow. It also checks again after plugins
modify a new run. Non-default accounts must be listed in `ALLOWEDSERVICEACCOUNTS`;
in multi-user mode, the caller must additionally have `use` permission on those
`serviceaccounts`. The configured default pipeline runner retains its existing
exemption.

### Audit mode for rollout

`KFP_SECURITY_WORKFLOW_IDENTITY_MODE` defaults to `enforce` (including empty values). Set it to `"audit"` on the
`ml-pipeline` API server deployment to observe the **additional** identity checks
without blocking on their findings:

```yaml
env:
  - name: KFP_SECURITY_WORKFLOW_IDENTITY_MODE
    value: "audit"
```

This mode does not relax the workflow's main service account, including Kubernetes'
`default` account if the main field is empty. Main-account policy is controlled
independently by `KFP_SECURITY_SERVICE_ACCOUNT_MODE`, which defaults to `enforce`. Failures involving
other accounts, including accounts introduced by plugins or retained retry state,
produce structured `security_audit control=workflow_identity mode=audit` warning logs and execution continues for policy denials and incomplete local identity inspection. Authentication failures, authorization transport errors, and SubjectAccessReview evaluation errors remain blocking, even if another policy violation was audited.
These accounts can therefore run without passing the expanded policy while audit
mode is enabled. Use this option temporarily to assess compatibility, then unset
it or set it to `"enforce"` to enforce the checks. It applies to native v2 executions and retained historical workflow identities.

Fail-closed evaluation handling applies to the API server's shared multi-user
authorization checks, not only to workflow service accounts. A non-empty
SubjectAccessReview `evaluationError` is treated as an internal authorization
failure even when the response also includes an allow or deny decision. Restore
healthy authorization evaluation before retrying; ordinary denials without an
evaluation error still return permission denied.

Invalid values fail startup, configuration reload, and request validation. Audit mode emits an exposure warning on startup/reload and is planned for removal in [3.0](https://github.com/kubeflow/pipelines/issues/14367). Apply the same mode to every API server replica and persist it in your deployment configuration.

Warnings include the operation, namespace, workflow name or generated-name prefix,
run ID when available, account name when known, and one of these findings:

| Finding | Meaning |
| --- | --- |
| `account_not_allowed` | The additional account is not allowed. |
| `account_denied` | Kubernetes denied the caller permission to use the additional account. |
| `inspection_incomplete` | The workflow's identities could not be fully collected, for example because a patch is dynamic or uses noncanonical account fields. |

An inspection failure stops collection, so `inspection_incomplete` is **not** a
complete account inventory and later violations may not be reported. Review that
workflow's templates, pod patches and retained execution state before enabling
enforcement. Audit warnings do not include manifests, patch contents or raw error
payloads. Logs may repeat across lifecycle operations and the post-plugin check.

Audit mode does not bypass ordinary workflow validation: fresh submissions still
reject external template references and discard caller-supplied workflow status.
On retained workflows checked during retry or re-enable, an external reference
instead produces an `inspection_incomplete` warning in audit mode. In multi-user mode, scheduled ticks pass through the API and inspect the restored
execution inputs. Re-enabling an embedded schedule also triggers inspection.
Single-user embedded execution paths that do not call the API are not retroactively
inspected. Running workloads are not retroactively reauthorized. See the
[combined mode matrix](scheduled-service-accounts.md#combining-main-account-and-workflow-identity-modes).

### Native execution and historical compatibility

Fresh runs and recurring runs require native PipelineSpec IR; raw Argo workflow
submissions are rejected regardless of audit mode. Historical execution records
remain readable, and acknowledgement or retry checks inspect their retained
identities. For historical static workflows, enforcement requires literal
service-account names and canonical `serviceAccountName` or `serviceAccount`
fields in pod patches. Dynamic patches without validated compiler provenance
remain subject to workflow-identity enforcement or audit policy.

**V2 / compiler-generated workflows:** the compiler's exact
`{{inputs.parameters.pod-spec-patch}}` placeholder remains supported because the
KFP driver constructs the runtime patch without selecting a service account.
Literal accounts elsewhere in the workflow are still checked. V2 creation,
plugin processing, retries and recurring runs use the same enforcement or audit
policy. V2 recurring runs remain retryable when their persisted records contain
both the source pipeline spec and the compiled workflow manifest. Audit mode is
not normally needed solely for the compiler-generated patch.

For a run or recurring job created from a stored pipeline version, retry or
re-enablement grants this exception
only when that exact version still contains its validated V2 source. Deleting
the version or removing its saved source disables the exception; unused supplied
manifests and newer pipeline versions cannot restore it. Static workflows can
still retry or be re-enabled if their service-account checks pass. Legacy V2
recurring jobs with both source manifest fields remain re-enableable when their
authoritative source establishes V2 provenance.

## Frontend Server

When deploying frontend server called `ml-pipeline-ui`, you can pass various environment
variables to customize the server behavior for your namespace. Some examples are shown
in the [ml-pipeline-ui-deployment.yaml](https://github.com/kubeflow/pipelines/blob/b630d5c8ae7559be0011e67f01e3aec1946ef765/manifests/kustomize/base/pipeline/ml-pipeline-ui-deployment.yaml#L32-L50).

### Artifact request limits

Each UI server instance permits 300 artifact requests per minute per user in
authenticated deployments, using the same trusted upstream identity header as
authorization. Standalone and unauthenticated requests share a budget by client
IP instead; caller-supplied identity and forwarding headers do not override it.
The ingress must continue to strip untrusted identity headers before supplying
the authenticated user.

Previews and downloads share this budget across namespaces and base-path aliases.
Requests beyond the limit receive HTTP 429 with a `Retry-After` delay before any
artifact lookup, authorization call, or storage read. The budget is local to each
server process, not a distributed deployment-wide quota.

When the `pipeline-install-config` key `ARTIFACTS_PROXY_ENABLED` is `true`, the
shared UI applies each user's budget once, before forwarding a request to the
namespace's `ml-pipeline-ui-artifact` server. The profile controller sets
`ARTIFACTS_RATE_LIMIT_DISABLED=true` on those generated servers. They run with
authorization disabled and see every forwarded request as coming from the shared
UI, so a second limit would combine all of a namespace's users into one budget.
If a namespace server returns HTTP 429, the shared UI preserves that status and
its delay-seconds `Retry-After` value for previews and downloads.

`ARTIFACTS_RATE_LIMIT_DISABLED` accepts `true` or `1`; any other value keeps the
limit. Generated namespace servers rely on the shared UI for this limit, as they
do for authorization. Do not set the variable on the shared UI or in standalone
deployments, which have no upstream limit. After upgrading, the profile
controller adds the variable to each existing generated Deployment at its next
reconciliation, which rolls that Deployment once.

### Artifact storage endpoint allowlist

For S3-compatible storage, `ALLOWED_ARTIFACT_ENDPOINTS` lists additional exact
trusted origins; a permissive domain regex alone does not authorize a custom
storage origin. See the [custom S3 upgrade example](https://github.com/kubeflow/pipelines/blob/master/manifests/kustomize/README.md#upgrade-example-custom-s3-storage)
for ConfigMap, profile-proxy rollout, alias, and archived-log credential guidance.
HTTP artifact bases use the separate setting described below.

You can configure `ALLOWED_ARTIFACT_DOMAIN_REGEX` to allowlist object storage endpoint
that your frontend server will fetch artifacts from. If the domain that frontend server
tries to fetch does not match the regular expression defined in
`ALLOWED_ARTIFACT_DOMAIN_REGEX`, it will return error to users that the requested domain
is not allowed.

#### Standalone Kubeflow Pipelines deployment

By default, the value for `ALLOWED_ARTIFACT_DOMAIN_REGEX` is `"^.*$"`. You can customize
this value for your users, for example: `^.*.yourdomain$` in the
[ml-pipeline-ui-deployment.yaml](https://github.com/kubeflow/pipelines/blob/b630d5c8ae7559be0011e67f01e3aec1946ef765/manifests/kustomize/base/pipeline/ml-pipeline-ui-deployment.yaml#L32-L50).

#### Full fledged Kubeflow deployment

For full fledged Kubeflow, each namespace corresponds to a project with the same name.
To configure the `ALLOWED_ARTIFACT_DOMAIN_REGEX` value for user namespace, add an entry in `ml-pipeline-ui-artifact`
just like this example in [sync.py](https://github.com/kubeflow/pipelines/blob/b630d5c8ae7559be0011e67f01e3aec1946ef765/manifests/kustomize/base/installs/multi-user/pipelines-profile-controller/sync.py#L304-L310) for `ALLOWED_ARTIFACT_DOMAIN_REGEX` environment variable,
the entry is identical to the environment variable instruction in Standalone Kubeflow Pipelines
deployment.

<a id="http-artifact-migration-for-218"></a>
<a id="http-artifact-migration-for-2-18"></a>
<a id="http-artifact-configuration-on-master"></a>

### HTTP artifact serving configuration

With namespace artifact proxying enabled, HTTP(S) reads use the namespace receiver
and its HTTP configuration and credentials. Direct mode uses the shared UI.
Configure the process that actually serves the request; a proxy-mode upgrade does
not require moving namespace HTTP credentials into the shared UI. The
[backend artifact API plan](https://github.com/kubeflow/pipelines/issues/14031)
will replace frontend-owned policy. The compatibility behavior described here is
not complete object authorization or completed 3.0 migration support.

For a standalone deployment with an existing artifact URI such as
`https://files.example:9443/reports/result.json`, configure a fully qualified
approved base on the frontend server:

```yaml
# Merge into the existing ConfigMap; preserve its other keys.
apiVersion: v1
kind: ConfigMap
metadata:
  name: pipeline-install-config
  namespace: kubeflow
data:
  HTTP_BASE_URL: "https://files.example:9443/reports/"
```

The server retrieves the original URI without appending the hostname or
`reports/` a second time. Existing artifact URIs do not need rewriting. In this
form, the request's scheme, host, and effective port must match the configured
origin, and its path must stay within the configured path boundary. For example,
`/reports-other/file` and `/private/file` are outside `/reports/`. Every redirect
must stay within that origin and path and pass `ALLOWED_ARTIFACT_DOMAIN_REGEX`.
Use a common approved path prefix if your server redirects into a different
download directory on the same origin.

A fully qualified base cannot contain credentials, a query, or a fragment.
Configure supported HTTP authentication through `HTTP_AUTHORIZATION_KEY` and
`HTTP_AUTHORIZATION_DEFAULT_VALUE` on the serving process, rather than embedding
credentials in the URL. The installation configuration propagates the base URL,
not authentication credentials. Query-bearing signed URLs are not a replacement
for the supported artifact path/authentication configuration.

The existing **scheme-less gateway form remains supported**:
`HTTP_BASE_URL=gateway.example/artifacts/`, with an HTTP artifact request for
logical bucket `dataset` and key `result.json`, still fetches
`http://gateway.example/artifacts/dataset/result.json` (or HTTPS when requested).
Keep that form if you intentionally use gateway bucket/path mapping. Adding a
scheme selects the original-URI behavior above; it is not a cosmetic change to a
gateway setting. Neither form permits fetching an arbitrary request-selected
host with an unset base.

For a **scheme-less gateway**, the server checks every redirect:

- On the base hostname, the target must stay within the configured path on the
  same origin. An HTTP-to-HTTPS upgrade on the standard ports (80 to 443) is
  allowed within that path. Subsequent hops back to the gateway require HTTPS. Adding the base hostname to the redirect allowlist
  cannot widen its path or authorize another port.
- For a redirect to a different hostname, set `ALLOWED_ARTIFACT_REDIRECT_ORIGINS`
  in `pipeline-install-config` to a comma-separated list of trusted, exact HTTP(S)
  origins, for example `https://downloads.example:9443,https://cdn.example`.
  Each entry authorizes paths on that origin. The default is empty. If a gateway
  serves downloads through a separate CDN, add its origin before upgrading.
- Every hop must also pass `ALLOWED_ARTIFACT_DOMAIN_REGEX`. The server strips
  configured HTTP authentication on an origin change, including a scheme upgrade.
  Approving a destination does not establish tenant ownership.

Both forms validate the configured path before URL normalization. Use a base
without raw or percent-encoded `.`/`..` path segments, backslashes, invalid
percent encoding, or embedded ASCII control characters (literal or percent-encoded).
Correct these values in the installation configuration; they are rejected with
HTTP 400 on artifact requests, without preventing server startup.

The serving process reads the base and redirect allowlist at startup. After
applying the ConfigMap, restart `ml-pipeline-ui` when it serves HTTP directly. With namespace proxies enabled,
configure HTTP authentication on each serving namespace receiver. The stock
profile controller propagates `HTTP_BASE_URL` and
`ALLOWED_ARTIFACT_REDIRECT_ORIGINS` but does not provision
`HTTP_AUTHORIZATION_KEY` or `HTTP_AUTHORIZATION_DEFAULT_VALUE`. Supply those
credentials through an operator-owned template or controller customization that
preserves them during reconciliation; editing a generated Deployment alone is
not durable. Reconcile the serving deployment as described below. A native Artifact API match can permit a
custom root such as `/reports/`; it does not require rewriting keys or redirect
targets to include a namespace prefix. Known foreign-prefix and unsafe-key checks
remain. The exact metadata match is a compatibility decision, not proof of object
ownership: importer-created records and broad serving credentials can still expose
another tenant's objects. The secure backend replacement is required before this
policy can be described as full artifact remediation.

To roll out either setting to namespace receivers, restart
`kubeflow-pipelines-profile-controller` and wait for its rollout to finish. The controller watches enabled Namespace objects;
restarting its webhook does not enqueue them. Wait for the next hourly resync or
change an annotation on each affected Namespace, as shown in the
[profile-proxy rollout example](https://github.com/kubeflow/pipelines/blob/master/manifests/kustomize/README.md#upgrade-example-custom-s3-storage).
Confirm each generated `ml-pipeline-ui-artifact` pod template contains the expected
`HTTP_BASE_URL` and `ALLOWED_ARTIFACT_REDIRECT_ORIGINS` before checking its
rollout status, which could otherwise report
the previous rollout's completion. Updated receivers enforce the configured
HTTP destination and credential restrictions; older receivers retain their own
behavior until replacement. Preserve the setting and namespace-local credentials
in your installation manifests for later upgrades.

When upgrading from manifests that omitted either setting from profile proxy
pods, the first reconciliation adds its entry even when its value is empty.
With `ARTIFACTS_PROXY_ENABLED=true`, this changes existing artifact-proxy pod
templates and causes a one-time rollout. Subsequent resyncs do not roll unchanged
templates.

Test an existing artifact preview and download after rollout. A missing base
returns HTTP 400 naming `HTTP_BASE_URL`; an invalid base, mismatched origin/path,
or redirect outside the permitted destinations also returns HTTP 400 without fetching the disallowed
destination. Domain-regex rejection remains an additional restriction. Endpoint
configuration does not bypass namespace authorization or artifact ownership
checks. Artifact responses remain attachments, and HTTP archive bytes remain
unextracted.

### TensorBoard proxy signing secret

The frontend signs scoped TensorBoard proxy paths with
`TENSORBOARD_PROXY_SIGNING_SECRET`. The default Kustomize installation initializes
a dedicated random key in the `ml-pipeline-ui-tensorboard-proxy` Secret and
injects its `signing-secret` field into every UI replica. The UI uses
`RollingUpdate` with `maxUnavailable: 0` and `maxSurge: 1`, keeping ready replicas
serving while a replacement starts. Allow capacity for one additional UI Pod.
Existing installations must first complete the upgrade through **2.18**, which
adopts the shared key using `Recreate`; do not upgrade directly from an older
release to these manifests. See [upgrade prerequisites](installation.md#upgrading-existing-installations)
and [rolling UI updates](#rolling-ui-updates-and-rollback-options).

A separate initialization Job generates the key only if the field is absent.
It preserves existing keys, including operator-provided keys, and concurrent
initializers use Kubernetes resource versions to avoid overwriting each other.
The Job can only get and update this named Secret; the UI receives no additional
Secret permissions. UI pods wait for the required Secret field before starting.
The Job has no deadline, so a slow image pull delays initialization instead of
failing it; if the Job stays pending, check its pod events for pull errors.
If initialization fails, check the Job status, its get/update permissions, and
whether an existing key is valid UTF-8 of at least 32 bytes with no NUL characters.
An invalid existing key is never replaced automatically. After correcting a failed
initialization, delete the failed Job and reapply the manifests to retry. If the Secret was deleted, restore it from
backup before starting replacement UI pods. If restoration is impossible,
reapply the manifests to recreate the empty Secret, delete the existing
initializer Job, and reapply again to generate a new key. Restart all UI replicas
together after regeneration. Reapplying alone does not rerun a completed Job.

The Secret manifest intentionally omits `data` and `stringData`. Keep those
fields absent when using automatic initialization, and preserve the Secret
across upgrades and in backups. Reapplying the manifests does not rotate the key.
For GitOps, use apply-based reconciliation and keep generated key data out of
Git. Do not replace, force-recreate, or prune this Secret during upgrades. If
Argo CD reports the generated field as drift, scope `ignoreDifferences` to this
Secret's name and namespace and `/data/signing-secret`, and enable
`RespectIgnoreDifferences=true` to preserve the live value during sync. See
[Argo CD sync options](https://argo-cd.readthedocs.io/en/latest/user-guide/sync-options/#respect-ignore-differences-configs).

The Job name includes a hash of its source template, configured image, and
settings so image upgrades create a new Job without mutating a completed Job's
immutable pod template. Completed Jobs and their generated ConfigMaps can be
pruned after upgrades; do not delete the signing Secret. If an overlay changes
the Job pod template, also add or change a literal in its ConfigMap generator to
force a new Job name.

To use an externally managed key, provide a dedicated random secret of at least
32 UTF-8 bytes with no NUL characters and override the deployment's reference if
necessary:

```yaml
env:
  - name: TENSORBOARD_PROXY_SIGNING_SECRET
    valueFrom:
      secretKeyRef:
        name: my-tensorboard-signing-secret
        key: signing-secret
```

Do not reuse `MINIO_SECRET_KEY` or another application credential. The frontend
refuses to start if the configured signing secret is shorter than 32 UTF-8 bytes
or matches `MINIO_SECRET_KEY`.

**Upgrade and rotation:** the initial upgrade to 2.18 from a storage-derived or
process-local key interrupts the Pipelines UI and invalidates existing TensorBoard
proxy URLs. Wait for the upgrade to complete, then reopen TensorBoard from the
UI to obtain a new URL. Subsequent UI restarts and rolling updates keep URLs
valid while the shared key remains unchanged. Deliberately replacing or losing
the Secret invalidates existing URLs again. After manual rotation, restart every
UI replica to load the new value; use a coordinated restart to avoid serving
with different keys during the transition.

Outside the default manifests, leaving `TENSORBOARD_PROXY_SIGNING_SECRET` unset
still generates a process-local key. This supports local development, but URLs
expire on process restart and replicas cannot share URLs. Configure a shared key
before enabling multiple replicas or rolling updates in custom deployments.

<a id="enabling-rolling-ui-updates"></a>

#### Rolling UI updates and rollback options

Rolling updates are the default on `main` after the required 2.18 upgrade.
During first adoption, old and new UI Pods can use different keys and reject
each other's TensorBoard URLs. The 2.18 manifests retain `Recreate` to avoid that
mixed-key window; this interrupts all Pipelines pages because the TensorBoard
proxy runs in the same Deployment. The separate Kubeflow central dashboard is
not restarted by that change.

Complete the 2.18 rollout before applying the `main` manifests. For the default
installation, check the Secret, the Deployment template and each UI Pod without
printing the key material.

```bash
kubectl -n kubeflow rollout status deployment/ml-pipeline-ui
kubectl -n kubeflow get secret ml-pipeline-ui-tensorboard-proxy \
  -o go-template='{{if and .data (index .data "signing-secret")}}present{{else}}missing{{end}}{{"\n"}}'
ref='.containers[?(@.name=="ml-pipeline-ui")].env[?(@.name=="TENSORBOARD_PROXY_SIGNING_SECRET")].valueFrom.secretKeyRef'
kubectl -n kubeflow get deployment ml-pipeline-ui \
  -o jsonpath="{.spec.template.spec${ref}}{'\n'}"
kubectl -n kubeflow get pods -l app=ml-pipeline-ui \
  -o jsonpath="{range .items[*]}{.metadata.name}{' '}{.spec${ref}}{'\n'}{end}"
```

Expect `present` and a reference to key `signing-secret` in Secret
`ml-pipeline-ui-tensorboard-proxy` for the Deployment and every UI Pod. If a
reference is missing or differs, resolve it before upgrading. Preserve the
Secret through the upgrade. Fresh installations initialize the same key for all
UI Pods and do not need an intermediate 2.18 installation.

Remove any custom `Recreate` override when adopting the `main` default. The
manifest sets `maxUnavailable: 0` and `maxSurge: 1`, so provide capacity for one
additional UI Pod. Keep the key unchanged during rolling updates. Replacing it
requires a coordinated restart and invalidates existing TensorBoard URLs.

To keep `Recreate` and accept UI downtime instead of running mixed versions,
add this entry to `patches` in your Kustomize overlay. Replace the entire
strategy because Kubernetes rejects `Recreate` with a `rollingUpdate` block.

```yaml
patches:
  - target:
      group: apps
      version: v1
      kind: Deployment
      name: ml-pipeline-ui
    patch: |-
      - op: replace
        path: /spec/strategy
        value:
          type: Recreate
```

While old and new Pods overlap, a browser can load the page HTML from one
version and request its JavaScript or CSS from the other. Each image serves
its own build. If the asset names changed, the page can fail to load even
when both Pods are ready. Wait for the rollout to finish, then reload the page.
The shared signing key preserves TensorBoard signatures across replicas.

Operators remaining on 2.18 can optionally enable rolling updates after adoption
using the [2.18 procedure](https://github.com/kubeflow/pipelines/blob/release-2.18/docs/operator-guides/server-config.md#enabling-rolling-ui-updates).

## Proxy

Since KFP 2.5, you can set a server-scoped proxy configuration for the backend by setting any of the following environment variables (in uppercase) in the
API Server deployment. All variables are optional.

- `HTTP_PROXY`
- `HTTPS_PROXY`
- `NO_PROXY`

If `HTTP_PROXY` or `HTTPS_PROXY` is set and `NO_PROXY` is not set, `NO_PROXY` will automatically be set to `localhost,127.0.0.1,.svc.cluster.local,kubernetes.default.svc,metadata-grpc-service,0,1,2,3,4,5,6,7,8,9`.

### Example of an API Server deployment with `HTTP_PROXY`, `HTTPS_PROXY`, and `NO_PROXY` set

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  labels:
    app: ml-pipeline
    application-crd-id: kubeflow-pipelines
  name: ml-pipeline
  namespace: kubeflow
spec:
  selector:
    matchLabels:
      app: ml-pipeline
      application-crd-id: kubeflow-pipelines
  template:
    metadata:
      annotations:
        cluster-autoscaler.kubernetes.io/safe-to-evict: "true"
      labels:
        app: ml-pipeline
        application-crd-id: kubeflow-pipelines
    spec:
      containers:
      - env:
        - name: HTTP_PROXY
          value: http://squid.squid.svc.cluster.local:3128
        - name: HTTPS_PROXY
          value: http://squid.squid.svc.cluster.local:3128
        - name: NO_PROXY
          value: localhost,127.0.0.1,.svc.cluster.local,kubernetes.default.svc,metadata-grpc-service,0,1,2,3,4,5,6,7,8,9
```

### Pipeline URL domains

List any additional download hosts in `PIPELINE_URL_ALLOWED_DOMAINS`,
separated by commas. Use the ASCII (Punycode) form for internationalized
hostnames. For example, enter `xn--bcher-kva.example` for `bücher.example`.
The API server compares the hostname used for the connection with the
configured entries. A Unicode entry will not match its ASCII form.

### Pipeline size limits

The API server enforces three independent byte ceilings. Configure these environment
variables on the `ml-pipeline` deployment and roll out all replicas consistently:

| Environment variable | What it bounds | Default | Supported range |
| --- | --- | --- | --- |
| `MAX_PIPELINE_UPLOAD_BYTES` | Pipeline file/package bytes from multipart uploads, URL imports, and bootstrap files | 33554432 (32 MiB) | 1–134217728 bytes (128 MiB) |
| `MAX_PIPELINE_SPEC_BYTES` | Extracted YAML/JSON, uncompressed pipeline files, and object-store pipeline-spec reads | 33554432 (32 MiB) | 1–134217728 bytes (128 MiB) |
| `MAX_PIPELINE_UPDATE_BODY_BYTES` | Entire HTTP PUT/PATCH body on pipeline and pipeline-version update routes | 33554432 (32 MiB) | 1–134217728 bytes (128 MiB) |

Values are decimal integers in bytes; `64MiB`, zero, negative, and out-of-range
values are invalid. Unset or empty values use the default. Invalid settings prevent
API-server startup; there is no unlimited or audit mode. The upper bound limits
administrator overrides because these paths buffer content in memory; it is not
a guarantee that every deployment can safely accept concurrent requests that large.
Raise limits only after sizing memory for concurrent uploads, decompression, parsing,
and request processing. Prefer moving large embedded artifacts, notebooks, and code
to container images or object storage.

For example, to permit 64 MiB pipeline files and extracted specifications:

```sh
kubectl set env deployment/ml-pipeline -n kubeflow \
  MAX_PIPELINE_UPLOAD_BYTES=67108864 MAX_PIPELINE_SPEC_BYTES=67108864
kubectl rollout status deployment/ml-pipeline -n kubeflow
```

Persist overrides in your deployment/GitOps configuration. The upload ceiling applies
to the selected file, not total multipart framing. Raw YAML/JSON must fit both input
and spec ceilings. Compressed packages must fit the input ceiling and their extracted
specification must fit the spec ceiling. Tar scanning remains bounded by the spec
ceiling plus 1 MiB for headers, metadata, padding, and other entries encountered during
scanning; this derived budget cannot be disabled independently. Remove unnecessary
archive entries if traversal is rejected even though the selected YAML is small.

These settings do not raise ingress/proxy, gRPC, Kubernetes object, or database limits.
Configure and validate the complete request path; raising the KFP limit alone does not
ensure a large pipeline can execute. Processes using the Kubernetes pipeline-upload
client or bootstrap helpers read these same environment variables locally; keep their
configuration consistent where those paths are used.

Multipart upload and update-body size rejections return HTTP 413 with the applicable
ceiling and setting. Other pipeline APIs preserve their existing InvalidArgument error
mapping. API-server logs include `size_limit_exceeded`, the control, limit in bytes,
and configuration name, without logging the rejected payload. Bounded reads do not
measure the full rejected file, so errors report that it exceeds the ceiling rather
than claiming an exact total size. Non-size parsing and transport failures retain
sanitized upload responses.

To return to defaults, remove the overrides and roll out the deployment. Before
lowering `MAX_PIPELINE_SPEC_BYTES`, check stored pipelines accepted under the higher
limit: object-store specifications may no longer be readable for subsequent execution. This
setting does not add a new size check to the existing direct database-spec read path.

### Pipeline lists in multi-user deployments

Pass an explicit namespace to list private pipelines. When
`REQUIRE_NAMESPACE_FOR_PIPELINES` is enabled, omitting the namespace returns
`InvalidArgument`. Otherwise, an omitted namespace requests shared pipelines.
Kubernetes-backed storage returns an empty page for that request because every
pipeline belongs to a namespace. This also applies to the Python SDK's
`get_pipeline_id(name)` lookup, which uses the list API.

## Recurring runs and custom service accounts

See [Service accounts for recurring runs](scheduled-service-accounts.md) for
`ALLOWEDSERVICEACCOUNTS`, scoped controller grants, multi-user upgrade requirements,
and revoking scheduled execution.

### Service-account authorization migration mode

`KFP_SECURITY_SERVICE_ACCOUNT_MODE` accepts `enforce` (default, including upgrades)
or `audit`. Audit temporarily allows service-account policy denials and logs
warnings, restoring the associated security exposure. It does not disable
existing authentication or namespace authorization. See the
[scope, rollout, and migration instructions](scheduled-service-accounts.md#temporary-audit-mode-for-migration).
Audit mode is planned for removal in 3.0.0 ([#14367](https://github.com/kubeflow/pipelines/issues/14367)).

## Runtime API RPC deadlines and retries

Every call that the v2 runtime (driver and launcher) makes to the KFP API server is time-bounded, so a server that accepts a call but never replies cannot leave a runtime component waiting forever. The policy is method-aware:

- **Reads** (`GetRun`, `ListRuns`, `GetTask`, `ListTasks`, `FindCachedTask`, `ListArtifacts`, `ListArtifactTasks` and `GetPipelineVersion`) are retried with randomized, capped exponential backoff. Only `UNAVAILABLE` and a locally enforced per-attempt timeout are retried. Every other status, including `PERMISSION_DENIED`, `UNAUTHENTICATED`, `INVALID_ARGUMENT`, `NOT_FOUND` and a `DEADLINE_EXCEEDED` returned by the server, is returned after the first attempt.
- **Writes** (`CreateTask`, `UpdateTask`, `UpdateTasksBulk`, `CreateArtifact`, `CreateArtifactsBulk`, `CreateArtifactTask` and `CreateArtifactTasksBulk`) get a single attempt bounded by `KFP_RUNTIME_RPC_WRITE_TIMEOUT` and are never retried automatically. A write that times out may still have been committed by the server.
- The caller's own deadline and cancellation always take precedence, including while waiting between retries.
- The timeouts apply to individual RPCs only. They are never applied to the execution of a user component.

The following environment variables configure the policy:

| Environment variable | Description | Default |
| --- | --- | --- |
| `KFP_RUNTIME_RPC_ATTEMPT_TIMEOUT` | Maximum duration of one read attempt | `5s` |
| `KFP_RUNTIME_RPC_TOTAL_TIMEOUT` | Maximum total duration of a read, including all attempts and backoff. It is not reset between attempts | `15s` |
| `KFP_RUNTIME_RPC_MAX_ATTEMPTS` | Maximum read attempts, including the initial call | `3` |
| `KFP_RUNTIME_RPC_INITIAL_BACKOFF` | Initial upper bound for the randomized retry delay | `100ms` |
| `KFP_RUNTIME_RPC_MAX_BACKOFF` | Maximum upper bound for the randomized retry delay | `1s` |
| `KFP_RUNTIME_RPC_WRITE_TIMEOUT` | Maximum duration of the single attempt of a write | `30s` |

Duration values use Go duration syntax, such as `500ms`, `5s`, or `1m`. Timeouts must be positive, the maximum attempts value must be a positive integer, and the maximum backoff must not be smaller than the initial backoff. Invalid configuration makes runtime API client initialization fail with an error that names the setting or constraint.

The write timeout is longer than the read budget because a timed-out write is not retried and its outcome is unknown, so a timeout that is too short turns a slow but successful write into a task failure.

### Where to set the values

- **Launcher** (container and importer executors): set the variables on the API server. Like the `ML_PIPELINE_GRPC_*` settings, values that are set are written into the launcher containers when a run is compiled, so a change applies to runs created after the API server picks it up. Unset variables keep the defaults above.
- **Driver**: the Argo executor driver plugin reads the variables from its own environment. Add them to the `env` list of `sidecar.container` in the `ml-pipeline-driver-agent` ConfigMap.

### Results and logs

| Situation | Result returned to the driver or launcher |
| --- | --- |
| The caller's deadline passes or the caller cancels | The caller's error (`context.DeadlineExceeded` or `context.Canceled`); no further attempt is made |
| A read exhausts `KFP_RUNTIME_RPC_TOTAL_TIMEOUT` | `context.DeadlineExceeded` |
| A read exhausts `KFP_RUNTIME_RPC_MAX_ATTEMPTS` | The status of the last attempt |
| A write exceeds `KFP_RUNTIME_RPC_WRITE_TIMEOUT` | gRPC `DEADLINE_EXCEEDED`, with a message that the write may or may not have been committed |
| Any other error | The server's status, unchanged, after one attempt |

Each retry and each success after a retry is logged at the default (info) level, and every call that ends in a final failure, an exhausted budget or a caller cancellation after it started is logged as a warning. Log lines contain the operation name, attempt count, gRPC status code and elapsed time. Credentials and request payloads are not logged.

## Run log capacity

By default each API server replica admits up to 32 run log requests across the v2 and
v2beta1 routes, including archive context requests. At most 16 requests can
follow live logs. A slow follow occupies its slot until the handler returns.
The request context expires after 30 minutes. Clients should treat interrupted
streams as incomplete.

Set `KFP_LOG_MAX_ACTIVE` (minimum two) to change the total per replica.
`KFP_LOG_MAX_FOLLOW` defaults to half that total, rounded down. It must be
a positive integer below the total so finite reads keep capacity. Invalid
values stop startup. Restart replicas after changing the settings. Neither
setting changes the caller, namespace, TokenReview or SQL limits below.
Keep enough headroom for these limits when lowering the total.

In multi-user mode, at most eight log requests per replica can wait for
TokenReview at once. These requests count toward the global limit. Requests
authenticated by the configured identity header do not need a TokenReview
slot. Absent or malformed credentials without a usable bearer token return
401 even if TokenReview is saturated, provided global admission succeeds.
The slot is released before the run lookup and access review.

Each authenticated caller in multi-user mode can hold eight requests, up
to four of which can follow. Each authorized namespace can hold 16 requests
including up to eight follows. A full caller share rejects before a run lookup.
The namespace check uses the persisted namespace after authorization. These
limits reserve concurrency for other users. They do not reserve throughput
in Kubernetes or isolate clusters.

At most eight log lookups can use the shared SQL pool at once. If the pool
has a configured connection limit, log lookups use at most half of it,
rounded down with a minimum of one. A single-connection pool cannot reserve
a second connection for other operations. Streaming does not hold a lookup
slot. Measure database pressure across all replicas.

Excess requests receive HTTP 429. Wait at
least the number of seconds in `Retry-After` (currently two) and stagger retries.
Do not switch log sources on overload. These limits apply to API requests even
when the UI uses the direct reader for log bytes.

The log reader has separate client-go rate limiters for Pod, SubjectAccessReview
and TokenReview calls. Each inherits `ClientQPS` (default 10 requests per second)
and `ClientBurst` (default 20). To tune Pod reads or authorization independently,
set any of these environment variables on the API server and restart its replicas.

| Log client | Requests per second | Burst |
| --- | --- | --- |
| Pod metadata and logs | `KFP_LOG_POD_CLIENT_QPS` | `KFP_LOG_POD_CLIENT_BURST` |
| SubjectAccessReview (multi-user only) | `KFP_LOG_SAR_CLIENT_QPS` | `KFP_LOG_SAR_CLIENT_BURST` |

Each omitted field inherits its corresponding global setting. For example,
`KFP_LOG_POD_CLIENT_QPS=30` changes only the sustained Pod rate for logs.
TokenReview and ordinary API clients retain the global settings. An explicit
QPS must be a positive finite number and burst must be a positive integer.
Invalid settings for active clients prevent startup. Remove the overrides and
restart to restore inheritance.

A live log read normally uses two Pod calls, one to verify ownership and one
to open the log stream. Budget for authorization separately in multi-user mode.
Check aggregate Kubernetes demand across all replicas before increasing limits.
These settings do not increase admission slots or isolate the shared database.

Monitor `kfp_run_log_active`, `kfp_run_log_rejected_total`,
`kfp_run_log_canceled_total` and `kfp_run_log_duration_seconds` by replica and
request kind (`finite`, `follow`, `context`). For log bytes, also track
`kfp_run_log_first_byte_seconds` and `kfp_run_log_bytes_total`. Compare these
with database utilization and latency for unrelated calls before increasing
replica counts.

## Archived log ownership

Multi-user archived-log reads require run `readLog` authorization and an
operator-owned namespace/workflow-partitioned storage layout.
For multi-user runs and imported histories in either deployment mode, set
`KFP_LOG_ARCHIVE_KEY_FORMAT` on the UI and API server to match the stored layout.
The default matches the shipped Argo layout.

```text
private-artifacts/{{workflow.namespace}}/{{workflow.name}}/{{workflow.creationTimestamp.Y}}/{{workflow.creationTimestamp.m}}/{{workflow.creationTimestamp.d}}/{{pod.name}}
```

The reader appends `/main.log`. Custom formats must retain namespace, workflow,
and Pod placeholders as separate path segments. This setting does not change
Argo's write format or migrate stored objects. General artifact endpoint
allowlisting and tenant ConfigMaps cannot expand log ownership.

### Upgrade checks for custom log archives

For multi-user runs and imported histories, compare a stored log's bucket and
key with the settings below before upgrading.
A mismatch can cause HTTP 403 for archived logs even when live logs still work.
Set these environment variables in your deployment overlay.

| Deployment | Container | Archive bucket | Custom Argo `keyFormat` |
| --- | --- | --- | --- |
| `ml-pipeline` | `ml-pipeline-api-server` | `OBJECTSTORECONFIG_BUCKETNAME` from `pipeline-install-config` key `bucketName` | `KFP_LOG_ARCHIVE_KEY_FORMAT` |
| `ml-pipeline-ui` | `ml-pipeline-ui` | `ARGO_ARCHIVE_BUCKETNAME` defaults to `mlpipeline` | `KFP_LOG_ARCHIVE_KEY_FORMAT` |

Changing `bucketName` alone does not update the UI or the profile controller's
Argo repository. If Argo writes to a custom bucket, configure both readers for
that bucket. Keep `ARGO_ARCHIVE_LOGS=true` on the UI for direct archive reads.
For example, if Argo stores `logs/tenant-a/workflow-a/pod-a/main.log`, set
`KFP_LOG_ARCHIVE_KEY_FORMAT` to
`logs/{{workflow.namespace}}/{{workflow.name}}/{{pod.name}}` on both deployments.

Native standalone runs ignore `KFP_LOG_ARCHIVE_KEY_FORMAT`. Choose the reader
based on where the archive key is available.

- The direct UI reader looks up the live Argo Workflow. After Workflow deletion,
  a 404 lets the UI try its configured archive fallback when
  `ARGO_ARCHIVE_LOGS=true` and an archive bucket is set. With
  `ARGO_ARTIFACT_REPOSITORIES_LOOKUP=true`, the UI looks for a provider's
  `keyFormat` only in `data.artifact-repositories` of the namespace's
  `artifact-repositories` ConfigMap. If that lookup yields no format, the UI
  uses `ARGO_KEYFORMAT`. A format stored only in `data.default-namespaced`
  has no effect.
- The API reader uses the Workflow manifest saved with the run. Set
  `STREAM_LOGS_FROM_SERVER_API=true` on the UI if you need a key retained in
  that manifest after Workflow deletion. If the manifest has no recorded key,
  the API constructs `<prefix>/<workflow name>/<node ID>/<log filename>` from
  its archive configuration.

Upgrade the API first, then the UI. Verify a native run after Pod deletion and
an imported run if you use shared-storage transfer. For run-bound reads, a
non-404 Pod error now stops the request without trying an archive or executor
log artifact. Preserve `Cache-Control: private, no-store` and the
`X-KFP-Log-Source: unavailable` marker on authorized 404 responses. Only a
marked 404 allows Run Details to try another source after a failed Pod read.

Imported histories use the same configured archive policy and never access
live destination Pods. Current `readLog` permission must cover the original
workflow name in the destination namespace. Missing namespace/workflow scope
and foreign paths remain denied.
No re-import or log copying is required for qualifying histories. See the
[full log compatibility guidance](https://github.com/kubeflow/pipelines/blob/main/frontend/README.md#pod-log-access).
