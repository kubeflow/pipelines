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
const provisioning = /^(Set up job|Checkout( code| repository)?|Pull (base |Docker )?images?)$/i;

const provisioningOnly = ({steps}) => steps.length > 0 && steps.every(step => provisioning.test(step));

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
    return {run, job, steps};
  });
}

// Two other PRs with this same failing step in the last hour indicate
// a shared outage. A paused sweep must not consume a reservation.
async function outage(github, context, pr, failure, now, probes) {
  const since = now() - 60 * MINUTE;
  const recent = await github.paginate(github.rest.actions.listWorkflowRuns, {
    ...context.repo, workflow_id:failure.run.workflow_id, event:'workflow_dispatch',
    status:'completed', created:`>=${new Date(since).toISOString()}`, per_page:100,
  });
  const affected = new Map(failure.steps.map(step => [step, new Set()]));
  for (const run of recent) {
    if (!failed(run)) continue;
    const number = queueNumber(run, pr.base.ref);
    if (!number || number === pr.number || Date.parse(run.created_at) < since) continue;
    if (failure.steps.every(step => affected.get(step).has(number))) continue;
    if (!probes.has(run.id)) {
      if (probes.size >= MAX_PROBES) return true;
      probes.set(run.id, await failedJobs(github, context, run));
    }
    for (const {job, steps} of probes.get(run.id)) {
      if (job.name !== failure.job.name) continue;
      for (const step of steps) {
        const peers = affected.get(step);
        if (peers && peers.add(number).size >= 2) return true;
      }
    }
  }
  return false;
}

async function retryPolicy({github, context, pr, event, now, attempts, notify}) {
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
    if (++inspected > MAX_PROBES) break;
    const jobs = await failedJobs(github, context, run);
    if (!jobs.length) unknown = true;
    failures.push(...jobs);
  }
  const oversized = inspected > MAX_PROBES || failures.length > MAX_PROBES;
  // A checkout failure in a lint job is not evidence that lint ran.
  const stop = failures.some(failure => !provisioningOnly(failure) &&
    [failure.job.name, ...failure.steps].some(name => deterministic.test(name)));
  const transient = !unknown && failures.length > 0 && failures.every(provisioningOnly);
  if (oversized || stop || attempts >= (transient ? BACKOFF.length : 1)) {
    if (notify) {
      const reason = oversized ? 'Too many failures to classify safely' :
        stop ? 'A build or lint check failed' : 'Automatic queue retries are exhausted';
      const repo = `https://github.com/${context.repo.owner}/${context.repo.repo}`;
      const links = failures.slice(0, 8).map(({job, run}) =>
        `[Job ${job.id}](${repo}/actions/runs/${run.id}/job/${job.id})`);
      // Reserve the notification before posting. An ambiguous API response
      // must not generate another comment on every scheduled sweep.
      await github.rest.repos.createCommitStatus({...context.repo, sha:pr.head.sha,
        context:'queue-retry-stopped', state:'success', description:notify});
      await github.rest.issues.createComment({...context.repo, issue_number:pr.number,
        body:`${reason} for [queue candidate ${sha.slice(0, 8)}](${repo}/commit/${sha}/checks). ${links.join(' ')}\n\nInvestigate the failure, then push a fix or rerun PR CI to refresh eligibility.`});
    }
    return false;
  }
  const probes = new Map();
  for (const failure of failures) {
    if (failure.steps.length && await outage(github, context, pr, failure, now, probes)) return false;
  }
  return true;
}

module.exports = {retryPolicy, BACKOFF, MINUTE};
