# UI capture checks

The existing screenshot harness captures fixture routes with loaded-data checks, isolated pages, deterministic form values and an optional fixed clock. The mock single-task endpoint supports artifact-to-task navigation. Interactive workflow testing belongs in the existing [smoke harness](../../scripts/ui-smoke-test/README.md).

Keep these workflows complementary: this harness checks layout and styling against mock data without a cluster. The smoke harness checks seeded runtime resources; its default comparison shares the base runtime, while `--full-stack` uses separate revision-matched deployments. Neither substitutes for component tests or certifies upgrades. Their capture manifests and report directories are separate formats and must not be interchanged.

The run-task capture waits for the selected consumer in the DOM and the loaded preview. The task panel can cover the selected node in the screenshot. Use the preview to check the panel visually.

## Retained historical evidence

The [historical baseline in the jeffspahr/jeffspahr-pipelines fork](https://github.com/jeffspahr/jeffspahr-pipelines/tree/63b638917a77d9fbe2804e04bfe21037e92480ba/frontend/docs/ui-modernization) contains 50 screenshots, capture manifests, traces, inventories and measurements. See [issue #14572](https://github.com/kubeflow/pipelines/issues/14572) for the scope of the original qualification.

[evidence-archive.json](evidence-archive.json) identifies the source commit and Git tree. The checksum applies only to the original downloadable archive. Use the pinned source tree to inspect the files. These measurements apply to the historical revision only.

## Contracts

- **Runtime:** Node ≥24.2.0; use `frontend/.nvmrc`. The script checks this before selecting its CLI entrypoint. Chromium must be available for captures.
- **CLI paths:** relative arguments and output defaults resolve from `process.cwd()`. `INIT_CWD` has no effect. npm `visual:*` scripts run in `frontend`; the comparison wrapper supplies absolute paths.
- **Capture directories:** `capture-results.json` is required. Screenshot paths resolve relative to that manifest. Keep the manifest and images together; stray PNGs are ignored.
- **Comparison:** every baseline entry is expected in current. Missing or failed captures fail with the affected side named. Additional successful current captures are informational; an explicitly failed additional capture still fails. Global capture errors always fail, while valid completed rows remain available for diagnostics.
- **Exit status:** input/capture/comparison errors always fail. Pixel changes alone fail only with `--fail-on-diff`.
- **Determinism:** the wrapper uses the same fixed UTC time for both sides. `FIXED_TIME=` selects real time; a nonempty override fixes both clocks. Use matching browser, fonts, OS, viewport and fixtures for meaningful visual comparisons.

## Use

Run captures manually from `frontend` using the Node version in `.nvmrc`. After `npm ci`, install Chromium with `npx playwright install chromium`. Start `npm run mock:api` in one terminal and `npm start -- --host 127.0.0.1 --port 4173` in another. In a third terminal, capture a single revision:

```sh
node scripts/visual-compare.mjs capture \
  --base-url http://127.0.0.1:4173 \
  --out-dir .visual/current \
  --fixed-time 2026-09-26T12:00:00.000Z \
  --viewports 1280x720,900x900
```

To compare against an existing baseline with the same viewports, run:

```sh
node scripts/visual-compare.mjs diff \
  --baseline-dir .visual/baseline \
  --current-dir .visual/current
```

Capture `.visual/baseline` against the chosen baseline application first, or use a previously captured complete directory. The default [routes](../../scripts/visual-compare.routes.json) define readiness and normalization for mock fixtures. Unknown route keys fail validation. CI runs browser-free regression tests. Run a live Chromium capture of every default route when changing the fixtures or readiness checks. Confirm that all entries in `capture-results.json` have status `ok`.

`npm --prefix frontend run visual:current` from repository root writes to `frontend/.visual/current`. For direct `node frontend/scripts/visual-compare.mjs` invocation from repository root, pass `--out-dir frontend/.visual/current` explicitly. For a cross-revision comparison, stop the manual servers first. From the repository root, run `frontend/scripts/visual-compare-run.sh <base-commit>` with an explicit baseline revision. The wrapper starts its own servers.

The default routes target an application containing the run Timeline and export/import pages. The route set includes run Timeline (retry and cache-hit fixtures) and the export/import form. Captures verify the loaded forms; they do not execute metadata exports or imports. For revisions before those pages existed, use a compatible routes file for the baseline only:

```sh
BASE_ROUTES=/absolute/path/to/historical-routes.json \
  frontend/scripts/visual-compare-run.sh <base-commit>
```

`ROUTES` selects the current routes; `BASE_ROUTES` defaults to the same file. Both accept paths relative to the invoking directory. Additional successful current screenshots are reported as added; failures still fail the comparison. A previously captured historical baseline can also be compared directly without recapturing unsupported routes.

## Verify

From `frontend`:

```sh
CI=true npx vitest run \
  scripts/visual-compare-cli.test.mjs \
  scripts/visual-compare.test.mjs \
  scripts/visual-capture-flow.test.mjs \
  scripts/visual-compare-run.test.mjs
```

These tests use fake browser transport, tiny PNG fixtures and CLI boundary checks. The large historical artifacts are archived and are not processed in routine CI.
