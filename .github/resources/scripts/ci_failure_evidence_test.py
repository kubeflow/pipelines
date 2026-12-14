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
from artifact_workflow_test_support import render

SCRIPT = Path(__file__).with_name('ci_failure_evidence.py')


class FailureEvidenceTest(unittest.TestCase):
    def emit(
        self,
        suite: str,
        xml: str,
        logs: str | None = '',
        *,
        explicit: bool = False,
    ) -> dict:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            base = 'sdk-regression-runtime' if suite == 'sdk' else 'junit'
            (root / f'{base}.xml').write_text(xml)
            log = root / ('external.log' if explicit else f'{base}.log')
            if logs is not None:
                log.write_text(logs)
            log_args = ['--log', log] if explicit or suite != 'sdk' else []
            output = subprocess.check_output(
                [sys.executable, SCRIPT, suite, root, *log_args],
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

            if step_id == 'sdk-tests':
                self.assertIn('ci_failure_evidence.py sdk .', report['run'])
            else:
                self.check_callers(report['env']['SUITE'])

    def check_callers(self, expression: str) -> None:
        expected = {
            'api-server-tests.yml': ['api'] * 4,
            'compiler-tests.yml': ['compiler'],
            'e2e-nested.yml': ['e2e'] * 2,
            'e2e-test.yml': ['e2e'] * 3 + ['mlflow'],
        }
        callers = {}
        action = './.github/actions/test-and-report'
        for path in (SCRIPT.parents[2] / 'workflows').iterdir():
            if path.suffix not in {'.yml', '.yaml'}:
                continue
            text = path.read_text()
            if action not in text:
                continue
            workflow = yaml.safe_load(text)
            suites = []
            for job in workflow['jobs'].values():
                for step in job.get('steps', []):
                    if step.get('uses') != action:
                        continue
                    inputs = step['with']
                    directory = render(
                        inputs['test_directory'],
                        {'env': workflow.get('env', {})},
                    )
                    suites.append(
                        render(
                            expression,
                            {
                                'inputs': {
                                    'test_directory': directory,
                                    'mlflow_enabled': inputs.get(
                                        'mlflow_enabled', 'false'
                                    ),
                                }
                            },
                        )
                    )
            if suites:
                callers[path.name] = sorted(suites)
            for suite in set(suites):
                self.assertEqual(
                    self.emit(suite, '<testcase><failure/></testcase>')[
                        'suite'
                    ],
                    suite,
                )

        self.assertEqual(callers, expected)

    def test_shared_ginkgo_entries_are_ambient(self) -> None:
        for suite, entry in [
            ('api', 'Pod Log'),
            ('e2e', 'Workflow Controller Logs'),
        ]:
            with self.subTest(entry=entry):
                result = self.emit(
                    suite,
                    '<testcase><failure>assertion</failure><system-err>'
                    f'{entry} - suite_test.go:183 @ 12/14/26 00:56:34.921\n'
                    '  private-data\n\n  Temporary failure in name resolution\n'
                    '  Failed to pull image 503</system-err></testcase>',
                )
                self.assertEqual(result['direct'], [])
                self.assertEqual(result['matched'], 0)
                self.assertEqual(
                    result['ambient'],
                    ['dns_temporary_failure', 'image_service_unavailable'],
                )

    def test_test_log_after_shared_entry_stays_direct(self) -> None:
        result = self.emit(
            'api',
            '<testcase><failure/><system-err>'
            'Pod Log - suite_test.go:183 @ 12/14/26 00:56:34.921\n'
            '  Failed to pull image 503\n'
            'Test Log - suite_test.go:185 @ 12/14/26 00:56:34.922\n'
            '  Temporary failure in name resolution</system-err></testcase>',
        )
        self.assertEqual(result['direct'], ['dns_temporary_failure'])
        self.assertEqual(result['matched'], 1)
        self.assertEqual(result['ambient'], ['image_service_unavailable'])

    def test_only_failed_case_stderr_is_direct(self) -> None:
        result = self.emit(
            'mlflow',
            '<testsuite><testcase><system-err>Failed to pull image 503</system-err></testcase>'
            '<testcase><failure>assertion</failure><system-err>git clone private-data\nunexpected disconnect\nfatal: early EOF</system-err></testcase></testsuite>',
        )
        self.assertEqual(result['direct'], ['git_transport_early_eof'])
        self.assertEqual(result['matched'], 1)

    def test_collision_is_specific_to_mlflow(self) -> None:
        line = 'pipeline_upload_server.go:176] The name mlflow-e2e-123 already exists.'
        result = self.emit(
            'e2e', f'<testcase><failure>{line}</failure></testcase>', line
        )
        self.assertEqual(result['direct'], [])
        self.assertEqual(result['ambient'], [])

    def test_sdk_log_glob_and_explicit_path(self) -> None:
        for explicit in (False, True):
            result = self.emit(
                'sdk',
                '<testcase><failure/></testcase>',
                'Temporary failure in name resolution',
                explicit=explicit,
            )
            self.assertEqual(result['ambient'], ['dns_temporary_failure'])
            self.assertTrue(result['complete'])

    def test_missing_and_truncated_inputs(self) -> None:
        oversized = (
            'x' * (16 * 1024 * 1024) + 'Temporary failure in name resolution'
        )
        for suite, logs in [('sdk', None), ('e2e', None), ('e2e', oversized)]:
            result = self.emit(suite, '<testcase><failure/></testcase>', logs)
            self.assertTrue(result['junit_complete'])
            self.assertFalse(result['logs_complete'])
            self.assertFalse(result['complete'])
            self.assertEqual(result['ambient'], [])
        result = self.emit(
            'e2e', f'<testcase><failure>{oversized}</failure></testcase>'
        )
        self.assertFalse(result['junit_complete'])
        self.assertTrue(result['logs_complete'])
        self.assertFalse(result['complete'])
        self.assertEqual(result['direct'], [])

    def test_direct_image_pull(self) -> None:
        result = self.emit(
            'e2e',
            '<testcase><failure>Failed to pull image: 503</failure></testcase>',
        )
        self.assertTrue(result['complete'])
        self.assertEqual(result['direct'], ['image_service_unavailable'])
