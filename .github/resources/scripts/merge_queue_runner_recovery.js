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
const {matchingRuns, queueRuns} = require('./ci_merge_group');

const {bot, interruptedJob, RECEIPT} = require('./merge_queue_runner_interruption');
const LOST = 'The hosted runner lost communication with the server. Anything in your workflow that terminates the runner process, starves it for CPU/Memory, or blocks its network access can cause this error.';

// The scheduled writer is serialized per repository. Use only its existing
// bot dispatches, never manual runs, candidate logs or workflow-supplied notices.
async function recoverRunner({github, context, group, core, expected, runs, statuses, current, budget, now = Date.now}) {
  if (context.eventName !== 'schedule' || statuses.some(s => s.context === RECEIPT)) return;
  const repo = context.repo;
  const selected = rows => expected.map(file => matchingRuns(rows, context, group, file)[0])
    .filter(run => run?.status === 'completed' && run.conclusion !== 'success');
  const failures = selected(runs);
  if (failures.length !== 1) return;
  const run = failures[0];
  const eligible = item => item?.id === run.id && item.path === run.path &&
    item.status === 'completed' && item.head_sha === group.head && item.head_branch === group.branch &&
    item.head_repository?.full_name === `${repo.owner}/${repo.repo}` &&
    item.repository?.full_name === `${repo.owner}/${repo.repo}` && bot(item.actor) &&
    item.event === 'workflow_dispatch' && item.run_attempt === 1 && item.conclusion === 'failure';
  if (!eligible(run) || !statuses.some(s => s.context === `ci-queue-dispatch/${path.basename(run.path)}` &&
      bot(s.creator) && s.state === 'pending' && /^Queue dispatch attempt [1-3]; base [0-9a-f]{40}\.$/.test(s.description) &&
      Date.parse(s.created_at) <= Date.parse(run.created_at)) || !await budget()) return;

  const job = await interruptedJob(github, repo, group, run);
  if (!job || now() < job.completed || now() >= job.deadline) return;
  const {data: notes} = await github.rest.checks.listAnnotations({...repo, check_run_id:job.id, per_page:100});
  if (!Array.isArray(notes) || notes.length !== 1 || notes[0].annotation_level !== 'failure' ||
      notes[0].path !== '.github' || notes[0].message !== LOST) return;

  const valid = async () => {
    const live = selected(await queueRuns(github, context, group));
    if (live.length !== 1 || !eligible(live[0])) return false;
    const {data: latest} = await github.rest.actions.getWorkflowRun({...repo, run_id:run.id});
    return eligible(latest) && await current() && now() < job.deadline;
  };
  if (!await valid()) return;
  const attempt = Number(process.env.GITHUB_RUN_ATTEMPT);
  if (!Number.isSafeInteger(context.runId) || context.runId < 1 ||
      !Number.isSafeInteger(attempt) || attempt < 1) throw new Error('Missing recovery writer identity');
  // Reserve first. A lost API response must never create a retry loop.
  await github.rest.repos.createCommitStatus({...repo, sha:group.head, context:RECEIPT, state:'pending',
    description:`Reserved recovery for job ${job.id} by run ${context.runId} attempt ${attempt}.`});
  if (!await valid()) return;
  await github.request('POST /repos/{owner}/{repo}/actions/jobs/{job_id}/rerun',
    {...repo, job_id:job.id, request:{retries:0}});
  core.info(`Requested hosted runner recovery for job ${job.id} on ${group.head}.`);
  return true;
}

module.exports = {recoverRunner};
