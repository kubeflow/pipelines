// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0
'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const { recover, discover, withQuotaDeferral } = require('./ci_image_recovery');
const head = 'a'.repeat(40),
  base = 'b'.repeat(40),
  merge = 'c'.repeat(40);
const repo = { full_name: 'owner/repo', id: 1 };
const prefix = '.github/workflows/';
const localBase = 'release-2.18';
const consumerPaths = ['e2e-test.yml', 'kfp-webhooks.yml'];

function fixture(release = false) {
  const branch = release ? localBase : 'main';
  const pr = {
    number: 7,
    state: 'open',
    merged: false,
    draft: false,
    labels: [],
    head: { sha: head, ref: 'patch', repo },
    base: { sha: base, ref: branch, repo },
  };
  const ctx = {
    repo: { owner: 'owner', repo: 'repo' },
    payload: { repository: { default_branch: 'main' } },
    eventName: 'schedule',
    runId: 500,
  };
  function run(id, path, conclusion) {
    const helper = release || id === 10 ? 'image-builds.yml' : 'shared-ci-images-ready.yml';
    return {
      id,
      workflow_id: id + 100,
      run_attempt: 1,
      repository: repo,
      head_repository: repo,
      head_sha: head,
      head_branch: 'patch',
      event: 'pull_request',
      status: 'completed',
      conclusion,
      path: prefix + path,
      pull_requests: [],
      created_at: '2026-11-01T00:00:00Z',
      referenced_workflows: [
        { sha: merge, ref: 'refs/pull/7/merge', path: repo.full_name + '/' + prefix + helper + '@' + merge },
      ],
    };
  }
  const runs = [
    ...(release ? [] : [run(10, 'ci-images.yml', 'success')]),
    ...consumerPaths.map((p, i) => run(20 + i, p, 'failure')),
  ];
  function identity(id) {
    return {
      version: 1,
      repository: repo.full_name,
      repository_id: 1,
      event: 'pull_request',
      ref: 'refs/pull/7/merge',
      source_sha: merge,
      run_id: id,
      run_attempt: 1,
      pr: {
        number: 7,
        head_repository: repo.full_name,
        head_repository_id: 1,
        base_repository: repo.full_name,
        base_repository_id: 1,
        base_sha: base,
        base_ref: branch,
        head_sha: head,
      },
    };
  }
  const jobs = new Map(),
    annotations = new Map();
  for (const c of runs.filter((r) => r.id !== 10)) {
    const id = c.id * 1000;
    jobs.set(c.id, [
      {
        id,
        run_id: c.id,
        run_attempt: 1,
        head_sha: head,
        conclusion: 'failure',
        status: 'completed',
        steps: [{ name: 'Deploy', conclusion: 'failure' }],
      },
    ]);
    const signal = release
      ? { version: 1, reason: 'missing', run_id: c.id, run_attempt: 1, artifact_name: 'driver', artifact_id: null }
      : {
          version: 1,
          reason: 'missing',
          producer: identity(10),
          consumer: identity(c.id),
          architecture: 'amd64',
          artifact_name: 'ci-images-amd64-attempt-1',
          artifact_id: null,
        };
    annotations.set(id, [
      {
        title: release ? 'KFP run-local image artifact unavailable' : 'KFP shared image artifact unavailable',
        path: release ? prefix + 'image-builds.yml' : '.github/resources/scripts/shared_ci_images.py',
        annotation_level: 'failure',
        message: JSON.stringify(signal),
      },
    ]);
  }
  const f = {
    ctx,
    runs,
    jobs,
    annotations,
    pr,
    mutations: [],
    receipts: new Map(),
    warnings: [],
    notices: [],
    lists: [],
    artifacts: new Map(),
    quota: { limit: 15000, remaining: 14000, reset: 1796000000 },
    now: Date.now(),
  };
  const list = (items, k) => ({ data: { total_count: items.length, [k]: items } });
  function artifact(id, name, sourcerun) {
    return {
      id,
      name,
      expired: false,
      size_in_bytes: 20,
      workflow_run: { id: sourcerun, head_sha: head, repository_id: 1, head_repository_id: 1 },
    };
  }
  f.artifact = artifact;
  const github = {
    paginate: async () => f.timeline || [],
    rest: {
      issues: { listEventsForTimeline: 'timeline' },
      pulls: { get: async () => ({ data: f.pr, headers: f.quotaHeaders }) },
      repos: {
        createCommitStatus: async (o) => {
          f.mutations.push(['reserve', o.context]);
          f.receipts.set(o.context, {
            context: o.context,
            state: 'SUCCESS',
            description: o.description,
            targetUrl: o.target_url,
            creator: { __typename: 'Bot', login: 'github-actions' },
          });
          if (f.afterReceipt) f.afterReceipt();
        },
      },
      actions: {
        reRunWorkflow: async ({ run_id }) => {
          f.mutations.push(['post', run_id]);
          if (f.postError) throw f.postError;
        },
      },
    },
    graphql: async (_query, { sha, name }) => ({
      repository: { object: { oid: sha, status: { context: f.receipts.get(name) || null } } },
    }),
    request: async (route, p) => {
      if (route.endsWith('/rate_limit')) return { data: { resources: { core: f.quota } } };
      if (route.endsWith('/actions/runs')) return list(runs, 'workflow_runs');
      if (route.includes('/workflows/{workflow_id}'))
        return list(
          runs.filter((r) => r.workflow_id === p.workflow_id).map((r) => f.peer?.(r) ?? r),
          'workflow_runs',
        );
      if (route.endsWith('/attempts/{attempt_number}'))
        return {
          data: {
            id: p.run_id,
            run_attempt: p.attempt_number,
            path: prefix + 'ci-image-recovery.yml',
            head_branch: 'main',
            event: 'schedule',
            repository: repo,
          },
        };
      if (route.endsWith('/jobs')) return list(jobs.get(p.run_id) || [], 'jobs');
      if (route.endsWith('/annotations')) return { data: annotations.get(p.check_run_id) || [] };
      if (route.endsWith('/artifacts')) {
        f.lists.push(p.run_id);
        return list(f.artifacts.get(p.run_id) || [], 'artifacts');
      }
      if (route.endsWith('/{run_id}')) return { data: runs.find((r) => r.id === p.run_id) };
      throw new Error('Unexpected ' + route);
    },
  };
  const core = {
    info: () => {},
    notice: (s, o) => f.notices.push({ message: s, ...o, annotation_level: 'notice' }),
    warning: (s) => f.warnings.push(s),
  };
  f.go = () => recover({ github, context: ctx, core, number: 7, head, now: () => f.now, controllerAttempt: 1 });
  f.rebuilt = () => {
    runs[0].run_attempt = 2;
    f.artifacts.set(
      10,
      ['ci-image-source', 'argo-manifests', 'ci-images-amd64', 'runtime-base-images'].map((n, i) =>
        artifact(100 + i, n + '-attempt-2', 10),
      ),
    );
  };
  return f;
}

test('two failed consumers share one producer rebuild and each reruns once after all new artifacts exist', async () => {
  const f = fixture();
  await f.go();
  await f.go();
  assert.deepEqual(
    f.mutations.filter((m) => m[0] === 'post'),
    [['post', 10]],
  );
  f.rebuilt();
  const old = f.artifacts.get(10).pop();
  await f.go();
  assert.equal(f.mutations.length, 2);
  f.artifacts.get(10).push(old);
  f.lists = [];
  await f.go();
  await f.go();
  assert.deepEqual(f.lists, [10, 10]);
  assert.deepEqual(
    f.mutations.filter((m) => m[0] === 'post'),
    [
      ['post', 10],
      ['post', 20],
      ['post', 21],
    ],
  );
});
test('a reserved rebuild does not prevent replaying a sibling with replacements', async () => {
  const f = fixture();
  await f.go();
  f.rebuilt();
  const annotation = f.annotations.get(20000)[0];
  const signal = JSON.parse(annotation.message);
  signal.producer.run_attempt = 2;
  signal.artifact_name = 'driver-attempt-2';
  annotation.message = JSON.stringify(signal);
  f.mutations = [];
  await f.go();
  assert.deepEqual(f.mutations, [['reserve', 'ci-image-recovery/consumer/21'], ['post', 21]]);
});

test('a newer attempt in the workflow peer list invalidates recovery', async () => {
  for (const afterReservation of [false, true]) {
    const f = fixture();
    f.peer = (run) =>
      run.id === 10 && (!afterReservation || f.mutations.length)
        ? { ...run, run_attempt: run.run_attempt + 1 }
        : run;
    await f.go();
    assert.deepEqual(f.mutations, afterReservation ? [['reserve', 'ci-image-recovery/producer/10']] : []);
  }
});

test('head movement after a reservation prevents the mutation', async () => {
  const f = fixture();
  f.afterReceipt = () => {
    f.pr.head.sha = 'd'.repeat(40);
  };
  await f.go();
  assert.equal(f.mutations.length, 1);
  assert.equal(f.mutations[0][0], 'reserve');
  assert.ok(f.warnings.some((s) => s.includes('Reserved producer run 10 is no longer eligible')));
});
test('quota headers on the initial PR read defer before listing artifacts', async () => {
  const f = fixture();
  f.quotaHeaders = { 'x-ratelimit-limit': '15000', 'x-ratelimit-remaining': '825' };
  await f.go();
  assert.deepEqual(f.lists, []);
  assert.deepEqual(f.mutations, []);
  assert.match(f.warnings[0], /quota/);
});

test('low quota defers without reserving on small and installation pools', async () => {
  for (const [limit, remaining] of [
    [1000, 200],
    [15000, 825],
  ]) {
    const f = fixture();
    Object.assign(f.quota, { limit, remaining });
    await f.go();
    assert.deepEqual(f.mutations, []);
    assert.match(f.warnings[0], /REST core quota resets/);
    f.quota.remaining = limit;
    await f.go();
    assert.deepEqual(f.mutations.at(-1), ['post', 10]);
  }
});
test('a post-reservation quota refusal resumes after reset, an ambiguous response does not', async () => {
  for (const quota of [true, false]) {
    const f = fixture();
    f.postError = quota
      ? Object.assign(new Error('quota'), { status: 429, response: { headers: { 'retry-after': '600' } } })
      : new Error('network');
    if (quota) await f.go();
    else await assert.rejects(f.go(), /network/);
    assert.equal(f.notices.length, Number(quota));
    f.jobs.set(500, [{ id: 999, name: 'Recover PR 7', status: 'completed', run_id: 500, run_attempt: 1 }]);
    f.annotations.set(999, f.notices);
    delete f.postError;
    f.ctx.runId++;
    await f.go();
    assert.equal(f.mutations.length, 2);
    f.now += 600001;
    await f.go();
    assert.equal(f.mutations.length, quota ? 4 : 2);
  }
});
test('unrelated assertions, fake source and present artifacts cannot trigger a full rebuild', async () => {
  for (const kind of ['assertion', 'checkout', 'present', 'mixed', 'hold', 'retarget']) {
    const f = fixture();
    f.runs.pop();
    const job = f.jobs.get(20)[0];
    if (kind === 'assertion') job.steps[0].name = 'Run test cases';
    if (kind === 'checkout') {
      const ref = f.runs[1].referenced_workflows[0];
      ref.sha = 'd'.repeat(40);
      ref.path = ref.path.replace('@' + merge, '@' + ref.sha);
    }
    if (kind === 'present') f.artifacts.set(10, [f.artifact(123, 'ci-images-amd64-attempt-1', 10)]);
    if (kind === 'mixed')
      f.jobs.get(20).push({ ...job, id: 99, steps: [{ name: 'Run assertions', conclusion: 'failure' }] });
    if (kind === 'retarget') f.timeline = [{ event: 'base_ref_changed', created_at: '2026-12-01T00:00:00Z' }];
    if (kind === 'hold') f.pr.labels = [{ name: 'do-not-merge/hold' }];
    await f.go();
    assert.deepEqual(f.mutations, [], kind);
  }
});
test('release rebuilds the failed local run and never uses another run’s artifact', async () => {
  const f = fixture(true);
  f.artifacts.set(20, [f.artifact(11, 'driver', 20)]);
  await f.go();
  await f.go();
  assert.deepEqual(
    f.mutations.filter((m) => m[0] === 'post'),
    [['post', 21]],
  );
});
test('scheduled red-head selection is bounded and rotates without ordinary pending work', async () => {
  const rows = Array.from({ length: 29 }, (_, i) => ({
    number: i + 1,
    headRefOid: head,
    baseRefName: 'main',
    commits: { nodes: [{ commit: { oid: head, statusCheckRollup: { state: i % 3 ? 'FAILURE' : 'PENDING' } } }] },
  }));
  const github = {
    graphql: async () => ({ repository: { pullRequests: { nodes: rows, pageInfo: { hasNextPage: false } } } }),
  };
  const context = { eventName: 'schedule', repo: { owner: 'owner', repo: 'repo' }, payload: {} };
  const seen = new Set();
  for (let i = 0; i < 3; i++) {
    const selected = await discover({ github, context, now: () => i * 3600000 });
    assert.equal(selected.length, 8);
    selected.forEach((p) => seen.add(p.number));
  }
  assert.deepEqual(
    [...seen].sort((a, b) => a - b),
    rows.filter((_, i) => i % 3).map((pr) => pr.number),
  );
});
test('ordinary permission errors surface and quota read failures defer', async () => {
  const core = { warning: () => {} };
  const fail = (status) => () => {
    throw Object.assign(new Error('read error'), { status });
  };
  assert.deepEqual(await withQuotaDeferral({ core }, fail(429)), []);
  await assert.rejects(withQuotaDeferral({ core }, fail(403)), /read error/);
});

test('expired evidence survives deletion before rebuild and before consumer replay', async () => {
  for (const release of [false, true]) {
    for (const deleted of [false, true]) {
      const f = fixture(release);
      f.runs.pop();
      const producerId = release ? 20 : 10;
      const annotation = f.annotations.get(20000)[0];
      const signal = { ...JSON.parse(annotation.message), reason: 'expired', artifact_id: 71 };
      annotation.message = JSON.stringify(signal);
      const expired = { ...f.artifact(71, signal.artifact_name, producerId), expired: true };
      f.artifacts.set(producerId, deleted ? [] : [expired]);
      await f.go();
      assert.deepEqual(f.mutations.at(-1), ['post', producerId]);
      if (!release) {
        f.rebuilt();
        await f.go();
        assert.deepEqual(f.mutations.at(-1), ['post', 20]);
      }
    }
  }
});

test('Python client diagnostic failure is recoverable only after deployment failed and tests were skipped', async () => {
  for (const [workflow, deploy, tests, eligible] of [
    ['kfp-sdk-client-tests.yml', 'failure', 'skipped', true],
    ['kfp-sdk-client-tests.yml', 'failure', 'failure', false],
    ['kfp-sdk-client-tests.yml', 'success', 'skipped', false],
    ['e2e-test.yml', 'failure', 'skipped', false],
  ]) {
    const f = fixture();
    f.runs.pop();
    f.runs[1].path = prefix + workflow;
    f.jobs.get(20)[0].steps = [
      { name: 'Deploy', conclusion: deploy },
      { name: 'Run tests', conclusion: tests },
      { name: 'Collect failed logs', conclusion: 'failure' },
    ];
    await f.go();
    assert.equal(f.mutations.some(([action]) => action === 'post'), eligible);
  }
});

test('fail-fast cancellation permits recovery only alongside a verified image failure', async () => {
  for (const scenario of [
    'fail-fast',
    'failed step',
    'only cancelled',
    'wrong attempt',
    'missing steps',
    'never started',
    'timed out',
    'unverified failure',
  ]) {
    const f = fixture();
    f.runs.pop();
    const jobs = f.jobs.get(20);
    const sibling = {
      ...jobs[0],
      id: 99,
      conclusion: 'cancelled',
      steps: [{ name: 'Deploy', conclusion: 'cancelled' }],
    };
    if (scenario === 'failed step') sibling.steps[0].conclusion = 'failure';
    if (scenario === 'only cancelled') jobs.pop();
    if (scenario === 'wrong attempt') sibling.run_attempt++;
    if (scenario === 'missing steps') delete sibling.steps;
    if (scenario === 'never started') sibling.steps = [];
    if (scenario === 'timed out') sibling.conclusion = 'timed_out';
    if (scenario === 'unverified failure') jobs.push({ ...jobs[0], id: 98 });
    jobs.push(sibling);
    await f.go();
    if (scenario === 'failed step') {
      assert.ok(f.warnings.some((s) => s.includes('cancelled job 99 contains a failed step')));
    }
    if (scenario === 'fail-fast' || scenario === 'never started') {
      assert.deepEqual(f.mutations.filter(([kind]) => kind === 'post'), [['post', 10]]);
    } else {
      assert.deepEqual(f.mutations, [], scenario);
    }
  }
});

test('upgrade image download recovers verified artifact loss only', async () => {
  for (const [workflow, extraFailure, annotated, expected] of [
    ['upgrade-test.yml', false, true, true],
    ['upgrade-test.yml', false, false, false],
    ['upgrade-test.yml', true, true, false],
    ['e2e-test.yml', false, true, false],
  ]) {
    const f = fixture();
    f.runs.pop();
    f.runs[1].path = prefix + workflow;
    const job = f.jobs.get(20)[0];
    job.steps = [{ name: 'Download and verify the target images', conclusion: 'failure' }];
    if (extraFailure) job.steps.push({ name: 'Run tests', conclusion: 'failure' });
    if (!annotated) {
      f.annotations.set(job.id, []);
    } else {
      const signal = f.annotations.get(job.id)[0];
      const data = JSON.parse(signal.message);
      data.artifact_name = 'runtime-base-images-attempt-1';
      signal.message = JSON.stringify(data);
    }
    await f.go();
    if (!expected) {
      assert.deepEqual(f.mutations, []);
      continue;
    }
    const reruns = () => f.mutations.filter(([action]) => action === 'post').map(([, id]) => id);
    assert.deepEqual(reruns(), [10]);
    f.rebuilt();
    await f.go();
    await f.go();
    assert.deepEqual(reruns(), [10, 20]);
  }
});
