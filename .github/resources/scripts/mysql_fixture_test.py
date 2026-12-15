# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0
"""Exercise CI MySQL startup with a simulated Kind cluster."""

import json
import os
import subprocess
import unittest
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[3]
WORKFLOW = ROOT / '.github/workflows/upgrade-test.yml'
DEPLOY = next(
    step['run']
    for step in yaml.safe_load(WORKFLOW.read_text())['jobs']['upgrade-test'][
        'steps'
    ]
    if step['name'] == 'Deploy pinned KFP 2.18.0'
)

MOCKS = r"""
timeout() { shift 3; "$@"; }
sleep() { SECONDS=$((SECONDS + 30)); }
kubectl() {
  case "$*" in
    *'config current-context'*) echo "$CONTEXT" ;;
    *'get pvc mysql-pv-claim'*) [[ "$EXISTING" != error ]] || return 1; echo "$EXISTING" ;;
    *'exec deployment/mysql'*'SELECT 1'*)
      if [[ "$READY" == yes || ("$PATCHED" == yes && "$READY" == retry) ]]; then echo 1; else return 1; fi ;;
    *'get deployment mysql'*) echo "$DEPLOYMENT" ;;
    *'logs '*)
      if [[ "$*" == *--previous* && "$MISSING_PREVIOUS" == yes ]]; then return 1; fi
      echo "[ERROR] [$CODE] [Server] --initialize specified but the data directory has files in it. Aborting." ;;
    *'patch deployment mysql'*)
      echo "PATCH ${!#}"
      PATCHED=yes
      if [[ "$PATCH_ERROR" == yes ]]; then return 1; fi ;;
    *'rollout status deployment/mysql'*)
      # A crash-looping MySQL pod stays unavailable until recovery.
      [[ "$READY" == yes || "$PATCHED" == yes ]] || return 1
      [[ "$ROLLOUT_ERROR" != yes ]] || return 1 ;;
    *'rollout status deployment/ml-pipeline'*) echo api-rollout ;;
  esac
}
"""


class MySQLFixtureTest(unittest.TestCase):
    def deploy(
        self, script: str = DEPLOY, **overrides: str
    ) -> subprocess.CompletedProcess[str]:
        deployment = yaml.safe_load(
            (
                ROOT
                / 'manifests/kustomize/third-party/mysql/base/mysql-deployment.yaml'
            ).read_text()
        )
        deployment['metadata'].update(uid='test-uid', resourceVersion='123')
        env = dict(
            os.environ,
            MISSING_PREVIOUS='no',
            GITHUB_ACTIONS='true',
            CONTEXT='kind-kfp-mlmd-upgrade',
            EXISTING='',
            PATCHED='no',
            READY='retry',
            CODE='MY-010457',
            PATCH_ERROR='no',
            ROLLOUT_ERROR='no',
            DEPLOYMENT=json.dumps(deployment),
        )
        env.update(overrides)
        return subprocess.run(
            ['bash', '-euo', 'pipefail', '-c', MOCKS + script],
            cwd=ROOT,
            env=env,
            capture_output=True,
            text=True,
            timeout=10,
        )

    def test_partial_initialization_retries_once_before_api(self) -> None:
        result = self.deploy()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.count('PATCH '), 1)
        self.assertIn('api-rollout', result.stdout)
        self.assertIn(
            'First observed MySQL startup error: MY-010457', result.stderr
        )
        patch = json.loads(
            result.stdout.split('PATCH ', 1)[1].split('\nMySQL TCP', 1)[0]
        )
        self.assertEqual(
            patch[0],
            {'op': 'test', 'path': '/metadata/resourceVersion', 'value': '123'},
        )
        self.assertEqual(
            patch[1]['path'],
            '/spec/template/spec/containers/0/volumeMounts/0/subPath',
        )
        self.assertEqual(patch[1]['value'], 'ci-retry-test-uid')

    def test_shared_deploy_handles_missing_previous_log(self) -> None:
        script = (ROOT / '.github/resources/scripts/deploy-kfp.sh').read_text()
        start = script.index('source "${C_DIR}/ci-mysql.sh"')
        end = script.index('# The TLS and kubernetes-native lanes', start)
        setup = """
C_DIR=.github/resources/scripts
EXIT_CODE=0
MULTI_USER=false
retry() { :; }
"""
        for db, expected in [('mysql', 1), ('pgx', 0)]:
            result = self.deploy(
                setup + script[start:end],
                DB_TYPE=db,
                CONTEXT='kind-kfp',
                MISSING_PREVIOUS='yes',
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.count('PATCH '), expected)

    def test_no_reset_for_existing_or_unrelated_failure(self) -> None:
        for changes in [
            dict(EXISTING='persistentvolumeclaim/mysql-pv-claim'),
            dict(CODE='MY-010119'),
            dict(EXISTING='error'),
            dict(CONTEXT='production'),
            dict(GITHUB_ACTIONS='false'),
        ]:
            with self.subTest(changes=changes):
                result = self.deploy(**changes)
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn('PATCH ', result.stdout)

    def test_existing_subpath_cannot_be_replaced(self) -> None:
        deployment = yaml.safe_load(
            (
                ROOT
                / 'manifests/kustomize/third-party/mysql/base/mysql-deployment.yaml'
            ).read_text()
        )
        deployment['metadata'].update(uid='test-uid', resourceVersion='123')
        deployment['spec']['template']['spec']['containers'][0]['volumeMounts'][
            0
        ]['subPath'] = 'existing'
        result = self.deploy(DEPLOYMENT=json.dumps(deployment))
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn('PATCH ', result.stdout)

    def test_healthy_startup_never_changes_mount(self) -> None:
        result = self.deploy(READY='yes')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertNotIn('PATCH ', result.stdout)

    def test_failed_mysql_rollout_after_sql_stops_api(self) -> None:
        result = self.deploy(READY='yes', ROLLOUT_ERROR='yes')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('MySQL TCP query ready', result.stdout)
        self.assertNotIn('api-rollout', result.stdout)

    def test_patch_failure_and_repeated_failure_stay_red(self) -> None:
        for changes in [dict(READY='no'), dict(PATCH_ERROR='yes')]:
            with self.subTest(changes=changes):
                result = self.deploy(**changes)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stdout.count('PATCH '), 1)
                self.assertNotIn('api-rollout', result.stdout)
