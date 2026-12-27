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

const {createHash} = require('node:crypto');
const {readRecoveryStatuses} = require('./ci_recovery_statuses');
const {publishedAttempts} = require('./ci_workflow_attempts');
const {applicable, validateInventory, invalidRunMetadata, loadBaseInventory} = require('./ci_expected_workflows');
const {inspectQueue, MissingQueueCandidate, UnsettledQueuePositions, readQueue} = require('./merge_queue_admission');
const {queueEnabled, missingReleasePreCommit} = require('./merge_queue_policy');
const {interruptedJob, recoveryPending} = require('./merge_queue_runner_interruption');
const SHA = /^[0-9a-f]{40}$/;

function candidate(context) {
  const run = context.payload.workflow_run;
  const queue = /^gh-readonly-queue\/(master|main|release-2\.18)\/pr-[1-9][0-9]*-[A-Za-z0-9-]+$/.exec(run?.head_branch || '');
  if (context.eventName !== 'workflow_run' || !['merge_group', 'workflow_dispatch'].includes(run?.event) ||
      run.head_repository?.full_name !== `${context.repo.owner}/${context.repo.repo}` ||
      !queue ||
      !SHA.test(run.head_sha || '')) return null;
  return {head: run.head_sha, branch: run.head_branch, baseRef: queue[1]};
}

async function readRef(github, context, branch) {
  const {data} = await github.rest.git.getRef({...context.repo, ref: `heads/${branch}`});
  if (data.ref !== `refs/heads/${branch}` || data.object?.type !== 'commit' ||
      !SHA.test(data.object.sha || '')) throw new Error('Invalid queue or base ref response');
  return data.object.sha;
}

// A queue snapshot and ref discovery can straddle a rebuild. Require both
// a complete fresh membership read and an absent or replaced exact ref.
async function obsoleteCandidate(github, context, group, error) {
  if (!(error instanceof MissingQueueCandidate)) return false;
  // Failure to confirm obsolescence leaves the original error authoritative.
  const entries = await readQueue(github, context, group.baseRef).catch(() => null);
  if (!entries) return false;
  if (entries.some(entry => entry.headCommit?.oid === group.head)) return false;
  try {
    return await readRef(github, context, group.branch) !== group.head;
  } catch (refError) {
    return refError.status === 404;
  }
}

function expectedWorkflows(inventory, workflowFiles, baseRef) {
  validateInventory(inventory, workflowFiles);
  const expected = [];
  // Release image producers keep publishing PR/push paths separate from their
  // read-only queue companions. Both paths must exist in the trusted inventory.
  const companions = baseRef === 'release-2.18' ? {
    '.github/workflows/build-tools-images.yml': '.github/workflows/build-tools-images-merge-group.yml',
    '.github/workflows/runtime-base-images.yml': '.github/workflows/runtime-base-images-merge-group.yml',
  } : {};
  const requiredCompanions = [];
  for (const workflow of inventory.workflows) {
    const paused = workflow.path === '.github/workflows/upgrade-test.yml' &&
      workflow.disabled_for_migration === true;
    let basePR = false;
    if (workflow.pull_request !== null) {
      // Validate the entire PR trigger, but deliberately ignore path filters:
      // the queue tests the combined candidate through every lane for its target branch.
      applicable(workflow.pull_request, baseRef, []);
      const {paths, 'paths-ignore': ignoredPaths, ...branches} = workflow.pull_request;
      basePR = applicable(branches, baseRef, []);
    }
    const trigger = workflow.merge_group;
    let queueLane = false;
    if (trigger !== null && trigger !== undefined) {
      if (typeof trigger !== 'object' || Array.isArray(trigger) ||
          Object.keys(trigger).some(key => !['types', 'branches', 'branches-ignore'].includes(key))) {
        throw new Error(`Unsupported merge_group trigger: ${workflow.path}`);
      }
      const {types, ...branches} = trigger;
      if (types !== undefined && (!Array.isArray(types) || types.length !== 1 ||
          types[0] !== 'checks_requested')) throw new Error('Unsupported merge_group activity types');
      queueLane = applicable(branches, baseRef, []);
    }
    if (paused) continue;
    if (basePR && !queueLane) {
      if (!companions[workflow.path]) {
        throw new Error(`${baseRef} CI lane lacks merge_group coverage: ${workflow.path}`);
      }
      requiredCompanions.push(companions[workflow.path]);
    }
    if (queueLane) expected.push(workflow.path);
  }
  for (const companion of requiredCompanions) {
    if (!expected.includes(companion)) throw new Error(`Missing release queue companion: ${companion}`);
  }
  if (missingReleasePreCommit(baseRef, expected)) {
    throw new Error('release-2.18 requires an applicable pre-commit merge_group workflow');
  }
  if (!expected.length) throw new Error('No expected merge_group workflows');
  return expected;
}

async function queueRuns(github, context, group) {
  const runs = [];
  for (const event of ['merge_group', 'workflow_dispatch']) {
    const page = await github.paginate(github.rest.actions.listWorkflowRunsForRepo, {
      ...context.repo, event, head_sha: group.head, per_page: 100,
    });
    if (!Array.isArray(page) || page.length >= 1000) throw new Error('Incomplete queue workflow history');
    runs.push(...page);
  }
  return runs;
}

function matchingRuns(runs, context, group, path) {
  const matching = runs.filter(run => run.path === path &&
    ['merge_group', 'workflow_dispatch'].includes(run.event) &&
    run.head_sha === group.head && run.head_branch === group.branch &&
    run.head_repository?.full_name === `${context.repo.owner}/${context.repo.repo}`);
  for (const run of matching) {
    const invalid = invalidRunMetadata(run);
    if (invalid) throw new Error(`Invalid queue workflow attempt ${invalid}`);
  }
  // A delayed first start must not supersede a newer replacement. Only a
  // rerun starts a new attempt while retaining the original creation time.
  const attemptTime = run => run.run_attempt === 1 ? Date.parse(run.created_at) :
    Math.max(Date.parse(run.created_at), Date.parse(run.run_started_at));
  return matching.sort((a, b) => attemptTime(b) - attemptTime(a) || b.id - a.id);
}

function publishedByGate(status) {
  return status?.creator?.__typename === 'Bot' && status.creator.login === 'github-actions';
}

function isActive(run) {
  return run?.conclusion === null && ['queued', 'requested', 'waiting', 'pending', 'in_progress'].includes(run.status);
}

async function triggeringRun(github, context, group) {
  const eventGroup = candidate(context);
  if (!eventGroup || eventGroup.head !== group.head || eventGroup.branch !== group.branch) return null;
  return currentRun(github, context, group, context.payload.workflow_run);
}

async function currentRun(github, context, group, event) {
  if (!Number.isSafeInteger(event?.id) || event.id <= 0 ||
      !Number.isSafeInteger(event.run_attempt) || event.run_attempt <= 0) {
    throw new Error('Invalid triggering queue workflow identity');
  }
  const {data: run} = await github.rest.actions.getWorkflowRun({...context.repo, run_id: event.id});
  if (invalidRunMetadata(run) || run.id !== event.id || run.run_attempt < event.run_attempt ||
      run.event !== event.event || run.path !== event.path ||
      run.repository?.full_name !== `${context.repo.owner}/${context.repo.repo}` ||
      run.head_repository?.full_name !== `${context.repo.owner}/${context.repo.repo}` ||
      run.head_sha !== group.head || run.head_branch !== group.branch) {
    throw new Error('Triggering queue workflow identity changed or is incomplete');
  }
  return run;
}

async function evidence(github, context, group, expected, allowDispatch = false) {
  const runs = (await queueRuns(github, context, group))
    .filter(run => allowDispatch || run.event === 'merge_group');
  const trigger = await triggeringRun(github, context, group);
  const reasons = [];
  const attempts = [];
  const failures = [];
  let active;
  for (const path of expected) {
    const run = matchingRuns(runs, context, group, path)[0];
    // A workflow_run event can arrive before its newer attempt appears in the
    // list endpoint. The direct lookup establishes a floor for that execution;
    // repeated stale list reads must never restore its earlier green result.
    if (trigger?.path === path && run &&
        (run.id === trigger.id || matchingRuns([run, trigger], context, group, path)[0] === trigger)) {
      if (run.id !== trigger.id || run.run_attempt < trigger.run_attempt ||
          run.status !== trigger.status || run.conclusion !== trigger.conclusion) {
        reasons.push(`${path}: awaiting current triggering workflow attempt`);
        if (trigger.status === 'completed' && trigger.conclusion !== 'success') failures.push(trigger);
        continue;
      }
    }
    if (run) attempts.push([path, run.id, run.run_attempt]);
    if (!run) reasons.push(`${path}: expected workflow has not registered`);
    else if (run.status !== 'completed' || run.conclusion !== 'success') {
      reasons.push(`${path}: latest run is ${run.status}/${run.conclusion}`);
      if (run.status === 'completed') failures.push(run);
      else if (isActive(run) && (!active || run.id === trigger?.id)) active = run;
    }
  }
  return {passed: reasons.length === 0, failed: failures.length > 0, failures, reasons, attempts, active, trigger};
}

async function reconcile({github, context, core, root = process.env.GITHUB_WORKSPACE,
  loadInventory = loadBaseInventory, group: requestedGroup, now = Date.now}) {
  const group = requestedGroup || candidate(context);
  if (!group) return;
  const candidateRef = async (requireMatch = Boolean(requestedGroup)) => {
    try {
      const head = await readRef(github, context, group.branch);
      if (requireMatch && head !== group.head) {
        throw new MissingQueueCandidate('Queue candidate ref was replaced');
      }
      return head;
    } catch (error) {
      if (error.status === 404) throw new MissingQueueCandidate(error.message, {cause:error});
      throw error;
    }
  };
  const publish = async (state, description, suffix = '') => github.rest.repos.createCommitStatus({
    ...context.repo, sha: group.head, context: 'ci-passed', state,
    description: description.slice(0, 140),
    target_url: `https://github.com/${context.repo.owner}/${context.repo.repo}/actions/runs/${context.runId}${suffix}`,
  });
  const publishVerificationError = () =>
    publish('failure', 'Cannot verify merge-group CI; inspect CI Check and retry.');
  let result;
  const publishFailure = async () => {
    // A sibling completion can read the interrupted attempt before the scheduled
    // writer retries it during queue inspection. Recheck that run directly at
    // publication. Multiple failures cannot qualify for runner recovery.
    const [run] = result.failures;
    if (result.failures.length === 1 && run.event === 'workflow_dispatch' &&
        run.run_attempt === 1 && run.conclusion === 'failure') {
      // Keep the direct read last, even if the historical lookup fails. Only
      // the original failure still needs that history to decide eligibility.
      let historyError;
      const job = await interruptedJob(github, context.repo, group, run).catch(error => {
        historyError = error;
      });
      const pending = job && await recoveryPending(github, context.repo, group, job, now(), core);
      const latest = await currentRun(github, context, group, run);
      if (latest.status !== 'completed' || latest.conclusion === 'success') {
        await publish('pending', 'Waiting for current merge-group CI evidence after a retry.');
        return;
      }
      if (latest.run_attempt === 1) {
        if (historyError) throw historyError;
        if (pending) {
          await publish('pending', 'Waiting for hosted runner recovery.');
          return;
        }
      }
    }
    await publish('failure', result.reasons.join('; '));
  };
  // The workflow_run publisher runs trusted default-branch code. The candidate
  // ref is only read through APIs; no candidate code or artifact is executed.
  try {
    const allowDispatch = await queueEnabled({github, context, branch: group.baseRef, root});
    if ((requestedGroup || context.payload.workflow_run?.event === 'workflow_dispatch') && !allowDispatch) return;
    const event = context.payload.workflow_run;
    const prior = (await readRecoveryStatuses({github, ...context.repo, heads: [group.head]})).get(group.head);
    const trustedPending = prior?.state === 'pending' && publishedByGate(prior);
    let receipt = prior?.state === 'success' && publishedByGate(prior) &&
      publishedAttempts(prior, `${context.repo.owner}/${context.repo.repo}`);
    const markPending = () => publish('pending', 'Merge-group CI evidence is being revalidated.');
    // Revoke an active attempt before fetching and parsing the full inventory.
    // Queued events can arrive late, so confirm the run still needs validation.
    if (receipt && context.payload.workflow_run && context.payload.workflow_run.status !== 'completed') {
      try {
        const trigger = await triggeringRun(github, context, group);
        if (trigger && trigger.status !== 'completed') receipt = null;
      } catch (error) {
        // A failed lookup may outlive the candidate. Route a missing or
        // replaced ref through the same queue and ref confirmation below.
        await candidateRef(true);
        throw error;
      }
    }
    // A late active event must not revoke green after the queue ref is gone.
    if (await candidateRef() !== group.head) {
      await markPending();
      return;
    }
    if (prior?.state === 'success' && !receipt) await markPending();
    const base = await readRef(github, context, group.baseRef);
    const inventory = await loadInventory({github, ...context.repo, root,
      pullRequest: {base: {sha: base, ref: group.baseRef, repo: {full_name:
        `${context.repo.owner}/${context.repo.repo}`}}}});
    const expected = expectedWorkflows(inventory.inventory, inventory.workflowFiles, group.baseRef);
    result = await evidence(github, context, group, expected, allowDispatch);
    const startingOrSuccessful = run => isActive(run) || (run?.status === 'completed' && run.conclusion === 'success');
    if (!requestedGroup && trustedPending && startingOrSuccessful(event) && startingOrSuccessful(result.trigger) &&
        result.active && !result.failed) {
      // A delayed event can replace the last completion in the concurrency group.
      // The live event can belong to a superseded or optional lane. Defer only
      // on a current required attempt selected across native and dispatched runs.
      const active = result.active;
      const live = active.id === result.trigger.id ? result.trigger : await currentRun(github, context, group, active);
      if (live.run_attempt === active.run_attempt && live.status === active.status && live.conclusion === null) {
        const latest = (await readRecoveryStatuses({github, ...context.repo, heads: [group.head]})).get(group.head);
        if (latest?.state === 'pending' && publishedByGate(latest)) return;
      }
      // The list or aggregate changed during the probe. Refresh the evidence.
      result = await evidence(github, context, group, expected, allowDispatch);
    }
    const policy = await inspectQueue({github, context, group, root});
    if (allowDispatch && policy === null) {
      throw new Error('Queue policy disabled before candidate validation.');
    }
    const current = async () => (await candidateRef()) === group.head &&
      (await readRef(github, context, group.baseRef)) === base &&
      (await inspectQueue({github, context, group, root})) === policy;
    core.info(JSON.stringify({head: group.head, base, expected, passed: result.passed,
      failed: result.failed, reasons: result.reasons}));
    if (!result.passed) {
      if (result.failed) await publishFailure();
      else await markPending();
      return;
    }
    const fingerprint = attempts => createHash('sha256')
      .update(JSON.stringify([group.head, group.baseRef, base, policy, attempts])).digest('hex');
    const verified = fingerprint(result.attempts);
    if (receipt && receipt !== verified) await markPending();
    // Reread current attempts and refs immediately before and after publishing.
    // Status writes and queue rebuilds are not atomic; stale evidence must not
    // carry over to another SHA or survive a detected rerun.
    result = await evidence(github, context, group, expected, allowDispatch);
    if (!result.passed || fingerprint(result.attempts) !== verified || !await current()) {
      await markPending();
      return;
    }
    // The existing green already covers these exact attempts and queue policy.
    if (receipt === verified) {
      // Ref/policy reads above can overlap a rerun. Observe attempts once more
      // before retaining green; later reruns require their next invocation.
      const latest = await evidence(github, context, group, expected, allowDispatch);
      if (!latest.passed || fingerprint(latest.attempts) !== verified) await markPending();
      return;
    }
    await publish('success', `All expected ${group.baseRef} merge-group workflows passed.`,
      `#queue-attempts=${verified}`);
    let queueHead;
    try {
      queueHead = await readRef(github, context, group.branch);
    } catch (error) {
      // Success can immediately merge the group and delete its temporary ref.
      // A removed group is inactive; its status cannot approve a rebuilt SHA.
      if (error.status === 404) return;
      throw error;
    }
    const latest = await evidence(github, context, group, expected, allowDispatch);
    if (queueHead !== group.head || await readRef(github, context, group.baseRef) !== base ||
        !latest.passed || fingerprint(latest.attempts) !== verified ||
        (await inspectQueue({github, context, group, root})) !== policy) {
      await publish('pending', 'Queue candidate or CI changed; waiting for current evidence.');
    }
  } catch (error) {
    if (error instanceof UnsettledQueuePositions) {
      if (!result?.failed) {
        await publish('pending', 'Waiting for stable merge queue positions before verifying CI.');
        return;
      }
      // Errors here bypass the normal verification handler below. Revoke any
      // previous success even when the direct retry lookup fails.
      try {
        await publishFailure();
      } catch (lookupError) {
        await publishVerificationError();
        throw lookupError;
      }
      return;
    }
    // A sibling workflow_run can arrive after a successful verdict has
    // merged the SHA and GitHub has removed its temporary queue ref.
    if (await obsoleteCandidate(github, context, group, error)) {
      core.info(`Skipping obsolete queue verdict for ${group.head}.`);
      return;
    }
    await publishVerificationError();
    throw error;
  }
}

module.exports = {obsoleteCandidate, candidate, readRef, expectedWorkflows, queueRuns, matchingRuns, evidence, reconcile};
