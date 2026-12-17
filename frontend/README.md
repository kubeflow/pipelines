# Kubeflow Pipelines Frontend

This section of the codebase contains the Kubeflow Pipelines (KFP) Frontend.

## Current Stack

- React 19 with TypeScript on Vite 8
- Tailwind CSS 4 with Base UI
- TanStack Query v5
- React Router v8 (declarative hash routing)
- Vitest with Testing Library v16 for UI tests
- Vitest for frontend server tests
- Storybook 10 for component development

## Third-party notices

Every production Vite build generates `build/THIRD_PARTY_NOTICES.txt`, served at
`THIRD_PARTY_NOTICES.txt` beneath the UI base URL. Vite inventories the dependencies
in the emitted browser chunks, including lazy-loaded code. The notices include
full license texts, supplemental package notices, the Tailwind license for generated
CSS, and the OFL licenses for copied fonts. This inventory covers browser assets, not the separate Node server.

A bundled dependency without license text fails the build. Restore its packaged
license or add a reviewed, version-pinned upstream copy. `victory-vendor@37.3.6`
omits its root license from npm; [its retained license](third_party/victory-vendor/37.3.6/LICENSE)
comes from the [matching upstream tag](https://github.com/FormidableLabs/victory/blob/v37.3.6/LICENSE.txt).
Its packaged D3 vendor licenses are included too. Recheck this exception when
upgrading Victory. Generated notices stay in build output, not source control.

## Browser support

See the [browser support policy](docs/browser-support.md) for supported channels,
release qualification, and the distinction between product support and compiler targets.

## Quick Start Development

This guide will get you started with development on KFP standalone mode.

### Prerequisites

You will need the following installed in your environment:

* [Docker]
* [Kubectl]
* [Kind]
* [Kustomize]
* [Node] version specified in the [.nvmrc]
* npm version specified in [package.json]

> [!Note]
> MAC users have reported positive experiences using [Docker + Colima] when using Kind environments. Consider
> using a similar setup if you are on a MAC and encountering issues with Docker VM.

### Deploy KFP

Clone and then deploy KFP:

```bash
git clone https://github.com/kubeflow/pipelines.git ${WORKING_DIRECTORY}
cd ${WORKING_DIRECTORY}
make -C backend kind-cluster-agnostic
```

The above command will deploy KFP in standalone mode.
It uses sensible defaults (MySQL database) for quick setup. If you need to customize the backend configuration (e.g., use PostgreSQL instead of MySQL), please refer to the [backend README](../backend/README.md) for advanced deployment options using `dev-kind-cluster`.


You can access the KFP UI by port-forwarding the KFP UI Kubernetes Service:

```bash
kubectl -n kubeflow  port-forward svc/ml-pipeline-ui 3000:80
```

Navigate to [http://127.0.0.1:3000] to view the UI. You will see something like the following:

![KFP UI](docs/images/kfp-ui.png)

Try uploading and running a pipeline and confirm it works! You can use one of the already uploaded templates. You can also follow the [KFP docs] for instructions on how to write and submit a pipeline. You can use [http://127.0.0.1:3000] as your `Client(host=...)` value.

### Local Development

Now that you have had a chance to check out the UI, we will now scale this UI down and run the UI ourselves locally.

Scale the UI down by running the following:

```bash
# End the port-forwarding by pressing ctrl+D in your terminal, then run:
kubectl -n kubeflow scale --replicas=0 deployment/ml-pipeline-ui
```

You can confirm that the previous [http://127.0.0.1:3000] link no longer works.

Now navigate to the KFP frontend folder, install and build your NPM dependencies:

```bash
cd ${WORKING_DIRECTORY}/frontend
npm install --global "$(node -p 'require("./package.json").packageManager')"
npm ci
npm run build
```

Now run the following:

```bash
npm run start:proxy-and-server
```

You should see the following output

```bash
Server listening at http://localhost:3001
```

Follow this link, and you should be directed to the KFP UI the same as before, except this time you are using the UI running in your local environment!

If you enjoy hot reloading when developing the client side React code, you can subsequently run the following command:

```bash
npm run start
```

You should see output indicating the Vite dev server is running, for example:

```bash
VITE v7.x ready in ...
➜  Local:   http://localhost:3000/
...
```

Follow this link, it should also take you to the same UI. The difference here is that whenever you change client side (React) code locally, you will automatically get the new changes in your browser without having to restart your server.

The local dev bootstrap runs under React Strict Mode. Vitest UI tests are configured to do the same through Testing Library's global `reactStrictMode` setting so direct `render()` calls match dev behavior. Production builds remain outside Strict Mode.

### Mock backend shortcut

For fixture-backed client work that does not need a Kubernetes cluster, run:

```bash
npm run mock:api
npm run start
```

The mock backend serves the primary v2 Pipelines, Experiments, Runs, and Recurring Runs list pages with deterministic fixture data. Use `npm run start:proxy-and-server` against a real KFP deployment when validating native tasks and artifacts, pod logs, authentication, or backend behavior beyond those fixtures.

## Visual Regression Testing

When making UI changes, use the smoke test tool to capture screenshots and generate side-by-side comparisons against a base branch. This catches layout regressions, styling issues, and unintended visual changes before they reach review.

### Quick screenshot of your dev server

The fastest workflow — point the tool at your already-running `npm start` server:

```bash
node scripts/ui-smoke-test/smoke-test-runner.js --current-only --use-existing --url http://localhost:3000
```

Screenshots are saved to `.ui-smoke-test/screenshots/pr/`.

### Compare your branch against main

The full workflow — detects changed backend components, ensures a Kind cluster, builds both frontends, captures screenshots from both, and generates a side-by-side comparison with diff percentages:

```bash
node scripts/ui-smoke-test/smoke-test-runner.js --compare main
```

If your PR only touches frontend code, the backend rebuild is auto-skipped since no backend components changed.

### Compare someone else's PR

Fetch and test a PR you don't have checked out locally:

```bash
node scripts/ui-smoke-test/smoke-test-runner.js --compare main --pr 12756
```

Results are saved to `.ui-smoke-test/screenshots/comparison/`. See [scripts/ui-smoke-test/README.md] for the full command reference, troubleshooting, and architecture details.

## Contributing

For a more comprehensive guide on contributing, please read [CONTRIBUTING.md].

<!REFERENCES>
[Docker]: https://docs.docker.com/engine/install/
[Kind]: https://kind.sigs.k8s.io/#installation-and-usage
[Kustomize]: https://kustomize.io
[Node]: https://www.npmjs.com/package/node
[.nvmrc]: .nvmrc
[package.json]: package.json
[CONTRIBUTING.md]: CONTRIBUTING.md
[scripts/ui-smoke-test/README.md]: scripts/ui-smoke-test/README.md
[http://127.0.0.1:3000]: http://127.0.0.1:3000
[Kubectl]: https://kubernetes.io/docs/tasks/tools/#kubectl
[Docker + Colima]: https://github.com/abiosoft/colima?tab=readme-ov-file#docker
[sample pipeline]: https://raw.githubusercontent.com/kubeflow/pipelines/refs/heads/main/test_data/sdk_compiled_pipelines/valid/critical/pipeline_with_env.py
[sample pipeline in yaml]: https://raw.githubusercontent.com/kubeflow/pipelines/refs/heads/main/test_data/sdk_compiled_pipelines/valid/critical/pipeline_with_env.yaml
[KFP docs]: https://www.kubeflow.org/docs/components/pipelines/getting-started/

## Multi-user artifact ownership

With `ENABLE_AUTHZ=true`, artifact previews and downloads first require permission
for the requested namespace. Unsafe keys and known foreign namespace prefixes are
rejected. An exact native Artifact API match in the authorized namespace permits
an existing custom root without requiring `private-artifacts/<namespace>/`.
For example, a registered `s3://bucket/model/team-a-training/result` can be read
without moving the object. Storage endpoint, provider and credential restrictions
still apply independently.

`ARTIFACT_NAMESPACE_OWNERSHIP_MODE=artifact-then-prefix` is the default: a canonical
key under the configured namespace prefix can pass without a metadata lookup.
A genuine no-record result also uses the existing prefix fallback. `artifact-only`
requires a matching native record; it does not require a namespace prefix after
that match. The legacy spellings `mlmd-then-prefix` and `mlmd-only` remain aliases
for these native policies, not a runtime MLMD dependency. Lookup failures deny
access; invalid modes do not enable no-record fallback. Neither mode is an audit
switch. `ARTIFACT_NAMESPACE_KEY_PREFIX` changes the prefix used for those checks.

**This compatibility policy does not establish complete object authorization.**
A tenant can register an arbitrary custom-root URI in its own native metadata. If
the serving credentials can read that object, the metadata match can expose it.
A namespace proxy or distinct Secret name does not prove isolation; stock storage
grants can include shared legacy paths. The
[backend-first artifact API work](https://github.com/kubeflow/pipelines/issues/14031)
must replace this boundary before claiming 3.0 artifact remediation. Metadata
registration, including imported history, is not a trustworthy grant to object bytes.

With `ARTIFACTS_SERVICE_PROXY_ENABLED=true`, HTTP(S) requests use the namespace
artifact service and its `HTTP_BASE_URL` and HTTP credentials. Otherwise the shared
UI serves them using its configuration. Configure each actual serving process;
proxy mode does not require copying namespace HTTP credentials into the shared UI.
Absolute HTTP bases confine every request and redirect to the configured origin
and path. Scheme-less gateways can upgrade to HTTPS on standard ports within
the configured path. For a gateway that redirects to another hostname, add its
exact origin to
`ALLOWED_ARTIFACT_REDIRECT_ORIGINS` in `pipeline-install-config`. Every hop
must also pass the domain regex. The server strips configured authentication
when the origin changes. Redirects are no longer
required to have a namespace-shaped path. Destination controls alone do not prove
object ownership. See [HTTP serving configuration](../docs/operator-guides/server-config.md#http-artifact-serving-configuration).

Updated namespace receivers retain destination, credential, path and response
protections. Old receivers retain their old behavior until their normal rollout
finishes. Central multi-user `volume://` reads remain denied; supported isolated
volume paths are unchanged.

The final 3.0 backend transition must start from actual 2.18 installations without
assuming new storage approvals, readiness records or a versioned receiver protocol
were installed. [#14883](https://github.com/kubeflow/pipelines/pull/14883) is a
reference implementation and test source, not a required intermediate deployment.
The [2.18 rollback](https://github.com/kubeflow/pipelines/pull/15044) is separate:
master retains native Artifact APIs and fail-closed lookup errors, not MLMD's
permissive missing-evidence behavior.

### Pod log access

With `ENABLE_AUTHZ=true`, `/k8s/pod/logs` requires `runid` and `podname`.
The UI forwards the caller's identity to the API server for `readLog`
authorization and persisted run scope. The run's persisted namespace selects the
scope. `podnamespace` cannot redirect the read. Live Pods must carry that run's
`pipeline/runid` label before their logs are read.

Deploy the API first. The compatibility reader requires an authorized JSON
context with an explicit `archiveOnly` flag. An older API can return log text
instead. The UI rejects that response even when the log text looks like JSON.

Run-scoped log responses carry `Cache-Control: private, no-store`, including
errors. An authorized missing source returns HTTP 404 with
`X-KFP-Log-Source: unavailable`. Preserve that header through the gateway.
Only that combination permits Run Details to try an alternate source after a
failed request. An unmarked 404, denial, provider failure, cancellation or
interrupted transfer stops the read. When no executor Pod was recorded, the
UI can still request a recorded log artifact or clearly labeled driver logs.
Each request requires its own authorization.

Standard native historical logs remain accessible after Pod/Workflow garbage
collection. In compatibility mode the UI retains its storage adapter and credentials, and
checks archive hints against the operator-configured store, bucket, and authorized
namespace/workflow path. Tenant Workflow status and ConfigMaps cannot change
that authorization policy. No data copy or per-run migration is required.

For multi-user runs and imported histories in either deployment mode,
`KFP_LOG_ARCHIVE_KEY_FORMAT` configures the authorized archive layout on the UI
and API server. Its default matches the shipped Argo layout.

```text
private-artifacts/{{workflow.namespace}}/{{workflow.name}}/{{workflow.creationTimestamp.Y}}/{{workflow.creationTimestamp.m}}/{{workflow.creationTimestamp.d}}/{{pod.name}}
```

The reader appends `/main.log`. Custom formats must include namespace, workflow
name, and Pod name as separate path segments. Optional date segments locate old
objects; they are not required to match the run's SQL creation timestamp. Retained
history can locate retry-child Pod logs within the authorized workflow path.
If no archive key is recorded, a date-based format requires a stored Workflow
creation timestamp. For these reads, neither server can substitute the task date
from the browser's `createdat` parameter.
Configure the format consistently on both components and match the actual stored
layout. Layouts without namespace/workflow partitions cannot be enabled simply
by allowlisting an endpoint; use a separately authorized logging/storage system
for those objects. This setting validates reads; it does not change Argo's write
configuration or move existing objects.

Native standalone runs ignore `KFP_LOG_ARCHIVE_KEY_FORMAT`. The direct UI reader
checks the live Argo Workflow. Its configured archive fallback uses
`ARGO_KEYFORMAT` unless repository lookup is enabled and the namespace's
`artifact-repositories` ConfigMap supplies a `keyFormat` in
`data.artifact-repositories`. To use a key saved with the run after Workflow
deletion, set `STREAM_LOGS_FROM_SERVER_API=true` on the UI. See the
[archive fallback settings](../docs/operator-guides/server-config.md#upgrade-checks-for-custom-log-archives).

Roll out the API server before the UI, then complete both rollouts. Verify a live
native run, an archived run whose Pod has been deleted, and an imported run if
using namespace transfer. Imported histories can read shared archives under the
same configured store/bucket and namespace/workflow policy, including standalone.
They never look up live destination Pods or Workflows. Importing metadata does
not grant `readLog`: current authorization must cover the original workflow name
in the destination namespace. A forged name cannot authorize a different path.

No log copy or re-import is required for histories retaining those fields. Missing
namespace/workflow scope and foreign archive locations fail closed. Run-specific
standalone UI requests also consult API context to distinguish imports; explicit
native contexts retain the existing direct reader, and standalone calls without
a run ID retain their legacy behavior. API errors cannot trigger an unchecked
fallback. Shared namespace names must represent the same tenant/data authority
across installations; sharing a bucket alone does not establish that authority.

`STREAM_LOGS_FROM_SERVER_API=true` still selects API streaming and requires the
API server's archive storage configuration for historical logs; otherwise the UI
uses its existing adapter after API authorization. API streaming and archives
serve the `main` container. `POD_LOG_CONTAINER_NAME` continues to select the live
container on the UI's direct path. When a custom non-`main` container is selected,
a missing Pod does not fall back to the `main` archive. Authenticated UI archive
reads require `ARGO_ARCHIVE_LOGS=true` and the configured archive bucket; the
shipped deployment already enables this.
For standalone requests with a run ID, only a missing source can trigger
archive fallback. Standalone requests without a run ID keep their legacy
behavior.
