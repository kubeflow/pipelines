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

For patch and minor updates, the command keeps the older minor release pinned
in [COMPATIBILITY_VERSION](./COMPATIBILITY_VERSION) and prepares the README
matrix in the same change. CI checks that the standalone API, Kubernetes-native
API and end-to-end scenario jobs deploy both pins. Require passing runs on the
candidate and retained versions before merging the proposed support matrix.
A major upgrade requires a separate migration and explicit maintainer approval.

To change the compatibility release deliberately, edit `COMPATIBILITY_VERSION`
and run `make -C third_party/argo update`. It must remain on an older minor line.

## Dependabot synchronization

The default branch's [Argo coordinator](https://github.com/kubeflow/pipelines/actions/workflows/argo-dependabot.yml)
runs daily at 14:23 UTC and supports manual dispatch from main. It checks main
and release-2.18 independently. It uses the built-in GitHub token and the
target branch's trusted updater. It never checks out PR code.

The coordinator accepts a single verified Dependabot image or Go module proposal
for a newer stable version in the same major line. It prefers the image PR when
both propose the same tag. It skips drafts, holds, major upgrades and already
coordinated PRs. Conflicting candidates or drift in the files being updated need
maintainer review. The commit requires the original PR head to remain unchanged.
Use the manual update command above for exceptions.

After a bot commit, check the PR for **Approve workflows to run**. GitHub can
require a maintainer to start native pull request checks. Review the changes
before granting approval. Manual API or E2E dispatches cannot replace those
checks. The coordinator neither approves nor merges PRs. Tide retains its
existing merge requirements.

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
