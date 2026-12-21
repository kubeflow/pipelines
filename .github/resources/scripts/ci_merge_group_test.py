#!/usr/bin/env python3
# Copyright 2026 The Kubeflow Authors
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
# http://www.apache.org/licenses/LICENSE-2.0
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
"""Exercise the trusted merge-group publisher against GitHub API fixtures."""

import json
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[3]
MODULE = ROOT / '.github/resources/scripts/ci_merge_group.js'
HEAD = 'a' * 40
BASE = 'b' * 40
REBUILT = 'c' * 40
BRANCH = 'gh-readonly-queue/master/pr-7-abcdef'


def lane(path='.github/workflows/frontend.yml', **overrides):
    return {
        'path': path,
        'name': 'Frontend Tests',
        'header_sha256': 'header',
        'pull_request': {'branches': ['master'], 'paths': ['frontend/**']},
        'merge_group': {'types': ['checks_requested'], 'branches': ['master']},
        **overrides,
    }


def good_run(**overrides):
    return {
        'id': 100,
        'path': '.github/workflows/frontend.yml',
        'run_attempt': 1,
        'event': 'merge_group',
        'head_sha': HEAD,
        'head_branch': BRANCH,
        'head_repository': {'full_name': 'owner/repo'},
        'repository': {'full_name': 'owner/repo'},
        'status': 'completed',
        'conclusion': 'success',
        'created_at': '2026-11-01T12:00:00Z',
        'run_started_at': '2026-11-01T12:00:00Z',
        'pull_requests': [],
        **overrides,
    }


def success_status(green):
    return {
        'state': 'SUCCESS',
        'context': 'ci-passed',
        'description': green['description'],
        'targetUrl': green['target_url'],
        'creator': {'__typename': 'Bot', 'login': 'github-actions'},
    }


def reconcile(runs=None, lanes=None, event=None, refs=None, **overrides):
    workflows = [lane()] if lanes is None else lanes
    fixture = {
        'runs': [good_run()] if runs is None else runs,
        'refs': {} if refs is None else refs,
        'context': {
            'eventName': 'workflow_run',
            'repo': {'owner': 'owner', 'repo': 'repo'},
            'runId': 123,
            'payload': {'workflow_run': good_run() if event is None else event},
        },
        'inventory': {'version': 1, 'workflows': workflows},
        'workflowFiles': [
            {'path': item['path'], 'header_sha256': item['header_sha256']}
            for item in workflows
        ],
        **overrides,
    }
    script = f"""
const gate = require({json.dumps(str(MODULE))});
const fixture = {json.dumps(fixture)};
const writes = [], requests = [], inventoryRequests = [], infos = [];
const refCounts = new Map();
let runCount = 0, triggerCount = 0;
let queueCount = 0, prCount = 0, defaultBranchCount = 0;
const github = {{
  rest: {{
    pulls: {{get: async () => ({{data: fixture.queuePRs[Math.min(prCount++, fixture.queuePRs.length - 1)]}})}},
    git: {{getRef: async options => {{
      requests.push({{route: 'ref', options}});
      const count = refCounts.get(options.ref) || 0;
      refCounts.set(options.ref, count + 1);
      const values = fixture.refs[options.ref] ||
        [['heads/master', 'heads/main', 'heads/release-2.18'].includes(options.ref) ? {json.dumps(BASE)} : {json.dumps(HEAD)}];
      const sha = values[Math.min(count, values.length - 1)];
      if (sha === null) throw Object.assign(new Error('Ref not found'), {{status: 404}});
      return {{data: {{ref: 'refs/' + options.ref, object: {{type: 'commit', sha}}}}}};
    }}}},
    actions: {{listWorkflowRunsForRepo: 'runs',
      getWorkflowRunAttempt: async options => {{
        if (fixture.writerError) throw new Error('Writer API unavailable');
        if (options.run_id !== 456 || options.attempt_number !== 2) throw new Error('Wrong writer');
        return {{data:fixture.writer}};
      }},
      listJobsForWorkflowRunAttempt: async () => {{
        if (fixture.jobsError) throw new Error('Jobs API unavailable');
        return {{data: {{jobs: fixture.jobs, total_count: fixture.jobs.length}}}};
      }},
      getWorkflowRun: async options => {{
      requests.push({{route: 'trigger', options}});
      if (fixture.triggerError) throw new Error('Trigger API unavailable');
      if (queueCount && fixture.afterQueueRuns?.[options.run_id]) {{
        return {{data: fixture.afterQueueRuns[options.run_id]}};
      }}
      if (fixture.liveRuns && options.run_id in fixture.liveRuns) {{
        return {{data: fixture.liveRuns[options.run_id]}};
      }}
      const snapshots = fixture.triggerSnapshots || [fixture.context.payload.workflow_run];
      return {{data: snapshots[Math.min(triggerCount++, snapshots.length - 1)]}};
    }}}},
    repos: {{listCommitStatusesForRef: 'receipts', get: async options => {{
      requests.push({{route: 'repository', options}});
      const defaults = fixture.defaultBranches || ['master'];
      return {{data: {{full_name: 'owner/repo',
        default_branch: defaults[Math.min(defaultBranchCount++, defaults.length - 1)]}}}};
    }}, createCommitStatus: async options => {{
      requests.push({{route: 'write', state: options.state}});
      writes.push(options);
      return {{data: options}};
    }}}},
  }},
  paginate: async (route, options) => {{
    requests.push({{route, options}});
    if (route.includes('/rules/branches/')) {{
      if (fixture.rulesError) throw new Error('Rules API unavailable');
      return fixture.rules || [{{type: 'merge_queue'}}];
    }}
    if (route === 'receipts') {{
      if (options.ref !== {json.dumps(HEAD)}) throw new Error('Wrong candidate');
      return fixture.receipts || [];
    }}
    if (route !== 'runs') throw new Error('Unexpected API route: ' + route);
    if (fixture.runsError) throw new Error('API unavailable');
    if (fixture.runSnapshots) {{
      return fixture.runSnapshots[Math.min(runCount++, fixture.runSnapshots.length - 1)];
    }}
    return fixture.runs;
  }},
  graphql: async (query, options) => {{
    requests.push({{route: 'graphql'}});
    if (query.includes('query RecoveryStatuses')) {{
      if (options.sha0 !== {json.dumps(HEAD)}) throw new Error('Wrong candidate SHA');
      return {{repository: {{nameWithOwner: 'owner/repo', head0: {{__typename: 'Commit', oid: options.sha0, status: {{context: fixture.priorStatus || null}}}}}}}};
    }}
    if (query.includes('query QueuePolicies')) {{
      const repository = {{nameWithOwner: 'owner/repo'}};
      for (const match of query.matchAll(/pr([0-9]+): pullRequest/g)) {{
        const pr = fixture.queuePRs[Math.min(prCount++, fixture.queuePRs.length - 1)];
        repository['pr' + match[1]] = {{id: pr.node_id, number: pr.number,
          state: pr.state.toUpperCase(), isDraft: pr.draft, merged: pr.merged,
          headRefOid: pr.head.sha, baseRefName: pr.base.ref,
          baseRepository: {{nameWithOwner: pr.base.repo.full_name}},
          author: {{__typename: pr.user.type, login: pr.user.login}},
          labels: {{nodes: pr.labels, totalCount: pr.labels.length,
            pageInfo: {{hasNextPage: false}}}}}};
      }}
      return {{repository}};
    }}
    return fixture.queues[Math.min(queueCount++, fixture.queues.length - 1)];
  }},
}};
const loadInventory = async options => {{
  requests.push({{route: 'inventory'}});
  inventoryRequests.push(options.pullRequest);
  if (fixture.inventoryError) throw new Error('Invalid trusted inventory');
  return {{inventory: fixture.inventory, workflowFiles: fixture.workflowFiles}};
}};
const core = {{info: value => infos.push(value), warning: value => infos.push(value),
  setOutput: () => {{}}, error: value => infos.push(value)}};
gate.reconcile({{github, context: fixture.context, core, loadInventory,
  root: fixture.policyRoot || process.argv[2], group: fixture.group,
  now: () => Date.parse(fixture.now || '2026-11-01T12:00:00Z')}})
  .then(result => console.log(JSON.stringify({{result, writes, requests, inventoryRequests, infos}})))
  .catch(error => console.log(JSON.stringify({{error: error.message, writes, requests, inventoryRequests, infos}})));
"""
    # Native merge-group fixtures model the preactivation publisher. Explicit
    # policyRoot cases below exercise enabled admission and queue membership.
    with tempfile.TemporaryDirectory() as directory:
        policy = Path(directory) / '.github/merge-queue-policy.json'
        policy.parent.mkdir()
        policy.write_text(
            json.dumps(
                {
                    'version': 1,
                    'enabled_branches': fixture.get('enabledBranches', []),
                }
            )
        )
        completed = subprocess.run(
            ['node', '-', directory],
            input=script,
            text=True,
            capture_output=True,
            check=True,
            cwd=ROOT,
        )

    return json.loads(completed.stdout)


class MergeGroupTest(unittest.TestCase):
    def assert_not_successful(self, result):
        self.assertNotEqual(
            result['writes'][-1]['state'] if result['writes'] else None,
            'success',
            result,
        )

    def test_release_candidate_requires_pre_commit(self):
        base = 'release-2.18'
        branch = f'gh-readonly-queue/{base}/pr-7-abcdef'
        triggers = {
            'pull_request': {'branches': [base]},
            'merge_group': {'branches': [base]},
        }
        other = good_run(head_branch=branch)
        pre_commit = '.github/workflows/pre-commit.yml'
        required = lane(path=pre_commit, **triggers)
        passing = good_run(id=101, path=pre_commit, head_branch=branch)
        for extra_lanes, extra_runs, state in [
            ([], [], 'failure'),
            ([required], [], 'pending'),
            ([required], [{**passing, 'conclusion': 'failure'}], 'failure'),
            ([required], [passing], 'success'),
        ]:
            with self.subTest(extra_lanes=extra_lanes, state=state):
                result = reconcile(
                    event=other,
                    lanes=[lane(**triggers), *extra_lanes],
                    runs=[other, *extra_runs],
                )
                self.assertEqual(result['writes'][-1]['state'], state, result)

    def test_release_image_companions_require_exact_queue_coverage(self):
        for producer in ['build-tools-images', 'runtime-base-images']:
            with self.subTest(producer=producer):
                path = f'.github/workflows/{producer}.yml'
                companion = f'.github/workflows/{producer}-merge-group.yml'
                run = good_run(
                    path=companion,
                    head_branch='gh-readonly-queue/release-2.18/pr-7-abcdef',
                )
                original = lane(
                    path=path,
                    pull_request={'branches': ['release-2.18']},
                    merge_group=None,
                )
                queue_lane = lane(
                    path=companion,
                    pull_request=None,
                    merge_group={'branches': ['release-2.18']},
                )
                pre_commit = '.github/workflows/pre-commit.yml'
                pre_commit_lane = {**queue_lane, 'path': pre_commit}
                pre_commit_run = {**run, 'id': 101, 'path': pre_commit}

                def check(lanes):
                    return reconcile(
                        event=run,
                        runs=[run, pre_commit_run],
                        lanes=[*lanes, pre_commit_lane],
                    )

                result = check([original, queue_lane])
                self.assertNotIn('error', result)
                self.assertTrue(result['writes'], result)
                self.assertEqual(
                    result['writes'][-1]['state'], 'success', result
                )
                self.assert_not_successful(check([original]))
                self.assert_not_successful(
                    check(
                        [
                            original,
                            {
                                **queue_lane,
                                'merge_group': {'branches': ['main']},
                            },
                        ],
                    )
                )
                self.assert_not_successful(
                    check(
                        [
                            {
                                **original,
                                'path': '.github/workflows/unmapped.yml',
                            },
                            queue_lane,
                        ],
                    )
                )

    def test_verified_success_survives_unchanged_reconciliation(self):
        initial = reconcile()['writes'][-1]
        prior = success_status(initial)
        repeated = reconcile(priorStatus=prior)
        self.assertNotIn('error', repeated)
        self.assertEqual([], repeated['writes'])

        rerun = good_run(run_attempt=2, status='in_progress', conclusion=None)
        changed = reconcile(event=rerun, runs=[rerun], priorStatus=prior)
        self.assertEqual('pending', changed['writes'][-1]['state'])
        routes = [request['route'] for request in changed['requests']]
        self.assertLess(routes.index('trigger'), routes.index('write'))
        self.assertLess(routes.index('write'), routes.index('inventory'))

        # A delayed active event for an already green run leaves it green.
        latest = good_run()
        stale_event = good_run(status='in_progress', conclusion=None)
        delayed = reconcile(
            event=stale_event, triggerSnapshots=[latest], priorStatus=prior
        )
        self.assertEqual([], delayed['writes'], delayed)

        # A nonrequired active run on the queue ref is conservatively
        # invalidated, then the full inventory check restores the same receipt.
        extra = good_run(
            id=101,
            path='.github/workflows/extra.yml',
            status='in_progress',
            conclusion=None,
        )
        extra_result = reconcile(
            event=extra, runs=[latest, extra], priorStatus=prior
        )
        self.assertEqual(
            ['pending', 'success'], [w['state'] for w in extra_result['writes']]
        )
        self.assertEqual(
            initial['target_url'], extra_result['writes'][-1]['target_url']
        )
        rerun = good_run(run_attempt=2)
        completed = reconcile(event=rerun, runs=[rerun], priorStatus=prior)
        self.assertEqual(
            ['pending', 'success'], [w['state'] for w in completed['writes']]
        )
        self.assertNotEqual(
            initial['target_url'], completed['writes'][-1]['target_url']
        )

    def test_intermediate_pending_queue_events_skip_membership_and_status_write(
        self,
    ):
        from merge_queue_admission_test import entry, pr, queue

        prior = {
            'context': 'ci-passed',
            'state': 'PENDING',
            'description': 'Merge-group CI evidence is being revalidated.',
            'creator': {'__typename': 'Bot', 'login': 'github-actions'},
        }
        second = '.github/workflows/second.yml'
        active = good_run(
            id=101, path=second, status='in_progress', conclusion=None
        )
        done = good_run()
        with tempfile.TemporaryDirectory() as directory:
            policy = Path(directory) / '.github/merge-queue-policy.json'
            policy.parent.mkdir()
            policy.write_text(
                json.dumps(
                    {'version': 1, 'enabled_branches': ['~DEFAULT_BRANCH']}
                )
            )
            options = dict(
                priorStatus=prior,
                policyRoot=directory,
                queues=[queue([entry(headCommit={'oid': HEAD})])],
                queuePRs=[pr()],
                lanes=[lane(), lane(second)],
                runs=[done, active],
            )
            for event in [done, active]:
                with self.subTest(event=event['status']):
                    result = reconcile(
                        event=event, liveRuns={101: active}, **options
                    )
                    self.assertNotIn('error', result)
                    self.assertEqual([], result['writes'], result)
                    self.assertEqual(
                        10 if event is active else 11,
                        len(result['requests']),
                        result,
                    )
                    # Only the initial queue-enabled rule check is needed.
                    self.assertEqual(
                        1,
                        sum(
                            '/rules/branches/' in req['route']
                            for req in result['requests']
                        ),
                    )

            # A start or completion may displace the last completion in Actions'
            # concurrency group. Reconcile a listing that lags the direct lookup.
            finished = good_run(id=101, path=second)
            for event in [done, active]:
                with self.subTest(delayed=event['status']):
                    opts = dict(
                        options,
                        runs=[done, finished],
                        runSnapshots=[[done, active], [], [done, finished]]
                        if event is done
                        else None,
                    )
                    result = reconcile(
                        event=event, liveRuns={101: finished}, **opts
                    )
                    self.assertEqual(
                        'success', result['writes'][-1]['state'], result
                    )
            # A failed or cancelled completion must take the full path even
            # while another required lane is still running.
            failed = good_run(conclusion='failure')
            result = reconcile(
                event=failed,
                liveRuns={101: active},
                **dict(options, runs=[failed, active]),
            )
            self.assertEqual('failure', result['writes'][-1]['state'], result)

    def test_late_active_run_cannot_mask_newer_dispatch_or_finished_required_lane(
        self,
    ):
        from merge_queue_admission_test import entry, pr, queue

        active = good_run(status='in_progress', conclusion=None)
        newer = good_run(
            id=101, event='workflow_dispatch', created_at='2026-11-01T12:01:00Z'
        )
        options = dict(
            enabledBranches=['master'],
            priorStatus={
                'context': 'ci-passed',
                'state': 'PENDING',
                'description': '',
                'creator': {'__typename': 'Bot', 'login': 'github-actions'},
            },
            queues=[queue([entry(headCommit={'oid': HEAD})])],
            queuePRs=[pr()],
        )
        for event in [
            active,
            {**active, 'path': '.github/workflows/extra.yml'},
        ]:
            for conclusion in ['success', 'failure']:
                with self.subTest(path=event['path'], conclusion=conclusion):
                    result = reconcile(
                        event=event,
                        runs=[event, {**newer, 'conclusion': conclusion}],
                        liveRuns={101: {**newer, 'conclusion': conclusion}},
                        **options,
                    )
                    self.assertEqual(
                        [conclusion],
                        [w['state'] for w in result['writes']],
                        result,
                    )

    def test_existing_success_requires_current_attempts_and_trusted_writer(
        self,
    ):
        initial = reconcile()['writes'][-1]
        prior = {
            'context': 'ci-passed',
            'state': 'SUCCESS',
            'description': initial['description'],
            'targetUrl': initial['target_url'],
            'creator': {'__typename': 'Bot', 'login': 'github-actions'},
        }
        for stale in [
            {**prior, 'targetUrl': initial['target_url'].split('#')[0]},
            {**prior, 'creator': {'__typename': 'User', 'login': 'other'}},
        ]:
            with self.subTest(stale=stale):
                writes = reconcile(priorStatus=stale)['writes']
                self.assertEqual(
                    ['pending', 'success'], [w['state'] for w in writes]
                )

        result = reconcile(priorStatus=prior, refs={'heads/master': [REBUILT]})
        self.assertEqual('success', result['writes'][-1]['state'])
        self.assertNotEqual(
            initial['target_url'], result['writes'][-1]['target_url']
        )

        finished = [good_run()]
        rerun = [good_run(run_attempt=2, status='queued', conclusion=None)]
        # Each evidence read lists both merge_group and workflow_dispatch.
        result = reconcile(
            priorStatus=prior, runSnapshots=[finished, [], rerun, []]
        )
        self.assertEqual(['pending'], [w['state'] for w in result['writes']])

    def test_verified_receipt_rechecks_attempts_after_current_refs(self):
        initial = reconcile()['writes'][-1]
        prior = {
            'context': 'ci-passed',
            'state': 'SUCCESS',
            'description': initial['description'],
            'targetUrl': initial['target_url'],
            'creator': {'__typename': 'Bot', 'login': 'github-actions'},
        }
        finished = [good_run()]
        for changed in [
            good_run(run_attempt=2, status='in_progress', conclusion=None),
            good_run(run_attempt=2),
        ]:
            with self.subTest(changed=changed):
                result = reconcile(
                    priorStatus=prior,
                    runSnapshots=[finished, [], finished, [], [changed], []],
                )
                self.assertEqual(
                    ['pending'], [w['state'] for w in result['writes']]
                )

    def test_success_is_bound_to_queue_sha_and_trusted_master_policy(self):
        result = reconcile()
        self.assertNotIn('error', result)
        self.assertEqual([w['state'] for w in result['writes']], ['success'])
        for status in result['writes']:
            self.assertEqual(status['sha'], HEAD)
            self.assertEqual(status['context'], 'ci-passed')
        self.assertTrue(result['inventoryRequests'])
        for request in result['inventoryRequests']:
            self.assertEqual(request['base']['sha'], BASE)
            self.assertEqual(request['base']['ref'], 'master')
            self.assertEqual(request['base']['repo']['full_name'], 'owner/repo')
        for request in result['requests']:
            if request['route'] == 'runs':
                self.assertIn(
                    request['options']['event'],
                    ['merge_group', 'workflow_dispatch'],
                )
                self.assertEqual(request['options']['head_sha'], HEAD)

    def test_default_branch_change_before_initial_snapshot_never_publishes_success(
        self,
    ):
        with tempfile.TemporaryDirectory() as directory:
            policy = Path(directory) / '.github/merge-queue-policy.json'
            policy.parent.mkdir()
            policy.write_text(
                json.dumps(
                    {'version': 1, 'enabled_branches': ['~DEFAULT_BRANCH']}
                )
            )
            for branch in ['master', 'main']:
                for event in ['merge_group', 'workflow_dispatch']:
                    with self.subTest(branch=branch, event=event):
                        other = 'main' if branch == 'master' else 'master'
                        run = good_run(
                            event=event,
                            head_branch=f'gh-readonly-queue/{branch}/pr-7-abcdef',
                        )
                        result = reconcile(
                            runs=[run],
                            event=run,
                            policyRoot=directory,
                            defaultBranches=[branch, other],
                            lanes=[
                                lane(
                                    pull_request={'branches': [branch]},
                                    merge_group={
                                        'types': ['checks_requested'],
                                        'branches': [branch],
                                    },
                                )
                            ],
                        )
                        self.assert_not_successful(result)
                        self.assertNotIn(
                            'success',
                            [write['state'] for write in result['writes']],
                            result,
                        )

    def test_dispatch_evidence_requires_enabled_queue_and_latest_attempt(self):
        from merge_queue_admission_test import entry, pr, queue

        dispatch = good_run(event='workflow_dispatch')
        self.assertEqual(
            reconcile(event=dispatch, runs=[dispatch])['writes'], []
        )
        with tempfile.TemporaryDirectory() as directory:
            policy = Path(directory) / '.github/merge-queue-policy.json'
            policy.parent.mkdir()
            policy.write_text(
                json.dumps({'version': 1, 'enabled_branches': ['master']})
            )
            options = dict(
                policyRoot=directory,
                event=dispatch,
                queues=[queue([entry(headCommit={'oid': HEAD})])],
                queuePRs=[pr()],
            )
            recovery = reconcile(
                runs=[dispatch],
                **dict(
                    options,
                    context={
                        'eventName': 'workflow_run',
                        'repo': {'owner': 'owner', 'repo': 'repo'},
                        'runId': 123,
                        'payload': {
                            'workflow_run': good_run(event='pull_request')
                        },
                    },
                ),
                group={'head': HEAD, 'branch': BRANCH, 'baseRef': 'master'},
            )
            self.assertEqual(
                recovery['writes'][-1]['state'], 'success', recovery
            )
            result = reconcile(runs=[dispatch], **options)
            self.assertTrue(
                result['writes'],
                'Enabled dispatch must publish candidate status',
            )
            self.assertEqual(result['writes'][-1]['state'], 'success', result)
            for later_event in ['merge_group', 'workflow_dispatch']:
                newer = good_run(
                    id=101,
                    event=later_event,
                    created_at='2026-11-01T12:01:00Z',
                    run_started_at='2026-11-01T12:01:00Z',
                    conclusion='failure',
                )
                result = reconcile(
                    runs=[dispatch, newer], liveRuns={101: newer}, **options
                )
                self.assertEqual(
                    result['writes'][-1]['state'], 'failure', result
                )

    def test_sibling_publisher_rechecks_failure_after_queue_inspection(
        self,
    ) -> None:
        from merge_queue_admission_test import entry, pr, queue

        failed = good_run(
            id=101,
            path='.github/workflows/e2e-test.yml',
            event='workflow_dispatch',
            conclusion='failure',
        )
        # Position 2 alone also exercises the unsettled queue fallback.
        for position in [1, 2]:
            candidate = entry(position=position, headCommit={'oid': HEAD})
            for attempt, status, conclusion, verdict in [
                (1, 'completed', 'failure', 'failure'),
                (2, 'queued', None, 'pending'),
                (2, 'in_progress', None, 'pending'),
                (2, 'completed', 'success', 'pending'),
                (2, 'completed', 'failure', 'failure'),
            ]:
                with self.subTest(
                    position=position, status=status, conclusion=conclusion
                ):
                    latest = dict(
                        failed,
                        run_attempt=attempt,
                        status=status,
                        conclusion=conclusion,
                    )
                    result = reconcile(
                        enabledBranches=['master'],
                        event=good_run(),
                        lanes=[lane(), lane(path=failed['path'])],
                        runs=[good_run(), failed],
                        # The retry starts during the queue policy lookup.
                        liveRuns={101: failed},
                        afterQueueRuns={101: latest},
                        queues=[queue([candidate])],
                        queuePRs=[pr()],
                    )
                    self.assertNotIn('error', result)
                    self.assertEqual(
                        [verdict],
                        [w['state'] for w in result['writes']],
                        result,
                    )

    def test_runner_retry_handoff_is_bounded_by_job_completion(self) -> None:
        from merge_queue_admission_test import entry, pr, queue

        run = good_run(
            event='workflow_dispatch',
            path='.github/workflows/e2e-test-frontend.yml',
            actor={
                'id': 41898282,
                'login': 'github-actions[bot]',
                'type': 'Bot',
            },
            conclusion='failure',
        )
        job = dict(
            id=741,
            run_id=run['id'],
            run_attempt=1,
            head_sha=HEAD,
            status='completed',
            conclusion='failure',
            completed_at='2026-11-01T12:00:00Z',
            runner_name='GitHub Actions 123',
            steps=[dict(status='in_progress', conclusion=None)],
        )
        slow = dict(
            job,
            id=742,
            conclusion='success',
            completed_at='2026-11-01T12:25:00Z',
        )
        sibling = good_run(id=102, path='.github/workflows/kfp-sdk-tests.yml')
        options = dict(
            enabledBranches=['master'],
            lanes=[lane(path=run['path']), lane(path=sibling['path'])],
            runs=[run, sibling],
            jobs=[job],
            event=sibling,
            liveRuns={100: run},
            queues=[queue([entry(headCommit={'oid': HEAD})])],
            queuePRs=[pr()],
        )
        scheduled = dict(
            context={
                'eventName': 'schedule',
                'repo': {'owner': 'owner', 'repo': 'repo'},
                'runId': 123,
                'payload': {},
            },
            group={'head': HEAD, 'branch': BRANCH, 'baseRef': 'master'},
        )
        # The last read can still show attempt 1 just as the writer requests
        # a retry. Neither publisher should emit a transient failure then.
        for source in [{}, scheduled]:
            for changes, verdict in [
                (dict(jobs=[job, slow], now='2026-11-01T12:40:59Z'), 'pending'),
                (dict(jobs=[job, slow], now='2026-11-01T12:41:00Z'), 'failure'),
                (dict(jobs=[job, dict(slow, completed_at=None)]), 'failure'),
                (dict(now='2026-11-01T12:14:59Z'), 'pending'),
                (dict(now='2026-11-01T12:15:59Z'), 'pending'),
                (dict(now='2026-11-01T12:16:00Z'), 'failure'),
                (dict(jobs=[dict(job, completed_at='invalid')]), 'failure'),
                (dict(jobs=[dict(job, completed_at=None)]), 'failure'),
                (dict(jobs=[dict(job, runner_name='self-hosted')]), 'failure'),
                (dict(liveRuns={100: dict(run, run_attempt=2)}), 'failure'),
            ]:
                with self.subTest(scheduled=bool(source), changes=changes):
                    result = reconcile(**{**options, **source, **changes})
                    self.assertNotIn('error', result)
                    self.assertEqual(
                        [verdict],
                        [w['state'] for w in result['writes']],
                        result,
                    )

        # The retry POST started before the deadline and is still in flight
        # after the nominal handoff. Both publishers still see attempt 1.
        receipt = dict(
            context='ci-queue-runner-recovery',
            creator=run['actor'],
            state='pending',
            description='Reserved recovery for job 741 by run 456 attempt 2.',
        )
        writer = dict(
            id=456,
            run_attempt=2,
            event='schedule',
            path='.github/workflows/merge-queue-recovery.yml',
            repository={'full_name': 'owner/repo'},
            status='in_progress',
        )
        wrong_job = dict(
            receipt, description=receipt['description'].replace('741', '999')
        )
        for source in [{}, scheduled]:
            for changes, verdict in [
                ({}, 'pending'),
                (dict(writer=dict(writer, run_attempt=3)), 'failure'),
                (dict(writer=dict(writer, event='push')), 'failure'),
                (
                    dict(
                        writer=dict(writer, path='.github/workflows/other.yml')
                    ),
                    'failure',
                ),
                (
                    dict(
                        writer=dict(
                            writer, repository={'full_name': 'other/repo'}
                        )
                    ),
                    'failure',
                ),
                (dict(receipts=[wrong_job]), 'failure'),
                (dict(writer=dict(writer, status='completed')), 'failure'),
                (
                    dict(
                        writer=dict(
                            writer, path='.github/workflows/ci-checks.yml'
                        )
                    ),
                    'pending',
                ),
                (
                    dict(receipts=[dict(receipt, creator={'login': 'other'})]),
                    'failure',
                ),
                (dict(liveRuns={100: dict(run, run_attempt=2)}), 'failure'),
                (dict(writerError=True), 'pending'),
                (
                    dict(
                        writer=dict(writer, status='completed'),
                        liveRuns={
                            100: dict(run, run_attempt=2, conclusion='success')
                        },
                    ),
                    'pending',
                ),
            ]:
                with self.subTest(publisher=bool(source), case=changes):
                    result = reconcile(
                        **{
                            **options,
                            **source,
                            'now': '2026-11-01T12:17:30Z',
                            'receipts': [receipt],
                            'writer': writer,
                            **changes,
                        }
                    )
                    self.assertEqual(
                        [verdict],
                        [w['state'] for w in result['writes']],
                        result,
                    )
                    self.assertNotIn('error', result)

    def test_current_retry_takes_precedence_over_unavailable_jobs(self) -> None:
        from merge_queue_admission_test import entry, pr, queue

        run = good_run(
            event='workflow_dispatch',
            path='.github/workflows/e2e-test.yml',
            actor={
                'id': 41898282,
                'login': 'github-actions[bot]',
                'type': 'Bot',
            },
            conclusion='failure',
        )
        # A lone entry at position 2 exercises the unsettled queue fallback.
        for position in [1, 2]:
            candidate = entry(position=position, headCommit={'oid': HEAD})
            for attempt, status, conclusion, verdict in [
                (1, 'completed', 'failure', 'failure'),
                (2, 'in_progress', None, 'pending'),
                (2, 'completed', 'success', 'pending'),
                (2, 'completed', 'failure', 'failure'),
            ]:
                with self.subTest(
                    position=position,
                    status=status,
                    attempt=attempt,
                    conclusion=conclusion,
                ):
                    latest = dict(
                        run,
                        run_attempt=attempt,
                        status=status,
                        conclusion=conclusion,
                    )
                    result = reconcile(
                        enabledBranches=['master'],
                        event=good_run(id=102),
                        lanes=[lane(), lane(path=run['path'])],
                        runs=[good_run(id=102), run],
                        afterQueueRuns={run['id']: latest},
                        jobsError=True,
                        queues=[queue([candidate])],
                        queuePRs=[pr()],
                    )
                    self.assertEqual(
                        [verdict],
                        [w['state'] for w in result['writes']],
                        result,
                    )
                    if attempt == 1:
                        self.assertEqual(
                            result.get('error'), 'Jobs API unavailable'
                        )
                    else:
                        self.assertNotIn('error', result)

    def test_unsettled_queue_lookup_error_revokes_trusted_success(self) -> None:
        from merge_queue_admission_test import entry, queue

        green = reconcile()['writes'][-1]
        result = reconcile(
            enabledBranches=['master'],
            context={
                'eventName': 'schedule',
                'repo': {'owner': 'owner', 'repo': 'repo'},
                'runId': 123,
                'payload': {},
            },
            group={'head': HEAD, 'branch': BRANCH, 'baseRef': 'master'},
            priorStatus={
                'context': 'ci-passed',
                'state': 'SUCCESS',
                'description': green['description'],
                'targetUrl': green['target_url'],
                'creator': {'__typename': 'Bot', 'login': 'github-actions'},
            },
            queues=[queue([entry(position=2, headCommit={'oid': HEAD})])],
            runs=[good_run(event='workflow_dispatch', conclusion='failure')],
            triggerError=True,
        )
        self.assertEqual(result.get('error'), 'Trigger API unavailable', result)
        self.assertEqual(['failure'], [w['state'] for w in result['writes']])

    def test_triggering_rerun_cannot_reuse_stale_list_success(self):
        for status, conclusion in [
            ('in_progress', None),
            ('completed', 'failure'),
            ('completed', 'success'),
        ]:
            with self.subTest(status=status):
                trigger = good_run(
                    run_attempt=2, status=status, conclusion=conclusion
                )
                result = reconcile(event=trigger, runs=[good_run()])
                self.assert_not_successful(result)
                self.assertNotIn(
                    'success', [write['state'] for write in result['writes']]
                )
        result = reconcile(
            event=good_run(run_attempt=2),
            runs=[good_run()],
            triggerSnapshots=[good_run()],
        )
        self.assertIn('error', result)
        self.assert_not_successful(result)

    def test_delayed_event_does_not_override_a_newer_completed_execution(self):
        older = good_run(
            id=99,
            conclusion='failure',
            created_at='2026-11-01T11:00:00Z',
            run_started_at='2026-11-01T11:00:00Z',
        )
        result = reconcile(event=older)
        self.assertEqual(result['writes'][-1]['state'], 'success', result)

    def test_trigger_attempt_is_rechecked_around_publication(self):
        active = good_run(run_attempt=2, status='in_progress', conclusion=None)
        for snapshots in [
            [good_run(), active],
            [good_run(), good_run(), active],
        ]:
            with self.subTest(snapshots=snapshots):
                result = reconcile(triggerSnapshots=snapshots)
                self.assert_not_successful(result)

    def test_invalid_trigger_identity_and_lookup_errors_fail_closed(self):
        for changes in [
            {'id': 0},
            {'run_attempt': 0},
            {'head_sha': REBUILT},
            {'event': 'pull_request'},
            {'path': '.github/workflows/other.yml'},
            {'repository': {'full_name': 'fork/repo'}},
            {'head_repository': {'full_name': 'fork/repo'}},
        ]:
            with self.subTest(changes=changes):
                result = reconcile(triggerSnapshots=[good_run(**changes)])
                self.assertIn('error', result)
                self.assert_not_successful(result)
        result = reconcile(triggerError=True)
        self.assertIn('error', result)
        self.assert_not_successful(result)

    def test_queue_policy_lookup_failure_invalidates_prior_success(self):
        with tempfile.TemporaryDirectory() as directory:
            policy = Path(directory) / '.github/merge-queue-policy.json'
            policy.parent.mkdir()
            policy.write_text(
                json.dumps({'version': 1, 'enabled_branches': ['master']})
            )
            for options in [{'rulesError': True}, {'rules': []}]:
                with self.subTest(options=options):
                    result = reconcile(policyRoot=directory, **options)
                    self.assertIn('error', result)
                    self.assertTrue(
                        result['writes'], 'Prior success must be invalidated'
                    )
                    self.assert_not_successful(result)

    def test_enabled_queue_policy_blocks_or_revokes_unapproved_candidates(self):
        from merge_queue_admission_test import entry, pr, queue

        for branch in ['master', 'main', 'release-2.18']:
            with (
                self.subTest(branch=branch),
                tempfile.TemporaryDirectory() as directory,
            ):
                policy = Path(directory) / '.github/merge-queue-policy.json'
                policy.parent.mkdir()
                policy.write_text(
                    json.dumps({'version': 1, 'enabled_branches': [branch]})
                )
                path = '.github/workflows/pre-commit.yml'
                run = good_run(
                    path=path,
                    head_branch=f'gh-readonly-queue/{branch}/pr-7-abcdef',
                )
                member = entry(branch=branch, headCommit={'oid': HEAD})
                eligible = pr(branch=branch)
                held = pr(branch=branch, labels=[{'name': 'do-not-merge/hold'}])
                options = dict(
                    policyRoot=directory,
                    event=run,
                    runs=[run],
                    lanes=[
                        lane(
                            path=path,
                            pull_request={'branches': [branch]},
                            merge_group={'branches': [branch]},
                        )
                    ],
                    queues=[queue([member])],
                )
                result = reconcile(**options, queuePRs=[eligible])
                self.assertEqual(
                    result['writes'][-1]['state'], 'success', result
                )
                # A later PR is outside this candidate. Its policy must not be
                # read or turn this candidate's successful CI into a failure.
                later = entry(
                    8, branch=branch, position=2, headCommit={'oid': REBUILT}
                )
                extended = dict(options, queues=[queue([member, later])])
                result = reconcile(**extended, queuePRs=[eligible])
                self.assertEqual(
                    result['writes'][-1]['state'], 'success', result
                )
                for snapshots in [
                    [held],
                    [eligible, held],
                    [eligible, eligible, held],
                ]:
                    result = reconcile(**options, queuePRs=snapshots)
                    self.assertEqual(
                        result['writes'][-1]['state'], 'failure', result
                    )
                changed = dict(options, queues=[queue([member]), queue([])])
                result = reconcile(**changed, queuePRs=[eligible])
                self.assertEqual(
                    result['writes'][-1]['state'], 'failure', result
                )

    def test_each_queue_uses_its_own_base_policy_and_ref(self):
        for base in ['master', 'main']:
            with self.subTest(base=base):
                branch = f'gh-readonly-queue/{base}/pr-7-abcdef'
                run = good_run(head_branch=branch)
                definition = lane(
                    pull_request={'branches': [base]},
                    merge_group={'branches': [base]},
                )
                result = reconcile(event=run, runs=[run], lanes=[definition])
                self.assertTrue(result['writes'], result)
                self.assertEqual(
                    result['writes'][-1]['state'], 'success', result
                )
                self.assertEqual(
                    result['inventoryRequests'][0]['base']['ref'], base
                )
                self.assertEqual(
                    result['inventoryRequests'][0]['base']['sha'], BASE
                )
                refs = [
                    r['options']['ref']
                    for r in result['requests']
                    if r['route'] == 'ref'
                ]
                self.assertIn('heads/' + base, refs)
                other = 'main' if base == 'master' else 'master'
                self.assertNotIn('heads/' + other, refs)
                for values in [[BASE, REBUILT], [BASE, BASE, REBUILT]]:
                    changed = reconcile(
                        event=run,
                        runs=[run],
                        lanes=[definition],
                        refs={'heads/' + base: values},
                    )
                    self.assert_not_successful(changed)
                missing = reconcile(
                    event=run,
                    runs=[run],
                    lanes=[
                        lane(
                            pull_request={'branches': [base]},
                            merge_group={'branches': [other]},
                        )
                    ],
                )
                self.assertEqual(
                    missing['writes'][-1]['state'], 'failure', missing
                )
                wrong_branch = reconcile(
                    event=run,
                    runs=[
                        good_run(
                            head_branch=f'gh-readonly-queue/{other}/pr-7-abcdef'
                        )
                    ],
                    lanes=[definition],
                )
                self.assert_not_successful(wrong_branch)

    def test_non_queue_events_do_not_publish(self):
        for changes in [
            {'event': 'pull_request'},
            {'head_branch': 'gh-readonly-queue/release-2.19/pr-7-abcdef'},
            {'head_branch': 'feature'},
            {'head_repository': {'full_name': 'fork/repo'}},
            {'head_sha': 'not-a-sha'},
        ]:
            with self.subTest(changes=changes):
                self.assertEqual(
                    reconcile(event=good_run(**changes))['writes'], []
                )

    def test_missing_or_unsuccessful_lane_blocks(self):
        cases = [
            [],
            [good_run(status='queued', conclusion=None)],
            [good_run(status='in_progress', conclusion=None)],
        ]
        cases.extend(
            [good_run(conclusion=conclusion)]
            for conclusion in [
                'failure',
                'cancelled',
                'skipped',
                'timed_out',
                'neutral',
            ]
        )
        for runs in cases:
            with self.subTest(runs=runs):
                self.assert_not_successful(reconcile(runs=runs))

    def test_wrong_commit_branch_repository_event_and_path_do_not_count(self):
        for changes in [
            {'head_sha': REBUILT},
            {'head_branch': BRANCH + '-other'},
            {'head_repository': {'full_name': 'fork/repo'}},
            {'event': 'pull_request'},
            {'path': '.github/workflows/other.yml'},
        ]:
            with self.subTest(changes=changes):
                self.assert_not_successful(
                    reconcile(runs=[good_run(**changes)])
                )

    def test_late_original_cannot_supersede_replacement(self):
        from merge_queue_admission_test import entry, pr, queue

        original = good_run(
            event='workflow_dispatch',
            status='queued',
            conclusion=None,
            run_started_at=None,
        )
        for outcome in ['success', 'failure']:
            opposite = 'failure' if outcome == 'success' else 'success'
            replacement = good_run(
                id=101,
                event='workflow_dispatch',
                created_at='2026-11-01T12:15:00Z',
                run_started_at='2026-11-01T12:15:01Z',
                conclusion=outcome,
            )
            late = dict(
                original,
                status='completed',
                conclusion=opposite,
                run_started_at='2026-11-01T12:16:00Z',
            )
            for run, expected in [
                (original, outcome),
                (late, outcome),
                (dict(late, run_attempt=2), opposite),
            ]:
                with self.subTest(run=run, outcome=outcome):
                    result = reconcile(
                        event=run,
                        runs=[run, replacement],
                        liveRuns={101: replacement},
                        enabledBranches=['master'],
                        queues=[queue([entry(headCommit={'oid': HEAD})])],
                        queuePRs=[pr()],
                    )
                    self.assertEqual(result['writes'][-1]['state'], expected)

    def test_rerun_of_older_execution_supersedes_newer_success(self):
        rerun = good_run(
            id=99,
            run_attempt=2,
            status='queued',
            conclusion=None,
            run_started_at='2026-11-01T13:00:00Z',
        )
        self.assert_not_successful(reconcile(runs=[good_run(), rerun]))

    def test_all_master_lanes_run_even_when_pr_paths_are_disjoint(self):
        second = lane(
            '.github/workflows/backend.yml',
            pull_request={'paths': ['backend/**']},
        )
        self.assert_not_successful(reconcile(lanes=[lane(), second]))
        result = reconcile(
            lanes=[lane(), second],
            runs=[good_run(), good_run(id=101, path=second['path'])],
        )
        self.assertEqual(result['writes'][-1]['state'], 'success', result)

    def test_missing_queue_trigger_in_master_lane_fails_closed(self):
        self.assert_not_successful(reconcile(lanes=[lane(merge_group=None)]))
        self.assert_not_successful(
            reconcile(
                lanes=[
                    lane(
                        merge_group={
                            'types': ['checks_requested'],
                            'branches': ['release-2.18'],
                        }
                    )
                ]
            )
        )

    def test_queued_run_without_start_timestamp_remains_pending(self):
        result = reconcile(
            runs=[
                good_run(status='queued', conclusion=None, run_started_at=None)
            ]
        )
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'][-1]['state'], 'pending', result)

    def test_invalid_attempt_identity_and_started_run_timestamps_fail_closed(
        self,
    ):
        for changes in [
            {'id': 0},
            {'id': -1},
            {'run_attempt': 0},
            {'run_attempt': None},
            {'created_at': 0},
            {'run_started_at': None},
            {
                'status': 'in_progress',
                'conclusion': None,
                'run_started_at': None,
            },
            {
                'status': 'queued',
                'conclusion': None,
                'run_started_at': None,
                'run_attempt': 2,
            },
        ]:
            with self.subTest(changes=changes):
                result = reconcile(runs=[good_run(**changes)])
                self.assert_not_successful(result)
                self.assertEqual(
                    result['writes'][-1]['state'], 'failure', result
                )

    def test_empty_inventory_cannot_succeed(self):
        self.assert_not_successful(reconcile(lanes=[]))

    def test_only_explicit_upgrade_pause_can_skip_a_lane(self):
        paused = lane(
            '.github/workflows/upgrade-test.yml', disabled_for_migration=True
        )
        result = reconcile(lanes=[lane(), paused])
        self.assertEqual(result['writes'][-1]['state'], 'success', result)
        other = lane('.github/workflows/other.yml', disabled_for_migration=True)
        self.assert_not_successful(reconcile(lanes=[lane(), other]))

    def test_rebuilt_or_deleted_candidate_is_never_approved(self):
        for values in [
            [REBUILT],
            [HEAD, REBUILT],
            [HEAD, HEAD, REBUILT],
            [None],
            [HEAD, None],
        ]:
            with self.subTest(values=values):
                result = reconcile(refs={'heads/' + BRANCH: values})
                self.assert_not_successful(result)
                self.assertTrue(
                    all(write['sha'] == HEAD for write in result['writes'])
                )

    def test_deleted_queue_ref_after_success_is_lifecycle_completion(self):
        result = reconcile(refs={'heads/' + BRANCH: [HEAD, HEAD, None]})
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'][-1]['state'], 'success', result)

    def test_late_completion_preserves_merged_status(self):
        from merge_queue_admission_test import entry, pr, queue

        active = queue([entry(headCommit={'oid': HEAD})])
        for event in ('merge_group', 'workflow_dispatch'):
            with self.subTest(event=event):
                run = good_run(event=event)
                options = dict(
                    enabledBranches=['master'], event=run, runs=[run]
                )
                first = reconcile(queues=[active], queuePRs=[pr()], **options)
                self.assertNotIn('error', first)
                green = first['writes'][-1]
                self.assertEqual(green['state'], 'success')
                # A sibling completion starts reconciliation after GitHub
                # merges the exact SHA and deletes the temporary queue ref.
                late = reconcile(
                    priorStatus=success_status(green),
                    refs={'heads/' + BRANCH: [None]},
                    queues=[queue([])],
                    **options,
                )
                self.assertNotIn('error', late)
                self.assertEqual(late['writes'], [])

    def test_late_active_event_preserves_merged_status(self):
        from merge_queue_admission_test import queue

        green = reconcile()['writes'][-1]
        self.assertEqual(green['state'], 'success')
        prior = success_status(green)
        for status in ('requested', 'in_progress'):
            with self.subTest(status=status):
                # Even the direct lookup still reports an active attempt.
                rerun = good_run(run_attempt=2, status=status, conclusion=None)
                late = reconcile(
                    event=rerun,
                    runs=[rerun],
                    priorStatus=prior,
                    refs={'heads/' + BRANCH: [None]},
                    queues=[queue([])],
                )
                self.assertNotIn('error', late)
                self.assertEqual(late['writes'], [])

    def test_trigger_failure_skips_only_confirmed_removal(self):
        from merge_queue_admission_test import entry, queue

        prior = success_status(reconcile()['writes'][-1])
        rerun = good_run(run_attempt=2, status='in_progress', conclusion=None)
        active = queue([entry(headCommit={'oid': HEAD})])
        for snapshot, refs, removed in [
            (queue([]), [None], True),
            (queue([]), [REBUILT], True),
            (active, [HEAD], False),
            (active, [None], False),
            (queue([], totalCount=1), [None], False),
            (queue([]), [None, HEAD], False),
        ]:
            with self.subTest(snapshot=snapshot, refs=refs):
                result = reconcile(
                    event=rerun,
                    runs=[rerun],
                    priorStatus=prior,
                    triggerError=True,
                    refs={'heads/' + BRANCH: refs},
                    queues=[snapshot],
                )
                if removed:
                    self.assertNotIn('error', result)
                    self.assertEqual(result['writes'], [])
                else:
                    self.assertIn('error', result)
                    self.assertEqual(
                        [w['state'] for w in result['writes']], ['failure']
                    )

    def test_missing_ref_requires_confirmed_candidate_removal(self):
        from merge_queue_admission_test import entry, queue

        active = queue([entry(headCommit={'oid': HEAD})])
        for snapshot, refs in [
            (active, [None]),
            (queue([], totalCount=1), [None]),
            (queue([]), [None, HEAD]),
        ]:
            with self.subTest(snapshot=snapshot, refs=refs):
                result = reconcile(
                    enabledBranches=['master'],
                    refs={'heads/' + BRANCH: refs},
                    queues=[snapshot],
                )
                self.assertEqual(result.get('error'), 'Ref not found')
                self.assertEqual(
                    [w['state'] for w in result['writes']], ['failure']
                )

    def test_master_policy_change_blocks_or_revokes_success(self):
        for values in [[BASE, REBUILT], [BASE, BASE, REBUILT]]:
            with self.subTest(values=values):
                self.assert_not_successful(
                    reconcile(refs={'heads/master': values})
                )

    def test_rerun_during_publication_revokes_success(self):
        good = [good_run()]
        pending = [
            good_run(status='in_progress', conclusion=None, run_attempt=2)
        ]
        self.assert_not_successful(
            reconcile(runSnapshots=[good, good, pending])
        )

    def test_api_and_inventory_errors_fail_closed(self):
        for options in [{'runsError': True}, {'inventoryError': True}]:
            with self.subTest(options=options):
                result = reconcile(**options)
                self.assert_not_successful(result)
                self.assertTrue(result['writes'], result)

    def test_malformed_inventory_and_attempt_metadata_fail_closed(self):
        for trigger in [
            [],
            {'paths': ['frontend/**']},
            {'types': ['destroyed']},
            {'branches': ['m?ster']},
        ]:
            with self.subTest(trigger=trigger):
                self.assert_not_successful(
                    reconcile(lanes=[lane(merge_group=trigger)])
                )
        for changes in [
            {'id': None},
            {'created_at': 'invalid'},
            {'run_started_at': 'invalid'},
        ]:
            with self.subTest(changes=changes):
                self.assert_not_successful(
                    reconcile(runs=[good_run(**changes)])
                )

    def test_publisher_executes_trusted_code_without_pr_write_permissions(self):
        import yaml

        # BaseLoader avoids YAML 1.1 interpreting the workflow's `on` as true.
        workflow = yaml.load(
            (ROOT / '.github/workflows/ci-checks.yml').read_text(),
            Loader=yaml.BaseLoader,
        )
        job = workflow['jobs']['check_merge_group_status']
        self.assertNotIn('merge_group', workflow['on'])
        self.assertIn(
            "github.event.workflow_run.event == 'merge_group'", job['if']
        )
        for base in ['master', 'main']:
            self.assertIn(f'gh-readonly-queue/{base}/', job['if'])
        self.assertIn(
            'github.event.workflow_run.head_sha', job['concurrency']['group']
        )
        self.assertEqual(job['concurrency']['cancel-in-progress'], 'false')
        self.assertEqual(
            job['permissions'],
            {
                'actions': 'read',
                'contents': 'read',
                'statuses': 'write',
                'pull-requests': 'read',
            },
        )
        checkouts = [
            step
            for step in job['steps']
            if step.get('uses', '').startswith('actions/checkout@')
        ]
        self.assertEqual(len(checkouts), 1)
        self.assertEqual(
            checkouts[0]['with']['ref'], '${{ github.workflow_sha }}'
        )
        self.assertEqual(checkouts[0]['with']['persist-credentials'], 'false')

    def test_truncated_run_history_is_not_complete_evidence(self):
        self.assert_not_successful(reconcile(runs=[good_run()] * 1000))


if __name__ == '__main__':
    unittest.main()
