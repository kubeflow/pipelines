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
"""Exercise exact-candidate CI dispatch and bounded retry reservations."""

import json
import subprocess
import tempfile
import unittest
from pathlib import Path

from ci_merge_group_test import good_run
from merge_queue_admission_test import (
    admitted_run,
    attempts_url,
    entry,
    pr,
    queue,
)

ROOT = Path(__file__).resolve().parents[3]
MODULE = ROOT / '.github/resources/scripts/merge_queue_dispatch.js'
HEAD = 'a' * 40
BASE = 'b' * 40
OTHER = 'c' * 40
NOW = '2026-11-13T12:00:00Z'
PATH = '.github/workflows/frontend.yml'


def lane(path=PATH, branch='master', **overrides):
    return {
        'path': path,
        'name': 'Frontend Tests',
        'header_sha256': 'header',
        'pull_request': {'branches': [branch], 'paths': ['frontend/**']},
        'merge_group': {'types': ['checks_requested'], 'branches': [branch]},
        'workflow_dispatch': {
            'inputs': {
                key: {'type': 'string', 'required': False}
                for key in [
                    'queue_head_sha',
                    'queue_base_ref',
                    'queue_base_sha',
                ]
            }
        },
        **overrides,
    }


def reservation(attempt=1, created_at='2026-11-13T11:59:30Z', **overrides):
    return {
        'context': 'ci-queue-dispatch/frontend.yml',
        'state': 'pending',
        'description': f'Queue dispatch attempt {attempt}; base {BASE}.',
        'created_at': created_at,
        **overrides,
    }


def dispatch(branch='master', **options):
    workflows = options.pop('lanes', [lane(branch=branch)])
    fixture = {
        'branch': branch,
        'method': 'dispatchGroup',
        'group': {
            'head': HEAD,
            'branch': f'gh-readonly-queue/{branch}/pr-7-abcdef',
            'baseRef': branch,
        },
        'matchingRefs': [
            {
                'ref': f'refs/heads/gh-readonly-queue/{branch}/pr-7-abcdef',
                'object': {'type': 'commit', 'sha': HEAD},
            }
        ],
        'enabled': [branch],
        'runs': [],
        'statuses': [],
        'rules': [{'type': 'merge_queue'}],
        'refs': {},
        'queuePRs': [pr(branch=branch)],
        'queues': [queue([entry(branch=branch, headCommit={'oid': HEAD})])],
        'inventory': {'version': 1, 'workflows': workflows},
        'workflowFiles': [
            {'path': item['path'], 'header_sha256': item['header_sha256']}
            for item in workflows
        ],
        **options,
    }
    with tempfile.TemporaryDirectory() as directory:
        root = Path(directory)
        (root / '.github').mkdir()
        (root / '.github/merge-queue-policy.json').write_text(
            json.dumps({'version': 1, 'enabled_branches': fixture['enabled']})
        )
        script = f"""
const f = {json.dumps(fixture)};
const gate = require({json.dumps(str(MODULE))});
const writes = [], dispatches = [], requests = [], inventoryRequests = [], operations = [];
const counts = new Map();
const summaries = [];
let candidateReplaced = false;
let activeWrites = 0, peakWrites = 0;
let activeDispatches = 0, peakDispatches = 0, completedDispatches = 0;
const delay = ms => new Promise(resolve => setTimeout(resolve, ms));
function graphqlPR(pr) {{
  return {{id:pr.node_id, number:pr.number, state:pr.state.toUpperCase(),
    isDraft:pr.draft, merged:pr.merged, headRefOid:pr.head.sha,
    baseRefName:pr.base.ref, baseRepository:{{nameWithOwner:pr.base.repo.full_name}},
    author:{{__typename:pr.user.type, login:pr.user.login}},
    labels:{{nodes:pr.labels,totalCount:pr.labels.length,pageInfo:{{hasNextPage:false}}}}}};
}}
const reserved = () => writes.some(w => w.context.startsWith('ci-queue-dispatch/'));
function next(key, values) {{
  const count = counts.get(key) || 0;
  counts.set(key, count + 1);
  return values[Math.min(count, values.length - 1)];
}}
const github = {{request:async (route,options) => {{
  if (route !== 'POST /repos/{{owner}}/{{repo}}/actions/jobs/{{job_id}}/rerun') throw Error(route);
  operations.push({{route:'retry', options}});
}}, rest: {{
  rateLimit: {{get: async () => {{
    requests.push({{route:'budget'}});
    if (f.budgetError) throw new Error('Budget unavailable');
    return {{data:{{resources:next('budget', f.budgets || [f.budget])}}}};
  }}}},
  git: {{listMatchingRefs:'matchingRefs', getRef: async options => {{
    requests.push({{route:'ref', options}});
    const changed = reserved() && f.refsAfterReservation;
    const refs = changed || f.refs;
    const sha = next('ref-' + options.ref, refs[options.ref] ||
      [['heads/master', 'heads/main', 'heads/release-2.18'].includes(options.ref) ? {json.dumps(BASE)} : {json.dumps(HEAD)}]);
    if (sha === null) throw Object.assign(new Error('Ref disappeared'), {{status:404}});
    return {{data:{{ref:'refs/' + options.ref, object:{{type:'commit',sha}}}}}};
  }}}},
  pulls: {{list:'pulls',get: async options => {{
    requests.push({{route:'pr', options}});
    if (reserved() && f.prAfterReservation) return {{data:f.prAfterReservation}};
    return {{data:f.prs ? f.prs[options.pull_number] : next('pr',f.queuePRs)}};
  }}}},
  actions: {{listWorkflowRunsForRepo:'runs', listJobsForWorkflowRunAttempt:'jobs',
    getWorkflowRun: async options => ({{data:f.runs.find(r => r.id === options.run_id)}}),
    cancelWorkflowRun: async options => {{ operations.push({{route:'cancel',options}}); }},
    createWorkflowDispatch:async options => {{
    dispatches.push(options); operations.push({{route:'dispatch',options}});
    activeDispatches++; peakDispatches = Math.max(peakDispatches, activeDispatches);
    try {{
      if (f.dispatchDelayMs) await delay(f.dispatchDelayMs);
      if (f.dispatchError) throw new Error('Dispatch response lost');
      return {{status:204}};
    }} finally {{ activeDispatches--; completedDispatches++; }}
  }}}},
  repos: {{compareCommitsWithBasehead: async options => {{
    requests.push({{route:'compare',options}});
    return {{data:f.comparison}};
  }}, get: async options => {{
    requests.push({{route:'repository',options}});
    if (f.repositoryError) throw new Error('Repository unavailable');
    return {{data:{{full_name:'owner/repo',default_branch:next('defaultBranch', f.defaultBranches || [f.defaultBranch || f.branch])}}}};
  }}, listCommitStatusesForRef:'statuses', createCommitStatus:async options => {{
    writes.push(options); operations.push({{route:'status',options}});
    if (f.statusWriteError || options.context === f.statusWriteErrorContext) throw new Error('Status write failed');
    if (f.replaceOnReservation === options.context) {{
      // Complete this reservation after the others have resolved, reproducing
      // a ref replacement before the batch can issue its dispatch requests.
      await new Promise(resolve => setImmediate(resolve));
      candidateReplaced = true;
    }}
    activeWrites++;
    peakWrites = Math.max(peakWrites, activeWrites);
    if (f.statusWriteDelayMs) await delay(f.statusWriteDelayMs);
    activeWrites--;
    return {{data:{{...options,created_at:{json.dumps(NOW)}}}}};
  }}}},
}}, paginate:async (route,options) => {{
  requests.push({{route,options}});
  if (route.includes('/rules/branches/')) {{
    const rules = f.branchRules ? f.branchRules[options.branch] : f.rules;
    if (rules === null) throw new Error('Rule lookup unavailable');
    return rules;
  }}
  if (route === 'jobs') return f.jobs;
  if (route === 'pulls') return f.listed || [];
  if (route === 'matchingRefs') return f.matchingRefs;
  if (route === 'runs') {{
    if (f.runsError) throw new Error('Runs unavailable');
    if (reserved() && f.historyReadError) throw new Error('History unavailable');
    if (reserved() && f.runsAfterReservation) return f.runsAfterReservation.filter(run => run.event === options.event);
    const runs = f.runSnapshots ? next('runs',f.runSnapshots) : f.runs;
    return options.event ? runs.filter(run => run.event === options.event) : runs;
  }}
  if (route === 'statuses') {{
    if (f.statusesError) throw new Error('Statuses unavailable');
    return f.statuses;
  }}
  throw new Error('Unexpected API route: ' + route);
}}, graphql:async (query, variables) => {{
  if (query.includes('query RecoveryStatuses')) {{
    requests.push({{route:'candidateStatus'}});
    return {{repository: {{nameWithOwner:'owner/repo',
      head0:{{__typename:'Commit',oid:variables.sha0,status:null}}}}}};
  }}
  if (query.includes('query AdmissionReviewPolicy')) {{
    return {{repository:{{nameWithOwner:'owner/repo',ref:{{
      name:variables.branch.slice('refs/heads/'.length),refUpdateRule:null
    }}}}}};
  }}
  if (query.includes('enqueuePullRequest')) {{
    requests.push({{route:'enqueue',options:variables}});
    return {{enqueuePullRequest:{{mergeQueueEntry:{{id:'ENTRY_7',headCommit:f.enqueuedCandidate ? {{oid:f.enqueuedCandidate}} : null}}}}}};
  }}
  if (query.includes('query DispatchSnapshot')) {{
    requests.push({{route:'dispatchSnapshot'}});
    if (f.repositoryError) throw new Error('Repository unavailable');
    if (f.queueError || (reserved() && f.snapshotReadError)) throw new Error('Queue unavailable');
    const value = structuredClone(next('queue', f.queues));
    const repository = value.repository;
    const refs = reserved() && f.refsAfterReservation || f.refs;
    function refValue(ref) {{
      const oid = next('ref-' + ref, refs[ref] ||
        [['heads/master', 'heads/main', 'heads/release-2.18'].includes(ref) ? {json.dumps(BASE)} : {json.dumps(HEAD)}]);
      return oid === null ? null : {{target:{{__typename:'Commit',oid}}}};
    }}
    repository.defaultBranchRef = {{name:next('defaultBranch', f.defaultBranches || [f.defaultBranch || f.branch])}};
    repository.candidateRef = candidateReplaced ? {{target:{{__typename:'Commit',oid:{json.dumps(OTHER)}}}}} : refValue(variables.candidate.slice(5));
    repository.baseRef = refValue(variables.base.slice(5));
    for (const item of repository.mergeQueue.entries.nodes) {{
      const number = item.pullRequest.number;
      const pr = reserved() && f.prAfterReservation ? f.prAfterReservation :
        (f.prs ? f.prs[number] : next('pr',f.queuePRs));
      item.pullRequest = graphqlPR(pr);
    }}
    return value;
  }}
  if (query.includes('query QueuePolicies')) {{
    requests.push({{route:'policies'}});
    const repository = {{nameWithOwner:'owner/repo'}};
    for (const match of query.matchAll(/pr([0-9]+): pullRequest/g)) {{
      const number = match[1];
      const pr = reserved() && f.prAfterReservation ? f.prAfterReservation :
        (f.prs ? f.prs[number] : next('pr',f.queuePRs));
      repository['pr' + number] = {{id:pr.node_id, number:pr.number,
        state:pr.state.toUpperCase(), isDraft:pr.draft, merged:pr.merged,
        headRefOid:pr.head.sha, baseRefName:pr.base.ref,
        baseRepository:{{nameWithOwner:pr.base.repo.full_name}},
        author:{{__typename:pr.user.type, login:pr.user.login}},
        labels:{{nodes:pr.labels,totalCount:pr.labels.length,pageInfo:{{hasNextPage:false}}}}}};
    }}
    return {{repository}};
  }}
  requests.push({{route:'queue'}});
  if (f.queueError) throw new Error('Queue unavailable');
  return next('queue',f.queues);
}}}};
if (f.jobs && (f.annotations || f.jobSnapshots)) {{
  github.rest.checks = {{listAnnotations: async () => ({{data:f.annotations}})}};
  github.rest.actions.listJobsForWorkflowRunAttempt = async options => {{
    requests.push({{route:'attemptJobs',options}});
    const jobs = f.jobSnapshots ? next('jobs',f.jobSnapshots) : f.jobs;
    return {{data:{{jobs,total_count:f.jobCount ?? jobs.length}}}};
  }};
  if (f.latestRun) github.rest.actions.getWorkflowRun = async () => ({{data:f.latestRun}});
}}
const loadInventory = async options => {{
  inventoryRequests.push(options);
  if (f.inventoryError) throw new Error('Inventory unavailable');
  return {{inventory:f.inventory,workflowFiles:f.workflowFiles}};
}};
const core = {{setFailed:message=>operations.push({{route:"setFailed",message}}),info:message=>{{
  if (message.startsWith('{{')) summaries.push(JSON.parse(message));
}},warning:()=>{{}},error:()=>{{}}}};
const workspaceRoot = {json.dumps(str(root))};
process.env.GITHUB_WORKSPACE = f.omitRoot ? workspaceRoot : workspaceRoot + '/unused';
process.env.GITHUB_RUN_ATTEMPT = '2';
gate[f.method]({{github, context:{{eventName:f.eventName || 'schedule',payload:f.payload || {{}},repo:{{owner:'owner',repo:'repo'}},runId:123}},
  workflowPaths:new Set(f.workflowFiles.map(file=>file.path)), group:f.group, ...(f.omitRoot ? {{}} : {{root:workspaceRoot}}), core, loadInventory,
  queueOnly:f.queueOnly, now:()=>Date.parse(
    writes.length && f.nowAfterWrite || {json.dumps(NOW)})}})
.then(result=>console.log(JSON.stringify({{result,workspaceRoot,summaries,writes,dispatches,requests,inventoryRequests,operations,peakWrites,activeDispatches,peakDispatches,completedDispatches}})))
.catch(error=>console.log(JSON.stringify({{error:error.message,workspaceRoot,summaries,writes,dispatches,requests,inventoryRequests,operations,peakWrites,activeDispatches,peakDispatches,completedDispatches}})));
"""
        completed = subprocess.run(
            ['node'], input=script, text=True, capture_output=True, check=True
        )
        return json.loads(completed.stdout)


class QueueRecoveryTest(unittest.TestCase):
    def test_current_runner_loss_retries_only_the_interrupted_job(self) -> None:
        workflow = '.github/workflows/e2e-test.yml'
        bot = {'id': 41898282, 'login': 'github-actions[bot]', 'type': 'Bot'}
        run = good_run(
            event='workflow_dispatch',
            path=workflow,
            actor=bot,
            conclusion='failure',
        )
        job = dict(
            id=741,
            run_id=100,
            run_attempt=1,
            head_sha=HEAD,
            status='completed',
            conclusion='failure',
            completed_at='2026-11-13T11:45:01Z',
            runner_name='GitHub Actions 123',
            steps=[
                dict(status='in_progress', conclusion=None, name='Deploy KFP')
            ],
        )
        notice = dict(
            annotation_level='failure',
            path='.github',
            message='The hosted runner lost communication with the server. Anything in your workflow that terminates the runner process, starves it for CPU/Memory, or blocks its network access can cause this error.',
        )
        receipt = reservation(
            context='ci-queue-dispatch/e2e-test.yml',
            creator=bot,
            created_at='2026-11-01T11:59:30Z',
        )
        healthy = {'limit': 15000, 'remaining': 12000}
        fixture = dict(
            lanes=[lane(workflow)],
            runs=[run],
            statuses=[receipt],
            jobs=[job],
            annotations=[notice],
            budget={'core': healthy, 'graphql': healthy},
        )
        result = dispatch(**fixture)
        self.assertNotIn('error', result)
        self.assertEqual(
            [op['route'] for op in result['operations']], ['status', 'retry']
        )
        self.assertEqual(result['operations'][1]['options']['job_id'], 741)
        self.assertEqual(result['writes'][0]['sha'], HEAD)
        self.assertEqual(result['writes'][0]['state'], 'pending')
        self.assertEqual(
            result['writes'][0]['description'],
            'Reserved recovery for job 741 by run 123 attempt 2.',
        )
        # A long-running sibling delays retry eligibility for the whole matrix.
        slow = dict(job, id=742, conclusion='success')
        early = dict(job, completed_at='2026-11-13T11:20:00Z')
        delayed = dispatch(**{**fixture, 'jobs': [slow, early]})
        self.assertEqual(
            [op['route'] for op in delayed['operations']], ['status', 'retry']
        )
        # The list API still reports the failed first attempt after the POST.
        sweep = dispatch(method='dispatchCandidates', **fixture)
        self.assertNotIn('error', sweep)
        self.assertEqual(
            [op['route'] for op in sweep['operations']], ['status', 'retry']
        )
        self.assertEqual(sweep['writes'], result['writes'])
        for change in [
            dict(eventName='workflow_run'),
            dict(statuses=[dict(receipt, created_at='2026-11-01T12:00:01Z')]),
            dict(nowAfterWrite='2026-11-13T12:00:01Z'),
            dict(jobs=[job, dict(slow, completed_at=None)]),
            dict(jobs=[dict(job, completed_at='2026-11-13T11:45:00Z')]),
            dict(jobs=[dict(job, completed_at=None)]),
            dict(jobs=[dict(job, completed_at='invalid')]),
            dict(jobs=[dict(job, runner_name='self-hosted')]),
            dict(
                jobs=[
                    dict(
                        job,
                        steps=[
                            dict(status='completed', conclusion='failure'),
                            *job['steps'],
                        ],
                    )
                ]
            ),
            dict(statuses=[]),
            dict(statuses=[receipt, result['writes'][0]]),
            dict(statuses=[dict(receipt, creator={'login': 'other'})]),
            dict(runs=[dict(run, run_attempt=2)]),
            dict(runs=[dict(run, actor={'login': 'other'})]),
            dict(runs=[dict(run, conclusion='cancelled')]),
            dict(runs=[run, dict(run, id=102, conclusion='success')]),
            dict(latestRun=dict(run, run_attempt=2)),
            dict(
                lanes=[lane()],
                runs=[dict(run, path=PATH)],
                statuses=[
                    dict(receipt, context='ci-queue-dispatch/frontend.yml')
                ],
            ),
            dict(jobCount=2),
            dict(jobs=[job, dict(job, id=742)]),
            dict(jobs=[dict(job, head_sha=OTHER)]),
            dict(
                jobs=[
                    dict(
                        job,
                        steps=[dict(status='completed', conclusion='failure')],
                    )
                ]
            ),
            dict(
                annotations=[
                    dict(notice, message='Process completed with exit code 1.')
                ]
            ),
            dict(annotations=[notice, notice]),
            dict(budgetError=True),
            dict(statusWriteError=True),
            dict(refs={'heads/' + run['head_branch']: [HEAD, HEAD, OTHER]}),
            dict(runSnapshots=[[run], [run], [dict(run, run_attempt=2)]]),
        ]:
            with self.subTest(change=change):
                check = dispatch(**{**fixture, **change})
                self.assertNotIn(
                    'retry', [op['route'] for op in check['operations']]
                )

    def test_dispatch_materialized_enqueue_only_for_exact_pr_ref_and_sha(self):
        prefix = 'heads/gh-readonly-queue/master/pr-7-'

        def candidate_ref(ref, sha):
            return {
                'ref': 'refs/' + ref,
                'object': {'type': 'commit', 'sha': sha},
            }

        other_refs = [
            candidate_ref(prefix + 'replaced', HEAD),
            candidate_ref('heads/gh-readonly-queue/master/pr-70-other', OTHER),
        ]
        for materialized, snapshot, available in [
            (False, False, False),
            (False, True, False),
            (False, True, True),
            (True, True, False),
            (True, True, True),
        ]:
            snapshot_head = {'oid': OTHER} if snapshot else None
            refs = list(other_refs)
            if available:
                refs.append(candidate_ref(prefix + 'abcdef', OTHER))
            with self.subTest(
                materialized=materialized,
                snapshot=snapshot,
                available=available,
            ):
                result = dispatch(
                    method='reconcileQueue',
                    eventName='pull_request_target',
                    payload={'pull_request': {'number': 7}},
                    enqueuedCandidate=OTHER if materialized else None,
                    queues=[
                        queue(),  # Initial admission snapshot.
                        queue(),  # Revalidate predecessors before enqueue.
                        queue([entry(headCommit=snapshot_head)]),
                    ],
                    matchingRefs=refs,
                    refs={prefix + 'abcdef': [OTHER]},
                    runs=[admitted_run()],
                    statuses=[
                        {
                            'id': 10,
                            'context': 'ci-passed',
                            'state': 'success',
                            'description': 'Queue admission master CI passed; base policy '
                            + 'f' * 64
                            + '.',
                            'target_url': attempts_url([admitted_run()]),
                        }
                    ],
                )
                self.assertNotIn('error', result, result)
                routes = [r['route'] for r in result['requests']]
                self.assertIn('enqueue', routes)
                self.assertNotIn('pulls', routes)
                queries = [
                    r['options']['ref']
                    for r in result['requests']
                    if r['route'] == 'matchingRefs'
                ]
                self.assertEqual(queries, [prefix] if snapshot else [])
                self.assertEqual(
                    [
                        d['inputs']['queue_head_sha']
                        for d in result['dispatches']
                    ],
                    [OTHER] if available else [],
                )
                self.assertFalse(
                    any(w['context'] == 'ci-passed' for w in result['writes'])
                )

    def test_scheduled_discovery_shares_policy_across_branch_and_candidate_sweeps(
        self,
    ):
        result = dispatch(
            method='reconcileQueue',
            enabled=['~DEFAULT_BRANCH', 'release-2.18'],
            defaultBranch='main',
            queues=[queue()],
            listed=[],
            runs=[],
        )
        self.assertNotIn('error', result, result)
        requests = result['requests']
        self.assertEqual(sum(r['route'] == 'repository' for r in requests), 1)
        self.assertEqual(
            [
                r['options']['branch']
                for r in requests
                if '/rules/branches/' in r['route']
            ],
            ['main', 'release-2.18'],
        )

    def test_scheduled_writer_discovers_without_publishing_status(self) -> None:
        result = dispatch(method='reconcileQueue', runs=[good_run()])
        self.assertNotIn('error', result, result)
        routes = [r['route'] for r in result['requests']]
        self.assertIn('matchingRefs', routes)
        self.assertIn('pulls', routes)
        self.assertNotIn('ci-passed', [w['context'] for w in result['writes']])

    def test_status_discovery_is_read_only_and_binds_the_exact_ref(
        self,
    ) -> None:
        result = dispatch(method='statusCandidates')
        self.assertNotIn('error', result, result)
        self.assertEqual(result['writes'], [])
        self.assertEqual(result['dispatches'], [])
        self.assertEqual(
            result['result'],
            [
                {
                    'head': HEAD,
                    'baseRef': 'master',
                    'branch': 'gh-readonly-queue/master/pr-7-abcdef',
                }
            ],
        )
        empty = dispatch(method='statusCandidates', matchingRefs=[])
        self.assertEqual(empty['result'], [])

    def test_scheduled_recovery_retries_only_expired_missing_lane(self):
        for branch in ['main', 'release-2.18']:
            with self.subTest(branch=branch):
                ready = '.github/workflows/pre-commit.yml'
                result = dispatch(
                    branch=branch,
                    method='reconcileQueue',
                    eventName='schedule',
                    queueOnly=True,
                    lanes=[lane(ready, branch=branch), lane(branch=branch)],
                    runs=[
                        good_run(
                            path=ready,
                            head_branch=f'gh-readonly-queue/{branch}/pr-7-abcdef',
                        )
                    ],
                    statuses=[reservation(created_at='2026-11-13T11:57:00Z')],
                )
                self.assertNotIn('error', result, result)
                self.assertEqual(
                    [d['workflow_id'] for d in result['dispatches']],
                    ['frontend.yml'],
                )
                self.assertTrue(
                    any(
                        w['description']
                        == f'Queue dispatch attempt 2; base {BASE}.'
                        for w in result['writes']
                    ),
                    result,
                )

    def test_current_queue_completion_does_not_scan_for_missing_workflows(self):
        branch = 'gh-readonly-queue/master/pr-7-abcdef'
        for event in ['merge_group', 'workflow_dispatch']:
            with self.subTest(event=event):
                result = dispatch(
                    method='reconcileQueue',
                    eventName='workflow_run',
                    payload={
                        'action': 'completed',
                        'workflow_run': good_run(
                            event=event, head_branch=branch
                        ),
                    },
                )
                self.assertNotIn('error', result, result)
                self.assertEqual(result['dispatches'], [])
                self.assertEqual(result['inventoryRequests'], [])
                self.assertEqual(result['writes'], [])
                self.assertEqual(
                    [
                        (r['route'], r['options']['ref'])
                        for r in result['requests']
                    ],
                    [('ref', 'heads/' + branch)],
                )

    def test_unrelated_or_invalid_workflow_event_performs_no_queue_io(self):
        for run in [
            good_run(event='push'),
            good_run(head_sha='invalid'),
            good_run(head_branch='main'),
            good_run(head_repository={'full_name': 'fork/repo'}),
            good_run(repository={'full_name': 'fork/repo'}),
        ]:
            with self.subTest(run=run):
                result = dispatch(
                    method='reconcileQueue',
                    eventName='workflow_run',
                    payload={'action': 'completed', 'workflow_run': run},
                )
                self.assertNotIn('error', result, result)
                self.assertEqual(result['requests'], [])
                self.assertEqual(result['writes'], [])

    def test_stale_queue_completion_does_not_dispatch_replacement(self):
        branch = 'gh-readonly-queue/master/pr-7-abcdef'
        for sha in [OTHER, None]:
            with self.subTest(sha=sha):
                result = dispatch(
                    method='reconcileQueue',
                    eventName='workflow_run',
                    payload={
                        'action': 'completed',
                        'workflow_run': good_run(head_branch=branch),
                    },
                    refs={'heads/' + branch: [sha]},
                    runs=[
                        good_run(
                            id=11,
                            head_branch=branch,
                            status='in_progress',
                            conclusion=None,
                        ),
                        good_run(
                            id=12,
                            head_branch=branch,
                            head_sha=OTHER,
                            status='in_progress',
                            conclusion=None,
                        ),
                        good_run(
                            id=13,
                            head_branch='gh-readonly-queue/master/pr-8-other',
                            status='in_progress',
                            conclusion=None,
                        ),
                    ],
                )
                self.assertNotIn('error', result, result)
                self.assertEqual(result['dispatches'], [])
                self.assertEqual(
                    [
                        op['options']['run_id']
                        for op in result['operations']
                        if op['route'] == 'cancel'
                    ],
                    [11],
                )
                self.assertEqual(result['inventoryRequests'], [])
                self.assertEqual(result['writes'], [])
                self.assertNotIn(
                    'matchingRefs', [r['route'] for r in result['requests']]
                )

    def test_dispatch_uses_workspace_when_caller_omits_root(self):
        for method in ['dispatchGroup', 'dispatchCandidates']:
            for omit_root in [True, False]:
                with self.subTest(method=method, omit_root=omit_root):
                    result = dispatch(method=method, omitRoot=omit_root)
                    self.assertNotIn('error', result)
                    self.assertEqual(len(result['dispatches']), 1, result)
                    self.assertTrue(result['inventoryRequests'])
                    for request in result['inventoryRequests']:
                        self.assertEqual(
                            request.get('root'), result['workspaceRoot']
                        )

    def test_default_rule_failure_does_not_block_release_dispatch(self):
        for rules in [[], None]:
            with self.subTest(rules=rules):
                result = dispatch(
                    method='dispatchCandidates',
                    branch='release-2.18',
                    lanes=[
                        lane(
                            '.github/workflows/pre-commit.yml',
                            branch='release-2.18',
                        )
                    ],
                    defaultBranch='main',
                    enabled=['~DEFAULT_BRANCH', 'release-2.18'],
                    branchRules={
                        'main': rules,
                        'release-2.18': [{'type': 'merge_queue'}],
                    },
                )
                self.assertTrue(result['error'].startswith('main: '), result)
                self.assertNotIn('release-2.18:', result['error'])
                self.assertEqual(len(result['dispatches']), 1, result)
                self.assertEqual(
                    result['dispatches'][0]['inputs']['queue_base_ref'],
                    'release-2.18',
                )
                self.assertTrue(
                    any(w['context'] == 'ci-passed' for w in result['writes']),
                    result,
                )

    def test_default_selector_dispatches_resolved_candidate_for_either_name(
        self,
    ):
        for branch in ['master', 'main']:
            with self.subTest(branch=branch):
                result = dispatch(
                    method='dispatchCandidates',
                    branch=branch,
                    enabled=['~DEFAULT_BRANCH'],
                )
                self.assertNotIn('error', result)
                self.assertTrue(result['dispatches'])
                for call in result['dispatches']:
                    self.assertTrue(
                        call['ref'].startswith(f'gh-readonly-queue/{branch}/')
                    )
                    self.assertEqual(call['inputs']['queue_base_ref'], branch)

    def test_default_branch_change_before_initial_snapshot_never_dispatches(
        self,
    ):
        for branch in ['master', 'main']:
            with self.subTest(branch=branch):
                other = 'main' if branch == 'master' else 'master'
                result = dispatch(
                    branch=branch,
                    enabled=['~DEFAULT_BRANCH'],
                    defaultBranches=[branch, other],
                )
                self.assertEqual(result['dispatches'], [], result)
                self.assertEqual(result['writes'], [], result)

    def test_default_selector_metadata_failure_never_dispatches(self):
        result = dispatch(
            method='dispatchCandidates',
            enabled=['~DEFAULT_BRANCH'],
            repositoryError=True,
        )
        self.assertIn('Repository unavailable', result['error'])
        self.assertEqual(result['dispatches'], [])
        self.assertEqual(result['writes'], [])

    def test_scheduled_recovery_publishes_completed_ci_without_workflow_run(
        self,
    ):
        for branch in ['master', 'main']:
            with self.subTest(branch=branch):
                result = dispatch(
                    method='dispatchCandidates',
                    branch=branch,
                    runs=[
                        good_run(
                            event='workflow_dispatch',
                            head_branch=f'gh-readonly-queue/{branch}/pr-7-abcdef',
                        )
                    ],
                )
                self.assertNotIn('error', result)
                self.assertEqual(result['dispatches'], [])
                self.assertEqual(
                    [
                        (write['sha'], write['state'])
                        for write in result['writes']
                    ],
                    [(HEAD, 'success')],
                    result,
                )

    def test_sweep_follows_build_depth_and_rechecks_budget_per_candidate(self):
        numbers = range(7, 12)
        refs = [f'gh-readonly-queue/master/pr-{n}-built' for n in numbers]
        heads = [f'{n:040x}' for n in numbers]
        entries = [
            entry(n, position=n - 6, headCommit={'oid': sha})
            for n, sha in zip(numbers, heads)
        ]
        entries.append(entry(12, position=6, headCommit=None))
        rest = {'limit': 15000, 'remaining': 5100}
        graphql = {'limit': 10000, 'remaining': 1700}
        healthy = {'core': rest, 'graphql': graphql}
        low = dict(healthy, graphql=dict(graphql, remaining=1699))
        for budgets, expected in [
            ([healthy], refs),
            ([healthy, low], refs[:2]),
        ]:
            with self.subTest(budgets=budgets):
                result = dispatch(
                    method='dispatchCandidates',
                    queues=[queue(entries)],
                    prs={str(n): pr(n) for n in range(7, 13)},
                    matchingRefs=[
                        {
                            'ref': 'refs/heads/' + ref,
                            'object': {'type': 'commit', 'sha': sha},
                        }
                        for ref, sha in zip(refs, heads)
                    ],
                    refs={
                        'heads/' + ref: [sha] for ref, sha in zip(refs, heads)
                    },
                    budgets=budgets,
                )
                self.assertNotIn('error', result, result)
                self.assertEqual(
                    [call['ref'] for call in result['dispatches']], expected
                )
                self.assertEqual(
                    [
                        w['sha']
                        for w in result['writes']
                        if w['context'].startswith('ci-queue-dispatch/')
                    ],
                    heads[: len(expected)],
                )

    def two_candidate_sweep(self):
        front = 'gh-readonly-queue/master/pr-7-first'
        later = 'gh-readonly-queue/master/pr-8-second'
        options = dict(
            method='dispatchCandidates',
            queues=[
                queue(
                    [
                        entry(headCommit={'oid': HEAD}),
                        entry(8, position=2, headCommit={'oid': OTHER}),
                    ]
                )
            ],
            prs={'7': pr(), '8': pr(8)},
            matchingRefs=[
                {
                    'ref': 'refs/heads/' + name,
                    'object': {'type': 'commit', 'sha': sha},
                }
                for name, sha in [(front, HEAD), (later, OTHER)]
            ],
            refs={'heads/' + front: [HEAD], 'heads/' + later: [OTHER]},
        )
        return front, later, options

    def test_follower_publishes_native_failure_despite_dispatch_error(self):
        _, later, options = self.two_candidate_sweep()
        healthy = {'limit': 15000, 'remaining': 12000}
        for fault, message in [
            ({'dispatchError': True}, 'Dispatch response lost'),
            (
                {'statusWriteErrorContext': 'ci-queue-dispatch/backend.yml'},
                'Status write failed',
            ),
        ]:
            with self.subTest(fault=fault):
                result = dispatch(
                    **options,
                    **fault,
                    budget={'core': healthy, 'graphql': healthy},
                    lanes=[lane(), lane('.github/workflows/backend.yml')],
                    runs=[
                        good_run(
                            head_branch=later,
                            head_sha=OTHER,
                            conclusion='failure',
                        )
                    ],
                )
                self.assertIn(OTHER, result['error'])
                self.assertIn(message, result['error'])
                self.assertEqual(
                    [
                        w['state']
                        for w in result['writes']
                        if w['sha'] == OTHER and w['context'] == 'ci-passed'
                    ],
                    ['failure'],
                )

    def test_sweep_dispatches_prepared_candidates_with_budget(self):
        front, later, options = self.two_candidate_sweep()
        healthy = {'limit': 15000, 'remaining': 12000}
        core = dict(healthy, remaining=5100)
        gql = {'limit': 10000, 'remaining': 1700}
        for native, rest, graphql, error, expected in [
            (False, healthy, healthy, False, [front, later]),
            (True, healthy, healthy, False, [front]),
            (
                False,
                dict(healthy, remaining=6694),
                dict(gql, remaining=9749),
                False,
                [front, later],
            ),
            (False, core, gql, False, [front, later]),
            (False, dict(core, remaining=5099), healthy, False, [front]),
            (False, healthy, dict(gql, remaining=1699), False, [front]),
            (False, dict(core, remaining=15001), healthy, False, [front]),
            (False, healthy, None, False, [front]),
            (False, healthy, healthy, True, [front]),
        ]:
            with self.subTest(
                native=native, rest=rest, graphql=graphql, error=error
            ):
                runs = (
                    [good_run(head_branch=later, head_sha=OTHER)]
                    if native
                    else []
                )
                result = dispatch(
                    **options,
                    runs=runs,
                    budget={'core': rest, 'graphql': graphql},
                    budgetError=error,
                )
                self.assertNotIn('error', result, result)
                self.assertEqual(
                    [call['ref'] for call in result['dispatches']], expected
                )
                self.assertEqual(
                    sum(r['route'] == 'budget' for r in result['requests']),
                    int(not native),
                )
                self.assertEqual(
                    [
                        (w['sha'], w['state'])
                        for w in result['writes']
                        if w['sha'] == OTHER and w['context'] == 'ci-passed'
                    ],
                    [(OTHER, 'success' if native else 'pending')],
                )

    def test_fallback_waits_for_promotion_even_when_first_ref_is_unbuilt(self):
        for base in ['main', 'release-2.18']:
            with self.subTest(base=base):
                earlier = entry(8, branch=base, headCommit=None)
                candidate = entry(
                    7, branch=base, position=2, headCommit={'oid': HEAD}
                )
                options = dict(
                    branch=base,
                    lanes=[
                        lane('.github/workflows/pre-commit.yml', branch=base)
                    ],
                    prs={'7': pr(branch=base), '8': pr(8, branch=base)},
                )
                waiting = dispatch(
                    **options, queues=[queue([earlier, candidate])]
                )
                self.assertNotIn('error', waiting, waiting)
                self.assertEqual(waiting['dispatches'], [])
                self.assertEqual(waiting['writes'], [])
                promoted = dispatch(
                    **options, queues=[queue([{**candidate, 'position': 1}])]
                )
                self.assertNotIn('error', promoted, promoted)
                self.assertEqual(len(promoted['dispatches']), 1)

    def test_shared_candidate_head_is_dispatched_once(self):
        result = dispatch(
            method='dispatchCandidates',
            queues=[
                queue(
                    [
                        entry(headCommit={'oid': HEAD}),
                        entry(number=8, position=2, headCommit={'oid': HEAD}),
                    ]
                )
            ],
            prs={'7': pr(), '8': pr(number=8)},
        )
        self.assertNotIn('error', result)
        self.assertEqual(len(result['dispatches']), 1, result)
        self.assertEqual(
            [
                write['state']
                for write in result['writes']
                if write['context'] == 'ci-passed'
            ],
            ['pending'],
            result,
        )

    def test_rebuilt_candidate_uses_discovered_ref_and_new_sha(self):
        branch = 'gh-readonly-queue/master/pr-7-rebuilt'
        result = dispatch(
            method='dispatchCandidates',
            queues=[queue([entry(headCommit={'oid': OTHER})])],
            matchingRefs=[
                {
                    'ref': 'refs/heads/gh-readonly-queue/master/pr-7-abcdef',
                    'object': {'type': 'commit', 'sha': HEAD},
                },
                {
                    'ref': 'refs/heads/' + branch,
                    'object': {'type': 'commit', 'sha': OTHER},
                },
            ],
            refs={'heads/' + branch: [OTHER]},
            runs=[good_run(event='workflow_dispatch')],
        )
        self.assertNotIn('error', result)
        self.assertEqual(len(result['dispatches']), 1, result)
        self.assertEqual(result['dispatches'][0]['ref'], branch)
        self.assertEqual(
            result['dispatches'][0]['inputs']['queue_head_sha'], OTHER
        )
        self.assertTrue(
            all(write['sha'] == OTHER for write in result['writes'])
        )
        self.assertFalse(
            any(write['state'] == 'success' for write in result['writes'])
        )

    def test_disabled_policy_does_not_read_or_write_github(self):
        result = dispatch(method='dispatchCandidates', enabled=[])
        self.assertNotIn('error', result)
        self.assertEqual(result['requests'], [])
        self.assertEqual(result['inventoryRequests'], [])
        self.assertEqual(result['writes'], [])
        self.assertEqual(result['dispatches'], [])

    def test_position_shift_retries_then_verifies_success(self) -> None:
        active = queue([entry(headCommit={'oid': HEAD})])
        shifted = queue([entry(position=3, headCommit={'oid': HEAD})])
        result = dispatch(
            method='dispatchCandidates',
            runs=[good_run()],
            queues=[active, shifted, active, shifted, active],
        )
        self.assertNotIn('error', result, result)
        self.assertEqual([w['state'] for w in result['writes']], ['success'])
        self.assertEqual(result['dispatches'], [])

    def test_unsettled_positions_defer_only_uncertain_verdict(self) -> None:
        active = queue([entry(headCommit={'oid': HEAD})])
        shifted = queue([entry(position=3, headCommit={'oid': HEAD})])
        for conclusion, expected in [
            ('success', 'pending'),
            ('failure', 'failure'),
        ]:
            result = dispatch(
                method='dispatchCandidates',
                runs=[good_run(conclusion=conclusion)],
                queues=[active, active, shifted],
            )
            self.assertEqual(
                [w['state'] for w in result['writes']], [expected], result
            )
            self.assertEqual(
                sum(r['route'] == 'queue' for r in result['requests']), 4
            )
            self.assertEqual(result['dispatches'], [])

    def test_malformed_member_during_reorder_still_fails(self) -> None:
        active = queue([entry(headCommit={'oid': HEAD})])
        malformed = queue([entry(position=3, headCommit={'oid': 'bad'})])
        result = dispatch(
            method='dispatchCandidates',
            runs=[good_run()],
            queues=[active, active, malformed],
        )
        self.assertIn('error', result)
        self.assertEqual([w['state'] for w in result['writes']], ['failure'])

    def test_disappeared_candidate_skips_dispatch_and_verdict(self) -> None:
        active = queue([entry(headCommit={'oid': HEAD})])
        ref = 'heads/gh-readonly-queue/master/pr-7-abcdef'
        for changed in (None, OTHER):
            result = dispatch(
                method='dispatchCandidates',
                queues=[active, queue([])],
                refs={ref: [changed]},
            )
            self.assertNotIn('error', result, result)
            self.assertEqual(result['dispatches'], [])
            self.assertEqual(result['writes'], [])

    def test_ref_deleted_before_verdict(self) -> None:
        active = queue([entry(headCommit={'oid': HEAD})])
        result = dispatch(
            method='dispatchCandidates',
            queues=[active, active, queue([])],
            refs={'heads/gh-readonly-queue/master/pr-7-abcdef': [HEAD, None]},
            statuses=[reservation()],
        )
        self.assertNotIn('error', result, result)
        self.assertEqual(result['writes'], [])

    def test_ref_replaced_before_verdict(self) -> None:
        active = queue([entry(headCommit={'oid': HEAD})])
        result = dispatch(
            method='dispatchCandidates',
            queues=[active, active, queue([])],
            refs={'heads/gh-readonly-queue/master/pr-7-abcdef': [HEAD, OTHER]},
            statuses=[reservation()],
        )
        self.assertNotIn('error', result, result)
        self.assertEqual(result['writes'], [])

    def test_candidate_loss_preserves_write_errors(self) -> None:
        active = queue([entry(headCommit={'oid': HEAD})])
        for reads, options, error in [
            (
                3,
                dict(statusWriteErrorContext='ci-queue-dispatch/lane-0.yml'),
                'Status write failed',
            ),
            (4, dict(dispatchError=True), 'Dispatch response lost'),
        ]:
            with self.subTest(error=error):
                result = dispatch(
                    method='dispatchCandidates',
                    lanes=[
                        lane(path=f'.github/workflows/lane-{i}.yml')
                        for i in range(9)
                    ],
                    queues=[active] * reads + [queue([])],
                    refsAfterReservation={
                        'heads/gh-readonly-queue/master/pr-7-abcdef': [None]
                        if reads == 3
                        else [HEAD, HEAD, HEAD, None]
                    },
                    **options,
                )
                self.assertIn(error, result.get('error', ''))
                self.assertEqual(
                    len(result['dispatches']), 0 if reads == 3 else 4
                )

    def test_uncertain_candidate_remains_an_error(self) -> None:
        active = queue([entry(headCommit={'oid': HEAD})])
        ref = 'heads/gh-readonly-queue/master/pr-7-abcdef'
        for snapshot, current in [
            (active, None),
            (queue([]), HEAD),
            (queue([], pageInfo={'hasNextPage': True}), None),
        ]:
            result = dispatch(
                method='dispatchCandidates',
                queues=[active, snapshot],
                refs={ref: [current]},
            )
            self.assertIn('error', result, result)
            self.assertEqual(result['dispatches'], [])

    def test_incomplete_confirmation_keeps_failure(self) -> None:
        active = queue([entry(headCommit={'oid': HEAD})])
        result = dispatch(
            method='dispatchCandidates',
            queues=[
                active,
                queue([]),
                queue([], pageInfo={'hasNextPage': True}),
            ],
            refs={'heads/gh-readonly-queue/master/pr-7-abcdef': [None]},
        )
        self.assertIn('error', result)
        self.assertEqual(result['dispatches'], [])
        self.assertEqual(result['writes'][-1]['state'], 'failure')

    def test_missing_candidate_ref_waits_for_queue_rebuild(self):
        result = dispatch(method='dispatchCandidates', matchingRefs=[])
        self.assertNotIn('error', result)
        self.assertEqual(result['dispatches'], [])
        self.assertEqual(result['writes'], [])

    def test_ambiguous_head_does_not_strand_its_sibling(self) -> None:
        fixture = {
            'queues': [
                queue(
                    [
                        entry(headCommit={'oid': HEAD}),
                        entry(number=8, position=2, headCommit={'oid': OTHER}),
                    ]
                )
            ],
            'prs': {'7': pr(), '8': pr(number=8)},
            'matchingRefs': [
                {
                    'ref': f'refs/heads/gh-readonly-queue/master/pr-{suffix}',
                    'object': {'type': 'commit', 'sha': sha},
                }
                for suffix, sha in [
                    ('7-abcdef', HEAD),
                    ('8-one', OTHER),
                    ('8-two', OTHER),
                ]
            ],
        }
        discovery = dispatch(method='statusCandidates', **fixture)
        self.assertEqual(
            [group['head'] for group in discovery['result']], [HEAD]
        )
        failures = [
            op['message']
            for op in discovery['operations']
            if op['route'] == 'setFailed'
        ]
        self.assertEqual(len(failures), 1)
        self.assertIn(OTHER, failures[0])
        self.assertIn('Ambiguous queue candidate ref', failures[0])
        result = dispatch(method='dispatchCandidates', **fixture)
        self.assertIn(OTHER, result['error'])
        self.assertIn('Ambiguous queue candidate ref', result['error'])
        self.assertEqual(
            [d['inputs']['queue_head_sha'] for d in result['dispatches']],
            [HEAD],
        )
        self.assertEqual({w['sha'] for w in result['writes']}, {HEAD})

    def test_ambiguous_candidate_refs_fail_closed(self):
        result = dispatch(
            method='dispatchCandidates',
            matchingRefs=[
                {
                    'ref': f'refs/heads/gh-readonly-queue/master/pr-7-{suffix}',
                    'object': {'type': 'commit', 'sha': HEAD},
                }
                for suffix in ['one', 'two']
            ],
        )
        self.assertIn('error', result)
        self.assertEqual(result['dispatches'], [])
        self.assertEqual(result['writes'], [])


class QueueDispatchTest(unittest.TestCase):
    def test_full_fanout_batches_member_policy_at_every_boundary(self):
        members = [
            entry(number=number, position=index + 1, headCommit={'oid': HEAD})
            for index, number in enumerate(range(7, 27))
        ]
        result = dispatch(
            lanes=[
                lane(path=f'.github/workflows/lane-{index}.yml')
                for index in range(32)
            ],
            queues=[queue(members)],
            prs={str(number): pr(number=number) for number in range(7, 27)},
        )
        self.assertNotIn('error', result)
        self.assertEqual(len(result['dispatches']), 32)
        routes = [request['route'] for request in result['requests']]
        # Initial snapshot plus three validations per eight-lane batch.
        # Each fresh boundary is one GraphQL snapshot plus active-rules REST;
        # native/dispatched workflow and status discovery add three reads.
        self.assertEqual(len(result['requests']), 29)
        self.assertEqual(routes.count('dispatchSnapshot'), 13)
        self.assertEqual(routes.count('queue'), 0)
        self.assertEqual(routes.count('policies'), 0)
        self.assertEqual(routes.count('pr'), 0)
        self.assert_candidate_counts(result, 13, 32, 32)

    def assert_candidate_counts(
        self, result, validations, reservations, dispatches
    ):
        summaries = [
            row
            for row in result['summaries']
            if row.get('event') == 'queue_candidate_dispatch'
        ]
        self.assertEqual(len(summaries), 1, summaries)
        summary = summaries[0]
        self.assertEqual(summary['candidate'], HEAD)
        self.assertEqual(summary['validations'], validations)
        self.assertEqual(summary['reservations'], reservations)
        self.assertEqual(summary['dispatches'], dispatches)

    def test_replaced_candidate_during_batch_reservation_gets_zero_dispatches(
        self,
    ):
        result = dispatch(
            lanes=[
                lane(path=f'.github/workflows/lane-{i}.yml') for i in range(8)
            ],
            replaceOnReservation='ci-queue-dispatch/lane-3.yml',
        )
        self.assertNotIn('error', result)
        self.assertEqual(len(result['writes']), 8)
        self.assertEqual(
            [call['workflow_id'] for call in result['dispatches']], []
        )
        self.assert_candidate_counts(result, 3, 8, 0)

    def test_rebuild_between_dispatch_waves_stops_second_wave(self) -> None:
        result = dispatch(
            lanes=[
                lane(path=f'.github/workflows/lane-{i}.yml') for i in range(9)
            ],
            refs={
                'heads/gh-readonly-queue/master/pr-7-abcdef': [
                    HEAD,
                    HEAD,
                    HEAD,
                    OTHER,
                ]
            },
        )
        self.assertNotIn('error', result, result)
        self.assert_candidate_counts(result, 4, 8, 4)
        self.assertEqual(result['completedDispatches'], 4)

    def test_full_35_lane_validation_count(self) -> None:
        result = dispatch(
            lanes=[
                lane(path=f'.github/workflows/lane-{i}.yml') for i in range(35)
            ],
            statusWriteDelayMs=1,
            dispatchDelayMs=1,
        )
        self.assertNotIn('error', result, result)
        self.assert_candidate_counts(result, 15, 35, 35)
        self.assertEqual(result['peakWrites'], 4)
        self.assertEqual(result['peakDispatches'], 4)

    def test_missing_workflows_use_bounded_parallel_dispatch(self):
        result = dispatch(
            lanes=[
                lane(path=f'.github/workflows/lane-{i}.yml') for i in range(9)
            ],
            dispatchDelayMs=10,
        )
        self.assertNotIn('error', result)
        self.assertEqual(len(result['dispatches']), 9)
        self.assertEqual(result['peakDispatches'], 4)
        self.assertEqual(result['activeDispatches'], 0)
        self.assertEqual(result['completedDispatches'], 9)

    def test_failed_reservation_drains_siblings_before_reporting_error(self):
        result = dispatch(
            lanes=[
                lane(path=f'.github/workflows/lane-{i}.yml') for i in range(9)
            ],
            statusWriteErrorContext='ci-queue-dispatch/lane-0.yml',
            statusWriteDelayMs=20,
            dispatchDelayMs=10,
        )
        self.assertIn('Status write failed', result['error'])
        self.assertEqual(len(result['writes']), 4)
        self.assertEqual(len(result['dispatches']), 3)
        self.assert_candidate_counts(result, 3, 4, 3)
        self.assertEqual(result['completedDispatches'], 3)
        self.assertEqual(result['activeDispatches'], 0)
        self.assertFalse(
            any(
                'lane-4' in call['workflow_id'] for call in result['dispatches']
            )
        )

    def test_invalid_receipt_preserves_valid_sibling_dispatch(self):
        result = dispatch(
            lanes=[lane(), lane(path='.github/workflows/other.yml')],
            statuses=[reservation(state='error')],
        )
        self.assertIn('Invalid queue dispatch reservation', result['error'])
        self.assertEqual(
            [call['workflow_id'] for call in result['dispatches']],
            ['other.yml'],
        )
        self.assert_candidate_counts(result, 3, 1, 1)

    def test_invalid_receipt_does_not_skip_second_reservation_wave(
        self,
    ) -> None:
        result = dispatch(
            lanes=[
                lane(path=f'.github/workflows/lane-{i}.yml') for i in range(8)
            ],
            statuses=[
                reservation(
                    context='ci-queue-dispatch/lane-7.yml', state='error'
                )
            ],
        )
        self.assertIn('Invalid queue dispatch reservation', result['error'])
        self.assertCountEqual(
            [call['workflow_id'] for call in result['dispatches']],
            [f'lane-{i}.yml' for i in range(7)],
        )
        self.assert_candidate_counts(result, 4, 7, 7)

    def test_hold_after_parallel_reservations_stops_later_batches(self):
        result = dispatch(
            lanes=[
                lane(path=f'.github/workflows/lane-{i}.yml') for i in range(9)
            ],
            prAfterReservation=pr(labels=[{'name': 'do-not-merge/hold'}]),
        )
        self.assertIn('error', result)
        self.assertEqual(len(result['writes']), 8)
        self.assertEqual(result['dispatches'], [])

    def assert_never_publishes_success(self, result):
        self.assertFalse(
            any(status['state'] == 'success' for status in result['writes']),
            result,
        )

    def test_missing_lane_dispatches_exact_candidate_for_either_branch(self):
        for branch in ['master', 'main', 'release-2.18']:
            with self.subTest(branch=branch):
                result = dispatch(
                    branch=branch,
                    lanes=[
                        lane('.github/workflows/pre-commit.yml', branch=branch)
                    ],
                )
                self.assertNotIn('error', result)
                self.assertEqual(len(result['dispatches']), 1, result)
                call = result['dispatches'][0]
                self.assertEqual(call['owner'], 'owner')
                self.assertEqual(call['repo'], 'repo')
                self.assertEqual(call['workflow_id'], 'pre-commit.yml')
                self.assertEqual(
                    call['ref'], f'gh-readonly-queue/{branch}/pr-7-abcdef'
                )
                self.assertEqual(
                    call['inputs'],
                    {
                        'queue_head_sha': HEAD,
                        'queue_base_ref': branch,
                        'queue_base_sha': BASE,
                    },
                )
                self.assert_never_publishes_success(result)
                reservations = [
                    write
                    for write in result['writes']
                    if write['context'] == 'ci-queue-dispatch/pre-commit.yml'
                ]
                self.assertEqual(len(reservations), 1, result)
                self.assertEqual(
                    reservations[0]['description'],
                    f'Queue dispatch attempt 1; base {BASE}.',
                )
                self.assertEqual(reservations[0]['sha'], HEAD)
                self.assertEqual(reservations[0]['state'], 'pending')
                self.assertTrue(result['inventoryRequests'])
                for request in result['inventoryRequests']:
                    self.assertEqual(
                        request['pullRequest']['base']['sha'], BASE
                    )
                    self.assertEqual(
                        request['pullRequest']['base']['ref'], branch
                    )

    def test_disabled_policy_never_dispatches(self):
        result = dispatch(enabled=[])
        self.assertEqual(result['dispatches'], [])
        self.assertEqual(result['writes'], [])

    def test_unenforced_queue_never_dispatches(self):
        result = dispatch(rules=[])
        self.assertIn('error', result)
        self.assertEqual(result['dispatches'], [])
        self.assert_never_publishes_success(result)

    def test_existing_native_or_dispatched_attempt_is_not_duplicated(self):
        for event in ['merge_group', 'workflow_dispatch']:
            for status, conclusion in [
                ('queued', None),
                ('in_progress', None),
                ('completed', 'success'),
                ('completed', 'failure'),
                ('completed', 'cancelled'),
            ]:
                with self.subTest(
                    event=event, status=status, conclusion=conclusion
                ):
                    run = good_run(
                        event=event, status=status, conclusion=conclusion
                    )
                    result = dispatch(runs=[run])
                    self.assertNotIn('error', result)
                    self.assertEqual(result['dispatches'], [], result)
                    self.assert_never_publishes_success(result)

    def test_unrelated_runs_cannot_suppress_required_dispatch(self):
        for changed in [
            {'event': 'push'},
            {'event': 'pull_request'},
            {'head_sha': OTHER},
            {'head_branch': 'master'},
            {'head_repository': {'full_name': 'attacker/repo'}},
            {'path': '.github/workflows/unrelated.yml'},
        ]:
            with self.subTest(changed=changed):
                result = dispatch(runs=[good_run(**changed)])
                self.assertNotIn('error', result)
                self.assertEqual(len(result['dispatches']), 1, result)

    def test_only_missing_inventory_lane_is_dispatched(self):
        result = dispatch(
            lanes=[lane(), lane('.github/workflows/backend.yml')],
            runs=[good_run()],
        )
        self.assertNotIn('error', result)
        self.assertEqual(
            [call['workflow_id'] for call in result['dispatches']],
            ['backend.yml'],
        )
        self.assert_never_publishes_success(result)

    @staticmethod
    def stale_guard_fixture() -> dict:
        bot = {'login': 'github-actions[bot]', 'type': 'Bot'}
        run = good_run(
            event='workflow_dispatch',
            conclusion='failure',
            created_at='2026-11-13T11:59:31Z',
            run_started_at='2026-11-13T11:59:32Z',
            actor=bot,
            triggering_actor=bot,
        )
        receipt = reservation(
            description=f'Queue dispatch attempt 1; base {OTHER}.', creator=bot
        )
        guard = dict(
            run_id=100,
            run_attempt=1,
            head_sha=HEAD,
            name='queue-dispatch-guard / validate',
            status='completed',
            conclusion='failure',
            steps=[
                dict(
                    name='Validate exact queue dispatch identity',
                    conclusion='failure',
                ),
                dict(name=f'Stale queue base {OTHER}', conclusion='success'),
            ],
        )
        return dict(
            runs=[run],
            statuses=[receipt],
            jobs=[guard],
            comparison=dict(status='ahead', behind_by=0, ahead_by=3),
        )

    def test_stalled_dispatch(self) -> None:
        fixture = self.stale_guard_fixture()
        created = '2026-11-13T11:45:00Z'
        run = dict(
            fixture['runs'][0],
            status='queued',
            conclusion=None,
            created_at=created,
            run_started_at=created,
        )
        receipt = reservation(created_at=created, creator=run['actor'])
        fixture.update(
            runs=[run], statuses=[receipt], jobs=[], jobSnapshots=[[]]
        )
        result = dispatch(**fixture)
        self.assertNotIn('error', result, result)
        self.assertEqual(len(result['dispatches']), 1)
        self.assertEqual(
            result['dispatches'][0]['inputs']['queue_head_sha'], HEAD
        )
        probes = [
            req['options']
            for req in result['requests']
            if req['route'] == 'attemptJobs'
        ]
        self.assertEqual(
            [(p['run_id'], p['attempt_number']) for p in probes],
            [(run['id'], 1)] * 2,
        )
        retry = result['writes'][0]
        self.assertEqual(retry['description'], reservation(2)['description'])
        for change in [
            dict(eventName='workflow_dispatch'),
            dict(runs=[dict(run, created_at='2026-11-13T11:45:01Z')]),
            dict(runs=[dict(run, event='merge_group')]),
            dict(runs=[dict(run, actor={'login': 'human'})]),
            dict(runs=[dict(run, triggering_actor={'login': 'human'})]),
            dict(runs=[dict(run, run_attempt=2)]),
            dict(runs=[dict(run, status='in_progress')]),
            dict(runs=[run, dict(run, id=101)]),
            dict(statuses=[]),
            dict(statuses=[dict(receipt, creator=None)]),
            dict(statuses=[dict(retry, creator=run['actor']), receipt]),
            dict(jobCount=1),
            dict(jobSnapshots=[[dict(status='queued')]]),
            dict(jobSnapshots=[[], [dict(status='in_progress')]]),
            dict(runsAfterReservation=[dict(run, status='in_progress')]),
            dict(runsAfterReservation=[run, dict(run, id=101)]),
        ]:
            with self.subTest(change=change):
                result = dispatch(**{**fixture, **change})
                self.assertNotIn('error', result, result)
                self.assertEqual(result['dispatches'], [])

    def test_base_moves_between_recovery_waves(self) -> None:
        # Only a recovery in the unsent wave can reclaim its reservation.
        for position in (0, 4):
            with self.subTest(position=position):
                lanes = [
                    lane(path=f'.github/workflows/lane-{i}.yml')
                    for i in range(4)
                ]
                lanes.insert(position, lane())
                result = dispatch(
                    **self.stale_guard_fixture(),
                    lanes=lanes,
                    refs={'heads/master': [BASE, BASE, BASE, 'd' * 40]},
                )
                self.assertNotIn('error', result, result)
                dispatched = [
                    item['workflow_id'] for item in result['dispatches']
                ]
                self.assertEqual(len(dispatched), 4)
                self.assertEqual('frontend.yml' in dispatched, position == 0)
                deferred = [
                    item['context']
                    for item in result['writes']
                    if item['state'] == 'error'
                ]
                self.assertEqual(
                    deferred,
                    ['ci-queue-dispatch/frontend.yml'] if position == 4 else [],
                )

    def test_base_moves_after_recovery_reservation(self) -> None:
        fixture = self.stale_guard_fixture()
        receipt = fixture['statuses'][0]
        moved = dispatch(
            **fixture, refsAfterReservation={'heads/master': ['d' * 40]}
        )
        self.assertEqual(moved['dispatches'], [])
        self.assertEqual(len(moved['writes']), 2)
        history = [
            dict(w, creator=receipt['creator'])
            for w in reversed(moved['writes'])
        ]
        fixture['statuses'] = history + [receipt]
        resumed = dispatch(**fixture, refs={'heads/master': ['d' * 40]})
        self.assertEqual(len(resumed['dispatches']), 1)
        self.assertEqual(
            resumed['dispatches'][0]['inputs']['queue_base_sha'], 'd' * 40
        )

    def test_snapshot_failure_after_reservation_can_resume(self) -> None:
        fixture = self.stale_guard_fixture()
        interrupted = dispatch(**fixture, snapshotReadError=True)
        self.assertIn('Queue unavailable', interrupted['error'])
        self.assertEqual(interrupted['dispatches'], [])
        receipt = fixture['statuses'][0]
        fixture['statuses'] = [
            dict(write, creator=receipt['creator'])
            for write in reversed(interrupted['writes'])
        ] + [receipt]
        resumed = dispatch(**fixture)
        self.assertNotIn('error', resumed, resumed)
        self.assertEqual(len(resumed['dispatches']), 1)
        self.assertEqual(
            resumed['writes'][0]['description'],
            f'Queue dispatch attempt 3; base {BASE}.',
        )

    def test_history_failure_can_resume_only_before_dispatch(self) -> None:
        fixture = self.stale_guard_fixture()
        receipt = fixture['statuses'][0]
        bot = receipt['creator']
        interrupted = dispatch(**fixture, historyReadError=True)
        self.assertIn('History unavailable', interrupted['error'])
        self.assertEqual(interrupted['dispatches'], [])
        self.assertEqual(len(interrupted['writes']), 2)
        history = [
            dict(w, creator=bot) for w in reversed(interrupted['writes'])
        ] + [receipt]
        recovery = {**fixture, 'statuses': history}
        resumed = dispatch(**recovery)
        self.assertNotIn('error', resumed, resumed)
        self.assertEqual(len(resumed['dispatches']), 1)
        self.assertEqual(
            resumed['writes'][0]['description'],
            f'Queue dispatch attempt 3; base {BASE}.',
        )
        exhausted = dispatch(**recovery, historyReadError=True)
        self.assertEqual(len(exhausted['writes']), 1)
        self.assertEqual(exhausted['dispatches'], [])
        ambiguous = dispatch(**fixture, dispatchError=True)
        self.assertEqual(len(ambiguous['writes']), 1)
        self.assertEqual(
            dispatch(
                **{
                    **fixture,
                    'statuses': [
                        dict(ambiguous['writes'][0], creator=bot),
                        receipt,
                    ],
                }
            )['dispatches'],
            [],
        )
        for invalid in [
            [dict(history[0], creator=None), *history[1:]],
            [
                dict(
                    history[0],
                    description='Queue recovery stopped before dispatch for run 101.',
                ),
                *history[1:],
            ],
            [history[0], receipt],
            [history[0], dict(history[1], creator=None), receipt],
        ]:
            self.assertEqual(
                dispatch(**{**fixture, 'statuses': invalid})['dispatches'], []
            )

    def test_only_stale_guard_gets_a_fresh_dispatch(self) -> None:
        fixture = self.stale_guard_fixture()
        receipt = fixture['statuses'][0]
        bot = receipt['creator']
        run = fixture['runs'][0]
        guard = fixture['jobs'][0]
        result = dispatch(**fixture)
        self.assertNotIn('error', result, result)
        self.assertEqual(len(result['dispatches']), 1)
        self.assertEqual(
            result['dispatches'][0]['inputs']['queue_base_sha'], BASE
        )
        self.assertEqual(
            result['writes'][0]['description'],
            f'Queue dispatch attempt 2; base {BASE}.',
        )
        self.assertEqual(
            next(r for r in result['requests'] if r['route'] == 'compare')[
                'options'
            ]['basehead'],
            f'{BASE}...{HEAD}',
        )
        for replacement in [dict(run, id=101), dict(run, run_attempt=2)]:
            with self.subTest(replacement=replacement):
                result = dispatch(**fixture, runsAfterReservation=[replacement])
                self.assertNotIn('error', result, result)
                self.assertEqual(len(result['writes']), 1)
                self.assertEqual(result['dispatches'], [])
        for timestamp in [None, 'invalid', '2026-11-13T11:59:32Z']:
            with self.subTest(timestamp=timestamp):
                result = dispatch(
                    **{
                        **fixture,
                        'statuses': [dict(receipt, created_at=timestamp)],
                    }
                )
                self.assertNotIn('error', result, result)
                self.assertEqual(result['writes'], [])
                self.assertEqual(result['dispatches'], [])
        for changed in [
            dict(statuses=[]),
            dict(statuses=[reservation(creator=bot)]),
            dict(statuses=[dict(receipt, creator=None)]),
            dict(statuses=result['writes']),
            dict(
                statuses=[
                    dict(
                        receipt,
                        description=f'Queue dispatch attempt 2; base {OTHER}.',
                    )
                ]
            ),
            dict(runs=[dict(run, actor=None)]),
            dict(runs=[dict(run, event='merge_group')]),
            dict(runs=[dict(run, run_attempt=2)]),
            dict(runs=[dict(run, conclusion='cancelled')]),
            dict(runs=[run, good_run(id=101)]),
            dict(runSnapshots=[[], [run], [good_run(id=101)], [run]]),
            dict(
                jobs=[
                    dict(
                        guard,
                        steps=guard['steps'][:1]
                        + [
                            dict(
                                name=f'Stale queue base {BASE}',
                                conclusion='success',
                            )
                        ],
                    )
                ]
            ),
            dict(jobs=[guard, dict(guard, name='real test')]),
            dict(jobs=[dict(guard, steps=guard['steps'][:1])]),
            dict(jobs=[dict(guard, head_sha=OTHER)]),
            dict(comparison=dict(status='diverged', behind_by=1, ahead_by=2)),
            dict(refsAfterReservation={'heads/master': [OTHER]}),
        ]:
            with self.subTest(changed=changed):
                result = dispatch(**{**fixture, **changed})
                self.assertNotIn('error', result, result)
                self.assertEqual(result['dispatches'], [])

    def test_recent_reservation_covers_delayed_run_registration(self):
        result = dispatch(statuses=[reservation()])
        self.assertNotIn('error', result)
        self.assertEqual(result['dispatches'], [], result)

    def test_expired_reservation_retries_with_next_attempt(self):
        result = dispatch(
            statuses=[reservation(created_at='2026-11-13T11:57:00Z')]
        )
        self.assertNotIn('error', result)
        self.assertEqual(len(result['dispatches']), 1, result)
        self.assertTrue(
            any(
                write['description']
                == f'Queue dispatch attempt 2; base {BASE}.'
                for write in result['writes']
            ),
            result,
        )

    def test_retry_limit_cannot_create_unbounded_dispatches(self):
        result = dispatch(
            statuses=[reservation(attempt=3, created_at='2026-11-13T11:57:00Z')]
        )
        self.assertEqual(result['dispatches'], [], result)
        self.assert_never_publishes_success(result)

    def test_lost_dispatch_response_preserves_reservation_for_retry(self):
        result = dispatch(dispatchError=True)
        self.assertIn('error', result)
        self.assertEqual(len(result['dispatches']), 1, result)
        self.assert_candidate_counts(result, 3, 1, 1)
        self.assertTrue(
            any(
                write['context'] == 'ci-queue-dispatch/frontend.yml'
                and write['state'] == 'pending'
                for write in result['writes']
            ),
            result,
        )
        self.assert_never_publishes_success(result)

    def test_reservation_failure_prevents_dispatch(self):
        result = dispatch(statusWriteError=True)
        self.assertIn('error', result)
        self.assertEqual(result['dispatches'], [])
        self.assert_never_publishes_success(result)

    def test_candidate_rebuild_before_dispatch_does_not_reuse_old_sha(self):
        for ref in [
            'heads/gh-readonly-queue/master/pr-7-abcdef',
            'heads/master',
        ]:
            with self.subTest(ref=ref):
                result = dispatch(refsAfterReservation={ref: [OTHER]})
                self.assertEqual(result['dispatches'], [], result)
                self.assert_never_publishes_success(result)

    def test_candidate_moving_back_after_reservation_waits_for_promotion(self):
        first = queue([entry(headCommit={'oid': HEAD})])
        moved = queue(
            [
                entry(8, headCommit={'oid': OTHER}),
                entry(7, position=2, headCommit={'oid': HEAD}),
            ]
        )
        result = dispatch(
            queues=[first, first, moved], prs={'7': pr(), '8': pr(8)}
        )
        self.assertNotIn('error', result, result)
        self.assertEqual(len(result['writes']), 1)
        self.assertEqual(
            result['writes'][0]['context'], 'ci-queue-dispatch/frontend.yml'
        )
        self.assertEqual(result['dispatches'], [])

    def test_hold_added_after_reservation_prevents_dispatch(self):
        result = dispatch(
            prAfterReservation=pr(labels=[{'name': 'do-not-merge/hold'}])
        )
        self.assertIn('error', result)
        self.assertEqual(result['dispatches'], [], result)
        self.assert_never_publishes_success(result)

    def test_missing_candidate_or_incomplete_membership_fails_closed(self):
        for changed in [queue([]), queue([], pageInfo={'hasNextPage': True})]:
            with self.subTest(changed=changed):
                result = dispatch(queues=[changed])
                self.assertIn('error', result)
                self.assertEqual(result['dispatches'], [], result)
                self.assert_never_publishes_success(result)

    def test_unavailable_evidence_fails_closed(self):
        for option in [
            'runsError',
            'statusesError',
            'queueError',
            'inventoryError',
        ]:
            with self.subTest(option=option):
                result = dispatch(**{option: True})
                self.assertIn('error', result)
                self.assertEqual(result['dispatches'], [], result)
                self.assert_never_publishes_success(result)

    def test_invalid_existing_run_metadata_is_not_treated_as_evidence(self):
        result = dispatch(runs=[good_run(run_attempt=0)])
        self.assertIn('error', result)
        self.assertEqual(result['dispatches'], [], result)
        self.assert_never_publishes_success(result)


if __name__ == '__main__':
    unittest.main()
