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

To run the standalone drain checker tests, use
`python3 backend/src/apiserver/migration/mlmd/check_workflow_drain_test.py`.

## Refresh the capture

The [release fixture README](testdata/release_218/README.md#refresh-the-capture)
describes how to collect a new snapshot from a disposable 2.18.0 installation.
The scripts and submitted pipeline packages live in [`fixturetools/`](fixturetools/).
