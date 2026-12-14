# Pipelines UI qualification, December 14, 2026

**Partial qualification.** This is a record of the modernization review, not release approval. [PR #14584](https://github.com/kubeflow/pipelines/pull/14584) was rebased on `add0b3e85080e972769134512758321152d008b1`. The tested production source was `7b77b5a63440da837ceaa379c0d57115d79bc842`. Revision `f20f7878ed1648e761820c94a45ecd9e75189640` changed only the browser test for task-switch cancellation. After observing cancellation of the retry-pod request, the test accepts cancellation or completion and still verifies that stale output stays hidden.

The [ZIP](../../archives/ui-qualification-2026-12-14.zip) contains selected machine-readable reports and job metadata. [File hashes](sha256.json) cover the extracted files. The [archive index](../../index.json) records the ZIP digest. Run IDs refer to [the public fork](https://github.com/jeffspahr/jeffspahr-pipelines/actions). The harness revisions include the one-time qualification scripts. The production build excluded these scripts. Full traces, browser screenshots and container images remain subject to Actions retention.

## Browsers

[Linux and Windows](https://github.com/jeffspahr/jeffspahr-pipelines/actions/runs/49360504405) passed 436 of 438 checks. Chromium and WebKit passed 73 each on each operating system. Playwright Firefox on both systems timed out after three seconds waiting for every node of a 201-node DAG to fit after direct navigation or reload. This finding needs investigation. [Native Linux Firefox and ESR](https://github.com/jeffspahr/jeffspahr-pipelines/actions/runs/49360288940) each passed a different set of 15 checks.

The [first matrix](https://github.com/jeffspahr/jeffspahr-pipelines/actions/runs/49359082289) exposed a Windows artifact-download path problem, the retry-log cancellation test and stale native schedule selectors. The final Windows jobs used the pinned GitHub artifact action directly. Native tests opened Advanced execution settings and verified the updated schedule error and successful retry. The reviewed bundle came from [the build step of run 49358582283](https://github.com/jeffspahr/jeffspahr-pipelines/actions/runs/49358582283), whose subsequent browser-inventory upload failed. The inventory was republished alongside the matrix.

## Performance

[Matched measurements](https://github.com/jeffspahr/jeffspahr-pipelines/actions/runs/49359774773) used [four pinned builds](https://github.com/jeffspahr/jeffspahr-pipelines/actions/runs/49357856242). The fixture exposed the original four runs on both API paths. The harness adapted search and editor labels and retained unexpected shifts while completing all 126 samples.

19 of 22 initial comparisons passed. The compressed entry was 643,615 bytes versus 596,868 on the previous UI checkpoint. The ratio to legacy was 0.8192 against a maximum of 0.80. Median task opening took 113.2 ms against a 113 ms limit. The Active/Archived toggle moved approximately 90 px horizontally on all seven candidate filter trials, violating the layout invariant despite passing the numeric CLS limit.

[Scaling measurements](https://github.com/jeffspahr/jeffspahr-pipelines/actions/runs/49367931347) reused the same verified builds in a separate job. The adapter handled the checkpoint's API path, edge IDs, control casing and missing-value label. Five of seven scaling comparisons passed. On the 200-task graph, median graph readiness was 2,140 ms against a 1,592 ms limit. Selecting a task and opening its inspector took 318 ms against a 172 ms limit. Fit view and all four comparison metrics passed. Across both runs, **24 of 29** comparisons passed. The original performance job stopped at the historical graph fixture after the matched samples. The companion job completed all scaling comparisons and reported a budget failure.

## Reproduction notes

The harness is based on [#14757](https://github.com/kubeflow/pipelines/pull/14757) at `289321ede7c349dfe4e1a0167c93634d7964541c`. The archive records the harness commit for each job. It preserves the reported failures, including attempts superseded by fixture repairs. The October snapshots describe earlier revisions. Use the December measurements for this candidate.

The browser build artifact was `16793376843`, GitHub SHA-256 `52fd743004aa27e03139fd159315f9fbce7393288c49c108204e50e24388ac41`. GitHub cancelled all 18 macOS-dependent jobs without assigning a runner. These comprised three macOS Playwright lanes, nine macOS vendor lanes, and six Safari desktop and simulator lanes. They provide no compatibility result. The [comparison archive](../../archives/comparison-14195.md) covers a separate cross-version exercise and is excluded from these counts.

## Deployment and rollback

The [final rehearsal](https://github.com/jeffspahr/jeffspahr-pipelines/actions/runs/49371230549) used baseline `add0b3e85` and candidate with qualification harness `5a90b9cc6b6195a67e51bfb8eb5deec9416072f7`. Standalone passed 18/18 checks including seven rollback checks. Multi-user passed 21/21 including eight rollback checks. All 193 sampled health probes were ready during rollout and rollback. The checks covered image identity, stored preferences, runs, schedules, logs, artifacts, signed TensorBoard access, backend configuration and consistent assets after reload. Multi-user also checked namespace switching and access denial.

The ZIP retains three earlier failed rehearsals under `deploy/`.

- [First attempt](https://github.com/jeffspahr/jeffspahr-pipelines/actions/runs/49358050290) failed rollout with the October baseline and current health probe. The next run used the PR base image.
- [Second attempt](https://github.com/jeffspahr/jeffspahr-pipelines/actions/runs/49362501755) exposed a stale TensorBoard selector. The harness switched to the current application header.
- [Third attempt](https://github.com/jeffspahr/jeffspahr-pipelines/actions/runs/49367186054) encountered a service proxy mismatch in standalone and a manifest versus image configuration digest mismatch in multi-user. The final harness used a TCP relay and resolved the image manifest identity.
