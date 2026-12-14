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

module.exports = {bot, interruptedJob, HANDOFF_MS};
