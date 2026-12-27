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
"""Exercise queue admission and revocation against deterministic GitHub
fixtures."""

import copy
import hashlib
import json
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[3]
MODULE = ROOT / '.github/resources/scripts/merge_queue_admission.js'
HEAD = 'a' * 40
BASE = 'b' * 40
CANDIDATE = 'c' * 40
OTHER = 'd' * 40


def attempts_url(runs):
    payload = sorted(
        [
            [r['id'], r['run_attempt'], r['status'], r['conclusion']]
            for r in runs
        ]
    )
    stamp = hashlib.sha256(
        json.dumps(payload, separators=(',', ':')).encode()
    ).hexdigest()
    return (
        f'https://github.com/owner/repo/actions/runs/42#queue-attempts={stamp}'
    )


def admitted_run(**overrides):
    return {
        'id': 100,
        'run_attempt': 1,
        'event': 'pull_request',
        'head_sha': HEAD,
        'status': 'completed',
        'conclusion': 'success',
        'created_at': '2026-11-13T12:00:00Z',
        'run_started_at': '2026-11-13T12:00:00Z',
        **overrides,
    }


def pr(number=7, branch='master', **overrides):
    return {
        'number': number,
        'node_id': f'PR_{number}',
        'state': 'open',
        'draft': False,
        'merged': False,
        'head': {'sha': HEAD},
        'base': {'ref': branch, 'repo': {'full_name': 'owner/repo'}},
        'labels': [{'name': 'approved'}, {'name': 'lgtm'}],
        'user': {'login': 'contributor', 'type': 'User'},
        **overrides,
    }


def entry(number=7, branch='master', position=1, **overrides):
    return {
        'id': f'ENTRY_{number}',
        'position': position,
        'headCommit': {'oid': CANDIDATE},
        'baseCommit': {'oid': BASE},
        'pullRequest': {
            'number': number,
            'headRefOid': HEAD,
            'baseRefName': branch,
        },
        **overrides,
    }


def queue(
    entries: list[dict] | None = None, *, base: str = BASE, **overrides: object
) -> dict:
    entries = [] if entries is None else entries
    return {
        'repository': {
            'nameWithOwner': 'owner/repo',
            'baseRef': {'target': {'oid': base}},
            'mergeQueue': {
                'entries': {
                    'nodes': entries,
                    'totalCount': len(entries),
                    'pageInfo': {'hasNextPage': False},
                    **overrides,
                }
            },
        }
    }


def run_case(
    method: str = 'reconcilePR', branch: str = 'master', **options: object
) -> dict:
    fixture = {
        'method': method,
        'branch': branch,
        'number': 7,
        'eventName': 'schedule',
        'payload': {},
        'enabled': [branch],
        'prs': {'7': [pr(branch=branch)]},
        'queues': [queue()],
        'rules': [
            [
                {'type': 'merge_queue'},
                {
                    'type': 'pull_request',
                    'parameters': {'required_review_thread_resolution': True},
                },
            ]
        ],
        'statuses': [
            [
                {
                    'id': 10,
                    'context': 'ci-passed',
                    'state': 'success',
                    'target_url': attempts_url([admitted_run()]),
                    'description': f'Queue admission {branch} CI passed; base policy '
                    + 'f' * 64
                    + '.',
                }
            ]
        ],
        'runs': [
            [
                {
                    'id': 100,
                    'run_attempt': 1,
                    'status': 'completed',
                    'conclusion': 'success',
                    'event': 'pull_request',
                    'head_sha': HEAD,
                    'created_at': '2026-11-13T12:00:00Z',
                    'run_started_at': '2026-11-13T12:00:00Z',
                }
            ]
        ],
        'listed': [{'number': 7}],
        **options,
    }
    with tempfile.TemporaryDirectory() as directory:
        root = Path(directory)
        (root / '.github').mkdir()
        (root / '.github/merge-queue-policy.json').write_text(
            json.dumps(
                {
                    'version': 1,
                    'enabled_branches': fixture['enabled'],
                }
            )
        )
        if fixture.get('repository_policy'):
            root = ROOT
        script = f"""
const f = {json.dumps(fixture)};
const writes = [], calls = [], diagnostics = [];
if (f.mockGateRecovery) {{
  const helper = require({json.dumps(str(MODULE.with_name('merge_queue_pr_gate_recovery.js')))});
  helper.recoverPRGate = async options => {{
    calls.push({{route:'gate-recovery'}});
    if (await options.revalidate() && await options.revalidate()) writes.push({{route:'gate-rerun'}});
  }};
}}
const gate = require({json.dumps(str(MODULE))});
let retryStatus;
let enqueued = false;
let compensatingRemoval = false;
const counts = {{}};
function next(name, values) {{
  const n = counts[name] || 0; counts[name] = n + 1;
  const value = values[Math.min(n, values.length - 1)];
  if (value === null) throw new Error('Fixture API failure: ' + name);
  return value;
}}
const github = {{rest: {{
  actions: {{listWorkflowRunsForRepo:'runs', listJobsForWorkflowRun:'jobs', listWorkflowRuns:'recent'}},
  issues: {{createComment: async options => writes.push({{route:'comment',options}})}},

  pulls: {{list:'pulls', get: async options => {{
    calls.push({{route:'pr', options}});
    return {{data:next('pr-' + options.pull_number, f.prs[String(options.pull_number)])}};
  }}}},
  repos: {{get: async options => {{
    calls.push({{route:'repository',options}});
    if (f.repositoryError) throw new Error('Repository unavailable');
    return {{data:{{full_name:'owner/repo',default_branch:f.defaultBranch || f.branch}}}};
  }}, getCombinedStatusForRef: async options => {{
    calls.push({{route:'diagnostic-read', options}});
    return {{data:{{statuses:f.diagnosticsByHead?.[options.ref] || f.diagnosticStatuses || []}}}};
  }},
  listCommitStatusesForRef:'statuses', createCommitStatus: async options => {{
    if (options.context === 'merge-queue-admission') {{
      diagnostics.push(options);
      if (f.diagnosticWriteError) throw new Error('Diagnostic write failed');
      return {{data:{{...options,id:901}}}};
    }}
    writes.push({{route:'status', options}});
    if (f.statusWriteError) throw new Error('Status write failed');
    const data = {{...options, id: 900, creator:{{type:'Bot',login:'github-actions[bot]'}}, created_at: '2026-11-13T13:00:00Z'}};
    if (options.context === 'queue-admission-retry') retryStatus = data;
    return {{data}};
  }}}},
}}, paginate: async (route, options) => {{
  calls.push({{route,options}});
  if (route === 'runs' && options.head_sha === f.candidateSha) return f.failedRuns;
  if (route === 'jobs') return f.failedJobs[options.run_id];
  if (route === 'recent') return (f.recent || []).filter(run =>
    options.status === run.status || options.status === run.conclusion);
  if (route === 'runs' && options.event !== 'pull_request') return [];
  if (route === 'runs') return next('runs',f.runs);
  if (route === 'statuses') {{
    const statuses = next('statuses',f.statuses);
    return retryStatus ? [retryStatus, ...statuses] : statuses;
  }}
  if (route === 'pulls') return f.listed;
  if (route.includes('/rules/branches/')) return next('rules',f.rules);
  throw new Error('Unexpected paginate route');
}}, graphql: async (query, options) => {{
  if (query.includes('enqueuePullRequest')) {{
    writes.push({{route:'enqueue',options,query}});
    if (f.enqueueError) {{
      const error = new Error('Enqueue rejected');
      if (Array.isArray(f.enqueueError)) error.errors = f.enqueueError;
      throw error;
    }}
    if ('enqueueResponse' in f) return f.enqueueResponse;
    enqueued = Number(options.id.split('_')[1]);
    return {{enqueuePullRequest:{{mergeQueueEntry:{{id:f.entryId || 'ENTRY_7',headCommit:f.enqueuedHead ? {{oid:f.enqueuedHead}} : null,enqueuedAt:f.enqueuedAt || '2026-11-13T13:00:00Z'}}}}}};
  }}
  if (query.includes('dequeuePullRequest')) {{
    writes.push({{route:'dequeue',options,query}}); enqueued = false; compensatingRemoval = true; return {{}};
  }}
  if (query.includes('query AdmissionReviewPolicy')) {{
    if (query.includes('branchProtectionRule')) throw new Error('Resource not accessible by integration');
    if (!query.includes('refUpdateRule')) throw new Error('Missing viewer-readable branch policy');
    calls.push({{route:'review-policy',options,query}});
    if (f.reviewPolicies) return next('review-policy',f.reviewPolicies);
    return {{repository:{{nameWithOwner:'owner/repo',ref:{{name:f.branch,
      refUpdateRule:f.classicPolicy === null ? null : {{requiresConversationResolution:f.classicPolicy !== false}}}}}}}};
  }}
  if (query.includes('query AdmissionConversations')) {{
    calls.push({{route:'conversations',options,query}});
    if (f.conversations) return next('conversations',f.conversations);
    const pr = f.prs[String(options.number)][0];
    return {{repository:{{nameWithOwner:'owner/repo',pullRequest:{{id:pr.node_id,headRefOid:pr.head.sha,
      reviewThreads:{{totalCount:0,nodes:[],pageInfo:{{hasNextPage:false,endCursor:null}}}}}}}}}};
  }}
  if (query.includes('query RetryRemoval')) {{
    calls.push({{route:'removal',options,query}});
    const result = structuredClone(next('removal', f.removals || []));
    if (compensatingRemoval && !f.staleCompensationEvent) {{
      result.repository.pullRequest.timelineItems.nodes = [{{
        __typename:'RemovedFromMergeQueueEvent',id:'COMPENSATING_REMOVAL',
        reason:f.compensationReason || 'manually_removed',
        actor:f.compensationActor || {{__typename:'Bot',login:'github-actions'}},
        createdAt:'2026-11-13T13:00:00Z',beforeCommit:{{oid:{json.dumps(CANDIDATE)}}}}}];
    }}
    return result;
  }}
  if (query.includes('query AdmissionDiscovery')) {{
    calls.push({{route:'discovery',query}});
    if (f.discoveryError) throw new Error('Discovery unavailable');
    return {{errors:f.discoveryErrors, repository:{{nameWithOwner:'owner/repo', ...f.discoveryCommits}}}};
  }}
  if (query.includes('query DispatchSnapshot')) {{
    calls.push({{route:'dispatch-snapshot',options,query}});
    return next('dispatch-snapshot', f.dispatchSnapshots);
  }}
  if (query.includes('query QueuePolicies')) {{
    calls.push({{route:'policies',options,query}});
    if (f.diagnosticQueryError && query.includes('merge-queue-admission')) throw Error('Cannot read status');
    if (f.policyResponse) return f.policyResponse;
    const repository = {{nameWithOwner:'owner/repo'}};
    for (const match of query.matchAll(/pr([0-9]+): pullRequest/g)) {{
      const number = match[1];
      const pr = next('pr-' + number, f.prs[number]);
      if (query.includes('merge-queue-admission')) repository['diagnostic' + number] =
        f.batchDiagnostics === true ? {{__typename:'Commit',oid:pr.head.sha,status:{{context:{{
          context:'merge-queue-admission',state:'SUCCESS',description:'Queued; awaiting merge-group checks.',
          targetUrl:'https://github.com/owner/repo/pull/' + number}}}}}} : f.batchDiagnostics?.[number];
      repository['pr' + number] = {{id:pr.node_id, number:pr.number,
        state:pr.state.toUpperCase(), isDraft:pr.draft, merged:pr.merged,
        headRefOid:pr.head.sha, baseRefName:pr.base.ref,
        baseRepository:{{nameWithOwner:pr.base.repo.full_name}},
        author:{{__typename:pr.user.type, login:pr.user.login}},
        labels:{{nodes:pr.labels,totalCount:pr.labels.length,pageInfo:{{hasNextPage:false}}}}}};
    }}
    return {{repository}};
  }}
  calls.push({{route:'queue',options}});
  const result = structuredClone(next('queues',f.queues));
  if (options.number && f.queueGraphQLErrors) {{
    if (f.graphqlPartial) return {{...result, errors:f.queueGraphQLErrors}};
    throw Object.assign(new Error('Queue GraphQL error'), {{errors:f.queueGraphQLErrors}});
  }}
  if (query.includes('reviewDecision') && options.number && f.reviewSnapshots) {{
    result.repository.review = next('reviewSnapshot', f.reviewSnapshots);
  }}
  if (enqueued && !f.queueAdmissionMissing && result?.repository?.mergeQueue?.entries) {{
    const collection = result.repository.mergeQueue.entries;
    if (!collection.nodes.some(e => e.pullRequest.number === enqueued)) {{
      collection.nodes.push({{id:'ENTRY_' + enqueued,position:collection.nodes.length+1,headCommit:null,baseCommit:null,
        pullRequest:{{number:enqueued,headRefOid:{json.dumps(HEAD)},baseRefName:f.branch}}}});
      collection.totalCount = collection.nodes.length;
    }}
  }}
  return result;
}}}};
const conflictCheck = async ({{pr, entries, base, statuses, cache}}) => {{
  calls.push({{route:'dependency-check',number:pr.number,entries,base,
    status:statuses[0]?.context,cache:cache instanceof Map}});
  return (f.conflicted || []).includes(pr.number);
}};
const args = {{github, conflictCheck, context:{{repo:{{owner:'owner',repo:'repo'}},runId:42,eventName:f.eventName,payload:f.payload,ref:f.ref}},
  queueOnly:f.queueOnly || false, root:{json.dumps(str(root))}, number:f.number, branch:f.branch,
  group:{{baseRef:f.branch,branch:'gh-readonly-queue/' + f.branch + '/pr-7-test',head:f.candidate || {json.dumps(CANDIDATE)}}},
  core:{{info:()=>{{}},warning:()=>{{}}}}, now:()=>Date.parse(f.now || '2026-11-13T13:00:00Z')}};
(async () => {{
  try {{
    let result;
    if (f.method === 'readQueue') result = await gate.readQueue(github,args.context,f.branch);
    else if (f.method === 'policyReason') result = gate.policyReason(f.prs['7'][0],'owner/repo',f.branch);
    else result = await gate[f.method](args);
    console.log(JSON.stringify({{result,writes,calls,diagnostics}}));
  }} catch(error) {{console.log(JSON.stringify({{error:error.message,writes,calls,diagnostics}}));}}
}})();
"""
        result = subprocess.run(
            ['node'], input=script, text=True, capture_output=True, check=True
        )
        return json.loads(result.stdout)


def dispatch_snapshot(branch='master', entries=None, prs=None, **overrides):
    entries = [entry(branch=branch)] if entries is None else entries
    prs = {7: pr(branch=branch)} if prs is None else prs
    response = queue(entries)
    repo = response['repository']
    repo.update(
        {
            'defaultBranchRef': {'name': branch},
            'candidateRef': {
                'target': {'__typename': 'Commit', 'oid': CANDIDATE}
            },
            'baseRef': {'target': {'__typename': 'Commit', 'oid': BASE}},
            **overrides,
        }
    )
    for member in entries:
        p = prs[member['pullRequest']['number']]
        member['pullRequest'] = {
            'id': p['node_id'],
            'number': p['number'],
            'state': p['state'].upper(),
            'isDraft': p['draft'],
            'merged': p['merged'],
            'headRefOid': p['head']['sha'],
            'baseRefName': p['base']['ref'],
            'baseRepository': {'nameWithOwner': p['base']['repo']['full_name']},
            'author': {
                '__typename': p['user']['type'],
                'login': p['user']['login'],
            },
            'labels': {
                'nodes': p['labels'],
                'totalCount': len(p['labels']),
                'pageInfo': {'hasNextPage': False},
            },
        }
    return response


class RecoveryIntegrationTest(unittest.TestCase):
    def test_failed_aggregate_uses_production_recovery_callback(self) -> None:
        result = run_case(
            mockGateRecovery=True,
            statuses=[[{'context': 'ci-passed', 'state': 'failure'}]],
        )
        self.assertNotIn('error', result)
        self.assertEqual([w['route'] for w in result['writes']], ['gate-rerun'])
        self.assertEqual(
            len([c for c in result['calls'] if c['route'] == 'gate-recovery']),
            1,
        )

    def test_recovery_rechecks_hold_head_success_and_queue_enforcement(
        self,
    ) -> None:
        failure = [{'context': 'ci-passed', 'state': 'failure'}]
        for changes in (
            {'prs': {'7': [pr(), pr(labels=[{'name': 'do-not-merge/hold'}])]}},
            {'prs': {'7': [pr(), pr(head={'sha': OTHER})]}},
            {
                'statuses': [
                    failure,
                    [{'context': 'ci-passed', 'state': 'success'}],
                ]
            },
            {'rules': [[{'type': 'merge_queue'}], []]},
        ):
            with self.subTest(changes=changes):
                options = {
                    'mockGateRecovery': True,
                    'statuses': [failure],
                    **changes,
                }
                result = run_case(**options)
                if 'rules' in changes:
                    self.assertIn(
                        'enforced merge_queue rule', result.get('error', '')
                    )
                else:
                    self.assertNotIn('error', result)
                self.assertEqual(result['writes'], [])

    def test_successful_aggregate_does_not_run_gate_recovery(self) -> None:
        result = run_case(mockGateRecovery=True)
        self.assertFalse(
            any(c['route'] == 'gate-recovery' for c in result['calls'])
        )


class QueueAdmissionTest(unittest.TestCase):
    def test_release_admission_matches_dependabot_exception_and_respects_holds(
        self,
    ):
        branch = 'release-2.18'
        result = run_case(branch=branch)
        self.assertNotIn('error', result)
        self.assertTrue(
            any(w['route'] == 'enqueue' for w in result['writes']), result
        )
        bot = pr(
            branch=branch,
            labels=[],
            user={'login': 'dependabot[bot]', 'type': 'Bot'},
        )
        result = run_case(branch=branch, prs={'7': [bot]})
        self.assertTrue(
            any(w['route'] == 'enqueue' for w in result['writes']), result
        )
        for changes in [
            {'labels': [{'name': 'do-not-merge/hold'}]},
            {'user': {'login': 'another-bot', 'type': 'Bot'}},
            {'user': {'login': 'dependabot[bot]', 'type': 'User'}},
        ]:
            result = run_case(branch=branch, prs={'7': [{**bot, **changes}]})
            self.assertEqual(result['writes'], [], result)

    def test_explicit_release_snapshot_survives_default_rename(self):
        snapshot = dispatch_snapshot('release-2.18')
        snapshot['repository']['defaultBranchRef'] = {'name': 'main'}
        result = run_case(
            'inspectDispatchSnapshot',
            branch='release-2.18',
            enabled=['~DEFAULT_BRANCH', 'release-2.18'],
            dispatchSnapshots=[snapshot],
        )
        self.assertNotIn('error', result)
        self.assertIsNotNone(result['result'])
        result = run_case(
            'inspectDispatchSnapshot',
            branch='release-2.18',
            enabled=['~DEFAULT_BRANCH'],
            dispatchSnapshots=[snapshot],
        )
        self.assertIsNone(result['result'])
        self.assertEqual(result['calls'], [])

    def test_healthy_queue_sweep_reads_members_once(self):
        for branch in ['master', 'main']:
            with self.subTest(branch=branch):
                members = [
                    entry(n, branch=branch, position=i + 1)
                    for i, n in enumerate(range(7, 14))
                ]
                result = run_case(
                    'sweep',
                    branch=branch,
                    enabled=['~DEFAULT_BRANCH'],
                    queueOnly=True,
                    queues=[queue(members)],
                    prs={str(n): [pr(n, branch=branch)] for n in range(7, 14)},
                )
                self.assertNotIn('error', result)
                self.assertEqual(result['writes'], [])
                routes = [call['route'] for call in result['calls']]
                self.assertEqual(routes.count('queue'), 1, result)
                self.assertEqual(routes.count('policies'), 1, result)
                self.assertEqual(routes.count('pr'), 0, result)
                self.assertEqual(routes.count('repository'), 1, result)

    def test_healthy_queue_skips_each_already_current_diagnostic(self):
        numbers = range(7, 14)
        result = run_case(
            'sweep',
            queueOnly=True,
            queues=[
                queue([entry(n, position=i + 1) for i, n in enumerate(numbers)])
            ],
            prs={str(n): [pr(n)] for n in numbers},
            batchDiagnostics=True,
        )
        self.assertNotIn('error', result)
        reads = [
            call for call in result['calls'] if call['route'] == 'policies'
        ]
        self.assertEqual(len(reads), 1)
        self.assertIn('merge-queue-admission', reads[0]['query'])
        self.assertNotIn(
            'diagnostic-read', [c['route'] for c in result['calls']]
        )
        self.assertEqual(result['diagnostics'], [])
        self.assertEqual(result['writes'], [])

    def test_changed_or_incomplete_queued_diagnostics_use_live_exact_head(self):
        current = {
            'context': 'merge-queue-admission',
            'state': 'SUCCESS',
            'description': 'Queued; awaiting merge-group checks.',
            'targetUrl': 'https://github.com/owner/repo/pull/7',
        }
        commit = {
            '__typename': 'Commit',
            'oid': HEAD,
            'status': {'context': current},
        }
        for hint in (
            None,
            {},
            dict(commit, oid=OTHER),
            dict(commit, __typename='Tree'),
            dict(commit, status=None),
            dict(commit, status={'context': None}),
            *(
                dict(commit, status={'context': dict(current, **change)})
                for change in (
                    {'context': 'ci-passed'},
                    {'state': 'PENDING'},
                    {'description': 'Blocked'},
                    {'targetUrl': 'https://github.com/owner/repo/pull/8'},
                )
            ),
        ):
            with self.subTest(hint=hint):
                result = run_case(
                    'sweep',
                    queueOnly=True,
                    queues=[queue([entry()])],
                    batchDiagnostics={'7': hint},
                    diagnosticStatuses=[
                        {
                            'context': current['context'],
                            'state': 'success',
                            'description': current['description'],
                            'target_url': current['targetUrl'],
                        }
                    ],
                )
                self.assertNotIn('error', result)
                self.assertEqual(
                    [
                        c['options']['ref']
                        for c in result['calls']
                        if c['route'] == 'diagnostic-read'
                    ],
                    [HEAD],
                )
                self.assertEqual(result['diagnostics'], [])

    def test_changed_pr_head_cannot_take_healthy_queued_status_shortcut(self):
        result = run_case(
            'sweep',
            queueOnly=True,
            queues=[queue([entry()])],
            prs={'7': [pr(head={'sha': OTHER})]},
            batchDiagnostics=True,
        )
        self.assertNotIn('error', result)
        self.assertEqual(
            [w['route'] for w in result['writes']], ['status', 'dequeue']
        )
        self.assertEqual(
            [(d['sha'], d['state']) for d in result['diagnostics']],
            [(OTHER, 'pending')],
        )

    def test_optional_diagnostic_query_cannot_invalidate_a_healthy_queue(self):
        result = run_case(
            'sweep', queues=[queue([entry()])], diagnosticQueryError=True
        )
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'], [])
        self.assertEqual(
            [d['state'] for d in result['diagnostics']], ['success']
        )
        queries = [
            c['query'] for c in result['calls'] if c['route'] == 'policies'
        ]
        self.assertEqual(
            ['merge-queue-admission' in q for q in queries], [True, False]
        )
        admission = run_case('inspectQueue', queues=[queue([entry()])])
        self.assertFalse(
            any(
                'merge-queue-admission' in c['query']
                for c in admission['calls']
                if c['route'] == 'policies'
            )
        )

    def test_sweep_rechecks_invalid_member_before_dequeue(self):
        result = run_case(
            'sweep',
            queueOnly=True,
            queues=[queue([entry()])],
            prs={'7': [pr(labels=[]), pr()]},
        )
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'], [])
        self.assertEqual([c['route'] for c in result['calls']].count('pr'), 1)

    def test_sweep_incomplete_batched_policy_revokes_candidates(self):
        result = run_case(
            'sweep',
            queueOnly=True,
            queues=[queue([entry()])],
            policyResponse={'repository': {}},
        )
        self.assertIn('Incomplete queue policy', result['error'])
        self.assertEqual([w['route'] for w in result['writes']], ['status'])
        self.assertEqual(result['writes'][0]['options']['state'], 'failure')

    def test_dispatch_snapshot_matches_existing_policy_with_two_requests(self):
        for branch in ['master', 'main']:
            with self.subTest(branch=branch):
                result = run_case(
                    'inspectDispatchSnapshot',
                    branch=branch,
                    enabled=['~DEFAULT_BRANCH'],
                    dispatchSnapshots=[dispatch_snapshot(branch)],
                )
                old = run_case(
                    'inspectQueue',
                    branch=branch,
                    queues=[queue([entry(branch=branch)])],
                )
                self.assertNotIn('error', result)
                self.assertEqual(
                    result['result'],
                    {
                        'head': CANDIDATE,
                        'base': BASE,
                        'policy': old['result'],
                        'speculative': False,
                    },
                )
                self.assertEqual(len(result['calls']), 2, result)
                self.assertEqual(
                    result['calls'][0]['route'], 'dispatch-snapshot'
                )
                self.assertIn('/rules/branches/', result['calls'][1]['route'])

    def test_dispatch_snapshot_default_rename_and_disabled_policy_fail_closed(
        self,
    ):
        result = run_case(
            'inspectDispatchSnapshot',
            enabled=['~DEFAULT_BRANCH'],
            dispatchSnapshots=[
                dispatch_snapshot(defaultBranchRef={'name': 'main'})
            ],
        )
        self.assertIsNone(result['result'])
        self.assertEqual(len(result['calls']), 1)
        disabled = run_case('inspectDispatchSnapshot', enabled=[])
        self.assertIsNone(disabled['result'])
        self.assertEqual(disabled['calls'], [])
        for name in ['', 'release-2.18']:
            bad = run_case(
                'inspectDispatchSnapshot',
                enabled=['~DEFAULT_BRANCH'],
                dispatchSnapshots=[
                    dispatch_snapshot(defaultBranchRef={'name': name})
                ],
            )
            self.assertIn('Cannot resolve', bad['error'])

    def test_dispatch_snapshot_rejects_incomplete_data_and_holds(self):
        fixtures = []
        for key in ['candidateRef', 'baseRef']:
            fixtures.extend(
                [
                    dispatch_snapshot(**{key: None}),
                    dispatch_snapshot(
                        **{key: {'target': {'__typename': 'Tag', 'oid': BASE}}}
                    ),
                ]
            )
        missing = dispatch_snapshot()
        missing['repository']['mergeQueue']['entries']['pageInfo'][
            'hasNextPage'
        ] = True
        fixtures.append(missing)
        missing = dispatch_snapshot()
        missing['repository']['mergeQueue']['entries']['nodes'][0][
            'pullRequest'
        ]['labels']['pageInfo']['hasNextPage'] = True
        fixtures.append(missing)
        fixtures.append(dispatch_snapshot(prs={7: pr(labels=[])}))
        missing = dispatch_snapshot()
        missing['errors'] = [{'message': 'partial response'}]
        fixtures.append(missing)
        for fixture in fixtures:
            with self.subTest(fixture=fixture):
                result = run_case(
                    'inspectDispatchSnapshot', dispatchSnapshots=[fixture]
                )
                self.assertIn('error', result)
                self.assertEqual(result['writes'], [])
        result = run_case(
            'inspectDispatchSnapshot',
            dispatchSnapshots=[dispatch_snapshot()],
            rules=[[]],
        )
        self.assertIn('enforced merge_queue rule', result['error'])

    def test_dispatch_snapshot_member_head_change_changes_fingerprint(self):
        before = run_case(
            'inspectDispatchSnapshot', dispatchSnapshots=[dispatch_snapshot()]
        )
        after = run_case(
            'inspectDispatchSnapshot',
            dispatchSnapshots=[
                dispatch_snapshot(prs={7: pr(head={'sha': OTHER})})
            ],
        )
        self.assertNotIn('error', after)
        self.assertNotEqual(
            before['result']['policy'], after['result']['policy']
        )

    def test_dispatch_snapshot_reports_changed_refs_for_caller_comparison(self):
        for key, returned in [('candidateRef', 'head'), ('baseRef', 'base')]:
            result = run_case(
                'inspectDispatchSnapshot',
                dispatchSnapshots=[
                    dispatch_snapshot(
                        **{
                            key: {
                                'target': {'__typename': 'Commit', 'oid': OTHER}
                            }
                        }
                    )
                ],
            )
            self.assertNotIn('error', result)
            self.assertEqual(result['result'][returned], OTHER)

    def test_disabled_policy_does_not_read_or_write_github(self):
        for method in ['sweep', 'reconcilePR', 'inspectQueue']:
            result = run_case(method, enabled=[])
            self.assertEqual(result['writes'], [], result)
            self.assertEqual(result['calls'], [], result)

    def test_sweep_reads_discovery_policy_once_for_waiting_prs(self):
        for branch in ['main', 'release-2.18']:
            with self.subTest(branch=branch):
                result = run_case(
                    'sweep',
                    branch=branch,
                    defaultBranch='main',
                    enabled=['~DEFAULT_BRANCH']
                    if branch == 'main'
                    else [branch],
                    listed=[{'number': 7}, {'number': 8}],
                    prs={
                        '7': [pr(branch=branch, labels=[])],
                        '8': [pr(8, branch=branch, labels=[])],
                    },
                )
                self.assertNotIn('error', result)
                routes = [call['route'] for call in result['calls']]
                self.assertEqual(
                    routes.count('repository'), int(branch == 'main')
                )
                self.assertEqual(
                    sum('/rules/branches/' in r for r in routes), 1
                )
                self.assertEqual(result['writes'], [])

    def test_sweep_rechecks_policy_before_enqueue(self):
        result = run_case(
            'sweep',
            enabled=['~DEFAULT_BRANCH'],
            rules=[[{'type': 'merge_queue'}], [{'type': 'merge_queue'}], []],
        )
        self.assertIn('enforced merge_queue rule', result['error'])
        self.assertEqual(result['writes'], [])
        self.assertEqual(
            sum(c['route'] == 'repository' for c in result['calls']), 2
        )

    def test_default_selector_sweep_enqueues_only_resolved_branch(self):
        for branch in ['master', 'main']:
            with self.subTest(branch=branch):
                result = run_case(
                    'sweep', branch=branch, enabled=['~DEFAULT_BRANCH']
                )
                self.assertNotIn('error', result)
                self.assertEqual(
                    [w['route'] for w in result['writes']],
                    ['enqueue', 'status'],
                )
                queue_reads = [
                    c for c in result['calls'] if c['route'] == 'queue'
                ]
                self.assertTrue(queue_reads)
                self.assertTrue(
                    all(c['options']['branch'] == branch for c in queue_reads)
                )
                reads = [
                    c
                    for c in result['calls']
                    if '/rules/branches/' in c['route']
                ]
                self.assertTrue(
                    all(c['options']['branch'] == branch for c in reads)
                )

    def test_default_selector_sweep_fails_before_mutation_when_metadata_unavailable(
        self,
    ):
        result = run_case(
            'sweep', enabled=['~DEFAULT_BRANCH'], repositoryError=True
        )
        self.assertIn('Repository unavailable', result['error'])
        self.assertEqual(result['writes'], [])
        self.assertEqual([c['route'] for c in result['calls']], ['repository'])

    def test_approved_pr_enqueues_exact_head_for_either_branch(self):
        for branch in ['master', 'main']:
            with self.subTest(branch=branch):
                result = run_case(branch=branch)
                self.assertNotIn('error', result)
                self.assertEqual(
                    [write['route'] for write in result['writes']],
                    ['enqueue', 'status'],
                )
                enqueue = result['writes'][0]
                self.assertEqual(
                    enqueue['options'], {'id': 'PR_7', 'head': HEAD}
                )
                self.assertIn('expectedHeadOid:$head', enqueue['query'])
                self.assertIn('jump:false', enqueue['query'])

    def test_approval_and_all_hold_labels_are_enforced(self):
        for labels in [
            [],
            ['approved'],
            ['lgtm'],
            *[
                ['approved', 'lgtm', hold]
                for hold in [
                    'do-not-merge',
                    'do-not-merge/hold',
                    'do-not-merge/custom',
                    'needs-ok-to-test',
                    'needs-rebase',
                ]
            ],
        ]:
            with self.subTest(labels=labels):
                result = run_case(
                    prs={
                        '7': [pr(labels=[{'name': label} for label in labels])]
                    }
                )
                self.assertEqual(result['writes'], [])

    def test_only_dependabot_bot_has_review_exception_and_holds_still_apply(
        self,
    ):
        for user, expected in [
            ({'login': 'dependabot[bot]', 'type': 'Bot'}, True),
            ({'login': 'dependabot[bot]', 'type': 'User'}, False),
            ({'login': 'other-bot', 'type': 'Bot'}, False),
        ]:
            result = run_case(prs={'7': [pr(labels=[], user=user)]})
            self.assertEqual(bool(result['writes']), expected)
        result = run_case(
            prs={
                '7': [
                    pr(
                        labels=[{'name': 'do-not-merge/hold'}],
                        user={'login': 'dependabot[bot]', 'type': 'Bot'},
                    )
                ]
            }
        )
        self.assertEqual(result['writes'], [])

    def test_missing_enforcement_and_api_errors_never_enqueue(self):
        for options in [
            {'rules': [[]]},
            {'rules': [None]},
            {'queues': [None]},
            {'statuses': [None]},
            {'prs': {'7': [None]}},
            {'enqueueError': True},
        ]:
            with self.subTest(options=options):
                result = run_case(**options)
                self.assertIn('error', result)
                self.assertFalse(
                    any(
                        write['route'] == 'status'
                        and write['options']['state'] == 'success'
                        for write in result['writes']
                    )
                )
                if not options.get('enqueueError'):
                    self.assertFalse(
                        any(
                            write['route'] == 'enqueue'
                            for write in result['writes']
                        )
                    )

    def test_current_queue_policy_stamp_is_required_on_head(self):
        for statuses in [
            [],
            [{'id': 10, 'context': 'ci-passed', 'state': 'pending'}],
            [
                {
                    'id': 10,
                    'context': 'ci-passed',
                    'state': 'success',
                    'target_url': attempts_url([admitted_run()]),
                    'description': 'Expected CI and all checks passed',
                }
            ],
            [
                {'id': 10, 'context': 'ci-passed', 'state': 'failure'},
                {
                    'id': 10,
                    'context': 'ci-passed',
                    'state': 'success',
                    'target_url': attempts_url([admitted_run()]),
                    'description': 'Queue admission master CI passed; base policy '
                    + 'f' * 64
                    + '.',
                },
            ],
        ]:
            with self.subTest(statuses=statuses):
                result = run_case(statuses=[statuses])
                self.assertEqual(result['writes'], [])

    def test_same_head_retarget_cannot_reuse_other_branch_admission(self):
        for branch, previous in [('master', 'main'), ('main', 'master')]:
            with self.subTest(branch=branch):
                result = run_case(
                    branch=branch,
                    statuses=[
                        [
                            {
                                'id': 10,
                                'context': 'ci-passed',
                                'state': 'success',
                                'target_url': attempts_url([admitted_run()]),
                                'description': f'Queue admission {previous} CI passed; base policy '
                                + 'f' * 64
                                + '.',
                            }
                        ]
                    ],
                )
                self.assertEqual(result['writes'], [], result)

    def test_queue_admission_rechecks_probe_input_before_enqueue(self) -> None:
        queued = queue([entry(8)])
        for first, current in [
            (queue(), queued),
            (queued, queue()),
            (queued, queue([entry(8)], base=OTHER)),
            (queued, queue([entry(8, headCommit={'oid': OTHER})])),
            (queued, queue([entry(9)])),
        ]:
            with self.subTest(first=first, current=current):
                result = run_case(queues=[first, current])
                self.assertNotIn('error', result, result)
                self.assertEqual(result['writes'], [], result)
        result = run_case(
            prs={'7': [pr(), pr(head={'sha': OTHER})]}, queues=[queued]
        )
        self.assertNotIn('error', result, result)
        self.assertEqual(result['writes'], [], result)

    def test_sweep_checks_new_unbuilt_entry_and_admits_independent_pr(
        self,
    ) -> None:
        newly_admitted = entry(7, headCommit=None, baseCommit=None)
        queued = queue([newly_admitted])
        result = run_case(
            'sweep',
            listed=[{'number': n} for n in [7, 8, 9]],
            prs={str(n): [pr(n)] for n in [7, 8, 9]},
            queues=[queue(), queue(), queue(), queue(), queued],
            conflicted=[8],
        )
        self.assertNotIn('error', result, result)
        self.assertEqual(
            [
                w['options']['id']
                for w in result['writes']
                if w['route'] == 'enqueue'
            ],
            ['PR_7', 'PR_9'],
        )
        checks = [
            c for c in result['calls'] if c['route'] == 'dependency-check'
        ]
        self.assertEqual([c['number'] for c in checks], [8, 9])
        self.assertTrue(all(c['entries'] == [newly_admitted] for c in checks))
        self.assertTrue(all(c['cache'] for c in checks))

    def test_post_enqueue_predecessor_race_is_compensated_without_consumption(
        self,
    ) -> None:
        result = run_case(queues=[queue(), queue(), queue([entry(8)])])
        self.assertNotIn('error', result, result)
        self.assertEqual(
            [w['route'] for w in result['writes']], ['enqueue', 'dequeue']
        )

    def test_post_enqueue_candidate_refresh_preserves_same_predecessor_heads(
        self,
    ) -> None:
        before = queue([entry(8)])
        rebuilt = entry(8, headCommit={'oid': OTHER})
        result = run_case(queues=[before, before, queue([rebuilt])])
        self.assertNotIn('error', result, result)
        self.assertEqual(
            [w['route'] for w in result['writes']], ['enqueue', 'status']
        )
        rebuilt['pullRequest']['headRefOid'] = OTHER
        changed = run_case(queues=[before, before, queue([rebuilt])])
        self.assertNotIn('error', changed, changed)
        self.assertEqual(
            [w['route'] for w in changed['writes']], ['enqueue', 'dequeue']
        )

    def test_post_enqueue_append_does_not_change_predecessors(self) -> None:
        result = run_case(
            queues=[queue(), queue(), queue([entry(), entry(8, position=2)])]
        )
        self.assertNotIn('error', result, result)
        self.assertEqual(
            [w['route'] for w in result['writes']], ['enqueue', 'status']
        )

    def test_pre_enqueue_head_or_label_changes_do_not_enqueue(self):
        for changed in [pr(head={'sha': OTHER}), pr(labels=[]), pr(draft=True)]:
            result = run_case(prs={'7': [pr(), changed]})
            self.assertEqual(result['writes'], [], result)

    def test_post_enqueue_changes_invalidate_candidates_and_dequeue(self):
        for changed in [
            pr(head={'sha': OTHER}),
            pr(labels=[]),
            pr(branch='main'),
            pr(state='closed'),
        ]:
            result = run_case(
                prs={'7': [pr(), pr(), changed]},
                queues=[queue(), queue(), queue([entry()])],
            )
            self.assertNotIn('error', result)
            self.assertEqual(
                [write['route'] for write in result['writes']],
                ['enqueue', 'status', 'dequeue'],
            )
            self.assertEqual(result['writes'][1]['options']['sha'], CANDIDATE)
            self.assertEqual(result['writes'][1]['options']['state'], 'failure')
            self.assertEqual(
                result['diagnostics'][-1]['description'],
                'PR eligibility changed; awaiting fresh admission.',
            )

    def test_post_enqueue_api_or_enforcement_failure_removes_admission(self):
        for options in [
            {'prs': {'7': [pr(), pr(), None]}},
            {
                'rules': [
                    [{'type': 'merge_queue'}],
                    [{'type': 'merge_queue'}],
                    [{'type': 'merge_queue'}],
                    [],
                ]
            },
            {
                'statuses': [
                    [
                        {
                            'id': 10,
                            'context': 'ci-passed',
                            'state': 'success',
                            'target_url': attempts_url([admitted_run()]),
                            'description': 'Queue admission master CI passed; base policy '
                            + 'f' * 64
                            + '.',
                        }
                    ],
                    [
                        {
                            'id': 10,
                            'context': 'ci-passed',
                            'state': 'success',
                            'target_url': attempts_url([admitted_run()]),
                            'description': 'Queue admission master CI passed; base policy '
                            + 'f' * 64
                            + '.',
                        }
                    ],
                    None,
                ]
            },
        ]:
            with self.subTest(options=options):
                result = run_case(
                    queues=[queue(), queue(), queue([entry()])], **options
                )
                self.assertIn('error', result)
                self.assertTrue(
                    any(
                        write['route'] == 'dequeue'
                        for write in result['writes']
                    ),
                    result,
                )
                self.assertTrue(
                    any(
                        write['route'] == 'status'
                        and write['options']['sha'] == CANDIDATE
                        for write in result['writes']
                    ),
                    result,
                )

    def test_admission_consumes_current_ci_evidence_without_another_token(self):
        result = run_case()
        self.assertNotIn('error', result)
        receipt = result['writes'][-1]['options']
        self.assertEqual(receipt['sha'], HEAD)
        self.assertEqual(receipt['context'], 'queue-admission-attempt')
        self.assertRegex(
            receipt['description'],
            r'^Admission master; CI attempts [a-f0-9]{64}\.$',
        )
        passed = {
            'id': 10,
            'context': 'ci-passed',
            'state': 'success',
            'target_url': attempts_url([admitted_run()]),
            'description': 'Queue admission master CI passed; base policy '
            + 'f' * 64
            + '.',
        }
        # GitHub removed a failed candidate: a sweep must not create an endless
        # stream of new queue SHAs using the same original green PR evidence.
        consumed = run_case(statuses=[[receipt, passed]])
        self.assertEqual(consumed['writes'], [], consumed)
        restamped = run_case(statuses=[[dict(passed, id=11), receipt]])
        self.assertEqual(restamped['writes'], [], restamped)
        run = {
            'id': 100,
            'run_attempt': 1,
            'status': 'completed',
            'conclusion': 'success',
            'event': 'pull_request',
            'head_sha': HEAD,
            'created_at': '2026-11-13T12:00:00Z',
            'run_started_at': '2026-11-13T12:00:00Z',
        }
        for changed_run in [dict(run, run_attempt=2), dict(run, id=101)]:
            rerun = run_case(
                statuses=[
                    [
                        dict(
                            passed,
                            id=11,
                            target_url=attempts_url([changed_run]),
                        ),
                        receipt,
                    ]
                ],
                runs=[[changed_run]],
            )
            self.assertNotIn('error', rerun)
            self.assertEqual(rerun['writes'][0]['route'], 'enqueue', rerun)
            self.assertNotEqual(
                rerun['writes'][-1]['options']['description'],
                receipt['description'],
            )
        changed = run_case(runs=[[run], [dict(run, run_attempt=2)]])
        self.assertEqual(changed['writes'], [], changed)
        changed_after = run_case(
            runs=[[run], [run], [dict(run, run_attempt=2)]],
            queues=[queue(), queue(), queue([entry()])],
        )
        self.assertEqual(
            [w['route'] for w in changed_after['writes']],
            ['enqueue', 'status', 'dequeue'],
            changed_after,
        )
        for invalid in [
            dict(run, run_attempt=0),
            dict(run, head_sha='b' * 40),
            dict(run, event='workflow_dispatch'),
            dict(run, created_at=None),
        ]:
            result = run_case(runs=[[invalid]])
            self.assertIn('error', result)
            self.assertEqual(result['writes'], [])

    def test_stale_green_does_not_admit_changed_workflow_attempts(self):
        for run in [
            admitted_run(run_attempt=2, status='in_progress', conclusion=None),
            admitted_run(run_attempt=2, conclusion='failure'),
            admitted_run(run_attempt=2),
            admitted_run(id=101),
        ]:
            with self.subTest(run=run):
                result = run_case(runs=[[run]])
                self.assertNotIn('error', result)
                self.assertEqual(result['writes'], [], result)

    def test_admission_rejects_unbound_success(self):
        for url in [
            '',
            'https://github.com/owner/repo/actions/runs/42',
            attempts_url([admitted_run()]).replace('owner/repo', 'other/repo'),
        ]:
            result = run_case(
                statuses=[
                    [
                        {
                            'id': 10,
                            'context': 'ci-passed',
                            'state': 'success',
                            'description': 'Queue admission master CI passed; base policy '
                            + 'f' * 64
                            + '.',
                            'target_url': url,
                        }
                    ]
                ]
            )
            self.assertEqual(result['writes'], [], result)

    def test_dequeue_uses_required_id_input_with_pr_node_id(self):
        for branch in ['master', 'main']:
            with self.subTest(branch=branch):
                result = run_case(
                    branch=branch,
                    prs={'7': [pr(branch=branch, labels=[])]},
                    queues=[queue([entry(branch=branch)])],
                )
                self.assertNotIn('error', result)
                dequeues = [
                    write
                    for write in result['writes']
                    if write['route'] == 'dequeue'
                ]
                self.assertEqual(len(dequeues), 1, result)
                self.assertEqual(dequeues[0]['options'], {'id': 'PR_7'})
                # DequeuePullRequestInput requires id, unlike enqueue's
                # pullRequestId. The live API rejects the latter on dequeue.
                self.assertRegex(
                    dequeues[0]['query'],
                    r'dequeuePullRequest\s*\(\s*input\s*:\s*'
                    r'\{\s*id\s*:\s*\$id\s*\}',
                )

    def test_queued_pr_revocation_covers_labels_head_retarget_and_closed(self):
        for changed in [
            pr(labels=[]),
            pr(head={'sha': OTHER}),
            pr(branch='main'),
            pr(state='closed'),
            pr(draft=True),
        ]:
            result = run_case(prs={'7': [changed]}, queues=[queue([entry()])])
            self.assertEqual(
                [write['route'] for write in result['writes']],
                ['status', 'dequeue'],
                result,
            )
        result = run_case(prs={'7': [None]}, queues=[queue([entry()])])
        self.assertIn('error', result)
        self.assertEqual(result['writes'][0]['options']['state'], 'failure')

    def test_rejected_enqueue_with_confirmed_absence_preserves_other_candidates(
        self,
    ):
        result = run_case(queues=[queue([entry(8)])], enqueueError=True)
        self.assertIn('Enqueue rejected', result['error'])
        self.assertEqual(
            [write['route'] for write in result['writes']], ['enqueue']
        )
        ambiguous = run_case(
            queues=[queue([entry(8)]), queue([entry(8)]), None],
            enqueueError=True,
        )
        self.assertIn('Enqueue rejected', ambiguous['error'])
        self.assertEqual(
            [write['route'] for write in ambiguous['writes']],
            ['enqueue', 'status', 'dequeue'],
        )

    def test_revocation_invalidates_only_affected_suffix(self):
        members = queue(
            [
                entry(6, headCommit={'oid': 'e' * 40}),
                entry(position=2),
                entry(8, position=3, headCommit={'oid': OTHER}),
            ]
        )
        for changed in [pr(labels=[]), pr(head={'sha': OTHER}), None]:
            with self.subTest(changed=changed):
                result = run_case(prs={'7': [changed]}, queues=[members])
                statuses = [
                    w['options']['sha']
                    for w in result['writes']
                    if w['route'] == 'status'
                ]
                self.assertEqual(statuses, [CANDIDATE, OTHER], result)
                if changed is not None:
                    self.assertEqual(
                        [
                            w['options']['id']
                            for w in result['writes']
                            if w['route'] == 'dequeue'
                        ],
                        ['PR_7'],
                    )

    def test_sweep_preserves_healthy_prefix_when_later_pr_loses_approval(self):
        result = run_case(
            'sweep',
            queueOnly=True,
            listed=[],
            queues=[
                queue(
                    [entry(), entry(8, position=2, headCommit={'oid': OTHER})]
                )
            ],
            prs={'7': [pr()], '8': [pr(8, labels=[])]},
        )
        self.assertNotIn('error', result)
        self.assertEqual(
            [
                w['options']['sha']
                for w in result['writes']
                if w['route'] == 'status'
            ],
            [OTHER],
        )
        self.assertEqual(
            [
                w['options']['id']
                for w in result['writes']
                if w['route'] == 'dequeue'
            ],
            ['PR_8'],
        )

    def test_post_enqueue_revocation_preserves_earlier_candidate(self):
        earlier = entry(8, headCommit={'oid': OTHER})
        result = run_case(
            queues=[
                queue([earlier]),
                queue([earlier]),
                queue([earlier, entry(position=2)]),
            ],
            prs={'7': [pr(), pr(), pr(labels=[])]},
        )
        self.assertNotIn('error', result)
        self.assertEqual(
            [
                w['options']['sha']
                for w in result['writes']
                if w['route'] == 'status'
            ],
            [CANDIDATE],
        )
        self.assertEqual(
            [
                w['options']['id']
                for w in result['writes']
                if w['route'] == 'dequeue'
            ],
            ['PR_7'],
        )

    def test_post_enqueue_confirmed_absence_preserves_other_candidates(self):
        earlier = entry(8, headCommit={'oid': OTHER})
        result = run_case(
            queues=[queue([earlier]), queue([earlier])],
            queueAdmissionMissing=True,
            prs={'7': [pr(), pr(), pr(labels=[])]},
        )
        self.assertNotIn('error', result)
        self.assertEqual(
            [w['route'] for w in result['writes']], ['enqueue', 'status']
        )
        self.assertEqual(
            result['writes'][1]['options']['context'], 'queue-admission-attempt'
        )

    def test_shared_candidate_checks_all_batched_members(self):
        members = [entry(), entry(8, position=2)]
        for method in ['inspectQueue', 'inspectDispatchSnapshot']:
            options = (
                {
                    'queues': [queue(members)],
                    'prs': {'7': [pr()], '8': [pr(8, labels=[])]},
                }
                if method == 'inspectQueue'
                else {
                    'dispatchSnapshots': [
                        dispatch_snapshot(
                            entries=copy.deepcopy(members),
                            prs={7: pr(), 8: pr(8, labels=[])},
                        )
                    ]
                }
            )
            result = run_case(method, **options)
            self.assertIn('error', result)
            self.assertIn('PR #8', result['error'])

    def test_candidate_does_not_read_later_policy(self):
        result = run_case(
            'inspectQueue',
            queues=[
                queue(
                    [entry(), entry(8, position=2, headCommit={'oid': OTHER})]
                )
            ],
            prs={'7': [pr()], '8': [None]},
        )
        self.assertNotIn('error', result)
        query = next(
            c['query'] for c in result['calls'] if c['route'] == 'policies'
        )
        self.assertNotIn('pr8:', query)

    def test_dispatch_candidate_ignores_ineligible_suffix(self):
        for changed in [pr(8, labels=[]), pr(8, state='closed')]:
            snap = dispatch_snapshot(
                entries=[
                    entry(),
                    entry(8, position=2, headCommit={'oid': OTHER}),
                ],
                prs={7: pr(), 8: changed},
            )
            result = run_case(
                'inspectDispatchSnapshot', dispatchSnapshots=[snap]
            )
            self.assertNotIn('error', result)
            rejected = run_case(
                'inspectDispatchSnapshot',
                candidate=OTHER,
                dispatchSnapshots=[snap],
            )
            self.assertIn('error', rejected)

    def test_existing_held_entry_is_dequeued_even_when_status_write_fails(self):
        result = run_case(
            prs={'7': [pr(labels=[])]},
            queues=[queue([entry()])],
            statusWriteError=True,
        )
        self.assertIn('Status write failed', result['error'])
        self.assertTrue(
            any(write['route'] == 'dequeue' for write in result['writes']),
            result,
        )
        self.assertFalse(
            any(write['route'] == 'enqueue' for write in result['writes']),
            result,
        )

    def test_missing_or_malformed_merge_state_and_author_never_authorize(self):
        for changed in [
            {'merged': None},
            {'merged': 'false'},
            {'user': None},
            {'user': {}},
            {'user': {'login': '', 'type': 'User'}},
            {'user': {'login': 'contributor', 'type': 'Organization'}},
        ]:
            with self.subTest(changed=changed):
                result = run_case(prs={'7': [pr(**changed)]})
                self.assertEqual(result['writes'], [], result)
                queued = run_case(
                    prs={'7': [pr(**changed)]}, queues=[queue([entry()])]
                )
                self.assertEqual(
                    [write['route'] for write in queued['writes']],
                    ['status', 'dequeue'],
                )

    def test_queued_eligible_pr_is_not_enqueued_again(self):
        result = run_case(queues=[queue([entry()])])
        self.assertEqual(result['writes'], [], result)

    def test_membership_accepts_zero_or_one_based_contiguous_positions(self):
        for first in [0, 1]:
            result = run_case(
                'readQueue',
                queues=[
                    queue([entry(position=first), entry(8, position=first + 1)])
                ],
            )
            self.assertNotIn('error', result)
            self.assertEqual(len(result['result']), 2)

    def test_membership_rejects_truncation_duplicates_wrong_branch_and_malformed_identity(
        self,
    ):
        malformed = [
            queue([entry()], totalCount=2),
            queue([entry()], pageInfo={'hasNextPage': True}),
            queue([entry(), entry()]),
            queue([entry(branch='main')]),
            queue([entry(position=2)]),
            queue([entry(headCommit={'oid': 'bad'})]),
            {
                'repository': {
                    'nameWithOwner': 'wrong/repo',
                    'mergeQueue': {'entries': {}},
                }
            },
        ]
        for membership in malformed:
            with self.subTest(membership=membership):
                result = run_case('readQueue', queues=[membership])
                self.assertIn('error', result)
                self.assertEqual(result['writes'], [])

    def test_candidate_policy_reads_are_batched_and_complete(self):
        entries = [entry(n, position=n - 6) for n in range(7, 107)]
        result = run_case(
            'inspectQueue',
            queues=[queue(entries)],
            prs={str(n): [pr(n)] for n in range(7, 107)},
        )
        self.assertNotIn('error', result)
        self.assertEqual(sum(c['route'] == 'queue' for c in result['calls']), 1)
        self.assertEqual(
            sum(c['route'] == 'policies' for c in result['calls']), 1
        )
        self.assertEqual(sum(c['route'] == 'pr' for c in result['calls']), 0)
        for response in [
            {'repository': {'nameWithOwner': 'owner/repo'}},
            {'repository': {'nameWithOwner': 'other/repo'}},
            {'errors': [], 'repository': {'nameWithOwner': 'owner/repo'}},
        ]:
            invalid = run_case(
                'inspectQueue',
                queues=[queue([entry()])],
                policyResponse=response,
            )
            self.assertIn('error', invalid)

    def test_batched_policy_normalizes_graphql_dependabot_identity(self):
        result = run_case(
            'inspectQueue',
            queues=[queue([entry()])],
            prs={
                '7': [
                    pr(labels=[], user={'login': 'dependabot', 'type': 'Bot'})
                ]
            },
        )
        self.assertNotIn('error', result)
        rejected = run_case(
            'inspectQueue',
            queues=[queue([entry()])],
            prs={'7': [pr(labels=[], user={'login': 'other', 'type': 'Bot'})]},
        )
        self.assertIn('error', rejected)

    def test_candidate_requires_exact_membership_and_only_its_prefix_eligible(
        self,
    ):
        members = queue(
            [entry(), entry(8, position=2, headCommit={'oid': OTHER})]
        )
        result = run_case(
            'inspectQueue', queues=[members], prs={'7': [pr()], '8': [pr(8)]}
        )
        self.assertNotIn('error', result)
        self.assertIsInstance(result['result'], str)
        for later in [
            pr(8, labels=[]),
            pr(8, head={'sha': OTHER}),
            pr(8, state='closed'),
        ]:
            result = run_case(
                'inspectQueue',
                queues=[members],
                prs={'7': [pr()], '8': [later]},
            )
            self.assertNotIn('error', result)
            affected = run_case(
                'inspectQueue',
                queues=[members],
                candidate=OTHER,
                prs={'7': [pr()], '8': [later]},
            )
            self.assertIn('error', affected)
        result = run_case('inspectQueue', queues=[members], candidate='e' * 40)
        self.assertIn('error', result)

    def test_candidate_fingerprint_ignores_eligible_suffix_and_unrelated_labels(
        self,
    ):
        original = run_case('inspectQueue', queues=[queue([entry()])])
        extended = run_case(
            'inspectQueue',
            queues=[
                queue(
                    [entry(), entry(8, position=2, headCommit={'oid': OTHER})]
                )
            ],
            prs={
                '7': [
                    pr(
                        labels=[
                            {'name': name}
                            for name in ['approved', 'lgtm', 'triage/accepted']
                        ]
                    )
                ],
                '8': [pr(8)],
            },
        )
        self.assertNotIn('error', extended)
        self.assertEqual(original['result'], extended['result'])
        held_suffix = run_case(
            'inspectQueue',
            queues=[
                queue(
                    [entry(), entry(8, position=2, headCommit={'oid': OTHER})]
                )
            ],
            prs={'7': [pr()], '8': [pr(8, labels=[])]},
        )
        self.assertNotIn('error', held_suffix)
        self.assertEqual(original['result'], held_suffix['result'])

    def test_event_writers_target_one_pr_and_schedule_recovers_the_backlog(
        self,
    ):
        ready = pr(
            labels=[{'name': n} for n in ['lgtm', 'approved', 'ci-passed']]
        )
        options = dict(
            listed=[ready], prs={'7': [ready], '8': [pr(8, labels=[])]}
        )
        for event in [
            {
                'eventName': 'pull_request_target',
                'payload': {'pull_request': {'number': 8}},
            },
            {
                'eventName': 'workflow_dispatch',
                'ref': 'refs/heads/master',
                'payload': {
                    'repository': {'default_branch': 'master'},
                    'inputs': {'pr_number': '8', 'head_sha': HEAD},
                },
            },
        ]:
            with self.subTest(event=event):
                result = run_case('sweep', **event, **options)
                self.assertNotIn('error', result, result)
                self.assertEqual(result['writes'], [], result)
                self.assertFalse(
                    any(
                        c['route'] in ('pulls', 'policies')
                        for c in result['calls']
                    )
                )
        recovered = run_case('sweep', queueOnly=True, **options)
        self.assertNotIn('error', recovered, recovered)
        self.assertEqual(
            [
                w['options']['id']
                for w in recovered['writes']
                if w['route'] == 'enqueue'
            ],
            ['PR_7'],
        )

    def test_targeted_admission_returns_only_confirmed_new_candidate(self):
        for head in [None, CANDIDATE]:
            with self.subTest(head=head):
                result = run_case(
                    'sweep',
                    eventName='pull_request_target',
                    payload={'pull_request': {'number': 7}},
                    enqueuedHead=head,
                )
                self.assertNotIn('error', result, result)
                self.assertEqual(
                    result['result'],
                    [{'number': 7, 'baseRef': 'master', 'head': head}]
                    if head
                    else [],
                )
                mutation = next(
                    w['query']
                    for w in result['writes']
                    if w['route'] == 'enqueue'
                )
                self.assertIn(
                    'mergeQueueEntry { id enqueuedAt headCommit { oid } }',
                    mutation,
                )

    def test_retarget_reconciles_old_queue_before_new_base(self):
        result = run_case(
            'sweep',
            eventName='pull_request_target',
            enabled=['main', 'release-2.18'],
            branch='release-2.18',
            payload={
                'pull_request': {'number': 7},
                'changes': {'base': {'ref': {'from': 'main'}}},
            },
            queues=[queue([entry(branch='main')]), queue()],
        )
        self.assertNotIn('error', result, result)
        self.assertEqual(
            [w['route'] for w in result['writes']],
            ['status', 'dequeue', 'enqueue', 'status'],
        )
        branches = [
            c['options']['branch']
            for c in result['calls']
            if c['route'] == 'queue'
        ]
        self.assertEqual(branches[0], 'main')
        self.assertEqual(set(branches[1:]), {'release-2.18'})

    def test_ready_label_cannot_override_hold_or_stale_evidence(self) -> None:
        ready = pr(
            labels=[
                {'name': name} for name in ['lgtm', 'approved', 'ci-passed']
            ]
        )
        held = copy.deepcopy(ready)
        held['labels'].append({'name': 'do-not-merge/hold'})
        for options in [{'prs': {'7': [held]}}, {'statuses': [[]]}]:
            result = run_case(
                'sweep', queueOnly=True, listed=[ready], **options
            )
            self.assertFalse(
                [w for w in result['writes'] if w['route'] == 'enqueue'], result
            )
        result = run_case('sweep', queueOnly=True, listed=[held])
        self.assertFalse([c for c in result['calls'] if c['route'] == 'pr'])

    def test_wakeup_requires_trusted_branch_and_matching_head(self) -> None:
        payload = {
            'repository': {'default_branch': 'master'},
            'inputs': {'pr_number': '7', 'head_sha': HEAD},
        }
        result = run_case(
            'sweep',
            eventName='workflow_dispatch',
            ref='refs/heads/master',
            payload=payload,
            listed=[],
        )
        self.assertNotIn('error', result, result)
        self.assertTrue(
            [w for w in result['writes'] if w['route'] == 'enqueue']
        )
        for ref in ['refs/heads/feature', None]:
            result = run_case(
                'sweep', eventName='workflow_dispatch', ref=ref, payload=payload
            )
            self.assertIn('Invalid trusted', result['error'])
            self.assertEqual(result['writes'], [])
        payload['inputs']['head_sha'] = OTHER
        result = run_case(
            'sweep',
            eventName='workflow_dispatch',
            ref='refs/heads/master',
            payload=payload,
            listed=[],
        )
        self.assertEqual(result['writes'], [])

    def test_pr_event_leaves_unrelated_prs_and_branch_queues_to_schedule(self):
        result = run_case(
            'sweep',
            eventName='pull_request_target',
            payload={'pull_request': {'number': 8}},
            enabled=['master', 'release-2.18'],
            queues=[queue([entry()])],
            listed=[{'number': 99}],
            prs={'7': [pr(labels=[])], '8': [pr(8, labels=[])]},
        )
        self.assertNotIn('error', result)
        self.assertEqual(
            len([call for call in result['calls'] if call['route'] == 'pulls']),
            0,
        )
        self.assertEqual(
            {
                call['options']['pull_number']
                for call in result['calls']
                if call['route'] == 'pr'
            },
            {8},
        )
        self.assertEqual(result['writes'], [])
        self.assertEqual(
            [
                c['options']['branch']
                for c in result['calls']
                if c['route'] == 'queue'
            ],
            ['master'],
        )

    def test_workflow_event_uses_only_exact_head_and_repository(self):
        run = {
            'event': 'pull_request',
            'head_sha': HEAD,
            'head_branch': 'feature',
            'head_repository': {
                'full_name': 'contributor/repo',
                'owner': {'login': 'contributor'},
            },
        }
        listed = [
            {
                'number': 8,
                'base': {'ref': 'master'},
                'head': {
                    'ref': 'feature',
                    'sha': HEAD,
                    'repo': {'full_name': 'contributor/repo'},
                },
            },
            {
                'number': 9,
                'head': {
                    'sha': OTHER,
                    'repo': {'full_name': 'contributor/repo'},
                },
            },
            {
                'number': 10,
                'head': {
                    'ref': 'feature',
                    'sha': HEAD,
                    'repo': {'full_name': 'other/repo'},
                },
            },
        ]
        result = run_case(
            'sweep',
            eventName='workflow_run',
            payload={'workflow_run': run},
            queues=[queue([entry()])],
            listed=listed,
            prs={'8': [pr(8, head=listed[0]['head'])]},
        )
        self.assertNotIn('error', result)
        self.assertEqual(
            [
                call['options']
                for call in result['calls']
                if call['route'] == 'pulls'
            ],
            [
                {
                    'owner': 'owner',
                    'repo': 'repo',
                    'state': 'open',
                    'head': 'contributor:feature',
                    'per_page': 100,
                },
            ],
        )
        self.assertEqual(
            {
                call['options']['pull_number']
                for call in result['calls']
                if call['route'] == 'pr'
            },
            {8},
        )

        self.assertEqual(
            [
                w['options']['id']
                for w in result['writes']
                if w['route'] == 'enqueue'
            ],
            ['PR_8'],
        )
        linked = dict(run, pull_requests=[{'number': 8}])
        for live in [
            listed[0]['head'],
            dict(listed[0]['head'], ref='other'),
            dict(listed[0]['head'], sha=OTHER),
            dict(listed[0]['head'], repo={'full_name': 'other/repo'}),
        ]:
            with self.subTest(live=live):
                result = run_case(
                    'sweep',
                    eventName='workflow_run',
                    payload={'workflow_run': linked},
                    prs={'8': [pr(8, head=live)]},
                )
                self.assertNotIn('error', result, result)
                self.assertFalse(
                    any(c['route'] == 'pulls' for c in result['calls'])
                )
                self.assertEqual(
                    any(w['route'] == 'enqueue' for w in result['writes']),
                    live == listed[0]['head'],
                )
        ambiguous = run_case(
            'sweep',
            eventName='workflow_run',
            payload={'workflow_run': run},
            listed=[listed[0], dict(listed[0], number=11)],
        )
        self.assertEqual(ambiguous['result'], [])
        self.assertEqual(ambiguous['writes'], [])

    def test_scheduled_unchanged_blockers_share_one_discovery_read(self):
        prs = [pr(7), pr(8, labels=[], head={'sha': OTHER})]
        results = {}
        diagnostics = {}
        for item, reason in zip(
            prs,
            [
                'Waiting for current-head CI or eligible queue retry.',
                'Prow lgtm and approved are required',
            ],
        ):
            number = item['number']
            url = f'https://github.com/owner/repo/pull/{number}'
            diagnostics[item['head']['sha']] = [
                {
                    'context': 'merge-queue-admission',
                    'state': 'pending',
                    'description': reason,
                    'target_url': url,
                }
            ]
            results[f'pr{number}'] = {
                'oid': item['head']['sha'],
                'status': {
                    'ci': {'state': 'PENDING'},
                    'diagnostic': {
                        'state': 'PENDING',
                        'description': reason,
                        'targetUrl': url,
                    },
                },
            }
        result = run_case(
            'sweep',
            listed=prs,
            prs={str(item['number']): [item] for item in prs},
            statuses=[[{'context': 'ci-passed', 'state': 'pending'}]],
            discoveryCommits=results,
            diagnosticsByHead=diagnostics,
        )
        self.assertNotIn('error', result)
        routes = [call['route'] for call in result['calls']]
        self.assertEqual(routes.count('pr'), 0)
        self.assertEqual(routes.count('diagnostic-read'), 0)
        self.assertEqual(routes.count('statuses'), 0)
        self.assertEqual(routes.count('queue'), 1)
        self.assertEqual(routes.count('discovery'), 1)
        self.assertEqual(result['diagnostics'], [])
        self.assertEqual(result['writes'], [])

    def test_scheduled_discovery_rechecks_failures_and_new_heads(self):
        commit = {
            'oid': HEAD,
            'status': {
                'ci': {'state': 'FAILURE'},
                'diagnostic': {
                    'state': 'PENDING',
                    'description': 'Waiting for current-head CI or eligible queue retry.',
                    'targetUrl': 'https://github.com/owner/repo/pull/7',
                },
            },
        }
        result = run_case(
            'sweep',
            listed=[pr()],
            discoveryCommits={'pr7': commit},
            mockGateRecovery=True,
            statuses=[[{'context': 'ci-passed', 'state': 'failure'}]],
        )
        self.assertNotIn('error', result)
        self.assertEqual([w['route'] for w in result['writes']], ['gate-rerun'])

        # A hint can trigger a fresh read, but cannot authorize a mutation
        # on an old head or bypass a hold that appeared after listing.
        pending = {**commit['status'], 'ci': {'state': 'PENDING'}}
        for extra in (
            {
                'discoveryCommits': {
                    'pr7': {
                        'oid': HEAD,
                        'status': {**pending, 'ci': {'state': 'SUCCESS'}},
                    }
                },
            },
            {'discoveryCommits': {'pr7': {'oid': OTHER, 'status': pending}}},
            {
                'discoveryCommits': {'pr7': {'oid': HEAD, 'status': pending}},
                'discoveryErrors': [{'message': 'Partial response'}],
            },
            {
                'discoveryCommits': {
                    'pr7': {
                        'oid': HEAD,
                        'status': {'diagnostic': pending['diagnostic']},
                    }
                },
            },
            {'discoveryCommits': {'pr7': None}},
            {'discoveryError': True},
        ):
            with self.subTest(extra=extra):
                result = run_case(
                    'sweep',
                    listed=[pr()],
                    prs={'7': [pr(head={'sha': OTHER}, labels=[])]},
                    **extra,
                )
                self.assertNotIn('error', result)
                self.assertEqual(result['writes'], [])
                self.assertEqual(len(result['diagnostics']), 1)
                self.assertEqual(result['diagnostics'][0]['sha'], OTHER)
                self.assertEqual(
                    result['diagnostics'][0]['description'],
                    'Prow lgtm and approved are required',
                )

    def test_schedule_sweeps_all_open_prs_and_unsupported_events_fail_closed(
        self,
    ):
        result = run_case(
            'sweep',
            listed=[{'number': 7}, {'number': 8}],
            prs={'7': [pr(labels=[])], '8': [pr(8, labels=[])]},
        )
        self.assertNotIn('error', result)
        self.assertEqual(
            [
                call['options']
                for call in result['calls']
                if call['route'] == 'pulls'
            ],
            [
                {
                    'owner': 'owner',
                    'repo': 'repo',
                    'base': 'master',
                    'state': 'open',
                    'per_page': 100,
                }
            ],
        )
        for event in ['push', 'issue_comment', '']:
            unsupported = run_case('sweep', eventName=event)
            self.assertIn('Unsupported', unsupported['error'])
            self.assertEqual(unsupported['calls'], [])
            self.assertEqual(unsupported['writes'], [])

    def test_sweep_isolates_default_rule_failure_from_release_admission(self):
        for rules in [[], None]:
            with self.subTest(rules=rules):
                result = run_case(
                    'sweep',
                    branch='release-2.18',
                    defaultBranch='main',
                    enabled=['~DEFAULT_BRANCH', 'release-2.18'],
                    rules=[rules, [{'type': 'merge_queue'}]],
                )
                self.assertTrue(result['error'].startswith('main: '), result)
                self.assertNotIn('release-2.18:', result['error'])
                self.assertEqual(
                    [w['route'] for w in result['writes']],
                    ['enqueue', 'status'],
                )
                self.assertEqual(
                    [
                        c['options']['base']
                        for c in result['calls']
                        if c['route'] == 'pulls'
                    ],
                    ['release-2.18'],
                )

    def test_sweep_includes_closed_queued_prs_and_continues_after_one_failure(
        self,
    ):
        result = run_case(
            'sweep',
            queues=[queue([entry()])],
            listed=[{'number': 8}],
            prs={'7': [pr(state='closed')], '8': [None]},
        )
        self.assertIn('error', result)
        self.assertTrue(
            any(write['route'] == 'dequeue' for write in result['writes'])
        )
        result = run_case(
            'sweep', listed=[{'number': index} for index in range(1, 258)]
        )
        self.assertIn('error', result)
        self.assertEqual(result['writes'], [])


class AutomaticRetryTest(unittest.TestCase):
    def fixture(self, branch: str = 'master', **changes: object) -> dict:
        stamp = attempts_url([admitted_run()]).split('=')[-1]
        passed = {
            'id': 10,
            'context': 'ci-passed',
            'state': 'success',
            'target_url': attempts_url([admitted_run()]),
            'description': f'Queue admission {branch} CI passed; base policy '
            + 'f' * 64
            + '.',
        }
        consumed = {
            'id': 11,
            'context': 'queue-admission-attempt',
            'state': 'pending',
            'created_at': '2026-11-13T12:10:00Z',
            'description': f'Admission {branch}; CI attempts {stamp}.',
        }
        removal = {
            'repository': {
                'nameWithOwner': 'owner/repo',
                'pullRequest': {
                    'number': 7,
                    'headRefOid': HEAD,
                    'baseRefName': branch,
                    'timelineItems': {
                        'nodes': [
                            {
                                '__typename': 'RemovedFromMergeQueueEvent',
                                'id': 'REMOVAL_1',
                                'reason': 'failed_checks',
                                'createdAt': '2026-11-13T12:30:00Z',
                                'beforeCommit': {'oid': CANDIDATE},
                            }
                        ]
                    },
                },
            }
        }
        return {
            'branch': branch,
            'statuses': [[passed, consumed]],
            'removals': [removal],
            **changes,
        }

    def test_classic_only_release_review_blocker_preserves_retry(self) -> None:
        fixture = self.fixture(
            branch='release-2.18',
            rules=[[{'type': 'merge_queue'}]],
            classicPolicy=True,
        )
        blocked = run_case(
            **fixture, conversations=[conversations([{'isResolved': False}])]
        )
        self.assertNotIn('error', blocked)
        self.assertEqual(blocked['writes'], [])
        self.assertEqual(
            blocked['diagnostics'][-1]['description'],
            'Waiting for 1 unresolved review conversation.',
        )

        resolved = run_case(
            **fixture, conversations=[conversations([{'isResolved': True}])]
        )
        self.assertNotIn('error', resolved)
        self.assertEqual(
            [w['route'] for w in resolved['writes']],
            ['status', 'enqueue', 'status'],
        )
        self.assertEqual(
            resolved['writes'][0]['options']['context'], 'queue-admission-retry'
        )

    def test_dependency_conflict_preserves_retry_budget(self) -> None:
        earlier = entry(8, headCommit=None)
        result = run_case(
            **self.fixture(queues=[queue([earlier])], conflicted=[7])
        )
        self.assertNotIn('error', result, result)
        self.assertEqual(result['writes'], [], result)
        self.assertEqual(
            result['diagnostics'][-1]['description'],
            'Waiting for a conflicting dependency update earlier in the queue.',
        )
        checks = [
            c for c in result['calls'] if c['route'] == 'dependency-check'
        ]
        self.assertEqual(len(checks), 1, checks)
        self.assertEqual(checks[0]['entries'], [earlier])
        self.assertEqual(checks[0]['base'], BASE)
        self.assertEqual(checks[0]['status'], 'ci-passed')

    def test_queue_change_after_clean_probe_does_not_reserve_retry(
        self,
    ) -> None:
        result = run_case(**self.fixture(queues=[queue([entry(8)]), queue()]))
        self.assertNotIn('error', result, result)
        self.assertEqual(result['writes'], [], result)
        retried = run_case(**self.fixture(queues=[queue()]))
        self.assertNotIn('error', retried, retried)
        self.assertIn('enqueue', [w['route'] for w in retried['writes']])

    def test_post_enqueue_race_releases_retry_only_after_confirmed_dequeue(
        self,
    ) -> None:
        result = run_case(
            **self.fixture(queues=[queue(), queue(), queue([entry(8)])])
        )
        self.assertNotIn('error', result, result)
        self.assertEqual(
            [w['route'] for w in result['writes']],
            ['status', 'enqueue', 'dequeue', 'status'],
        )
        compensation = result['writes'][-1]['options']
        self.assertEqual(compensation['context'], 'queue-admission-retry')
        self.assertEqual(compensation['state'], 'error')
        self.assertIn(
            '#queue-retry-compensation=11:', compensation['target_url']
        )
        compensation.update(
            id=901, creator={'type': 'Bot', 'login': 'github-actions[bot]'}
        )
        fixture = self.fixture()
        fixture['statuses'][0].insert(0, compensation)
        fixture['removals'][0]['repository']['pullRequest']['timelineItems'][
            'nodes'
        ][0]['id'] = 'COMPENSATING_REMOVAL'
        retried = run_case(**fixture)
        self.assertNotIn('error', retried, retried)
        self.assertEqual(
            [w['route'] for w in retried['writes']],
            ['status', 'enqueue', 'status'],
        )
        # A later manual removal or enqueue cannot revive this old receipt.
        for later in (
            {
                '__typename': 'RemovedFromMergeQueueEvent',
                'id': 'MANUAL_REMOVAL',
                'reason': 'manually_removed',
            },
            {'__typename': 'AddedToMergeQueueEvent', 'id': 'MANUAL_ENQUEUE'},
        ):
            for before_enqueue in (False, True):
                with self.subTest(later=later, before_enqueue=before_enqueue):
                    moved = self.fixture()
                    moved['statuses'][0].insert(0, compensation)
                    old = copy.deepcopy(fixture['removals'][0])
                    new = copy.deepcopy(old)
                    new['repository']['pullRequest']['timelineItems'][
                        'nodes'
                    ] = [later]
                    moved['removals'] = (
                        [old, old, new] if before_enqueue else [new]
                    )
                    rejected = run_case(**moved)
                    self.assertNotIn('error', rejected, rejected)
                    self.assertNotIn(
                        'enqueue', [w['route'] for w in rejected['writes']]
                    )
        for change in (
            {'creator': {'type': 'User', 'login': 'someone'}},
            {'target_url': compensation['target_url'].replace('=11:', '=12:')},
        ):
            invalid = self.fixture()
            invalid['statuses'][0].insert(0, dict(compensation, **change))
            rejected = run_case(**invalid)
            self.assertEqual(rejected['writes'], [])

    def test_failed_compensation_does_not_release_retry(self) -> None:
        result = run_case(
            **self.fixture(queues=[queue(), queue(), queue([entry(8)]), None])
        )
        self.assertIn('error', result)
        self.assertFalse(
            any(
                w['route'] == 'status' and w['options'].get('state') == 'error'
                for w in result['writes']
            )
        )

    def test_stale_compensating_event_cannot_release_retry(self) -> None:
        result = run_case(
            **self.fixture(
                queues=[queue(), queue(), queue([entry(8)])],
                staleCompensationEvent=True,
            )
        )
        self.assertIn(
            'Compensating removal event not confirmed', result.get('error', '')
        )
        self.assertFalse(
            any(
                w['route'] == 'status' and w['options'].get('state') == 'error'
                for w in result['writes']
            )
        )

    def test_disappeared_acknowledged_admission_consumes_budget_across_sweeps(
        self,
    ) -> None:
        first = run_case(queueAdmissionMissing=True)
        self.assertNotIn('error', first, first)
        self.assertEqual(
            [w['route'] for w in first['writes']], ['enqueue', 'status']
        )
        consumed = first['writes'][-1]['options']
        consumed.update(
            id=901,
            created_at='2026-11-13T13:00:03Z',
            creator={'type': 'Bot', 'login': 'github-actions[bot]'},
        )
        second = self.fixture()
        second['statuses'][0][-1] = consumed
        event = second['removals'][0]['repository']['pullRequest'][
            'timelineItems'
        ]['nodes'][0]
        event['createdAt'] = '2026-11-13T13:00:01Z'
        immediate = run_case(**second, now='2026-11-13T13:00:04Z')
        self.assertEqual(immediate['writes'], [], immediate)
        delayed = run_case(**second, now='2026-11-13T13:16:00Z')
        self.assertEqual(
            [w['route'] for w in delayed['writes']],
            ['status', 'enqueue', 'status'],
        )
        event['createdAt'] = '2026-11-13T12:59:59Z'
        older = run_case(**second, now='2026-11-13T13:16:00Z')
        self.assertEqual(older['writes'], [], older)
        event['createdAt'] = '2026-11-13T13:00:01Z'
        for change in (
            {'creator': {'type': 'User', 'login': 'someone'}},
            {
                'target_url': consumed['target_url'].replace(
                    'owner/repo', 'other/repo'
                )
            },
            {
                'target_url': consumed['target_url'].replace(
                    '13%3A00%3A00', '13%3A01%3A00'
                )
            },
        ):
            invalid = copy.deepcopy(second)
            invalid['statuses'][0][-1].update(change)
            rejected = run_case(**invalid, now='2026-11-13T13:16:00Z')
            self.assertEqual(rejected['writes'], [], rejected)

    def test_acknowledged_enqueue_read_failure_records_consumption(
        self,
    ) -> None:
        result = run_case(prs={'7': [pr(), pr(), None]})
        self.assertIn('error', result)
        records = [
            w
            for w in result['writes']
            if w['route'] == 'status'
            and w['options'].get('context') == 'queue-admission-attempt'
        ]
        self.assertEqual(len(records), 1, result)
        self.assertIn('dequeue', [w['route'] for w in result['writes']])

    def test_noncontroller_removal_cannot_release_retry(self) -> None:
        for override in (
            {'compensationReason': 'failed_checks'},
            {'compensationReason': 'merge_conflict'},
            {
                'compensationActor': {
                    '__typename': 'User',
                    'login': 'maintainer',
                }
            },
            {
                'compensationActor': {
                    '__typename': 'Bot',
                    'login': 'github-merge-queue',
                }
            },
        ):
            with self.subTest(override=override):
                result = run_case(
                    **self.fixture(
                        queues=[queue(), queue(), queue([entry(8)])], **override
                    )
                )
                self.assertIn(
                    'Compensating removal event not confirmed',
                    result.get('error', ''),
                )
                self.assertFalse(
                    any(
                        w['route'] == 'status'
                        and w['options'].get('state') == 'error'
                        for w in result['writes']
                    )
                )

    def test_retry_is_reserved_before_enqueue(self) -> None:
        result = run_case(**self.fixture())
        self.assertNotIn('error', result)
        self.assertEqual(
            [w['route'] for w in result['writes']],
            ['status', 'enqueue', 'status'],
        )
        self.assertEqual(
            result['writes'][0]['options']['context'], 'queue-admission-retry'
        )

    def test_consumed_retry_and_restamped_green_cannot_retry_again(
        self,
    ) -> None:
        fixture = self.fixture()
        first = run_case(**fixture)
        receipt = dict(first['writes'][0]['options'], id=900)
        for passed in (
            fixture['statuses'][0][0],
            dict(fixture['statuses'][0][0], id=20),
        ):
            result = run_case(
                **self.fixture(
                    statuses=[[receipt, passed, fixture['statuses'][0][1]]]
                )
            )
            self.assertEqual(result['writes'], [], result)
            self.assertFalse(
                any(c['route'] == 'removal' for c in result['calls'])
            )

    def failed_candidate(self, step: str, retries: int = 0) -> dict:
        run = admitted_run(
            id=201,
            workflow_id=51,
            event='workflow_dispatch',
            head_sha=CANDIDATE,
            head_branch=f'gh-readonly-queue/master/pr-7-{BASE}',
            conclusion='failure',
        )
        job = {
            'id': 301,
            'name': 'backend-tests',
            'conclusion': 'failure',
            'steps': [{'name': step, 'conclusion': 'failure'}],
        }
        fixture = self.fixture(
            candidateSha=CANDIDATE, failedRuns=[run], failedJobs={201: [job]}
        )
        history = fixture['statuses'][0]
        for index in range(retries):
            previous = history[0] if index else history[-1]
            bot = {'login': 'github-actions[bot]', 'type': 'Bot'}
            receipt = dict(
                previous,
                context='queue-admission-retry',
                description=previous['description'].replace(
                    'Admission', 'Retry'
                ),
                creator=bot,
                id=12 + index * 2,
            )
            history[:0] = [
                dict(previous, id=receipt['id'] + 1, creator=bot),
                receipt,
            ]
        return fixture

    def test_duplicate_admission_writes_keep_the_same_backoff(self) -> None:
        acknowledged = run_case(
            **self.fixture(), enqueuedAt='2026-11-13T12:09:00Z'
        )['writes'][-1]['options']
        fixture = self.failed_candidate('Set up job', 1)
        history = fixture['statuses'][0]
        history[0]['target_url'] = acknowledged['target_url']
        history.insert(0, dict(history[0], id=14))
        now = '2026-11-13T13:00:00Z'
        result = run_case(**fixture, now=now)
        self.assertEqual(
            [w['route'] for w in result['writes']],
            ['status', 'enqueue', 'status'],
            result,
        )
        # A separate queue entry at the same instant consumes a second retry.
        history[0]['target_url'] = run_case(
            **self.fixture(), enqueuedAt='2026-11-13T12:09:00Z', entryId='OTHER'
        )['writes'][-1]['options']['target_url']
        self.assertEqual(run_case(**fixture, now=now)['writes'], [])
        # Legacy receipts without an entry identity must also count separately.
        for item in history[:2]:
            item['target_url'] = item['target_url'].rsplit(':', 1)[0]
        self.assertEqual(run_case(**fixture, now=now)['writes'], [])

    def test_transient_backoff_and_limit(self) -> None:
        for retries, before, minute in [
            (1, '12:59:59', '13:00'),
            (2, '13:29:59', '13:30'),
        ]:
            fixture = self.failed_candidate('Set up job', retries)
            early = run_case(**fixture, now=f'2026-11-13T{before}Z')
            self.assertEqual(early['writes'], [])
            result = run_case(**fixture, now=f'2026-11-13T{minute}:00Z')
            self.assertEqual(
                [w['route'] for w in result['writes']],
                ['status', 'enqueue', 'status'],
                result,
            )

    def test_stop_and_link_failed_job(self) -> None:
        for step, retries in [('Lint', 0), ('Run tests', 1), ('Set up job', 3)]:
            result = run_case(
                **self.failed_candidate(step, retries),
                now='2026-11-13T14:00:00Z',
            )
            self.assertEqual(
                [w['route'] for w in result['writes']], ['comment'], result
            )
            receipt = result['diagnostics'][0]
            self.assertEqual(receipt['context'], 'merge-queue-admission')
            self.assertEqual(receipt['state'], 'pending')
            self.assertIn('retries stopped', receipt['description'])
            self.assertIn(
                '/actions/runs/201/job/301',
                result['writes'][0]['options']['body'],
            )

    def test_mixed_failures_do_not_extend_budget_or_repeat_comment(
        self,
    ) -> None:
        fixture = self.failed_candidate('Checkout code', 1)
        fixture['failedJobs'][201].append(
            {
                'id': 302,
                'name': 'integration',
                'conclusion': 'failure',
                'steps': [{'name': 'Run tests', 'conclusion': 'failure'}],
            }
        )
        result = run_case(**fixture)
        receipt = result['diagnostics'][0]
        (comment,) = result['writes']
        self.assertIn('/job/302', comment['options']['body'])
        fixture['statuses'][0].insert(0, receipt)
        self.assertEqual(run_case(**fixture)['writes'], [])

    def test_wrong_queue_candidate_cannot_grant_extra_attempt(self) -> None:
        for change in [
            {'head_sha': OTHER},
            {'head_branch': f'gh-readonly-queue/master/pr-8-{BASE}'},
        ]:
            fixture = self.failed_candidate('Set up job', 1)
            fixture['failedRuns'][0].update(change)
            result = run_case(**fixture)
            self.assertNotIn('error', result)
            self.assertEqual(result['writes'], [])

    def test_provisioning_only_overrides_lint_job_name(self) -> None:
        for job, step in [
            ('Ruff lint', 'Set up job'),
            ('Ruff formatting', 'Checkout code'),
            ('Ruff lint', 'Setup Python with uv'),
            ('Ruff formatting', 'Setup Python with uv'),
        ]:
            with self.subTest(job=job, step=step):
                fixture = self.failed_candidate(step, 1)
                fixture['failedJobs'][201][0]['name'] = job
                result = run_case(**fixture, now='2026-11-13T13:00:00Z')
                self.assertIn(
                    'enqueue', [w['route'] for w in result['writes']], result
                )
                fixture = self.failed_candidate('Check sources')
                fixture['failedJobs'][201][0]['name'] = job
                result = run_case(**fixture)
                self.assertEqual(
                    [w['route'] for w in result['writes']],
                    ['comment'],
                )

    def test_pre_commit_provisioning_steps_can_retry(self) -> None:
        for step in [
            f'Run actions/checkout@{BASE}',
            f'Run actions/setup-python@{BASE}',
            f'Run astral-sh/setup-uv@{BASE}',
            'Run ./.github/actions/setup-go',
            'Set up Node.js for viewer assets',
            'Install viewer build dependencies',
        ]:
            with self.subTest(step=step):
                fixture = self.failed_candidate(step, 1)
                fixture['failedJobs'][201][0]['name'] = 'pre-commit'
                result = run_case(**fixture, now='2026-11-13T13:00:00Z')
                self.assertIn(
                    'enqueue', [w['route'] for w in result['writes']], result
                )
        fixture = self.failed_candidate('Run pre-commit on changed files')
        fixture['failedJobs'][201][0]['name'] = 'pre-commit'
        self.assertEqual(
            [w['route'] for w in run_case(**fixture)['writes']], ['comment']
        )

    def test_broad_failures_pause_then_allow_one_retry(self) -> None:
        for kind in ['runs', 'jobs']:
            with self.subTest(kind=kind):
                fixture = self.outage_fixture()
                for i in range(1, 7):
                    job = dict(
                        fixture['failedJobs'][201][0],
                        id=301 + i,
                        name=f'worker-{i}',
                    )
                    if kind == 'runs':
                        fixture['failedRuns'].append(
                            dict(
                                fixture['failedRuns'][0],
                                id=201 + i,
                                workflow_id=51 + i,
                            )
                        )
                        fixture['failedJobs'][201 + i] = [job]
                    else:
                        fixture['failedJobs'][201].append(job)
                paused = run_case(**fixture)
                self.assertNotIn('error', paused)
                self.assertEqual(paused['writes'], [])
                self.assertFalse(
                    any(
                        'retries stopped' in row['description']
                        for row in paused['diagnostics']
                    )
                )
                fixture['recent'] = []
                result = run_case(**fixture)
                self.assertIn(
                    'enqueue', [w['route'] for w in result['writes']], result
                )
                if kind == 'jobs':
                    self.assertEqual(
                        sum(c['route'] == 'recent' for c in result['calls']), 2
                    )
                else:
                    self.assertFalse(
                        any(
                            c['route'] == 'jobs'
                            and c['options']['run_id'] == 207
                            for c in result['calls']
                        )
                    )
                fixture['statuses'] = self.failed_candidate('Set up job', 1)[
                    'statuses'
                ]
                result = run_case(**fixture, now='2026-11-13T13:00:00Z')
                self.assertEqual(
                    [w['route'] for w in result['writes']], ['comment']
                )

    def test_step_less_jobs_pause_together_and_have_unknown_budget(
        self,
    ) -> None:
        fixture = self.outage_fixture('startup_failure')
        for jobs in fixture['failedJobs'].values():
            jobs[0].update(name='pre-commit', steps=[])
        self.assertEqual(run_case(**fixture)['writes'], [])
        fixture['failedJobs'][8][0]['steps'] = [
            {'name': 'Set up job', 'conclusion': 'failure'}
        ]
        result = run_case(**fixture)
        self.assertIn('enqueue', [w['route'] for w in result['writes']], result)
        fixture['statuses'] = self.failed_candidate('Set up job', 1)['statuses']
        result = run_case(**fixture, now='2026-11-13T13:00:00Z')
        self.assertEqual([w['route'] for w in result['writes']], ['comment'])

    def outage_fixture(
        self, conclusion: str = 'failure', retries: int = 0
    ) -> dict:
        fixture = self.failed_candidate('Set up job', retries)
        fixture['failedRuns'][0]['conclusion'] = conclusion
        job = fixture['failedJobs'][201][0]
        job['conclusion'] = conclusion
        job['steps'][0]['conclusion'] = conclusion
        fixture['recent'] = []
        for number in (8, 9):
            fixture['recent'].append(
                dict(
                    fixture['failedRuns'][0],
                    id=number,
                    head_branch=f'gh-readonly-queue/master/pr-{number}-{BASE}',
                    created_at='2026-11-13T12:50:00Z',
                )
            )
            fixture['failedJobs'][number] = [dict(job)]
        return fixture

    def test_shared_outage_does_not_consume_retry(self) -> None:
        for conclusion in [
            'failure',
            'timed_out',
            'startup_failure',
            'action_required',
        ]:
            with self.subTest(conclusion=conclusion):
                fixture = self.outage_fixture(conclusion)
                result = run_case(**fixture)
                self.assertNotIn('error', result)
                self.assertEqual(result['writes'], [])

                fixture['recent'].pop()
                resumed = run_case(**fixture)
                self.assertIn(
                    'enqueue', [w['route'] for w in resumed['writes']]
                )

    def test_deterministic_failure_stops_during_shared_outage(self) -> None:
        fixture = self.outage_fixture()
        for jobs in fixture['failedJobs'].values():
            jobs[0]['steps'][0]['name'] = 'Run ruff'
        result = run_case(**fixture)
        self.assertEqual([w['route'] for w in result['writes']], ['comment'])
        self.assertFalse(any(c['route'] == 'recent' for c in result['calls']))

    def pause_marker(self, fixture: dict) -> dict:
        return dict(
            run_case(**fixture)['diagnostics'][0],
            creator={'type': 'Bot', 'login': 'github-actions[bot]'},
            created_at='2026-11-13T13:00:00Z',
        )

    def test_pause_requires_trusted_pending_marker_with_bounded_expiry(
        self,
    ) -> None:
        fixture = self.outage_fixture()
        marker = self.pause_marker(fixture)
        fixture['recent'].clear()
        expiry = '2026-11-13T13:15:00.000Z'
        description = marker['description']
        self.assertIn(expiry, description)
        for change in [
            {'creator': {'type': 'Bot', 'login': 'other[bot]'}},
            {'state': 'success'},
            {'description': description.replace(expiry, 'invalid')},
            {
                'description': description.replace(
                    expiry, '2026-11-13T13:15:01.000Z'
                )
            },
        ]:
            with self.subTest(change=change):
                invalid = dict(marker, **change)
                passed, consumed = fixture['statuses'][0]
                result = run_case(
                    **dict(fixture, statuses=[[invalid, passed, consumed]]),
                    diagnosticStatuses=[invalid],
                )
                self.assertIn('enqueue', [w['route'] for w in result['writes']])

    def test_new_ci_fingerprint_invalidates_pause(self) -> None:
        fixture = self.outage_fixture()
        marker = self.pause_marker(fixture)
        fixture['recent'].clear()
        rerun = admitted_run(run_attempt=2)
        passed, consumed = fixture['statuses'][0]
        passed['target_url'] = attempts_url([rerun])
        stamp = passed['target_url'].split('=')[-1]
        consumed['description'] = f'Admission master; CI attempts {stamp}.'
        fixture['statuses'][0].insert(0, marker)
        result = run_case(
            **fixture, runs=[[rerun]], diagnosticStatuses=[marker]
        )
        self.assertIn('enqueue', [w['route'] for w in result['writes']])

    def test_legacy_pause_marker_is_honored(self) -> None:
        fixture = self.outage_fixture()
        marker = self.pause_marker(fixture)
        self.assertLessEqual(len(marker['description']), 140)
        marker['description'] = marker['description'].replace(
            'Possible shared CI outage, retries paused until ',
            'Shared CI outage paused retries until ',
        )
        fixture['statuses'][0].insert(0, marker)
        fixture['recent'].clear()
        result = run_case(
            **fixture, diagnosticStatuses=[marker], now='2026-11-13T13:14:59Z'
        )
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'], [])

    def test_pause_skips_candidate_and_peer_reads_until_expiry(self) -> None:
        fixture = self.outage_fixture()
        marker = self.pause_marker(fixture)
        self.assertTrue(
            marker['description'].startswith(
                'Possible shared CI outage, retries paused until 2026-11-13T13:15:00.000Z'
            )
        )
        fixture['statuses'][0].insert(0, marker)
        fixture['diagnosticStatuses'] = [marker]
        fixture['recent'].clear()
        waiting = run_case(**fixture, now='2026-11-13T13:14:59Z')
        self.assertNotIn('error', waiting)
        self.assertEqual(waiting['writes'], [])
        self.assertEqual(waiting['diagnostics'], [])
        self.assertFalse(
            any(
                c['route'] in ('jobs', 'recent')
                or c['options'].get('head_sha') == CANDIDATE
                for c in waiting['calls']
            )
        )
        resumed = run_case(**fixture, now='2026-11-13T13:15:00Z')
        self.assertIn('enqueue', [w['route'] for w in resumed['writes']])
        event = fixture['removals'][0]['repository']['pullRequest'][
            'timelineItems'
        ]['nodes'][0]
        event['id'] = 'another-removal'
        fresh = run_case(**fixture)
        self.assertIn('enqueue', [w['route'] for w in fresh['writes']])

    def test_outage_at_retry_limit_defers_stop_without_extra_retry(
        self,
    ) -> None:
        fixture = self.outage_fixture(retries=3)
        paused = run_case(**fixture)
        self.assertEqual(paused['writes'], [])
        self.assertIn('paused', paused['diagnostics'][0]['description'])
        fixture['recent'].clear()
        stopped = run_case(**fixture, now='2026-11-13T13:15:00Z')
        self.assertEqual([w['route'] for w in stopped['writes']], ['comment'])
        self.assertIn('exhausted', stopped['writes'][0]['options']['body'])

    def test_distinct_steps_do_not_combine_into_one_outage(self) -> None:
        fixture = self.outage_fixture()
        first, second = (
            {'name': name, 'conclusion': 'failure'}
            for name in ['Run tests', 'Collect test results']
        )
        fixture['failedJobs'][201][0]['steps'] = [first, second]
        fixture['failedJobs'][8][0]['steps'] = [first]
        fixture['failedJobs'][9][0]['steps'] = [second]
        result = run_case(**fixture)
        self.assertIn('enqueue', [w['route'] for w in result['writes']], result)
        fixture['failedJobs'][8][0]['steps'].append(second)
        self.assertEqual(run_case(**fixture)['writes'], [])

    def test_shared_outage_only_probes_six_failed_peers(self) -> None:
        fixture = self.outage_fixture()
        fixture['recent'] = [
            dict(
                fixture['recent'][0],
                id=n,
                head_branch=f'gh-readonly-queue/master/pr-{n}-{BASE}',
                conclusion='success' if n == 10 else 'failure',
            )
            for n in range(10, 18)
        ]
        for n in range(11, 18):
            fixture['failedJobs'][n] = []
        result = run_case(**fixture)
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'], [])
        self.assertTrue(
            self.pause_marker(fixture)['description'].startswith(
                'Possible shared CI outage'
            )
        )
        peers = [
            call['options']['run_id']
            for call in result['calls']
            if call['route'] == 'jobs' and call['options']['run_id'] != 201
        ]
        self.assertEqual(peers, list(range(11, 17)))

    def test_retry_waits_fifteen_minutes_after_removal(self) -> None:
        result = run_case(**self.fixture(now='2026-11-13T12:44:59Z'))
        self.assertEqual(result['writes'], [], result)
        result = run_case(**self.fixture(now='2026-11-13T12:45:00Z'))
        self.assertEqual(
            [w['route'] for w in result['writes']],
            ['status', 'enqueue', 'status'],
        )

    def test_manual_unknown_and_active_queue_events_do_not_retry(self) -> None:
        for reason in ('manually_removed', 'merged', 'unknown', None):
            fixture = self.fixture()
            fixture['removals'][0]['repository']['pullRequest'][
                'timelineItems'
            ]['nodes'][0]['reason'] = reason
            result = run_case(**fixture)
            self.assertEqual(result['writes'], [], result)
        fixture = self.fixture()
        fixture['removals'][0]['repository']['pullRequest']['timelineItems'][
            'nodes'
        ] = [{'__typename': 'AddedToMergeQueueEvent'}]
        self.assertEqual(run_case(**fixture)['writes'], [])

    def test_old_future_missing_and_malformed_removal_evidence_cannot_retry(
        self,
    ):
        for change in (
            {'createdAt': '2026-11-13T12:09:00Z'},
            {'createdAt': '2026-11-13T14:00:00Z'},
            {'createdAt': None},
            {'id': None},
            {'beforeCommit': {'oid': 'bad'}},
        ):
            fixture = self.fixture()
            fixture['removals'][0]['repository']['pullRequest'][
                'timelineItems'
            ]['nodes'][0].update(change)
            self.assertEqual(run_case(**fixture)['writes'], [])
        for change in (
            {'headRefOid': OTHER},
            {'baseRefName': 'main'},
            {'number': 8},
        ):
            fixture = self.fixture()
            fixture['removals'][0]['repository']['pullRequest'].update(change)
            result = run_case(**fixture)
            self.assertIn('error', result)
            self.assertEqual(result['writes'], [])

    def test_hold_or_changed_head_prevents_retry(self) -> None:
        for changed in (
            pr(
                labels=[
                    {'name': 'approved'},
                    {'name': 'lgtm'},
                    {'name': 'hold'},
                ]
            ),
            pr(head={'sha': OTHER}),
        ):
            fixture = self.fixture(prs={'7': [pr(), changed]})
            result = run_case(**fixture)
            self.assertEqual(result['writes'], [], result)

    def test_hold_after_reservation_consumes_budget_without_enqueue(
        self,
    ) -> None:
        held = pr(
            labels=[{'name': 'approved'}, {'name': 'lgtm'}, {'name': 'hold'}]
        )
        result = run_case(**self.fixture(prs={'7': [pr(), pr(), held]}))
        self.assertEqual([w['route'] for w in result['writes']], ['status'])
        self.assertEqual(
            result['writes'][0]['options']['context'], 'queue-admission-retry'
        )

    def test_new_removal_after_reservation_prevents_enqueue(self) -> None:
        fixture = self.fixture()
        changed = copy.deepcopy(fixture['removals'][0])
        changed['repository']['pullRequest']['timelineItems']['nodes'][0][
            'reason'
        ] = 'manually_removed'
        fixture['removals'] = [
            fixture['removals'][0],
            fixture['removals'][0],
            changed,
        ]
        result = run_case(**fixture)
        self.assertEqual([w['route'] for w in result['writes']], ['status'])

    def test_failed_retry_reservation_never_enqueues(self) -> None:
        result = run_case(**self.fixture(statusWriteError=True))
        self.assertIn('error', result)
        self.assertFalse(any(w['route'] == 'enqueue' for w in result['writes']))

    def test_ambiguous_enqueue_does_not_restore_retry_budget(self) -> None:
        fixture = self.fixture(enqueueError=True)
        result = run_case(**fixture)
        self.assertIn('error', result)
        self.assertEqual(
            result['writes'][0]['options']['context'], 'queue-admission-retry'
        )
        receipt = dict(result['writes'][0]['options'], id=900)
        result = run_case(
            **self.fixture(statuses=[[receipt, *fixture['statuses'][0]]])
        )
        self.assertEqual(result['writes'], [])

    def test_post_enqueue_head_change_dequeues_retry(self) -> None:
        result = run_case(
            **self.fixture(
                prs={'7': [pr(), pr(), pr(), pr(head={'sha': OTHER})]},
                queues=[queue(), queue(), queue([entry()])],
            )
        )
        self.assertIn('dequeue', [w['route'] for w in result['writes']])

    def test_partial_history_response_cannot_retry(self) -> None:
        fixture = self.fixture()
        fixture['removals'][0]['errors'] = [{'message': 'Partial history'}]
        result = run_case(**fixture)
        self.assertIn('error', result)
        self.assertEqual(result['writes'], [])

    def test_history_api_failure_cannot_retry(self) -> None:
        result = run_case(**self.fixture(removals=[None]))
        self.assertIn('error', result)
        self.assertEqual(result['writes'], [])

    def test_new_verified_workflow_attempt_resets_retry_budget(self) -> None:
        fixture = self.fixture()
        result = run_case(**fixture)
        retry = dict(result['writes'][0]['options'], id=900)
        rerun = admitted_run(run_attempt=2)
        passed = dict(
            fixture['statuses'][0][0], target_url=attempts_url([rerun])
        )
        result = run_case(
            **self.fixture(
                statuses=[[retry, passed, fixture['statuses'][0][1]]],
                runs=[[rerun]],
            )
        )
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'][0]['route'], 'enqueue')


def conversations(
    nodes=None, *, head=HEAD, number=7, total=None, has_next=False, cursor=None
):
    nodes = [] if nodes is None else nodes
    return {
        'repository': {
            'nameWithOwner': 'owner/repo',
            'pullRequest': {
                'id': f'PR_{number}',
                'headRefOid': head,
                'reviewThreads': {
                    'totalCount': len(nodes) if total is None else total,
                    'nodes': nodes,
                    'pageInfo': {'hasNextPage': has_next, 'endCursor': cursor},
                },
            },
        }
    }


class AdmissionDiagnosticsTest(unittest.TestCase):
    def test_stale_queue_head_reports_fresh_admission_needed(self):
        result = run_case(
            prs={'7': [pr(head={'sha': OTHER})]},
            queues=[queue([entry()])],
        )
        self.assertNotIn('error', result)
        self.assertEqual(
            result['diagnostics'][-1]['description'],
            'PR head changed; awaiting fresh admission.',
        )

    def test_other_branch_pass_preserves_diagnostic_and_queue_cleanup(self):
        for queued in [False, True]:
            with self.subTest(queued=queued):
                result = run_case(
                    prs={'7': [pr(branch='release-2.18')]},
                    queues=[queue([entry()] if queued else [])],
                )
                self.assertNotIn('error', result)
                self.assertEqual(result['diagnostics'], [])
                self.assertEqual(
                    [write['route'] for write in result['writes']],
                    ['status', 'dequeue'] if queued else [],
                )

    def test_review_decision_defers_new_admission_before_ci(self):
        for branch in ('main', 'release-2.18'):
            requested = {
                'id': 'PR_7',
                'headRefOid': HEAD,
                'baseRefName': branch,
                'reviewDecision': 'CHANGES_REQUESTED',
            }
            with self.subTest(branch=branch):
                result = run_case(branch=branch, reviewSnapshots=[requested])
                self.assertNotIn('error', result)
                self.assertEqual(result['writes'], [])
                self.assertFalse(
                    {'statuses', 'runs', 'conversations', 'dependency-check'}
                    & {call['route'] for call in result['calls']}
                )
                self.assertIn(
                    'changes requested',
                    result['diagnostics'][-1]['description'].lower(),
                )

    def test_stale_or_unknown_review_decision_uses_normal_admission(self):
        requested = {
            'id': 'PR_7',
            'headRefOid': HEAD,
            'baseRefName': 'master',
            'reviewDecision': 'CHANGES_REQUESTED',
        }
        for change in (
            {'headRefOid': OTHER},
            {'id': 'PR_8'},
            {'baseRefName': 'release-2.18'},
            {'reviewDecision': None},
            {'reviewDecision': 'REVIEW_REQUIRED'},
            {'reviewDecision': 'APPROVED'},
        ):
            with self.subTest(change=change):
                result = run_case(reviewSnapshots=[{**requested, **change}])
                self.assertNotIn('error', result)
                self.assertIn('enqueue', [w['route'] for w in result['writes']])

    def test_review_changed_during_admission_preserves_retry_budget(self):
        initial = {
            'id': 'PR_7',
            'headRefOid': HEAD,
            'baseRefName': 'master',
            'reviewDecision': 'APPROVED',
        }
        result = run_case(
            reviewSnapshots=[
                initial,
                {**initial, 'reviewDecision': 'CHANGES_REQUESTED'},
            ]
        )
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'], [])
        self.assertIn(
            'changes requested',
            result['diagnostics'][-1]['description'].lower(),
        )

    def test_changes_requested_does_not_remove_an_existing_member(self):
        result = run_case(
            queues=[queue([entry()])],
            reviewSnapshots=[
                {
                    'id': 'PR_7',
                    'headRefOid': HEAD,
                    'baseRefName': 'master',
                    'reviewDecision': 'CHANGES_REQUESTED',
                }
            ],
        )
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'], [])
        self.assertEqual(result['diagnostics'][-1]['state'], 'success')

    def test_unresolved_conversations_explain_blocker_without_enqueue(self):
        result = run_case(
            conversations=[
                conversations(
                    [
                        {'isResolved': False},
                        {'isResolved': True},
                        {'isResolved': False},
                    ]
                )
            ]
        )
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'], [])
        self.assertEqual(len(result['diagnostics']), 1)
        diagnostic = result['diagnostics'][0]
        self.assertEqual(diagnostic['state'], 'pending')
        self.assertEqual(diagnostic['sha'], HEAD)
        self.assertEqual(
            diagnostic['description'],
            'Waiting for 2 unresolved review conversations.',
        )

    def test_resolved_conversations_transition_to_queued(self) -> None:
        for branch in ('main', 'release-2.18'):
            with self.subTest(branch=branch):
                result = run_case(
                    branch=branch,
                    conversations=[conversations([{'isResolved': True}])],
                )
                self.assertNotIn('error', result)
                policy_reads = [
                    call['options']['branch']
                    for call in result['calls']
                    if call['route'] == 'review-policy'
                ]
                self.assertTrue(policy_reads)
                self.assertEqual(set(policy_reads), {f'refs/heads/{branch}'})
                self.assertEqual(result['writes'][0]['route'], 'enqueue')
                self.assertEqual(result['diagnostics'][-1]['state'], 'success')
                self.assertEqual(
                    result['diagnostics'][-1]['description'],
                    'Queued; awaiting merge-group checks.',
                )

    def test_healthy_queue_fast_path_updates_previously_blocked_status(self):
        result = run_case('sweep', queues=[queue([entry()])], listed=[pr()])
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'], [])
        self.assertEqual(result['diagnostics'][-1]['state'], 'success')
        self.assertEqual(
            result['diagnostics'][-1]['description'],
            'Queued; awaiting merge-group checks.',
        )

    def test_later_conversation_page_is_checked(self):
        result = run_case(
            conversations=[
                conversations(
                    [{'isResolved': True}] * 100,
                    total=101,
                    has_next=True,
                    cursor='page1',
                ),
                conversations([{'isResolved': False}], total=101),
            ]
        )
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'], [])
        self.assertEqual(
            result['diagnostics'][-1]['description'],
            'Waiting for 1 unresolved review conversation.',
        )
        requests = [
            call for call in result['calls'] if call['route'] == 'conversations'
        ]
        self.assertEqual(requests[1]['options']['cursor'], 'page1')

    def test_incomplete_or_malformed_conversations_never_enqueue(self):
        malformed = conversations([{'isResolved': 'false'}])
        missing_count = conversations()
        del missing_count['repository']['pullRequest']['reviewThreads'][
            'totalCount'
        ]
        for pages in [
            [conversations([], total=1)],
            [malformed],
            [missing_count],
            [conversations([], has_next=True)],
            [
                conversations(
                    [{'isResolved': True}] * 100,
                    total=300,
                    has_next=True,
                    cursor='same',
                )
            ],
            [conversations([], total=1000)],
        ]:
            with self.subTest(pages=pages):
                result = run_case(conversations=pages)
                self.assertIn('error', result)
                self.assertFalse(
                    any(
                        write['route'] == 'enqueue'
                        for write in result['writes']
                    )
                )

    def test_conversation_head_mismatch_never_enqueues(self):
        result = run_case(conversations=[conversations(head=OTHER)])
        self.assertIn('error', result)
        self.assertFalse(
            any(write['route'] == 'enqueue' for write in result['writes'])
        )

    def test_conversation_rule_absence_does_not_add_requirement(self):
        result = run_case(
            rules=[[{'type': 'merge_queue'}]],
            classicPolicy=False,
            conversations=[conversations([{'isResolved': False}])],
        )
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'][0]['route'], 'enqueue')
        self.assertFalse(
            any(call['route'] == 'conversations' for call in result['calls'])
        )

    def test_classic_branch_protection_also_requires_resolution(self):
        result = run_case(
            rules=[
                [
                    {'type': 'merge_queue'},
                    {
                        'type': 'pull_request',
                        'parameters': {
                            'required_review_thread_resolution': False
                        },
                    },
                ]
            ],
            classicPolicy=True,
            conversations=[conversations([{'isResolved': False}])],
        )
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'], [])
        self.assertEqual(
            result['diagnostics'][-1]['description'],
            'Waiting for 1 unresolved review conversation.',
        )

    def test_ruleset_requirement_applies_without_classic_protection(self):
        result = run_case(
            classicPolicy=None,
            conversations=[conversations([{'isResolved': False}])],
        )
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'], [])
        self.assertEqual(
            result['diagnostics'][-1]['description'],
            'Waiting for 1 unresolved review conversation.',
        )

    def test_no_classic_or_ruleset_requirement_allows_unresolved_threads(self):
        result = run_case(
            rules=[[{'type': 'merge_queue'}]],
            classicPolicy=None,
            conversations=[conversations([{'isResolved': False}])],
        )
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'][0]['route'], 'enqueue')
        self.assertFalse(
            any(call['route'] == 'conversations' for call in result['calls'])
        )

    def test_unreadable_review_policy_fails_closed(self):
        for policy in [
            None,
            {'repository': {'nameWithOwner': 'owner/repo', 'ref': None}},
            {
                'repository': {
                    'nameWithOwner': 'owner/repo',
                    'ref': {
                        'name': 'master',
                        'refUpdateRule': {},
                    },
                }
            },
            {
                'repository': {
                    'nameWithOwner': 'owner/repo',
                    'ref': {
                        'name': 'different-branch',
                        'refUpdateRule': None,
                    },
                }
            },
        ]:
            with self.subTest(policy=policy):
                result = run_case(reviewPolicies=[policy])
                self.assertIn('error', result)
                self.assertFalse(
                    any(
                        write['route'] == 'enqueue'
                        for write in result['writes']
                    )
                )

    def test_identical_blocker_status_is_not_republished(self):
        pages = [conversations([{'isResolved': False}])]
        first = run_case(conversations=pages)
        self.assertEqual(len(first['diagnostics']), 1)
        result = run_case(
            conversations=pages, diagnosticStatuses=first['diagnostics']
        )
        self.assertNotIn('error', result)
        self.assertEqual(result['diagnostics'], [])
        self.assertEqual(result['writes'], [])

    def test_changed_state_or_target_republishes_blocker(self):
        pages = [conversations([{'isResolved': False}])]
        first = run_case(conversations=pages)['diagnostics'][0]
        for change in [
            {'state': 'success'},
            {'target_url': 'https://old.example'},
        ]:
            with self.subTest(change=change):
                result = run_case(
                    conversations=pages,
                    diagnosticStatuses=[{**first, **change}],
                )
                self.assertNotIn('error', result)
                self.assertEqual(result['diagnostics'], [first])

    def test_combined_enqueue_blocker_is_truncated(self):
        result = run_case(
            enqueueError=[
                {
                    'type': 'UNPROCESSABLE',
                    'path': ['enqueuePullRequest'],
                    'message': message,
                }
                for message in [
                    'All comments must be resolved.',
                    'Required status check DCO is pending.',
                    'Pull request is not mergeable.',
                ]
            ]
        )
        description = (
            'Waiting for unresolved review conversations. '
            'Waiting for required GitHub checks; see PR checks. '
            'GitHub reports the PR is not mergeable; see PR merge requirements.'
        )
        self.assertNotIn('error', result)
        self.assertGreater(len(description), 140)
        self.assertEqual(
            result['diagnostics'][-1]['description'], description[:140]
        )

    def test_known_enqueue_rejection_is_pending_without_shared_failure(self):
        result = run_case(
            enqueueError=[
                {
                    'type': 'UNPROCESSABLE',
                    'path': ['enqueuePullRequest'],
                    'message': 'Pull request All comments must be resolved.',
                }
            ]
        )
        self.assertNotIn('error', result)
        self.assertEqual(result['diagnostics'][-1]['state'], 'pending')
        self.assertIn(
            'review conversation',
            result['diagnostics'][-1]['description'].lower(),
        )
        self.assertFalse(
            any(write['route'] == 'dequeue' for write in result['writes'])
        )

    def test_workflow_permission_refusal_backs_off_with_saturated_diagnostics(
        self,
    ):
        refusal = {
            'type': 'UNPROCESSABLE',
            'path': ['enqueuePullRequest'],
            'message': 'Pull request refusing to allow a GitHub App to create or update '
            'workflow `.github/workflows/ci.yml` without `workflows` permission',
        }
        rejected = run_case(enqueueError=[refusal], diagnosticWriteError=True)
        self.assertNotIn('error', rejected, rejected)
        self.assertEqual(
            [w['route'] for w in rejected['writes']], ['enqueue', 'status']
        )
        receipt = rejected['writes'][1]['options']
        self.assertEqual(receipt['context'], 'queue-admission-workflow-blocker')
        marker = {
            'context': receipt['context'],
            'description': receipt['description'],
            'targetUrl': receipt['target_url'],
            'state': receipt['state'].upper(),
            'createdAt': '2026-11-13T12:01:00Z',
            'creator': {'__typename': 'Bot', 'login': 'github-actions'},
        }
        for now, override, base, oid, gate, expected in [
            ('13:00:59', {}, BASE, HEAD, 'SUCCESS', False),
            ('13:01:00', {}, BASE, HEAD, 'SUCCESS', True),
            ('12:11:00', {}, OTHER, HEAD, 'SUCCESS', True),
            ('12:11:00', {}, BASE, OTHER, 'SUCCESS', True),
            ('12:11:00', {}, BASE, HEAD, 'FAILURE', True),
            (
                '12:11:00',
                {'creator': {'__typename': 'User', 'login': 'other'}},
                BASE,
                HEAD,
                'SUCCESS',
                True,
            ),
        ]:
            with self.subTest(
                now=now, override=override, base=base, oid=oid, gate=gate
            ):
                review = {
                    'id': 'PR_7',
                    'baseRefName': 'master',
                    'headRefOid': HEAD,
                    'commits': {
                        'nodes': [
                            {
                                'commit': {
                                    'oid': oid,
                                    'status': {
                                        'blocker': {**marker, **override},
                                        'gate': {'state': gate},
                                    },
                                }
                            }
                        ]
                    },
                }
                later = run_case(
                    reviewSnapshots=[review],
                    queues=[queue(base=base)],
                    diagnosticStatuses=[
                        {
                            'context': 'merge-queue-admission',
                            'state': 'success',
                            'description': 'Queued; awaiting merge-group checks.',
                        }
                    ],
                    now='2026-11-13T' + now + 'Z',
                )
                self.assertNotIn('error', later, later)
                self.assertEqual(
                    any(w['route'] == 'enqueue' for w in later['writes']),
                    expected,
                )
                if not expected:
                    self.assertFalse(
                        any(
                            c['route'] in ('statuses', 'runs')
                            for c in later['calls']
                        )
                    )
                    self.assertEqual(
                        [d['state'] for d in later['diagnostics']], ['pending']
                    )
                    pending = later['diagnostics'][0]
                    self.assertIn(
                        'workflows permission', pending['description']
                    )
                    commit = review['commits']['nodes'][0]['commit']
                    commit.update(__typename='Commit')
                    commit['status']['context'] = {
                        'context': pending['context'],
                        'state': 'PENDING',
                        'description': pending['description'],
                        'targetUrl': pending['target_url'],
                    }
                    repeat = run_case(
                        reviewSnapshots=[review],
                        queues=[queue(base=base)],
                        now='2026-11-13T' + now + 'Z',
                    )
                    self.assertNotIn('error', repeat)
                    self.assertEqual(repeat['writes'], [])
                    self.assertEqual(repeat['diagnostics'], [])
                    self.assertNotIn(
                        'diagnostic-read', [c['route'] for c in repeat['calls']]
                    )

    def test_optional_receipt_write_failure_still_reports_permission_blocker(
        self,
    ):
        result = run_case(
            enqueueError=[
                {
                    'type': 'FORBIDDEN',
                    'path': ['enqueuePullRequest'],
                    'message': 'Pull request refusing to allow a GitHub App to create or update '
                    'workflow `.github/workflows/ci.yml` without `workflows` permission',
                }
            ],
            statusWriteError=True,
        )
        self.assertNotIn('error', result, result)
        self.assertIn(
            'workflows permission', result['diagnostics'][-1]['description']
        )

    def test_partial_queue_snapshot_retries_only_optional_review_fields(self):
        for partial in [False, True]:
            for field, expected in [('review', True), ('mergeQueue', False)]:
                with self.subTest(partial=partial, field=field):
                    result = run_case(
                        graphqlPartial=partial,
                        queueGraphQLErrors=[
                            {
                                'path': ['repository', field],
                                'message': 'unavailable',
                            },
                        ],
                    )
                    self.assertEqual('error' not in result, expected, result)
                    self.assertEqual(
                        any(w['route'] == 'enqueue' for w in result['writes']),
                        expected,
                    )

    def test_unknown_enqueue_failure_is_not_hidden(self):
        result = run_case(enqueueError=True)
        self.assertIn('error', result)
        self.assertNotEqual(result['diagnostics'][-1]['state'], 'success')

    def test_diagnostic_write_failure_does_not_revoke_queue_member(self):
        result = run_case(queues=[queue([entry()])], diagnosticWriteError=True)
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'], [])

    def test_diagnostic_failure_does_not_prevent_initial_enqueue(self):
        result = run_case(diagnosticWriteError=True)
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'][0]['route'], 'enqueue')

    def test_incomplete_enqueue_response_cannot_report_queued(self):
        result = run_case(enqueueResponse=None)
        self.assertIn('Incomplete enqueue response', result['error'])
        self.assertFalse(
            any(d['state'] == 'success' for d in result['diagnostics'])
        )

    def test_known_required_check_and_conflict_rejections_are_waiting(self):
        for message in [
            'Required status check DCO is pending.',
            'Pull request is not mergeable.',
        ]:
            with self.subTest(message=message):
                result = run_case(
                    enqueueError=[
                        {
                            'type': 'UNPROCESSABLE',
                            'path': ['enqueuePullRequest'],
                            'message': message,
                        }
                    ]
                )
                self.assertNotIn('error', result)
                self.assertEqual(result['diagnostics'][-1]['state'], 'pending')

    def test_unknown_policy_rejection_is_not_hidden(self):
        result = run_case(
            enqueueError=[
                {
                    'type': 'UNPROCESSABLE',
                    'path': ['enqueuePullRequest'],
                    'message': 'An unexpected policy was rejected.',
                }
            ]
        )
        self.assertIn('Enqueue rejected', result['error'])

    def test_known_rejection_with_ambiguous_membership_still_fails_closed(self):
        result = run_case(
            queues=[queue(), queue(), None],
            enqueueError=[
                {
                    'type': 'UNPROCESSABLE',
                    'path': ['enqueuePullRequest'],
                    'message': 'Pull request All comments must be resolved.',
                }
            ],
        )
        self.assertIn('error', result)
        self.assertIn('dequeue', [write['route'] for write in result['writes']])

    def test_ci_wait_has_separate_pending_diagnostic(self):
        result = run_case(statuses=[[]])
        self.assertNotIn('error', result)
        self.assertEqual(result['writes'], [])
        self.assertEqual(result['diagnostics'][-1]['state'], 'pending')
        self.assertEqual(
            result['diagnostics'][-1]['description'],
            'Waiting for current-head CI or eligible queue retry.',
        )


if __name__ == '__main__':
    unittest.main()
