# Upgrading Argo Workflows

Argo upgrades must keep the Go client and CLI, controller and executor images,
upstream manifests and CRDs, CI matrices, and runtime preload images aligned.
Use the complete update command for both Dependabot proposals and manual upgrades.

## KFP 3.0 support boundary

The [compatibility matrix](../../README.md#dependencies-compatibility-matrix)
lists the supported minor releases. API and end-to-end CI exercise the default
runtime in `VERSION` and the older runtime in `COMPATIBILITY_VERSION`.

[Upstream maintains the two most recent minor releases](https://argo-workflows.readthedocs.io/en/latest/releases/).
As of October 2026 these are 4.0 and 4.1. Reassess the support floor when upstream
introduces a new release line; do not silently drop a supported line in a patch upgrade.

Argo 3.x is not supported by KFP 3.0. KFP 2.x release branches retain their
documented 3.x compatibility coverage, independently of upstream maintenance.
Before upgrading KFP 2.x to 3.0, operators must upgrade the Argo controller and
executor together to a supported 4.x patch and follow the
[upstream upgrade guide](https://argo-workflows.readthedocs.io/en/latest/upgrading/).
Track the broader migration work in
[the KFP 3.0 compatibility issue](https://github.com/kubeflow/pipelines/issues/14139).

## Update only the compatibility patch

Edit [COMPATIBILITY_VERSION](./COMPATIBILITY_VERSION) to select a stable patch
on the retained minor. Leave [VERSION](./VERSION) unchanged. From the repository
root, run the updater without `ARGO_VERSION` so it reads both pins from disk.

```bash
env -u ARGO_VERSION make -C third_party/argo update
```

## Upgrade the current release

From the repository root, select an exact stable tag:

```bash
ARGO_TAG=v4.1.7
make -C third_party/argo update ARGO_VERSION="${ARGO_TAG}"
```

The command updates `VERSION` and the maintained runtime, CI, and upgrade-guide
references, including `go.mod` and `go.sum` through `go mod tidy`. It validates the
complete edit plan and resolves Go dependencies before writing tracked files; failed validation or dependency
resolution leaves them unchanged. It uses the installed Go compiler and rejects
an implicit compiler or Argo module-major change. Handle major migrations and
compiler upgrades explicitly before using this command.

The API and end-to-end matrices read both pin files at runtime through
`sync_argo_versions.py --github-output`. The updater synchronizes the preload
images without editing files in `.github/workflows`.

Patch updates retain the older minor in
[COMPATIBILITY_VERSION](./COMPATIBILITY_VERSION). Before moving to a new minor,
review the proposed support change with maintainers. Select a stable patch
from the immediately preceding minor in `COMPATIBILITY_VERSION` and pass the
new tag to the update command above. For example, before moving from 4.1 to
4.2, retain 4.1 for compatibility. The updater rejects a 4.0 and 4.2 pair.
Review the updated README matrix and require passing API and end-to-end runs
on both pins. Major upgrades require a separate migration.

## Dependabot proposals

Dependabot may propose only a Go module or image update. Start a maintainer
branch from the intended target branch and run the complete update command
above with the proposed tag. Open a pull request with the synchronized changes,
including the executor argument and CRD references. Verify that native PR checks
run on the final commit before closing any superseded proposal.

Do not push to the Dependabot branch with a workflow's `GITHUB_TOKEN`.
That push can leave the new head without PR checks, and additional commits
can prevent Dependabot from rebasing the proposal. A manual API or end-to-end
run cannot substitute for the required PR checks. Follow each release branch's
own support matrix and upgrade instructions.

## Reviewing retained patches

Check upstream patch releases for the retained minor during release
preparation and when a relevant fix ships. Dependabot does not propose
updates to `COMPATIBILITY_VERSION`. Use Go at least as new as the version
in [go.mod](../../go.mod) because the updater runs `go mod tidy` with
`GOTOOLCHAIN=local`. Even for a compatibility-only patch, [verify the
upgrade](#verify-the-upgrade), including README review and the API and E2E
runs on both pins.

## Verify the upgrade

1. Review the proposed README matrix and upstream release notes for changes to
   compatibility or migration requirements.
2. Check the synchronized references and review the full diff:

   ```bash
   python3 .github/resources/scripts/sync_argo_versions.py --scope all --check
   python3 -m unittest discover -s .github/resources/scripts -p '*argo*test.py'
   git diff --check
   git diff
   ```

3. Build the backend images with `make -C backend image_all` and render the Argo
   Kustomize overlays. CRDs are referenced from the upstream release rather than
   vendored, so their Git refs must be included in the upgrade.
4. Run the API and end-to-end CI suites for both supported Argo versions and test
   the deployment before merging. Keep the previous release available for rollback.

The component targets `update_ci` (also `update_tests`), `update_manifests`,
`update_backend`, and `update_docs` are available for focused maintenance. They
read `VERSION`; a partial target does not constitute a complete upgrade. CI uses
`update_manifests` to select an older supported Argo runtime without changing the
Go module or CI version matrix. The module-major guard applies to `update` and
`update_backend`. Use `make update` for a complete release change.

`release.sh` is a no-op retained for consistency with other third-party dependencies.
