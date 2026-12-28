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
"""Keep temporary gh-aw syntax exceptions narrow and validate their values."""

import re
import unittest
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[3]
WORKFLOW = '.github/workflows/ai-analyzer.lock.yml'


class ActionlintCompatibilityTest(unittest.TestCase):
    def setUp(self):
        self.config = yaml.safe_load(
            (ROOT / '.github/actionlint.yaml').read_text()
        )
        self.patterns = self.config['paths'][WORKFLOW]['ignore']

    def test_exceptions_only_match_known_diagnostics(self):
        self.assertEqual(len(self.patterns), 5)
        job_context = (
            '{check_run_id: number; container: {id: string; network: string}; '
            'services: {string => {id: string; network: string; ports: '
            '{string => string}}}; status: string}'
        )
        cache_diagnostic = 'unexpected key "cache-mode" for "job" section. expected one of "concurrency", "container", "continue-on-error", "defaults", "env", "environment", "if", "name", "needs", "outputs", "permissions", "runs-on", "secrets", "services", "snapshot", "steps", "strategy", "timeout-minutes", "uses", "with"'
        known = (
            'unexpected key "queue" for "concurrency" section. expected one of '
            '"cancel-in-progress", "group"',
            'unknown permission scope "copilot-requests". all available '
            'permission scopes are "actions", "contents"',
            'property "workflow_ref" is not defined in object type '
            + job_context,
            cache_diagnostic,
            'property "workflow_sha" is not defined in object type '
            + job_context,
        )
        for diagnostic in known:
            self.assertTrue(
                any(re.search(p, diagnostic) for p in self.patterns)
            )
        for diagnostic in (
            cache_diagnostic.replace('cache-mode', 'cache-modes'),
            cache_diagnostic.replace('"job"', '"workflow"'),
            known[0].replace('"queue"', '"queues"'),
            known[0].replace('"concurrency"', '"jobs"'),
            known[1].replace('copilot-requests', 'unknown-scope'),
            known[2].replace('workflow_ref', 'workflow_refs'),
            known[4].replace('workflow_sha', 'workflow_shas'),
            known[4].replace('check_run_id: number; ', ''),
            known[2].replace('check_run_id: number; ', ''),
            'property "admission-result" is not defined in object type '
            '{aw_context: string}',
            'undefined variable "missing". available variables are "github"',
        ):
            self.assertFalse(
                any(re.search(p, diagnostic) for p in self.patterns)
            )

    def test_queue_exception_is_scoped_to_queued_writers(self) -> None:
        self.assertNotIn('ignore', self.config)
        queue_jobs = {
            '.github/workflows/ci-image-recovery.yml': 'recover',
            '.github/workflows/merge-queue-admission.yml': 'reconcile',
            '.github/workflows/merge-queue-recovery.yml': 'queue_recovery',
        }
        queue_pattern = (
            r'^unexpected key "queue" for "concurrency" section\. expected '
            r'one of "cancel-in-progress", "group"$'
        )
        self.assertIn(queue_pattern, self.patterns)
        for path, job in queue_jobs.items():
            self.assertEqual(
                self.config['paths'][path]['ignore'], [queue_pattern]
            )
            workflow = yaml.safe_load((ROOT / path).read_text())
            self.assertEqual(
                workflow['jobs'][job]['concurrency']['queue'], 'max'
            )
        for path, settings in self.config['paths'].items():
            if path != WORKFLOW and path not in queue_jobs:
                self.assertFalse(set(self.patterns) & set(settings['ignore']))

    def test_cache_mode_exception_only_matches_release_workflow_syntax(self):
        paths = (
            '.github/workflows/release-qualification.yml',
            '.github/workflows/image-builds-release.yml',
            '.github/workflows/release-landed-ci.yml',
        )
        patterns = self.config['paths'][paths[0]]['ignore']
        self.assertEqual(len(patterns), 1)
        for path in paths[1:]:
            self.assertEqual(self.config['paths'][path]['ignore'], patterns)
        diagnostic = (
            'unexpected key "cache-mode" for "workflow" section. expected one of '
            '"concurrency", "defaults", "env", "jobs", "name", "on", '
            '"permissions", "run-name"'
        )
        self.assertTrue(re.fullmatch(patterns[0], diagnostic))
        for invalid in (
            diagnostic.replace('cache-mode', 'cache-modes'),
            diagnostic.replace('"workflow"', '"job"'),
            'undefined variable "missing"',
        ):
            self.assertIsNone(re.search(patterns[0], invalid))
        for other_path, settings in self.config['paths'].items():
            if other_path not in paths:
                self.assertNotIn(patterns[0], settings['ignore'])

    def test_generated_fields_have_supported_values(self):
        workflow = yaml.safe_load((ROOT / WORKFLOW).read_text())
        self.assertEqual(
            {
                name: job['cache-mode']
                for name, job in workflow['jobs'].items()
                if 'cache-mode' in job
            },
            {'agent': 'read'},
        )
        queues = []
        permissions = []
        for scope in (workflow, *workflow['jobs'].values()):
            concurrency = scope.get('concurrency', {})
            if isinstance(concurrency, dict) and 'queue' in concurrency:
                queues.append(concurrency['queue'])
            permission = scope.get('permissions', {})
            if (
                isinstance(permission, dict)
                and 'copilot-requests' in permission
            ):
                permissions.append(permission['copilot-requests'])
        self.assertTrue(queues)
        self.assertEqual(set(queues), {'max'})
        self.assertTrue(permissions)
        self.assertEqual(set(permissions), {'write'})


if __name__ == '__main__':
    unittest.main()
