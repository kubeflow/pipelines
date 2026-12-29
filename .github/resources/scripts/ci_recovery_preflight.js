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

const {applicable, loadBaseInventory, baseArrivedAt} = require('./ci_expected_workflows');
const {allWorkflowRunsCompleted, currentWorkflowRuns} = require('./ci_check_runs');
const TERMINAL_CHECK_STATES = new Set(['SUCCESS', 'FAILURE', 'SKIPPED', 'NEUTRAL', 'CANCELLED',
  'ACTION_REQUIRED', 'TIMED_OUT', 'STALE', 'STARTUP_FAILURE']);
const SHA = /^[0-9a-f]{40}$/;

// These summaries decide only when to revisit a still-red head. They cannot
// identify the latest required workflow attempt or authorize a status write.
function idleFailedHead(pr, status, now) {
  if (status?.state !== 'failure' || status.creator?.__typename !== 'Bot' ||
      status.creator.login !== 'github-actions' || pr.labels.some(label => label.name === 'ci-passed')) return false;
  if (typeof pr.updated_at !== 'string' || typeof status.createdAt !== 'string') return false;
  const published = Date.parse(status.createdAt);
  const updated = Date.parse(pr.updated_at);
  if (!(updated < published && published <= now - 60 * 60 * 1000)) return false;
  const checks = status.checks;
  if (!Number.isSafeInteger(checks?.checkRunCount) || !Array.isArray(checks.checkRunCountsByState)) return false;
  // Commit statuses such as Tide and queue admission can stay pending until
  // merge. Only actual check runs represent executable work for this hint.
  const seen = new Set();
  let total = 0;
  let failed = false;
  for (const entry of checks.checkRunCountsByState) {
    if (!Number.isSafeInteger(entry?.count) || entry.count < 0 || seen.has(entry.state) ||
        (entry.count > 0 && !TERMINAL_CHECK_STATES.has(entry.state))) return false;
    seen.add(entry.state);
    total += entry.count;
    if (entry.state === 'FAILURE' && entry.count > 0) failed = true;
  }
  return failed && total === checks.checkRunCount;
}

function recoveryPreflight({github, context, root}) {
  // Discovery can only retain an existing non-green result, never publish or
  // authorize success. Share base reads within this sweep; every later sweep
  // and the full publisher independently reads current refs, PRs and attempts.
  const bases = new Map();
  async function baseEvidence(pr, queueAdmission) {
    const development = ['master', 'main'].includes(pr.base.ref);
    // Enabled release queues use the same live policy revision as publication.
    // Frozen release policy could retain a failure for an already-retired lane.
    const livePolicy = development || queueAdmission;
    const key = JSON.stringify([pr.base.ref, livePolicy ? null : pr.base.sha, queueAdmission]);
    if (!bases.has(key)) bases.set(key, (async () => {
      let sha = pr.base.sha;
      if (livePolicy) {
        const {data: ref} = await github.rest.git.getRef({
          ...context.repo, ref: `heads/${pr.base.ref}`,
        });
        if (ref?.ref !== `refs/heads/${pr.base.ref}` || ref.object?.type !== 'commit') {
          throw Error('Invalid recovery base ref');
        }
        sha = ref.object.sha;
      }
      if (!SHA.test(sha || '')) throw Error('Invalid recovery base SHA');
      const {inventory} = await loadBaseInventory({github, ...context.repo,
        pullRequest: pr, baseSha: sha, root, cacheRunId: context.runId});
      const required = inventory.workflows.filter(workflow => {
        const trigger = workflow.pull_request;
        if (!trigger || Object.hasOwn(trigger, 'paths') || Object.hasOwn(trigger, 'paths-ignore') ||
            workflow.disabled_for_migration === true ||
            (development && workflow.path === '.github/workflows/legacy-v2-api-integration-tests.yml')) return false;
        return applicable(trigger, pr.base.ref, []);
      }).map(workflow => workflow.path);
      // Arrival is needed only for development freshness, never queue admission
      // or a frozen release base. Missing provenance falls back to full recovery.
      let arrivedAt = null;
      if (development && !queueAdmission) {
        const arrival = await baseArrivedAt({github, ...context.repo, baseSha: sha, baseRef: pr.base.ref});
        if (arrival.status !== 'arrived') throw Error('Cannot establish recovery base arrival');
        arrivedAt = arrival.arrivedAt;
      }
      return {required, arrivedAt};
    })());
    return bases.get(key);
  }
  return async (pr, status, queueAdmission, deferIdle = false) => {
    // Pending heads need full reconciliation for registration deadlines and
    // failures in path-filtered lanes or external checks. Only an existing
    // failure can remain untouched when a required blocker is still present.
    if (status?.state !== 'failure') return false;
    // A prior status write may have succeeded before label removal failed.
    // Preserve full reconciliation so an informational green cannot linger.
    if (pr.labels?.some(label => label.name === 'ci-passed')) return false;
    try {
      if (!SHA.test(pr.head?.sha || '') || !pr.head?.ref || !pr.head.repo?.full_name ||
          pr.base?.repo?.full_name !== `${context.repo.owner}/${context.repo.repo}`) return false;
      if (deferIdle) {
        return await allWorkflowRunsCompleted({github, ...context.repo, sha: pr.head.sha});
      }
      const {required, arrivedAt} = await baseEvidence(pr, queueAdmission);
      if (!required.length) return false;
      const runs = await currentWorkflowRuns({github, ...context.repo, sha: pr.head.sha, event: 'pull_request'});
      // An endpoint or identity mismatch is not evidence that an expected lane
      // is absent. Active attempts and all ambiguity receive full recovery.
      if (runs.some(run => run.event !== 'pull_request' || run.head_branch !== pr.head.ref ||
          run.head_repository?.full_name !== pr.head.repo.full_name ||
          run.repository?.full_name !== `${context.repo.owner}/${context.repo.repo}` ||
          run.status !== 'completed')) return false;
      let stale = false;
      for (const path of required) {
        const matching = runs.filter(run => run.path === path);
        if (matching.length > 1) return false;
        const run = matching[0];
        if (!run || run.conclusion !== 'success') return true;
        if (arrivedAt !== null && Date.parse(run.created_at) <= arrivedAt) stale = true;
      }
      return stale;
    } catch (_) {
      // This optimization cannot suppress recovery on missing or malformed data.
      return false;
    }
  };
}

module.exports = {recoveryPreflight, idleFailedHead};
