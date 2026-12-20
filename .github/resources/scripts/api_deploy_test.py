# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

import os
import subprocess
import tempfile
import unittest
from pathlib import Path

import yaml
from artifact_workflow_test_support import evaluate

ROOT = Path(__file__).resolve().parents[3]
WORKFLOW = ROOT / '.github/workflows/api-server-tests.yml'
DIAGNOSTICS = '.github/resources/scripts/diagnose-api-deploy.sh'


class ApiDeployTest(unittest.TestCase):
    def test_bound_deployment_and_diagnose_before_tests(self) -> None:
        jobs = yaml.safe_load(WORKFLOW.read_text())['jobs']
        deploys = [
            (steps, i)
            for job in jobs.values()
            for steps in [job.get('steps', [])]
            for i, step in enumerate(steps)
            if step.get('uses') == './.github/actions/deploy'
        ]
        self.assertTrue(deploys)
        for steps, i in deploys:
            deploy, collect = steps[i : i + 2]
            self.assertEqual(deploy.get('timeout-minutes'), 45)
            self.assertFalse(deploy.get('continue-on-error'))
            self.assertEqual(collect['run'], f'bash {DIAGNOSTICS}')
            self.assertEqual(collect['timeout-minutes'], 1)
            for result, cancelled, expected in [
                ('success', False, False),
                ('skipped', False, False),
                ('failure', False, True),
                ('cancelled', False, True),
                ('cancelled', True, False),
            ]:
                self.assertEqual(
                    evaluate(
                        collect['if'],
                        {'steps': {deploy['id']: {'outcome': result}}},
                        {'cancelled': lambda: cancelled},
                    ),
                    expected,
                )

    def test_missing_images_and_unreachable_cluster_are_best_effort(
        self,
    ) -> None:
        with tempfile.TemporaryDirectory() as directory:
            kubectl = Path(directory) / 'kubectl'
            kubectl.write_text('#!/bin/sh\necho "$@"\nexit 1\n')
            kubectl.chmod(0o755)
            output = subprocess.check_output(
                ['bash', ROOT / DIAGNOSTICS],
                cwd=directory,
                env=dict(
                    os.environ,
                    PATH=f'{directory}:{os.environ["PATH"]}',
                    GITHUB_RUN_ID='123',
                    NAMESPACE='kubeflow',
                ),
                text=True,
            )
            self.assertIn('images_123', output)
            self.assertIn('get nodes', output)
            self.assertIn('get pods', output)
            self.assertNotIn('describe', output)
