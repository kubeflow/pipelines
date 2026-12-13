# Upgrading Argo Workflows

Argo upgrades must keep the Go client and CLI, controller and executor images,
upstream manifests and CRDs, CI matrices, and runtime preload images aligned.
Use the complete update command for both Dependabot proposals and manual upgrades.

## Planned KFP 3.0 support boundary

The release-2.18 branch retains Argo 3.7.x compatibility coverage. The
[compatibility matrix](../../README.md#dependencies-compatibility-matrix)
lists the default and compatibility release lines tested in API and end-to-end CI.

[Upstream maintains the two most recent minor releases](https://argo-workflows.readthedocs.io/en/latest/releases/),
currently 4.0 and 4.1. Retaining 3.7 here is a KFP 2.x compatibility commitment,
not a claim that upstream still provides routine 3.7 maintenance or security fixes.
Operators should prefer the default 4.x runtime.

Argo Workflows 3.x remains supported for KFP 2.x, but is deprecated and will not be supported by
Kubeflow Pipelines 3.0. Before the KFP 3.0 release, replace the 3.x compatibility lane with the
oldest supported 4.x release, update the public compatibility matrix and operator upgrade
documentation, and verify the resulting minimum and maximum versions through the API and end-to-end
CI matrices. Track this work in
[the KFP 3.0 compatibility issue](https://github.com/kubeflow/pipelines/issues/14139).

## Upgrade the current release

From the repository root, select an exact stable tag:

```bash
ARGO_TAG=v4.1.7
make -C third_party/argo update ARGO_VERSION="${ARGO_TAG}"
```

The command updates `VERSION` and every maintained reference, including `go.mod`
and `go.sum` through `go mod tidy`. It validates the complete edit plan and resolves
Go dependencies before writing tracked files; failed validation or dependency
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

1. Check the synchronized references and review the full diff:

   ```bash
   python3 .github/resources/scripts/sync_argo_versions.py --scope all --check
   python3 -m unittest discover -s .github/resources/scripts -p '*argo*test.py'
   git diff --check
   git diff
   ```

2. Update the minor versions in the public [compatibility matrix](../../README.md)
   when either supported release line changes. Review upstream release notes and
   migration requirements; pin synchronization does not establish compatibility.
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
