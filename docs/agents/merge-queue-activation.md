# Merge queue admission and Prow cutover

The activation policy selects `~DEFAULT_BRANCH`, resolved from live repository
metadata to either `master` or `main`. It never enables both names at once.
Support changes can merge with the current policy unchanged. Additional branch
activation requires the coordinated sequence below. The trusted default-branch controller requires both the enabled policy
and an active queue rule; enabling policy without that rule fails closed.
The nondefault name and unconfigured release branches retain existing behavior.
`release-2.18` is explicitly enabled alongside the default selector; its workflow
prerequisites landed in #15702 and #15703. See the release activation section below. Unexpected
default branch names, unreadable metadata, or mismatched repository identity fail
closed. The selector is resolved afresh at enforcement boundaries.

The JSON files linked below are review artifacts, not automatically applied
settings. No workflow applies them or changes live Tide.

## Admission and candidate validation

When a branch is explicitly enabled, the publisher first reads GitHub's effective
branch rules. It requires an active `merge_queue` rule from a repository or
organization ruleset. A missing rule or unreadable response cannot authorize
success. An existing queue object or an evaluate-mode ruleset is insufficient.
Classic branch protection alone is not the activation contract for this code.

In this mode, PR `ci-passed` checks current-head executions and attempts, expected
workflow coverage, external checks, and durable base-retarget history. It still
loads trusted workflow policy from the current target branch. Only the requirement
that executions start after every new base commit is relaxed. Push revocation
skips that branch only while the queue rule is verified. Queue admission statuses
identify their target branch, and recovery revisits greens when policy mode or
base policy changes. Queue candidates continue to run all applicable lanes against
the exact combined SHA, with no relaxation of candidate freshness or image identity.

CI Check delegates queue mutations to the local reusable workflow
`.github/workflows/merge-queue-admission.yml`. Its `reconcile` job shares the
`merge-queue-admission` group with recovery for admission events. Queue-run
cleanup uses a separate group per candidate SHA. Both run independently of
the status-recovery matrix. A PR event reconciles admission or revocation for the affected PR.
Use the release verifier that recognizes both inline and reusable CI Check job
names before switching publisher layouts. Keep that verifier during rollback
while published statuses still point to reusable jobs. The wakeup is a
best-effort notification. A cancelled notification on a merged PR is checked
against the upstream workflow and tested head, and release qualification still
requires independent CI evidence.

A newly verified PR success wakes admission for that exact head. The controller can
start missing CI immediately if the enqueue response or the subsequent queue
snapshot provides a candidate SHA. It verifies the current queue and exact
PR ref before dispatch.
A queue workflow completion reconciles only the reported queue ref and SHA.
The per-SHA publisher verifies the aggregate result. Scheduled recovery
discovers candidates that GitHub built or replaced later, checks current
queue members, and revisits ready PRs whose pending event was replaced. Admission is excluded
from the aggregate's test checks to avoid a dependency cycle.

### Why a PR is waiting

The optional `merge-queue-admission` commit status explains the latest admission
assessment for the PR head. It is separate from `ci-passed`: green CI alone does
not mean GitHub's merge requirements are satisfied. The status reports missing
approvals or holds, waiting for current-head CI or an eligible retry, unresolved
review conversations, or a recognized GitHub enqueue rejection. Once admitted,
it reports `Queued; awaiting merge-group checks.` A surviving sweep also updates
already queued PRs, so replaced controller jobs do not leave stale blocker text.

For a PR outside the queue, a current-head `CHANGES_REQUESTED` review decision
defers admission until the decision changes. If GitHub refuses to enqueue a
workflow edit because the Actions token lacks workflow permission, the controller
records the rejection for that PR head and base commit. With green CI it skips
repeat attempts for one hour. A new head, a changed base commit, or expiry
allows another attempt. A maintainer with workflow permission can enqueue the PR
during that interval.

Recovery reads healthy queue members' admission statuses together with their
queue policy data. An exact match on commit, state, description, and PR URL
saves a separate status read. Missing or different statuses still get an
individual check before publication.

Conversation counts are read across all review-thread pages when the branch's
effective rulesets or classic branch protection require resolution. The controller
reads classic protection through `Ref.refUpdateRule`, which is visible to non-admins.
Resolve the threads after addressing them;
replying alone does not satisfy GitHub's requirement. A race with a new comment
is still enforced by GitHub at enqueue time. Known policy rejections leave a PR
pending without failing the shared sweep. Unexpected API errors still fail the
controller and retain its conservative cleanup; inspect the latest admission or
recovery job logs when the diagnostic says admission could not be verified.

Statuses are attached to the inspected head and identical updates are deduplicated.
The controller revisits eligible PRs on subsequent events and five-minute recovery
sweeps; the diagnostic is not a live guarantee and does not promise a start time.
**Do not require this status or use it as CI evidence:** it succeeds after admission,
so requiring it before enqueue would create a dependency cycle. Status publication
errors are logged without blocking admission or removing a queued PR.

Admission and recovery share a single writer with `queue: max` so an unrelated
admission can wait alongside a pending recovery sweep. GitHub allows up to
[100 pending jobs per group](https://docs.github.com/en/actions/how-tos/write-workflows/choose-when-workflows-run/control-workflow-concurrency).
CI Check groups repeated PR completions by source repository, SHA and PR
number. When a fork has no PR link, the source branch replaces the PR number.
Events with multiple links leave admission to scheduled recovery. Queue
cleanup completions share a group per candidate SHA.
GitHub can replace a pending duplicate in that outer group. A cancellation
there does not describe a PR's eligibility. Use the per-PR diagnostic and
native queue membership instead of a
Tide summary of those jobs. Native-queue branches must remain excluded from Tide's
merge queries as described below; this diagnostic does not deploy external Tide
configuration changes.

Eligibility preserves Prow's `lgtm` plus `approved` requirement for normal PRs.
Only the exact `dependabot[bot]` Bot identity receives the existing development
branch review exception. Draft/closed PRs, `needs-ok-to-test`, `needs-rebase`,
`do-not-merge`, and every `do-not-merge/*` hold block admission. Prow remains the
owner of approval labels and OWNERS interpretation. The bridge never adds approval
labels or waives checks. It uses `enqueuePullRequest` with `expectedHeadOid` and
`jump: false`; it never directly merges or enables auto-merge as a fallback.
GitHub still enforces DCO and the other configured required checks.

Before automatic admission, the controller checks for dependency manifests or
lockfiles (including GitHub workflow and action definitions) changed by both the incoming PR and an earlier PR in the same queue.
The check also covers `.github/resources/ci-workflow-inventory.json` on
branches that still track it. On `main`, keep the workflow YAML edits and
drop that generated file when updating older PRs. Queue cleanup regenerates
the inventory in memory without writing to the PR branch.
Two PRs can edit the same file and merge cleanly. For an overlap, the controller
tests the combined changes with Git and defers the incoming PR only if Git
reports a conflict on an overlapping dependency file. Other ready PRs can still
enter the queue. Rename aliases are retained on both sides. File discovery uses only immutable
base/head comparisons; a truncated comparison is inconclusive rather than
falling back to a moving PR file list. An inconclusive probe leaves the merge
decision to GitHub.

A confirmed conflict is recorded against the PR head, target branch tip and
ordered queue snapshot. Recovery can reuse that decision while those inputs
match and checks again when they change. Deferral does not consume the retry
reserved for a PR removed after failed queue CI. If a conflicting change has
already merged, the incoming PR may still need to update its branch.

The controller also checks the live base and ordered predecessor PR heads after
enqueue. Candidate commits may be rebuilt for those unchanged inputs without
causing compensation. A race
causes a compensating dequeue before admission consumption is recorded. A
reserved retry is released only after removal is confirmed, using a bot-authored
receipt bound to the original admission ID, CI fingerprint and confirmed
manual removal event ID from the GitHub Actions controller. Native queue
failures and maintainer removals cannot release a retry. The removal must remain the latest queue event before
reservation and again before enqueue; later manual queue actions invalidate
the receipt. Uncertain or stale removal evidence keeps the retry consumed.
An acknowledged enqueue that disappears before observation still records its
admission attempt; it cannot bypass the retry cooldown or limit on the next
sweep. The receipt retains GitHub’s enqueue timestamp so removal chronology
does not depend on when the status write finishes; earlier-admission removals
remain ineligible. The receipt also contains a hash of the queue entry ID.
Repeated writes for one entry count once, even if a status response was lost.
Older receipts without the ID still count individually.
Read failures after acknowledgment also attempt to record
consumption while retaining the independent cleanup path. A new sweep must recheck the queue and all admission
requirements before retrying; the original admission budget is not reset.

The bridge rereads PR policy around admission and attempts dequeue when policy
changes or admission becomes uncertain. It invalidates affected queue-candidate
statuses before removal where possible; status-write failure does not suppress
an independent dequeue attempt. Queue CI also rereads policy before and after
publishing success. Each boundary fetches queue membership and all member policy fields in two
fresh GraphQL requests, avoiding per-entry REST requests during dispatch fanout.
These mutable snapshots are never cached between boundaries.
GitHub exposes queue entries rather than an authoritative
merge-group members connection, so validation conservatively checks all entries
and requires the candidate SHA to appear as a current entry head. A held later
entry can temporarily block an earlier candidate until removal. Incomplete,
malformed, or more-than-100-entry snapshots fail closed. Initial rollout must
confirm the API's entry commit/position semantics using real candidates.

Prow labels and GitHub mutations are asynchronous. This preserves the existing
Prow label-based approval policy; it does not introduce cryptographic binding of
review approval to a head SHA or atomic hold-versus-merge semantics. Test removal
of `lgtm` on head changes in the deployed Prow installation. Event handling and
scheduled recovery reduce missed-event exposure but have no strict latency SLA.

## Builtin token and explicit queue CI

Admission, dispatch, and `ci-passed` publication use the repository's builtin
`GITHUB_TOKEN`. No additional App installation, App private key, or PAT is
required. Keep the existing GitHub Actions binding for the required `ci-passed`
status, and do not grant rule bypass. The trusted controller needs permission to
mutate the queue, dispatch Actions workflows, and write commit statuses. Candidate
code and downloaded PR artifacts never execute in this controller.

GitHub's merge queue normally starts configured Actions CI through
`merge_group: checks_requested`. Explicit dispatch is specific to our automatic
admission path using `GITHUB_TOKEN`, not an inherent merge-queue requirement.
GitHub suppresses most workflow triggers caused by this token to prevent recursive
runs; `workflow_dispatch` and `repository_dispatch` are explicit exceptions
([GitHub documentation](https://docs.github.com/en/actions/how-tos/write-workflows/choose-when-workflows-run/trigger-a-workflow)).
In the isolated native-admission probe ([#15562](https://github.com/kubeflow/pipelines/pull/15562)),
token-based enqueue succeeded but candidate Actions CI was not observed; the
human-token control started CI. The explicit-dispatch probe
([#15565](https://github.com/kubeflow/pipelines/pull/15565)) successfully ran
[candidate CI](https://github.com/kubeflow/pipelines/actions/runs/43376145061)
and merged through the native queue after verified status publication.

This preserves automatic admission without an additional App credential,
long-lived PAT, or manual enqueue step. If admission later uses a separate App
credential, verify native `merge_group` delivery end to end before retiring the
dispatch workaround; candidate validation and required-check publication still
need to be preserved.

The controller therefore discovers the current native queue candidate and
explicitly dispatches every missing required workflow on its exact queue ref.
Native `merge_group` runs remain supported; a matching registered native or
dispatched run suppresses duplicate dispatch. The trusted publisher verifies the
complete workflow inventory, exact candidate, latest attempts, live base, and
approval/hold policy before writing `ci-passed` to the candidate SHA. Dispatching
CI does not replace GitHub's queue or directly merge a PR.

Every explicitly dispatched queue workflow receives `queue_head_sha`, `queue_base_ref` (plain `master`
or `main`), and `queue_base_sha`. The queue ref itself forces queue mode; absent
or invalid inputs cannot fall back to ordinary manual execution. A required
validation job checks the queue ref, actual workflow SHA, target branch, and live
base SHA against those inputs. Queue runs execute the full automatic test lanes,
ignoring manual test filters, and do not publish images. Artifact reuse requires
the same repository, queue ref, candidate SHA and target ref. If a prior entry
merges between producer and consumer dispatch, their base SHAs may differ.
In that case the shared image resolver verifies that both are ancestors of
the same candidate. An unavailable comparison never proves ancestry. This
also applies to later sweeps and imported readiness state. Run IDs, attempts,
artifact provenance and checksum checks remain mandatory.

Recovery is scheduled every five minutes to revisit admission, discover newly
created or rebuilt candidates, dispatch missing lanes, and reconcile candidate
statuses even when events are missed. GitHub can delay scheduled workflows; this
is not a five-minute latency guarantee. Queue workflow completions use a separate
concurrency group per candidate SHA for obsolete-run cleanup, so repeated lane
completions cannot replace a pending admission or recovery sweep. The controller
groups up to eight workflows per candidate in a batch. It validates the
candidate, base and queue policy before reserving those workflows, writes at
most four reservations at once and waits for all writes to settle. It validates
again before each wave of up to four dispatches. A replacement detected at that boundary stops the batch and all
later batches for that candidate. Each subsequent batch reads a fresh snapshot.

The following retry limits apply to workflow registration only. A confirmed
hosted runner disconnect has a separate [job retry](#hosted-runner-recovery)
after registration. The registration controller waits at least 120
seconds for run registration before retrying a missing run, with a maximum of
three dispatch attempts. Receipts alone cannot satisfy CI. Scheduled recovery
may replace a registered first bot dispatch once if the exact candidate still
contains the current base and either condition holds.

- The dispatch guard confirmed a stale base. An Actions rerun would retain the stale inputs.
- The run has been queued for at least 15 minutes with zero jobs. Recovery
  checks again immediately before dispatch. A job waiting for a runner counts
  as work and prevents replacement.

See [CI recovery](ci.md) for the reservation and revalidation rules.
Other failures and cancellations need investigation. Exhausted registration retries require
operator investigation rather than an unbounded dispatch loop.

Successful enqueue also records `queue-admission-attempt` on the PR head,
consuming the workflow-attempt fingerprint bound to the successful PR status.
Admission compares current evidence with that verified fingerprint, so a running
or failed retry cannot reuse an older green. After a `failed_checks` removal, the controller
rechecks the PR head, CI, approvals, holds and enforcement. Manual removals
never qualify. The first retry waits 15 minutes from removal. Only failures
confined to job setup, checkout or recognized Python, uv, Go and viewer asset
setup steps get second and third retries, after 30 and 60 minutes from the respective
removals. Image pulls inside composite actions cannot qualify independently.
The controller uses failed job and step names on the removed candidate's dispatched workflows.
It never downloads logs or executes candidate code. Generic test failures
(including possible flakes), mixed failures and missing job evidence get at
most one retry. Recognized lint, formatting, type check and compilation failures
stop without a retry. When only provisioning steps fail, those steps take
precedence over the job name, even for a lint or formatting job.

Two other PRs on the same branch with the same failed workflow, job and step
in runs created within the past hour pause retries. A pending admission diagnostic
from the Actions bot lets sweeps skip candidate and peer classification for 15
minutes for that removal and CI fingerprint. The next sweep after expiry checks
fresh evidence. An outage on the last attempt defers the stop comment until a
healthy check, without extending the retry budget.
Each failed step has its own set of affected PRs. A failed job with no steps
matches only the same job and workflow with no steps and gets at most one retry.
The controller samples up to six failed runs and six failed jobs on the candidate.
Larger sets cannot qualify for extra retries. Unless the sample identifies a
deterministic failure, they get one retry after any outage pause.

Only completed runs with conclusions `failure`, `timed_out`, `startup_failure`
or `action_required` qualify for a peer job lookup. The controller lists recent
runs once per workflow per decision, probes up to six such peer runs and pauses
if more evidence is needed. Reaching this probe limit can also defer a stop
comment for an exhausted PR until a later sweep has enough evidence, even
without a confirmed outage. This grants no extra retries. The controller
rereads the evidence before reserving a retry.

A stop records a pending `merge-queue-admission` diagnostic on the PR head
before attempting one comment with job links. Check the Actions run if the
comment could not be posted. This receipt is never evidence of passing CI.

Each retry reserves `queue-admission-retry` before enqueue. The next attempt
normally requires a subsequent bot acknowledgement. If a queue change races
with enqueue, the controller can release the reservation after confirming its
own compensating dequeue is still the latest queue event. Manual removals
do not qualify. A lost enqueue response
cannot reset the budget. Once stopped, investigate and rerun PR CI to obtain
a new verified workflow fingerprint. Restamping success does not reset the
budget. This is separate from rerunning a failed workflow on a queued candidate.

For an eligible PR blocked by failed admission CI, recovery can rerun PR Gate's
membership-lookup infrastructure failure after 15 minutes. It considers only the
authoritative matching run, ordered by current attempt time rather than original
creation time, retries attempt 1 once, and reserves at most two distinct reruns
per PR head. Authority is rechecked before each write; historical failures are
never retried as a fallback. Failures in issue-admission rules or other steps are not
retryable. Scheduled CI reconciliation must verify success before queue entry;
recovery does not grant approval or bypass checks.

The isolated full-CI test merged [PR #15620](https://github.com/kubeflow/pipelines/pull/15620)
and [PR #15621](https://github.com/kubeflow/pipelines/pull/15621) through the native
queue without changing either PR head. Both candidates passed all 32 workflows
and real DCO; merge SHAs matched tested candidate SHAs. The earlier isolated test
also exercised revoked approval, hold, consumed-attempt rejection, and queue rebuild
after candidate failure. Temporary rules and branches were removed. See
[CI fixes #15619](https://github.com/kubeflow/pipelines/pull/15619) for retry evidence
and quota/runtime measurements. Explicit controller wakeups and temporary branch
aliases mean production event routing and scheduled recovery still need a cutover
smoke test; isolated success does not establish every lifecycle case below.

### Hosted runner recovery

Scheduled recovery can rerun one interrupted job per live candidate SHA.
It checks the latest required workflows and accepts only a single failed
first attempt dispatched by the controller. The allowlist covers backend,
SDK, API server, native migration, frontend integration (`e2e-test-frontend.yml`)
and pipeline tests. The frontend integration, native migration and SDK matrices
use GitHub's default fail-fast behavior. A cancelled sibling disqualifies the
run from recovery, even if a runner disconnect caused the cancellation.

The interrupted job must have an unfinished step, no failed step and the
exact hosted-runner disconnect annotation. Both the scheduled CI checks
caller and the dedicated recovery workflow grant their queue writers
`checks: read` for that annotation.
Test failures, ordinary timeouts, cancellations and manual dispatches need
investigation. No candidate code or logs run in the controller.

Recovery requires the dispatch API budget and rechecks the queue, refs, policy
and latest attempt around a `ci-queue-runner-recovery` reservation. An ambiguous
response consumes the reservation. A rerun still needs the ordinary CI verdict.

The writer has 15 minutes (three nominal sweep intervals) to request the retry.
The clock starts at the last job completion in the first attempt, since a long
matrix sibling can prevent an earlier retry. All completion timestamps must
be valid. The writer checks the deadline again after reserving the retry.

Both scheduled and event-driven publishers keep a single interrupted first
attempt pending for the initial 16 minutes from that same completion. This
covers the retry window and one minute for the reservation to become visible.
Publishers check the job signature without reading annotations, so an
interruption lacking the required annotation may also wait, but cannot retry.

The reservation records the interrupted job ID and the scheduled writer's
workflow run ID and attempt number. After the initial window, both publishers
look for that bot reservation on the exact candidate SHA. They defer the old
failure while the recorded writer attempt is active, even if the retry request
takes longer than one minute. A later rerun of the writer cannot extend the
hold. An inconclusive reservation or writer read leaves the gate pending for
the next sweep. A completed writer with no retry releases the hold.

The publisher reads the candidate workflow run directly after checking the
writer. A live or successful retry awaits full verification. A failed retry
is terminal, even if the writer is still running. If queue positions are
unsettled and the direct run lookup fails, the publisher revokes any prior
success before reporting the error.

GitHub may remove the entry before a scheduled sweep sees it. The existing
post-removal admission policy handles that case separately.

## Prepared Tide change

[merge-queue-tide.patch](merge-queue-tide.patch) targets
`GoogleCloudPlatform/oss-test-infra` revision
`b4a9e3965407f6da8974cdd4875a689dd224bd74`, `prow/oss/config.yaml`.
It is a review artifact, not applied deployment configuration. It:

- Excludes Pipelines `master` and `main` from its explicit normal-PR Tide query.
- Removes its development-branch Dependabot direct-merge query.
- Excludes Pipelines from the overlapping Kubeflow organization query.
- Preserves Pipelines release-branch merging through the explicit query and
  preserves other repositories' policies. Prow review plugins stay enabled.

Regenerate against a fresh external checkout before proposing deployment:

```bash
python3 .github/resources/scripts/prepare_tide_merge_queue.py \
  /path/to/oss-test-infra/prow/oss/config.yaml --patch /tmp/merge-queue-tide.patch
```

The script only writes the specified patch file. It refuses malformed query
scopes, checks all overlapping queries, and preserves unrelated configuration.
Review the patch in an external infrastructure PR; run that repository's Prow
configuration validation there. Its tests compare normal/bot, approval/hold,
branch, and repository combinations and check that no development merge route
survives. An infrastructure PR must not deploy ahead of the coordinated cutover.

## Activation artifacts and sequence

Prerequisites: merge [#15619](https://github.com/kubeflow/pipelines/pull/15619),
observe default-branch CI and scheduled recovery, and obtain passing strict Prow
configuration validation and review on
[oss-test-infra #2792](https://github.com/GoogleCloudPlatform/oss-test-infra/pull/2792).
Keep both PRs that change merging responsibility held until a staffed cutover.
Before cutover, read the live default branch via `GET /repos/kubeflow/pipelines`
and require it to be `master` or `main`. Use that exact returned name for all
branch-specific API paths below, never an assumed name. Re-read all effective
rules, required-check App bindings and bypass actors. If they differ from this proposal, stop and update the
reviewed artifacts. Do not blindly replay a saved protection snapshot.

- [merge-queue-ruleset.json](merge-queue-ruleset.json) is a proposed repository
  ruleset scoped to `~DEFAULT_BRANCH`, with no bypass actors. It requires
  squash/ALLGREEN queue merging, at most five building and five merging entries,
  a 120-minute check timeout, and `ci-passed` (Actions App 15368) plus DCO (1861).
  Five concurrent candidate builds follow the CI arrival-rate analysis and the
  seven-PR integration replay, which verified the five-candidate cap and slot
  replacement. The maximum merge group is five PRs, with a minimum of one: a
  ready PR need not wait for a partner. Merge limits apply after checks pass;
  they do not combine candidate CI builds. ALLGREEN still requires every
  candidate's checks to pass. Build concurrency and merge limits are separate
  from the controller's four concurrent workflow dispatch operations. Monitor shared API
  quota and candidate latency after activation; the replay does not establish
  installation-wide hourly API headroom.
- [merge-queue-required-checks.json](merge-queue-required-checks.json) is a narrow
  PATCH payload for the current default branch’s classic `required_status_checks`
  endpoint. It changes strict freshness to false while preserving both existing check/App bindings.
  It must not replace the full branch-protection object. Preserve linear history,
  conversation resolution, push restrictions, deletion/force-push restrictions,
  organization rules, and all other settings.

Execution order (not authorized by preparing these artifacts):

1. Freeze merges into the current default branch and retain a hold on this activation PR until
   its one controlled merge. Resolve who will perform that merge using existing
   repository permissions. If no permitted path exists, stop and obtain explicit
   authorization for a reviewed bootstrap path; do not silently add a bypass.
2. Release the hold on #2792, merge it, and verify `config-updater` deployed the
   exclusions. Check all Tide queries/instances exclude Pipelines `master` and
   `main`, including bot and organization-wide queries. Prow label plugins and
   release-branch merging remain enabled.
3. Under the freeze, merge the reviewed activation PR using the agreed maintainer
   path **before requiring the queue**. Existing strict checks still apply to that
   merge. Policy without an active rule fails closed during this short interval;
   do not reopen normal merging. This avoids requiring the queue before its
   admission controller is enabled. Reverify the live policy and controller SHA.
4. Create the ruleset from `merge-queue-ruleset.json` using
   `POST /repos/kubeflow/pipelines/rulesets`. Resolve the current default branch
   again and verify its effective rules contain the enforced queue and the expected App-bound checks, with no queue
   bypass for Prow or any other actor. Record its returned ruleset ID for rollback.
   Then PATCH only
   `/repos/kubeflow/pipelines/branches/{default_branch}/protection/required_status_checks`
   with `merge-queue-required-checks.json`. Verify `strict: false`, both App
   bindings, and preservation of all unrelated protection settings.
5. Verify production events and scheduled recovery publish fresh queue-admission
   statuses and automatically enqueue two approved PRs. Check exact candidate
   workflow/image identities, DCO and `ci-passed` on queue SHAs, and a second merge
   without author rebasing. Test revoked approval/hold after admission, updated
   head, draft/retarget, failed/cancelled lane, rebuilt candidate, intentional retry,
   and the Dependabot exception. Confirm dispatch-registration grace/retry bounds
   and that rejected admission never falls back to direct merge. The live Prow
   installation must remove `lgtm` on head changes as intended.
6. Reopen normal merging only after the smoke test passes. A later rename between
   `master` and `main` needs no policy or ruleset edit: both follow the repository
   default. Drain the queue before renaming, then recheck effective protections,
   App bindings, event routing and a smoke merge. The selector does not perform
   the rename or migrate unrelated classic branch protection settings.

For rollback, freeze and drain/remove queued candidates first. Restore disabled
admission policy and strict PR base-freshness enforcement, verify fresh required
statuses, and only then restore the reviewed Tide direct-merge configuration and
remove queue enforcement. Do not turn off the queue rule while relaxed admission
is still the intended merge path.

## Local verification

```bash
PYTHONPATH=.github/resources/scripts python3 -m unittest \
  ci_merge_queue_policy_test merge_queue_admission_test \
  merge_queue_admission_workflow_test ci_merge_group_test \
  merge_queue_dispatch_test merge_queue_dispatch_workflows_test \
  prepare_tide_merge_queue_test
```

These deterministic fixtures exercise disabled and enabled policy, API failures,
queued policy revocation, branch/head identity, and external Tide scope. They do
not establish a live queue rollout or deployment of the external configuration.

## Release-2.18 opt-in

Release support is explicitly scoped to `release-2.18`; other release branches
retain their current behavior. The active policy includes the release after its
prerequisites landed. The controller accepts an explicit release alongside
`~DEFAULT_BRANCH`, preserves the live default selector across renames, and requires
an active queue rule independently for each enabled branch. Verified Dependabot PRs use the same automatic admission exception as the
default branch: passing CI is required, but `lgtm` and `approved` are not. Holds
still block admission; human-authored PRs retain both review labels.

The trusted controller and publisher run on the default branch, using the live
release tip for workflow policy and the exact queue candidate for execution.
Release image producers have explicit read-only queue companions; both the PR
producer and matching queue companion must appear in trusted workflow inventory.
Default-branch dispatch registrations for release-only workflow paths fail closed
if run there; the actual implementations execute at the release queue ref.

Activation order (Tide configuration remains unchanged):

1. Merge default-branch controller/registration support, then the release workflow
   PR. Verify every required release lane has exact-ref/SHA dispatch guards,
   automatic test selection and no image publication from queue candidates.
2. Resolve the registered release-only workflow IDs and verify dispatch uses the
   implementation on the release candidate, not the default-branch registration.
3. Apply the explicit release policy from
   [merge-queue-release-2.18-policy.json](merge-queue-release-2.18-policy.json) in a
   reviewed default-branch activation commit. Coordinate its merge with the rule
   below; the controller fails closed while an enabled branch has no rule.
4. Create [the release ruleset](merge-queue-release-2.18-ruleset.json), scoped to
   `refs/heads/release-2.18`, with five candidate builds, one-to-five merging PRs,
   ALLGREEN, squash and a 120-minute timeout. Verify effective enforcement and
   only the repository administrator role (ID 5) with `pull_request` bypass,
   including no Tide App bypass, before relaxing freshness.
5. Read the current release protection and reconcile any drift. Apply only
   [the required-checks patch](merge-queue-release-2.18-required-checks.json):
   require App-bound DCO and ci-passed and set strict freshness false. The
   ci-passed publisher verifies pre-commit on release PRs and queue candidates.
   A dispatched pre-commit job can pass on the candidate SHA while GitHub
   omits it from the queue’s check rollup, so requiring it separately stalls merging.
6. Observe a normally approved release PR automatically enter the queue, run all
   required candidate lanes including pre-commit, pass DCO and ci-passed, and merge.
   Verify scheduled recovery and a hold/revoked approval blocks merging. Tide
   can still attempt direct merges but has no App bypass in the queue rule.
   Repository administrators can explicitly bypass through a PR; this does not
   grant direct-push bypass. Other organization and branch protections still apply.

Do not enable the release rule while its dispatch prerequisites are missing.
For rollback, freeze and drain release candidates, remove the explicit release
policy entry and restore strict release freshness before removing queue
protection. Preserve main's policy and queue rule throughout.
