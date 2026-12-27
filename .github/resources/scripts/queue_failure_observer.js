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

// Candidate notices are untrusted telemetry. Only fixed labels and validated
// identifiers may reach the summary. No admission code consumes this output.
const paths = new Map([
  ['.github/workflows/e2e-test.yml', 'e2e'],
  ['.github/workflows/kfp-sdk-tests.yml', 'sdk'],
]);
const codes = new Set(['git_transport_early_eof', 'mlflow_fixture_collision',
  'dns_temporary_failure', 'image_service_unavailable']);
const prefix = 'KFP_FAILURE_V1 ';
const positive = n => Number.isSafeInteger(n) && n > 0;
const repo = {owner:'kubeflow', repo:'pipelines'};

function classify(annotations, run, suite) {
  const unknown = {classification:'unknown'};
  const notices = annotations.filter(a => a.annotation_level === 'notice' && a.message?.startsWith(prefix));
  if (annotations.length >= 100 || notices.length !== 1 || notices[0].message.length > 1024) return unknown;
  let data;
  try {
    data = JSON.parse(notices[0].message.slice(prefix.length));
  } catch {
    return unknown;
  }
  const valid = list => Array.isArray(list) && list.length <= codes.size &&
    list.every(code => codes.has(code)) && new Set(list).size === list.length;
  if (data?.version !== 1 || data.sha !== run.head_sha || data.run !== run.id ||
      data.attempt !== run.run_attempt || data.suite !== suite ||
      !valid(data.direct) || !valid(data.ambient) || typeof data.complete !== 'boolean' ||
      !Number.isSafeInteger(data.failed) || data.failed < 0 ||
      !Number.isSafeInteger(data.matched) || data.matched < 0 || data.matched > data.failed ||
      Boolean(data.direct.length) !== Boolean(data.matched)) return unknown;

  const {failed, matched, direct, ambient} = data;
  let classification = 'unknown';
  if (data.complete && failed && matched === failed && direct.length === 1 &&
      ambient.every(code => direct.includes(code))) {
    classification = direct[0] === 'mlflow_fixture_collision' ? 'fixture_defect' : 'possibly_transient';
  } else if (ambient.length || direct.length) {
    classification = 'investigate';
  }
  return {classification, failed, matched, direct, ambient};
}

async function observe(github, run) {
  const queue = /^gh-readonly-queue\/(main|master|release-2\.18)\/pr-([1-9]\d*)-[a-f0-9]{40}$/.exec(run.head_branch);
  const workflow = paths.get(run.path);
  if (!queue || !workflow || run.head_repository?.full_name !== 'kubeflow/pipelines' ||
      !['workflow_dispatch', 'merge_group'].includes(run.event) || run.status !== 'completed' ||
      !['success', 'failure'].includes(run.conclusion) || !positive(run.id) ||
      !positive(run.run_attempt) || !/^[a-f0-9]{40}$/.test(run.head_sha)) return null;

  const result = {event:'queue_failure_observation', branch:queue[1], pr:Number(queue[2]),
    workflow, run:run.id, attempt:run.run_attempt, sha:run.head_sha, outcome:run.conclusion};
  // Preserve a join key for later outcomes without extra API reads on success.
  if (run.conclusion === 'success') return result;

  const {data} = await github.rest.actions.listJobsForWorkflowRunAttempt({
    ...repo, run_id:run.id, attempt_number:run.run_attempt, per_page:100,
  });
  const failures = data.jobs.filter(job => !['success', 'skipped', 'neutral'].includes(job.conclusion));
  result.classification = 'unknown';
  if (!failures.length || failures.length > 8 || data.jobs.length !== data.total_count) return result;
  result.jobs = [];
  for (const job of failures) {
    if (!positive(job.id) || job.head_sha !== run.head_sha || job.run_id !== run.id ||
        job.run_attempt !== run.run_attempt ||
        job.check_run_url !== `https://api.github.com/repos/kubeflow/pipelines/check-runs/${job.id}`) return result;
    const suite = workflow === 'e2e' && job.name.includes('MLflow') ? 'mlflow' : workflow;
    const steps = (job.steps || []).filter(step => step.conclusion === 'failure');
    const expected = suite === 'sdk' ? 'Run SDK Tests' : 'Run Tests';
    let evidence = {classification:'unknown'};
    if (job.conclusion === 'failure' && steps.length === 1 && steps[0].name === expected) {
      const {data: annotations} = await github.rest.checks.listAnnotations({
        ...repo, check_run_id:job.id, per_page:100,
      });
      evidence = classify(annotations, run, suite);
    }
    result.jobs.push({id:job.id, suite, ...evidence});
  }
  const kinds = new Set(result.jobs.map(job => job.classification));
  const signals = new Set(result.jobs.flatMap(job => job.direct || []));
  result.classification = kinds.size === 1 && signals.size <= 1 ?
    result.jobs[0].classification : 'investigate';
  return result;
}

module.exports = {observe};
