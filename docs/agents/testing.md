# Testing and Formatting

## Targeted test commands

```bash
# SDK
uv sync --frozen --extra dev
uv run pytest -v sdk/python/kfp

# Complete SDK unit CI selection, including cross-file parallelism
SETUP_ENV=false PYTEST_PARALLEL_WORKERS=4 \
  ./test/presubmit-tests-sdk-unit.sh

# Bundled Kubernetes helpers
uv run pytest -v sdk/python/test/kubernetes

# Backend unit tests
go test -v $(go list ./backend/... | \
  grep -v backend/test/v2/api | \
  grep -v backend/test/v2/integration | \
  grep -v backend/test/v2/initialization | \
  grep -v backend/test/compiler | \
  grep -v backend/test/end2end)

# Compiler, API, and end-to-end suites
ginkgo -v ./backend/test/compiler
ginkgo -v --label-filter="Smoke" ./backend/test/v2/api
ginkgo -v --label-filter="Smoke" ./backend/test/end2end -- -namespace=kubeflow
```

Compiler and API/E2E suites require Ginkgo; API and E2E tests require a cluster. Use a label filter on CPU-only clusters because `gpu-scheduling-check` requires `nvidia.com/gpu`.

Runtime command regressions require a wheel built with `uv build --package kfp --wheel`. Set `KFP_PACKAGE_PATH` to its absolute path, then run `uv run pytest sdk/python/test/runtime -m regression`. Each case installs the wheel with the stored `--no-deps` bootstrap in a clean uv venv using the test runner's Python version; missing artifacts fail instead of selecting a published SDK.

Pipeline inputs live in `test_data/pipeline_files/valid/`; compiler goldens live in `test_data/compiled-workflows/`.

Runtime API disruption tests run the real runtime client (`backend/src/v2/apiclient/kfpapi`) against an in-process gRPC server whose interceptor injects faults: a failed status, or a call that blocks until the test releases it. They cover an API server restart during an allowlisted read, a server that stays down, accepted calls that never complete (per attempt and against the overall time budget), and caller cancellation during an attempt and during backoff. They also serve the real artifact and run servers over the in-memory test database (external test package `kfpapi_test`), with a fault that lets the write commit and then drops the response. That covers `CreateArtifact` and `CreateArtifactsBulk` replay with an `operation_id`, `CreateArtifact` replay without one, a changed payload under the same `operation_id`, `UpdateTasksBulk` failing after its first task, and an API server restart between a commit and its replay. Channels decide when blocked calls and backoff continue, so the tests assert status codes, attempt counts and the recorded outcome of each call (RPC name, attempt and outcome only, never payloads) instead of elapsed time. Run them with `go test ./backend/src/v2/apiclient/kfpapi/ -run Disruption`; KFP Backend Tests runs them in CI. CI does not use `-race`, so check concurrency changes locally with `go test -race -count=50 ./backend/src/v2/apiclient/kfpapi/ -run Disruption`. The `CreateArtifact` and `CreateArtifactsBulk` dropped response and changed payload tests also run against MySQL and PostgreSQL when `KFP_RECURRING_MYSQL_TEST_DSN` and `KFP_NATIVE_POSTGRES_TEST_DSN` name a disposable server, each test in its own database or schema; without them those subtests are skipped. Replay of the other writes in `docs/agents/runtime-write-replay-safety.md` (tasks, links, importer reuse and replay after a run retry), interrupted finalization and the remaining MySQL and PostgreSQL cases tracked in #14424 are not covered yet.

## Database compatibility

When a MySQL code path changes schema metadata, DDL, or locking, check whether
MariaDB uses that path. If it does, run the affected cases on both engines in
`.github/workflows/presubmit-backend.yml`. The MySQL driver and the `mysql`
subtest name are shared. Verify the server version and confirm each expected
case ran without skipping. For example, MySQL 8 exposes index visibility via
`IS_VISIBLE`, while MariaDB 10.11 uses `IGNORED` with the opposite meaning.

Follow the [online migration evidence checklist](database-migrations.md#evidence-required-before-declaring-the-upgrade-safe)
for each affected engine and report gaps in the PR.

## Formatting and linting

```bash
golangci-lint run
bash test/presubmit-ruff.sh
bash test/presubmit-docformatter-sdk.sh
```

Ruff checks all handwritten Python sources, including scripts and fixtures, using
`pyproject.toml`; generated protobuf and OpenAPI modules are excluded even when
passed explicitly. The soon-to-be-deleted `components/google-cloud` tree is also
excluded from Ruff and all pre-commit hooks; leave it unchanged by this migration. It owns import sorting, unused-import cleanup, invalid escape
checks, and formatting. Package imports in `__init__.py` are retained as public
re-exports. Notebooks and Markdown are outside the Python formatting check.
Docformatter still wraps docstring prose: run it before `ruff format`, and run
the hook chain twice to check that both tools agree.

Run the complete SDK unit selection with both Python 3.11 and 3.13 after
changing packaging or local-runner test setup; a runtime-only or serial subset
does not exercise cross-worker installation races. `LocalRunnerEnvironmentTestCase`
isolates both the SDK build source and the subprocess installation destination.
Even `use_venv=False` tests use a disposable per-test interpreter, while retaining
the runner's actual install locking and per-task-venv behavior. Never let test
components reinstall packages into the pytest workers' shared environment.

The SDK integration presubmit builds one wheel from the actual checkout and uses
it for both local-execution and runtime regressions. DockerRunner tests bind-mount
that wheel read-only at its absolute package path; subprocess tests install the
same artifact. Keep real per-component installs, dependency resolution, both Python
versions, and all cases. Do not restore Git URL installs per component: queue-SHA
fetches and repeated builds can exceed the integration job's timeout. Run
`PYTHONPATH=.github/resources/scripts python -m unittest sdk_runtime_test queue_test_sources_test`
and the local-execution wheel-mount regressions after changing this handoff.
