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

const path = require('node:path');
const {recoverRunner} = require('./merge_queue_runner_recovery');
const {enabledBranches, discoveryPolicy} = require('./merge_queue_policy');
const {readQueue, inspectDispatchSnapshot, sweep} = require('./merge_queue_admission');
const {expectedWorkflows, queueRuns, matchingRuns, reconcile, candidate, readRef, obsoleteCandidate} = require('./ci_merge_group');
const {loadBaseInventory, loadLocalInventory, invalidRunMetadata} = require('./ci_expected_workflows');
const {isCompletedRun} = require('./ci_workflow_attempts');
const {withConditionalRequests} = require('./github_conditional_requests');
const QUEUE_REF = /^gh-readonly-queue\/(master|main|release-2\.18)\/pr-[1-9][0-9]*-[A-Za-z0-9-]+$/;
const SHA = /^[0-9a-f]{40}$/;
const REGISTRATION_GRACE_MS = 120000;
const STALLED_DISPATCH_MS = 15 * 60 * 1000;
const MAX_DISPATCH_ATTEMPTS = 3;
const DISPATCH_CONCURRENCY = 4;
const VALIDATION_BATCH = 2 * DISPATCH_CONCURRENCY;

// GitHub normally starts queue CI through merge_group. In our integration probes,
// admission using GITHUB_TOKEN created the candidate but did not start that CI.
// workflow_dispatch is an explicit exception to GITHUB_TOKEN event suppression;
// use it for missing candidate runs while retaining native-run deduplication.
// This workaround is specific to builtin-token admission, not a queue requirement.
// Evidence and removal considerations: docs/agents/merge-queue-activation.md.
async function dispatchGroup(options) {
  const {group, core} = options;
  const ref = QUEUE_REF.exec(group.branch || '');
  if (!ref || ref[1] !== group.baseRef || !SHA.test(group.head || '')) {
    throw new Error('Invalid queue dispatch candidate');
  }
  const counts = {validations: 0, reservations: 0, dispatches: 0};
  try {
    return await dispatchMissingWorkflows(options, counts);
  } finally {
    // Keep failed requests and early exits visible without adding API calls.
    try {
      core.info(JSON.stringify({event: 'queue_candidate_dispatch', candidate: group.head, ...counts}));
    } catch { /* Accounting must preserve the dispatch result. */ }
  }
}

// Allow for one dispatch plus an hour of five-minute recovery and quarter-hourly
// CI Check sweeps. These are planning estimates, not per-request charges.
// See docs/agents/ci-passed.md for the observed workload.
const sweepCount = 1 + 12 + 4;
const dispatchMinimum = {core: 300 * sweepCount, graphql: 100 * sweepCount};
async function hasDispatchBudget(github) {
  try {
    const {data: {resources}} = await github.rest.rateLimit.get();
    return Object.entries(dispatchMinimum).every(([name, minimum]) => {
      const budget = resources[name];
      return Number.isSafeInteger(budget?.limit) && budget.limit > 0 &&
        Number.isSafeInteger(budget.remaining) && budget.remaining <= budget.limit &&
        budget.remaining >= minimum;
    });
  } catch {
    return false;
  }
}

const bot = actor => actor?.login === 'github-actions[bot]' && actor.type === 'Bot';
const deferred = id => `Queue recovery stopped before dispatch for run ${id}.`;

// Only an explicit, trusted pre-POST failure can reopen a reserved retry.
// Keep the original receipt for identity checks and consume the final slot.
function recoveryPlan(history, run) {
  const [latest, second, first] = history;
  if (latest?.state === 'error' && bot(latest.creator) && latest.description === deferred(run.id) &&
      second?.state === 'pending' && bot(second.creator) &&
      /^Queue dispatch attempt 2; base [0-9a-f]{40}\.$/.test(second.description)) {
    return {receipt: first, attempt: 3};
  }
  return {receipt: latest, attempt: 2};
}

function firstDispatchBase(run, receipt) {
  const base = /^Queue dispatch attempt 1; base ([0-9a-f]{40})\.$/.exec(receipt?.description)?.[1];
  if (!base || receipt.state !== 'pending' || !bot(receipt.creator) ||
      typeof receipt.created_at !== 'string' || !Number.isFinite(Date.parse(receipt.created_at)) ||
      Date.parse(receipt.created_at) > Date.parse(run.created_at) ||
      run.event !== 'workflow_dispatch' || run.run_attempt !== 1 ||
      !bot(run.actor) || !bot(run.triggering_actor)) return null;
  return base;
}

// GitHub can register a dispatch without ever creating a job. A queued
// runner is already a job and must be left alone, even during a backlog.
async function hasNoJobs(github, context, run) {
  const {data} = await github.rest.actions.listJobsForWorkflowRunAttempt({
    ...context.repo, run_id: run.id, attempt_number: run.run_attempt, per_page: 1,
  });
  return data.total_count === 0 && Array.isArray(data.jobs) && data.jobs.length === 0;
}

// A generic validation failure could also mean a replaced candidate.
async function staleBaseOnly(github, context, group, run, oldBase, base) {
  if (oldBase === base || run.status !== 'completed' || run.conclusion !== 'failure') return false;

  const jobs = await github.paginate(github.rest.actions.listJobsForWorkflowRunAttempt, {
    ...context.repo, run_id: run.id, attempt_number: run.run_attempt, per_page: 100,
  });
  if (!Array.isArray(jobs) || jobs.length >= 1000 || jobs.some(job =>
    job.run_id !== run.id || job.run_attempt !== run.run_attempt || job.head_sha !== group.head ||
    job.status !== 'completed')) return false;
  const failed = jobs.filter(job => !['success', 'skipped'].includes(job.conclusion));
  if (failed.length !== 1 || failed[0].name !== 'queue-dispatch-guard / validate' ||
      failed[0].conclusion !== 'failure' || !Array.isArray(failed[0].steps)) return false;
  const steps = failed[0].steps;
  return steps.some(step => step.name === 'Validate exact queue dispatch identity' && step.conclusion === 'failure') &&
    steps.some(step => step.name === `Stale queue base ${oldBase}` && step.conclusion === 'success');
}

async function dispatchMissingWorkflows({github, context, group, core, root = process.env.GITHUB_WORKSPACE,
  loadInventory = loadBaseInventory, now = () => Date.now()}, counts) {
  const inspect = () => {
    counts.validations++;
    return inspectDispatchSnapshot({github, context, group, root});
  };
  const initial = await inspect();
  if (initial === null || initial.head !== group.head) return;
  const {base, policy} = initial;
  const inventory = await loadInventory({github, ...context.repo, root,
    pullRequest: {base: {sha: base, ref: group.baseRef,
      repo: {full_name: `${context.repo.owner}/${context.repo.repo}`}}}});
  const expected = expectedWorkflows(inventory.inventory, inventory.workflowFiles, group.baseRef);
  const runs = await queueRuns(github, context, group);
  const statuses = await github.paginate(github.rest.repos.listCommitStatusesForRef, {
    ...context.repo, ref: group.head, per_page: 100,
  });
  if (!Array.isArray(statuses) || statuses.length >= 1000) {
    throw new Error('Incomplete queue dispatch reservations');
  }
  const failures = [];
  const originalRuns = new Map();
  const deferRecovery = async original => {
    if (original?.attempt === 2) {
      await github.rest.repos.createCommitStatus({...context.repo, sha: group.head,
        context: original.statusContext, state: 'error', description: deferred(original.run.id)});
    }
  };
  const stillOriginal = async (workflow, original) => {
    const latest = matchingRuns(await queueRuns(github, context, group), context, group, workflow);
    const [run] = latest;
    if (latest.length !== 1 || run.id !== original.id || run.run_attempt !== original.run_attempt ||
        run.status !== original.status || run.conclusion !== original.conclusion) return false;
    if (original.status !== 'queued') return true;
    return run.event === original.event && run.created_at === original.created_at &&
      bot(run.actor) && bot(run.triggering_actor) && hasNoJobs(github, context, run);
  };
  let comparison;
  const planReservation = async workflow => {
    const statusContext = `ci-queue-dispatch/${path.basename(workflow)}`;
    const history = statuses.filter(status => status.context === statusContext);
    const previous = history[0];
    const registered = matchingRuns(runs, context, group, workflow);
    if (registered.length) {
      if (registered.length !== 1) return null;
      const {receipt, attempt} = recoveryPlan(history, registered[0]);
      const run = registered[0];
      const oldBase = firstDispatchBase(run, receipt);
      if (!oldBase) return null;
      if (run.status === 'queued') {
        if (context.eventName !== 'schedule' || run.conclusion !== null ||
            now() - Date.parse(run.created_at) < STALLED_DISPATCH_MS) return null;
      } else if (!await staleBaseOnly(github, context, group, run, oldBase, base)) return null;
      // All lanes share the same immutable pair. A rebuild or divergent base
      // needs a new candidate, never a replay of the old one.
      comparison ??= github.rest.repos.compareCommitsWithBasehead({
        ...context.repo, basehead: `${base}...${group.head}`, per_page: 1,
      });
      const {data} = await comparison;
      if (data.status !== 'ahead' || data.behind_by !== 0 || !(data.ahead_by > 0)) return null;
      if (!await stillOriginal(workflow, registered[0])) return null;
      originalRuns.set(workflow, {run: registered[0], attempt, statusContext});
      return {workflow, statusContext, attempt};
    }
    let attempt = 1;
    if (previous) {
      const receipt = /^Queue dispatch attempt ([1-3]); base ([0-9a-f]{40})\.$/.exec(previous.description || '');
      const created = Date.parse(previous.created_at);
      if (!receipt || previous.state !== 'pending' || !Number.isFinite(created) || created > now()) {
        throw new Error('Invalid queue dispatch reservation');
      }
      if (now() - created < REGISTRATION_GRACE_MS) return null;
      attempt = Number(receipt[1]) + 1;
      if (attempt > MAX_DISPATCH_ATTEMPTS) {
        failures.push(`${workflow}: dispatch registration retries exhausted`);
        return null;
      }
    }
    return {workflow, statusContext, attempt};
  };

  const candidateCurrent = async () => {
    const snapshot = await inspect();
    return snapshot !== null && snapshot.head === group.head && snapshot.base === base &&
      snapshot.policy === policy;
  };

  let needsBudget = initial.speculative;
  for (let offset = 0; offset < expected.length; offset += VALIDATION_BATCH) {
    const batch = [];
    let reservationError;
    for (const workflow of expected.slice(offset, offset + VALIDATION_BATCH)) {
      try {
        const lane = await planReservation(workflow);
        if (lane) batch.push(lane);
      } catch (error) {
        reservationError ??= error;
      }
    }
    if (!batch.length) {
      if (reservationError) throw reservationError;
      continue;
    }
    const current = async () => {
      // A retired candidate can explain failed validation, never earlier write errors.
      const errors = reservationError ? [...failures, reservationError.message] : failures;
      let valid;
      try {
        valid = await candidateCurrent();
      } catch (error) {
        if (!errors.length) throw error;
        throw new Error([...errors, error.message].join('; '), {cause: error});
      }
      if (!valid && errors.length) throw new Error(errors.join('; '));
      return valid;
    };
    // Probe once per follower with missing work, before writing any receipts.
    if (needsBudget) {
      if (!await hasDispatchBudget(github)) {
        core.info(`Deferring queue candidate ${group.head}: API budget low or unavailable.`);
        return;
      }
      needsBudget = false;
    }
    if (!await current()) return;

    // Share the pre-reservation snapshot across two waves. Drain each
    // wave before starting the next so no more than four writes overlap.
    const reserved = [];
    for (let i = 0; i < batch.length; i += DISPATCH_CONCURRENCY) {
      const wave = batch.slice(i, i + DISPATCH_CONCURRENCY);
      const results = await Promise.allSettled(wave.map(async ({statusContext, attempt}) => {
        counts.reservations++;
        await github.rest.repos.createCommitStatus({...context.repo, sha: group.head,
          context: statusContext, state: 'pending',
          description: `Queue dispatch attempt ${attempt}; base ${base}.`});
      }));
      reserved.push(...wave.filter((_, index) => results[index].status === 'fulfilled'));
      const writeFailure = results.find(result => result.status === 'rejected');
      if (writeFailure) {
        reservationError ??= writeFailure.reason;
        break;
      }
    }

    // Recheck after every reservation has settled and before each dispatch
    // wave. A hold or rebuild during the first wave must stop the second.
    for (let i = 0; i < reserved.length; i += DISPATCH_CONCURRENCY) {
      let snapshotCurrent = false;
      try {
        snapshotCurrent = await current();
      } catch (error) {
        // No dispatch in this wave has started. Defer before surfacing the read error.
        reservationError ??= error;
      }
      if (!snapshotCurrent) {
        // Only unsent recoveries may reclaim their reserved dispatch.
        for (const {workflow} of reserved.slice(i)) {
          await deferRecovery(originalRuns.get(workflow));
        }
        if (reservationError) throw reservationError;
        return;
      }
      const wave = reserved.slice(i, i + DISPATCH_CONCURRENCY);
      await Promise.all(wave.map(async ({workflow}) => {
        try {
          // A job or a replacement run can appear while the receipt is being written.
          const original = originalRuns.get(workflow);
          if (original) {
            try {
              if (!await stillOriginal(workflow, original.run)) return;
            } catch (error) {
              // Never reopen the receipt on a dispatch error: the POST may have succeeded.
              await deferRecovery(original);
              throw error;
            }
          }
          counts.dispatches++;
          await github.rest.actions.createWorkflowDispatch({...context.repo,
            workflow_id: path.basename(workflow), ref: group.branch,
            inputs: {queue_head_sha: group.head, queue_base_ref: group.baseRef,
              queue_base_sha: base}});
        } catch (error) {
          failures.push(`${workflow}: ${error.message}`);
        }
      }));
    }
    if (reservationError) throw reservationError;
  }
  if (failures.length) throw new Error(failures.join('; '));
  core.info(`Queue candidate ${group.head}: missing CI dispatch reconciled.`);
  // Separate from registration, the scheduled writer can recover a lost runner.
  return recoverRunner({github, context, group, core, expected, runs, statuses, now, current: candidateCurrent,
    budget: () => hasDispatchBudget(github)});
}

function candidateBranch(refs, baseRef, head, prefix) {
  if (!Array.isArray(refs) || refs.length >= 1000) throw new Error('Incomplete queue ref discovery');
  const matches = refs.filter(ref => ref.object?.type === 'commit' && ref.object.sha === head &&
    ref.ref?.startsWith(`refs/${prefix}`) && QUEUE_REF.exec(ref.ref.slice(11))?.[1] === baseRef);
  if (matches.length > 1) throw new Error('Ambiguous queue candidate ref');
  return matches[0]?.ref.slice(11);
}

// Return only validated queue identities. The publisher must still recheck
// the current ref, policy, inventory and attempts before granting success.
async function candidateGroups(github, context, baseRef, reportFailure) {
  const entries = await readQueue(github, context, baseRef);
  const heads = new Set(entries.map(entry => entry.headCommit?.oid).filter(Boolean));
  if (!heads.size) return [];
  const prefix = `heads/gh-readonly-queue/${baseRef}/`;
  const refs = await github.paginate(github.rest.git.listMatchingRefs, {
    ...context.repo, ref: prefix, per_page: 100,
  });
  const groups = [];
  for (const head of heads) {
    try {
      const branch = candidateBranch(refs, baseRef, head, prefix);
      if (branch) groups.push({head, branch, baseRef});
    } catch (error) {
      // A ref collision affects only this head. Keep validated siblings.
      reportFailure(`${baseRef} ${head}: ${error.message}`);
    }
  }
  return groups;
}

async function statusCandidates({github, context, core, root = process.env.GITHUB_WORKSPACE}) {
  const discovery = discoveryPolicy({github, context, root});
  const groups = [];
  for (const baseRef of await discovery.branches()) {
    try {
      await discovery.verifyRule(baseRef);
      groups.push(...await candidateGroups(github, context, baseRef, message => core.setFailed(message)));
    } catch (error) {
      // Keep healthy branches publishable when another queue is unavailable.
      core.setFailed(`${baseRef}: ${error.message}`);
    }
  }
  return groups;
}

async function dispatchCandidates({github, context, discovery, root = process.env.GITHUB_WORKSPACE, core,
  publish = true, loadInventory = loadBaseInventory, now = () => Date.now()}) {
  const failures = [];
  discovery ??= discoveryPolicy({github, context, root});
  for (const baseRef of await discovery.branches()) {
    // A broken queue must not prevent other enabled branches from progressing.
    try {
      await discovery.verifyRule(baseRef);
      const groups = await candidateGroups(github, context, baseRef, message => failures.push(message));
      for (const group of groups) {
        const {head} = group;
        try {
          const rerunRequested = await dispatchGroup({github, context, group, root, core, loadInventory, now});
          // The run list may still show the failed first attempt immediately
          // after a rerun. Leave this head to workflow_run or the next sweep.
          if (rerunRequested) continue;
        } catch (error) {
          if (await obsoleteCandidate(github, context, group, error)) {
            core.info(`Skipping obsolete queue dispatch for ${head}.`);
            continue;
          }
          failures.push(`${head}: ${error.message}`);
        }
        if (!publish) continue;
        // Standalone callers can still request a verdict after dispatch failures.
        try {
          await reconcile({github, context, group, root, core, loadInventory});
        } catch (error) {
          failures.push(`${head}: ${error.message}`);
        }
      }
    } catch (error) {
      failures.push(`${baseRef}: ${error.message}`);
    }
  }
  if (failures.length) throw new Error(failures.join('; '));
}

async function candidateHead(github, context, branch) {
  try { return await readRef(github, context, branch); }
  catch (error) {
    if (error.status === 404) return null;
    throw error;
  }
}

// Only a missing/replaced immutable queue ref proves that its CI is obsolete.
// Queue membership and API failures alone are insufficient cancellation evidence.
async function cancelObsoleteCandidates({github, context, core,
  root = process.env.GITHUB_WORKSPACE, branches, workflowPaths}) {
  const trigger = candidate(context);
  if (context.eventName !== 'schedule' && !trigger) return;
  branches ??= await enabledBranches({github, context, root});
  if (!branches.length || (trigger && !branches.includes(trigger.baseRef))) return;
  if (!workflowPaths) {
    const local = loadLocalInventory(root);
    // The validated default-branch inventory includes registration-only release
    // companions. Their real queue triggers live on the release branch.
    workflowPaths = new Set(local.inventory.workflows.map(workflow => workflow.path));
  }
  const active = new Set(['queued', 'in_progress', 'waiting', 'pending', 'requested']);
  const runs = [];
  if (trigger) {
    runs.push(...await queueRuns(github, context, trigger));
  } else {
    // Discover only active work, rather than paging through historical builds.
    // A saturated API result cannot establish complete discovery.
    for (const status of active) {
      const page = await github.paginate(github.rest.actions.listWorkflowRunsForRepo,
        {...context.repo, status, per_page: 100});
      if (!Array.isArray(page) || page.length >= 1000) {
        throw new Error('Incomplete active queue workflow discovery');
      }
      runs.push(...page);
    }
  }
  const eligible = run => {
    const match = QUEUE_REF.exec(run?.head_branch || '');
    return match && (!trigger || (run.head_branch === trigger.branch && run.head_sha === trigger.head)) &&
      branches.includes(match[1]) && workflowPaths.has(run.path) &&
      ['workflow_dispatch', 'merge_group'].includes(run.event) &&
      // Original dispatch identity survives a human-triggered rerun. A matching
      // reservation alone also matches independent manual dispatches.
      (run.event !== 'workflow_dispatch' || (run.actor?.id === 41898282 &&
        run.actor.login === 'github-actions[bot]' && run.actor.type === 'Bot')) &&
      SHA.test(run.head_sha || '') &&
      run.head_repository?.full_name === `${context.repo.owner}/${context.repo.repo}`;
  };
  const heads = new Map();
  const reservations = new Map();
  const seen = new Set();
  const failures = [];
  for (const run of runs) {
    if (!eligible(run) || !active.has(run.status) || seen.has(run.id)) continue;
    seen.add(run.id);
    try {
      const invalid = invalidRunMetadata(run);
      if (invalid) throw new Error(`Invalid cleanup workflow attempt ${invalid}`);
      if (!heads.has(run.head_branch)) heads.set(run.head_branch, await candidateHead(github, context, run.head_branch));
      if (heads.get(run.head_branch) === run.head_sha) continue;
      if (run.event === 'workflow_dispatch') {
        // A manual workflow may intentionally inspect a queue ref. Only cancel
        // lanes reserved by our controller before this run was created.
        if (!reservations.has(run.head_sha)) {
          const statuses = await github.paginate(github.rest.repos.listCommitStatusesForRef,
            {...context.repo, ref: run.head_sha, per_page: 100});
          if (!Array.isArray(statuses) || statuses.length >= 1000) {
            throw new Error('Incomplete obsolete queue dispatch reservations');
          }
          reservations.set(run.head_sha, statuses);
        }
        const reserved = reservations.get(run.head_sha).some(status =>
          status.context === `ci-queue-dispatch/${path.basename(run.path)}` &&
          status.state === 'pending' &&
          /^Queue dispatch attempt [1-3]; base [0-9a-f]{40}\.$/.test(status.description || '') &&
          Number.isFinite(Date.parse(status.created_at)) &&
          Date.parse(status.created_at) <= Date.parse(run.created_at));
        if (!reserved) continue;
      }
      const sameAttempt = other => eligible(other) && other.id === run.id && other.run_attempt === run.run_attempt &&
        other.head_branch === run.head_branch && other.head_sha === run.head_sha &&
        other.path === run.path && other.event === run.event &&
        other.repository?.full_name === `${context.repo.owner}/${context.repo.repo}`;
      const runRequest = {...context.repo, run_id: run.id};
      const {data: current} = await github.rest.actions.getWorkflowRun(runRequest);
      if (!sameAttempt(current) || !active.has(current.status)) continue;
      const currentInvalid = invalidRunMetadata(current);
      if (currentInvalid) throw new Error(`Invalid current cleanup workflow attempt ${currentInvalid}`);
      if (await candidateHead(github, context, run.head_branch) === run.head_sha) continue;
      try {
        await github.rest.actions.cancelWorkflowRun(runRequest);
      } catch (error) {
        if (error.status !== 409) throw error;
        // A parallel cleanup or natural completion can win after the ref check.
        const {data: latest} = await github.rest.actions.getWorkflowRun(runRequest);
        if (!sameAttempt(latest) || invalidRunMetadata(latest)) throw error;
        if (isCompletedRun(latest)) {
          core.info(`Obsolete queue workflow run ${run.id} already completed.`);
        } else if (error.response?.data?.message === 'Cannot cancel a workflow run that has not been queued yet.' &&
            active.has(latest.status) && latest.status !== 'in_progress' && latest.conclusion === null) {
          // Actions can list a run before it accepts cancellation. The next
          // sweep will recheck ownership and the ref before trying again.
          core.info(`Deferring cancellation of obsolete queue workflow run ${run.id} until the next sweep.`);
        } else {
          throw error;
        }
        continue;
      }
      core.info(`Cancelled obsolete queue workflow run ${run.id}.`);
    } catch (error) {
      failures.push(`${run.id}: ${error.message}`);
    }
  }
  if (failures.length) throw new Error(failures.join('; '));
}

// One reconciliation reads the same branch rules, repository and candidate
// refs for every PR. Unchanged repeats are revalidated instead of charged.
function reconcileQueue(options) {
  return withConditionalRequests(options.github, () => reconcileEvent(options));
}

async function reconcileEvent(options) {
  const {github, context} = options;
  if (context.eventName !== 'schedule') {
    if (context.eventName === 'workflow_run' && context.payload.action !== 'completed') return;
    if (context.eventName === 'pull_request_target' || context.eventName === 'workflow_dispatch' ||
        (context.eventName === 'workflow_run' && context.payload.workflow_run?.event === 'pull_request')) {
      const admitted = await sweep(options);
      for (const {number, baseRef, head} of admitted) {
        // Builtin-token enqueue can suppress merge_group events. If the enqueue
        // already returned a candidate, start only this PR's exact ref now.
        const prefix = `heads/gh-readonly-queue/${baseRef}/pr-${number}-`;
        const refs = await github.paginate(github.rest.git.listMatchingRefs, {
          ...context.repo, ref: prefix, per_page: 100,
        });
        const branch = candidateBranch(refs, baseRef, head, prefix);
        if (branch) await dispatchGroup({...options, group: {baseRef, head, branch}});
      }
      return;
    }
    const group = candidate(context);
    if (!group || context.payload.workflow_run.repository?.full_name !== `${context.repo.owner}/${context.repo.repo}`) return;
    const branches = await enabledBranches(options);
    if (!branches.includes(group.baseRef)) return;
    // Enqueue and scheduled recovery dispatch missing workflows. Completions only
    // need cleanup when the ref has changed; the independent publisher owns status.
    const head = await candidateHead(github, context, group.branch);
    if (head !== group.head) await cancelObsoleteCandidates({...options, branches});
    return;
  }

  const errors = [];
  const discovery = discoveryPolicy({...options, root: options.root ?? process.env.GITHUB_WORKSPACE});
  const branches = await discovery.branches();
  try { await cancelObsoleteCandidates({...options, branches}); } catch (error) { errors.push(error.message); }
  try { await sweep({...options, discovery}); } catch (error) { errors.push(error.message); }
  // A failed admission API call for one PR must not strand other candidates.
  // Candidate inspection independently fails closed on any unresolved holds.
  try { await dispatchCandidates({...options, discovery, publish:false}); } catch (error) { errors.push(error.message); }
  if (errors.length) throw new Error(errors.join('; '));
}

module.exports = {statusCandidates, dispatchGroup, dispatchCandidates, cancelObsoleteCandidates, reconcileQueue};
