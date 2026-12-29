#!/usr/bin/env python3
# Copyright 2026 The Kubeflow Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
"""Execute the production publisher with GitHub API fixtures."""

import hashlib
import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import yaml

ROOT = Path(__file__).resolve().parents[3]
MODULE = ROOT / '.github/resources/scripts/ci_passed.js'
CONDITIONAL_FIXTURE = Path(__file__).with_name(
    'conditional_requests_fixture.js'
)


def run_with_disabled_policy(argv):
    """Run a strict-freshness fixture independently of rollout
    configuration."""
    with tempfile.TemporaryDirectory() as directory:
        root = Path(directory)
        (root / '.github').mkdir()
        (root / '.github/resources').symlink_to(ROOT / '.github/resources')
        (root / '.github/merge-queue-policy.json').write_text(
            json.dumps({'version': 1, 'enabled_branches': []})
        )
        return subprocess.run(
            [*argv, directory], check=True, capture_output=True, text=True
        )


def exercise(
    options: dict | None = None,
    *,
    policy_root: Path | None = None,
    env: dict[str, str] | None = None,
) -> dict:
    script = r"""
const gate = require(process.argv[1]);
const options = JSON.parse(process.argv[2]);
if (options.now) Date.now = () => Date.parse(options.now);
const root = process.argv[3];
const HEAD = options.mergedRecovery || options.verifyRecovery ? 'a'.repeat(40) : 'head';
const calls = [], outputs = {}, descriptions = [], targetUrls = [];
const requestCounts = {pr: 0, pulls: 0, currentRun: 0, inventory: 0, timeline: 0,
  files: 0, runs: 0, checks: 0, base: 0, associated: 0, statuses: 0, history: 0};
let cycle = 0;
let pr = {
  number: 7, state: 'open', changed_files: 1,
  head: {sha: HEAD, ref: 'feature', repo: {full_name: 'contributor/pipelines'}},
  base: {sha: 'b'.repeat(40), ref: 'master', repo: {full_name: 'kubeflow/pipelines'}},
  user: {login: 'outsider'}, author_association: 'CONTRIBUTOR', labels: [],
  ...options.pr,
};
let baseTip = options.baseTip || 'b'.repeat(40);
const eventPR = structuredClone(pr);
if (options.oldHead) eventPR.head.sha = 'old-head';
const context = {repo: {owner: 'kubeflow', repo: 'pipelines'}, runId: 99,
  eventName: options.schedule ? 'schedule' : options.workflowRun ? 'workflow_run' : 'pull_request_target',
  payload: {pull_request: eventPR, action: options.action || 'opened',
    workflow_run: {id: 42, run_attempt: options.runAttempt || 1, event: 'pull_request', head_sha: HEAD, head_branch: 'feature',
      head_repository: {owner: {login: 'contributor'}, full_name: 'contributor/pipelines'},
      ...options.eventRun}}};
if (options.mergedRecovery) {
  context.eventName = 'workflow_dispatch';
  context.ref = options.dispatchRef || 'refs/heads/master';
  context.payload.repository = {full_name: 'kubeflow/pipelines', default_branch: 'master'};
  pr.merged = true; pr.state = 'closed'; pr.merge_commit_sha = 'c'.repeat(40);
  pr.commits = options.multiCommit || options.baseSync ? 2 : 1;
  pr.base.ref = options.recoveryBase || 'release-2.18';
  pr.base.sha = 'e'.repeat(40); // Live API base may have advanced after merge.
  if (options.foreignBase) pr.base.repo.full_name = 'attacker/pipelines';
}
const workflowName = options.workflowName || (pr.base.ref === 'release-2.18' ? 'pre-commit.yml' : 'frontend.yml');
let published = false;
let pullReads = 0;
let commitReads = 0;
let statusReads = 0;
let statusId = 1;
let status = options.initialStatus;
let description = options.initialDescription;
let statusTarget = options.initialTargetUrl;
const core = {info: () => {}, warning: () => {}, setOutput: (key, value) => {outputs[key] = value;}};
const methods = {files: {}, timeline: {}, pulls: {}, statuses: {}};
methods.runs = async () => {
  requestCounts.runs++;
  if (requestCounts.runs === 1 && options.statusDuringRuns) status = options.statusDuringRuns;
  if (requestCounts.runs === 1 && options.headDuringRuns) pr.head.sha = options.headDuringRuns;
  const records = options.discoveredRunsByCycle?.[cycle] || options.discoveredRuns || [];
  if (options.discoveredRunsFailure || requestCounts.runs === options.discoveredRunsFailureAt) throw Error('Workflow runs unavailable');
  return {data: {total_count: options.discoveredTotal ?? records.length, workflow_runs: records}};
};
methods.associated = {};
const statusHistory = options.statusHistory || [];
if (options.initialStatus) statusHistory.push({context: 'ci-passed',
  created_at: options.registrationStartedAt || new Date().toISOString()});
const github = {graphql: async (query, variables) => {
  if (query.includes('query RecoveryStatuses')) {
    const repository = {nameWithOwner: 'kubeflow/pipelines'};
    for (const [name, oid] of Object.entries(variables)) {
      if (name.startsWith('sha')) repository[`head${name.slice(3)}`] = {
        __typename: 'Commit', oid, status: {context: status ? {
          context: 'ci-passed', state: status.toUpperCase(), description: description ?? null, targetUrl: statusTarget ?? null} : null}};
    }
    return {repository};
  }
  requestCounts.inventory++;
  calls.push(['base-workflows', variables]);
  if (options.inventoryFailure) throw Error('Workflow tree unavailable');
  const content = `name: Frontend
on:
  pull_request:
    paths: [frontend/**]
jobs:
  test:
    runs-on: ubuntu-latest
`;
  const definitions = [{name: workflowName, content}];
  if (options.upgradePolicy) definitions.push({name: 'upgrade-test.yml', content:
    content + (options.upgradePolicy === 'paused' ? '    if: false\n' : '')});
  return {repository: {nameWithOwner: 'kubeflow/pipelines', object: {__typename: 'Tree',
    entries: definitions.map(({name, content}) => ({name, type: 'blob', mode: 33188,
      object: {__typename: 'Blob', text: content, byteSize: Buffer.byteLength(content),
        isBinary: false, isTruncated: false}}))}}};
}, rest: {
  pulls: {listFiles: methods.files, list: methods.pulls,
    listCommits: async () => ({data: [
      {sha: (options.wrongChange ? 'f' : '9').repeat(40), parents: options.mergeChange ? [{sha: '8'.repeat(40)}, {sha: '7'.repeat(40)}] : [{sha: '8'.repeat(40)}]},
      {sha: HEAD},
    ]}),
    get: async request => {
      pullReads += 1;
      requestCounts.pr++;
      if (options.statusDuringPRRead && pullReads === 1) status = options.statusDuringPRRead;
      if (options.rateLimitPRReads >= pullReads) {
        const error = new Error('API rate limit exceeded');
        error.status = 403;
        error.response = {headers: {
          'x-ratelimit-remaining': '0',
          'x-ratelimit-reset': String(Math.floor(Date.now() / 1000) + 2),
        }};
        throw error;
      }
      if (options.nonRatePRReadAfterRateLimit && pullReads === 2) throw Error('Pull read unavailable');
      if (options.pullFailure) throw Error('Pull read unavailable');
      if (options.finalizeReadFailure && pullReads === 2) throw Error('Pull read unavailable');
      if (request.pull_number === 100) return {data: {
        number: 100, merged: true, merge_commit_sha: baseTip,
        merged_at: options.baseArrivedAt || '2026-09-07T10:00:00Z',
        base: {ref: pr.base.ref, repo: {full_name: 'kubeflow/pipelines'}},
      }};
      if (options.recoveryDrift && pullReads >= 3) {
        if (options.recoveryDrift === 'head') pr.head.sha = 'd'.repeat(40);
        if (options.recoveryDrift === 'merge') pr.merge_commit_sha = 'd'.repeat(40);
        if (options.recoveryDrift === 'base') pr.base.ref = 'release-2.19';
      }
      return {data: structuredClone(pr)};
    }},
  actions: {listWorkflowRunsForRepo: methods.runs, getWorkflowRun: async ({run_id}) => {
    requestCounts.currentRun++;
    if (options.statusDuringStartRead) status = options.statusDuringStartRead;
    if (options.headDuringStartRead) pr.head.sha = options.headDuringStartRead;
    if (options.workflowRun && ['requested', 'in_progress'].includes(options.action)) {
      if (options.startReadFailure) throw Error('Starting run unavailable');
      const state = options.startStatesByCycle?.[cycle] || options.runStatus || 'in_progress';
      return {data: {id: run_id, run_attempt: options.runAttempt || 1,
        path: '.github/workflows/frontend.yml', event: 'pull_request',
        head_sha: HEAD, head_branch: 'feature', repository: {full_name: 'kubeflow/pipelines'},
        head_repository: {full_name: 'contributor/pipelines'}, status: state,
        conclusion: state === 'completed' ? 'success' : null, ...options.startRun}};
    }
    return {data: {
      id: run_id, path: '.github/workflows/ci-checks.yml', event: 'workflow_dispatch',
      head_branch: 'master', repository: {full_name: 'kubeflow/pipelines'},
      head_repository: {full_name: 'kubeflow/pipelines'}, status: 'completed',
      conclusion: 'failure', ...options.priorRun,
    }};
  }},
  checks: {listForRef: async ({page}) => {
    requestCounts.checks++;
    if (options.checkApiFailure || (published && options.postCheckFailure)) throw Error('Checks API unavailable');
    const status = published && options.drift === 'external-rerun' ? 'in_progress' :
      options.checkStatus || 'completed';
    const conclusion = status !== 'completed' ? null :
      published && options.drift === 'external-failure' ? 'failure' :
      options.checkConclusion || (options.checksPassed === false && !(options.recoverLast && cycle === options.cycles - 1) ? 'failure' : 'success');
    const checks = [{id: 700, name: 'DCO',
      head_sha: HEAD, app: {id: 1861, slug: 'dco'}, status, conclusion,
      started_at: '2026-09-07T11:00:00Z', completed_at: status === 'completed' ? '2026-09-07T12:00:00Z' : null,
      check_suite: {id: 900}}];
    if (options.changingCheckCount && requestCounts.checks <= 2) {
      const records = Array.from({length: page === 1 ? 100 : 2},
        (_, i) => ({...checks[0], id: 100 * page + i}));
      return {data: {total_count: 100 + page, check_runs: records}};
    }
    if (options.actionsCheck && (!options.onlyAfterGreen || published)) {
      checks.push({id: 701, name: 'Unit tests', head_sha: HEAD,
        app: {id: 15368, slug: 'github-actions'}, check_suite: {id: 901},
        status: 'completed', conclusion: 'success', ...options.actionsCheck,
        ...(options.recentCheck ? {started_at:new Date().toISOString()} : {})});
    }
    return {data: {total_count: checks.length, check_runs: checks}};
  }},
  issues: {listEventsForTimeline: methods.timeline,
    addLabels: async request => {
      calls.push(['add-label', request.labels]);
      if (options.addLabelFailure) throw Object.assign(Error('Label write unavailable'), {status: 403});
      pr.labels = [...pr.labels.filter(label => !request.labels.includes(label.name)),
        ...request.labels.map(name => ({name}))];
      if (options.addLabelResponseFailure) throw Error('Label response lost');
    },
    removeLabel: async request => {
      calls.push(['remove-label', request.name]);
      if (options.removeLabelFailure) throw Object.assign(Error('Label write unavailable'), {status: 403});
      pr.labels = pr.labels.filter(label => label.name !== request.name);
      if (options.removeLabelNotFound) throw Object.assign(Error('Label absent'), {status: 404});
    }},
  repos: {get: async () => {
    calls.push(['repository']);
    if (options.repositoryFailure) throw Error('Repository unavailable');
    return {data: {full_name: 'kubeflow/pipelines', default_branch: options.defaultBranch || 'master'}};
  }, getCommit: async request => {
    commitReads += 1;
    if (options.commitFailure) throw Error('Commit unavailable');
    return {data: {sha: request.ref,
      commit: options.missingTree ? {} : {tree: {sha: (options.treeMismatch && request.ref === HEAD ? 'f' : 'e').repeat(40)}},
      tree: {sha: 'e'.repeat(40)}, // Wrong top-level shape must not satisfy proof.
      parents: options.baseSync && request.ref === HEAD ?
        [{sha: '9'.repeat(40)}, {sha: (options.parentMismatch ? 'd' : 'b').repeat(40)}] :
        options.badParents ? [] : [{sha: ((options.parentDrift && commitReads >= 5) || (options.parentMismatch && request.ref === HEAD) ? 'd' : 'b').repeat(40)}]}};
  }, getCombinedStatusForRef: {}, listCommitStatusesForRef: methods.statuses,
    listPullRequestsAssociatedWithCommit: methods.associated,
    createCommitStatus: async request => {
    statusHistory.push({context: 'ci-passed', created_at: options.registrationStartedAt || new Date().toISOString()});
    statusId += 1;
    status = request.state;
    description = request.description;
    statusTarget = request.target_url;
    descriptions.push(description);
    targetUrls.push(request.target_url);
    calls.push(['status', request.state, request.sha]);
    if (request.state === 'success') {
      published = true;
      if (options.drift === 'hold') pr.labels = [{name: 'needs-ok-to-test'}];
      if (options.drift === 'base') pr.base.ref = 'release';
      if (options.drift === 'base-sha') pr.base.sha = 'new-base';
      if (options.drift === 'head') pr.head.sha = 'new-head';
      if (options.drift === 'closed') pr.state = 'closed';
      if (options.drift === 'merged') {pr.merged = true; pr.state = 'closed';}
      if (options.otherWriter) {statusId += 1; status = options.otherWriter;}
    }
    return {data: {id: statusId - (options.otherWriter && request.state === 'success' ? 1 : 0)}};
  }},
  git: {getRef: async () => {
    requestCounts.base++;
    return {data: {object: {sha: baseTip}}};
  }},
}, paginate: async (method, params) => {
  if (method === 'GET /repos/{owner}/{repo}/rules/branches/{branch}') {
    calls.push(['queue-rules', params.branch]);
    if (options.queueRulesFailure) throw Error('Queue rules unavailable');
    return published && options.queueRemovedAfterSuccess ? [] : (options.queueRules || []);
  }
  if (method === methods.statuses) {
    requestCounts.history++;
    if (options.afterHistory) options.now = options.afterHistory;
    return statusHistory;
  }
  if (method === methods.files) {requestCounts.files++; return [{filename: 'frontend/src/mlmd/Api.ts'}];}
  if (method === methods.pulls) {
    requestCounts.pulls++;
    const listed = structuredClone(pr);
    if (options.missingListedLabels) delete listed.labels;
    return options.ambiguous ? [listed, {...listed, number: 8}] : [listed];
  }
  if (method === methods.timeline) {
    requestCounts.timeline++;
    if (options.apiFailure) throw Error('API unavailable');
    return options.retarget ? [{event: 'base_ref_changed', created_at: '2026-09-07T12:00:00Z'}] : [];
  }
  if (method === methods.associated) {
    requestCounts.associated++;
    if (options.associationFailure) throw Error('Associated PRs API unavailable');
    return [{number: 100, merge_commit_sha: baseTip}];
  }
  if (method === methods.runs) {
    requestCounts.runs++;
    if (options.missing) return [];
    const conclusion = published && options.drift === 'rerun' ? 'cancelled' : (options.conclusions?.[cycle] || options.conclusion || 'success');
    return [{path: `.github/workflows/${workflowName}`, id: 42, run_attempt: ((published && options.drift === 'successful-rerun') || (outputs.ready && options.beforeFinalRerun)) ? 2 : 1, event: 'pull_request', head_sha: HEAD, head_branch: 'feature',
      head_repository: {full_name: 'contributor/pipelines'},
      status: options.runStatus || 'completed', conclusion: options.runStatus && options.runStatus !== 'completed' ? null : conclusion,
      created_at: options.fresh ? '2026-09-07T12:01:00Z' : '2026-09-07T11:00:00Z',
      run_started_at: '2026-09-07T12:02:00Z', pull_requests: [], ...options.runPatch}];
  }
  throw Error('Unexpected API request');
}};
github.paginate.iterator = async function* () {
  statusReads += 1;
  requestCounts.statuses++;
  if (options.statusRace && statusReads === 4) status = options.statusRace;
  if (options.retryWriter && statusReads === 6) {statusId += 1; status = options.retryWriter;}
  if (options.statusReadFailure || statusReads === options.statusReadFailureAt || (options.rollbackReadFailure && statusReads >= 5 && (options.rollbackReadFailure === 'always' || statusReads === 5))) throw Error('Status read unavailable');
  yield {data: {statuses: status ? [{id: statusId, context: 'ci-passed', state: status, description, target_url: statusTarget}] : []}};
};
// Optionally answer like api.github.com, including uncharged 304 revalidation.
const transport = options.conditionalTransport ? require(process.argv[4]).install(github) : null;
(async () => {
  let error, finalized;
  const recoveryBefore = options.verifyRecovery ? await gate.recoveryCandidates({github, context, root}) : null;
  for (cycle = 0; cycle < (options.cycles || 1); cycle++) {
  context.runId = 99 + cycle;
  for (const key of Object.keys(outputs)) delete outputs[key];
  try {await (options.mergedRecovery ? (gate.prepareMergedRecovery || gate.prepare) : gate.prepare)({number: 7, head: options.wrongRecoveryHead ? 'f'.repeat(40) : HEAD, github, context, core, root, sleep: async () => {
    if (options.mergeDuringRetry) {pr.merged = true; pr.state = 'closed';}
  }, recovery: {number: 7, head: eventPR.head.sha}});} catch (e) {error = e.message;}
  if (options.beforeFinalDrift === 'head') pr.head.sha = 'new-head';
  if (options.beforeFinalDrift === 'base') pr.base.ref = 'release';
  if (options.beforeFinalDrift === 'base-sha') pr.base.sha = 'new-base';
  if (options.beforeFinalDrift === 'hold') pr.labels = [{name: 'needs-ok-to-test'}];
  if (options.beforeFinalDrift === 'closed') pr.state = 'closed';
  if (options.revokeBeforeFinal) pr.labels = [{name: 'needs-ok-to-test'}];
  if (options.labelBeforeFinal) pr.labels.push({name: 'ci-passed'});
  if (options.recoverBeforeFinal) options.conclusion = 'success';
  if (options.beforeFinalStatus) {status = options.beforeFinalStatus; description = options.beforeFinalDescription || 'Concurrent CI failure'; statusTarget = options.beforeFinalTarget;}
  if (options.finishActiveBeforeFinal && cycle === 0) {
    if (options.discoveredRunsByCycle) options.discoveredRunsByCycle[cycle] = [];
    else options.discoveredRuns = [];
  }
  if (options.mergeBeforeFinal) {pr.merged = true; pr.state = 'closed';}
  if (options.unreadableBeforeFinal) options.pullFailure = true;
  try {
    finalized = await (options.mergedRecovery ? (gate.finalizeMergedRecovery || gate.finalize) : gate.finalize)({github, context, core, root, number: outputs.pr_number,
      head: outputs.head_sha, before: outputs.snapshot,
      preparedResult: options.preparedResultOverride ?? (!error ? outputs.prepared_result : ''),
      preparationSucceeded: !error && !options.preparationInterrupted,
      validationReady: outputs.ready === 'true' && !error && !options.preparationInterrupted,
      resolutionDeferred: outputs.resolution_deferred === 'true',
      });
  } catch (e) {error = e.message;}
  }
  const recoveryAfter = options.verifyRecovery ? await gate.recoveryCandidates({github, context, root}) : null;
  console.log(JSON.stringify({calls, outputs, error, finalized: finalized ?? null, status, descriptions, targetUrls, recoveryBefore, recoveryAfter, labels: pr.labels, requestCounts, transport}));
})().catch(e => {console.error(e); process.exit(1);});
"""
    # Publisher fixtures default to strict preactivation freshness. Queue-mode
    # tests supply their own explicit policy root, independent of live rollout.
    with tempfile.TemporaryDirectory() as directory:
        root = Path(directory)
        (root / '.github').mkdir()
        (root / '.github/resources').symlink_to(ROOT / '.github/resources')
        (root / '.github/merge-queue-policy.json').write_text(
            json.dumps(
                {
                    'version': 1,
                    'enabled_branches': (options or {}).get(
                        'enabledBranches', []
                    ),
                }
            )
        )
        result = subprocess.run(
            [
                'node',
                '-e',
                script,
                str(MODULE),
                json.dumps(options or {}),
                str(policy_root or root),
                str(CONDITIONAL_FIXTURE),
            ],
            check=True,
            capture_output=True,
            text=True,
            env=env,
        )

    return json.loads(result.stdout)


class MergedReleaseRecoveryTest(unittest.TestCase):
    def recover(self, **kwargs):
        return exercise(
            dict(mergedRecovery=True, initialStatus='pending', **kwargs)
        )

    def test_unmatched_success_cannot_recover_merged_release(self) -> None:
        result = self.recover(actionsCheck={})
        self.assertIn(
            'Required merged-head CI evidence failed', result['error']
        )
        self.assertEqual(result['status'], 'pending')

    def test_late_success_recovers_pending_merged_release(self):
        result = self.recover()
        self.assertEqual(result['status'], 'success', result)
        self.assertFalse(
            [
                c
                for c in result['calls']
                if c[0] in ['add-label', 'remove-label']
            ]
        )
        inventories = [
            c[1]['expression']
            for c in result['calls']
            if c[0] == 'base-workflows'
        ]
        self.assertTrue(inventories)
        self.assertTrue(
            all(
                value == 'b' * 40 + ':.github/workflows'
                for value in inventories
            )
        )
        self.assertEqual(
            [c for c in result['calls'] if c[0] == 'status'],
            [['status', 'success', 'a' * 40]],
        )

    def test_base_sync_recovers_exact_tested_head(self):
        result = self.recover(baseSync=True)
        self.assertEqual(result['status'], 'success', result)
        self.assertEqual(
            [c for c in result['calls'] if c[0] == 'status'],
            [['status', 'success', 'a' * 40]],
        )
        inventories = [
            c[1]['expression']
            for c in result['calls']
            if c[0] == 'base-workflows'
        ]
        self.assertTrue(inventories)
        self.assertEqual(set(inventories), {'b' * 40 + ':.github/workflows'})

    def test_base_sync_rejects_unbound_commits_or_incomplete_evidence(self):
        for case in [
            dict(wrongChange=True),
            dict(mergeChange=True),
            dict(parentMismatch=True),
            dict(treeMismatch=True),
            dict(checksPassed=False),
            dict(missing=True),
        ]:
            with self.subTest(case=case):
                result = self.recover(baseSync=True, **case)
                self.assertFalse(
                    [c for c in result['calls'] if c[0] == 'status'], result
                )

    def test_recovery_uses_landed_policy_across_queue_rule_changes(self):
        for rules in [[{'type': 'merge_queue'}], []]:
            with self.subTest(rules=rules):
                result = self.recover(
                    baseSync=True,
                    enabledBranches=['release-2.18'],
                    queueRules=rules,
                    baseTip='f' * 40,
                )
                self.assertEqual(result['status'], 'success', result)
                inventories = [
                    c[1]['expression']
                    for c in result['calls']
                    if c[0] == 'base-workflows'
                ]
                self.assertEqual(
                    inventories, ['b' * 40 + ':.github/workflows'] * 3
                )
                self.assertFalse(
                    [c for c in result['calls'] if c[0] == 'queue-rules']
                )
                self.assertEqual(result['requestCounts']['base'], 0)

    def test_recovery_rejects_changed_successful_workflow_attempts(self):
        for changes, expected in [
            ({'beforeFinalRerun': True}, []),
            ({'drift': 'successful-rerun'}, ['success', 'pending']),
        ]:
            with self.subTest(changes=changes):
                result = self.recover(baseSync=True, **changes)
                self.assertEqual(result['status'], 'pending', result)
                self.assertEqual(
                    [c[1] for c in result['calls'] if c[0] == 'status'],
                    expected,
                )

    def test_real_failures_and_incomplete_evidence_never_publish_green(self):
        cases = [
            dict(conclusion='failure'),
            dict(conclusion='cancelled'),
            dict(runStatus='in_progress'),
            dict(missing=True),
            dict(checkStatus='in_progress'),
            dict(checksPassed=False),
            dict(preparationInterrupted=True),
            dict(inventoryFailure=True),
            dict(checkApiFailure=True),
            dict(statusReadFailure=True),
            dict(commitFailure=True),
            dict(pullFailure=True),
        ]
        for case in cases:
            with self.subTest(case=case):
                result = self.recover(**case)
                self.assertFalse(
                    [c for c in result['calls'] if c[0] == 'status'], result
                )

    def test_identity_and_dispatch_mismatches_never_publish(self):
        cases = [
            dict(wrongRecoveryHead=True),
            dict(foreignBase=True),
            dict(dispatchRef='refs/heads/feature'),
            dict(recoveryBase='master'),
            dict(badParents=True),
            dict(multiCommit=True),
            dict(parentMismatch=True),
            dict(treeMismatch=True),
            dict(missingTree=True),
        ]
        for case in cases:
            with self.subTest(case=case):
                result = self.recover(**case)
                self.assertIn('error', result)
                self.assertFalse(
                    [c for c in result['calls'] if c[0] == 'status'], result
                )

    def test_head_merge_and_base_races_never_publish(self):
        for drift in ['head', 'merge', 'base']:
            with self.subTest(drift=drift):
                result = self.recover(recoveryDrift=drift)
                self.assertFalse(
                    [c for c in result['calls'] if c[0] == 'status'], result
                )

    def test_post_publication_changes_revoke_only_own_success(self):
        for change in [
            dict(drift='rerun'),
            dict(drift='external-rerun'),
            dict(drift='external-failure'),
            dict(drift='head'),
            dict(drift='base'),
            dict(postCheckFailure=True),
        ]:
            with self.subTest(change=change):
                result = self.recover(**change)
                self.assertEqual(result['status'], 'pending', result)

    def test_post_publication_failure_preserves_another_writer(self):
        for state in ['pending', 'failure', 'success']:
            with self.subTest(state=state):
                result = self.recover(postCheckFailure=True, otherWriter=state)
                self.assertEqual(result['status'], state, result)
                self.assertEqual(
                    len([c for c in result['calls'] if c[0] == 'status']), 1
                )

    def test_transient_rollback_read_failure_does_not_leave_green(self):
        result = self.recover(postCheckFailure=True, rollbackReadFailure='once')
        self.assertEqual(result['status'], 'pending', result)

    def test_persistent_rollback_read_failure_is_visible_and_bounded(self):
        result = self.recover(
            postCheckFailure=True, rollbackReadFailure='always'
        )
        self.assertIn('cleanup could not verify', result['error'])
        self.assertEqual(result['status'], 'success')
        self.assertEqual(
            len([c for c in result['calls'] if c[0] == 'status']), 1
        )

    def test_failed_recovery_green_is_reset_before_evidence_failure(self):
        for state in ['success', 'failure']:
            with self.subTest(state=state):
                result = exercise(
                    dict(
                        mergedRecovery=True,
                        initialStatus=state,
                        initialTargetUrl='https://github.com/kubeflow/pipelines/actions/runs/98',
                        inventoryFailure=True,
                    )
                )
                self.assertEqual(result['status'], 'pending', result)
                self.assertTrue(result['error'])

    def test_later_dispatch_revalidates_interrupted_recovery(self):
        for conclusion in [
            'failure',
            'cancelled',
            'timed_out',
            'startup_failure',
            'action_required',
        ]:
            with self.subTest(conclusion=conclusion):
                result = exercise(
                    dict(
                        mergedRecovery=True,
                        initialStatus='success',
                        initialTargetUrl='https://github.com/kubeflow/pipelines/actions/runs/98',
                        priorRun=dict(conclusion=conclusion),
                    )
                )
                self.assertEqual(result['status'], 'success', result)
                self.assertEqual(
                    [c[1] for c in result['calls'] if c[0] == 'status'],
                    ['pending', 'success'],
                )

    def test_other_run_provenance_cannot_authorize_cleanup(self):
        cases = [
            dict(event='push'),
            dict(head_branch='feature'),
            dict(path='.github/workflows/other.yml'),
            dict(repository=dict(full_name='attacker/pipelines')),
            dict(head_repository=dict(full_name='attacker/pipelines')),
            dict(status='in_progress', conclusion=None),
            dict(conclusion='success'),
        ]
        for prior in cases:
            with self.subTest(prior=prior):
                result = exercise(
                    dict(
                        mergedRecovery=True,
                        initialStatus='success',
                        initialTargetUrl='https://github.com/kubeflow/pipelines/actions/runs/98',
                        priorRun=prior,
                    )
                )
                self.assertFalse(
                    [c for c in result['calls'] if c[0] == 'status'], result
                )

    def test_retry_does_not_overwrite_newer_writer(self):
        for state in ['pending', 'success', 'failure']:
            with self.subTest(state=state):
                result = self.recover(
                    postCheckFailure=True,
                    rollbackReadFailure='once',
                    retryWriter=state,
                )
                self.assertEqual(result['status'], state, result)
                self.assertEqual(
                    len([c for c in result['calls'] if c[0] == 'status']), 1
                )

    def test_rerunning_failed_owner_cannot_silently_make_it_successful(self):
        result = exercise(
            dict(
                mergedRecovery=True,
                initialStatus='success',
                initialTargetUrl='https://github.com/kubeflow/pipelines/actions/runs/99',
                priorRun=dict(status='in_progress', conclusion=None),
            )
        )
        self.assertIn('owner is still running', result['error'])
        self.assertFalse(
            [c for c in result['calls'] if c[0] == 'status'], result
        )

    def test_immutable_parent_change_never_publishes(self):
        result = self.recover(parentDrift=True)
        self.assertFalse(
            [c for c in result['calls'] if c[0] == 'status'], result
        )

    def test_workflow_keeps_recovery_trusted_and_independently_checked(self):
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/ci-checks.yml').read_text()
        )
        job = workflow['jobs']['recover_merged_release']
        self.assertIn("github.event_name == 'workflow_dispatch'", job['if'])
        self.assertIn('github.event.repository.default_branch', job['if'])
        uses = [step.get('uses', '') for step in job['steps']]
        self.assertFalse(
            any('wechuli/allcheckspassed@' in value for value in uses)
        )
        finalizer = job['steps'][-1]
        self.assertIn(
            "success() && steps.prepare.outcome == 'success'", finalizer['if']
        )
        self.assertIn('finalizeMergedRecovery', finalizer['with']['script'])
        self.assertEqual(job['permissions']['statuses'], 'write')
        self.assertNotIn('contents: write', str(job))
        self.assertEqual(job['steps'][0]['with']['ref'], '${{ github.sha }}')
        self.assertFalse(job['steps'][0]['with']['persist-credentials'])

    def test_publish_internal_status_race_preserves_new_state_without_label(
        self,
    ):
        for state in ['success', 'failure']:
            with self.subTest(state=state):
                result = self.recover(statusRace=state)
                self.assertEqual(result['status'], state)
                self.assertFalse(
                    [
                        c
                        for c in result['calls']
                        if c[0] in ['status', 'add-label', 'remove-label']
                    ],
                    result,
                )

    def test_existing_green_or_failure_is_preserved(self):
        for status in ['success', 'failure']:
            with self.subTest(status=status):
                result = exercise(
                    dict(mergedRecovery=True, initialStatus=status)
                )
                self.assertEqual(result['status'], status)
                self.assertFalse(
                    [c for c in result['calls'] if c[0] == 'status'], result
                )


class FinalizeAdmissionSignalTest(unittest.TestCase):
    def setUp(self) -> None:
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        (self.root / '.github').mkdir()
        (self.root / '.github/resources').symlink_to(ROOT / '.github/resources')
        (self.root / '.github/merge-queue-policy.json').write_text(
            json.dumps({'version': 1, 'enabled_branches': ['master', 'main']})
        )

    def queue_result(self, **options: object) -> dict[str, object]:
        return exercise(
            {'queueRules': [{'type': 'merge_queue'}], **options},
            policy_root=self.root,
        )

    def test_only_verified_queue_success_returns_current_pr(self) -> None:
        result = self.queue_result()
        self.assertEqual(result['status'], 'success', result)
        self.assertEqual(result['finalized']['number'], 7)
        self.assertEqual(result['finalized']['head']['sha'], 'head')
        self.assertEqual(result['finalized']['state'], 'open')
        strict = exercise()
        self.assertEqual(strict['status'], 'success', strict)
        self.assertIsNone(strict['finalized'])

    def test_pending_and_failure_never_return_admission_candidate(self) -> None:
        for options in (
            {'runStatus': 'in_progress'},
            {'conclusion': 'failure'},
            {'checkConclusion': 'failure'},
            {'preparationInterrupted': True},
            {'missing': True},
        ):
            with self.subTest(options=options):
                result = self.queue_result(**options)
                self.assertNotEqual(result['status'], 'success', result)
                self.assertIsNone(result['finalized'])

    def test_postpublication_changes_never_return_admission_candidate(
        self,
    ) -> None:
        for options in (
            *(
                {'drift': drift}
                for drift in (
                    'head',
                    'base',
                    'hold',
                    'closed',
                    'merged',
                    'rerun',
                    'successful-rerun',
                    'external-failure',
                    'external-rerun',
                )
            ),
            {'queueRemovedAfterSuccess': True},
        ):
            with self.subTest(options=options):
                result = self.queue_result(**options)
                self.assertIn(['status', 'success', 'head'], result['calls'])
                self.assertIsNone(result['finalized'], result)

    def test_unchanged_success_does_not_return_another_admission_signal(
        self,
    ) -> None:
        first = self.queue_result()
        result = self.queue_result(
            beforeFinalStatus='success',
            beforeFinalDescription=first['descriptions'][-1],
            beforeFinalTarget=first['targetUrls'][-1],
        )
        self.assertEqual(result['status'], 'success', result)
        self.assertNotIn(['status', 'success', 'head'], result['calls'])
        self.assertIsNone(result['finalized'], result)


class CIPassedTest(unittest.TestCase):
    def assert_last_status(self, result, state):
        statuses = [call for call in result['calls'] if call[0] == 'status']
        self.assertTrue(statuses, result)
        self.assertEqual(statuses[-1], ['status', state, 'head'], result)

    def test_rate_limit_error_retries_before_resolving_pr(self):
        script = r"""
const gate = require(process.argv[1]);
let calls = 0;
const warnings = [];
const error = new Error('API rate limit exceeded');
error.status = 403;
error.response = {headers: {
  'x-ratelimit-remaining': '0',
  'x-ratelimit-reset': String(Math.floor(Date.now() / 1000) + 2),
}};
const result = gate.retryRateLimited(async () => {
  calls++;
  if (calls === 1) throw error;
  return 'resolved';
}, {
  core: {warning: message => warnings.push(message)},
  now: () => Date.now(),
  sleep: async () => {},
});
result.then(value => {
  process.stdout.write(JSON.stringify({value, calls, warnings}));
});
"""
        completed = subprocess.run(
            ['node', '-e', script, str(MODULE)],
            check=True,
            capture_output=True,
            text=True,
        )
        result = json.loads(completed.stdout)
        self.assertEqual(result['value'], 'resolved')
        self.assertEqual(result['calls'], 2)
        self.assertEqual(len(result['warnings']), 1)

    def test_exhausted_rate_limit_hands_known_unmerged_pr_to_finalizer(self):
        result = exercise({'rateLimitPRReads': 3})
        self.assertIn('rate limit', result['error'].lower())
        self.assertEqual(result['outputs']['pr_number'], '7')
        self.assertEqual(result['outputs']['head_sha'], 'head')
        self.assertEqual(result['status'], 'failure')

    def test_retry_error_after_merge_preserves_published_status(self):
        result = exercise({
            'rateLimitPRReads': 1,
            'nonRatePRReadAfterRateLimit': True,
            'mergeDuringRetry': True,
            'initialStatus': 'success',
        })
        self.assertIn('Pull read unavailable', result['error'])
        self.assertEqual(result['outputs']['pr_number'], '7')
        self.assertEqual(result['status'], 'success')
        self.assertNotIn(['status', 'failure', 'head'], result['calls'])

    def test_deferred_resolution_does_not_overwrite_status_when_pr_is_unreadable(self):
        result = exercise({
            'rateLimitPRReads': 1,
            'nonRatePRReadAfterRateLimit': True,
            'mergeDuringRetry': True,
            'unreadableBeforeFinal': True,
            'initialStatus': 'success',
        })
        self.assertIn('Pull read unavailable', result['error'])
        self.assertEqual(result['status'], 'success')
        self.assertNotIn(['status', 'failure', 'head'], result['calls'])

    def test_verified_ci_is_independent_of_author_association(self):
        authors = [
            ('outsider', 'NONE'),
            ('outsider', 'CONTRIBUTOR'),
            ('outsider', 'MEMBER'),
            ('outsider', 'OWNER'),
            ('outsider', 'COLLABORATOR'),
            ('dependabot[bot]', 'NONE'),
            ('renovate[bot]', 'NONE'),
        ]
        for author, association in authors:
            with self.subTest(author=author, association=association):
                result = exercise(
                    {
                        'pr': {
                            'user': {'login': author},
                            'author_association': association,
                        }
                    }
                )
                self.assertEqual(result['outputs']['ready'], 'true')
                self.assert_last_status(result, 'success')

    def test_unchanged_failure_has_no_label_or_status_writes(self):
        for event in [{'schedule': True}, {'workflowRun': True}, {}]:
            with self.subTest(event=event):
                result = exercise(
                    {
                        **event,
                        'cycles': 6,
                        'conclusion': 'skipped',
                        'initialStatus': 'failure',
                        'initialDescription': '.github/workflows/frontend.yml: latest run is completed/skipped',
                        'removeLabelFailure': True,
                    }
                )
                self.assertNotIn('error', result)
                self.assertEqual(
                    [
                        call
                        for call in result['calls']
                        if call[0] in ('status', 'add-label', 'remove-label')
                    ],
                    [],
                )

    def test_existing_label_removed_once_before_invalid_ci(self):
        result = exercise(
            {
                'pr': {'labels': [{'name': 'ci-passed'}]},
                'initialStatus': 'success',
                'conclusion': 'skipped',
            }
        )
        self.assertEqual(
            [call for call in result['calls'] if call[0] == 'remove-label'],
            [['remove-label', 'ci-passed']],
        )
        self.assert_last_status(result, 'failure')

    def test_label_added_before_final_is_not_added_again(self):
        result = exercise({'labelBeforeFinal': True})
        self.assert_last_status(result, 'success')
        self.assertFalse(
            [
                call
                for call in result['calls']
                if call[0] in ('add-label', 'remove-label')
            ]
        )

    def test_new_success_label_is_removed_on_publication_drift(self):
        for drift in [
            'hold',
            'base',
            'head',
            'external-failure',
            'external-rerun',
        ]:
            with self.subTest(drift=drift):
                result = exercise({'drift': drift})
                self.assertEqual(
                    [
                        call[0]
                        for call in result['calls']
                        if call[0] in ('add-label', 'remove-label')
                    ],
                    ['add-label', 'remove-label'],
                )
                self.assertNotEqual(result['status'], 'success')

    def test_lost_add_response_still_removes_label_during_rollback(self):
        result = exercise({'addLabelResponseFailure': True})
        self.assert_last_status(result, 'failure')
        self.assertEqual(
            [
                call[0]
                for call in result['calls']
                if call[0] in ('add-label', 'remove-label')
            ],
            ['add-label', 'remove-label'],
        )
        self.assertEqual(result['labels'], [])
        self.assertIn('Label response lost', result['error'])

    def test_unknown_labels_after_pr_read_error_still_remove(self):
        result = exercise({'unreadableBeforeFinal': True})
        self.assert_last_status(result, 'failure')
        self.assertEqual(
            [call for call in result['calls'] if call[0] == 'remove-label'],
            [['remove-label', 'ci-passed']],
        )

    def test_removal_404_confirms_absence_without_removing_other_labels(self):
        result = exercise(
            {
                'removeLabelNotFound': True,
                'conclusion': 'skipped',
                'pr': {'labels': [{'name': 'ci-passed'}, {'name': 'approved'}]},
            }
        )
        self.assertNotIn('error', result)
        self.assertEqual(result['labels'], [{'name': 'approved'}])
        self.assertEqual(
            [call for call in result['calls'] if call[0] == 'remove-label'],
            [['remove-label', 'ci-passed']],
        )

    def test_complete_ci_publishes_pending_then_success(self):
        result = exercise()
        self.assertEqual(result['calls'][0], ['status', 'pending', 'head'])
        self.assert_last_status(result, 'success')

    def test_changing_check_count_keeps_gate_pending_until_retry(self) -> None:
        result = exercise({'changingCheckCount': True})
        self.assertEqual(
            [call[1] for call in result['calls'] if call[0] == 'status'],
            ['pending', 'success'],
        )

    def test_verified_ci_does_not_require_approval_label(self):
        for schedule in [False, True]:
            for labels in [[], ['ok-to-test']]:
                with self.subTest(schedule=schedule, labels=labels):
                    result = exercise(
                        {
                            'schedule': schedule,
                            'pr': {
                                'labels': [{'name': name} for name in labels]
                            },
                        }
                    )
                    self.assertEqual(result['outputs']['ready'], 'true')
                    self.assert_last_status(result, 'success')
                    self.assertEqual(
                        json.loads(result['outputs']['snapshot']),
                        [7, 'open', 'head', 'master', 'b' * 40, False],
                    )

    def test_membership_file_is_not_required_for_ci_publication(self):
        with mock.patch.dict(
            os.environ,
            {'KUBEFLOW_MEMBERS_FILE': '/nonexistent/kubeflow-members.json'},
        ):
            self.assert_last_status(exercise(), 'success')

    def test_explicit_hold_blocks_authors_even_with_approval_label(self):
        for author in ['outsider', 'dependabot[bot]']:
            for approved in [False, True]:
                with self.subTest(author=author, approved=approved):
                    labels = ['needs-ok-to-test']
                    if approved:
                        labels.append('ok-to-test')
                    result = exercise(
                        {
                            'pr': {
                                'user': {'login': author},
                                'author_association': 'MEMBER',
                                'labels': [{'name': name} for name in labels],
                            }
                        }
                    )
                    self.assert_last_status(result, 'failure')
                    self.assertNotIn('ready', result['outputs'])

    def test_failed_external_check_blocks_otherwise_complete_workflows(self):
        result = exercise({'checksPassed': False})
        self.assert_last_status(result, 'failure')
        self.assertEqual(
            result['descriptions'][-1], 'Check DCO (app 1861): failure'
        )

    def test_missing_workflows_never_authorize_check_validation(self):
        result = exercise({'missing': True})
        self.assertEqual(result['outputs']['ready'], 'false')
        self.assert_last_status(result, 'pending')

    def test_recovery_revisits_legacy_and_changed_base_success(self):
        script = r"""
const {recoveryCandidates} = require(process.argv[1]);
const requests = [];
const prs = ['success', 'failure', 'pending', 'missing', 'untrusted', 'revoked', 'stale-success', 'legacy-success', 'retarget-success'].map((state, i) => ({
  number: i + 1, head: {sha: (i + 1).toString(16).padStart(40, '0')}, fixtureState: state, base: {ref: 'master', sha: 'b'.repeat(40)}, user: {login: state === 'untrusted' ? 'human' : 'dependabot[bot]'},
  labels: state === 'revoked' ? [{name: 'needs-ok-to-test'}] : [], author_association: 'NONE',
}));
const github = {paginate: async () => prs, rest: {pulls: {list: {}}, git: {
  getRef: async () => ({data: {object: {sha: 'b'.repeat(40)}}}),
}, repos: {
  getCombinedStatusForRef: async ({ref}) => {
    requests.push(ref);
    const state = ref.endsWith('success') ? 'success' : ref === 'untrusted' ? 'failure' : ref;
    const description = ref === 'legacy-success' ? 'Expected CI and all checks passed for this head.' :
      ref === 'stale-success' ? 'Expected CI and all checks passed; base policy f5b15f0f51bf0e3cbf5297bbe7629a426d5320f3955fbeb78d2de0c60e0e19a8.' : ref === 'retarget-success' ? 'Expected CI and all checks passed; base policy 3088c340a17fbd230c03d711b568e0962de9b3aa3565c6ab227bd0638dae905e.' : 'Expected CI and all checks passed; base policy bf60a45a7f48d31d1cf806d3517d6cc8d24985621eaf55baea8599faee6e508c.';
    return {data: {statuses: ref === 'missing' ? [] : [{context: 'ci-passed', state, description}]}};
  },
}}};
github.graphql = async (query, variables) => {
  const repository = {nameWithOwner: 'o/r'};
  for (const [name, oid] of Object.entries(variables)) {
    if (!name.startsWith('sha')) continue;
    const pr = prs.find(pr => pr.head.sha === oid);
    const {data} = await github.rest.repos.getCombinedStatusForRef({ref: pr.fixtureState});
    const status = data.statuses[0];
    repository[`head${name.slice(3)}`] = {__typename: 'Commit', oid,
      status: {context: status ? {...status, state: status.state.toUpperCase()} : null}};
  }
  return {repository};
};
github.paginate.iterator = async function* (method, params) {
  yield {data: {statuses: [{context: 'other', state: 'success'}]}};
  yield await github.rest.repos.getCombinedStatusForRef(params);
};
recoveryCandidates({github, context: {repo: {owner: 'o', repo: 'r'}}, root: process.argv.at(-1)}).then(result => {
  console.log(JSON.stringify({result: result.map(pr => ({...pr,
    head: prs.find(item => item.number === pr.number).fixtureState})), requests}));
}).catch(e => {console.error(e); process.exit(1);});
"""
        result = run_with_disabled_policy(['node', '-e', script, str(MODULE)])
        actual = json.loads(result.stdout)
        self.assertEqual(
            actual['result'],
            [
                {'number': 2, 'head': 'failure'},
                {'number': 3, 'head': 'pending'},
                {'number': 4, 'head': 'missing'},
                {'number': 5, 'head': 'untrusted'},
                {'number': 7, 'head': 'stale-success'},
                {'number': 8, 'head': 'legacy-success'},
                {'number': 9, 'head': 'retarget-success'},
            ],
        )
        self.assertEqual(
            actual['requests'],
            [
                'success',
                'failure',
                'pending',
                'missing',
                'untrusted',
                'stale-success',
                'legacy-success',
                'retarget-success',
            ],
        )

    def test_recovery_revokes_green_when_base_tip_advances(self):
        script = r"""
const {recoveryCandidates} = require(process.argv[1]);
const crypto = require('node:crypto');
const B1 = 'a'.repeat(40);
const B2 = 'c'.repeat(40);
const publishedStamp = crypto.createHash('sha256')
  .update(JSON.stringify(['master', B1])).digest('hex');
async function run(liveTip) {
  const pr = {number: 42, head: {sha: 'd'.repeat(40)}, base: {ref: 'master', sha: B1},
    labels: [], author_association: 'NONE'};
  const github = {rest: {pulls: {list: {}},
    git: {getRef: async () => ({data: {object: {sha: liveTip}}})},
    repos: {getCombinedStatusForRef: async ({ref}) => ({
      data: {statuses: [{context: 'ci-passed', state: 'success',
        description: 'Expected CI and all checks passed; base policy ' + publishedStamp + '.'}]}
    })}}};
  github.graphql = async (query, variables) => {
    const {data} = await github.rest.repos.getCombinedStatusForRef({ref: variables.sha0});
    return {repository: {nameWithOwner: 'o/r', head0: {__typename: 'Commit', oid: variables.sha0,
      status: {context: {...data.statuses[0], state: 'SUCCESS'}}}}};
  };
  github.paginate = async () => [pr];
  github.paginate.iterator = async function* (method, params) {
    yield {data: {statuses: [{context: 'other', state: 'success'}]}};
    yield await github.rest.repos.getCombinedStatusForRef(params);
  };
  return recoveryCandidates({github, context: {repo: {owner: 'o', repo: 'r'}}, root: process.argv.at(-1)});
}
(async () => {
  const advancedStamp = crypto.createHash('sha256')
    .update(JSON.stringify(['master', B2])).digest('hex');
  const noAdvance = await run(B1);
  const advanced = await run(B2);
  console.log(JSON.stringify({noAdvance, advanced, publishedStamp, advancedStamp}));
})().catch(e => {console.error(e); process.exit(1);});
"""
        result = run_with_disabled_policy(['node', '-e', script, str(MODULE)])
        actual = json.loads(result.stdout)
        self.assertNotEqual(actual['publishedStamp'], actual['advancedStamp'])
        self.assertEqual(actual['noAdvance'], [])
        self.assertEqual(actual['advanced'], [{'number': 42, 'head': 'd' * 40}])

    def test_base_advance_revokes_stale_green_across_full_reconciliation(self):
        self.assert_base_advance_revokes_stale_green('master')

    def test_main_base_advance_revokes_stale_green(self):
        self.assert_base_advance_revokes_stale_green('main')

    def assert_base_advance_revokes_stale_green(self, branch):
        B1 = 'a' * 40
        B2 = 'c' * 40
        published_stamp = hashlib.sha256(
            json.dumps([branch, B1], separators=(',', ':')).encode()
        ).hexdigest()
        initial = (
            'Expected CI and all checks passed; base policy '
            + published_stamp
            + '.'
        )
        # The PR's frozen base is B1 but master has advanced to B2. Its stored
        # ci-passed success is stamped B1, and the run was created before B2
        # became reachable on master. Reconciliation must revoke the green
        # (pending) using the run's immutable creation time against B2's push
        # arrival time, and the next sweep must STILL select the PR. Cover both
        # the run-scoped association (already mutated to B2) and the
        # empty-pull_requests fallback.
        for run_pull_requests in (
            [],
            [
                {
                    'number': 7,
                    'base': {
                        'ref': branch,
                        'sha': B2,
                    },
                }
            ],
        ):
            with self.subTest(run_pull_requests=run_pull_requests):
                result = exercise(
                    {
                        'schedule': True,
                        'verifyRecovery': True,
                        'baseTip': B2,
                        'baseArrivedAt': '2026-09-07T12:00:00Z',
                        'pr': {
                            'labels': [{'name': 'ci-passed'}],
                            'base': {
                                'sha': B1,
                                'ref': branch,
                                'repo': {
                                    'full_name': 'kubeflow/pipelines',
                                },
                            },
                        },
                        'initialStatus': 'success',
                        'initialDescription': initial,
                        'runPatch': {
                            'pull_requests': run_pull_requests,
                        },
                    }
                )
                # Discovery: the stale success (stamped B1) is selected because
                # the live tip B2 no longer matches the stored stamp.
                self.assertEqual(
                    result['recoveryBefore'],
                    [{'number': 7, 'head': 'a' * 40}],
                    result,
                )
                # Reconciliation revokes the green instead of re-stamping it.
                self.assertNotIn(
                    ['status', 'success', 'a' * 40], result['calls']
                )
                self.assertEqual(
                    [call for call in result['calls'] if call[0] == 'status'][
                        -1
                    ],
                    ['status', 'pending', 'a' * 40],
                )
                self.assertNotIn(['add-label', ['ci-passed']], result['calls'])
                self.assertIn(['remove-label', 'ci-passed'], result['calls'])
                # Next sweep still selects the PR: it is not green.
                self.assertEqual(
                    result['recoveryAfter'],
                    [{'number': 7, 'head': 'a' * 40}],
                    result,
                )

    def test_success_records_the_validated_base_policy(self):
        result = exercise()
        self.assert_last_status(result, 'success')
        self.assertEqual(
            result['descriptions'][-1],
            'Expected CI and all checks passed; base policy bf60a45a7f48d31d1cf806d3517d6cc8d24985621eaf55baea8599faee6e508c.',
        )

    def test_green_recovery_requires_newly_enabled_upgrade_workflow(self):
        for policy, expected in [('paused', 'success'), ('enabled', 'pending')]:
            with self.subTest(policy=policy):
                result = exercise(
                    {
                        'schedule': True,
                        'initialStatus': 'success',
                        'upgradePolicy': policy,
                    }
                )
                self.assert_last_status(result, expected)
                if policy == 'enabled':
                    self.assertEqual(result['outputs']['ready'], 'false')
                    self.assertNotIn(
                        ['status', 'success', 'head'], result['calls']
                    )

    def test_external_check_finishing_after_final_workflow_recovers(self):
        self.assert_last_status(
            exercise({'workflowRun': True, 'checksPassed': False}), 'failure'
        )
        self.assert_last_status(exercise({'schedule': True}), 'success')

    def test_scheduled_recovery_preserves_safety_checks(self):
        for options in [
            {'checksPassed': False},
            {'retarget': True},
            {'missing': True, 'registrationStartedAt': '2026-09-07T11:00:00Z'},
            {'pr': {'labels': [{'name': 'needs-ok-to-test'}]}},
            {'drift': 'rerun'},
            {'apiFailure': True},
        ]:
            with self.subTest(options=options):
                self.assert_last_status(
                    exercise({'schedule': True, **options}), 'failure'
                )
        self.assertEqual(
            exercise({'schedule': True, 'oldHead': True})['calls'], []
        )
        self.assertEqual(
            exercise({'schedule': True, 'pr': {'state': 'closed'}})['calls'], []
        )

    def test_status_read_failure_still_invalidates_but_cannot_succeed(self):
        result = exercise(
            {
                'schedule': True,
                'initialStatus': 'success',
                'statusReadFailure': True,
            }
        )
        self.assert_last_status(result, 'failure')
        self.assertNotIn(['status', 'success', 'head'], result['calls'])
        self.assertIn('Status read unavailable', result['error'])

    def test_repeated_failing_sweeps_do_not_exhaust_status_history(self):
        description = 'Check DCO (app 1861): failure'
        result = exercise(
            {
                'schedule': True,
                'checksPassed': False,
                'initialStatus': 'failure',
                'initialDescription': description,
                'cycles': 6,
            }
        )
        self.assertEqual([c for c in result['calls'] if c[0] == 'status'], [])
        self.assertEqual(result['status'], 'failure')
        result = exercise(
            {
                'schedule': True,
                'checksPassed': False,
                'initialStatus': 'failure',
                'initialDescription': description,
                'cycles': 6,
                'recoverLast': True,
            }
        )
        self.assertEqual(
            [c for c in result['calls'] if c[0] == 'status'],
            [['status', 'success', 'head']],
        )

    def test_recovery_refreshes_legacy_failure_with_current_workflow_reason(
        self,
    ):
        legacy_reason = 'Cannot verify CI evidence; inspect CI Check and retry.'
        for options, expected in [
            (
                {'conclusion': 'skipped'},
                '.github/workflows/frontend.yml: latest run is completed/skipped',
            ),
            (
                {
                    'missing': True,
                    'registrationStartedAt': '2026-09-07T11:00:00Z',
                },
                '.github/workflows/frontend.yml: expected workflow has not registered after 15 minutes; inspect its trigger and approval state',
            ),
        ]:
            with self.subTest(options=options):
                result = exercise(
                    {
                        'schedule': True,
                        'initialStatus': 'failure',
                        'initialDescription': legacy_reason,
                        'cycles': 6,
                        **options,
                    }
                )
                self.assertEqual(
                    [c for c in result['calls'] if c[0] == 'status'],
                    [['status', 'failure', 'head']],
                )
                self.assertEqual(result['descriptions'], [expected])
                self.assertEqual(
                    result['targetUrls'],
                    ['https://github.com/kubeflow/pipelines/actions/runs/99'],
                )

    def test_repeated_label_failure_preserves_workflow_reason_without_churn(
        self,
    ):
        result = exercise(
            {
                'schedule': True,
                'initialStatus': 'failure',
                'initialDescription': 'Legacy failure',
                'conclusion': 'skipped',
                'removeLabelFailure': True,
                'pr': {'labels': [{'name': 'ci-passed'}]},
                'cycles': 6,
            }
        )
        self.assertEqual(
            [c for c in result['calls'] if c[0] == 'status'],
            [['status', 'failure', 'head']],
        )
        self.assertEqual(
            result['descriptions'],
            ['.github/workflows/frontend.yml: latest run is completed/skipped'],
        )
        self.assertEqual(result['status'], 'failure')
        self.assertIn('Label write unavailable', result['error'])

    def test_recovery_publishes_each_changed_reason_once_then_success(self):
        reason = '.github/workflows/frontend.yml: latest run is completed/'
        result = exercise(
            {
                'schedule': True,
                'initialStatus': 'failure',
                'initialDescription': reason + 'skipped',
                'conclusions': ['skipped', 'failure', 'failure', 'success'],
                'cycles': 4,
            }
        )
        self.assertEqual(
            [c for c in result['calls'] if c[0] == 'status'],
            [['status', 'failure', 'head'], ['status', 'success', 'head']],
        )
        self.assertEqual(result['descriptions'][0], reason + 'failure')
        self.assertEqual(
            result['targetUrls'],
            [
                'https://github.com/kubeflow/pipelines/actions/runs/100',
                'https://github.com/kubeflow/pipelines/actions/runs/102',
            ],
        )

    def test_repeated_long_failure_descriptions_compare_published_length(self):
        workflow_name = 'frontend-' + 'x' * 120 + '.yml'
        reason = (
            f'.github/workflows/{workflow_name}: '
            'latest run is completed/skipped'
        )
        result = exercise(
            {
                'schedule': True,
                'initialStatus': 'failure',
                'initialDescription': 'Legacy failure',
                'workflowName': workflow_name,
                'conclusions': ['skipped', 'failure', 'failure'],
                'cycles': 3,
            }
        )
        self.assertEqual(
            [c for c in result['calls'] if c[0] == 'status'],
            [['status', 'failure', 'head']],
        )
        self.assertEqual(result['descriptions'], [reason[:140]])
        self.assertEqual(len(result['descriptions'][0]), 140)

    def test_negative_evidence_waits_for_next_reconciliation_to_recover(self):
        result = exercise({'conclusion': 'skipped', 'recoverBeforeFinal': True})
        self.assertEqual(result['outputs']['ready'], 'false')
        self.assert_last_status(result, 'failure')
        self.assertIn('completed/skipped', result['descriptions'][-1])
        self.assert_last_status(exercise({'workflowRun': True}), 'success')

    def test_queued_recovery_invalidates_success_when_checks_change(self):
        result = exercise(
            {
                'schedule': True,
                'checksPassed': False,
                'initialStatus': 'success',
            }
        )
        self.assertEqual(
            [c for c in result['calls'] if c[0] == 'status'],
            [['status', 'pending', 'head'], ['status', 'failure', 'head']],
        )

    def test_existing_pr_hold_is_never_removed(self):
        for hold in ['do-not-merge/hold', 'needs-ok-to-test']:
            for passed in [True, False]:
                with self.subTest(hold=hold, passed=passed):
                    result = exercise(
                        {
                            'schedule': True,
                            'checksPassed': passed,
                            'pr': {
                                'labels': [
                                    {'name': hold},
                                    {'name': 'ci-passed'},
                                ]
                            },
                        }
                    )
                    labels = [
                        call
                        for call in result['calls']
                        if call[0] in ('add-label', 'remove-label')
                    ]
                    self.assertTrue(labels)
                    self.assertIn({'name': hold}, result['labels'])
                    for call in labels:
                        self.assertIn(
                            call,
                            [
                                ['add-label', ['ci-passed']],
                                ['remove-label', 'ci-passed'],
                            ],
                        )

    def test_rerun_lifecycle(self):
        for status in ['queued', 'in_progress', 'waiting']:
            with self.subTest(status=status):
                self.assert_last_status(
                    exercise({'workflowRun': True, 'runStatus': status}),
                    'pending',
                )
        for conclusion in [
            'cancelled',
            'failure',
            'timed_out',
            'action_required',
            'stale',
            'skipped',
            'neutral',
        ]:
            with self.subTest(conclusion=conclusion):
                self.assert_last_status(
                    exercise({'workflowRun': True, 'conclusion': conclusion}),
                    'failure',
                )
        self.assert_last_status(exercise({'workflowRun': True}), 'success')

    def test_rerun_clears_previous_failure_to_pending_without_status_churn(
        self,
    ):
        for schedule in [False, True]:
            result = exercise(
                {
                    'schedule': schedule,
                    'workflowRun': not schedule,
                    'initialStatus': 'failure',
                    'initialDescription': 'Earlier failed attempt',
                    'runStatus': 'in_progress',
                    'cycles': 6,
                }
            )
            self.assertEqual(
                [c for c in result['calls'] if c[0] == 'status'],
                [['status', 'pending', 'head']],
            )
            self.assertNotIn(['add-label', ['ci-passed']], result['calls'])

    def test_external_pending_is_pending_and_recovers(self):
        result = exercise({'checkStatus': 'in_progress'})
        self.assert_last_status(result, 'pending')
        self.assertNotIn(['add-label', ['ci-passed']], result['calls'])
        self.assert_last_status(exercise({'schedule': True}), 'success')

    def test_actual_failure_wins_over_other_pending_evidence(self):
        self.assert_last_status(
            exercise({'runStatus': 'in_progress', 'checksPassed': False}),
            'failure',
        )
        self.assert_last_status(
            exercise({'conclusion': 'failure', 'checkStatus': 'in_progress'}),
            'failure',
        )

    def test_interrupted_preparation_still_prevents_success(self):
        result = exercise({'preparationInterrupted': True})
        self.assert_last_status(result, 'failure')
        self.assertIn(
            'CI preparation did not finish', result['descriptions'][-1]
        )

    def test_external_rerun_during_publication_revokes_success_to_pending(self):
        result = exercise({'drift': 'external-rerun'})
        self.assertIn(['status', 'success', 'head'], result['calls'])
        self.assert_last_status(result, 'pending')
        self.assertEqual(result['calls'][-1], ['remove-label', 'ci-passed'])

    def test_malformed_expected_workflow_metadata_cannot_publish_success(self):
        for field, value in [
            ('id', None),
            ('run_attempt', 0),
            ('created_at', 'invalid'),
            ('run_started_at', None),
        ]:
            with self.subTest(field=field):
                result = exercise({'runPatch': {field: value}})
                self.assert_last_status(result, 'failure')
                self.assertNotIn(['status', 'success', 'head'], result['calls'])
                self.assertNotIn(['add-label', ['ci-passed']], result['calls'])

    def test_external_api_failure_cannot_publish_success(self):
        result = exercise({'checkApiFailure': True})
        self.assert_last_status(result, 'failure')
        self.assertNotIn(['status', 'success', 'head'], result['calls'])

    def test_unmatched_actions_check_waits_for_its_suite(self) -> None:
        for patch in [
            {},
            {'status': 'queued', 'conclusion': None},
            {'conclusion': 'skipped'},
        ]:
            with self.subTest(patch=patch):
                result = exercise({'actionsCheck': patch})
                self.assert_last_status(result, 'pending')
                self.assertNotIn(['add-label', ['ci-passed']], result['calls'])
                self.assertIn('Unit tests', result['descriptions'][-1])
        run = {
            'id': 10,
            'workflow_id': 7,
            'path': '.github/workflows/tests.yml',
            'check_suite_id': 901,
            'head_sha': 'head',
            'event': 'pull_request',
            'run_attempt': 1,
            'created_at': '2026-09-27T10:00:00Z',
            'run_started_at': '2026-09-27T10:00:00Z',
            'status': 'completed',
            'conclusion': 'success',
        }
        recovered = exercise(
            {
                'actionsCheck': {},
                'cycles': 2,
                'discoveredRunsByCycle': [[], [run]],
            }
        )
        self.assert_last_status(recovered, 'success')
        self.assertNotIn(['status', 'failure', 'head'], recovered['calls'])

    def test_unmatched_actions_check_respects_deadline_and_failures(
        self,
    ) -> None:
        expired = exercise(
            {
                'actionsCheck': {},
                'statusHistory': [
                    {
                        'context': 'ci-passed',
                        'created_at': '2026-09-07T11:00:00Z',
                    },
                ],
            }
        )
        self.assert_last_status(expired, 'failure')
        self.assertIn('15 minutes', expired['descriptions'][-1])
        for options in [
            {'actionsCheck': {'conclusion': 'failure'}},
            {'actionsCheck': {'check_suite': {}}},
            {'actionsCheck': {}, 'checksPassed': False},
            {'actionsCheck': {}, 'discoveredRunsFailure': True},
            {'actionsCheck': {}, 'registrationStartedAt': 'invalid'},
        ]:
            with self.subTest(options=options):
                self.assert_last_status(exercise(options), 'failure')

    def test_late_check_has_its_own_bounded_registration_window(self) -> None:
        for conclusion in ('success', 'cancelled'):
            for recent in (True, False):
                with self.subTest(conclusion=conclusion, recent=recent):
                    result = exercise(
                        {
                            'actionsCheck': {
                                'name': 'queue_admission / reconcile',
                                'conclusion': conclusion,
                                'started_at': '2026-09-07T11:00:00Z',
                            },
                            'recentCheck': recent,
                            'registrationStartedAt': '2026-09-07T10:00:00Z',
                        }
                    )
                    self.assert_last_status(
                        result, 'pending' if recent else 'failure'
                    )

    def test_check_clock_skew(self) -> None:
        for timestamp, state in (
            ('2026-09-07T12:00:01Z', 'pending'),
            ('2026-09-07T12:01:00.500Z', 'pending'),
            ('2026-09-07T12:01:00.501Z', 'failure'),
            ('invalid', 'failure'),
        ):
            with self.subTest(timestamp=timestamp):
                result = exercise(
                    {
                        'actionsCheck': {'started_at': timestamp},
                        'now': '2026-09-07T12:00:00.500Z',
                    }
                )
                self.assert_last_status(result, state)
                if state == 'failure':
                    self.assertIn('start time', result['descriptions'][-1])

    def test_registration_expires_during_status_lookup(self) -> None:
        result = exercise(
            {
                'actionsCheck': {},
                'initialStatus': True,
                'registrationStartedAt': '2026-09-07T12:00:00Z',
                'now': '2026-09-07T12:14:59Z',
                'afterHistory': '2026-09-07T12:15:01Z',
            }
        )
        self.assert_last_status(result, 'failure')
        self.assertIn('15 minutes', result['descriptions'][-1])

    def test_retarget_restarts_registration_for_an_older_check(self) -> None:
        result = exercise(
            {
                'retarget': True,
                'fresh': True,
                'now': '2026-09-07T12:02:00Z',
                'actionsCheck': {'started_at': '2026-09-07T11:00:00Z'},
            }
        )
        self.assert_last_status(result, 'pending')

    def test_unmatched_actions_check_after_green_revokes_success(self) -> None:
        result = exercise({'actionsCheck': {}, 'onlyAfterGreen': True})
        self.assertIn(['status', 'success', 'head'], result['calls'])
        self.assert_last_status(result, 'pending')
        self.assertNotIn({'name': 'ci-passed'}, result['labels'])

    def test_registration_deadline_uses_earliest_status_not_latest(self):
        result = exercise(
            {
                'missing': True,
                'statusHistory': [
                    {
                        'context': 'ci-passed',
                        'created_at': '2026-09-07T11:00:00Z',
                    },
                ],
            }
        )
        self.assert_last_status(result, 'failure')
        self.assertIn('after 15 minutes', result['descriptions'][-1])

    def test_invalid_registration_timestamp_fails_closed(self):
        result = exercise({'missing': True, 'registrationStartedAt': 'invalid'})
        self.assert_last_status(result, 'failure')
        self.assertIn('registration timestamp', result['error'])

    def test_retarget_survives_label_reopen_and_stale_completion(self):
        for action in ['edited', 'labeled', 'reopened']:
            with self.subTest(action=action):
                self.assert_last_status(
                    exercise({'retarget': True, 'action': action}), 'failure'
                )
        self.assert_last_status(
            exercise({'retarget': True, 'workflowRun': True}), 'failure'
        )

    def test_rerunning_old_workflow_after_retarget_is_not_fresh_evidence(self):
        # The fixture attempt starts after the retarget but was created before it.
        self.assert_last_status(exercise({'retarget': True}), 'failure')

    def test_new_execution_after_retarget_recovers(self):
        self.assert_last_status(
            exercise({'retarget': True, 'fresh': True}), 'success'
        )

    def test_held_and_closed_prs_fail(self):
        for pr in [
            {'labels': [{'name': 'needs-ok-to-test'}]},
            {'state': 'closed'},
        ]:
            with self.subTest(pr=pr):
                self.assert_last_status(exercise({'pr': pr}), 'failure')

    def test_closed_unmerged_pr_invalidates_prior_success_without_polling(self):
        result = exercise(
            {
                'action': 'closed',
                'initialStatus': 'success',
                'pr': {
                    'labels': [{'name': 'ci-passed'}],
                    'state': 'closed',
                    'merged': False,
                },
            }
        )
        self.assertNotIn('error', result)
        self.assert_last_status(result, 'failure')
        self.assertNotIn('ready', result['outputs'])
        self.assertIn(['remove-label', 'ci-passed'], result['calls'])
        self.assertNotIn(['add-label', ['ci-passed']], result['calls'])
        self.assertNotIn(['status', 'success', 'head'], result['calls'])

    def test_merged_pr_preserves_published_status(self):
        result = exercise(
            {
                'action': 'closed',
                'initialStatus': 'success',
                'pr': {'state': 'closed', 'merged': True},
            }
        )
        self.assertNotIn('error', result)
        # prepare returns before emitting identity outputs, so the always()
        # finalize step is skipped entirely for a merged PR.
        self.assertNotIn('pr_number', result['outputs'])
        self.assertNotIn('head_sha', result['outputs'])
        self.assertNotIn('snapshot', result['outputs'])
        self.assertNotIn('ready', result['outputs'])
        self.assertEqual([c for c in result['calls'] if c[0] == 'status'], [])
        self.assertNotIn(['remove-label', 'ci-passed'], result['calls'])
        self.assertNotIn(['add-label', ['ci-passed']], result['calls'])

    def test_merge_during_success_publication_preserves_status(self):
        # The PR merges between the success write and the post-publication
        # re-read; finalize must not republish failure over the merged head.
        result = exercise(
            {
                'initialStatus': 'success',
                'drift': 'merged',
            }
        )
        self.assertNotIn('error', result)
        self.assertIn(['status', 'success', 'head'], result['calls'])
        self.assertNotIn(['status', 'failure', 'head'], result['calls'])
        self.assert_last_status(result, 'success')
        self.assertIn(['add-label', ['ci-passed']], result['calls'])

    def test_merge_during_reconciliation_preserves_status(self):
        # PR open when prepare runs (publishes provisional pending), merged by
        # the time finalize re-reads it. finalize must publish nothing.
        result = exercise(
            {
                'initialStatus': 'success',
                'mergeBeforeFinal': True,
            }
        )
        self.assertNotIn('error', result)
        self.assertEqual(
            [c for c in result['calls'] if c[0] == 'status'],
            [['status', 'pending', 'head']],
        )
        self.assertNotIn(['add-label', ['ci-passed']], result['calls'])

    def test_merge_before_finalize_read_failure_preserves_status(self):
        # PR merges between prepare and finalize, then finalize's first read
        # fails transiently. The catch re-reads, sees the PR merged, and must
        # not publish failure onto the merged head.
        result = exercise(
            {
                'initialStatus': 'success',
                'mergeBeforeFinal': True,
                'finalizeReadFailure': True,
            }
        )
        self.assertNotIn('error', result)
        self.assertEqual(
            [c for c in result['calls'] if c[0] == 'status'],
            [['status', 'pending', 'head']],
        )
        self.assertNotIn(['status', 'failure', 'head'], result['calls'])

    def test_merged_pr_resolve_failure_does_not_publish_failure(self):
        # A transient pull read failure on a merged PR's closed event must not
        # republish a failure onto the merged head.
        result = exercise(
            {
                'action': 'closed',
                'pr': {'state': 'closed', 'merged': True},
                'pullFailure': True,
            }
        )
        self.assertEqual([c for c in result['calls'] if c[0] == 'status'], [])

    def test_open_pr_resolve_failure_publishes_failure(self):
        result = exercise({'pullFailure': True})
        self.assertIn(['status', 'failure', 'head'], result['calls'])

    def test_revocation_before_publication_fails(self):
        self.assert_last_status(
            exercise({'revokeBeforeFinal': True}), 'failure'
        )

    def test_publication_reconciles_full_state_and_ci(self):
        for drift in [
            'hold',
            'base',
            'base-sha',
            'head',
            'closed',
            'rerun',
            'external-failure',
        ]:
            with self.subTest(drift=drift):
                self.assert_last_status(exercise({'drift': drift}), 'failure')

    def test_old_head_event_does_not_publish_to_new_head(self):
        self.assertEqual(exercise({'oldHead': True})['calls'], [])

    def test_ambiguous_workflow_mapping_does_not_guess(self):
        result = exercise({'workflowRun': True, 'ambiguous': True})
        self.assertIn('exactly one', result['error'])
        self.assert_last_status(result, 'failure')

    def test_api_failure_leaves_gate_failed(self):
        result = exercise({'apiFailure': True})
        self.assertIn('API unavailable', result['error'])
        self.assert_last_status(result, 'failure')

    def test_base_workflow_lookup_failure_cannot_publish_success(self):
        result = exercise({'inventoryFailure': True})
        self.assertIn('Workflow tree unavailable', result['error'])
        self.assert_last_status(result, 'failure')
        self.assertNotIn(['status', 'success', 'head'], result['calls'])

    def test_each_publication_boundary_reads_the_immutable_base(self):
        result = exercise()
        self.assert_last_status(result, 'success')
        reads = [c[1] for c in result['calls'] if c[0] == 'base-workflows']
        self.assertEqual(len(reads), 3)
        for read in reads:
            self.assertEqual(
                read,
                {
                    'owner': 'kubeflow',
                    'repo': 'pipelines',
                    'expression': 'b' * 40 + ':.github/workflows',
                },
            )

    REVOKE_SCRIPT = r"""
const {revokeStaleGreens} = require(process.argv[1]);
const crypto = require('node:crypto');
const B0 = 'b'.repeat(40);
const B1 = 'a'.repeat(40);
const B2 = 'c'.repeat(40);
const LIVE = process.argv[2];
const TIP = process.argv[3];
const ADVANCE_AFTER = process.argv[4] || undefined;
const FLIP = process.argv[5] || undefined;
const BRANCH = process.argv[6] || 'master';
const EVENT = process.argv[7] || 'push';
const refCalls = [];
let statusPaginationFlip = false;
let getRefCalls = 0;
const nextLiveTip = () => {
  const n = getRefCalls++;
  if (FLIP === 'status-pagination') return statusPaginationFlip ? B2 : LIVE;
  return (ADVANCE_AFTER !== undefined && n >= Number(ADVANCE_AFTER)) ? B2 : LIVE;
};
const stamp = base => crypto.createHash('sha256')
  .update(JSON.stringify([BRANCH, base])).digest('hex');
const successDesc = base =>
  'Expected CI and all checks passed; base policy ' + stamp(base) + '.';
const statuses = {
  stale: {state: 'success', description: successDesc(B0)},
  fresh: {state: 'success', description: successDesc(B2)},
  legacy: {state: 'success', description: 'Expected CI and all checks passed for this head.'},
  failure: {state: 'failure', description: 'some failure'},
  pending: {state: 'pending', description: 'some pending'},
  blocked: {state: 'success', description: successDesc(B1)},
};
let prs = FLIP === 'status-pagination'
  ? [{number: 1, head: {sha: 'fresh'}, base: {ref: BRANCH, sha: B1}, labels: []}]
  : [
  {number: 1, head: {sha: 'stale'}, base: {ref: BRANCH, sha: B1}, labels: []},
  {number: 2, head: {sha: 'fresh'}, base: {ref: BRANCH, sha: B1}, labels: []},
  {number: 3, head: {sha: 'legacy'}, base: {ref: BRANCH, sha: B1}, labels: []},
  {number: 4, head: {sha: 'failure'}, base: {ref: BRANCH, sha: B1}, labels: []},
  {number: 5, head: {sha: 'pending'}, base: {ref: BRANCH, sha: B1}, labels: []},
  {number: 6, head: {sha: 'blocked'}, base: {ref: BRANCH, sha: B1},
    labels: [{name: 'needs-ok-to-test'}]},
];
const hash = value => crypto.createHash('sha1').update(value).digest('hex');
if (FLIP === 'many-failed') {
  prs = Array.from({length: 122}, (_, i) => {
    const name = `failed-${i}`;
    statuses[name] = {state: 'failure', description: 'some failure'};
    return {number: i + 1, head: {sha: name}, base: {ref: BRANCH, sha: B1}, labels: []};
  });
}
const names = new Map(prs.map(pr => [hash(pr.head.sha), pr.head.sha]));
for (const pr of prs) pr.head.sha = hash(pr.head.sha);
const listCalls = [];
const batchSizes = [];
let statusReads = 0;
const writes = [];
const github = {
  graphql: async (query, variables) => {
    const repository = {nameWithOwner: 'kubeflow/pipelines'};
    const heads = Object.entries(variables).filter(([key]) => key.startsWith('sha'));
    batchSizes.push(heads.length);
    for (const [key, oid] of heads) {
      const status = statuses[names.get(oid)];
      repository[`head${key.slice(3)}`] = {__typename: 'Commit',
        oid: FLIP === 'malformed-batch' ? 'wrong-head' : oid,
        status: {context: status ? {context: 'ci-passed',
          state: status.state.toUpperCase(), description: status.description} : null}};
    }
    if (FLIP === 'fresh-after-batch') statuses.stale = {state: 'success', description: successDesc(TIP)};
    if (FLIP === 'negative-after-batch') statuses.stale = {state: 'pending', description: 'Rerun started'};
    return {repository};
  },
  rest: {pulls: {list: {}},
    git: {getRef: async request => {refCalls.push(request.ref); return {data: {object: {sha: nextLiveTip()}}};}},
    repos: {
    getCombinedStatusForRef: async ({ref}) => ({
      data: {statuses: statuses[names.get(ref)] ?
        [{context: 'ci-passed', ...statuses[names.get(ref)]}] : []}}),
    createCommitStatus: async request => {writes.push(request);},
  }},
  paginate: async (method, params) => {listCalls.push(params); return prs;},
};
github.paginate.iterator = async function* (method, params) {
  if (FLIP === 'status-pagination') {
    statusReads++;
    yield {data: {statuses: [{context: 'other', state: 'success'}]}};
    statusPaginationFlip = true;
  }
  statusReads++;
  yield await github.rest.repos.getCombinedStatusForRef(params);
};
const context = {repo: {owner: 'kubeflow', repo: 'pipelines'}, runId: 7, eventName: EVENT, ref: `refs/heads/${BRANCH}`};
revokeStaleGreens({github, context, tip: TIP, root: process.argv.at(-1)}).then(count => {
  console.log(JSON.stringify({count,
    writes: writes.map(write => ({...write, sha: names.get(write.sha)})),
    listCalls, refCalls, batchSizes, statusReads}));
}).catch(e => {console.error(e); process.exit(1);});
"""

    def _run_revoke(
        self,
        live_tip,
        tip,
        advance_after=None,
        flip=None,
        branch='master',
        event='push',
    ):
        argv = [
            'node',
            '-e',
            self.REVOKE_SCRIPT,
            str(MODULE),
            live_tip,
            tip,
            str(advance_after or ''),
            flip or '',
            branch,
            event,
        ]
        result = run_with_disabled_policy(argv)
        return json.loads(result.stdout)

    def test_push_revocation_revokes_only_stale_success(self):
        actual = self._run_revoke('c' * 40, 'c' * 40)
        self.assertEqual(actual['count'], 2)
        self.assertEqual(
            [write['sha'] for write in actual['writes']], ['stale', 'legacy']
        )
        for write in actual['writes']:
            self.assertEqual(write['context'], 'ci-passed')
            self.assertEqual(write['state'], 'failure')
            self.assertEqual(
                write['description'],
                'Base advanced; re-test against new master.',
            )
            self.assertLessEqual(len(write['description']), 140)
        self.assertEqual(actual['listCalls'][0]['base'], 'master')
        self.assertEqual(actual['listCalls'][0]['state'], 'open')
        self.assertEqual(actual['listCalls'][0]['per_page'], 100)

    def test_push_revocation_batches_failed_heads_without_individual_reads(
        self,
    ):
        actual = self._run_revoke('c' * 40, 'c' * 40, flip='many-failed')
        self.assertEqual(actual['writes'], [])
        self.assertEqual(actual['batchSizes'], [50, 50, 22])
        self.assertEqual(actual['statusReads'], 0)
        self.assertEqual(len(actual['refCalls']), 1)
        self.assertEqual(len(actual['listCalls']), 1)

    def test_push_revocation_rechecks_concurrent_fresh_or_negative_status(self):
        for flip in ('fresh-after-batch', 'negative-after-batch'):
            with self.subTest(flip=flip):
                actual = self._run_revoke('c' * 40, 'c' * 40, flip=flip)
                self.assertEqual(
                    [w['sha'] for w in actual['writes']], ['legacy']
                )
                self.assertEqual(actual['statusReads'], 2)

    def test_push_revocation_rejects_malformed_batch(self):
        with self.assertRaises(subprocess.CalledProcessError) as raised:
            self._run_revoke('c' * 40, 'c' * 40, flip='malformed-batch')
        self.assertIn(
            'Incomplete recovery commit response', raised.exception.stderr
        )

    def test_push_revocation_bails_when_master_has_advanced(self):
        # A delayed job for an older push (tip=B1) must not revoke a green
        # stamped for the newer live tip (B2); revokeStaleGreens resolves the
        # live tip and skips when it has moved past the triggering push.
        actual = self._run_revoke('c' * 40, 'a' * 40)
        self.assertEqual(actual['count'], 0)
        self.assertEqual(actual['writes'], [])
        self.assertEqual(actual['listCalls'], [])

    def test_push_revocation_revalidates_live_tip_mid_scan(self):
        # tip = B1. getRef returns B1 for the initial guard and the first PR,
        # then B2 for later PRs (master advanced mid-scan). A fresh B2-stamped
        # success appears on a later PR. The B1 job must revoke only the
        # pre-advance stale PR and BAIL before touching the fresh B2 success.
        actual = self._run_revoke('a' * 40, 'a' * 40, advance_after=2)
        self.assertEqual(actual['count'], 1)
        self.assertEqual([w['sha'] for w in actual['writes']], ['stale'])

    def test_push_revocation_revalidates_after_status_pagination(self):
        # tip = B1. The status lookup paginates: page 1 is an unrelated status,
        # then master advances B1->B2 and a fresh B2-stamped success is
        # published before page 2. The B1 job must read that fresh success,
        # re-check the live tip (now B2 != B1), and BAIL without writing failure.
        actual = self._run_revoke('a' * 40, 'a' * 40, flip='status-pagination')
        self.assertEqual(actual['count'], 0)
        self.assertEqual(actual['writes'], [])

    def test_main_push_revokes_only_main_stale_greens(self):
        actual = self._run_revoke('c' * 40, 'c' * 40, branch='main')
        self.assertEqual(
            [w['sha'] for w in actual['writes']], ['stale', 'legacy']
        )
        self.assertEqual(actual['listCalls'][0]['base'], 'main')
        self.assertEqual(set(actual['refCalls']), {'heads/main'})

    def test_main_queued_push_preserves_newer_success(self):
        for options in ({}, {'flip': 'status-pagination'}):
            with self.subTest(options=options):
                actual = self._run_revoke(
                    'a' * 40 if options else 'c' * 40,
                    'a' * 40,
                    branch='main',
                    **options,
                )
                self.assertEqual(actual['writes'], [])

    def test_main_retarget_requires_fresh_execution(self):
        for fresh, expected in [(False, 'failure'), (True, 'success')]:
            with self.subTest(fresh=fresh):
                result = exercise(
                    {
                        'retarget': True,
                        'fresh': fresh,
                        'pr': {
                            'base': {
                                'ref': 'main',
                                'sha': 'b' * 40,
                                'repo': {'full_name': 'kubeflow/pipelines'},
                            }
                        },
                    }
                )
                self.assert_last_status(result, expected)

    def test_release_base_remains_frozen(self):
        result = exercise(
            {
                'baseTip': 'c' * 40,
                'baseArrivedAt': '2026-09-07T12:00:00Z',
                'pr': {
                    'base': {
                        'ref': 'release-2.18',
                        'sha': 'b' * 40,
                        'repo': {'full_name': 'kubeflow/pipelines'},
                    }
                },
            }
        )
        self.assert_last_status(result, 'success')
        reads = [
            call[1]['expression']
            for call in result['calls']
            if call[0] == 'base-workflows'
        ]
        self.assertTrue(reads)
        self.assertEqual(set(reads), {'b' * 40 + ':.github/workflows'})

    def test_push_revocation_rejects_other_branches(self):
        for branch in ['release-2.18', 'feature', '../main', 'refs/heads/main']:
            with self.subTest(branch=branch):
                with self.assertRaises(subprocess.CalledProcessError) as raised:
                    self._run_revoke('c' * 40, 'c' * 40, branch=branch)
                self.assertIn(
                    'requires a push to master or main', raised.exception.stderr
                )

    def test_push_revocation_rejects_non_push_events(self):
        with self.assertRaises(subprocess.CalledProcessError) as raised:
            self._run_revoke(
                'c' * 40, 'c' * 40, branch='main', event='workflow_dispatch'
            )
        self.assertIn(
            'requires a push to master or main', raised.exception.stderr
        )

    def test_push_revocation_rejects_non_sha_tip(self):
        script = r"""
const {revokeStaleGreens} = require(process.argv[1]);
const github = {rest: {pulls: {list: {}}},
  paginate: async () => {throw new Error('must not list');}};
revokeStaleGreens({github, context: {repo: {owner: 'o', repo: 'r'}}, tip: 'main'})
  .then(() => console.log(JSON.stringify({error: null})))
  .catch(e => console.log(JSON.stringify({error: e.message})));
"""
        result = run_with_disabled_policy(['node', '-e', script, str(MODULE)])
        actual = json.loads(result.stdout)
        self.assertEqual(
            actual['error'], 'Stale revocation requires a full base commit SHA'
        )


if __name__ == '__main__':
    unittest.main()
