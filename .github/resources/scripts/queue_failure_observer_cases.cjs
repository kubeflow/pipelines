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

const assert = require('node:assert/strict');
const {observe} = require('./queue_failure_observer');
const run = {
  id:123, run_attempt:2, head_sha:'a'.repeat(40), event:'workflow_dispatch',
  head_repository:{full_name:'kubeflow/pipelines'}, status:'completed', conclusion:'failure',
  head_branch:'gh-readonly-queue/main/pr-7-' + 'b'.repeat(40), path:'.github/workflows/e2e-test.yml',
};
const job = {
  id:31, run_id:123, run_attempt:2, head_sha:run.head_sha, name:'MLflow Tests',
  steps:[{name:'Run Tests', conclusion:'failure'}], conclusion:'failure',
  check_run_url:'https://api.github.com/repos/kubeflow/pipelines/check-runs/31',
};
const record = {
  version:1, run:123, attempt:2, sha:run.head_sha, suite:'mlflow',
  failed:1, matched:1, complete:true, direct:['git_transport_early_eof'], ambient:[],
};
const notice = data => ({annotation_level:'notice', message:'KFP_FAILURE_V1 '+JSON.stringify(data)});

function client(notices, jobs = [job]) {
  return {rest:{
    actions:{listJobsForWorkflowRunAttempt:async options => {
      assert.equal(options.run_id, run.id);
      assert.equal(options.attempt_number, run.run_attempt);
      return {data:{jobs, total_count:jobs.length}};
    }},
    checks:{listAnnotations:async options => {
      assert.equal(options.check_run_id, job.id);
      return {data:notices};
    }},
  }};
}

async function test() {
  const normal = client([notice(record)]);
  assert.equal((await observe(normal, run)).classification, 'possibly_transient');
  const collision = client([notice({...record, direct:['mlflow_fixture_collision']})]);
  const observed = await observe(collision, run);
  assert.equal(observed.jobs[0].classification, 'fixture_defect');
  assert.equal(observed.classification, 'fixture_defect');
  for (const change of [{event:'pull_request'}, {path:'other'}, {head_branch:'main'},
    {head_repository:{full_name:'fork/pipelines'}}]) {
    assert.equal(await observe({}, {...run, ...change}), null);
  }
  assert.equal((await observe({}, {...run, conclusion:'success'})).outcome, 'success');
  for (const notices of [[], [notice(record), notice(record)],
    [{annotation_level:'notice', message:'KFP_FAILURE_V1 {'}],
    ...[{run:124}, {sha:'b'.repeat(40)}, {attempt:1}, {suite:'sdk'}, {direct:['private-data']},
      {failed:0}, {matched:2}, {version:2}].map(change => [notice({...record, ...change})])]) {
    const result = await observe(client(notices), run);
    assert.equal(result.classification, 'unknown');
    assert.ok(!JSON.stringify(result).includes('private-data'));
  }
  for (const change of [{id:32}, {head_sha:'c'.repeat(40)}, {run_id:999}, {run_attempt:1}, {steps:[]}]) {
    assert.equal((await observe(client([notice(record)], [{...job, ...change}]), run)).classification, 'unknown');
  }
  for (const change of [{failed:2}, {complete:false}, {ambient:['dns_temporary_failure']},
    {matched:0, direct:[], ambient:['mlflow_fixture_collision']}]) {
    assert.equal((await observe(client([notice({...record, ...change})]), run)).classification, 'investigate');
  }
  const cancelled = {...job, id:32, check_run_url:job.check_run_url.replace('/31','/32'), conclusion:'cancelled'};
  assert.equal((await observe(client([notice(record)], [job, cancelled]), run)).classification, 'investigate');
  const sdk = client([notice({...record, suite:'sdk'})], [{...job, name:'sdk-tests',
    steps:[{name:'Run SDK Tests', conclusion:'failure'}]}]);
  assert.equal((await observe(sdk, {...run, path:'.github/workflows/kfp-sdk-tests.yml'})).classification,
    'possibly_transient');
}
test().catch(error => {console.error(error); process.exitCode = 1;});
