# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0

from pathlib import Path
import subprocess
import unittest

import yaml

ROOT = Path(__file__).resolve().parents[3]


class UpgradeMySQLTest(unittest.TestCase):

    def test_source_deployment_requires_mysql(self):
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/upgrade-test.yml').read_text())
        deploy = next(step['run']
                      for step in workflow['jobs']['upgrade-test']['steps']
                      if step.get('id') == 'deploy-release')
        deploy = deploy.replace('${{ steps.get-tag.outputs.lastRelease }}',
                                '2.17.2')
        mocks = """
SQL_REPLY=$1
kubectl() { :; }
source() { :; }
wait_for_pods() { echo checking-pods; }
timeout() {
  [[ "$*" == *'exec deployment/mysql'* && "$*" == *'--protocol=TCP'* &&
     "$*" == *'SELECT 1'* ]] || return 2
  echo "$SQL_REPLY"
}
sleep() { SECONDS=$((SECONDS + 500)); }
"""
        for reply in ('0', '1'):
            with self.subTest(reply=reply):
                result = subprocess.run([
                    'bash', '-eo', 'pipefail', '-c', mocks + deploy, 'deploy',
                    reply
                ],
                                        cwd=ROOT,
                                        capture_output=True,
                                        text=True,
                                        timeout=10)
                self.assertEqual(reply == '1', 'checking-pods' in result.stdout)
                self.assertEqual(reply == '1', result.returncode == 0,
                                 result.stderr)
                if reply == '0':
                    self.assertIn('MySQL', result.stderr)
