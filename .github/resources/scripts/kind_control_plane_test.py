# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import kind_control_plane as health
import yaml
from artifact_workflow_test_support import evaluate

ROOT = Path(__file__).resolve().parents[3]
STALL = '{"level":"warn","msg":"slow fdatasync","took":"2.1s"}\n'


class KindHealthTest(unittest.TestCase):
    def probe(self, first=3, second=2, restarts=1, ready='ok', mode='initial'):
        scheduler = {'name': 'kube-scheduler', 'restartCount': restarts}
        pod = {'status': {'containerStatuses': [scheduler]}}
        pods = json.dumps({'items': [pod]})
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory) / 'output'
            output.touch()
            env = {
                'HEALTH_MODE': mode,
                'GITHUB_OUTPUT': str(output),
                'CLUSTER_NAME': 'kfp',
            }
            with (
                patch.dict(os.environ, env),
                patch.object(
                    health,
                    'kubectl',
                    side_effect=[
                        STALL * first + 'unstructured slow fdatasync\n',
                        pods,
                        ready,
                        STALL * second,
                    ],
                ) as cli,
                patch.object(health.time, 'sleep') as sleep,
            ):
                health.main()
            if sleep.called:
                sleep.assert_called_once_with(30)
                self.assertEqual(cli.call_args.args[-1], '--since=30s')
            return output.read_text(), sleep.called

    def test_healthy_or_unconfirmed_burst_does_not_delay_tests(self):
        self.assertEqual(self.probe(first=0), ('', False))
        self.assertEqual(self.probe(first=2), ('', False))
        self.assertEqual(self.probe(restarts=0), ('', False))

    def test_recovery_after_import_keeps_runner(self):
        self.assertEqual(self.probe(second=1), ('', True))

    def test_sustained_stalls_require_one_replacement(self):
        self.assertEqual(self.probe(), ('retry=true\n', True))
        timeout = subprocess.TimeoutExpired('kubectl', 15)
        self.assertEqual(
            self.probe(restarts=0, ready=timeout), ('retry=true\n', True)
        )
        with self.assertRaisesRegex(SystemExit, 'replacement runner'):
            self.probe(mode='replacement')

    def test_unavailable_logs_never_request_retry(self):
        with (
            patch.dict(os.environ, {'CLUSTER_NAME': 'kfp'}),
            patch.object(
                health,
                'kubectl',
                side_effect=subprocess.CalledProcessError(1, 'kubectl'),
            ),
        ):
            health.main()


class NestedWorkflowTest(unittest.TestCase):
    def test_automatic_matrix_preserves_nested_coverage(self):
        jobs = yaml.safe_load(
            (ROOT / '.github/workflows/e2e-test.yml').read_text()
        )['jobs']
        nested = jobs['nested-pipelines']
        original = jobs['end-to-end-scenario-tests']['strategy']['matrix']
        self.assertEqual(nested['uses'], './.github/workflows/e2e-nested.yml')
        self.assertFalse(nested['strategy']['fail-fast'])
        for key in ('argo_version', 'cache_enabled', 'k8s_version'):
            self.assertEqual(nested['strategy']['matrix'][key], original[key])
        manual, automatic = original['test_label'].split('||')
        self.assertIn('E2EParallelNested', manual)
        self.assertNotIn('E2EParallelNested', automatic)
        for event, ref, enabled in [
            ('pull_request', 'refs/pull/1/merge', True),
            ('merge_group', 'refs/heads/gh-readonly-queue/main/pr-1', True),
            (
                'workflow_dispatch',
                'refs/heads/gh-readonly-queue/main/pr-1',
                True,
            ),
            ('workflow_dispatch', 'refs/heads/main', False),
        ]:
            self.assertEqual(
                evaluate(
                    nested['if'], {'github': {'event_name': event, 'ref': ref}}
                ),
                enabled,
            )

    def test_only_preflight_can_hand_off_to_one_fresh_runner(self):
        jobs = yaml.safe_load(
            (ROOT / '.github/workflows/e2e-nested.yml').read_text()
        )['jobs']
        self.assertEqual(set(jobs), {'initial', 'replacement'})
        first, retry = jobs['initial'], jobs['replacement']
        self.assertEqual(first['steps'], retry['steps'])
        self.assertEqual(first['env']['HEALTH_MODE'], 'initial')
        self.assertEqual(retry['env']['HEALTH_MODE'], 'replacement')
        self.assertEqual(retry['needs'], 'initial')
        self.assertEqual(
            first['outputs']['retry'], '${{ steps.deploy.outputs.retry }}'
        )
        deploy = next(s for s in first['steps'] if s.get('id') == 'deploy')
        self.assertEqual(
            deploy['with']['kind_health_mode'], '${{ env.HEALTH_MODE }}'
        )
        tests = first['steps'][-1]
        self.assertEqual(tests['with']['test_label'], 'E2EParallelNested')
        self.assertEqual(tests['with']['num_parallel_nodes'], '3')
        self.assertNotIn('continue-on-error', tests)
        for signal, success, expected in [
            ('', True, False),
            ('', False, False),
            ('true', False, False),
            ('true', True, True),
        ]:
            outputs = {'outputs': {'retry': signal}}
            self.assertEqual(
                evaluate(
                    retry['if'],
                    {'needs': {'initial': outputs}},
                    {'success': lambda: success},
                ),
                expected,
            )
            self.assertEqual(
                evaluate(tests['if'], {'steps': {'deploy': outputs}}),
                signal != 'true',
            )

    def test_probe_precedes_deployment_and_is_opt_in(self):
        action = yaml.safe_load(
            (ROOT / '.github/actions/deploy/action.yml').read_text()
        )
        steps = action['runs']['steps']
        probe = next(s for s in steps if s.get('id') == 'kind-health')
        deploy = next(s for s in steps if s.get('id') == 'deploy-kfp')
        load = next(
            s
            for s in steps
            if s['name'] == 'Load Driver and Launcher Images Into Kind'
        )
        self.assertLess(steps.index(load), steps.index(probe))
        self.assertLess(steps.index(probe), steps.index(deploy))
        self.assertEqual(action['inputs']['kind_health_mode']['default'], '')
        self.assertFalse(evaluate(probe['if'], {'inputs': {}}))
        self.assertEqual(
            action['outputs']['retry']['value'],
            '${{ steps.kind-health.outputs.retry }}',
        )
        for mode in ('initial', 'replacement'):
            self.assertTrue(
                evaluate(probe['if'], {'inputs': {'kind_health_mode': mode}})
            )
        for signal in ('', 'true'):
            steps_context = {
                'kind-health': {'outputs': {'retry': signal}},
                'configure': {'outcome': 'success'},
            }
            self.assertEqual(
                evaluate(deploy['if'], {'steps': steps_context}),
                signal != 'true',
            )
