# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0
"""Exercise CI MySQL startup with a simulated Kind cluster."""

import json
import os
import subprocess
import unittest
from pathlib import Path
from unittest.mock import patch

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
  if [[ -n ${EXPECTED_NAMESPACE:-} && "$*" == *"-n "* && "$*" != *"-n $EXPECTED_NAMESPACE "* ]]; then return 1; fi
  case "$*" in
    *'config current-context'*) echo "$CONTEXT" ;;
    *'get pvc mysql-pv-claim'*) [[ "$EXISTING" != error ]] || return 1; echo "$EXISTING" ;;
    *'exec deployment/mysql'*'SELECT 1'*)
      if [[ "$READY" == yes || ("$PATCHED" == yes && "$READY" == retry) ]]; then echo 1; else return 1; fi ;;
    *'get deployment mysql'*) echo "$DEPLOYMENT" ;;
    *'logs '*)
      if [[ "$*" == *--previous* && "$MISSING_PREVIOUS" == yes ]]; then return 1; fi
      if (( SECONDS < LOG_START )); then return 1; fi
      if [[ "$PATCHED" == yes && -n "${REPLACEMENT_LOG:-}" ]]; then
        echo "$REPLACEMENT_LOG"
      elif [[ "$*" == *--previous* ]]; then
        printf '%s\n' "$PREVIOUS_LOG"
      else
        printf '%s\n' "$CURRENT_LOG"
      fi ;;
    *'patch deployment mysql'*)
      echo "PATCH ${!#}"
      PATCHED=yes
      if [[ "$PATCH_ERROR" == yes ]]; then return 1; fi ;;
    *'rollout status deployment/mysql'*)
      # A crash-looping MySQL pod stays unavailable until recovery.
      [[ "$READY" == yes || "$PATCHED" == yes ]] || return 1
      if [[ "$PATCHED" == yes ]]; then SECONDS=$((SECONDS + ROLLOUT_SECONDS)); fi
      [[ "$ROLLOUT_ERROR" != yes ]] || return 1 ;;
    *'rollout status deployment/ml-pipeline'*) echo api-rollout ;;
  esac
}
"""


class MySQLFixtureTest(unittest.TestCase):
    def setUp(self) -> None:
        deployment = yaml.safe_load(
            (
                ROOT
                / 'manifests/kustomize/third-party/mysql/base/mysql-deployment.yaml'
            ).read_text()
        )
        deployment['metadata'].update(
            uid='test-uid', generation=4, resourceVersion='123'
        )
        self.deployment = deployment

    def deploy(
        self, script: str = DEPLOY, **overrides: str
    ) -> subprocess.CompletedProcess[str]:
        env = dict(
            os.environ,
            MISSING_PREVIOUS='no',
            GITHUB_ACTIONS='true',
            CONTEXT='kind-kfp-mlmd-upgrade',
            EXISTING='',
            PATCHED='no',
            READY='retry',
            CURRENT_LOG='[ERROR] [MY-010457] directory dirty\n[ERROR] [MY-010119] Aborting',
            PREVIOUS_LOG='',
            LOG_START='0',
            ROLLOUT_SECONDS='0',
            PATCH_ERROR='no',
            ROLLOUT_ERROR='no',
            DEPLOYMENT=json.dumps(self.deployment),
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

    def test_replacement_abort_reports_code_without_another_retry(self) -> None:
        result = self.deploy(
            READY='no',
            REPLACEMENT_LOG='[ERROR] [MY-012345] private\n[ERROR] [MY-010119] Aborting',
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout.count('PATCH '), 1)
        self.assertEqual(result.stderr.count('MY-012345'), 1)
        self.assertNotIn('private', result.stderr)
        self.assertIn('after recovery', result.stderr)

    def test_recovery_uses_the_checked_namespace(self) -> None:
        script = """
        source .github/resources/scripts/ci-mysql.sh
        bootstrap=$(new_ci_mysql_context fixture)
        wait_for_mysql_tcp fixture deployment/mysql 240 "$bootstrap"
        """
        result = self.deploy(script, EXPECTED_NAMESPACE='fixture')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('PATCH ', result.stdout)

    def test_partial_initialization_retries_once_before_api(self) -> None:
        result = self.deploy()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.count('PATCH '), 1)
        self.assertIn('api-rollout', result.stdout)
        self.assertIn(
            'MySQL startup aborted with error code: MY-010457', result.stderr
        )
        patch = json.loads(
            result.stdout.split('PATCH ', 1)[1].split('\nMySQL TCP', 1)[0]
        )
        self.assertEqual(
            patch[:2],
            [
                {'op': 'test', 'path': '/metadata/uid', 'value': 'test-uid'},
                {'op': 'test', 'path': '/metadata/generation', 'value': 4},
            ],
        )
        self.assertEqual(
            patch[2]['path'],
            '/spec/template/spec/containers/0/volumeMounts/0/subPath',
        )
        self.assertEqual(patch[2]['value'], 'ci-retry-test-uid')

    def test_shared_deploy_handles_missing_previous_log(self) -> None:
        script = (ROOT / '.github/resources/scripts/deploy-kfp.sh').read_text()
        start = script.index('source "${C_DIR}/ci-mysql.sh"')
        end = script.index('# The TLS and kubernetes-native lanes', start)
        setup = """
C_DIR=.github/resources/scripts
EXIT_CODE=0
retry() { :; }
"""
        for db, multi_user, expected in [
            ('mysql', 'false', 1),
            ('pgx', 'false', 0),
            ('mysql', 'true', 0),
        ]:
            with self.subTest(db=db, multi_user=multi_user):
                result = self.deploy(
                    setup + script[start:end],
                    DB_TYPE=db,
                    MULTI_USER=multi_user,
                    CONTEXT='kind-kfp',
                    MISSING_PREVIOUS='yes',
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.count('PATCH '), expected)

    def test_no_reset_for_existing_or_unrelated_failure(self) -> None:
        for changes in [
            dict(EXISTING='persistentvolumeclaim/mysql-pv-claim'),
            dict(CURRENT_LOG='[ERROR] [MY-010119]'),
            dict(EXISTING='error'),
            dict(CONTEXT='production'),
            dict(GITHUB_ACTIONS='false'),
        ]:
            with self.subTest(changes=changes):
                result = self.deploy(**changes)
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn('PATCH ', result.stdout)

    def test_rejects_modified_fixture(self) -> None:
        spec = self.deployment['spec']
        pod = spec['template']['spec']
        container = pod['containers'][0]
        mount = container['volumeMounts'][0]
        for obj, key, value in [
            (spec['strategy'], 'type', 'RollingUpdate'),
            (container, 'name', 'other'),
            (pod['volumes'][0]['persistentVolumeClaim'], 'claimName', 'other'),
            (mount, 'name', 'other'),
            (mount, 'mountPath', '/other'),
            (mount, 'subPath', 'existing'),
            (mount, 'subPathExpr', 'existing'),
        ]:
            with self.subTest(key=key):
                with patch.dict(obj, {key: value}):
                    result = self.deploy()
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn('PATCH ', result.stdout)

    def test_previous_only_failure_gets_fresh_readiness_budget(self) -> None:
        result = self.deploy(
            PREVIOUS_LOG='[ERROR] [MY-010457] dirty',
            CURRENT_LOG='',
            LOG_START='180',
            ROLLOUT_SECONDS='120',
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.count('PATCH '), 1)
        self.assertIn('MySQL TCP query ready', result.stdout)

    def test_reports_only_distinct_codes_from_aborted_container(self) -> None:
        result = self.deploy(
            PREVIOUS_LOG='[ERROR] [MY-010338] benign\n[ERROR] [MY-010020] detail\n[ERROR] [MY-010119] Aborting',
            CURRENT_LOG='[ERROR] [MY-010338] benign\n[ERROR] [MY-010021] unrelated',
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stderr.count('MY-010020'), 1)
        self.assertEqual(result.stderr.count('MY-010119'), 1)
        self.assertNotIn('MY-010338', result.stderr)
        self.assertNotIn('MY-010021', result.stderr)
        self.assertNotIn('detail', result.stderr)

    def test_repeated_abort_codes_reported_once_per_attempt(self) -> None:
        result = self.deploy(READY='no')
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout.count('PATCH '), 1)
        for code in ('MY-010457', 'MY-010119'):
            self.assertEqual(result.stderr.count(code), 2)

    def test_failed_recovery_rollout_stops_before_sql_retry(self) -> None:
        result = self.deploy(
            ROLLOUT_ERROR='yes',
            REPLACEMENT_LOG='[ERROR] [MY-012345] private\n[ERROR] [MY-010119] Aborting',
        )
        self.assertEqual(result.stderr.count('MY-012345'), 1)
        self.assertNotIn('private', result.stderr)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout.count('PATCH '), 1)
        self.assertNotIn('MySQL TCP query ready', result.stdout)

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
