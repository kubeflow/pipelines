# Retry log history

Manual **Retry run** keeps the run and logical task identities. Before resetting
an unsuccessful task, the API server saves its troubleshooting metadata and log
artifact references in `task_log_history`. Successful, cached, and skipped tasks
are retained without a reset. The task, run, and cache APIs read only the current
execution. History is internal and unavailable through the SDK or UI.

The server uses the retry claim generation to deduplicate each reset. A claim
can fail before the workflow resumes, so it cannot identify an accepted run
attempt. Even a reset with no logs needs a marker to protect the next task's
state against redelivery. Public attempt identity and reporting of unrecorded
or expired logs are tracked in [#15516](https://github.com/kubeflow/pipelines/issues/15516)
and [#14981](https://github.com/kubeflow/pipelines/issues/14981).

## Upgrade and rollback

The schema addition is a standalone table with a composite task/generation key
and run lookup index. It has no foreign keys and does not alter existing tables
or backfill historical runs. Startup skips the advisory lock when the
table exists. For an absent table, startup acquires a MySQL database or
PostgreSQL database/schema lock and checks again on that same connection.
A competing creator fails fast and can retry startup once the table exists.
Metadata lock waits are limited to one second and the creation step has a
ten-second context deadline. Session settings and locks are restored,
and connections whose cleanup fails are discarded.

PostgreSQL creates the table and index in a transaction. MySQL creates the table
with its index in the same DDL statement. Existing history tables are not
reconciled by broad `AutoMigrate`. These bounds apply to the new history-table
operation, not to unrelated schema reconciliation in the release. Database
operations still acquire brief catalog/metadata locks; this is not a promise of
zero locking or zero downtime.

Roll out the API server and new launcher/runtime together. New launchers write
executor logs to `.../attempts/<pod UID>/executor-logs-<automatic retry index>`.
This prevents a manual retry that reuses a successful driver's output prefix
from overwriting an earlier executor's object. Existing archived URIs remain
valid. Older launchers can still overwrite their reused paths, so snapshot
preservation alone cannot guarantee immutable log contents during a mixed-runtime
rollout.

Rolling back the API server leaves the additive table intact but stops recording
new history. Old-server run deletion does not clean this new table.
Operators who delete runs while rolled back should account for orphan history
rows before eventual data-retention cleanup. After all old servers are retired,
identify rows whose `RunUUID` has no matching `run_details.UUID` and remove them
in bounded batches under the deployment's normal database maintenance process.
Review counts first. This metadata cleanup must not delete object-store blobs.
Do not drop the table as part of routine rollback. Forward rollout can resume recording without reconstructing
already-cleared references.

## Retention and access

Each reset stores one row per reset task and retry generation for the lifetime
of the run. Plan database capacity according to manual retry volume and run
retention. Each row holds pod identities, timing, outcome and log references.
It omits log bytes, arbitrary artifact metadata, and non-log outputs. Kubernetes pod
collection, object-store lifecycle policies, missing objects, and disabled log
publication still affect availability. Run deletion on the new server removes
its history in the same database transaction as task deletion. Artifact/object
retention is otherwise unchanged. Treat stored references as private run data and
restrict database and backup access accordingly.

Existing references or blobs already removed or overwritten before this upgrade
cannot be recovered by this migration. The guarantee applies going forward once
the updated server and runtime are active.

Namespace export/import does not currently include the separate retry history
table. Moving a run through that mechanism preserves its supported current-task
metadata, but does not transfer historical retry snapshots. Keep the source
installation and its archive retention available when that history is needed;
a future archive-format change is separate from this migration.

## Verification

The migration regression test uses `KFP_RECURRING_MYSQL_TEST_DSN` and
`KFP_RECURRING_POSTGRES_TEST_DSN`, creates isolated databases/schemas, and exercises
`autoMigrate` against a populated immediately preceding schema. It checks live
read/write completion during startup, repeated startup, retained values,
competing migration ownership, cancellation, and recovery. Use a disposable database server. The test account needs permission to create and
drop a database on MySQL or a schema on PostgreSQL. MySQL also requires the
global `PROCESS` privilege to inspect `INFORMATION_SCHEMA.INNODB_TABLES`.
These grants are for the test account. Run it with:

```sh
go test ./backend/src/apiserver/client_manager -run TestRetryLogHistoryMigrationProductionDatabases -count=1 -v
```

The output reports the latency of a live read/write pair during history-table creation. Storage lifecycle tests cover snapshot/reset atomicity, repeated manual
retries, successful siblings, artifact references, and deletion. Launcher tests
cover immutable paths across automatic and manual retries without changing
non-log outputs. These tests do not establish availability for every historical
schema variant or unrelated release migration.
