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
"""Check the failure notice contract on synthetic CI reports."""

import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

import yaml

SCRIPT = Path(__file__).with_name('ci_failure_evidence.py')


class FailureEvidenceTest(unittest.TestCase):
    def emit(self, suite: str, xml: str, logs: str = '') -> dict:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            base = 'sdk-regression-runtime' if suite == 'sdk' else 'junit'
            (root / f'{base}.xml').write_text(xml)
            log = root / f'{base}.log'
            log.write_text(logs)
            output = subprocess.check_output(
                [sys.executable, SCRIPT, suite, root, '--log', log],
                env={
                    **os.environ,
                    'GITHUB_RUN_ID': '123',
                    'GITHUB_RUN_ATTEMPT': '2',
                    'GITHUB_SHA': 'a' * 40,
                },
                text=True,
            )
        self.assertTrue(output.startswith('::notice::KFP_FAILURE_V1 '))
        self.assertNotIn('private-data', output)
        return json.loads(output.split(' ', 1)[1])

    def test_mlflow_pod_clues_are_not_test_attribution(self) -> None:
        for line, code in [
            (
                'pipeline_upload_server.go:176] The name mlflow-e2e-123 already exists.',
                'mlflow_fixture_collision',
            ),
            (
                'git clone private-data\n'
                'error: unexpected disconnect while reading sideband packet\n'
                'fatal: early EOF\n',
                'git_transport_early_eof',
            ),
        ]:
            result = self.emit(
                'mlflow',
                '<testcase><failure>private-data</failure></testcase>',
                line,
            )
            self.assertEqual(result['ambient'], [code])
            self.assertEqual(result['direct'], [])
            self.assertEqual(result['matched'], 0)
            self.assertEqual(result['attempt'], 2)

    def test_sdk_mixed_failure(self) -> None:
        result = self.emit(
            'sdk',
            '<testsuite><testcase><error message="Temporary failure in name resolution"/></testcase><testcase><failure>private-data</failure></testcase></testsuite>',
        )
        self.assertEqual(result['direct'], ['dns_temporary_failure'])
        self.assertEqual((result['matched'], result['failed']), (1, 2))

    def test_e2e_ignores_success_output(self) -> None:
        result = self.emit(
            'e2e',
            '<testcase><system-out>Failed to pull image 503</system-out></testcase>',
        )
        self.assertFalse(result['complete'])
        self.assertEqual(result['direct'], [])

    def test_incomplete_xml_and_unrelated_errors(self) -> None:
        result = self.emit(
            'e2e', '<broken', 'fatal: early EOF\nAlreadyExists\nHTTP 503'
        )
        self.assertFalse(result['complete'])
        self.assertEqual(result['ambient'], [])

    def test_only_failed_test_steps_emit_best_effort_notices(self) -> None:
        github = SCRIPT.parents[2]
        action = yaml.safe_load(
            (github / 'actions/test-and-report/action.yml').read_text()
        )
        sdk = yaml.safe_load(
            (github / 'workflows/kfp-sdk-tests.yml').read_text()
        )
        for steps, step_id in [
            (action['runs']['steps'], 'run-tests'),
            (sdk['jobs']['sdk-tests']['steps'], 'sdk-tests'),
        ]:
            [report] = [
                step for step in steps if SCRIPT.name in step.get('run', '')
            ]
            self.assertTrue(report['continue-on-error'])
            self.assertIn(f"steps.{step_id}.outcome == 'failure'", report['if'])
            self.assertIn(
                step_id,
                [step.get('id') for step in steps[: steps.index(report)]],
            )

    def test_direct_image_pull(self) -> None:
        result = self.emit(
            'e2e',
            '<testcase><failure>Failed to pull image: 503</failure></testcase>',
        )
        self.assertTrue(result['complete'])
        self.assertEqual(result['direct'], ['image_service_unavailable'])
