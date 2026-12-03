# Upgrade a KFP 2.18.0 installation from MLMD to native metadata

The captured KFP 2.18.0 database and its migration contract provide the baseline
for the [KFP 2.18 to 3.0 upgrade](../../../../../proposals/12147-mlmd-removal/database-migration-implementation-plan.md).
The engine and CLI tests restore the captured KFP tables and serve the captured
MLMD records through a test client.

## Production release hold

Keep an MLMD-backed production installation on KFP 2.18 until the database
cutover meets the [nonblocking database requirements](../../../../../docs/agents/database-migrations.md#required-availability-boundary).
The shipped API and CLI refuse migration writes. The shipped CLI still supports
read-only validation, drain checks, and capacity estimation. Leave production
routing, API replicas, and recurring-run controllers in service.

### Read-only preflight

Download the `mlmd-migrate-linux-amd64.tar.gz` or
`mlmd-migrate-linux-arm64.tar.gz` asset from the same KFP backend release as the
candidate API image. Extract it on a matching Linux workstation with access to
the KFP database, the installation's MLMD gRPC endpoint, and the Kubernetes API.
Each archive is also available from the matching image publication run. It
includes the binary's source revision, checksum, and release-hold check. The
matching API-server image also includes the CLI at `/bin/mlmd-migrate`.

```sh
tar -xzf mlmd-migrate-linux-amd64.tar.gz
sha256sum -c SHA256SUMS
```

Set `KFP_MYSQL_DSN_FILE` to the path of an owner-only regular file (mode `0400`
or `0600`) containing one MySQL driver DSN for the KFP database. For remote
MySQL, use `tls=true` with plaintext fallback disabled. Set `KFP_MLMD_ADDRESS`
to your installation's MLMD `host:port` as reached from the workstation. Use
`--mlmd-tls` for a TLS endpoint. For credential headers, use `--mlmd-tls` with
`--mlmd-header-file` pointing to an owner-only file with one `key:value` header
per line.

```sh
./mlmd-migrate validate \
  --mysql-dsn-file="$KFP_MYSQL_DSN_FILE" \
  --mlmd-address="$KFP_MLMD_ADDRESS"
```

When preparing an API-startup migration, run `validate` with the same MLMD
endpoint, TLS mode, and headers planned for the upgrade boot. The CLI rejects
headers without `--mlmd-tls`. Reuse the validated settings on the upgrade boot.
If validation used `--mlmd-tls`, set `MLMD_MIGRATION_TLS=true`. If it used
`--mlmd-header-file`, supply the same headers in `MLMD_MIGRATION_HEADERS_JSON`.

Preflight checks MySQL connectivity and schema support, probes MLMD gRPC, and
reports active runs and owned Workflows that are active or lack final reports.
It exits nonzero on blockers or failed checks. Success reflects a point in
time. The production hold remains in effect after preflight.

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

## Disposable upgrade procedure

Run all mutating commands below only on disposable clusters and databases.
The workflow builds the API and CLI with the `mlmd_migration_test` build tag
and verifies refusal with the normal release binaries before testing cutover.
Use a fresh test environment for each run.

Use a maintenance window for this MySQL upgrade. Legacy PostgreSQL installations
must stay on the old release. Fresh and already-native PostgreSQL installations
start without MLMD.

The standalone CLI and API startup use the same [migration engine](../../../../../proposals/12147-mlmd-removal/database-migration-design.md).

Build from the repository root:

```sh
go build -tags=mlmd_migration_test -o mlmd-migrate ./backend/src/apiserver/migration/mlmd/cmd/mlmd-migrate
```

1. Block user API traffic while preserving internal runtime reporting. Pause
   recurring triggers and wait for all KFP runs and owned Argo Workflows to
   finish and for their final reports to be stored. Run `validate` immediately
   before scaling down the old API. Keep submissions and retries blocked.
2. Scale the old API Deployment to zero and confirm its processes and database
   connections have stopped. A force-deleted Pod can disappear before its process
   exits. Confirm shutdown independently in that case. Prevent controllers from
   restoring old replicas or recurring triggers and recheck the drain conditions.
3. [Establish the writer fence](#establish-the-writer-fence) and verify it with
   `mlmd-migrate --gate-only`. Back up the KFP MySQL database before running
   either migration path. Preserve the paired MLMD store and old API image.
4. Keep the ingress gate in place through migration and validation. Readiness
   stays false during migration and liveness remains on port 8889. Verify
   migration completion and native API reads before restoring traffic or
   recurring triggers. To rehearse rollback, keep the public gate in place.

For `--gate-only` and migration, the CLI operator also needs `get` on the API
and recurring-run controller Deployments and `list` on Pods in the installation
namespace. The cutover script separately needs permission to scale both
Deployments. Use `--namespace`, `--deployment`, and `--recurring-deployment`
to match the installation. The advisory lock coordinates the two migration
entry points. Old writers do not acquire it.

Apply the candidate API Deployment at zero replicas after draining the old
API. Before the candidate's first upgrade boot, render and apply its temporary
migration grant. Startup can need the grant after either migration path
because it may still need to reconcile the legacy transfer identity.

```sh
bash manifests/kustomize/components/mlmd-maintenance/render-migration-rbac.sh \
  kubeflow ml-pipeline ml-pipeline-scheduledworkflow > migration-rbac.yaml &&
  kubectl apply -f migration-rbac.yaml
```

For a custom install, pass the actual namespace, candidate API Deployment,
and recurring controller Deployment names. If the released API has a separate
Deployment in that namespace, pass its name as the fourth argument. The
renderer reads the ServiceAccount from the live candidate Deployment's pod
template and verifies that the account exists. The grant allows
that account to list Workflows cluster-wide and read only the named Deployments.
Save the generated file and revoke that grant after startup validation,
after rollback, or when abandoning the attempt.

```sh
kubectl delete --ignore-not-found -f migration-rbac.yaml
```

`cutover.sh` performs the drain and scale-down sequence after the operator
has installed a public ingress gate that returns HTTP 503 with a maintenance
message. Configure the installation's ingress or gateway to return that
response and block public gRPC access. Keep the old internal `ml-pipeline`
Service reachable by the persistence agent, driver, and launcher during drain.
Keep the public gate in place through validation or rollback.

After routing public traffic, set
`KFP_MLMD_MAINTENANCE_URL`, `KFP_MLMD_MYSQL_DSN`, and
`KFP_MLMD_ADDRESS`, then run the script from an operator workstation
with `kubectl`, `curl`, and the test-built `mlmd-migrate` on `PATH`. Pass
`--mlmd-tls` and `--mlmd-header-file` if required by the MLMD endpoint.
It pauses recurring triggers, waits for terminal reports, runs `validate`,
scales the old API Deployment to zero and waits on both Deployment selectors.
For renamed Deployments, pass the existing `--deployment` and
`--recurring-deployment` flags. If draining times out, investigate the active
run or Workflow before proceeding.

### Establish the writer fence

In the disposable installation, use a dedicated MySQL username for the
released API and a separate account for the CLI and candidate API. Before
scaling down, record the released API and recurring Deployment UIDs and
their pods' UIDs and nodes. After scaling down, confirm the old processes
have stopped, using node or runtime evidence if a pod disappeared without a
confirmed shutdown. Prevent controllers from restoring legacy writers and
keep MLMD writers stopped while retaining the migrator's read access.

Have the database administrator lock every MySQL account entry for the
legacy username and close any remaining sessions. Confirm old clients have
no other writer credentials or proxy route. The shipped
[`writer-fence.sql`](writer-fence.sql) creates an administrator-owned view
in the destination KFP schema after these checks. In the MySQL client,
set the following session values before sourcing the file.

| SQL session value | Input |
| --- | --- |
| `@namespace`, `@old_api`, `@old_api_uid` | Namespace, name, and UID of the stopped legacy API Deployment |
| `@scheduler`, `@scheduler_uid` | Name selected by `--recurring-deployment` and UID of that stopped Deployment |
| `@legacy_writer` | Dedicated legacy MySQL username |

Startup uses this record for scheduler discovery, including after a CLI-first
upgrade.

Grant the migration account `SELECT` access to the view. The view's definer needs
visibility into `mysql.user` and `performance_schema.processlist`, including the
legacy account's sessions. Once `--gate-only` passes, take the KFP backup and
exclude the cutover view from it. Keep the fence active through API startup
reconciliation and validation. Resume public traffic after verification
and leave the legacy account locked on successful upgrade.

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

Allow temporary disk space for a second `tasks` table and new artifact tables.
The task-table swap and cleanup use a short MySQL metadata-lock timeout.
A transaction on a table related by a foreign key, such as `run_details`,
can delay the swap and a queued swap can briefly delay writes to that table.
If the lock timeout expires, close the blocking transaction before retrying.

Measure the bytes available on the destination MySQL data volume, for example
with `df -B1` on that volume or the database provider's free-storage metric.
Measure the allocated bytes of the source MLMD database, including indexes. For
an MLMD MySQL database, use the sum of `DATA_LENGTH + INDEX_LENGTH` in
`information_schema.TABLES` restricted to the MLMD schema. The CLI estimates
required space as twice the MLMD database size plus the estimated size of the
legacy KFP tasks table and its indexes. Refresh the measurements before retrying.

Both MLMD clients default to a 100 MiB receive limit. Set
`METADATA_GRPC_MESSAGE_SIZE` if the released installation used a different
limit.

Set `KFP_MYSQL_DSN_FILE` and `KFP_MLMD_ADDRESS` for the disposable installation.
Use the same TLS and header flags for preflight and migration. Check capacity
using the measured byte counts:

```sh
./mlmd-migrate --check-capacity \
  --mysql-dsn-file="$KFP_MYSQL_DSN_FILE" \
  --available-disk-bytes="$KFP_MYSQL_FREE_BYTES" \
  --mlmd-database-bytes="$MLMD_DATABASE_BYTES"
```

After confirming shutdown and taking the backup, run the test-built CLI.
The engine repeats the preliminary check, then reserves additional space for
split metric rows before writing. The migration can require more free space
than the standalone check reports. Check the destination API server's
`MULTIUSER` configuration. Pass `--multi-user=true` for multi-user or
`--multi-user=false` for single-user, including when the destination leaves
`MULTIUSER` unset. Use the same flag when resuming a migration that needs to
rebuild its plan.

Supply both disk measurements as positive values. If you verify capacity
independently for a disposable CLI migration, omit the measurements or pass
`--skip-capacity-check` without measurement flags. The CLI logs a warning and
sets `disk_capacity_skipped` in the report. Pass `--skip-capacity-check=false`
when a script must require measurements for a legacy migration.

Save diagnostics for each attempt:

```sh
attempt_dir=$(mktemp -d)
printf 'Migration diagnostics are in %s\n' "$attempt_dir"
./mlmd-migrate \
  --multi-user=false \
  --mysql-dsn-file="$KFP_MYSQL_DSN_FILE" \
  --available-disk-bytes="$KFP_MYSQL_FREE_BYTES" \
  --mlmd-database-bytes="$MLMD_DATABASE_BYTES" \
  --mlmd-address="$KFP_MLMD_ADDRESS" \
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

For API-only migration, set `METADATA_GRPC_SERVICE_HOST`,
`METADATA_GRPC_SERVICE_PORT`, `MLMD_MIGRATION_AVAILABLE_DISK_BYTES`, and
`MLMD_MIGRATION_DATABASE_BYTES` on the upgrade boot. Use the same measured
byte values as the CLI disk check. Optional
`MLMD_MIGRATION_TLS=true` enables TLS, and `MLMD_MIGRATION_HEADERS_JSON`
contains a JSON object of gRPC request headers. The Deployment must expose
`POD_NAME` through the downward API. For the historical single-user fallback,
set `MLMD_MIGRATION_SOURCE_SINGLE_USER=true` on a single-user target. Before
starting the target, retain the released source Deployment in the same namespace,
scaled to zero with no remaining Pods. Set `MLMD_MIGRATION_SOURCE_DEPLOYMENT` to
that Deployment's name. Set `KFP_MLMD_API_DEPLOYMENT` on the target if its
Deployment name differs from `ml-pipeline`. The two Deployments need distinct
pod selectors so the startup check can verify both. Allow the target to read
the source Deployment and any ConfigMaps consulted for `MULTIUSER`. Keep the
released Deployment until startup has finished, including any transfer identity
reconciliation after a CLI-first upgrade. Startup preserves the
released 2.18 `transfer_identities` installation UUID. A completed installation
starts without MLMD settings.

### Retry and rollback

The task, artifact, and lineage copy streams group whole source records into
transactions of up to 100 destination rows and 1 MiB of estimated encoded data.
If a single source record exceeds either budget, the migrator logs its source
identity, row count, and estimated size, then gives it a dedicated transaction.
A split metrics artifact commits as a unit even when it spans several SQL
statements. The byte estimate sizes batches. Transaction duration and MySQL
resource use depend on the data and database configuration.

If migration fails, keep the API traffic gate in place. Fix the cause and rerun
the CLI or restart the new API. If the old writer could have changed either
store while the fence was lost, reconcile the data or roll back before retrying.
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

To roll back before reopening traffic, stop the upgraded API and restore the
pre-upgrade KFP database backup. Re-enable the legacy MySQL account after
the restore. Start the 2.18 API server with the preserved MLMD store, verify run and task reads, then restore traffic and recurring
triggers. **After traffic reopens, restoring the backup is disaster recovery
and can discard writes accepted since the backup.**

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
to deploy the pinned 2.18.0 release, build the tagged test CLI, and build and
load the tagged API image. The shell runner needs `kubectl`, Docker, Python
with the [fixture dependencies](fixturetools/requirements.txt), `jq`, and GNU
`time`. Set `RUNNER_TEMP` to the local directory used to build the test CLI.

```bash
mode=cli-first
evidence_dir="$(mktemp -d)"
MLMD_UPGRADE_SCALE_EXECUTIONS=1000 \
  bash .github/resources/scripts/run-mlmd-upgrade.sh "$mode" \
  kfp-api-server:mlmd-cutover-test "$RUNNER_TEMP/mlmd-migrate-test" \
  kfp-api-server:upgrade-ci "$evidence_dir"
jq . "$evidence_dir/scale-summary.json"
```

To measure startup migration, set `mode=startup-only` and use a fresh
disposable installation and database. Each scale run leaves the disposable
installation upgraded.

For a local resume sample, set `MLMD_UPGRADE_SCENARIO=resume` on the runner
invocation. Keep `completion-evidence.json` from a clean run with the same size,
entry point, and candidate. Compare the two files with `diff -u`.

If you already ran the [standalone CLI](#prepare-a-mixed-platform-candidate),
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
the range alongside the MySQL settings and input sizes. Qualification for
production also requires the concurrent-write evidence in the
[migration design](../../../../../proposals/12147-mlmd-removal/database-migration-design.md#when-to-lift-the-production-cutover-hold).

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
MariaDB server over loopback. Use an account with `PROCESS` and permission to
create and drop test databases.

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
tablespace, measure its footprint and supply it as `--legacy-tasks-bytes` to
both `--check-capacity` and the migration. On resume, use the footprint of
`tasks_pre_migration` when that table exists. Backend presubmit exercises the
manual measurement path and the page-size rejection on an 8 KiB instance with
a shared tablespace.

To run the standalone drain checker tests, use
`python3 backend/src/apiserver/migration/mlmd/check_workflow_drain_test.py`.

## Refresh the capture

The [release fixture README](testdata/release_218/README.md#refresh-the-capture)
describes how to collect a new snapshot from a disposable 2.18.0 installation.
The scripts and submitted pipeline packages live in [`fixturetools/`](fixturetools/).
