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
"""Regression coverage for the scheduled, base-only Argo updater."""

import unittest
from pathlib import Path
from unittest import mock

import argo_dependabot as bot
import yaml

ROOT = Path(__file__).resolve().parents[3]


def proposal() -> dict:
    return {
        'number': 10,
        'state': 'open',
        'draft': False,
        'labels': [],
        'user': {'login': 'dependabot[bot]'},
        'base': {'ref': 'main', 'sha': 'base'},
        'head': {
            'ref': 'dependabot/docker/argo-images-123',
            'sha': 'original',
            'repo': {'full_name': bot.REPO},
        },
    }


def comparison(tag: str = 'v4.2.0') -> dict:
    return {
        'ahead_by': 1,
        'commits': [
            {
                'author': {'login': 'dependabot[bot]'},
                'commit': {'verification': {'verified': True}},
            }
        ],
        'files': [
            {
                'filename': bot.DEPLOYMENT,
                'status': 'modified',
                'patch': '- image: quay.io/argoproj/workflow-controller:v4.1.7\n'
                f'+ image: quay.io/argoproj/workflow-controller:{tag}',
            }
        ],
    }


class ArgoDependabotTest(unittest.TestCase):
    def test_only_trusted_base_checkouts_and_no_approval_permissions(
        self,
    ) -> None:
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/argo-dependabot.yml').read_text()
        )
        self.assertEqual(set(workflow[True]), {'schedule', 'workflow_dispatch'})
        job = workflow['jobs']['synchronize']
        self.assertEqual(
            job['strategy']['matrix']['base'], ['main', 'release-2.18']
        )
        self.assertIn("github.ref == 'refs/heads/main'", job['if'])
        self.assertEqual(
            job['permissions'],
            {'actions': 'read', 'pull-requests': 'read', 'contents': 'write'},
        )
        checkouts = [
            s['with']
            for s in job['steps']
            if s.get('uses', '').startswith('actions/checkout@')
        ]
        self.assertEqual(
            [s['ref'] for s in checkouts],
            ['${{ matrix.base }}', '${{ github.workflow_sha }}'],
        )
        self.assertTrue(
            all(s['persist-credentials'] is False for s in checkouts)
        )

    def test_skip_untrusted_held_and_stale_prs(self) -> None:
        pr = proposal()
        self.assertTrue(bot.eligible(pr, 'main', 'base'))
        for change in [
            {'state': 'closed'},
            {'draft': True},
            {'labels': [{'name': 'do-not-merge/hold'}]},
            {'user': {'login': 'other'}},
            {'base': {'sha': 'stale', 'ref': 'main'}},
            {'head': dict(pr['head'], repo={'full_name': 'fork/project'})},
            {'head': dict(pr['head'], ref='main')},
        ]:
            self.assertFalse(bot.eligible(pr | change, 'main', 'base'))

    def test_only_stable_forward_patch_or_minor(self) -> None:
        for tag in ('v4.1.8', 'v4.2.0'):
            self.assertEqual(bot.candidate(comparison(tag), 'v4.1.7'), tag)
        for tag in (
            'v4.1.7',
            'v3.7.18',
            'v4.1.6',
            'v4.2.0-rc.1',
            'v5.0.0',
            'latest',
        ):
            self.assertIsNone(bot.candidate(comparison(tag), 'v4.1.7'))
        data = comparison()
        data['files'] = [
            {
                'filename': 'go.mod',
                'status': 'modified',
                'patch': '+ github.com/argoproj/argo-workflows/v4 v4.2.0',
            }
        ]
        self.assertEqual(bot.candidate(data, 'v4.1.7'), 'v4.2.0')
        data['files'].append({'filename': '.github/workflows/run.yml'})
        self.assertIsNone(bot.candidate(data, 'v4.1.7'))
        data = comparison()
        data['commits'][0]['commit']['verification']['verified'] = False
        self.assertIsNone(bot.candidate(data, 'v4.1.7'))

    def test_unexpected_paths_and_drift_stop_publication(self) -> None:
        path = str(bot.VERSION)
        tree = {
            'truncated': False,
            'tree': [{'path': path, 'mode': '100644', 'sha': 'other'}],
        }
        for paths in [path + '\n.github/workflows/ci.yml', path]:
            with (
                mock.patch.object(bot, 'run', return_value=paths),
                self.assertRaises(ValueError),
            ):
                bot.additions(tree, 'v4.2.0', 'v4.1.7', set())

    def test_partial_image_proposals_require_exact_blob(self) -> None:
        path = str(bot.VERSION)
        deployment = bot.DEPLOYMENT
        tree = {
            'truncated': False,
            'tree': [
                {'path': path, 'mode': '100644', 'sha': 'base'},
                {'path': deployment, 'mode': '100644', 'sha': 'proposal'},
            ],
        }

        def command(*args: str) -> str:
            return {
                'diff': path + '\n' + deployment,
                'hash-object': 'updated',
                'rev-parse': 'base',
            }[args[1]]

        original = (
            b'image: quay.io/argoproj/workflow-controller:v4.1.7\n'
            b'  - quay.io/argoproj/argoexec:v4.1.7\n'
        )
        for image in ('workflow-controller', 'argoexec', 'unexpected'):
            data = comparison('v4.1.8')
            change = data['files'][0]
            change['patch'] = change['patch'].replace(
                'workflow-controller', image
            )
            if image != 'unexpected':
                self.assertEqual(bot.candidate(data, 'v4.1.7'), 'v4.1.8')
            expected = original.replace(
                f'{image}:v4.1.7'.encode(), f'{image}:v4.1.8'.encode()
            )

            def git(*args: list[str], **kwargs: bytes) -> bytes:
                if args[0][1] == 'show':
                    return original
                return b'proposal' if kwargs['input'] == expected else b'other'

            with (
                self.subTest(image=image),
                mock.patch.object(bot, 'run', side_effect=command),
                mock.patch.object(
                    bot.subprocess, 'check_output', side_effect=git
                ),
                mock.patch.object(Path, 'read_bytes', return_value=b'updated'),
            ):
                if image == 'unexpected':
                    with self.assertRaisesRegex(
                        ValueError, 'Unexpected Dependabot edit'
                    ):
                        bot.additions(tree, 'v4.1.8', 'v4.1.7', {deployment})
                else:
                    updates = bot.additions(
                        tree, 'v4.1.8', 'v4.1.7', {deployment}
                    )
                    self.assertEqual(
                        [u['path'] for u in updates], [path, deployment]
                    )

    def test_commit_bound_to_reviewed_head_and_rechecks_eligibility(
        self,
    ) -> None:
        for changed in (False, True):
            pr = proposal()
            latest = proposal()
            if changed:
                latest['head']['sha'] = 'moved'
            api = mock.Mock(
                side_effect=[
                    [[pr]],
                    comparison(),
                    {},
                    latest,
                    {
                        'data': {
                            'createCommitOnBranch': {'commit': {'oid': 'new'}}
                        }
                    },
                    {'head': {'sha': 'new'}},
                    {'workflow_runs': [{'conclusion': 'action_required'}]},
                ]
            )
            with (
                mock.patch.object(bot, 'run', return_value='base'),
                mock.patch.object(bot, 'additions', return_value=[]),
                mock.patch.object(
                    bot,
                    'VERSION',
                    mock.Mock(read_text=mock.Mock(return_value='v4.1.7')),
                ),
                mock.patch('builtins.print'),
                mock.patch.object(bot, 'SCRIPTS', ROOT / bot.SCRIPTS),
            ):
                if changed:
                    with self.assertRaisesRegex(ValueError, 'PR changed'):
                        bot.coordinate('main', api)
                    self.assertEqual(api.call_count, 4)
                else:
                    bot.coordinate('main', api)
                    call = api.call_args_list[4]
                    self.assertEqual(call.args, ('graphql',))
                    payload = call.kwargs['data']['variables']['input']
                    self.assertEqual(payload['expectedHeadOid'], 'original')
                    self.assertEqual(
                        payload['branch']['branchName'], pr['head']['ref']
                    )
                    self.assertIn('head_sha=new', api.call_args.args[0])
