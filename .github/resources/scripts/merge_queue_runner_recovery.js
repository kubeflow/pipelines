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

const RECEIPT = 'ci-queue-runner-recovery';
const TESTS = new Set(['e2e-test.yml', 'e2e-test-frontend.yml', 'api-server-tests.yml',
  'kfp-kubernetes-native-migration-tests.yaml', 'kfp-sdk-tests.yml', 'presubmit-backend.yml']
  .map(name => `.github/workflows/${name}`));
const LOST = 'The hosted runner lost communication with the server. Anything in your workflow that terminates the runner process, starves it for CPU/Memory, or blocks its network access can cause this error.';
const bot = actor => actor?.id === 41898282 && actor.login === 'github-actions[bot]' && actor.type === 'Bot';

// The scheduled writer is serialized per repository. Use only its existing
// bot dispatches, never manual runs, candidate logs or workflow-supplied notices.
async function recoverRunner({github, context, group, core, expected, runs, statuses, current, budget}) {
  if (context.eventName !== 'schedule' || statuses.some(s => s.context === RECEIPT)) return;
  const repo = context.repo;
  const selected = rows => expected.map(file => matchingRuns(rows, context, group, file)[0])
    .filter(run => run?.status === 'completed' && run.conclusion !== 'success');
  const failures = selected(runs);
  if (failures.length !== 1) return;
  const run = failures[0];
  if (!TESTS.has(run.path)) return;
  const eligible = item => item?.id === run.id && item.path === run.path &&
    item.status === 'completed' && item.head_sha === group.head && item.head_branch === group.branch &&
    item.head_repository?.full_name === `${repo.owner}/${repo.repo}` &&
    item.repository?.full_name === `${repo.owner}/${repo.repo}` && bot(item.actor) &&
    item.event === 'workflow_dispatch' && item.run_attempt === 1 && item.conclusion === 'failure';
  if (!eligible(run) || !statuses.some(s => s.context === `ci-queue-dispatch/${path.basename(run.path)}` &&
      bot(s.creator) && s.state === 'pending' && /^Queue dispatch attempt [1-3]; base [0-9a-f]{40}\.$/.test(s.description) &&
      Date.parse(s.created_at) <= Date.parse(run.created_at)) || !await budget()) return;

  const {data} = await github.rest.actions.listJobsForWorkflowRunAttempt({
    ...repo, run_id:run.id, attempt_number:1, per_page:100,
  });
  if (!Array.isArray(data.jobs) || data.jobs.length !== data.total_count || data.jobs.some(job =>
    job.run_id !== run.id || job.run_attempt !== 1 || job.head_sha !== group.head || job.status !== 'completed')) return;
  const failed = data.jobs.filter(job => !['success', 'skipped', 'neutral'].includes(job.conclusion));
  if (failed.length !== 1) return;
  const job = failed[0];
  if (!Number.isSafeInteger(job.id) || job.id <= 0 ||
      job.conclusion !== 'failure' || !/^GitHub Actions [0-9]+$/.test(job.runner_name) ||
      !Array.isArray(job.steps) || !job.steps.some(s => s.status === 'in_progress' && s.conclusion === null) ||
      job.steps.some(s => s.conclusion && !['success', 'skipped'].includes(s.conclusion))) return;
  const {data: notes} = await github.rest.checks.listAnnotations({...repo, check_run_id:job.id, per_page:100});
  if (!Array.isArray(notes) || notes.length !== 1 || notes[0].annotation_level !== 'failure' ||
      notes[0].path !== '.github' || notes[0].message !== LOST) return;

  const valid = async () => {
    const live = selected(await queueRuns(github, context, group));
    if (live.length !== 1 || !eligible(live[0])) return false;
    const {data: latest} = await github.rest.actions.getWorkflowRun({...repo, run_id:run.id});
    return eligible(latest) && await current();
  };
  if (!await valid()) return;
  // Reserve first. A lost API response must never create a retry loop.
  await github.rest.repos.createCommitStatus({...repo, sha:group.head, context:RECEIPT, state:'pending',
    description:`Reserved one hosted runner recovery for job ${job.id}.`});
  if (!await valid()) return;
  await github.request('POST /repos/{owner}/{repo}/actions/jobs/{job_id}/rerun',
    {...repo, job_id:job.id, request:{retries:0}});
  core.info(`Requested hosted runner recovery for job ${job.id} on ${group.head}.`);
  return true;
}

module.exports = {recoverRunner};
