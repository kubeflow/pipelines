# Upgrade a KFP 2.18.0 installation from MLMD to native metadata

This guide is for KFP administrators rehearsing the upgrade from KFP 2.18.0
with MySQL and ML Metadata (MLMD) to native metadata. Plan a maintenance
window that covers the drain, migration, verification, and possible rollback.
Legacy PostgreSQL installations must stay on the old release. Fresh and
already-native installations start without MLMD.

## Production cutover

Keep production MLMD-backed installations on KFP 2.18. The shipped CLI and API
server refuse legacy cutover and unfinished migration cleanup pending
[nonblocking database cutover qualification](../../../../../proposals/12147-mlmd-removal/database-migration-design.md#production-cutover-qualification).
Use the released CLI for read-only preflight. The upgrade procedure below is
for disposable rehearsals.

### Read-only preflight

Download the `mlmd-migrate-linux-amd64.tar.gz` or
`mlmd-migrate-linux-arm64.tar.gz` asset from the same KFP backend release as the
candidate API image. Extract it on a matching Linux workstation with access to
the KFP database, the installation's MLMD gRPC endpoint, and the Kubernetes API.
Each archive is also available from the matching image publication run. It
includes the binary's source revision, checksum, and release eligibility check. The
matching API-server image also includes the CLI at `/bin/mlmd-migrate`.

```sh
tar -xzf mlmd-migrate-linux-amd64.tar.gz &&
  sha256sum -c SHA256SUMS &&
  ./mlmd-migrate --check-release-eligibility
```

Use the `arm64` archive on ARM64. If the eligibility check fails, limit your
work to read-only preflight. If extraction or checksum verification fails,
obtain the archive again before using the binary.

Set `KFP_MYSQL_DSN_FILE` to the path of an owner-only regular file (mode `0400`
or `0600`) containing one MySQL driver DSN for the KFP database. For remote
MySQL, use `tls=true` with plaintext fallback disabled. Set `KFP_MLMD_ADDRESS`
to your installation's MLMD `host:port` as reached from the workstation. Use
`--mlmd-tls` for a TLS endpoint. For credential headers, use `--mlmd-tls` with
`--mlmd-header-file` pointing to an owner-only file with one `key:value` header
per line. Both MLMD clients default to a 100 MiB receive limit. If the old
installation used a different limit, set `METADATA_GRPC_MESSAGE_SIZE` on the
workstation and in the candidate API container.

```sh
./mlmd-migrate validate \
  --mysql-dsn-file="$KFP_MYSQL_DSN_FILE" \
  --mlmd-address="$KFP_MLMD_ADDRESS"
```

When preparing an API-startup migration, run `validate` with the candidate API's
MySQL account and the same MLMD endpoint, TLS mode, and headers planned for the
upgrade boot. For CLI-first, use the MySQL account that will run the migration.
The CLI rejects headers without `--mlmd-tls`. Reuse the validated settings on
the upgrade boot.
If validation used `--mlmd-tls`, set `MLMD_MIGRATION_TLS=true`. If it used
`--mlmd-header-file`, supply the same headers in `MLMD_MIGRATION_HEADERS_JSON`.

Preflight checks MySQL connectivity and schema support, probes MLMD gRPC, and
reports active runs and owned Workflows that are active or lack final reports.
For legacy MySQL schemas awaiting a table swap, it also verifies access to
metadata-lock information and checks that instrumentation is enabled.
It exits nonzero on blockers or failed checks. Success reflects a point in
time.

Before draining, have the database administrator connect to the KFP schema
as the account that will define the writer-fence view. In the MySQL or
MariaDB client, set `@legacy_writer` to the dedicated legacy writer username
and run the read-only check from the same SQL file used to publish the fence.

```sql
SET @legacy_writer = 'legacy_writer', @writer_fence_preflight = 1;
SOURCE backend/src/apiserver/migration/mlmd/writer-fence.sql
```

Continue only if the SQL runs without errors and `WriterFencePreflightReady`
is `1`. The definer needs read access to `mysql.user` and the schema
privileges for `CREATE OR REPLACE VIEW`. On MySQL,
`performance_schema.processlist` must be enabled and the definer must be able
to see the legacy writer's sessions. MySQL supports `PROCESS` through a
default role. On MariaDB, the definer needs a direct global `PROCESS` grant
for `information_schema.PROCESSLIST` and read access to `mysql.global_priv`
for account lock state.

The CLI operator needs `list` on `argoproj.io/workflows` across all namespaces.
Use `--namespace` and `--deployment` if the API Deployment differs from
`kubeflow/ml-pipeline`. For historical single-user databases whose run and
experiment namespaces are both unset, `--source-single-user` enables the saved
Workflow identity fallback. This check also needs `get` on the API Deployment
and any ConfigMaps it consults for `MULTIUSER`. The released API container
must have an explicit `MULTIUSER=false` environment value consistent with the
installation's established mode. Set it as a literal or supply it through an
immutable ConfigMap. Apply it to the source Deployment and wait for its rollout
before draining. A mounted configuration alone supplies no environment evidence
for the fallback.

### Check disk capacity

Allow temporary disk space for a second `tasks` table and new artifact tables.
The task-table swap and cleanup use a short MySQL metadata-lock timeout.
A transaction on a table related by a foreign key, such as `run_details`,
can delay the swap and a queued swap can briefly delay writes to that table.
If the lock timeout expires, close the blocking transaction before retrying.
The candidate API adds missing `EnableCaching` columns on the released
`jobs` and `run_details` tables using MySQL `ALGORITHM=INSTANT` with a bounded
metadata-lock wait. Run `validate` while the legacy API is serving. On MySQL,
it refuses cutover if either table is compressed and still needs the column.
The migrator repeats the check before writing. If it fails, keep the legacy
release in service until the schema is eligible.

Measure the bytes available on the destination MySQL data volume, for example
with `df -B1` on that volume or the database provider's free-storage metric.
Measure the allocated bytes of the source MLMD database, including indexes. For
an MLMD MySQL database, use the sum of `DATA_LENGTH + INDEX_LENGTH` in
`information_schema.TABLES` restricted to the MLMD schema. The CLI estimates
required space as twice the MLMD database size plus the estimated size of the
legacy KFP tasks table and its indexes. Refresh the measurements before retrying.

Set `KFP_MYSQL_FREE_BYTES` and `MLMD_DATABASE_BYTES` to the measured byte
counts and check capacity. If you verify capacity independently, pass
`--skip-capacity-check` without measurement flags. The CLI logs a warning and
sets `disk_capacity_skipped` in the report. Already-native reports require neither
measurements nor a waiver.

If the copy estimate exceeds the supplied budget and the database is awaiting
cleanup, the capacity check can still succeed after it verifies the recorded
migration evidence against the native rows. The capacity report sets
`cleanup_only` and reports zero bytes required for copying. Preflight leaves
the backup table in place. The migrator repeats verification before dropping it.

```sh
./mlmd-migrate --check-capacity \
  --mysql-dsn-file="$KFP_MYSQL_DSN_FILE" \
  --available-disk-bytes="$KFP_MYSQL_FREE_BYTES" \
  --mlmd-database-bytes="$MLMD_DATABASE_BYTES"
```

## Upgrade procedure

### 1. Prepare the workstation and candidate

Rehearse on a fresh disposable KFP 2.18.0 cluster and databases. Use Bash on a
workstation with `kubectl`, `curl`, `jq`, and access to the intended cluster, KFP MySQL
database, and original MLMD gRPC endpoint. Verify your Kubernetes context and put
the CLI on `PATH` for `cutover.sh`. To build the CLI for a rehearsal:

```bash
kubectl config current-context
go build -tags=mlmd_migration_test -o mlmd-migrate ./backend/src/apiserver/migration/mlmd/cmd/mlmd-migrate
export PATH="$PWD:$PATH"
mlmd-migrate --check-release-eligibility
```

For both execution paths, use a rehearsal API image built from the same commit
as the CLI. Follow the [upgrade workflow](../../../../../.github/workflows/upgrade-test.yml)
to build both binaries with `mlmd_migration_test` and load the rehearsal image
into the disposable cluster. Prepare the candidate Deployment with
zero replicas and MySQL credentials distinct from the old API's dedicated
writer account. The CLI needs schema and data write access for CLI-first, and
the new API needs it for startup and normal operation. Prepare the target API's
ServiceAccount, standard RBAC, and referenced configuration from your overlay.
Keep the candidate pointed at the existing KFP database and storage. The
target startup and liveness probes use port 8889 while API readiness stays
false during migration. See [mixed-platform image verification](#prepare-a-mixed-platform-candidate)
if starting multiple candidate replicas that can report different runtime image IDs.

Save the source API and runtime manifests used by your installation,
including its old images, controller replica counts, and ingress rules for
rollback. Save the old API and recurring-run controller Deployment UIDs
and their Pods' UIDs and nodes before scaling down. Keep the paired MLMD store
available. Identify representative historical runs and save their run, task,
artifact, and lineage details to compare after migration.

Use the installation's values for [preflight](#read-only-preflight)
and [disk capacity](#check-disk-capacity). Keep using the same source endpoint,
TLS mode, and credentials throughout the procedure. Set the names below to
match your installation. If you reuse the API Deployment, update it in place
to preserve its UID. For a separate target Deployment, choose pod selectors
that match only its own Pods. The historical single-user fallback at startup
requires a separate target Deployment.

```bash
kfp_namespace=kubeflow
old_api_deployment=ml-pipeline
target_api_deployment=ml-pipeline
recurring_deployment=ml-pipeline-scheduledworkflow

deployment_args=(
  --namespace="$kfp_namespace"
  --deployment="$old_api_deployment"
  --recurring-deployment="$recurring_deployment"
)
mysql_args=(--mysql-dsn-file="$KFP_MYSQL_DSN_FILE")
source_args=(--mlmd-address="$KFP_MLMD_ADDRESS")
```

Append `--mlmd-tls` and, if needed, `--mlmd-header-file` to `source_args`.
For the historical single-user fallback, append `--source-single-user` to
`deployment_args` and prepare the source Deployment as described in preflight.

For `--gate-only` and migration, the CLI operator also needs `get` on the API
and recurring-run controller Deployments and `list` on Pods in the installation
namespace. The cutover script also needs permission to scale both Deployments.
The CLI and API migration database accounts need `SELECT` on
`performance_schema.metadata_locks` and `performance_schema.setup_instruments`.
Keep MySQL's `wait/lock/metadata/sql/mdl` instrumentation enabled for the
destination tables so the migrator can check for locks before swapping `tasks`.
Run read-only validation before blocking traffic. Active runs and Workflows may
still be reported at this point. Address connectivity and configuration errors
before starting the maintenance window.

```bash
mlmd-migrate validate "${deployment_args[@]}" "${mysql_args[@]}" "${source_args[@]}"
```

### 2. Drain and stop the legacy API

During drain, keep normal API routing and responses. Coordinate a pause in new
work with users and any external submitters. After the legacy API Pods terminate, return HTTP `503` with
`Content-Type: application/json` on all public KFP REST routes, including the
v1 routes served by KFP 2.18.

```json
{"code":14,"message":"Service down while migration underway"}
```

For [Istio](https://istio.io/latest/docs/reference/config/networking/virtual-service/#HTTPDirectResponse)
with the standard `/pipeline` base path, `cutover.sh` adds the offline rule to
the existing `ml-pipeline-ui` VirtualService after shutdown. Preserve gateway
authentication and keep routing reconciliation from removing the rule during
maintenance.

To reopen after validation or rollback, remove the temporary rule. The check
guards the original routes if another change has reordered the rules.

```bash
kubectl -n "$kfp_namespace" patch virtualservice ml-pipeline-ui --type=json \
  -p '[{"op":"test","path":"/spec/http/0/name","value":"mlmd-maintenance"},{"op":"remove","path":"/spec/http/0"}]'
```

Where public gRPC is exposed, switch to `UNAVAILABLE` with the same maintenance
message after shutdown and verify it with a native client. Keep the old internal
`ml-pipeline` Service reachable by the persistence agent, driver, and launcher
during drain. Keep the offline response active through retries and validation
or rollback.

Suspend any automation that could restore the old replicas or recurring
triggers. Set `KFP_MLMD_MAINTENANCE_URL` to the public KFP API base URL, without
the `/apis/v2/runs` suffix. If the gateway requires credentials, set
`KFP_MLMD_MAINTENANCE_CURL_CONFIG` to a private curl config file containing the
authentication options, such as an authorization header or client certificate.
For a multi-user source, set `KFP_MLMD_SOURCE_RUN_NAMESPACE` to a source
profile namespace where those credentials can list runs. This scopes the
public `ListRuns` probe before shutdown. Use the profile namespace even when
the API Deployment lives in a different namespace. Leave the variable unset
for a single-user source.
For additional public hosts, list their base URLs in
`KFP_MLMD_MAINTENANCE_ALTERNATE_URLS`, one per line ending in `/pipeline`.
Bind each host explicitly to the same `ml-pipeline-ui` VirtualService. The
script uses the same curl config for every host.

If `STREAM_LOGS_FROM_SERVER_API` is enabled on the UI, set
`KFP_MLMD_MAINTENANCE_API_LOGS=true` to include the log alias in the offline rule.

Run the drain script from the repository root.
The script requires `KFP_MLMD_MYSQL_DSN` even when you pass a DSN file. The
example sets it only for the script invocation.

```bash
KFP_MLMD_MAINTENANCE_URL="$KFP_MLMD_MAINTENANCE_URL" \
KFP_MLMD_MYSQL_DSN="$(cat "$KFP_MYSQL_DSN_FILE")" \
  bash backend/src/apiserver/migration/mlmd/cutover.sh \
  "${deployment_args[@]}" "${mysql_args[@]}" "${source_args[@]}" \
  --available-disk-bytes="$KFP_MYSQL_FREE_BYTES" \
  --mlmd-database-bytes="$MLMD_DATABASE_BYTES"
```

The script requires read and patch access to the `ml-pipeline-ui` VirtualService.
It checks the normal public routing, verifies that `ListRuns` succeeds, and
checks the preliminary disk estimate before pausing recurring triggers. For a
CLI-first cutover with independently verified capacity, replace the measurement
flags with `--skip-capacity-check` here and on the migration command. Startup-only
migration still requires the byte counts in the API deployment configuration.
The script waits for terminal reports and runs `validate` with
the old API still running. After scaling it to zero and waiting for its Pods to
terminate, the script adds the offline rule and checks every REST method and route. If you
abandon the attempt before migration writes, verify the old API and MLMD are
healthy before restoring routing and controller replicas.

On other gateways or custom base paths, prepare an equivalent offline rule for
use after shutdown. For a manual cutover,
check release eligibility and run `mlmd-migrate check-cutover-capacity` with the
same MySQL and capacity options before scaling the recurring controller to zero. Wait
for its Pods to terminate. Run `mlmd-migrate --drain-check` until it passes,
then run `mlmd-migrate validate` with the same deployment and source options.
Scale the legacy API to zero after validation and wait for its Pods to
terminate. Then enable and verify the offline response. Both
Deployment waits use `mlmd-migrate --wait-for-deployment-pods`.

### 3. Establish the writer fence

Confirm the old API and recurring controller processes have stopped. If a Pod
was force-deleted or disappeared without a confirmed shutdown, inspect its
node or container runtime. Stop MLMD writers, including the legacy
`metadata-writer` Deployment if your installation uses it, and leave the
original MLMD gRPC endpoint reachable for reads.

Have the database administrator lock every database account entry for the
legacy username and close any remaining sessions. Confirm old clients have
no other writer credentials or proxy route. The shipped
[`writer-fence.sql`](writer-fence.sql) creates an administrator-owned view
in the destination KFP schema after these checks. In the database client,
set the following session values before sourcing the file.

| SQL session value | Input |
| --- | --- |
| `@writer_fence_preflight` | `0` to publish the view |
| `@namespace`, `@old_api`, `@old_api_uid` | Namespace, name, and UID of the stopped legacy API Deployment |
| `@scheduler`, `@scheduler_uid` | Name selected by `--recurring-deployment` and UID of that stopped Deployment |
| `@legacy_writer` | Dedicated legacy database username |

In that same MySQL session, run `SOURCE` with the path to `writer-fence.sql`.
Startup uses this record for scheduler discovery, including after a CLI-first
upgrade.

Grant the CLI and candidate API accounts `SELECT` access to the view. Keep the
definer's catalog and session visibility in place through validation. From the
workstation, verify the fence.

```bash
mlmd-migrate --gate-only "${deployment_args[@]}" "${mysql_args[@]}"
```

After the command reports `{"status":"fenced"}`, take a restorable backup of the
KFP MySQL database. Exclude `mlmd_cutover_fence` from the backup. For a logical
dump, use `mysqldump --ignore-table=<kfp-schema>.mlmd_cutover_fence` with your
installation's connection settings. Keep the fence active through API startup
and validation. Keep the original MLMD store or its backup for recovery.

### 4. Choose an execution path

For **startup-only**, proceed to [the first upgraded API boot](#5-deploy-and-start-the-upgraded-api).
For **CLI-first**, keep both APIs stopped and run the command below. Both paths
use the same [migration engine](../../../../../proposals/12147-mlmd-removal/database-migration-design.md)
and the same MySQL advisory lock.

The engine repeats the preliminary check, then reserves additional space for
split metric rows before writing. The migration can require more free space
than the standalone check reports. Check the destination API server's
`MULTIUSER` configuration. Pass `--multi-user=true` for multi-user or
`--multi-user=false` for single-user, including when the destination leaves
`MULTIUSER` unset. Use the same flag when resuming a migration that needs to
rebuild its plan. The example uses a single-user target. Save diagnostics for
each attempt.

```bash
attempt_dir=$(mktemp -d)
printf 'Migration diagnostics are in %s\n' "$attempt_dir"
mlmd-migrate "${deployment_args[@]}" "${mysql_args[@]}" "${source_args[@]}" \
  --multi-user=false \
  --available-disk-bytes="$KFP_MYSQL_FREE_BYTES" \
  --mlmd-database-bytes="$MLMD_DATABASE_BYTES" \
  > "$attempt_dir/report.json" 2> "$attempt_dir/migration.log"
```

The CLI preserves eligible MLMD fingerprints in task status metadata and puts
only verified native keys in `tasks.Fingerprint`. It fixes the 90-day cutoff
in `mlmd_migration_state` on the first migration attempt. A producer whose
inputs cannot reproduce its source fingerprint gets an error log and a
`cache_key` entry in the report's skipped list; that skip does not block
migration completion. Custom keys are also skipped because the native lookup
does not retain their legacy pipeline scope. Cached reuse rows are never native
lookup targets.

The report counts verified cache candidates, newly written keys, and candidates
whose existing keys were preserved. Copied and skipped counts group source
entities by kind. The separate table totals include each row from a metric split.

Successful CLI attempts write `status: complete`, row counts, warnings, and
skipped source entities to the JSON report. Incomplete attempts exit nonzero
and write errors and any available skip diagnostics to standard error.

### 5. Deploy and start the upgraded API

For **startup-only**, set these environment variables in the candidate's API
container. Use the same MLMD store as validation and use a host and port
reachable from inside the Pod.

| Environment variable | Value |
| --- | --- |
| `METADATA_GRPC_SERVICE_HOST`, `METADATA_GRPC_SERVICE_PORT` | Original MLMD gRPC host and port |
| `MLMD_MIGRATION_AVAILABLE_DISK_BYTES`, `MLMD_MIGRATION_DATABASE_BYTES` | The byte counts from the capacity check |
| `MLMD_MIGRATION_TLS` | `true` when the MLMD endpoint uses TLS |
| `MLMD_MIGRATION_HEADERS_JSON` | JSON object with one string value per gRPC header. Use a Secret for credentials. |

If your MLMD endpoint requires repeated header names, use CLI-first with the
header file.

For either path, keep the `POD_NAME` and `POD_NAMESPACE` downward API entries
from the standard Deployment. Set `KFP_MLMD_API_DEPLOYMENT` on the target if its
Deployment name differs from `ml-pipeline`. For the historical single-user
fallback, set `MLMD_MIGRATION_SOURCE_SINGLE_USER=true` on a single-user target.
Retain the released source Deployment in the same namespace, scaled to zero
with no remaining Pods, and set `MLMD_MIGRATION_SOURCE_DEPLOYMENT` to its name.
Allow the target to read
the source Deployment and any ConfigMaps consulted for `MULTIUSER`. Keep the
released Deployment until startup has finished, including any transfer identity
reconciliation after a CLI-first upgrade.

Set `KFP_CANDIDATE_MANIFEST` to your prepared zero-replica manifest. Install the
target API's standard RBAC and required config first. Apply the manifest and
grant temporary permissions before starting the candidate. Startup can need
the grant after either path to reconcile the legacy transfer identity. Apply
only the API and its prerequisites at this point so the recurring controller
stays stopped and the migration keeps access to the existing databases. Run
these commands from the repository root.

```bash
kubectl -n "$kfp_namespace" apply -f "$KFP_CANDIDATE_MANIFEST" &&
  bash manifests/kustomize/components/mlmd-maintenance/render-migration-rbac.sh \
    "$kfp_namespace" "$target_api_deployment" "$recurring_deployment" \
    "$old_api_deployment" > migration-rbac.yaml &&
  kubectl apply -f migration-rbac.yaml
```

The renderer reads the ServiceAccount from the live candidate Deployment.
The grant allows that account to list Workflows cluster-wide and read the
named Deployments. The API also needs permission to list Pods in its namespace,
which the standard API role provides. Save the generated grant for cleanup.

Keep the public gate in place. Start one candidate replica and monitor its logs
and readiness. Set `KFP_ROLLOUT_TIMEOUT` to the wait budget planned for the
rehearsal, for example `30m`, and allow that time in the candidate Deployment's
`progressDeadlineSeconds`. If readiness times out, inspect the logs and
follow [Retry and rollback](#retry-and-rollback).

```bash
kubectl -n "$kfp_namespace" scale "deployment/$target_api_deployment" --replicas=1
kubectl -n "$kfp_namespace" rollout status "deployment/$target_api_deployment" \
  --timeout="$KFP_ROLLOUT_TIMEOUT"
kubectl -n "$kfp_namespace" logs "deployment/$target_api_deployment" -c ml-pipeline-api-server
```

### 6. Validate and reopen

1. Confirm the candidate is Ready. For startup-only, review the logs from the
   migration attempt and look for `MLMD startup migration complete`. If the
   container restarted after migrating, the line may be in its previous logs.
   For CLI-first, check that `status` is `complete` in the saved CLI report.
   Review skipped records and warnings. Retain the original MLMD store or backup
   for recovery.
2. From an authenticated internal route, read the historical runs you saved
   before migration. Use `GET /apis/v2/runs/<run-id>?view=FULL` and
   `GET /apis/v2/runs/<run-id>/tasks` to compare run and task status and inspect
   task links to artifacts. Verify representative artifacts with
   `GET /apis/v2/artifacts/<artifact-id>` and lineage with
   `GET /apis/v2/artifact_tasks?run_ids=<run-id>`. Keep the public gate in place
   if validation fails.
3. Remove the upgrade-only MLMD settings and revoke the grant with
   `kubectl delete --ignore-not-found -f migration-rbac.yaml`. Make the old MLMD
   endpoint unavailable to the candidate while retaining the store for rollback.
   Restart the API and repeat the historical reads to verify it can now serve
   without MLMD.
4. With public traffic still blocked, apply the target release's workflow
   controller, executor plugin, persistence agent, and recurring-run controller
   configuration from your installation overlay. Verify that the internal
   `ml-pipeline` Service routes to the target API. Keep the recurring controller
   scaled to zero until you intend schedules to resume. Use an internal route
   to run a disposable pipeline that produces an artifact, with caching disabled.
   Verify that native task and artifact data and the final Workflow report are
   stored. Restore the intended API and controller replicas and the public
   routes. Verify that public `ListRuns` succeeds again. Leave the old MySQL
   account locked.
   The [disposable CI runner](../../../../../.github/resources/scripts/run-mlmd-upgrade.sh)
   exercises the restart, native runtime, and one-off and recurring run checks.

### Retry and rollback

The task, artifact, and lineage copy streams group whole source records into
transactions of up to 100 destination rows and 1 MiB of estimated encoded data.
If a single source record exceeds either budget, the migrator logs its source
identity, row count, and estimated size, then gives it a dedicated transaction.
A split metrics artifact commits as a unit even when it spans several SQL
statements. The byte estimate sizes batches. Transaction duration and MySQL
resource use depend on the data and database configuration.

Before writing, the engine checks that each source artifact fits in a
transaction of at most 100 destination rows and 16 MiB of estimated payload.
The estimate counts metadata for every destination row. The limit also applies
when the CLI uses `--skip-capacity-check`. If a source artifact exceeds either
limit, preserve the source and use a migrator that supports larger records.
A retry can validate and reuse a complete oversized record that an older
migrator already committed.

If migration fails, keep the API traffic gate in place. Fix the cause and rerun
the CLI or restart the new API. If the metadata lock check refuses the table
swap, have the database administrator release the blocking transaction before
retrying. The migrator retains the staged rows. If the old writer could have
changed either store while the fence was lost, reconcile the data or roll back
before retrying.
Reuse the original installation's MLMD endpoint
for every retry that still needs to validate data. Pending cleanup can finish
without MLMD if the destination still matches the counts and content hashes
recorded at validation. If evidence is missing or differs, cleanup retains
`tasks_pre_migration`. Supply the original MLMD endpoint and current disk
measurements to revalidate and repair with either entry point. Save the CLI
report and error log or the API server logs for each attempt before retrying.
For a restarted container, collect its previous logs before deleting the Pod. Keep the original
MLMD store or a backup available until you have reviewed skip diagnostics and
validated the upgraded installation.

To roll back before reopening traffic, keep the maintenance gate and recurring
triggers paused throughout the restore.

1. If you staged the target runtime, stop its controllers and quiesce any smoke
   runs. Scale the upgraded API to zero and verify its processes and database
   sessions have stopped. Revoke the temporary grant with
   `kubectl delete --ignore-not-found -f migration-rbac.yaml` if you applied it.
2. Restore the pre-upgrade KFP MySQL backup into a clean schema, or use a
   snapshot restore that replaces the migrated schema. Then re-enable the
   legacy MySQL account, restore access to the preserved MLMD endpoint, and
   restore the saved KFP 2.18 API and runtime configuration. Connect the old API
   to the restored database. Keep recurring runs paused through validation.
3. Point the internal Service back to the old API if its routing changed. Verify
   legacy run and task reads through that Service. Restore the original public
   routing, recurring-run controller, and deployment automation. Verify that
   public `ListRuns` succeeds again.

**After traffic reopens, restoring the backup is disaster recovery and can
discard writes accepted since the backup.**

### Prepare a mixed-platform candidate

If the candidate's API replicas can report different runtime image IDs, pin
the API container in the candidate Deployment to the release image index digest.
Create the `pipelines.kubeflow.org/mlmd-cutover-image` annotation on the
Deployment metadata. Its JSON value contains `index`, a string with the exact
registry index or manifest-list bytes. If your runtime reports image config
digests, include `manifests`, an object mapping each relevant child manifest
digest to its exact registry bytes. Use raw registry output so the digest
check sees the original whitespace and field order.

Prepare and check the candidate before the maintenance window. In this
example, `image` is the digest-pinned image in `candidate-deployment.yaml`.

```sh
docker buildx imagetools inspect --raw "$image" > index.json
jq -cn --rawfile index index.json '{index: $index}' > image-evidence.json
```

For each platform whose runtime reports a config digest, use its runnable
manifest digest from the index as `child_digest`.

```sh
docker buildx imagetools inspect --raw "${image%@*}@$child_digest" > child.json
jq -c --arg digest "$child_digest" --rawfile child child.json \
  '.manifests[$digest] = $child' image-evidence.json > image-evidence-next.json
mv image-evidence-next.json image-evidence.json
```

Attach the evidence locally and validate the exact Deployment you will apply.
Use this check before either migration path, including CLI-first upgrades with
a separate candidate Deployment.

```sh
kubectl annotate --local -f candidate-deployment.yaml --overwrite \
  "pipelines.kubeflow.org/mlmd-cutover-image=$(cat image-evidence.json)" \
  -o yaml > prepared-deployment.yaml
mlmd-migrate validate-candidate < prepared-deployment.yaml
```

Candidate validation reads the manifest from stdin. If the CLI sees the
annotation on the scaled-down Deployment, its writer-fence check also
validates it before migration writes. At startup, the annotation is needed
when the API replicas' runtime IDs differ. The guard verifies each replica's
image against the pinned index and still rejects old or terminating pods.

## Verify the implementation

The MySQL regression suite uses `KFP_MLMD_MYSQL_TEST_DSN` pointing to a
disposable loopback server. Set `KFP_MYSQL_TEST_DSN_FILE` to the path of an
owner-only file containing that test DSN. The suite creates and drops uniquely
named test databases, replays the pinned 2.17 and 2.18 schemas, runs the built
CLI against a fixture gRPC server, checks interruption and repeated runs, and
compares manual artifact-table SQL with the native GORM schema:

```sh
KFP_MLMD_MYSQL_TEST_DSN="$(cat "$KFP_MYSQL_TEST_DSN_FILE")" \
  go test ./backend/src/apiserver/migration/mlmd -run 'TestMySQL|TestBuiltCLI' -count=1
```

The pinned upgrade workflow runs CLI-first and startup-only upgrades with
both databases restored from the same release dump. It checks the serving APIs,
restarts without MLMD, then restores the KFP backup and verifies the old API.
The backend presubmit retains the smaller SQL, fixture-RPC, and startup tests.

## Measure disposable upgrade scale

Manually run the **KFP upgrade tests** workflow on the candidate ref. Select
`mlmd_scale_executions` of `1000`, `10000`, or `100000`. Each dispatch runs
CLI-first and startup-only on fresh Kind databases. The default setting runs
the pinned correctness and rollback lanes. Scale runs use the tagged test
binaries and end after verifying the migrated history and collecting evidence.

The scale runner adds deterministic terminal history to the 2.18.0 dump. Every
ten synthetic executions belong to one run with a saved Workflow manifest,
one root, nine producers, nine datasets, and nine output links. The scale run
checks total native row counts and verifies the parent and output links of the
first and last synthetic runs through the API.

### Run and download measurements with the GitHub CLI

Authenticate with `gh auth login`. Use the repository and pushed branch or tag
that contain the [upgrade workflow](../../../../../.github/workflows/upgrade-test.yml).
Dispatch requires permission to run Actions in that repository.

```bash
repo='OWNER/REPO'
candidate_ref='YOUR_BRANCH_OR_TAG'
executions=1000
gh workflow run upgrade-test.yml --repo "$repo" --ref "$candidate_ref" \
  -f "mlmd_scale_executions=$executions"
```

Use the run ID from the URL printed by `gh workflow run`. If your GitHub CLI
doesn't print a URL, list the dispatches for the ref and select the run you
just started. To retrieve an existing run, start with its ID.

```bash
gh run list --repo "$repo" --workflow upgrade-test.yml \
  --branch "$candidate_ref" --event workflow_dispatch \
  --json databaseId,createdAt,headSha,status,url
```

```bash
run_id='YOUR_RUN_ID'
evidence_dir="./mlmd-scale-$run_id"
gh run watch "$run_id" --repo "$repo"
gh run download "$run_id" --repo "$repo" \
  --pattern 'mlmd-upgrade-*' --dir "$evidence_dir"
find "$evidence_dir" -name scale-summary.json -print -exec jq \
  '{observed_outage_seconds, durations_seconds, cli_peak_rss_bytes,
    sampled_peak_working_set_bytes_by_container, sampled_peak_disk_growth_bytes}' {} \;
```

For a rerun, use the artifacts with the same attempt suffix for both modes. If
a lane fails before producing its summary, inspect the logs and raw samples
retained in its artifact.

### Measure restart and compare with a clean migration

Dispatch the same workflow with a scale size and resume measurement enabled.
This runs a clean and an interrupted upgrade for each entry point on separate
disposable databases. The comparison job requires matching completion counts
and content digests for tasks, artifacts, and lineage. Use **Re-run all jobs**
when repeating a failed sample so all four artifacts have the same attempt.

```bash
gh workflow run upgrade-test.yml --repo "$repo" --ref "$candidate_ref" \
  -f "mlmd_scale_executions=$executions" -f mlmd_measure_resume=true
```

The interruption aborts a task copy transaction near the middle of the
synthetic history. The runner confirms that earlier transactions committed,
removes one row from that committed prefix to model an interior gap, then
restarts the same entry point and checks that the gap is repaired.
`resume-checkpoint.json` records the committed row count and the two task IDs.

`scale-summary.json` reports `migration_seconds` from invocation to CLI exit
or to the first successful native read in startup-only mode. For a resumed
lane, the clock starts after removing the interruption and creating the gap.
`migration-sql.json` counts response-bearing MySQL Query, Prepare, and Execute
commands from execution of the engine's advisory lock acquisition through its
release. It reports staging verification SELECTs before the first resumed
write separately. Startup classification, schema reconciliation, connection
handshakes, and MLMD RPCs are outside these SQL counts.

### Collect measurements locally

From the repository root, use a fresh disposable Kind cluster named
`kfp-mlmd-upgrade`. Follow the [upgrade workflow](../../../../../.github/workflows/upgrade-test.yml)
to deploy the pinned 2.18.0 release, build the rehearsal CLI, and load the
matching rehearsal API image. The shell runner needs `kubectl`, Docker, Python
with the [fixture dependencies](fixturetools/requirements.txt), `jq`, and GNU
`time`. Set `RUNNER_TEMP` to the local directory that contains the
`mlmd-rehearsal` build directory.

```bash
mode=cli-first
evidence_dir="$(mktemp -d)"
MLMD_UPGRADE_SCALE_EXECUTIONS=1000 \
  bash .github/resources/scripts/run-mlmd-upgrade.sh "$mode" \
  kfp-api-server:mlmd-rehearsal "$RUNNER_TEMP/mlmd-rehearsal/mlmd-migrate" "$evidence_dir"
jq . "$evidence_dir/scale-summary.json"
```

To measure startup migration, set `mode=startup-only` and use a fresh
disposable installation and database. Each scale run leaves the disposable
installation upgraded.

For a local resume sample, set `MLMD_UPGRADE_SCENARIO=resume` on the runner
invocation. Keep `completion-evidence.json` from a clean run with the same size,
entry point, and candidate. Compare the two files with `diff -u`.

If you already ran the [standalone CLI](#4-choose-an-execution-path),
read its saved diagnostics to retrieve engine timings and row counts.
`attempt_dir` is the directory printed by the disposable CLI procedure.

```bash
grep -E 'MLMD migration (phase=|source method=)' "$attempt_dir/migration.log"
jq '{status, tasks, artifacts, links, disk_capacity}' "$attempt_dir/report.json"
```

On Linux, prepend `/usr/bin/time -v -o "$attempt_dir/cli-resources.txt"` to the
test CLI invocation to capture its elapsed time and maximum resident set size.
Use the scale harness for end-to-end API outage, MySQL memory, and observed
disk growth.

### Interpret the reports

Compare `scale-summary.json` across entry points and sizes. Use
`scale-input.json`, `synthetic-runs.tsv`,
`mysql-settings.tsv`, and the candidate and image provenance to identify the
workload and environment. The summary includes the observed API outage, drain
and backup times, engine phases, execution-context lookup time, CLI peak RSS
when applicable, and sampled per-container memory and disk growth. Raw probes,
resource samples, restart status, startup DDL and InnoDB table IDs are also
retained.

The measured outage starts at the first failed Service read and ends at the
first successful native read. Shutdown-to-read time includes backup and
cutover preparation. Disk growth is measured per filesystem and includes CI
logging overhead. If the data and temporary directories share a filesystem,
their growth figures refer to the same space. Container working-set and disk
peaks are sampled values. Repeat each size on comparable runners and report
the range alongside the MySQL settings and input sizes. Use these measurements
to size the maintenance window. The migration design lists the
[release qualification criteria](../../../../../proposals/12147-mlmd-removal/database-migration-design.md#production-cutover-qualification).

For foreground write qualification, dispatch the pinned upgrade workflow with
`mlmd_foreground_write_budget` set to the agreed limit, such as `500ms`.
Both lanes apply that limit to writes with a blocker already present and
writes queued after a blocker arrives between the guard and the rename.
The test records the measured latencies in `foreground-write-qualification.log`
and fails the lane if a write exceeds the budget. The late-lock test may
observe a delay near MySQL's one-second metadata-lock timeout. On the disposable
MySQL instance, it reads the blocked session's `lock_wait_timeout` from
`performance_schema.variables_by_thread` and logs the server's rename duration
from statement history when available. This duration covers the entire statement.
The foreground budget applies to the client measurements even without history.

## KFP 2.18.0 migration fixtures

### Validate the fixture

| Check | What it verifies | Requirements |
|---|---|---|
| [Release capture](release_fixture_test.go) | Legacy API task IDs, saved reports, and captured Argo Workflows agree. | Saved fixture |
| [Migration mappings](migration_text_fixture_test.go) | The generator reproduces the saved contract, including verified native cache key candidates, and the expected rows satisfy the mapping and edge-case assertions. | Saved fixture, Python dependencies, and Go toolchain |
| [API projection](../../server/migration_contract_test.go) | Native stores and API conversion expose the expected task fields and artifact lineage. | Temporary SQLite database |
| [Startup reproducer](../../client_manager/mlmd_released_startup_test.go) | The old schema triggers the expected startup failures and all source task rows survive. | Disposable MySQL 8.0 in CI |
| [Workflow drain checker](check_workflow_drain_test.py) | The operator command identifies active Workflows that belong to the installation. | Python standard library |

From the repo root, install the fixture's Python dependencies and run the
Go suite in an active virtual environment. Backend CI uses the same Go tests.

```bash
python3 -m pip install -r backend/src/apiserver/migration/mlmd/fixturetools/requirements.txt
go test ./backend/src/apiserver/migration/mlmd ./backend/src/apiserver/server \
  ./backend/src/apiserver/client_manager \
  -run 'Test(Released|MigrationText|MLMDReleasedStartup)' -count=1
```

To enable the startup reproducer locally, set `KFP_MLMD_MYSQL_TEST_DSN` to a
disposable MySQL 8.0 server over loopback TCP without TLS. For example, use
`root@tcp(127.0.0.1:3306)/?parseTime=true` for a local instance with an empty
test password. The reproducer covers the original snapshot and a variant with
a 240-character task name. The [migration TLS setting](../../../../../proposals/12147-mlmd-removal/database-migration-design.md#mlmd-connection-configuration)
applies to the migrator's MLMD gRPC endpoint.

Backend presubmit also runs the migration engine against MariaDB 10.11. To
run that coverage locally, point `KFP_MLMD_MARIADB_TEST_DSN` at a disposable
MariaDB server over loopback. Start it with `--performance-schema=ON` and
enable the `wait/lock/metadata/sql/mdl` instrument. Use an account with
`PROCESS` and permission to create and drop test databases.

```bash
export KFP_MLMD_MARIADB_TEST_DSN='root:kfp_test@tcp(127.0.0.1:3307)/?parseTime=true'
go test ./backend/src/apiserver/migration/mlmd -run '^TestMariaDB' -count=1 -v
```

The migration requires MariaDB 10.8.3 or later, with InnoDB pages of at least
16 KiB for the migration indexes. It uses the existing `run_details.UUID`
collation for the new `RunUUID` foreign-key columns and preserves trailing
spaces in artifact keys. If a previous preview created `artifact_tasks` with
an incompatible collation, restore the pre-migration database and rerun with
the current image.

The MariaDB capacity check accounts for the legacy table's allocation even
when InnoDB statistics are stale. If the table has no independently measurable
tablespace or the preflight account lacks `PROCESS` access to the InnoDB
allocation catalog, measure the table's footprint and pass it as
`--legacy-tasks-bytes` to the capacity check and the migration. The migration
account still needs `PROCESS` for cross-schema foreign-key checks.
On resume, use the footprint of
`tasks_pre_migration` when that table exists. Backend presubmit exercises the
manual measurement path and the page-size rejection on an 8 KiB instance with
a shared tablespace.

To run the standalone drain checker tests, use
`python3 backend/src/apiserver/migration/mlmd/check_workflow_drain_test.py`.

## Refresh the capture

The [release fixture README](testdata/release_218/README.md#refresh-the-capture)
describes how to collect a new snapshot from a disposable 2.18.0 installation.
The scripts and submitted pipeline packages live in [`fixturetools/`](fixturetools/).
