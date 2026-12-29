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

const MINUTE = 60_000;
const BACKOFF = [15, 30, 60];
const MAX_PROBES = 6;
const failed = item => ['failure', 'timed_out', 'startup_failure', 'action_required'].includes(item.conclusion);
const deterministic = /\b(lint|linting|eslint|ruff|pre-commit|format|formatting|gofmt|compile|compilation|typecheck|type check)\b/i;
// A timeout inside a test can be a regression. Limit extra attempts to
// provisioning failures, never a whole test suite or a candidate log message.
const provisioning = /^(Set up job|Checkout( code| repository)?|Set up (Python|Go)|Run (actions\/(checkout|setup-python|setup-go)|astral-sh\/setup-uv)@[0-9a-f]{40}|Run \.\/\.github\/actions\/setup-go)$/i;

const namedSetupSteps = new Set([
  'Setup Python with uv',
  'Set up Node.js for viewer assets',
  'Install viewer build dependencies',
]);
const provisioningOnly = ({steps}) => steps.length > 0 &&
  steps.every(step => provisioning.test(step) || namedSetupSteps.has(step));

function queueNumber(run, branch) {
  const prefix = `gh-readonly-queue/${branch}/pr-`;
  if (run.event !== 'workflow_dispatch' || !run.head_branch?.startsWith(prefix)) return null;
  return Number(run.head_branch.slice(prefix.length).match(/^(\d+)-[0-9a-f]{40}$/)?.[1]) || null;
}

async function failedJobs(github, context, run) {
  const jobs = await github.paginate(github.rest.actions.listJobsForWorkflowRun,
    {...context.repo, run_id:run.id, filter:'latest', per_page:100});
  const failures = jobs.filter(failed);
  return failures.map(job => {
    const steps = (job.steps || []).filter(failed).map(step => step.name);
    // No assigned steps is an outage signature distinct from any named step.
    // Never grant an extended retry budget on this evidence alone.
    return {run, job, steps, signatures: job.steps?.length ? steps : [null]};
  });
}

// Two other PRs with this same failing step in the last hour indicate
// a shared outage. A paused sweep must not consume a reservation.
async function outage(github, context, pr, failure, now, probes, workflows) {
  const since = now() - 60 * MINUTE;
  const id = failure.run.workflow_id;
  if (!workflows.has(id)) {
    workflows.set(id, await github.paginate(github.rest.actions.listWorkflowRuns, {
      ...context.repo, workflow_id:id, event:'workflow_dispatch',
      status:'completed', created:`>=${new Date(since).toISOString()}`, per_page:100,
    }));
  }
  const affected = new Map(failure.signatures.map(step => [step, new Set()]));
  for (const run of workflows.get(id)) {
    if (!failed(run)) continue;
    const number = queueNumber(run, pr.base.ref);
    if (!number || number === pr.number || Date.parse(run.created_at) < since) continue;
    if (failure.signatures.every(step => affected.get(step).has(number))) continue;
    if (!probes.has(run.id)) {
      if (probes.size >= MAX_PROBES) return true;
      probes.set(run.id, await failedJobs(github, context, run));
    }
    for (const {job, signatures} of probes.get(run.id)) {
      if (job.name !== failure.job.name) continue;
      for (const step of signatures) {
        const peers = affected.get(step);
        if (peers && peers.add(number).size >= 2) return true;
      }
    }
  }
  return false;
}

async function retryPolicy({github, context, pr, event, now, attempts, notify, onPause}) {
  const sha = event.beforeCommit.oid;
  const runs = await github.paginate(github.rest.actions.listWorkflowRunsForRepo,
    {...context.repo, event:'workflow_dispatch', head_sha:sha, per_page:100});
  const failures = [];
  let unknown = !runs.length;
  let inspected = 0;
  for (const run of runs) {
    if (run.head_sha !== sha || queueNumber(run, pr.base.ref) !== pr.number) return false;
    if (!failed(run)) continue;
    // Do not fan out across an entire failed matrix during an outage.
    if (++inspected > MAX_PROBES || failures.length >= MAX_PROBES) {
      unknown = true;
      continue;
    }
    const jobs = await failedJobs(github, context, run);
    const remaining = MAX_PROBES - failures.length;
    if (!jobs.length || jobs.length > remaining) unknown = true;
    failures.push(...jobs.slice(0, remaining));
  }
  // A checkout failure in a lint job is not evidence that lint ran.
  const stop = failures.some(failure => failure.steps.length && !provisioningOnly(failure) &&
    [failure.job.name, ...failure.steps].some(name => deterministic.test(name)));
  const transient = !unknown && failures.length > 0 && failures.every(provisioningOnly);
  // Hold the exhaustion notice during a shared outage. The next healthy
  // decision still counts every acknowledged retry, including the last one.
  if (!stop) {
    const workflows = new Map();
    const probes = new Map();
    for (const failure of failures) {
      if (failure.signatures.length && await outage(github, context, pr, failure, now, probes, workflows)) {
        onPause?.();
        return false;
      }
    }
  }
  if (stop || attempts >= (transient ? BACKOFF.length : 1)) {
    if (notify) {
      const reason = stop ? 'A build or lint check failed' : 'Automatic queue retries are exhausted';
      const repo = `https://github.com/${context.repo.owner}/${context.repo.repo}`;
      const links = failures.map(({job, run}) =>
        `[Job ${job.id}](${repo}/actions/runs/${run.id}/job/${job.id})`);
      // Reserve the notification before posting. An ambiguous API response
      // must not generate another comment on every scheduled sweep.
      await github.rest.repos.createCommitStatus({...context.repo, sha:pr.head.sha,
        context:'merge-queue-admission', state:'pending', description:notify});
      await github.rest.issues.createComment({...context.repo, issue_number:pr.number,
        body:`${reason} for [queue candidate ${sha.slice(0, 8)}](${repo}/commit/${sha}/checks). ${links.join(' ')}\n\nInvestigate the failure, then push a fix or rerun PR CI to refresh eligibility.`});
    }
    return false;
  }
  return true;
}

module.exports = {retryPolicy, BACKOFF, MINUTE};
