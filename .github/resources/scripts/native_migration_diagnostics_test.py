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
WORKFLOW = ROOT / '.github/workflows/kfp-kubernetes-native-migration-tests.yaml'


class MigrationDiagnosticsTest(unittest.TestCase):
    def test_deploy_failure_collects_uploadable_evidence_and_stays_red(
        self,
    ) -> None:
        steps = yaml.safe_load(WORKFLOW.read_text())['jobs'][
            'kfp-kubernetes-native-migration-tests'
        ]['steps']
        collect = next(
            step for step in steps if step['name'] == 'Collect failed logs'
        )
        upload = next(
            step for step in steps if step['name'] == 'Collect test results'
        )
        deploy = next(step for step in steps if step.get('id') == 'deploy')
        early_log = (
            Path(deploy['env']['KFP_MIGRATION_DIAGNOSTICS'])
            / 'mysql-test-previous.log'
        )
        self.assertTrue(early_log.match(upload['with']['path']))
        for failed, continued, expected in [
            (True, False, True),
            (False, True, True),
            (False, False, False),
        ]:
            outcomes = {
                s['id']: {'outcome': 'success'} for s in steps if 'id' in s
            }
            if failed:
                outcomes['deploy']['outcome'] = 'failure'
            if continued:
                outcomes['run-k8s-mode-tests']['outcome'] = 'failure'
            condition = collect['if']
            # GitHub implicitly requires success unless a status function is used.
            if failed:
                self.assertIn('failure()', condition)
            self.assertEqual(
                evaluate(
                    condition,
                    {'steps': outcomes},
                    {'failure': lambda: failed, 'cancelled': lambda: False},
                ),
                expected,
            )
        self.assertTrue(
            evaluate(
                upload['if'],
                {},
                {'failure': lambda: True, 'cancelled': lambda: False},
            )
        )
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            kubectl = root / 'kubectl'
            kubectl.write_text("""#!/bin/sh
case "$*" in
  *"get pods"*) echo mysql-test ;;
  *"describe pod"*) echo "Last State: Terminated, Events: BackOff" ;;
  *"logs "*"--previous"*) echo previous ;;
  *"logs "*) echo current ;;
esac
""")
            kubectl.chmod(0o755)
            result = subprocess.run(
                [
                    'bash',
                    '-eo',
                    'pipefail',
                    '-c',
                    collect['run'].replace('/tmp/', tmp + '/'),
                ],
                cwd=ROOT,
                env={**os.environ, 'PATH': tmp + ':' + os.environ['PATH']},
                capture_output=True,
                text=True,
            )
            self.assertEqual(result.returncode, 1, result.stderr)
            files = list(
                root.glob(upload['with']['path'].removeprefix('/tmp/'))
            )
            self.assertEqual(len(files), 1, result.stderr)
            for text in (
                'current',
                'previous',
                'Last State: Terminated',
                'Events: BackOff',
            ):
                self.assertIn(text, files[0].read_text())
