# KFP 2.18.0 migration tests

The captured KFP 2.18.0 database and its migration contract provide the baseline
for the [KFP 2.18 to 3.0 upgrade](../../../../../proposals/12147-mlmd-removal/database-migration-implementation-plan.md).
The engine and CLI tests restore the captured KFP tables and serve the captured
MLMD records through a test client.

**`mlmd-migrate` is an expert preview.** Use a disposable database for
evaluation. Do not use it for production migration.

When migrating a disposable database, pass the destination's deployment mode
explicitly. For a single-user installation, including one where the destination
omits `MULTIUSER`, use `--multi-user=false`.

```sh
./mlmd-migrate --multi-user=false --mysql-dsn-file=/path/to/mysql-dsn \
  --mlmd-address=localhost:8080 --available-disk-bytes=1073741824 \
  --mlmd-database-bytes=1048576
```

Use `--multi-user=true` for a multi-user installation, and keep the same mode on
resume. Capacity checks and already-native reports do not require this flag.

## Verify disk capacity

1. Measure free bytes on the destination database's data volume. On the Linux
   database host, run `df -B1 /path/to/mysql-datadir` and use the `Available`
   column. For managed storage, use the provider's free-space metric in bytes.
2. Connect to the source MLMD database, select its schema, and estimate its
   allocated table and index bytes with this query:

   ```sql
   SELECT SUM(COALESCE(DATA_LENGTH, 0) + COALESCE(INDEX_LENGTH, 0)) AS allocated_bytes
   FROM information_schema.TABLES
   WHERE TABLE_SCHEMA = DATABASE() AND TABLE_TYPE = 'BASE TABLE';
   ```

3. Compare the destination's free bytes with twice the estimated source MLMD
   size plus the allocated size of the destination's legacy `tasks` table and
   its indexes. Use the same query against the destination KFP database with
   `AND TABLE_NAME = 'tasks'` appended. If `tasks_pre_migration` exists after an
   interrupted cutover, measure that table instead. Allow additional headroom
   for database logs and temporary files.

Pass both `--available-disk-bytes` and `--mlmd-database-bytes` with positive
values to run the check during migration. The CLI rejects a single measurement
or an explicit zero. To run only the read-only check before migration, use
`--check-capacity` with both measurements.

If you verify capacity independently, pass `--skip-capacity-check` and omit the
measurement flags. The CLI warns on stderr and sets `disk_capacity_skipped` to
`true` in the completion report. A legacy migration requires measurements or
this explicit waiver. Already-native reports need neither. Recheck capacity
before resuming an interrupted migration.

The preview checks the final migration plan before writing. Each source
artifact must fit in one transaction of at most 100 destination rows and
16 MiB of estimated payload. The usual batch target is 1 MiB. An artifact
above that target gets its own transaction so its metric rows commit together.
The estimate counts metadata for every destination row. More free disk space
or a disk-capacity waiver does not override the transaction limit. If a source
artifact exceeds it, preserve the source and use a migrator that supports larger
records. A retry can validate and reuse a complete oversized record that an
older migrator already committed.

## Run from the API-server image

The `kfp-api-server` image includes `/bin/mlmd-migrate`. To run the preview as a
Kubernetes Job, use the API-server image for the target version. In the Job's
namespace, create a Secret named `mlmd-migrate-credentials` with a `mysql-dsn`
key containing the disposable KFP database's DSN. Include `tls=true` in the DSN
for a remote database. Replace the image tag, MLMD endpoint, and disk estimates
with the values for your test installation. Add `--mlmd-tls` if the MLMD
endpoint uses TLS.

```yaml
apiVersion: batch/v1
kind: Job
metadata:
  name: mlmd-migrate
spec:
  backoffLimit: 0
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: mlmd-migrate
          image: ghcr.io/kubeflow/kfp-api-server:TARGET_TAG
          command: ["/bin/mlmd-migrate"]
          args:
            - --multi-user=false
            - --mysql-dsn-file=/var/run/mlmd-migrate/mysql-dsn
            - --mlmd-address=metadata-grpc-service:8080
            - --available-disk-bytes=1073741824
            - --mlmd-database-bytes=1048576
          volumeMounts:
            - name: credentials
              mountPath: /var/run/mlmd-migrate
              readOnly: true
      volumes:
        - name: credentials
          secret:
            secretName: mlmd-migrate-credentials
            defaultMode: 0400
```

## Validate the fixture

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
