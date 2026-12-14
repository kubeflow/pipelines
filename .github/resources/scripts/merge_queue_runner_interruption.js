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

const RECEIPT = 'ci-queue-runner-recovery';
const TESTS = new Set(['e2e-test.yml', 'e2e-test-frontend.yml', 'api-server-tests.yml',
  'kfp-kubernetes-native-migration-tests.yaml', 'kfp-sdk-tests.yml', 'presubmit-backend.yml']
  .map(name => `.github/workflows/${name}`));
const bot = actor => actor?.id === 41898282 && actor.login === 'github-actions[bot]' && actor.type === 'Bot';

// Three five-minute sweep intervals for recovery and one additional minute
// for a request in flight. Start when the final job finishes, since GitHub
// cannot rerun an interrupted matrix job while a sibling is still running.
const RETRY_WINDOW_MS = 15 * 60_000;
const HANDOFF_MS = 60_000;

async function interruptedJob(github, repo, group, run) {
  if (!TESTS.has(run.path) || run.event !== 'workflow_dispatch' || !bot(run.actor) ||
      run.run_attempt !== 1 || run.status !== 'completed' || run.conclusion !== 'failure') return;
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
  let completed = 0;
  for (const {completed_at} of data.jobs) {
    const time = Date.parse(completed_at);
    if (!Number.isFinite(time) || new Date(time).toISOString().replace('.000Z', 'Z') !== completed_at) return;
    completed = Math.max(completed, time);
  }
  return {id: job.id, completed, deadline: completed + RETRY_WINDOW_MS};
}

// Only the scheduled writer can reserve a retry, and it must do so before
// the deadline. Check its exact attempt after the grace period, before the
// publisher's final read of the failed run. A later writer rerun is unrelated.
async function recoveryPending(github, repo, group, job, now, core) {
  if (now < job.completed) return false;
  if (now < job.deadline + HANDOFF_MS) return true;

  try {
    const statuses = await github.paginate(github.rest.repos.listCommitStatusesForRef,
      {...repo, ref:group.head, per_page:100});
    const receipt = statuses.find(s => s.context === RECEIPT && bot(s.creator) && s.state === 'pending');
    const match = /^Reserved recovery for job ([1-9]\d*) by run ([1-9]\d*) attempt ([1-9]\d*)\.$/.exec(receipt?.description);
    if (!match || match[1] !== String(job.id)) return false;
    const runId = Number(match[2]);
    const attempt = Number(match[3]);
    if (!Number.isSafeInteger(runId) || !Number.isSafeInteger(attempt)) return false;
    const {data: writer} = await github.rest.actions.getWorkflowRunAttempt({
      ...repo, run_id:runId, attempt_number:attempt,
    });
    if (writer.id !== runId || writer.run_attempt !== attempt || writer.event !== 'schedule' ||
        writer.repository?.full_name !== `${repo.owner}/${repo.repo}` ||
        !['.github/workflows/merge-queue-recovery.yml', '.github/workflows/ci-checks.yml'].includes(writer.path)) {
      return false;
    }
    return writer.status !== 'completed';
  } catch {
    // Do not evict a candidate on an inconclusive lookup. A newer attempt
    // still takes precedence, and the next sweep repeats this check.
    core.warning('Cannot verify hosted runner recovery ownership. Rechecking on the next sweep.');
    return true;
  }
}

module.exports = {bot, interruptedJob, RECEIPT, recoveryPending};
