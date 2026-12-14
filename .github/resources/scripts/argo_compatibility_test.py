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
"""Check the KFP behavior required on each supported Argo runtime."""

import json
from pathlib import Path
import unittest

from verify_migrated_specs import verify
import yaml

ROOT = Path(__file__).resolve().parents[3]
MANIFEST = '.github/resources/argo-compatibility-specs.json'


class ArgoCompatibilityTest(unittest.TestCase):

    def test_standalone_gate_covers_both_runtime_pins(self) -> None:
        workflow = ROOT / '.github/workflows/api-server-tests.yml'
        job = yaml.safe_load(
            workflow.read_text())['jobs']['api-test-standalone']
        matrix = job['strategy']['matrix']
        pins = [
            '${{ needs.build.outputs.argo_compatibility_version }}',
            '${{ needs.build.outputs.argo_version }}',
        ]
        self.assertEqual(matrix['argo_version'], pins)
        self.assertCountEqual(
            [
                row['argo_version']
                for row in matrix['include']
                if 'argo_version' in row
            ],
            pins,
        )
        self.assertEqual(
            job['env']['ARGO_COMPATIBILITY_TESTS'],
            "${{ matrix.cache_enabled == 'true' && matrix.proxy != 'true' "
            "&& matrix.pod_to_pod_tls_enabled != 'true' }}",
        )
        (check,) = [s for s in job['steps'] if MANIFEST in s.get('run', '')]
        self.assertIn("env.ARGO_COMPATIBILITY_TESTS == 'true'", check['if'])
        self.assertIn('verify_migrated_specs.py', check['run'])

    def test_readiness_exports_both_argo_pins(self) -> None:
        path = ROOT / '.github/workflows/image-builds.yml'
        workflow = yaml.safe_load(path.read_text())
        job = workflow['jobs']['image-artifacts-ready']
        step = next(s for s in job['steps'] if s.get('id') == 'argo')
        inputs = workflow[True]['workflow_call']['inputs']
        self.assertIs(inputs['read_argo_versions']['default'], False)
        self.assertEqual(step['if'], 'inputs.read_argo_versions')
        for caller in ('api-server-tests.yml', 'e2e-test.yml'):
            jobs = yaml.safe_load((path.parent / caller).read_text())['jobs']
            self.assertIs(jobs['build']['with']['read_argo_versions'], True)
        self.assertNotIn('continue-on-error', step)
        self.assertIn(
            'sync_argo_versions.py --github-output >> "$GITHUB_OUTPUT"',
            step['run'])
        outputs = workflow[True]['workflow_call']['outputs']
        for name in ('argo_compatibility_version', 'argo_version'):
            self.assertEqual(job['outputs'][name],
                             '${{ steps.argo.outputs.' + name + ' }}')
            self.assertEqual(
                outputs[name]['value'],
                '${{ jobs.image-artifacts-ready.outputs.' + name + ' }}')

    def test_each_kfp_behavior_must_pass_once(self) -> None:
        required = json.loads((ROOT / MANIFEST).read_text())
        labels = [
            'ArgoRecurringRun', 'ArgoRetryRun', 'ArgoArtifactLogs',
            'ArgoParallelTermination'
        ]
        self.assertCountEqual(required, labels)
        specs = [{
            'LeafNodeLabels': [label],
            'State': 'passed'
        } for label in labels]
        report = [{'SpecReports': specs}]
        self.assertEqual(verify(report, required), {})
        for state in ('skipped', 'failed', 'pending'):
            specs[0]['State'] = state
            self.assertEqual(verify(report, required), {labels[0]: [state]})
        specs[0]['State'] = 'passed'
        specs.append(specs[0])
        self.assertIn(labels[0], verify(report, required))
        self.assertEqual(verify([], required), {label: [] for label in labels})
