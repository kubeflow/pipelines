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
"""Guard the trusted queue admission workflow boundary."""

import json
import re
import unittest
from pathlib import Path
from typing import Any

import yaml
from artifact_workflow_test_support import evaluate, render

ROOT = Path(__file__).resolve().parents[3]


class AdmissionWorkflowTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.workflow = yaml.load(
            (ROOT / '.github/workflows/ci-checks.yml').read_text(),
            Loader=yaml.BaseLoader,
        )
        cls.caller = cls.workflow['jobs']['queue_admission']
        cls.writer = yaml.load(
            (ROOT / '.github/workflows/merge-queue-admission.yml').read_text(),
            Loader=yaml.BaseLoader,
        )
        cls.job = cls.writer['jobs']['reconcile']

    def test_scheduled_status_recovery_is_independent_of_admission(
        self,
    ) -> None:
        def workflow(name: str) -> dict[str, Any]:
            return yaml.load(
                (ROOT / '.github/workflows' / name).read_text(),
                Loader=yaml.BaseLoader,
            )

        recovery = workflow('queue-status-recovery.yml')
        self.assertEqual(set(recovery['on']), {'workflow_call'})
        discover = recovery['jobs']['discover']
        publish = recovery['jobs']['publish']
        for caller in (self.workflow, workflow('merge-queue-recovery.yml')):
            job = caller['jobs']['queue_status_recovery']
            self.assertEqual(
                job['uses'], './.github/workflows/queue-status-recovery.yml'
            )
            self.assertEqual(job['if'], "github.event_name == 'schedule'")
            self.assertNotIn('needs', job)
            self.assertNotIn('concurrency', job)
            self.assertEqual(job['permissions'], publish['permissions'])
        self.assertIn('github.event.repository.default_branch', discover['if'])
        self.assertEqual(set(discover['permissions'].values()), {'read'})
        self.assertEqual(publish['needs'], 'discover')
        reconcile = next(
            step
            for step in publish['steps']
            if 'reconcile(' in step.get('with', {}).get('script', '')
        )
        self.assertEqual(reconcile.get('if'), 'always() && !cancelled()')
        self.assertEqual(publish['strategy']['fail-fast'], 'false')
        event = self.workflow['jobs']['check_merge_group_status']['concurrency']
        self.assertEqual(
            publish['concurrency']['group'],
            event['group'].replace(
                'github.event.workflow_run.head_sha', 'matrix.candidate.head'
            ),
        )
        self.assertEqual(publish['concurrency']['cancel-in-progress'], 'false')
        self.assertEqual(
            [k for k, v in publish['permissions'].items() if v == 'write'],
            ['statuses'],
        )
        for job in (discover, publish):
            self.assertEqual(
                job['steps'][0]['with']['ref'], '${{ github.workflow_sha }}'
            )
            self.assertEqual(
                job['steps'][0]['with']['persist-credentials'], 'false'
            )

    def test_queue_writer_only_runs_through_trusted_local_workflow_call(self):
        self.assertEqual(
            self.caller['uses'], './.github/workflows/merge-queue-admission.yml'
        )
        self.assertEqual(set(self.writer['on']), {'workflow_call'})
        self.assertEqual(self.writer['permissions'], {})
        self.assertEqual(self.caller['permissions'], self.job['permissions'])
        self.assertNotIn('secrets', self.caller)

    def test_completion_bursts_coalesce_before_waiting_for_writer(self):
        concurrency = self.caller['concurrency']
        self.assertNotIn('queue', concurrency)
        self.assertEqual(concurrency['cancel-in-progress'], 'false')

        def group(
            run,
            event='workflow_run',
            sha='abc',
            repo='1',
            origin='pull_request',
            prs=('7',),
            branch='topic',
        ):
            return render(
                concurrency['group'],
                {
                    'github': {
                        'event_name': event,
                        'run_id': run,
                        'event': {
                            'workflow_run': {
                                'event': origin,
                                'pull_requests': [{'number': n} for n in prs],
                                'head_branch': branch,
                                'head_repository': {'id': repo},
                                'head_sha': sha,
                            }
                        },
                    }
                },
            )

        self.assertEqual(group('1'), group('2'))
        self.assertNotEqual(group('1'), 'merge-queue-admission')
        self.assertNotEqual(group('1'), group('2', sha='def'))
        self.assertNotEqual(group('1'), group('2', repo='2'))
        self.assertNotEqual(group('1'), group('2', prs=('8',)))
        self.assertNotEqual(group('1'), group('2', prs=('7', '8')))
        self.assertNotEqual(group('1'), group('2', prs=()))
        self.assertEqual(group('1', prs=()), group('2', prs=()))
        self.assertNotEqual(
            group('1', prs=()), group('2', prs=(), branch='other')
        )
        for origin in ('merge_group', 'workflow_dispatch'):
            self.assertEqual(
                group('1', origin=origin), group('2', origin=origin, prs=())
            )
        self.assertEqual(
            group('1', origin='merge_group'),
            group('2', origin='workflow_dispatch'),
        )
        for event in ('schedule', 'pull_request_target'):
            self.assertNotEqual(group('1', event), group('2', event))

    def test_checkout_defaults_only_for_matching_merged_revision(self):
        step = self.job['steps'][0]
        self.assertTrue(step['uses'].startswith('actions/checkout@'))
        checkout = step['with']
        self.assertEqual(set(checkout), {'ref', 'persist-credentials'})
        self.assertEqual(checkout['persist-credentials'], 'false')

        def checkout_ref(event, action='', merged=False, sha='trusted'):
            return render(
                checkout['ref'],
                {
                    'github': {
                        'event_name': event,
                        'sha': sha,
                        'workflow_sha': 'trusted',
                        'event': {
                            'action': action,
                            'pull_request': {
                                'merged': merged,
                                'head': {'sha': 'fork'},
                                'merge_commit_sha': sha,
                            },
                        },
                    }
                },
            )

        target = 'pull_request_target'
        self.assertEqual(checkout_ref(target, 'closed', True), '')
        self.assertEqual(
            checkout_ref(target, 'closed', True, 'other'), 'trusted'
        )
        self.assertEqual(checkout_ref(target, 'closed'), 'trusted')
        self.assertEqual(checkout_ref(target, 'opened'), 'trusted')
        self.assertEqual(checkout_ref('schedule'), 'trusted')
        self.assertEqual(checkout_ref('workflow_run', 'completed'), 'trusted')

    def test_default_branch_activation_retains_trusted_policy_guard(self):
        policy = json.loads(
            (ROOT / '.github/merge-queue-policy.json').read_text()
        )
        self.assertEqual(
            policy,
            {
                'version': 1,
                'enabled_branches': ['~DEFAULT_BRANCH', 'release-2.18'],
            },
        )
        steps = self.job['steps']
        self.assertEqual(steps[1]['id'], 'policy')
        for step in steps[2:]:
            self.assertEqual(
                step['if'], "steps.policy.outputs.enabled == 'true'"
            )
        self.assertNotIn('secrets.', json.dumps(self.job))
        self.assertNotIn('create-github-app-token', json.dumps(self.job))

    def test_builtin_token_owns_queue_dispatch_and_status_publication(self):
        self.assertEqual(
            self.job['permissions'],
            {
                'contents': 'write',
                'pull-requests': 'write',
                'actions': 'write',
                'statuses': 'write',
                'checks': 'read',
            },
        )
        script = self.job['steps'][-1]['with']['script']
        self.assertIn('await reconcileQueue({github, context, core})', script)
        self.assertNotIn('authorization', script)
        publisher = self.workflow['jobs']['check_merge_group_status']
        self.assertIn(
            "github.event.workflow_run.event == 'workflow_dispatch'",
            publisher['if'],
        )
        self.assertIn("'gh-readonly-queue/master/'", publisher['if'])
        self.assertIn("'gh-readonly-queue/main/'", publisher['if'])

    def test_scheduled_recovery_shares_serial_writer_and_needs_no_event(self):
        recovery = yaml.load(
            (ROOT / '.github/workflows/merge-queue-recovery.yml').read_text(),
            Loader=yaml.BaseLoader,
        )
        self.assertEqual(recovery['on']['schedule'], [{'cron': '*/5 * * * *'}])
        job = recovery['jobs']['queue_recovery']
        for writer_job in (job, self.job):
            self.assertEqual(writer_job['concurrency'].get('queue'), 'max')
        writer = job['concurrency']['group']
        self.assertEqual(job['concurrency']['cancel-in-progress'], 'false')
        self.assertEqual(writer, 'merge-queue-admission')
        group = self.job['concurrency']['group']

        def group_for(event_name, origin='', branch='', sha=''):
            return render(
                group,
                {
                    'github': {
                        'event_name': event_name,
                        'event': {
                            'workflow_run': {
                                'event': origin,
                                'head_sha': sha,
                                'head_branch': branch,
                            }
                        },
                    }
                },
            )

        for event_name, origin in [
            ('schedule', ''),
            ('pull_request_target', ''),
            ('workflow_run', 'pull_request'),
        ]:
            self.assertEqual(group_for(event_name, origin), writer)
        for base in ['main', 'release-2.18']:
            ref = f'gh-readonly-queue/{base}/pr-7-abcdef'
            first = group_for('workflow_run', 'merge_group', ref, 'a' * 40)
            duplicate = group_for(
                'workflow_run', 'workflow_dispatch', ref, 'a' * 40
            )
            rebuilt = group_for('workflow_run', 'merge_group', ref, 'b' * 40)
            self.assertNotEqual(first, writer)
            self.assertEqual(duplicate, first)
            self.assertNotEqual(rebuilt, first)
        self.assertNotIn('needs', job)
        self.assertEqual(job['permissions'], self.job['permissions'])
        self.assertEqual(
            job['steps'][0]['with']['ref'], '${{ github.workflow_sha }}'
        )
        self.assertIn(
            "queueOnly: context.eventName === 'schedule'",
            job['steps'][-1]['with']['script'],
        )
        self.assertIn('github.event.repository.default_branch', job['if'])
        self.assertEqual(
            set(recovery['on']['workflow_dispatch']['inputs']),
            {'pr_number', 'head_sha'},
        )

    def test_verified_publisher_wakes_admission_with_accounting(self) -> None:
        jobs = yaml.load(
            (ROOT / '.github/workflows/ci-publish-status.yml').read_text(),
            Loader=yaml.BaseLoader,
        )['jobs']
        publisher = jobs['publish']
        wake = jobs['wake_admission']
        self.assertEqual(publisher['permissions']['actions'], 'read')
        self.assertEqual(wake['needs'], 'publish')
        for step in wake['steps']:
            self.assertEqual(step['continue-on-error'], 'true')
        self.assertEqual(wake['steps'][0]['id'], 'checkout')
        self.assertEqual(
            wake['steps'][1]['if'], "steps.checkout.outcome == 'success'"
        )
        for name in ('pr_number', 'head_sha'):
            self.assertEqual(
                publisher['outputs'][name],
                '${{ steps.finalize.outputs.' + name + ' }}',
            )
            self.assertIn('needs.publish.outputs.' + name, wake['if'])
            self.assertEqual(
                wake['steps'][-1]['env']['CI_' + name.upper()],
                '${{ needs.publish.outputs.' + name + ' }}',
            )
        self.assertEqual(
            wake['permissions'], {'actions': 'write', 'contents': 'read'}
        )
        self.assertNotIn(
            'wakeAdmission(', publisher['steps'][-1]['with']['script']
        )
        checkout = wake['steps'][0]['with']
        self.assertEqual(checkout['ref'], '${{ github.workflow_sha }}')
        self.assertEqual(checkout['persist-credentials'], 'false')

    def test_queue_writer_filters_completion_events_before_runner_start(self):
        upstream = 'kubeflow/pipelines'
        queue_ref = 'gh-readonly-queue/release-2.18/pr-7-abc'
        for event, action, branch, repo, expected in [
            ('pull_request', 'completed', 'feature', 'fork/repo', True),
            ('merge_group', 'completed', queue_ref, upstream, True),
            ('workflow_dispatch', 'completed', queue_ref, upstream, True),
            ('merge_group', 'in_progress', queue_ref, upstream, False),
            ('merge_group', 'completed', queue_ref, 'fork/repo', False),
            ('workflow_dispatch', 'completed', 'main', upstream, False),
            ('workflow_dispatch', 'completed', queue_ref, 'fork/repo', False),
            (
                'workflow_dispatch',
                'completed',
                'gh-readonly-queue/dev/pr-7-abc',
                upstream,
                False,
            ),
        ]:
            with self.subTest(
                event=event, action=action, branch=branch, repo=repo
            ):
                github = {
                    'repository': upstream,
                    'event_name': 'workflow_run',
                    'event': {
                        'action': action,
                        'workflow_run': {
                            'event': event,
                            'head_branch': branch,
                            'head_repository': {'full_name': repo},
                        },
                    },
                }
                self.assertEqual(
                    evaluate(
                        self.caller['if'],
                        {'github': github},
                        {'always': lambda: True, 'cancelled': lambda: False},
                    ),
                    expected,
                )

    def test_revocation_events_and_sweep_do_not_deadlock_ci(self):
        events = self.workflow['on']['pull_request_target']['types']
        for event in [
            'labeled',
            'unlabeled',
            'synchronize',
            'edited',
            'closed',
            'ready_for_review',
            'converted_to_draft',
        ]:
            self.assertIn(event, events)
        self.assertIn('schedule', self.workflow['on'])
        self.assertNotIn('needs', self.caller)
        self.assertEqual(self.job['concurrency']['cancel-in-progress'], 'false')
        self.assertIn('always()', self.caller['if'])
        self.assertIn("github.event.action == 'completed'", self.caller['if'])
        checker = (
            ROOT / '.github/resources/scripts/ci_check_runs.js'
        ).read_text()
        pattern = re.search(r'const EXCLUDED = /(.+)/;', checker).group(1)
        self.assertIsNotNone(re.fullmatch(pattern, 'queue_admission'))
        self.assertIsNone(re.fullmatch(pattern, 'queue_admission_unrelated'))
        publisher = yaml.load(
            (ROOT / '.github/workflows/ci-publish-status.yml').read_text(),
            Loader=yaml.BaseLoader,
        )['jobs']['publish']
        for job, function in [
            (publisher, 'finalize'),
            (
                self.workflow['jobs']['recover_merged_release'],
                'finalizeMergedRecovery',
            ),
        ]:
            finalizer = job['steps'][-1]
            self.assertIn(function + '({github', finalizer['with']['script'])
            self.assertFalse(
                any(step.get('id') == 'poll' for step in job['steps'])
            )


if __name__ == '__main__':
    unittest.main()
