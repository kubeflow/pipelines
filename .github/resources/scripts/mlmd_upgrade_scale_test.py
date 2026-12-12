# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import mlmd_upgrade_scale as scale
import yaml

ROOT = Path(__file__).resolve().parents[3]
UPGRADE_WORKFLOW = ROOT / '.github/workflows/upgrade-test.yml'


class ScaleUpgradeTest(unittest.TestCase):
    def test_manual_workflow_keeps_the_pinned_upgrade_as_default(self):
        spec = yaml.load(UPGRADE_WORKFLOW.read_text(), Loader=yaml.BaseLoader)
        sizes = spec['on']['workflow_dispatch']['inputs'][
            'mlmd_scale_executions'
        ]
        self.assertEqual(sizes['default'], 'disabled')
        self.assertEqual(
            sizes['options'], ['disabled', '1000', '10000', '100000']
        )
        resume = spec['on']['workflow_dispatch']['inputs'][
            'mlmd_measure_resume'
        ]
        self.assertEqual(resume['default'], 'false')
        self.assertEqual(
            spec['jobs']['compare-mlmd-resume']['needs'], 'upgrade-test'
        )
        steps = spec['jobs']['upgrade-test']['steps']
        run = next(
            step
            for step in steps
            if step['name'] == 'Verify pinned upgrade and rollback'
        )
        self.assertIn(
            'inputs.mlmd_scale_executions',
            run['env']['MLMD_UPGRADE_SCALE_EXECUTIONS'],
        )
        self.assertEqual(
            run['env']['MLMD_UPGRADE_SCENARIO'], '${{ matrix.scenario }}'
        )
        budget = spec['on']['workflow_dispatch']['inputs'][
            'mlmd_foreground_write_budget'
        ]
        self.assertEqual(budget['default'], '')
        self.assertEqual(
            run['env']['KFP_MLMD_MYSQL_FOREGROUND_WRITE_BUDGET'],
            '${{ inputs.mlmd_foreground_write_budget }}',
        )

    def test_scale_runner_rejects_a_previous_runs_evidence_directory(self):
        with tempfile.TemporaryDirectory() as directory:
            (Path(directory) / 'candidate.json').write_text('{}')
            command = [
                'bash',
                '.github/resources/scripts/run-mlmd-upgrade.sh',
                'cli-first',
                'test-image',
                'test-cli',
                directory,
            ]
            result = subprocess.run(
                command,
                cwd=ROOT,
                env={
                    **os.environ,
                    'MLMD_UPGRADE_SCALE_EXECUTIONS': '1000',
                    'MLMD_UPGRADE_SCENARIO': 'clean',
                },
                capture_output=True,
                text=True,
            )
            self.assertEqual(result.returncode, 2)
            self.assertIn(
                'Choose a fresh scale evidence directory', result.stderr
            )

    def test_resume_comparison_rejects_a_content_mismatch(self):
        spec = yaml.load(UPGRADE_WORKFLOW.read_text(), Loader=yaml.BaseLoader)
        comparison = next(
            step['run']
            for step in spec['jobs']['compare-mlmd-resume']['steps']
            if step['name']
            == 'Compare migrated rows and report SQL round trips'
        )
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for mode in ('cli-first', 'startup-only'):
                for scenario in ('', '-resume'):
                    report = (
                        root / 'evidence' / f'mlmd-upgrade-{mode}{scenario}-1'
                    )
                    report.mkdir(parents=True)
                    (report / 'completion-evidence.json').write_text(
                        '{"digest":"same"}\n'
                    )
                    (report / 'scale-summary.json').write_text(
                        '{"migration_seconds":10,"migration_sql":'
                        '{"response_bearing_sql_commands":14,'
                        '"staging_verification_selects_before_first_write":3}}'
                    )
            command = ['bash', '-c', comparison]
            env = {
                **os.environ,
                'GITHUB_STEP_SUMMARY': str(root / 'summary.md'),
                'RUN_ATTEMPT': '1',
            }
            subprocess.run(command, cwd=root, env=env, check=True)
            self.assertIn(
                '| Resumed | 10 | 14 | 3 |', (root / 'summary.md').read_text()
            )
            (
                root
                / 'evidence/mlmd-upgrade-startup-only-resume-1/completion-evidence.json'
            ).write_text('{"digest":"different"}\n')
            result = subprocess.run(
                command, cwd=root, env=env, capture_output=True, text=True
            )
            self.assertEqual(result.returncode, 1)
            self.assertIn('different', result.stdout)

    def test_probe_requires_an_unavailable_read_between_legacy_and_native(self):
        with (
            tempfile.TemporaryDirectory() as directory,
            patch.object(
                scale,
                'request',
                side_effect=[{'run_id': 'run'}, OSError(), {'run_id': 'run'}],
            ) as request,
            patch.object(scale, 'emit') as emit,
        ):
            scale.probe('http://proxy', 'run', Path(directory))
            self.assertEqual(
                [
                    call.args[0].rsplit('/', 3)[1]
                    for call in request.call_args_list
                ],
                ['v2beta1', 'v2beta1', 'v2'],
            )
            self.assertEqual(
                [
                    (call.kwargs['state'], call.kwargs['available'])
                    for call in emit.call_args_list
                ],
                [('baseline', True), ('offline', False), ('native', True)],
            )

    def test_summary_uses_outage_samples_and_the_pre_shutdown_disk_baseline(
        self,
    ):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory)
            self.write_samples(
                path / 'api-probes.jsonl',
                [
                    dict(
                        monotonic=11,
                        started=10,
                        state='offline',
                        available=False,
                    ),
                    dict(
                        monotonic=21, started=20, state='native', available=True
                    ),
                ],
            )
            marks = {
                'shutdown_requested': 10,
                'drain_started': 10,
                'drain_finished': 13,
                'backup_started': 13,
                'backup_finished': 15,
                'target_start_requested': 19,
                'verification_finished': 22,
                'migration_invoked': 16,
            }
            self.write_samples(
                path / 'scale-timeline.jsonl',
                [
                    dict(name=name, monotonic=value)
                    for name, value in marks.items()
                ],
            )
            self.write_samples(
                path / 'resources.jsonl',
                [
                    dict(
                        monotonic=9,
                        volumes={'data': {'used_bytes': 100}},
                        memory_working_set_bytes={'mysql': 40},
                    ),
                    dict(
                        monotonic=15,
                        volumes={'data': {'used_bytes': 190}},
                        memory_working_set_bytes={'mysql': 50},
                    ),
                    dict(
                        monotonic=20,
                        volumes={'data': {'used_bytes': 130}},
                        memory_working_set_bytes={'api': 70},
                    ),
                    dict(
                        monotonic=23,
                        volumes={'data': {'used_bytes': 300}},
                        memory_working_set_bytes={'api': 200},
                    ),
                ],
            )
            summary = scale.summarize(path)
            self.assertEqual(summary['observed_outage_seconds'], 10)
            self.assertEqual(
                summary['durations_seconds'], {'drain': 3, 'backup': 2}
            )
            self.assertEqual(
                summary['sampled_peak_disk_growth_bytes'], {'data': 90}
            )
            self.assertEqual(
                summary['sampled_peak_working_set_bytes_by_container'],
                {'mysql': 50, 'api': 70},
            )
            (path / 'migration-sql.json').write_text(
                '{"response_bearing_sql_commands": 14}'
            )
            (path / 'resume-checkpoint.json').write_text(
                '{"committed_rows": 500}'
            )
            summary = scale.summarize(path)
            self.assertEqual(summary['migration_seconds'], 5)
            self.assertEqual(
                summary['migration_sql']['response_bearing_sql_commands'], 14
            )
            self.assertEqual(
                summary['resume_checkpoint']['committed_rows'], 500
            )
            self.write_samples(
                path / 'scale-timeline.jsonl',
                [
                    dict(name=name, monotonic=value)
                    for name, value in {**marks, 'cli_finished': 18}.items()
                ],
            )
            self.assertEqual(scale.summarize(path)['migration_seconds'], 2)
            marks['target_start_requested'] = 22
            self.write_samples(
                path / 'scale-timeline.jsonl',
                [
                    dict(name=name, monotonic=value)
                    for name, value in marks.items()
                ],
            )
            with self.assertRaisesRegex(ValueError, 'outside the cutover'):
                scale.summarize(path)

    @staticmethod
    def write_samples(path, samples):
        path.write_text(''.join(f'{json.dumps(row)}\n' for row in samples))

    def test_history_check_rejects_an_unrelated_artifact_link(self):
        with patch.object(scale, 'request') as request:
            request.side_effect = [
                {
                    'state': 'SUCCEEDED',
                    'parent_task_id': str(
                        scale.uuid.uuid5(
                            scale.uuid.NAMESPACE_DNS, 'execution:1000000'
                        )
                    ),
                },
                {'artifact_tasks': [{'task_id': 'other-task'}] * 9},
            ]
            with self.assertRaisesRegex(ValueError, 'did not match run'):
                scale.verify_history('http://api', 10)


if __name__ == '__main__':
    unittest.main()
