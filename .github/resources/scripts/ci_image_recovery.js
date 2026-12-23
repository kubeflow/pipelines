// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0
'use strict';

const { freshAfter } = require('./ci_passed');

const PRODUCER = '.github/workflows/ci-images.yml';
const CONTROLLER = '.github/workflows/ci-image-recovery.yml';
const COMMON = [
  'api-server-tests.yml',
  'e2e-test-frontend.yml',
  'e2e-test.yml',
  'kfp-kubernetes-native-migration-tests.yaml',
  'kfp-sdk-client-tests.yml',
  'kfp-webhooks.yml',
  'tensorboard-acceptance.yml',
  'upgrade-test.yml',
];
const shared = new Set([...COMMON, 'arm64-presubmit.yml'].map((path) => '.github/workflows/' + path));
const local = new Set(
  [...COMMON, 'integration-tests-v1.yml', 'legacy-v2-api-integration-tests.yml'].map(
    (path) => '.github/workflows/' + path,
  ),
);
const LOCAL_IMAGES = new Set([
  'apiserver',
  'persistenceagent',
  'scheduledworkflow',
  'launcher',
  'driver',
  'frontend',
  'metadata-writer',
  'profile-controller',
  'viewer-crd-controller',
  'visualization-server',
  'tensorboard',
  'cache-deployer',
  'cache-server',
  'metadata-envoy',
  'runtime-base-images',
]);
const SHA = /^[0-9a-f]{40}$/;
const integer = (n) => Number.isSafeInteger(n) && n > 0;
const repoName = (context) => context.repo.owner + '/' + context.repo.repo;
const branches = new Set(['main', 'release-2.18']);
const title = (release) =>
  release ? 'KFP run-local image artifact unavailable' : 'KFP shared image artifact unavailable';

function active(pr, context, number, head) {
  return (
    pr?.number === number &&
    pr.state === 'open' &&
    !pr.draft &&
    !pr.merged &&
    SHA.test(head) &&
    pr.head?.sha === head &&
    integer(pr.head.repo?.id) &&
    integer(pr.base?.repo?.id) &&
    pr.base.repo.full_name === repoName(context) &&
    branches.has(pr.base.ref) &&
    !pr.labels.some(
      (label) =>
        ['do-not-merge', 'needs-rebase', 'needs-ok-to-test'].includes(label.name) ||
        label.name.startsWith('do-not-merge/'),
    )
  );
}

function checkout(run) {
  // GitHub frequently omits pull_requests even for Dependabot. Local reusable
  // workflows carry the server-resolved PR merge ref and immutable checkout SHA.
  const helper =
    run.path === PRODUCER ||
    run.referenced_workflows?.some((w) =>
      w.path?.startsWith(run.repository?.full_name + '/.github/workflows/image-builds.yml@'),
    )
      ? 'image-builds.yml'
      : 'shared-ci-images-ready.yml';
  const refs =
    run.referenced_workflows?.filter(
      (w) =>
        SHA.test(w.sha) &&
        w.path === run.repository?.full_name + '/.github/workflows/' + helper + '@' + w.sha &&
        /^refs\/pull\/[1-9]\d*\/merge$/.test(w.ref),
    ) || [];
  if (refs.length !== 1) return null;
  return { number: Number(refs[0].ref.split('/')[2]), sha: refs[0].sha };
}

function matchesRun(run, pr) {
  const links = run?.pull_requests;
  return (
    integer(run?.id) &&
    integer(run.run_attempt) &&
    run.event === 'pull_request' &&
    run.head_sha === pr.head.sha &&
    run.head_branch === pr.head.ref &&
    run.repository?.id === pr.base.repo.id &&
    run.repository.full_name === pr.base.repo.full_name &&
    run.head_repository?.id === pr.head.repo.id &&
    run.head_repository.full_name === pr.head.repo.full_name &&
    checkout(run)?.number === pr.number &&
    Array.isArray(links) &&
    (links.length === 0 ||
      (links.length === 1 &&
        links[0].number === pr.number &&
        links[0].base?.ref === pr.base.ref &&
        links[0].head?.sha === pr.head.sha))
  );
}

function latest(runs, pr) {
  const byPath = new Map();
  for (const run of runs.filter((run) => matchesRun(run, pr))) {
    if (!byPath.has(run.path) || byPath.get(run.path).id < run.id) byPath.set(run.path, run);
  }
  return byPath;
}

function identityMatches(id, run, pr, attempt) {
  return (
    id?.version === 1 &&
    id.repository === pr.base.repo.full_name &&
    id.repository_id === pr.base.repo.id &&
    id.event === 'pull_request' &&
    id.ref === `refs/pull/${pr.number}/merge` &&
    SHA.test(id.source_sha) &&
    id.run_id === run.id &&
    id.run_attempt === attempt &&
    id.pr?.number === pr.number &&
    id.pr.base_repository === pr.base.repo.full_name &&
    id.pr.base_repository_id === pr.base.repo.id &&
    id.pr.head_repository === pr.head.repo.full_name &&
    id.pr.head_repository_id === pr.head.repo.id &&
    id.pr.head_sha === pr.head.sha &&
    id.pr.base_ref === pr.base.ref &&
    SHA.test(id.pr.base_sha) &&
    id.source_sha === checkout(run)?.sha
  );
}

function needsTensorBoard(path) {
  return ['arm64-presubmit.yml', 'tensorboard-acceptance.yml', 'e2e-test-frontend.yml'].some(
    (name) => path === '.github/workflows/' + name,
  );
}

function validSignal(signal, release, consumer, producer, pr) {
  if (
    signal?.version !== 1 ||
    !['missing', 'expired'].includes(signal.reason) ||
    !(integer(signal.artifact_id) || (signal.reason === 'missing' && signal.artifact_id === null))
  )
    return false;
  if (release)
    return (
      signal.run_id === consumer.id &&
      signal.run_attempt === consumer.run_attempt &&
      LOCAL_IMAGES.has(signal.artifact_name) &&
      (signal.artifact_name !== 'tensorboard' || needsTensorBoard(consumer.path))
    );
  const attempt = signal.producer?.run_attempt;
  if (
    !producer ||
    !integer(attempt) ||
    attempt > producer.run_attempt ||
    !identityMatches(signal.consumer, consumer, pr, consumer.run_attempt) ||
    !identityMatches(signal.producer, producer, pr, attempt) ||
    signal.consumer.source_sha !== signal.producer.source_sha ||
    signal.consumer.pr.base_sha !== signal.producer.pr.base_sha
  )
    return false;
  const arch = consumer.path.endsWith('/arm64-presubmit.yml') ? 'arm64' : 'amd64';
  if (arch !== signal.architecture) return false;
  const names = [
    'apiserver',
    'scheduledworkflow',
    'persistenceagent',
    'frontend',
    'viewer-crd-controller',
    'driver',
    'launcher',
  ].map((name) => name + (arch === 'arm64' ? '-arm64' : ''));
  if (arch === 'amd64') names.push('runtime-base-images');
  if (needsTensorBoard(consumer.path)) names.push('tensorboard' + (arch === 'arm64' ? '-arm64' : ''));
  names.push('ci-images-' + arch);
  return names.some((name) => signal.artifact_name === name + '-attempt-' + attempt);
}

function unavailable(signal, artifacts) {
  const named = artifacts.filter((a) => a.name === signal.artifact_name);
  if (!named.length) return !artifacts.some((a) => a.id === signal.artifact_id);
  return signal.reason === 'expired' && named.length === 1 && named[0].id === signal.artifact_id && named[0].expired === true;
}

function lowQuota(limit, remaining) {
  return Number.isSafeInteger(limit) && limit > 0 && Number.isSafeInteger(remaining) &&
    remaining < Math.max(100, Math.ceil(limit / 4));
}

function resetAt(error, now) {
  const headers = error?.response?.headers || {};
  if (
    error?.status !== 429 &&
    !(
      error?.status === 403 &&
      (headers['x-ratelimit-remaining'] === '0' ||
        headers['retry-after'] ||
        /(?:secondary |API )rate limit/i.test(error.message))
    )
  )
    return null;
  const reset = Number(headers['x-ratelimit-reset']) * 1000;
  const retry = Number(headers['retry-after']);
  return Math.max(now + (retry > 0 ? retry * 1000 : 60000), Number.isFinite(reset) ? reset : 0);
}

async function page(github, route, params, key) {
  const items = [];
  for (let n = 1; n <= 10; n++) {
    const { data } = await github.request(route, { ...params, per_page: 100, page: n });
    const rows = key ? data?.[key] : data;
    if (!Array.isArray(rows) || (key && (!Number.isSafeInteger(data.total_count) || data.total_count > 1000))) break;
    items.push(...rows);
    if (key ? items.length === data.total_count : rows.length < 100) return items;
    if (rows.length < 100) break;
  }
  throw new Error('Incomplete GitHub evidence for ' + route);
}

async function discover({ github, context, now = Date.now }) {
  const payload = context.payload;
  if (context.eventName === 'workflow_run') {
    const run = payload.workflow_run;
    if (
      run.event !== 'pull_request' ||
      run.repository?.full_name !== repoName(context) ||
      !(run.path === PRODUCER ? run.run_attempt > 1 : run.conclusion === 'failure') ||
      ![PRODUCER, ...shared, ...local].includes(run.path) ||
      !SHA.test(run.head_sha)
    )
      return [];
    // The workflow_run webhook may omit reusable workflow details.
    const number =
      run.pull_requests?.length === 1
        ? run.pull_requests[0].number
        : checkout((await github.request(runRoute, { ...context.repo, run_id: run.id })).data)?.number;
    return integer(number) ? [{ number, head: run.head_sha }] : [];
  }
  if (context.eventName === 'workflow_dispatch') {
    const number = Number(payload.inputs?.pr_number);
    if (!integer(number)) throw new Error('A valid PR number is required.');
    const { data: pr } = await github.rest.pulls.get({ ...context.repo, pull_number: number });
    return active(pr, context, number, pr.head?.sha) ? [{ number, head: pr.head.sha }] : [];
  }
  if (context.eventName !== 'schedule') return [];
  // Rotate through red heads to catch dropped events, including those which
  // disappeared before any receipt existed. Limit the matrix and its API load.
  const targets = [];
  let cursor = null;
  do {
    const result = await github.graphql(
      `query ImageRecoveryTargets($owner:String!,$repo:String!,$cursor:String){
      repository(owner:$owner,name:$repo){pullRequests(first:100,states:OPEN,after:$cursor){
        pageInfo{hasNextPage endCursor} nodes{number isDraft baseRefName headRefOid
          commits(last:1){nodes{commit{oid statusCheckRollup{state}}}}}
      }}}`,
      { ...context.repo, cursor },
    );
    const prs = result.repository.pullRequests;
    for (const pr of prs.nodes) {
      const head = pr.commits.nodes[0]?.commit;
      if (
        !pr.isDraft &&
        branches.has(pr.baseRefName) &&
        SHA.test(pr.headRefOid) &&
        head?.oid === pr.headRefOid &&
        ['FAILURE', 'ERROR'].includes(head.statusCheckRollup?.state)
      )
        targets.push({ number: pr.number, head: pr.headRefOid });
    }
    cursor = prs.pageInfo.hasNextPage ? prs.pageInfo.endCursor : null;
  } while (cursor);
  targets.sort((a, b) => a.number - b.number);
  const offset = (Math.floor(now() / 3600000) * 8) % (targets.length || 1);
  return targets.slice(offset).concat(targets.slice(0, offset)).slice(0, 8);
}

const STEPS = new Set([
  'Resolve required image artifacts once for all consumer jobs',
  'Verify branch image artifacts',
  'Deploy',
  'Deploy KFP',
  'Deploy from Branch',
  'Deploy the CI candidate in place',
  'Deploy same-run candidate images',
  'Roll out same-run candidate images with writers running',
  'Run ./.github/actions/deploy',
  'Run ./.github/actions/profile-upgrade',
  'Download verified shared ARM images',
  'Download verified shared ARM TensorBoard image',
]);

const endpoint = (suffix) => 'GET /repos/{owner}/{repo}' + suffix;
const runRoute = endpoint('/actions/runs/{run_id}');
const jobsRoute = runRoute + '/attempts/{attempt_number}/jobs';
const annotationRoute = endpoint('/check-runs/{check_run_id}/annotations');

function imageFailureSteps(steps, path) {
  if (!Array.isArray(steps)) return false;
  const failed = steps.filter((step) => step.conclusion === 'failure');
  const recognized = (step) => STEPS.has(step.name) ||
    (path === '.github/workflows/upgrade-test.yml' && step.name === 'Download and verify the target images');
  if (!failed.some(recognized)) return false;
  // The Python client workflow explicitly exits 1 after collecting deployment logs.
  const diagnostic = path === '.github/workflows/kfp-sdk-client-tests.yml' &&
    failed.some((step) => step.name === 'Deploy') &&
    steps.some((step) => step.name === 'Run tests' && step.conclusion === 'skipped');
  return failed.every((step) => recognized(step) || (diagnostic && step.name === 'Collect failed logs'));
}

async function signalsFor({ github, context, core, consumer, producer, pr, release }) {
  const jobs = await page(
    github,
    jobsRoute,
    { ...context.repo, run_id: consumer.id, attempt_number: consumer.run_attempt },
    'jobs',
  );
  const failed = [];
  for (const job of jobs) {
    if (['success', 'skipped', 'neutral'].includes(job.conclusion)) continue;
    if (
      !integer(job.id) ||
      job.head_sha !== pr.head.sha ||
      job.run_id !== consumer.id ||
      job.run_attempt !== consumer.run_attempt ||
      job.status !== 'completed' ||
      !Array.isArray(job.steps)
    ) return [];
    // A fail-fast sibling may be cancelled before it can report a result.
    if (job.conclusion === 'cancelled') {
      if (job.steps.every((step) => step.conclusion !== 'failure')) continue;
      core.warning(`Skipping image recovery for run ${consumer.id}: cancelled job ${job.id} contains a failed step.`);
      return [];
    }
    if (job.conclusion !== 'failure' || !imageFailureSteps(job.steps, consumer.path)) return [];
    failed.push(job);
  }
  const signals = [];
  for (const job of failed) {
    const annotations = await page(github, annotationRoute, { ...context.repo, check_run_id: job.id });
    const evidence = [];
    for (const annotation of annotations) {
      const expectedPath = release
        ? '.github/workflows/image-builds.yml'
        : '.github/resources/scripts/shared_ci_images.py';
      if (
        annotation.path !== expectedPath ||
        annotation.title !== title(release) ||
        annotation.annotation_level !== 'failure' ||
        typeof annotation.message !== 'string' ||
        annotation.message.length > 8192
      )
        continue;
      let signal;
      try {
        signal = JSON.parse(annotation.message);
      } catch {
        continue;
      }
      if (validSignal(signal, release, consumer, producer, pr)) evidence.push(signal);
    }
    // A test failure in any lane makes the whole run ineligible for automatic replay.
    if (!evidence.length) return [];
    signals.push(...evidence);
  }
  return signals;
}

async function receiptFor(github, context, head, name) {
  const res = await github.graphql(
    `query ImageRecoveryReceipt($owner:String!,$repo:String!,$sha:GitObjectID!,$name:String!){
    repository(owner:$owner,name:$repo){object(oid:$sha){... on Commit{oid status{
      context(name:$name){context state description targetUrl creator{__typename login}}
    }}}}}`,
    { ...context.repo, sha: head, name },
  );
  const commit = res?.repository?.object;
  if (res?.errors || commit?.oid !== head || !Object.hasOwn(commit, 'status'))
    throw new Error('Unreadable image recovery receipt');
  const receipt = commit.status?.context;
  if (!receipt) return null;
  if (
    receipt.context !== name ||
    receipt.state !== 'SUCCESS' ||
    receipt.creator?.__typename !== 'Bot' ||
    !['github-actions', 'github-actions[bot]'].includes(receipt.creator.login)
  )
    throw new Error('Untrusted image recovery receipt');
  return receipt;
}

async function positivelyDeferred({ github, context, receipt, key, now }) {
  // The rerun POST was already reserved. Only a quota refusal recorded by
  // this trusted controller allows repeating it. A timeout or lost response
  // remains consumed, even if the original attempt still looks completed.
  const prefix = 'https://github.com/' + repoName(context) + '/actions/runs/';
  if (!receipt.targetUrl?.startsWith(prefix)) return false;
  const match = /^([1-9]\d*)\/attempts\/([1-9]\d*)$/.exec(receipt.targetUrl.slice(prefix.length));
  if (!match) return false;
  const run_id = Number(match[1]),
    attempt_number = Number(match[2]);
  const { data: owner } = await github.request(runRoute + '/attempts/{attempt_number}', {
    ...context.repo,
    run_id,
    attempt_number,
  });
  if (
    owner.id !== run_id ||
    owner.run_attempt !== attempt_number ||
    owner.path !== CONTROLLER ||
    owner.head_branch !== context.payload.repository.default_branch ||
    owner.repository?.full_name !== repoName(context) ||
    !['workflow_run', 'workflow_dispatch', 'schedule'].includes(owner.event)
  )
    return false;
  const jobs = await page(github, jobsRoute, { ...context.repo, run_id, attempt_number }, 'jobs');
  const job = jobs.find(
    (j) =>
      j.name === 'Recover PR ' + key.number &&
      j.run_id === run_id &&
      j.run_attempt === attempt_number &&
      j.status === 'completed',
  );
  if (!job) return false;
  const rows = await page(github, annotationRoute, { ...context.repo, check_run_id: job.id });
  return rows.some((a) => {
    if (a.title !== 'KFP recovery mutation deferred' || a.annotation_level !== 'notice') return false;
    let msg;
    try {
      msg = JSON.parse(a.message);
    } catch {
      return false;
    }
    return (
      msg.name === key.name &&
      msg.head === key.head &&
      msg.attempt === key.attempt &&
      Number.isSafeInteger(msg.after) &&
      now() >= msg.after
    );
  });
}

async function recover({
  github,
  context,
  core,
  number,
  head,
  now = Date.now,
  controllerAttempt = Number(process.env.GITHUB_RUN_ATTEMPT),
}) {
  const prParams = { ...context.repo, pull_number: number };
  const getPR = () => github.rest.pulls.get(prParams);
  const { data: pr, headers } = await getPR();
  // Use this required read to stop before paging through jobs and annotations.
  if (lowQuota(Number(headers?.['x-ratelimit-limit']), Number(headers?.['x-ratelimit-remaining']))) {
    core.warning('Deferring image recovery discovery while Actions REST quota is low.');
    return;
  }
  if (!active(pr, context, number, head)) return;
  const release = pr.base.ref === 'release-2.18';
  const listParams = { ...context.repo, event: 'pull_request', head_sha: head };
  const runs = latest(await page(github, endpoint('/actions/runs'), listParams, 'workflow_runs'), pr);
  const producer = runs.get(PRODUCER);
  if (!release && (!producer || producer.status !== 'completed' || producer.conclusion !== 'success')) {
    if (producer?.status === 'completed')
      core.warning('Shared image producer did not pass; inspect its jobs before retrying.');
    return;
  }
  const cache = new Map();
  const artifacts = async (run) => {
    if (!cache.has(run.id)) {
      const rows = await page(github, runRoute + '/artifacts', { ...context.repo, run_id: run.id }, 'artifacts');
      if (
        new Set(rows.map((a) => a.id)).size !== rows.length ||
        rows.some(
          (a) =>
            !integer(a.id) ||
            typeof a.name !== 'string' ||
            typeof a.expired !== 'boolean' ||
            a.workflow_run?.id !== run.id ||
            a.workflow_run.head_sha !== head ||
            a.workflow_run.repository_id !== pr.base.repo.id ||
            a.workflow_run.head_repository_id !== pr.head.repo.id,
        )
      ) {
        throw new Error('Incomplete run-scoped artifact inventory');
      }
      cache.set(run.id, rows);
      core.info(
        JSON.stringify({
          event: 'image_retry_preflight',
          run_id: run.id,
          attempt: run.run_attempt,
          age_seconds: Math.floor((now() - Date.parse(run.created_at)) / 1000),
          artifacts: rows.length,
        }),
      );
    }
    return cache.get(run.id);
  };
  const current = async (run, expectedConclusion) => {
    // Check current run and latest execution of its workflow before every
    // write, then read the PR last. A newly synchronized PR cannot redirect
    // a mutation: status writes use the original SHA and reruns the exact ID.
    const { data: fresh } = await github.request(runRoute, { ...context.repo, run_id: run.id });
    if (
      fresh.id !== run.id ||
      !matchesRun(fresh, pr) ||
      fresh.path !== run.path ||
      fresh.run_attempt !== run.run_attempt ||
      fresh.status !== 'completed' ||
      fresh.conclusion !== expectedConclusion
    )
      return false;
    const peers = await page(
      github,
      endpoint('/actions/workflows/{workflow_id}/runs'),
      { ...listParams, workflow_id: run.workflow_id },
      'workflow_runs',
    );
    const peer = latest(peers, pr).get(run.path);
    if (peer?.id !== run.id || peer.run_attempt !== run.run_attempt) return false;
    const cutoff = await freshAfter(github, context, pr);
    if (cutoff && !(Date.parse(run.created_at) > Date.parse(cutoff))) return false;
    const { data: live } = await getPR();
    return (
      active(live, context, number, head) &&
      live.base.ref === pr.base.ref &&
      live.head.repo.id === pr.head.repo.id
    );
  };
  const rerun = async (run, role, expectedConclusion, producerReady) => {
    const name = 'ci-image-recovery/' + role + '/' + run.id;
    const key = { name, number, head, attempt: run.run_attempt };
    const description = `PR #${number}: reserved full ${role} rerun from attempt ${run.run_attempt}.`;
    const receipt = await receiptFor(github, context, head, name);
    if (
      receipt &&
      (receipt.description !== description || !(await positivelyDeferred({ github, context, receipt, key, now })))
    ) {
      core.warning(
        `Automatic ${role} recovery already reserved for run ${run.id}; inspect persistent failures manually.`,
      );
      return;
    }
    const { data: quota } = await github.request('GET /rate_limit');
    if (lowQuota(quota.resources.core.limit, quota.resources.core.remaining)) {
      core.warning(
        'Deferring artifact recovery until the GitHub REST core quota resets at ' +
          new Date(quota.resources.core.reset * 1000).toISOString(),
      );
      return 'quota-deferred';
    }
    const eligible = async () =>
      (!producerReady || (await producerReady())) && (await current(run, expectedConclusion));
    if (!(await eligible())) return;
    if (!integer(controllerAttempt)) throw new Error('Invalid controller attempt');
    await github.rest.repos.createCommitStatus({
      ...context.repo,
      sha: head,
      context: name,
      state: 'success',
      description,
      target_url: `https://github.com/${repoName(context)}/actions/runs/${context.runId}/attempts/${controllerAttempt}`,
    });
    try {
      if (!(await eligible())) {
        core.warning(`Reserved ${role} run ${run.id} is no longer eligible. No rerun was requested.`);
        return 'reserved';
      }
      // Full reruns rebuild every immutable producer artifact and rerun the
      // consumer readiness job, rather than inheriting its previous outputs.
      await github.rest.actions.reRunWorkflow({ ...context.repo, run_id: run.id });
    } catch (error) {
      const after = resetAt(error, now());
      if (after === null) throw error;
      core.notice(JSON.stringify({ ...key, after }), { title: 'KFP recovery mutation deferred' });
      core.warning('Quota refused the rerun; recovery may resume after ' + new Date(after).toISOString());
      return 'reserved';
    }
    core.info(`Requested full ${role} rerun ${run.id} after attempt ${run.run_attempt}.`);
    return 'reserved';
  };
  const trigger = context.eventName === 'workflow_run' ? context.payload.workflow_run : null;
  for (const consumer of runs.values()) {
    // A failing consumer only nominates its own run. A completed producer
    // and scheduled/manual backstops can revisit every affected sibling.
    if (trigger && trigger.path !== PRODUCER && trigger.id !== consumer.id) continue;
    if (
      !(release ? local : shared).has(consumer.path) ||
      consumer.status !== 'completed' ||
      consumer.conclusion !== 'failure'
    )
      continue;
    const signals = await signalsFor({ github, context, core, consumer, producer, pr, release });
    if (!signals.length) continue;
    const source = release ? consumer : producer;
    const inventory = await artifacts(source);
    if (!signals.every((signal) => unavailable(signal, inventory))) continue;
    if (release) {
      await rerun(consumer, 'run-local', 'failure');
      continue;
    }
    const old = signals[0].producer.run_attempt;
    if (!signals.every((s) => s.producer.run_attempt === old)) continue;
    if (producer.run_attempt === old) {
      const outcome = await rerun(producer, 'producer', 'success', () => current(consumer, 'failure'));
      if (outcome) return; // One shared reservation is enough; low quota defers the scan.
      continue; // An ineligible rebuild does not rule out replaying a sibling.
    }
    // A successful new producer still needs an available replacement for the
    // exact architecture and every unavailable artifact referenced by this run.
    const architecture = signals[0].architecture;
    const required = new Set(['ci-image-source', 'argo-manifests', 'ci-images-' + architecture]);
    if (architecture === 'amd64') required.add('runtime-base-images');
    if (needsTensorBoard(consumer.path)) {
      required.add('tensorboard' + (architecture === 'arm64' ? '-arm64' : ''));
    }
    for (const signal of signals) required.add(signal.artifact_name.replace(/-attempt-\d+$/, ''));
    const ready = [...required].every(
      (name) =>
        inventory.filter(
          (a) => a.name === name + '-attempt-' + producer.run_attempt && !a.expired && a.size_in_bytes > 0,
        ).length === 1,
    );
    if (ready) await rerun(consumer, 'consumer', 'failure', () => current(producer, 'success'));
    else
      core.warning(
        `Producer ${producer.id} attempt ${producer.run_attempt} is missing replacement artifacts for ${consumer.id}.`,
      );
  }
}

async function withQuotaDeferral({ core }, operation) {
  try {
    return await operation();
  } catch (error) {
    const after = resetAt(error, Date.now());
    if (after === null) throw error;
    core.warning('GitHub quota deferred image recovery until ' + new Date(after).toISOString());
    return [];
  }
}

module.exports = { discover, recover, withQuotaDeferral };
