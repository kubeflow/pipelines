# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

import datetime as dt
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
NOW = dt.datetime(2026, 1, 1, tzinfo=dt.timezone.utc)
STALL = '{"level":"warn","msg":"slow fdatasync","took":"2.1s"}\n'


class KindHealthTest(unittest.TestCase):
    def probe(
        self,
        first: int = 3,
        second: int = 2,
        restarts: int = 1,
        ready: str | subprocess.SubprocessError = 'ok',
        mode: str = 'initial',
        pod_error: subprocess.SubprocessError | None = None,
    ) -> tuple[str, bool]:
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
                    health.time,
                    'time',
                    side_effect=[NOW.timestamp(), NOW.timestamp() + 5],
                ),
                patch.object(
                    health,
                    'kubectl',
                    side_effect=[
                        ('2025-12-31T23:59:59Z ' + STALL) * first
                        + 'unstructured slow fdatasync\n',
                        pod_error or pods,
                        ready,
                        ('2026-01-01T00:00:05.000000001Z ' + STALL) * second,
                    ],
                ) as cli,
                patch.object(health.time, 'sleep') as sleep,
            ):
                health.main()
            self.assertIn(
                '--since-time=2025-12-31T23:58:30+00:00',
                cli.call_args_list[0].args,
            )
            if pod_error:
                self.assertIn('--raw=/readyz', cli.call_args_list[2].args)
            if sleep.called:
                sleep.assert_called_once_with(30)
                self.assertIn(
                    '--since-time=2026-01-01T00:00:05+00:00', cli.call_args.args
                )
                self.assertIn('--timestamps', cli.call_args.args)
            return output.read_text(), sleep.called

    def test_healthy_or_unconfirmed_burst_does_not_delay_tests(self) -> None:
        self.assertEqual(self.probe(first=0), ('', False))
        self.assertEqual(self.probe(first=2), ('', False))
        self.assertEqual(self.probe(restarts=0), ('', False))

    def test_recovery_after_import_keeps_runner(self) -> None:
        self.assertEqual(self.probe(second=1), ('', True))

    def test_sustained_stalls_require_one_replacement(self) -> None:
        self.assertEqual(self.probe(), ('retry=true\n', True))
        timeout = subprocess.TimeoutExpired('kubectl', 15)
        self.assertEqual(
            self.probe(restarts=0, ready=timeout), ('retry=true\n', True)
        )
        with self.assertRaisesRegex(SystemExit, 'replacement runner'):
            self.probe(mode='replacement')

    def test_pod_timeout_does_not_hide_readiness_failure(self) -> None:
        timeout = subprocess.TimeoutExpired('kubectl', 15)
        self.assertEqual(
            self.probe(pod_error=timeout, ready=timeout), ('retry=true\n', True)
        )
        self.assertEqual(self.probe(pod_error=timeout), ('', False))

    def test_delayed_log_read_uses_fixed_window(self) -> None:
        logs = ''.join(
            stamp + ' ' + STALL
            for stamp in [
                '2025-12-31T23:59:59.999999999Z',
                '2026-01-01T00:00:00Z',
                '2026-01-01T00:00:29.999999999Z',
                '2026-01-01T00:00:30Z',
                '2026-01-01T00:00:36Z',
                'invalid',
            ]
        )
        with patch.object(health, 'kubectl', return_value=logs + STALL) as cli:
            self.assertEqual(
                health.slow_syncs('node', NOW, NOW + dt.timedelta(seconds=30)),
                2,
            )
        self.assertIn(
            '--since-time=2026-01-01T00:00:00+00:00', cli.call_args.args
        )
        self.assertIn('--timestamps', cli.call_args.args)

    def test_unavailable_logs_never_request_retry(self) -> None:
        with (
            patch.dict(os.environ, {'CLUSTER_NAME': 'kfp'}),
            patch.object(
                health,
                'kubectl',
                side_effect=subprocess.CalledProcessError(1, 'kubectl'),
            ),
        ):
            health.main()


class GuardedWorkflowTest(unittest.TestCase):
    def test_automatic_matrix_preserves_essential_and_nested_coverage(
        self,
    ) -> None:
        jobs = yaml.safe_load(
            (ROOT / '.github/workflows/e2e-test.yml').read_text()
        )['jobs']
        nested = jobs['nested-pipelines']
        original = jobs['end-to-end-scenario-tests']['strategy']['matrix']
        self.assertEqual(nested['uses'], './.github/workflows/e2e-nested.yml')
        self.assertEqual(
            nested['with']['argo_version'], '${{ matrix.argo_version }}'
        )
        self.assertFalse(nested['strategy']['fail-fast'])
        for key in ('argo_version', 'cache_enabled', 'k8s_version'):
            self.assertEqual(nested['strategy']['matrix'][key], original[key])
        manual, automatic = original['test_label'].split('||')
        for label in ('E2EParallelNested', 'E2EEssential'):
            self.assertIn(label, manual)
            self.assertNotIn(label, automatic)
        self.assertCountEqual(
            nested['strategy']['matrix']['suite'],
            [
                {'label': 'E2EParallelNested', 'workers': '3'},
                {'label': 'E2EEssential', 'workers': '10'},
            ],
        )
        self.assertEqual(
            nested['with']['test_label'], '${{ matrix.suite.label }}'
        )
        self.assertEqual(
            nested['with']['num_parallel_nodes'], '${{ matrix.suite.workers }}'
        )
        self.assertIn('${{ matrix.suite.label }}', nested['name'])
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

    def test_only_preflight_can_hand_off_to_one_fresh_runner(self) -> None:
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
        self.assertEqual(
            deploy['with']['argo_version'], '${{ inputs.argo_version }}'
        )
        tests = first['steps'][-1]
        self.assertEqual(
            tests['with']['test_label'], '${{ inputs.test_label }}'
        )
        self.assertEqual(
            tests['with']['num_parallel_nodes'],
            '${{ inputs.num_parallel_nodes }}',
        )
        self.assertIn('${{ inputs.test_label }}', tests['with']['report_name'])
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

    def test_probe_precedes_deployment_and_is_opt_in(self) -> None:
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
