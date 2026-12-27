// Copyright 2026 The Kubeflow Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
// http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

'use strict';

const {publishedAttempts} = require('./ci_workflow_attempts');

const {REGISTRATION_GRACE_MS, verifyExpectedWorkflows, loadBaseInventory} = require('./ci_expected_workflows');
const {hasActiveWorkflowRuns, workflowFailures, verifyCheckRuns} = require('./ci_check_runs');
const {readRecoveryStatuses} = require('./ci_recovery_statuses');
const {recoveryPreflight, idleFailedHead} = require('./ci_recovery_preflight');
const {discoveryPolicy, queueEnabled} = require('./merge_queue_policy');
const {withConditionalRequests} = require('./github_conditional_requests');

function isRateLimitError(error) {
  const headers = error?.response?.headers || {};
  const remaining = String(headers['x-ratelimit-remaining'] ?? '');
  const retryAfter = String(headers['retry-after'] ?? '');
  return error?.status === 429 ||
    (error?.status === 403 &&
      (remaining === '0' || retryAfter !== '' ||
        /(?:secondary |API )rate limit/i.test(error.message || '')));
}

async function retryRateLimited(operation, {core, onRateLimit, maxAttempts = 3,
  now = Date.now, sleep = delay => new Promise(resolve => setTimeout(resolve, delay))} = {}) {
  let lastError;
  for (let attempt = 1; attempt <= maxAttempts; attempt++) {
    try {
      return await operation();
    } catch (error) {
      lastError = error;
      if (!isRateLimitError(error)) throw error;
      onRateLimit?.(error);
      if (attempt === maxAttempts) throw error;
      const headers = error?.response?.headers || {};
      const retryAfter = Number(headers['retry-after']) * 1000;
      const reset = Number(headers['x-ratelimit-reset']) * 1000;
      const delay = Math.max(
        Number.isFinite(retryAfter) && retryAfter > 0 ? retryAfter : 0,
        Number.isFinite(reset) && reset > now() ? reset - now() : 0,
        1000,
      );
      core?.warning(`GitHub API quota exhausted; retrying in ${Math.ceil(delay / 1000)} seconds.`);
      await sleep(Math.min(delay, 600000));
    }
  }
  throw lastError;
}

async function settleAll(promises) {
  // Keep the request-accounting scope alive until sibling reads and their
  // pagination finish, even after a rejection. Preserve Promise.all's first
  // observed rejection rather than selecting an error by input position.
  let failed = false;
  let firstError;
  const results = await Promise.all(promises.map(async promise => {
    try {
      return await promise;
    } catch (error) {
      if (!failed) {
        failed = true;
        firstError = error;
      }
    }
  }));
  if (failed) throw firstError;
  return results;
}

function isDevelopmentBranch(ref) {
  return ref === 'master' || ref === 'main';
}

function blocked(pr) {
  // Tide's human-PR queries still rely on this explicit merge hold.
  return pr.labels.some(label => label.name === 'needs-ok-to-test');
}

function snapshot(pr) {
  return JSON.stringify([pr.number, pr.state, pr.head.sha, pr.base.ref, pr.base.sha, blocked(pr)]);
}

async function readPR(github, context, number) {
  return (await github.rest.pulls.get({...context.repo, pull_number: number})).data;
}

async function currentStatus(github, context, head) {
  // Combined-status responses are paginated independently of commit history.
  for await (const response of github.paginate.iterator(github.rest.repos.getCombinedStatusForRef, {
    ...context.repo, ref: head, per_page: 100,
  })) {
    const statuses = response.data.statuses || response.data;
    const status = statuses.find(item => item.context === 'ci-passed');
    if (status) return status;
  }
  return null;
}

async function baseRevision(github, context, pr, queueAdmission = false) {
  // ONE validated base revision for policy loading, execution freshness,
  // publication, and the post-publication check. GitHub freezes pr.base.sha at
  // the PR's last sync, so any use of the frozen sha leaves a stale green
  // untouched as the base advances. Key every use off the LIVE base branch tip
  // instead, so an advance revokes the green and forces fresh CI against the
  // new base. Release branches keep their frozen base.sha behavior until queue admission
  // is explicitly enabled; queued releases also load policy from the live tip.
  let sha = pr.base.sha;
  if (isDevelopmentBranch(pr.base.ref) || queueAdmission) {
    const {data} = await github.rest.git.getRef({
      ...context.repo, ref: `heads/${pr.base.ref}`,
    });
    sha = data.object.sha;
  }
  return sha;
}

function basePolicyStamp(baseRef, baseSha) {
  // Bind green evidence to the exact checked-in workflow policy. The base
  // revision is resolved ONCE per cycle and threaded through every site, so
  // this helper must never re-resolve the live tip (re-resolving can stamp a
  // green with a base whose evidence was validated against another revision).
  return require('node:crypto').createHash('sha256')
    .update(JSON.stringify([baseRef, baseSha])).digest('hex');
}

function successDescription(pr, baseSha, queueAdmission = false) {
  // Legacy statuses and statuses from another base must be reconsidered by
  // recovery. baseSha is the single validated revision resolved by the caller.
  const stamp = basePolicyStamp(pr.base.ref, baseSha);
  return `${queueAdmission ? `Queue admission ${pr.base.ref} CI passed` : 'Expected CI and all checks passed'}; base policy ${stamp}.`;
}

async function recoveryCandidates({github, context, root = process.env.GITHUB_WORKSPACE, now = Date.now()}) {
  const prs = await github.paginate(github.rest.pulls.list, {
    ...context.repo, state: 'open', per_page: 100,
  });
  const unblockedPRs = prs.filter(pr => !blocked(pr));
  const heads = unblockedPRs.map(pr => pr.head.sha);
  const narrow = context.eventName === 'schedule' && context.payload?.schedule === '22,37,52 * * * *';
  const options = {github, ...context.repo, heads};
  let statuses;
  if (narrow) {
    try {
      statuses = await readRecoveryStatuses({...options, includeActivity: true});
    } catch (_) {
      // An unavailable check summary must not prevent ordinary status discovery.
    }
  }
  statuses ??= await readRecoveryStatuses(options);
  const candidates = [];
  const discovery = discoveryPolicy({github, context, root});
  const remainsBlocked = recoveryPreflight({github, context, root});
  for (const pr of unblockedPRs) {
    // Revisit green heads when their trusted base policy changes, including
    // statuses published before base-policy stamps were introduced.
    const status = statuses.get(pr.head.sha);
    let queueAdmission;
    try {
      queueAdmission = await queueEnabled({github, context, branch: pr.base.ref, root, discovery});
    } catch (_) {
      // Reconciliation invalidates green and fails closed when enforcement is
      // missing or unreadable; discovery must not strand a prior queue green.
      candidates.push({number: pr.number, head: pr.head.sha});
      continue;
    }
    if (status?.state === 'success' &&
        status.description === successDescription(pr, await baseRevision(github, context, pr, queueAdmission), queueAdmission) &&
        (!queueAdmission || publishedAttempts(status, `${context.repo.owner}/${context.repo.repo}`))) continue;
    // Narrow slots can defer an unchanged PR with an old failure and only
    // terminal checks. A base advance or missed completion can make that
    // failure obsolete; the hourly full slot always runs the ordinary preflight.
    const deferIdle = narrow && idleFailedHead(pr, status, now);
    if (await remainsBlocked(pr, status, queueAdmission, deferIdle)) continue;
    candidates.push({number: pr.number, head: pr.head.sha});
  }
  if (candidates.length > 256) throw new Error('Recovery exceeds matrix limit; inspect CI Check.');
  return candidates;
}

async function revokeStaleGreens({github, context, tip, root = process.env.GITHUB_WORKSPACE}) {
  // Push-triggered revocation narrows the stale-green merge window (#14762): the
  // moment a development branch advances, a ci-passed success stamped against
  // any prior base revision is revoked instead of waiting for the next scheduled sweep.
  // Freshness reuses the same determination as recovery: a green is fresh only
  // when its description still carries the stamp for the live base tip. This
  // writes only the commit status; the sweep reconciles the informational label
  // with its broader permissions.
  if (!/^[0-9a-f]{40}$/.test(tip || '')) {
    throw new Error('Stale revocation requires a full base commit SHA');
  }
  const branch = context.ref?.replace(/^refs\/heads\//, '');
  if (context.eventName !== 'push' || context.ref !== `refs/heads/${branch}` ||
      !isDevelopmentBranch(branch)) {
    throw new Error('Stale revocation requires a push to master or main');
  }
  // Queue candidates own base freshness only after the queue is enforced.
  if (await queueEnabled({github, context, branch, root})) return 0;
  // Only the most recent push may revoke. Push jobs can execute out of order:
  // the branch may advance B then C, CI Check publish a success stamped for C, and
  // a delayed B job would otherwise treat that valid C green as stale and
  // overwrite it with failure. Resolve the LIVE branch tip and bail out when it
  // has already moved past this push's tip; the newer job (or the sweep) owns
  // revocation for the advanced base.
  const {data: ref} = await github.rest.git.getRef({
    ...context.repo, ref: `heads/${branch}`,
  });
  if (ref.object.sha !== tip) return 0;
  const prs = await github.paginate(github.rest.pulls.list, {
    ...context.repo, state: 'open', base: branch, per_page: 100,
  });
  const unblocked = prs.filter(pr => !blocked(pr));
  const statuses = await readRecoveryStatuses({github, ...context.repo,
    heads: unblocked.map(pr => pr.head.sha)});
  let revoked = 0;
  for (const pr of unblocked) {
    const candidate = statuses.get(pr.head.sha);
    if (candidate?.state !== 'success' || candidate.description === successDescription(pr, tip)) continue;
    // Discovery never authorizes a write: a concurrent reconciler may already
    // have replaced this stale green with a fresh success or a negative result.
    const status = await currentStatus(github, context, pr.head.sha);
    if (status?.state !== 'success' || status.description === successDescription(pr, tip)) continue;
    // Revalidate AFTER reading the status: the combined-status lookup can
    // paginate, and the branch may advance mid-read publishing a fresher success.
    const {data: liveRef} = await github.rest.git.getRef({...context.repo, ref: `heads/${branch}`});
    if (liveRef.object.sha !== tip) return revoked;
    await github.rest.repos.createCommitStatus({
      ...context.repo, sha: pr.head.sha, context: 'ci-passed', state: 'failure',
      description: `Base advanced; re-test against new ${branch}.`,
      target_url: `https://github.com/${context.repo.owner}/${context.repo.repo}/actions/runs/${context.runId}`,
    });
    revoked++;
  }
  return revoked;
}

async function resolve(github, context, recovery, {allowListedWorkflowPR = false} = {}) {
  if (context.eventName === 'schedule') {
    if (!Number.isSafeInteger(recovery?.number) || recovery.number <= 0 || !recovery.head) {
      throw new Error('Scheduled recovery requires a PR number and head SHA');
    }
    const pr = await readPR(github, context, recovery.number);
    return pr.state === 'open' && pr.head.sha === recovery.head ? pr : null;
  }
  if (context.eventName === 'pull_request_target') {
    const eventPR = context.payload.pull_request;
    const pr = await readPR(github, context, eventPR.number);
    // Old events must never publish onto a newer head.
    return pr.head.sha === eventPR.head.sha ? pr : null;
  }
  const run = context.payload.workflow_run;
  if (run?.event !== 'pull_request' || !run.head_repository?.owner?.login || !run.head_branch) {
    return null;
  }
  const pulls = await github.paginate(github.rest.pulls.list, {
    ...context.repo, state: 'open',
    head: `${run.head_repository.owner.login}:${run.head_branch}`, per_page: 100,
  });
  const matches = pulls.filter(pr => pr.head.sha === run.head_sha &&
    pr.head.repo?.full_name === run.head_repository.full_name);
  if (matches.length === 0) return null;
  if (matches.length !== 1) throw new Error('Workflow head must identify exactly one open PR');
  if (allowListedWorkflowPR) return matches[0];
  const pr = await readPR(github, context, matches[0].number);
  return pr.head.sha === run.head_sha &&
    pr.head.repo?.full_name === run.head_repository.full_name ? pr : null;
}

async function publish(github, context, pr, state, description, {
  provisional = false, expectedState = null, expectedId = null, updateLabels = true,
  requireStatus = false, attemptFingerprint = null,
} = {}) {
  let current;
  try {
    current = await currentStatus(github, context, pr.head.sha);
  } catch (error) {
    // A failed read must not prevent invalidating a previously green head.
    if (state === 'success' || expectedId !== null || requireStatus) throw error;
  }
  // Explicit merged recovery must not overwrite a status changed by another
  // writer after verification. Ordinary reconciliation keeps its existing rules.
  if ((expectedState !== null && current?.state !== expectedState) ||
      (expectedId !== null && current?.id !== expectedId)) return;
  let written;
  // Revoke green immediately without creating two statuses for every event
  // on an unchanged pending/failing head. Authoritative evidence may still
  // move an earlier failure to pending when its rerun starts.
  const preserve = provisional && current && current.state !== 'success';
  const boundedDescription = description.slice(0, 140);
  const targetUrl = `https://github.com/${context.repo.owner}/${context.repo.repo}/actions/runs/${context.runId}` +
    (state === 'success' && attemptFingerprint ? `#queue-attempts=${attemptFingerprint}` : '');
  if (!preserve && (current?.state !== state || current.description !== boundedDescription ||
      (attemptFingerprint && publishedAttempts(current, `${context.repo.owner}/${context.repo.repo}`) !== attemptFingerprint))) {
    written = (await github.rest.repos.createCommitStatus({
      ...context.repo, sha: pr.head.sha, context: 'ci-passed', state,
      description: boundedDescription,
      target_url: targetUrl,
    })).data;
  }
  if (!updateLabels) return written;
  const labels = Array.isArray(pr.labels) ? pr.labels : null;
  const present = labels === null ? null : labels.some(label => label.name === 'ci-passed');
  const desired = state === 'success';
  if (present === desired) return written;
  try {
    if (desired) {
      await github.rest.issues.addLabels({...context.repo, issue_number: pr.number, labels: ['ci-passed']});
    } else {
      try {
        await github.rest.issues.removeLabel({...context.repo, issue_number: pr.number, name: 'ci-passed'});
      } catch (error) {
        if (error.status !== 404) throw error;
      }
    }
  } catch (error) {
    // A write may reach GitHub even when the response fails. Rollback must
    // treat label state as unknown instead of trusting the pre-write snapshot.
    delete pr.labels;
    throw error;
  }
  // Track our own writes so post-publication rollback removes a label added
  // after this snapshot. Each reconciliation still begins with a fresh PR read.
  pr.labels = (labels || []).filter(label => label.name !== 'ci-passed');
  if (desired) pr.labels.push({name: 'ci-passed'});
  return written;
}

async function freshAfter(github, context, pr) {
  // Read durable history for every workflow assessment. A queued edited event may
  // be replaced by another event; a label or rerun must not erase retargeting.
  const events = await github.paginate(github.rest.issues.listEventsForTimeline, {
    ...context.repo, issue_number: pr.number, per_page: 100,
  });
  let cutoff = null;
  for (const event of events) {
    if (['base_ref_changed', 'automatic_base_change_succeeded'].includes(event.event)) {
      if (!Number.isFinite(Date.parse(event.created_at))) throw new Error('Base change has no timestamp');
      if (!cutoff || Date.parse(event.created_at) > Date.parse(cutoff)) cutoff = event.created_at;
    }
  }
  return cutoff;
}

async function evidence(github, context, pr, root, registration) {
  const queuedAdmission = await queueEnabled({github, context, branch: pr.base.ref, root});
  const baseSha = await baseRevision(github, context, pr, queuedAdmission);
  // Unqueued release branches retain their existing freshness behavior.
  // Enabled queues load live branch policy but validate base freshness on
  // the combined candidate instead;
  // admission still checks current-head CI, trusted policy, and retarget history.
  const liveBase = isDevelopmentBranch(pr.base.ref) && !queuedAdmission;
  const result = await workflowEvidence(github, context, pr, root, {
    baseSha, liveBase, bindAttempts: queuedAdmission, registration,
  });
  return {...result, queueAdmission: queuedAdmission};
}

function mergedWorkflowEvidence(github, context, boundPR, root) {
  // The landed parent is immutable. A subsequent queue rollout or branch
  // advance has no bearing on the policy that applied to this merged change.
  return workflowEvidence(github, context, boundPR, root, {
    baseSha: boundPR.base.sha, liveBase: false, bindAttempts: true,
  });
}

async function registrationStart(github, context, pr, cutoff) {
  // The earliest publication on this SHA starts the registration grace.
  // Labels, retries, and changing explanations cannot restart that clock.
  const statuses = await github.paginate(github.rest.repos.listCommitStatusesForRef, {
    ...context.repo, ref: pr.head.sha, per_page: 100,
  });
  const times = statuses.filter(status => status.context === 'ci-passed').map(status => {
    const time = Date.parse(status.created_at);
    if (!Number.isFinite(time)) throw new Error('CI status has no registration timestamp');
    return time;
  });
  return times.length ? Math.max(Math.min(...times), cutoff ? Date.parse(cutoff) : 0) : null;
}

// Share reads within one assessment only. After publication, read fresh
// evidence so a retarget or a new attempt can invalidate the result.
function registrationWindow(github, context, pr) {
  const maxClockSkewMs = 60_000;
  let timeline;
  let history;
  const cutoff = () => timeline ??= freshAfter(github, context, pr);
  const start = () => history ??= cutoff().then(value => registrationStart(github, context, pr, value));
  async function open(startedAt) {
    if (startedAt == null) {
      const first = await start();
      return first === null || Date.now() - first < REGISTRATION_GRACE_MS;
    }
    // null distinguishes invalid timestamps from expired windows.
    const time = typeof startedAt === 'string' ? Date.parse(startedAt) : NaN;
    // A label or approval can start a new check long after the SHA arrived.
    const retarget = await cutoff();
    const now = Date.now();
    if (!Number.isFinite(time) || time > now + maxClockSkewMs) return null;
    return now - Math.max(Math.min(time, now), retarget ? Date.parse(retarget) : 0) < REGISTRATION_GRACE_MS;
  }
  return {cutoff, start, open};
}

async function workflowEvidence(github, context, pr, root, {baseSha, liveBase, bindAttempts,
  registration = registrationWindow(github, context, pr)}) {
  const [inventory, cutoff] = await settleAll([
    loadBaseInventory({github, ...context.repo, pullRequest: pr, baseSha, root, cacheRunId: context.runId}),
    registration.cutoff(),
  ]);
  const args = {github, ...context.repo, pullRequest: pr, baseSha, liveBase, ...inventory, freshAfter: cutoff, bindAttempts};
  let result = await verifyExpectedWorkflows(args);
  if (result.missing.length) {
    const start = await registration.start();
    if (start !== null) {
      result = await verifyExpectedWorkflows({...args, registrationStartedAt: new Date(start).toISOString()});
    }
  }
  return {...result, baseSha};
}

async function readStartingWorkflow({github, context}) {
  const eventRun = context.payload.workflow_run;
  if (!Number.isSafeInteger(eventRun.id) || eventRun.id <= 0 ||
      !Number.isSafeInteger(eventRun.run_attempt) || eventRun.run_attempt <= 0) {
    throw new Error('Starting workflow has invalid run identity; inspect CI Check and retry.');
  }
  const {data: run} = await github.rest.actions.getWorkflowRun({
    ...context.repo, run_id: eventRun.id,
  });
  return run;
}

function validateStartingWorkflow(run, context, pr) {
  const eventRun = context.payload.workflow_run;
  if (run.id !== eventRun.id || run.event !== 'pull_request' ||
      run.repository?.full_name !== `${context.repo.owner}/${context.repo.repo}` ||
      run.head_sha !== pr.head.sha || run.head_branch !== pr.head.ref ||
      run.head_repository?.full_name !== pr.head.repo.full_name ||
      !Number.isSafeInteger(run.run_attempt) || run.run_attempt < eventRun.run_attempt) {
    throw new Error('Starting workflow identity changed or is incomplete; inspect CI Check and retry.');
  }
  // A delayed event can replace another run's invalidation in the writer queue.
  // A completed triggering run therefore still needs head-wide verification.
  if (run.status === 'completed') return false;
  if (!['queued', 'requested', 'waiting', 'pending', 'in_progress'].includes(run.status) ||
      run.conclusion != null) {
    throw new Error('Starting workflow has invalid state; inspect CI Check and retry.');
  }
  return true;
}

function successfulCompletion(context) {
  return context.eventName === 'workflow_run' && context.payload.action === 'completed' &&
    context.payload.workflow_run?.conclusion === 'success';
}

function failedCompletion(context) {
  return context.eventName === 'workflow_run' && context.payload.action === 'completed' &&
    ['failure', 'cancelled', 'timed_out', 'action_required', 'stale', 'startup_failure']
      .includes(context.payload.workflow_run?.conclusion);
}

async function prepare({github, context, core, recovery, root = process.env.GITHUB_WORKSPACE, sleep}) {
  const starting = context.eventName === 'workflow_run' &&
    ['requested', 'in_progress'].includes(context.payload.action);
  let pr;
  let rateLimitObserved = false;
  try {
    pr = await retryRateLimited(
      () => resolve(github, context, recovery, {allowListedWorkflowPR: starting}),
      {core, sleep, onRateLimit: () => { rateLimitObserved = true; }},
    );
  } catch (error) {
    if (rateLimitObserved) {
      const eventPR = context.payload.pull_request;
      const runPR = context.payload.workflow_run?.pull_requests?.find(
        candidate => candidate.head?.sha === context.payload.workflow_run?.head_sha,
      );
      const number = eventPR?.number || recovery?.number || runPR?.number;
      const head = eventPR?.head?.sha || context.payload.workflow_run?.head_sha || recovery?.head;
      if (number && head) {
        core.warning('PR resolution remained unavailable after rate-limit retries; handing off to finalization.');
        core.setOutput('pr_number', String(number));
        core.setOutput('head_sha', head);
        core.setOutput('snapshot', eventPR ? snapshot(eventPR) : '');
        core.setOutput('resolution_deferred', 'true');
      }
      throw error;
    }
    const sha = context.payload.pull_request?.head.sha || context.payload.workflow_run?.head_sha || recovery?.head;
    if (sha && context.payload.pull_request?.merged !== true) await github.rest.repos.createCommitStatus({
      ...context.repo, sha, context: 'ci-passed', state: 'failure',
      description: 'Cannot identify the PR for this head; inspect CI Check and retry.',
    });
    throw error;
  }
  if (!pr) return;
  // A merged PR must keep its published status; never publish pending over it.
  // Return before emitting the identity outputs so the always() finalize step
  // is skipped (it bails when number/head are unset) and cannot republish a
  // failure over the merged head.
  if (pr.merged) return;
  if (starting) {
    const matchesEventHead = candidate =>
      candidate.head.sha === context.payload.workflow_run.head_sha &&
      candidate.head.repo?.full_name === context.payload.workflow_run.head_repository.full_name;
    try {
      const run = await readStartingWorkflow({github, context});
      const active = validateStartingWorkflow(run, context, pr);
      if (active && pr.state === 'open' && Array.isArray(pr.labels) &&
          !pr.labels.some(label => label.name === 'ci-passed')) {
        // The list snapshot can authorize only this read-only no-op. Keep the
        // live run lookup: a delayed start may displace its completion event.
        try {
          if ((await currentStatus(github, context, pr.head.sha))?.state === 'pending') return;
        } catch (_) { /* An optional probe failure falls back to normal publication. */ }
      }
      const fresh = await readPR(github, context, pr.number);
      if (fresh.merged || !matchesEventHead(fresh)) return;
      pr = fresh;
      // Never let the list snapshot authorize a write or full validation.
      // Rebind the same live run response to the authoritative PR snapshot.
      if (validateStartingWorkflow(run, context, pr)) {
        await publish(github, context, pr, 'pending', 'CI workflow is running; awaiting completion.', {provisional: true});
        return;
      }
    } catch (error) {
      // Preserve a merge/head change that completed while the lookup failed.
      try {
        const fresh = await readPR(github, context, pr.number);
        if (fresh.merged || !matchesEventHead(fresh)) return;
        pr = fresh;
      } catch (_) {
        // Unreadable evidence must still revoke any earlier success.
      }
      await publish(github, context, pr, 'failure',
        'Cannot verify starting workflow; inspect CI Check and retry.');
      throw error;
    }
  }
  let activeCompletion = false;
  let statusProbeError;
  if (successfulCompletion(context) && pr.state === 'open' && !blocked(pr)) {
    try {
      activeCompletion = await hasActiveWorkflowRuns({github, ...context.repo, sha: pr.head.sha});
    } catch (error) {
      // A failed probe must fall through to full validation, never another shortcut.
      core.info(`Cannot coalesce CI completion: ${error.message}`);
    }
    if (activeCompletion && Array.isArray(pr.labels) &&
        !pr.labels.some(label => label.name === 'ci-passed')) {
      try {
        // Read after the live run scan. This no-write path preserves concurrent
        // failures and cannot publish green. Omit identity outputs so always()
        // finalization also does nothing. A delayed final event still scans runs.
        if ((await currentStatus(github, context, pr.head.sha))?.state === 'pending') return;
      } catch (error) {
        statusProbeError = error;
      }
    }
  }
  // Set the identity before publication or further evidence retrieval so the always() step
  // can fail closed if inventory loading or evidence retrieval fails.
  core.setOutput('pr_number', String(pr.number));
  core.setOutput('head_sha', pr.head.sha);
  core.setOutput('snapshot', snapshot(pr));
  if (statusProbeError) throw statusProbeError;
  await publish(github, context, pr, 'pending', 'CI evidence is being revalidated.',
    {provisional: true, requireStatus: successfulCompletion(context) || failedCompletion(context)});
  if (pr.state !== 'open' || blocked(pr)) return;
  if (context.eventName === 'schedule' || failedCompletion(context)) {
    // Only current, validated attempts establish failure; a delayed event alone
    // cannot. Missing or unreadable failure evidence falls back to full checks.
    let reasons = [];
    try {
      reasons = await workflowFailures({github, ...context.repo, sha: pr.head.sha});
    } catch (error) {
      core.info(`Cannot probe current workflow failures: ${error.message}`);
    }
    if (reasons.length) {
      core.setOutput('ready', 'false');
      core.setOutput('prepared_result', JSON.stringify({state: 'failure', reasons}));
      return;
    }
  }
  if (activeCompletion) {
    core.setOutput('ready', 'false');
    core.setOutput('prepared_result', JSON.stringify({state: 'pending', intermediate: true,
      reasons: ['CI workflows are still running; awaiting final completion.']}));
    return;
  }
  const result = await evidence(github, context, pr, root);
  core.info(JSON.stringify(result));
  core.setOutput('ready', String(result.passed));
  if (!result.passed) {
    core.setOutput('prepared_result', JSON.stringify({state: result.state, reasons: result.reasons}));
  }
}

async function finalize({github, context, core, number, head, before, preparationSucceeded = false, validationReady = false,
  preparedResult = '', resolutionDeferred = false,
  root = process.env.GITHUB_WORKSPACE}) {
  if (!number || !head) return;
  let original = {number: Number(number), head: {sha: head}};
  let errorReason = 'Cannot verify CI evidence; inspect CI Check and retry.';
  try {
    const pr = await readPR(github, context, Number(number));
    original = {...pr, head: {...pr.head, sha: head}};
    // Preserve the status on merge; closure without merge still invalidates below.
    if (pr.merged) return;
    let state = 'failure';
    let validatedBaseSha;
    let validatedQueueAdmission = false;
    let validatedAttempts;
    let reason = blocked(pr) ? 'PR is held by needs-ok-to-test; obtain maintainer approval.' :
      'PR changed or is closed; complete current-head CI and retry.';
    if (pr.head.sha === head && pr.state === 'open' && snapshot(pr) === before && !blocked(pr)) {
      let prepared;
      if (preparedResult !== '') {
        prepared = JSON.parse(preparedResult);
        if (validationReady || !prepared ||
            !['pending', 'failure'].includes(prepared.state) ||
            !Array.isArray(prepared.reasons) || prepared.reasons.length === 0 ||
            prepared.reasons.some(reason => typeof reason !== 'string' || !reason)) {
          throw new Error('Invalid prepared non-success result; inspect CI Check and retry.');
        }
      }
      if (prepared && Object.hasOwn(prepared, 'intermediate')) {
        if (prepared.intermediate !== true || prepared.state !== 'pending' ||
            !successfulCompletion(context)) {
          throw new Error('Invalid intermediate CI result; inspect CI Check and retry.');
        }
        // This result cannot authorize green. Preserve any published failure;
        // newly discovered external failures wait for final completion/recovery.
        // Never reuse it for ordinary policy-pending results or later events.
        await publish(github, context, pr, 'pending', prepared.reasons.join('; '),
          {provisional: true, requireStatus: true});
        return;
      }
      // A prior negative assessment can delay green, but can never authorize it.
      // A verified failure already wins over every check state. Pending results
      // still require a fresh check scan so an external failure takes precedence.
      const registration = registrationWindow(github, context, pr);
      const [workflows, checks] = await settleAll([
        prepared || evidence(github, context, pr, root, registration),
        prepared?.state === 'failure' ? null : verifyCheckRuns({github, ...context.repo, sha: pr.head.sha, registrationOpen: registration.open}),
      ]);
      validatedBaseSha = workflows.baseSha;
      validatedQueueAdmission = workflows.queueAdmission === true;
      validatedAttempts = workflows.attempts;
      core.info(JSON.stringify({workflows, checks}));
      const results = checks ? [workflows, checks] : [workflows];
      state = results.some(result => result.state === 'failure') ? 'failure' :
        results.some(result => result.state === 'pending') ? 'pending' : 'success';
      reason = results.filter(result => result.state === state)
        .flatMap(result => result.reasons).join('; ');
      // Preserve fresh failure reasons, but never turn an interrupted
      // prerequisite into pending or green if its evidence recovered meanwhile.
      if (preparationSucceeded !== true && state !== 'failure') {
        state = 'failure';
        reason = 'CI preparation did not finish; inspect CI Check and retry.';
      }
      // Preparation may establish only a negative result. If evidence became
      // green after preparation declined validation, wait for a fresh complete
      // reconciliation instead of promoting that negative snapshot.
      if (state === 'success' && validationReady !== true) {
        state = 'pending';
        reason = 'CI changed since initial assessment; awaiting check validation.';
      }
    }
    if (state === 'failure') errorReason = reason;
    const published = await publish(github, context, original, state,
      state === 'success' ? successDescription(pr, validatedBaseSha, validatedQueueAdmission) : reason,
      {attemptFingerprint: validatedQueueAdmission ? validatedAttempts : null});
    // Status/label writes are not atomic with PR or CI changes. Revalidate
    // external checks as well as workflow evidence after publishing green.
    if (state === 'success') {
      const after = await readPR(github, context, Number(number));
      // A merge during publication preserves the success that authorized it.
      if (after.merged) return;
      if (snapshot(after) !== before) {
        errorReason = 'PR changed during publication; rerun CI on the current head.';
        await publish(github, context, original, 'failure', errorReason);
      } else {
        const fresh = registrationWindow(github, context, after);
        const results = await settleAll([
          evidence(github, context, after, root, fresh),
          verifyCheckRuns({github, ...context.repo, sha: after.head.sha, registrationOpen: fresh.open}),
        ]);
        const changed = results.find(result => result.state === 'failure') ||
          results.find(result => result.state === 'pending');
        if (!changed && validatedQueueAdmission && results[0].attempts !== validatedAttempts) {
          await publish(github, context, original, 'pending', 'CI workflow attempts changed during publication.');
        }
        if (changed) {
          if (changed.state === 'failure') errorReason = changed.reasons.join('; ');
          await publish(github, context, original, changed.state, changed.reasons.join('; '));
        }
        if (!changed && published && validatedQueueAdmission && results[0].attempts === validatedAttempts) {
          return after;
        }
      }
    }
  } catch (error) {
    // A transient read failure must not flip a merged PR to failure. Re-read
    // once: if the PR merged in the meantime, preserve its status and stop.
    try {
      const merged = await readPR(github, context, Number(number));
      if (merged.merged) return;
    } catch (retryError) {
      if (resolutionDeferred) {
        core.warning(`Cannot verify PR state after deferred resolution; preserving the existing head status: ${retryError.message}`);
        throw error;
      }
      // Still unreadable; fall through and fail closed.
    }
    await publish(github, context, original, 'failure', errorReason);
    throw error;
  }
}

// Explicit recovery never changes ordinary PR reconciliation. Only trusted
// default-branch dispatches may revisit a pending aggregate after a release merge.
async function mergedRecoveryBinding(github, context, number, head) {
  const repository = `${context.repo.owner}/${context.repo.repo}`;
  if (context.eventName !== 'workflow_dispatch' ||
      context.payload.repository?.full_name !== repository ||
      context.ref !== `refs/heads/${context.payload.repository.default_branch}` ||
      !Number.isSafeInteger(Number(number)) || Number(number) <= 0 ||
      !/^[0-9a-f]{40}$/.test(head || '')) {
    throw new Error('Merged release recovery requires trusted default-branch dispatch, PR number and exact head.');
  }
  const pr = await readPR(github, context, Number(number));
  if (pr.number !== Number(number) || pr.merged !== true || pr.state !== 'closed' ||
      pr.head.sha !== head || ![1, 2].includes(pr.commits) || !pr.head.repo?.full_name ||
      pr.base.repo?.full_name !== repository || !/^release-\d+\.\d+$/.test(pr.base.ref) ||
      !/^[0-9a-f]{40}$/.test(pr.merge_commit_sha || '') || blocked(pr)) {
    throw new Error('Recovery identity is not an eligible merged release PR.');
  }
  const {data: commit} = await github.rest.repos.getCommit({
    ...context.repo, ref: pr.merge_commit_sha,
  });
  const {data: tested} = await github.rest.repos.getCommit({...context.repo, ref: head});
  if (commit.sha !== pr.merge_commit_sha || tested.sha !== head ||
      !Array.isArray(commit.parents) || commit.parents.length !== 1 ||
      !Array.isArray(tested.parents) || tested.parents.length !== pr.commits ||
      !/^[0-9a-f]{40}$/.test(commit.parents[0].sha || '') ||
      !/^[0-9a-f]{40}$/.test(commit.commit?.tree?.sha || '') ||
      commit.commit.tree.sha !== tested.commit?.tree?.sha) {
    throw new Error('Recovery requires matching tested and merged trees and a single landed parent.');
  }
  const base = commit.parents[0].sha;
  if (tested.parents[pr.commits - 1].sha !== base) {
    throw new Error('Tested head is not based on the exact landed parent.');
  }
  if (pr.commits === 2) {
    // Only a single PR change followed by merging the landed base into the PR.
    // Enumerate both commits so a rebase or an unrelated merge cannot supply the base.
    const {data: commits} = await github.rest.pulls.listCommits({
      ...context.repo, pull_number: pr.number, per_page: 3,
    });
    const change = commits[0];
    if (commits.length !== 2 || commits[1].sha !== head ||
        !/^[0-9a-f]{40}$/.test(change.sha || '') || change.sha === base ||
        change.sha !== tested.parents[0].sha || change.parents?.length !== 1 ||
        !/^[0-9a-f]{40}$/.test(change.parents[0].sha || '')) {
      throw new Error('Recovery requires a single PR change followed by a merge of the landed base.');
    }
  }
  const bound = {...pr, base: {...pr.base, sha: base}};
  const identity = JSON.stringify([bound.number, head, pr.head.repo.full_name,
    pr.base.repo.full_name, pr.base.ref, pr.merge_commit_sha, bound.base.sha, commit.commit.tree.sha]);
  return {pr: bound, identity};
}

async function resetRecoveryStatus(github, context, pr, status) {
  // A status read must succeed before every conditional write. Never trade
  // another writer's safety for availability during a GitHub API outage.
  for (let attempt = 0; attempt < 3; attempt++) {
    try {
      return await publish(github, context, pr, 'pending',
        'Merged recovery needs revalidation; rerun trusted recovery.',
        {expectedState: status.state, expectedId: status.id, updateLabels: false});
    } catch (error) {
      if (attempt === 2) throw new Error(`Recovery cleanup could not verify its status; rerun trusted recovery: ${error.message}`);
      await new Promise(resolve => setTimeout(resolve, 100 * (attempt + 1)));
    }
  }
}

async function repairInterruptedRecovery(github, context, pr, status) {
  if (!status || !['success', 'failure'].includes(status.state) ||
      !Number.isSafeInteger(status.id) || status.id <= 0) return;
  const prefix = `https://github.com/${context.repo.owner}/${context.repo.repo}/actions/runs/`;
  if (typeof status.target_url !== 'string' || !status.target_url.startsWith(prefix)) return;
  const id = status.target_url.slice(prefix.length);
  if (!/^[1-9][0-9]*$/.test(id) || !Number.isSafeInteger(Number(id))) return;
  const {data: run} = await github.rest.actions.getWorkflowRun({...context.repo, run_id: Number(id)});
  const repository = `${context.repo.owner}/${context.repo.repo}`;
  if (run.id !== Number(id) || run.path !== '.github/workflows/ci-checks.yml' ||
      run.event !== 'workflow_dispatch' || run.head_branch !== context.payload.repository.default_branch ||
      run.repository?.full_name !== repository || run.head_repository?.full_name !== repository) return;
  // Rerunning the same Actions run changes its state to in_progress. Do not
  // let that no-op turn a failed owner into a successful run and strand green.
  if (run.status !== 'completed') throw new Error('Recovery owner is still running; dispatch a fresh recovery after it finishes.');
  if (!['failure', 'cancelled', 'timed_out', 'startup_failure', 'action_required'].includes(run.conclusion)) return;
  // Cleanup precedes evidence reads and the independent poll, so even another
  // validation failure leaves a retryable, non-green aggregate.
  await resetRecoveryStatus(github, context, pr, status);
}

async function prepareMergedRecovery({github, context, core, number, head,
  root = process.env.GITHUB_WORKSPACE}) {
  const {pr, identity} = await mergedRecoveryBinding(github, context, number, head);
  const initial = await currentStatus(github, context, head);
  if (initial?.state !== 'pending') {
    await repairInterruptedRecovery(github, context, pr, initial);
    if ((await currentStatus(github, context, head))?.state !== 'pending') return;
  }
  const workflows = await mergedWorkflowEvidence(github, context, pr, root);
  core.info(JSON.stringify(workflows));
  if (!workflows.passed) throw new Error('Required merged-head workflows have not passed.');
  core.setOutput('pr_number', String(pr.number));
  core.setOutput('head_sha', head);
  core.setOutput('snapshot', JSON.stringify({identity, attempts: workflows.attempts}));
  core.setOutput('ready', 'true');
}

async function finalizeMergedRecovery({github, context, core, number, head, before,
  preparationSucceeded = false, validationReady = false, root = process.env.GITHUB_WORKSPACE}) {
  if (!number || !head || preparationSucceeded !== true || validationReady !== true) return;
  const {pr, identity} = await mergedRecoveryBinding(github, context, number, head);
  const prepared = JSON.parse(before);
  if (identity !== prepared.identity) throw new Error('Merged recovery identity changed.');
  if ((await currentStatus(github, context, head))?.state !== 'pending') return;
  const [workflows, checks] = await settleAll([
    mergedWorkflowEvidence(github, context, pr, root),
    verifyCheckRuns({github, ...context.repo, sha: head}),
  ]);
  core.info(JSON.stringify({workflows, checks}));
  if (!workflows.passed || checks.state !== 'success' || workflows.attempts !== prepared.attempts) {
    throw new Error('Required merged-head CI evidence failed or changed since preparation.');
  }
  const after = await mergedRecoveryBinding(github, context, number, head);
  if (after.identity !== prepared.identity) throw new Error('Merged recovery identity changed before publication.');
  if ((await currentStatus(github, context, head))?.state !== 'pending') return;
  const written = await publish(github, context, after.pr, 'success',
    successDescription(after.pr, workflows.baseSha), {expectedState: 'pending', updateLabels: false});
  if (!written) return;
  // Publication is not atomic with GitHub's CI state. Recheck and revoke only
  // the exact status this attempt wrote, preserving another writer's update.
  try {
    const final = await mergedRecoveryBinding(github, context, number, head);
    if (final.identity !== prepared.identity) throw new Error('Merged identity changed during publication.');
    const results = await settleAll([
      mergedWorkflowEvidence(github, context, final.pr, root),
      verifyCheckRuns({github, ...context.repo, sha: head}),
    ]);
    if (results.some(result => result.state !== 'success') || results[0].attempts !== prepared.attempts) {
      throw new Error('CI evidence changed during merged recovery publication.');
    }
  } catch (error) {
    await resetRecoveryStatus(github, context, after.pr, {state: 'success', id: written.id});
    throw error;
  }
}

// Discovery and both publisher steps repeat reads of resources that rarely
// change between them. Each read still reaches GitHub at its boundary; an
// unchanged answer is a 304 and is not charged to the hourly request limit.
const revalidating = operation => options => withConditionalRequests(options.github, () => operation(options));

module.exports = {prepareMergedRecovery, finalizeMergedRecovery, revokeStaleGreens, snapshot, resolve, freshAfter,
  isRateLimitError, retryRateLimited,
  recoveryCandidates: revalidating(recoveryCandidates), prepare: revalidating(prepare), finalize: revalidating(finalize)};
