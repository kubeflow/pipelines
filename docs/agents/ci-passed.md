# CI merge gate

CI Check is the publisher of the `ci-passed` commit status and the only writer
of `success` or `pending`. A separate push-triggered workflow
(`ci-passed-stale-revoke.yml`) is a second writer that revokes a stale `success`
to `failure` the moment `master` or `main` advances, before the scheduled sweep runs; it
narrows the stale-base window and does not close it (see the section below). The
label with the same name is informational. Tide remains the merge authority;
human PRs still require review. Automatic Dependabot creation holds have been
removed; merging now relies on the required `ci-passed` status and the deployed
Tide policy. Existing PR-specific holds remain separate maintainer decisions and
are never removed by the publisher. Required `ci-passed` protection is configured for the development default
branch. The default-branch `workflow_run` publisher and scheduled recovery also
assess release PRs using their own base workflow policy; release branch
protection retains its separately configured required contexts. The publisher supports both `master` and `main`; external Tide
and GitHub protection must cover `main` before renaming the default branch.

On each PR or scheduled recovery candidate, CI Check calls
`ci-publish-status.yml`. Its publisher reads Actions evidence and writes the
commit status and informational PR label. A separate job receives the verified
PR number and head SHA and can dispatch queue recovery for that candidate.
The queue writer in `merge-queue-admission.yml` shares the admission group
with scheduled recovery. Cleanup of completed queue runs uses a separate
concurrency group per candidate SHA. Both reusable workflows use the caller’s event
and have no independent event subscriptions.

## Push-triggered stale revocation

A push to `master` or `main` runs `ci-passed-stale-revoke.yml`, which flips a stale
`ci-passed` success to `failure` as soon as the base advances instead of waiting
up to 15 minutes for the scheduled sweep. It reuses the same freshness
determination as recovery: a green is fresh only when its description still
carries the stamp for the live base tip. This is mitigation, not a hard
guarantee: the window between a base advance and the status write is narrowed
but not closed, and merge-time freshness enforcement (a merge queue that checks
its synthetic commit) is tracked separately. It resolves the live triggering branch tip and
skips revocation when the tip has already moved past the triggering push, so an
out-of-order job does not overwrite a green stamped for a newer base. It runs only
trusted base-branch code and writes only the commit status (`contents: read`,
`pull-requests: read`, `statuses: write`); the scheduled sweep still reconciles
the informational label. Revocation concurrency is scoped by `github.ref`:
a push to one development branch must not replace the other branch's pending
run. `cancel-in-progress: false` preserves running jobs but does not prevent
replacement of a pending job within the same group.
Discovery batches current-head statuses and selects only stale successes for
individual verification. Before revoking any candidate, it rereads that head's
status and the live branch tip; a fresh success or a newer branch tip prevents
the write. Non-green heads require no per-PR status or branch-tip reads.
The discovery snapshot never authorizes success. As before, a concurrent
publisher must validate its base before and after publishing green, and scheduled
recovery catches missed revocations.

## Contract and enforcement

`Shared CI Images` is an expected workflow whenever its PR path filters match.
Its completion events wake CI Check; image consumers also fail if source,
architecture, producer attempt or artifact checksums do not match. Keep the
producer in the generated workflow inventory and completion subscription when
changing the shared build topology. A successful consumer does not waive a
failed producer or another required check.


| Condition | Required behavior | Enforcement |
| --- | --- | --- |
| `needs-ok-to-test` present | No success, regardless of author | Explicit publisher veto; current Tide queries rely on this protection |
| Any author, membership, or bot status; no `ok-to-test` | Assess the same current-head CI evidence | Author-independent publisher and recovery |
| Expected workflow queued, running, or waiting | Pending; no success label | Trusted PR base workflow definitions and current Actions run state |
| Expected workflow absent | Pending for 15 minutes from the first status on this SHA (or a later base retarget), then failure | Durable status history and PR timeline |
| Open PR check visible before its GitHub Actions workflow | Pending for up to 15 minutes from check start or a later base retarget, then failure. Start times up to 60 seconds ahead of the runner clock count as now. Malformed timestamps, larger clock skew and explicit check failures fail immediately. | Match the check suite ID against workflow runs on the exact head SHA |
| Expected workflow cancelled or unsuccessful | Failure, even while other work is pending | Current Actions run state |
| Other discovered check pending or unsuccessful | Pending or failure respectively; known failures take precedence | Structured check-run assessment and Tide contexts |
| API or malformed evidence | Failure; no inferred success | Strict evidence validation |
| Head changes | Old events cannot publish onto the new head | Event SHA binding and PR rereads |
| Base retargets | Old workflow executions cannot authorize the new base | Durable PR timeline cutoff; original run creation must follow the retarget |
| Same-SHA rerun | Reconcile current run attempts, including unsuccessful terminal outcomes | requested/in_progress/completed events, current Actions state, and Tide contexts |
| PR or CI changes during publication | Undo stale success | Full PR snapshot, workflow evidence, and external checks reread |
| Fresh complete CI for an open PR without the explicit hold | Recover to success | Same reconciliation path for all events |

Publishing a commit status is not atomic with PR or CI updates. Tide must still
reject pending/failing constituent contexts and honor strict branch protection.
In particular, GitHub does not emit `workflow_run: requested` for reruns: do not
claim immediate queued-rerun protection from this publisher alone. Verify that
the deployed Tide configuration blocks that window before making the status
required, and whenever changing the surrounding merge policy.

The writer needs `pull-requests: write` to synchronize PR labels, in addition to
its commit-status permission; recovery discovery remains read-only. Normal
reconciliations check out the trusted event SHA. Closed PR events instead check
out the base repository's fully qualified default branch: after a fork PR merges,
its trusted event SHA is also the PR merge SHA that checkout's safety guard
rejects. Neither path checks out a PR ref or disables the guard. Current PR/head
validation still governs status and label changes after checkout.

CI result reporting does not authorize workflow execution. The publisher does not
read author identity, GitHub `author_association`, or organization membership, and
does not require `ok-to-test`. A contributor whose current-head workflows all
pass receives the same result as a member or bot. Missing, unapproved, pending,
failed, and stale workflows still cannot produce success. Workflow approval
remains owned by `gh-workflow-approve.yml` and the existing admission mechanisms.

The explicit `needs-ok-to-test` veto remains because current Tide queries do not
independently exclude that label on every merge path. Removing this veto requires
coordinated protection in every overlapping Tide query. The publisher never
removes this label, `do-not-merge`, or `do-not-merge/hold`; reviews and merge policy
remain independent requirements.

## Event invalidation and non-success results

Requested and in-progress workflow events share the normal head-scoped writer
lock, but first read only the current PR and triggering run. A matching active
run revokes an existing success without scanning workflow policy, retarget
history, changed files, or other checks. Existing pending/failure statuses are
preserved. Invalid or unreadable run identity fails closed. A completed
triggering run falls through to full reconciliation: its delayed event may have
replaced another run's invalidation or a PR retarget event in the writer queue.

Successful completion events first inspect current workflow attempts. If another
constituent is active, the PR is open and unheld, its labels are known without a
`ci-passed` label, and a subsequent aggregate-status read is already pending,
preparation returns without writes or identity outputs. The always-run finalizer
therefore also does nothing. In the single-page fixture/common case, this
read-only path costs four API reads instead of six (PR discovery, PR detail, active runs and status); it cannot overwrite a
concurrent failure or publish green. The status read follows the live run scan,
so a failure or success observed during that scan takes the normal path.

Other active-completion states retain the intermediate result and finalizer:
finalization revalidates the PR/head/base snapshot and reads the aggregate status
before publication. An active completion with clean labels but a non-pending
status costs seven reads instead of six because of the optional status probe;
label reconciliation still costs six. Paginated responses add reads to these
fixture counts. The active-run result is reused only within
this preparation invocation. A false or failed probe enters full validation,
without probing again or caching positive evidence across events. A failed status
read fails closed after emitting identity outputs for the failure finalizer.

The fallback preserves failures observed by its status reads, including a failure
published after preparation and visible to finalization. Status reads and writes
are not atomic with the independently locked stale-green revoker: a failure
written after a success read but before the pending write can still become
pending. This existing fallback race cannot publish green; the next completion
or recovery reassesses the evidence. Same-head green publishers share the gate's
writer lock; the separate stale-green revoker only writes failure. Newly appearing
external failures are assessed on the next full reconciliation rather than scanned
during each intermediate completion.
Failed/cancelled completion events probe the validated latest workflow attempts.
A current failure (including timeout, action-required, stale or startup-failure)
produces a failure-only prepared result, skipping policy and check scans. A delayed
failure event superseded by a newer attempt cannot establish failure by itself:
when no current failure is found, or the probe is unreadable/malformed, full
assessment runs. Finalization still validates the fresh PR/head/base snapshot;
recovery between preparation and finalization cannot authorize green. Interrupted
preparation fails closed without replacing an existing failure with pending.
Final successful completion retains full workflow-policy and check assessment. If the last workflow finishes after the
active-run probe, the intermediate result remains non-green; a subsequent final
completion event or scheduled recovery performs full validation. Scheduled
recovery uses the failure-only probe described below. No positive evidence is
cached across events; all pre-publication and post-publication checks remain
required for success.
The default-branch publisher applies this behavior to both development and
release PRs. Requested/in-progress invalidation and push-triggered stale-green
revocation are unchanged.

When preparation finds expected workflows missing, running, or unsuccessful,
it passes only that non-success assessment to finalization through trusted job
outputs. Finalization rereads the PR/head snapshot. Ordinary pending results also check
external results; a prepared failure already blocks success and skips that scan,
but does not repeat the workflow assessment. If workflows recover between
steps, the next completion event or recovery sweep can publish success. This
may delay green; a prepared result can never authorize it. Successful decisions
still require successful preparation and fresh workflow/check evidence before
and after publication.

## Expected workflow inventory

Queue cleanup, shared-image PR architecture selection, and regression tests
derive the inventory in memory from the workflow YAML in their checkout.
The shared-image source job installs the pinned parser for PRs. Push, queue,
and manual dispatch use fixed architecture selections and skip parsing.
Independent trigger edits can merge without competing writes to a generated
checksum. The publisher loads workflow
YAML from the PR's immutable base SHA in the upstream repository. It fetches the
workflow directory in one GraphQL query and parses its contents as data with the
trusted publisher's inventory generator and pinned PyYAML dependency. It never
executes or checks out PR code. This lets release branches retain their own
workflow filters.

Every applicable workflow must register and complete successfully for the PR head,
branch, and repository. Unknown filter syntax, incomplete or malformed API data,
and changes to the PR snapshot block success. Matching runs require valid IDs,
attempt numbers, and creation/start timestamps before latest-attempt selection;
a malformed competing run cannot be discarded in favor of an older success.
Inventory checks operate at workflow level; individual jobs and matrix conditions remain the responsibility of each
workflow and the discovered-check validators.

The sole paused lane is `.github/workflows/upgrade-test.yml` when every job has
an explicit checked-in `if: false` or `if: ${{ false }}` condition. The publisher
reports this pause in its evidence. The workflow is paused pending #14029;
re-enabling it requires a reviewed change that removes the pause guards.
There is no repository-variable override. Other guards,
mixed enabled/disabled jobs, and all other workflows still require success;
a `skipped` conclusion does not satisfy an expected workflow.

This policy belongs to the PR's immutable base SHA. After the enabling change
merges, update PR branches to include that base policy and trigger fresh upgrade
coverage. A successful status records a bounded fingerprint of its validated
base branch and SHA. Scheduled recovery revisits older successes without that
stamp and successes for a different base branch or SHA; publication also rechecks
the base before and after writing success. Branch
protection must continue to require an up-to-date base as described above.

When changing workflow names, event triggers, or the checked-in upgrade pause,
inspect the generated inventory on stdout and run the regression tests.

```bash
# Requires PyYAML (pinned in .github/scripts/requirements.txt).
python3 .github/resources/scripts/generate_ci_workflow_inventory.py
python3 -m unittest discover -s .github/resources/scripts -p '*_test.py'
```

The inventory hashes only `name` and `on` blocks. New PR workflows must also appear in
CI Check's explicit `workflow_run.workflows` selector; a regression test checks
the selector against the inventory. This list excludes CI Check itself.

After retargeting, rerunning an old execution is insufficient: GitHub retains
its original GITHUB_SHA/GITHUB_REF. Update the PR head to trigger fresh CI.
If any expected workflow does not run, inspect its trigger and approval state.
The registration deadline is derived from the earliest `ci-passed` status on the
head SHA, bounded by the most recent base retarget. Repeated events, reruns, and
changed status explanations do not extend it. API propagation can briefly leave
that first status unreadable; the next reconciliation starts from its durable
timestamp. The Checks and Actions APIs can return different snapshots. For
an open PR, a well-formed Actions check without its matching workflow run
cannot contribute a pass. Reconciliation checks the suite again on the next
event or scheduled sweep. For a missing match, use the later of the check start and
the last retarget. This gives a check triggered by a late approval its own
bounded window. Checks without a start time use the original registration
deadline. A cancellation also waits for metadata so the gate can identify
its own cancelled checks. A failed check, malformed evidence or an API error still fails closed.
Release replay and merged recovery require a match immediately.

Existing registered workflows have no aggregate runtime timeout;
their own workflow timeouts remain authoritative.

## External-check recovery

CI Check runs discovery at minutes 7, 22, 37, and 52 of each hour.
At minute 7 it uses the full recovery path for open, unblocked PRs. At the
other three slots it can defer a PR whose failing Actions status is at least
an hour old and newer than the PR's last update. The exact head must have a
complete count of check runs, all terminal, including a failure. Discovery also
reads the exact-head Actions runs and requires every attempt to be completed,
since a queued rerun can precede registration of its checks. A green
label, pending gate, or recent PR activity keeps the PR on the ordinary
recovery path. Pending commit statuses such as Tide can outlive every test.
They do not indicate that a check run is active.

Discovery uses the triggering cron expression, so a late start retains its
assigned mode. The state counts only decide when to revisit an existing
failure. A superseded check or an unobserved base change can leave an obsolete
failure visible until the next full sweep. Selected PRs run the same reconciler
for each captured number/head pair, with at most four jobs running in parallel.
Successes from a different base, or legacy successes without a base stamp, are
revalidated. Green PRs with a matching base stamp rely on event-driven
invalidation and do not allocate recovery runners.
Each job holds the same SHA-scoped writer lock as event-driven reconciliation
only while checking and publishing; no sleep or long poll holds that lock.
A late external check such as DCO can therefore recover after the final
constituent workflow event. Every sweep rechecks the explicit hold and head.
A validated failure in the latest non-publisher workflow run can establish a
negative result without loading expected-workflow policy or scanning job checks.
The probe validates the full run collection and selects the latest execution per
workflow; malformed, incomplete or unavailable probe evidence falls back to the
ordinary assessment. Pending or successful runs alone cannot take this shortcut:
retarget history, missing expected workflows and all checks remain part of full
assessment before success. A prepared failure also skips the redundant final
check scan after the PR binding is reread, because it cannot authorize green.
A completion event can recover a failed workflow immediately. The hourly sweep
uses the ordinary preflight even for heads deferred at the other slots. Stale sweep entries do not write to newer heads; existing holds
are never removed by the publisher.
Preliminary invalidation preserves existing non-success on every event. The final
assessment can replace an old failure with pending when a rerun starts. Status
writes are deduplicated by state and the published 140-character explanation to
avoid exhausting GitHub's 1,000-status limit per SHA/context. A changed explanation
updates its run link; a new run link alone does not create another status. The
`ci-passed` label remains absent until success. Label synchronization errors do
not replace an already selected failure explanation.

The structured reader paginates check runs and head-scoped Actions runs, matches
GitHub Actions checks to workflow suite IDs, and ignores superseded executions.
Latest workflow states count even before their first check record registers.

While jobs register, a page can report a new total or repeat a record from
an earlier page. The reader discards that collection and starts at page one
again, up to three retries per collection (checks, workflow runs or attempt
jobs). Randomized exponential backoff adds less than 3.5 seconds of sleep
per collection across all retries. Other collections keep their own results.
The initial gate stays pending during these reads. Persistent drift fails
closed. API errors, malformed pages, duplicate IDs within a page and the
1,000-record boundary do not trigger these retries. A short page with fewer
records than the advertised total fails immediately. Without a changed total
or a repeated ID across pages, there is no evidence of pagination drift.

The post-publication recheck uses the same retry policy. A published success
remains visible while the reader retries, which can delay revocation by up to
3.5 seconds of backoff per drifting collection plus request time. This avoids
revoking success on transient drift. If the recheck cannot verify a complete
snapshot after retries, the publisher revokes success.

The publisher is excluded by its exact workflow path and associated suite, so
its own execution cannot hold the aggregate pending.
For reruns, it reads the current attempt's job check IDs and retains successful
jobs from earlier attempts so failed-jobs-only reruns can recover. Checks from
different apps remain distinct. Individual neutral/skipped checks and the existing
name exclusions retain their prior behavior; expected workflows must still finish
successfully. Empty, incomplete, unknown, or inconsistent evidence cannot be green.
Commit statuses are excluded, avoiding a dependency on `ci-passed` or `tide` itself.

The finalizer owns the fresh check assessment; a separate third-party checker
no longer repeats the same discovery. Successful preparation and an explicit
ready result are prerequisites, not evidence that checks passed. If preparation
was interrupted, no success is possible. A prepared non-success result remains
non-success until a later reconciliation, even if workflows recover between steps.
Both expected workflows and external check evidence are reread after publication
to revoke a success that raced with a rerun. This adds API reads, including one
paginated jobs lookup per relevant rerun attempt. The runner does not wait
for the suite to finish. A queued candidate that is now successful is still
invalidated before revalidation. Status lookup traverses all combined-status pages.

GitHub can delay or drop scheduled executions, so 15 minutes is a requested
cadence, not a recovery SLA. More than 256 recovery candidates fails the discovery job
explicitly rather than silently omitting PRs. Investigate failed or missing
scheduled runs; manually rerunning CI Check remains the fallback. Do not rely
solely on `check_run`: GitHub suppresses that trigger when the check suite's
head SHA is associated with GitHub Actions. See the
[GitHub event documentation](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows).

## Missing base merge record

The freshness check establishes when the base revision became reachable on
the PR's development base branch (`master` or `main`) by reading the merged-PR record for that commit. A commit merged
through a pull request carries an authoritative `merged_at` timestamp. A direct
push of a pre-existing commit has no merged PR, so its arrival cannot be
established and the check fails closed to pending rather than passing stale
evidence as fresh.

The commit-to-PR association endpoint can omit a real merge. If it supplies no
verified match, CI Check independently scans up to 500 recently updated closed
PRs targeting the base branch (five pages of 100). Discovery only selects
candidates whose merge SHA exactly equals the base SHA. Each candidate, including
associated PRs, is reread through the individual PR endpoint and must have the
same number, `merged: true`, the expected base repository and branch, the exact
merge SHA, and a parseable string `merged_at`. Only that verified timestamp is
used by the existing freshness check. A rerun of an execution created before
that timestamp remains stale; commit dates, titles, and messages are never
substituted for merge provenance.

API failures remain pending with a retry diagnostic. Missing matches, including
exhaustion of the bounded recent-PR window, remain pending and request maintainer
investigation; malformed timestamps get a distinct diagnostic. Read the
`ci-passed` status and CI Check logs to tell them apart. A missing association
alone does not prove a direct push: inspect the authoritative merged PR record.
Rerunning tests cannot establish missing provenance or expand the search window.

Recovery for a missing record is a maintainer action. A maintainer should
confirm whether the base revision landed through a pull request. If it did,
investigate why the merge record is absent or malformed and correct it. If it
landed through a direct push (for example a fast-forward integration), the
maintainer decides the next step, such as merging a follow-up through a pull
request to restore provenance. Do not weaken the freshness check to admit
stale evidence.

For stacked pull requests, retarget each dependent PR to `master` after its
parent merges, then merge it through that PR. Merging into a staging branch and
fast-forwarding `master` to the resulting commit does not create a merge record
for `master`. The staging PR's timestamp proves arrival only on its own base
branch and must not be reused as the arrival time on `master`.

A recovery PR targeting `master` is subject to the same missing-base blocker.
After reviewing its diff and available CI evidence, a maintainer must explicitly
authorize any exceptional merge required to restore provenance. Keep required
checks and the freshness validator intact; do not synthesize a successful
`ci-passed` status. Verify the recovery PR's authoritative merged record names
`master` and its merge SHA matches the new base tip. Then update affected PR
branches to include that tip and trigger new CI executions. Rerunning executions
created before the recovery merge does not establish freshness against the new
base.

## Controlled bootstrap after the default branch rename

**The rename is not ready for normal merging until this bootstrap is complete.**
Renaming `master` to `main` retargets open PRs, but the last base commit's
historical merged PR still identifies `master`. The verifier deliberately rejects
that record as proof of arrival on `main`; even newly successful CI remains
pending with `no merged PR for base ...`. Do not treat another branch's merge
record as trusted, synthesize a `ci-passed` success, or wait for the sweep to repair
this. The sweep uses the same provenance requirement.

Use one explicitly authorized bootstrap PR to establish a real merge record on
`main`. This is a cutover operation, not an automatic exception in the validator:

1. **Before renaming**, identify the maintainer authorized to perform one exceptional
   PR merge with pending `ci-passed`, and verify the applicable repository and
   organization rules permit that actor's narrowly scoped bypass. If that authority
   is unavailable, stop before renaming; this preparation PR alone cannot complete
   the migration. Do not disable required checks or grant broad bypass permissions.
2. Freeze all normal merges, including every overlapping Tide query and Dependabot,
   and drain publication jobs. Record the final `master` SHA `B`, its authoritative
   merged PR, current rules/check app bindings, and the intended bootstrap reviewer.
3. Rename through GitHub and verify `main` still points to `B`, the old historical
   record still names `master`, and main protection/Tide requirements are active.
   Keep normal merges frozen throughout the following steps.
4. Open a minimal documentation-only bootstrap PR against `main`, based on `B`.
   For example, record the branch migration checkpoint in the migration guide.
   Review its exact diff and head SHA `H`; require DCO, the normal review/label
   requirements, and all applicable constituent CI and external checks to pass on
   fresh executions for `H` against `main`. Confirm `ci-passed` is pending solely
   because `B` lacks a verified main merge record. Any other failure blocks the
   bootstrap. An empty diff or a direct push is not a substitute for a merged PR.
5. Record explicit authorization on that PR for **this PR, head `H`, and base `B`**.
   Immediately re-read both SHAs and the evidence, then have the authorized actor
   perform the one exceptional PR merge, pinning the reviewed head (for example,
   `gh pr merge <number> --repo kubeflow/pipelines --squash --admin --match-head-commit <H>`
   only where existing policy permits that actor's bypass). Abort if either SHA
   changed, the pending reason changed, or the merge cannot be performed under
   existing policy. This is not authorization to merge any other pending PR.
6. Read the merged PR through GitHub's API. Require `merged: true`, upstream
   repository identity, `base.ref: main`, a valid `merged_at`, and
   `merge_commit_sha` equal to the current main tip `C`. Preserve these records
   with the cutover evidence. A failed or ambiguous read keeps the freeze in place.
7. Update subsequent PRs to include `C` and trigger **new** CI executions strictly
   after the bootstrap merge and any retarget event. Rerunning an old execution is
   insufficient. Verify CI Check produces success through the ordinary validator,
   and that missing/failing CI, stale base evidence, and delayed revocation events
   remain blocked. Verify both branch concurrency groups are independent.
8. Reconfirm protections and resume Tide/normal merges only after the normal path
   is proven. If bootstrap cannot be completed, retain the freeze and use the
   coordinated rollback procedure; do not weaken the validator to recover.

The regression `test_rename_requires_controlled_bootstrap_then_fresh_main_ci`
models the transition: a historical master record passes on master and stays
pending on main; a real main bootstrap record allows only strictly newer CI.
GitHub documents [branch rename behavior](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-branches-in-your-repository/renaming-a-branch)
and [pending-run replacement](https://docs.github.com/en/actions/how-tos/write-workflows/choose-when-workflows-run/control-workflow-concurrency).

### November 16, 2026 migration checkpoint

The `master` to `main` rename preserved base commit
`fb0ab08126ca305804e2b37b8cd1691b780099fb`. Its associated merged PR,
[#15691](https://github.com/kubeflow/pipelines/pull/15691), records `master` as
its base branch. That historical record does not establish arrival on `main`.

The documentation-only PR adding this checkpoint is the bootstrap candidate
for that base. Its creation does not authorize an exceptional merge or complete
the cutover. Record the reviewed head, exact base, passing constituent checks,
and maintainer authorization on the PR using the procedure above. After its
merge, verify the new `main` merge record before updating other PRs and starting
fresh CI against that new base.

## Validation and coordinated rollout

Publisher code always executes from the trusted base revision. A PR changing the
publisher therefore does not change the status display on its own CI run; the new
behavior becomes active after merge. Validate the structured reader with fixture
regressions and read-only live snapshots, then exercise pending, failure, success,
reruns, base retargets, and late external-check recovery on upstream after merge.
The release tool's `watch_pr_ci` must keep waiting for pending and still stop on
actual failure.

The coordinated infrastructure change is
[GoogleCloudPlatform/oss-test-infra#2674](https://github.com/GoogleCloudPlatform/oss-test-infra/pull/2674).
It scopes required `ci-passed` protection to `master`, preserves strict protection,
adds `needs-ok-to-test` exclusions to overlapping Tide queries, and makes Tide
honor GitHub's blocked state. Release branches keep their existing requirements;
requiring `ci-passed` before their publisher is upgraded would block releases.
The infrastructure PR needs its own maintainer testing, review, and approval.

Inspect live GitHub protection and deployed Tide behavior; configuration in a PR
or in the Prow repository is not evidence that protection was applied. Verify
`master` requires `ci-passed` with `strict: true`, existing required checks retain
their app bindings, release protections remain unchanged, and pending/failing
constituent contexts and queued reruns block merges. Do not claim the external
Tide rollout complete until its deployed effect is verified.

Never remove or revert a required status's publisher without coordinating the
corresponding protection and merge policy. If rollback is needed, retain a working
publisher and restore containment before changing merge requirements. Holds only
protect PRs that actually carry them; audit existing PRs as well as creation labels.

## Recover a pending aggregate after a release merge

Ordinary reconciliation preserves a merged PR's published status. If a release
PR merges while `ci-passed` is pending, later successful constituent runs cannot
repair that aggregate through the open-PR sweep. Release qualification still
requires green CI; do not bypass the gate or manually create a success status.

After verifying the PR number and exact tested head, dispatch **CI Check** from
the default branch with `merged_pr` and `head_sha`. For example:

```sh
gh workflow run ci-checks.yml --ref main -f merged_pr=12345 -f head_sha=<40-character-head-SHA>
```

This explicit recovery accepts only merged `release-X.Y` PRs in this repository
whose aggregate is pending, or whose leftover success/failure is proven to come
from an interrupted recovery run. It binds the head, merge commit, repository and branch,
and requires identical tested and landed trees. The landed commit must have a
single parent. For a single-commit PR, the tested head must have that same sole
parent. For a two-commit PR, the first PR commit must have one parent. The
second must be the tested merge of that first PR commit (first parent) and
the exact landed base (second parent). Other commit shapes fail closed.
These checks establish the immutable base for the required workflow inventory
even when the release branch has advanced since the PR merged. Recovery uses
this inventory throughout validation regardless of the current merge queue rule.
The workflow attempts must agree at preparation, immediately before publication,
and during the post-publication check. A change during publication revokes the
success written by that recovery. Other green or failed aggregate statuses are left untouched. Successful preparation,
required-workflow validation and the fresh external-check reader are all required. Identity
changes, unavailable evidence and pending or failed checks cannot authorize a
success. Recovery does not change PR labels. No release tag or package is published by this workflow.

Cleanup retries the exact status-ID ownership lookup/write three times. A
transient error cannot silently skip rollback; a persistent API outage fails the
job explicitly. Once GitHub is available, start a **fresh dispatch**, rather than
rerunning the failed run. Recovery authenticates the old status URL against the
Actions run's repository, workflow path, dispatch event, default branch and
completed failure/interruption outcome, then resets only that exact status to
pending before checking evidence. A running owner fails explicitly, including a
rerun of the same run ID. Newer writers are preserved. Do not proceed with release
publication while cleanup is outstanding.

## Development-branch merge-group CI

The test workflows also accept `merge_group: checks_requested` for `master` and
`main`. The trusted builtin-token controller also explicitly dispatches missing
CI workflows on native queue refs because enqueueing with `GITHUB_TOKEN` does not
reliably start `merge_group` Actions CI. No additional App or PAT is required.
Queue candidates run every PR test lane for their target branch regardless
of PR path filters; this covers the combined candidate without inferring files
from one constituent PR. The checked-in upgrade-test pause remains the sole exception. The inventory
records both PR and merge-group triggers, and the queue verifier rejects a
target-branch PR lane that lacks a corresponding queue trigger or guarded dispatch
support. A dispatch on `refs/heads/gh-readonly-queue/` always selects queue mode,
even without inputs. Its required guard validates `queue_head_sha`, plain
`queue_base_ref` (`master` or `main`), and `queue_base_sha` against the actual queue
ref, run SHA, and live base. Missing or inconsistent inputs fail; ordinary manual
filters cannot narrow queue CI coverage.

CI Check's separate `check_merge_group_status` job handles constituent
`workflow_run` events. It checks out `github.workflow_sha`, the trusted publisher
revision on the default branch, never the candidate. It reads workflow policy
from an immutable snapshot of the upstream target branch (`master` or `main`)
as YAML data, checks native `merge_group` and guarded `workflow_dispatch` runs
for the exact candidate SHA, repository and queue branch, and publishes
`ci-passed` only onto that SHA. It validates the triggering run through the
individual-run endpoint, rejecting an older attempt or conflicting identity even
when workflow lists still show green. It rereads run attempts and refs before
and after publishing success. A successful candidate status records the base SHA,
queue policy snapshot, and verified workflow attempts in a fingerprint on its run
link. When those inputs still match, recovery preserves the existing green status.
When the aggregate is already pending, a start or intermediate success can
defer validation if the latest execution of a required workflow is still active.
The publisher selects that execution across native and dispatched runs. An
older active start cannot hold the aggregate pending after its replacement passes. The
last completion and scheduled verification still reconcile the full evidence.
Queue-enforcement lookup failures revoke prior success. Missing or running lanes remain pending; failed,
cancelled or skipped lanes cannot pass. Rebuilt/deleted candidates cannot lend
their results to a new candidate. Changes to the target branch during
reconciliation leave success unconfirmed until a subsequent constituent event
or scheduled recovery revalidates policy.

Queue reconciliation does not synchronize PR labels or replace PR admission,
review, hold or external-check policy. DCO remains an independently required
GitHub check; the queue aggregator evaluates expected test workflows rather than
waiting for external checks that may arrive after the final workflow event.
Recovery scheduled every five minutes discovers newly built candidates and
reconciles their statuses. GitHub sets the build concurrency. Recovery visits distinct
prepared commits in queue order and starts missing workflows without waiting
for earlier tests to finish. It waits at gaps in the built queue prefix.
The front candidate needs no budget probe. Before reserving missing workflows
for each later candidate, recovery requires at least 5,100 REST core requests
and 1,700 GraphQL points remaining. Low or unavailable budgets defer dispatch
until a later sweep or until the candidate reaches the front. Native and
already dispatched workflows can still report results at every position.

The threshold allows for one dispatch plus an hour of scheduled work (12
recovery sweeps and four CI Check sweeps). The [35-workflow recovery for
#16768](https://github.com/kubeflow/pipelines/actions/runs/52388849285/job/162047934115)
recorded 272 REST and 69 GraphQL attempts across the writer. We budget 300 REST
requests and 100 GraphQL points per sweep as a planning estimate. GraphQL
costs vary by query. Revisit these estimates if workflow counts, schedules
or observed API costs change.

Enqueue and scheduled recovery own fallback dispatch. A completion on a live queue ref
updates CI. A completion on an obsolete
ref can still trigger cleanup. Completion cleanup uses a separate concurrency
group per candidate SHA, allowing pending scheduled recovery to retain its place
in the admission group. Dispatch receipts reserve each candidate/workflow attempt before
the API call, allow 120 seconds for run registration, and cap dispatch at three
attempts when no run registers. Existing native or dispatched runs prevent
duplicate dispatch, including failed/cancelled runs; those require an intentional
Actions rerun. Receipts cannot satisfy required CI checks.
Successful admission records a separate `queue-admission-attempt` receipt on the
PR head, consuming the workflow-attempt fingerprint bound to the trusted
publisher's successful status. Admission requires current workflow evidence to
match that fingerprint; starting or failing a rerun cannot reuse an old green.
A failed or removed candidate cannot cause recovery to re-enqueue the same green head indefinitely;
a deliberate PR CI rerun must produce a fresh successful admission status.
As with PR reconciliation, status writes are not atomic with Actions updates,
and `workflow_run: requested` is not emitted for reruns. Validate rerun behavior
against the deployed queue before enabling it.

This repository change does **not** enable a merge queue or alter GitHub/Tide
settings. Before activation, verify the installed DCO app reports on queue SHAs,
coordinate Tide and protection changes while preserving approval/hold policy,
and complete a full-inventory smoke test, multi-PR queue test, failing/cancelled
lane and explicit-rerun tests, rebuilt groups, held/revoked-approval candidates,
and missed-event recovery on GitHub. [Experiment PR #15565](https://github.com/kubeflow/pipelines/pull/15565)
proved builtin-token dispatch and verified status publication can drive a native
queue merge; it did not establish production readiness for those cases. Activate
for the current development branch, with squash merging and low build concurrency. Supporting both names in CI does not migrate GitHub protection
or Tide configuration during a rename; coordinate those settings separately. Keep
release branches on their existing merge path. Queue runs build images without
publishing them and use the queue SHA for test source downloads. Shared CI image
production builds both architectures for queue candidates; producer and consumer
provenance must agree on the exact queue ref, candidate SHA and base identity,
including when native and dispatched runs reuse each other's artifacts.

Queue admission preparation and the reviewed external Tide patch are described in
[merge-queue-activation.md](merge-queue-activation.md). The checked-in admission
policy defaults to disabled, preserving existing PR freshness and revocation.
