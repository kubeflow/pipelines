"""Verify the pinned MLMD upgrade lanes."""

import json
import os
import sqlite3
import subprocess
import sys
import tempfile
import unittest
from contextlib import closing
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[3]
RUNNER = ROOT / '.github/resources/scripts/run-mlmd-upgrade.sh'


class UpgradeWorkflowTest(unittest.TestCase):
    def test_ingress_drain_fixture_keeps_sql_run_terminal(self):
        run_id = '11111111-1111-1111-1111-111111111111'
        workflow_uid = '22222222-2222-2222-2222-222222222222'
        with tempfile.TemporaryDirectory() as directory:
            result = subprocess.run(
                [
                    'bash',
                    '-euc',
                    """
                    source .github/resources/scripts/mlmd-upgrade-ingress.sh
                    root=$1
                    fixture_workflow_uid=$3
                    kube=(get_workflow)
                    get_workflow() {
                      case "$5" in
                        json) echo '{"status":{"phase":"Succeeded"}}' ;;
                        jsonpath=*) echo "$fixture_workflow_uid" ;;
                      esac
                    }
                    # Capture the fixture update before cutover starts.
                    mysql_db() { printf '%s\\n' "$3"; exit 0; }
                    verify_upgrade_drain "$2" replayed-workflow
                    """,
                    'bash',
                    directory,
                    run_id,
                    workflow_uid,
                ],
                cwd=ROOT,
                check=True,
                capture_output=True,
                text=True,
                timeout=10,
            )

        with closing(sqlite3.connect(':memory:')) as db:
            db.execute(
                'CREATE TABLE run_details (UUID, State, Conditions, '
                'FinishedAtInSec, WorkflowRuntimeManifest)'
            )
            db.execute(
                'INSERT INTO run_details VALUES (?, ?, ?, ?, ?)',
                (run_id, 'SUCCEEDED', 'Succeeded', 1, '{"metadata":{}}'),
            )
            db.execute(result.stdout)
            row = db.execute(
                'SELECT State, Conditions, FinishedAtInSec, '
                "JSON_EXTRACT(WorkflowRuntimeManifest, '$.metadata.uid') "
                'FROM run_details WHERE UUID = ?',
                (run_id,),
            ).fetchone()
        self.assertEqual(('SUCCEEDED', 'Succeeded', None, workflow_uid), row)

    def test_upgrade_harness_provisions_node_before_shared_image_tests(self):
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/upgrade-test.yml').read_text()
        )
        steps = workflow['jobs']['upgrade-test']['steps']
        harness_index = next(
            index
            for index, step in enumerate(steps)
            if 'shared_ci_image_producer_test' in step.get('run', '')
        )
        node_setups = [
            step
            for step in steps[:harness_index]
            if step.get('uses', '').startswith('actions/setup-node@')
        ]
        self.assertEqual(
            1, len(node_setups), 'The upgrade harness needs Node on PATH'
        )
        self.assertNotIn('if', node_setups[0])
        self.assertEqual(
            'frontend/.nvmrc', node_setups[0]['with']['node-version-file']
        )

    def test_runner_rejects_the_old_five_argument_form(self):
        result = subprocess.run(
            [
                'bash',
                str(RUNNER),
                'cli-first',
                'release-api',
                'release-cli',
                'old-hold-image',
                'evidence',
            ],
            text=True,
            capture_output=True,
        )
        self.assertEqual(2, result.returncode)
        self.assertIn('Usage:', result.stderr)

    def test_upgrade_provisions_missing_gcc_after_cluster_cleanup(self):
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/upgrade-test.yml').read_text()
        )
        steps = workflow['jobs']['upgrade-test']['steps']
        names = [step['name'] for step in steps]
        self.assertIn('Ensure a C toolchain for the rehearsal build', names)
        setup_index = names.index(
            'Ensure a C toolchain for the rehearsal build'
        )
        self.assertLess(names.index('Create cluster'), setup_index)
        self.assertLess(
            setup_index, names.index('Build disposable migration binaries')
        )
        setup = steps[setup_index]
        self.assertNotIn('if', setup)

        # An empty PATH models cleanup removing gcc. Stub sudo to record the
        # package-manager calls without changing the test runner.
        with tempfile.TemporaryDirectory() as directory:
            result = subprocess.run(
                [
                    'bash',
                    '-ec',
                    'sudo() { printf "%s\\n" "$*"; }\nPATH=$1\n' + setup['run'],
                    'bash',
                    directory,
                ],
                env={**os.environ, 'BASH_ENV': ''},
                capture_output=True,
                check=True,
                text=True,
                timeout=10,
            )
        self.assertEqual(
            ['apt-get update', 'apt-get install -y build-essential'],
            result.stdout.splitlines(),
        )

    def test_preload_release_mysql_before_deploy(self) -> None:
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/upgrade-test.yml').read_text()
        )
        steps = workflow['jobs']['upgrade-test']['steps']
        names = [step.get('name') for step in steps]
        name = 'Preload MySQL for pinned KFP 2.18.0'
        self.assertIn(name, names)
        self.assertLess(names.index('Create cluster'), names.index(name))
        self.assertLess(
            names.index(name), names.index('Deploy pinned KFP 2.18.0')
        )
        preload = steps[names.index(name)]
        self.assertGreater(preload['timeout-minutes'], 0)
        self.assertNotIn('continue-on-error', preload)
        mocks = """
sleep() { :; }
docker() {
  echo "docker $*" >&2
  case "$1" in
    inspect) echo node-image ;;
    image) echo linux/arm64 ;;
    pull) [[ "$FAIL" != pull ]] ;;
    save) [[ "$FAIL" != save ]] && echo mysql:8.4 > "${@: -1}" ;;
  esac
}
kind() {
  echo "kind $*" >&2
  if [[ "$1" == get ]]; then echo test-upgrade-control-plane; return; fi
  [[ "$2" == image-archive && "$FAIL" != load ]] && grep -qx mysql:8.4 "${@: -1}"
}
"""
        for failure in ('', 'pull', 'save', 'load'):
            with self.subTest(failure=failure):
                result = subprocess.run(
                    ['bash', '-eo', 'pipefail', '-c', mocks + preload['run']],
                    cwd=ROOT,
                    env={
                        **os.environ,
                        'FAIL': failure,
                        'CLUSTER_NAME': 'test-upgrade',
                    },
                    capture_output=True,
                    text=True,
                    timeout=10,
                )
                self.assertEqual(
                    result.returncode == 0, not failure, result.stderr
                )
                output = result.stdout + result.stderr
                self.assertIn(
                    'docker pull --platform=linux/arm64 mysql:8.4', output
                )
                if failure != 'pull':
                    self.assertIn(
                        'docker save --platform=linux/arm64 mysql:8.4 -o ',
                        output,
                    )
                load = 'kind load image-archive --name test-upgrade '
                if failure in ('pull', 'save'):
                    self.assertNotIn('kind load', output)
                elif failure == 'load':
                    self.assertGreater(output.count(load), 1)
                else:
                    self.assertEqual(output.count(load), 1)

    def test_pinned_deploy_requires_mysql_before_api_rollout(self) -> None:
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/upgrade-test.yml').read_text()
        )
        deploy = next(
            step['run']
            for step in workflow['jobs']['upgrade-test']['steps']
            if step['name'] == 'Deploy pinned KFP 2.18.0'
        )
        mocks = """
kubectl() {
  if [[ "$*" == *'rollout status deployment/ml-pipeline'* ]]; then
    echo api-rollout
  elif [[ "$*" == *'exec deployment/mysql'* && "$*" == *'SELECT 1'* ]]; then
    echo "$SQL_RESULT"
  fi
}
timeout() { shift 3; "$@"; }
sleep() { SECONDS=$((SECONDS + 500)); }
"""
        for reply in ('0', '1'):
            with self.subTest(reply=reply):
                result = subprocess.run(
                    ['bash', '-eo', 'pipefail', '-c', mocks + deploy],
                    cwd=ROOT,
                    env={**os.environ, 'SQL_RESULT': reply},
                    capture_output=True,
                    text=True,
                    timeout=10,
                )
                self.assertEqual(reply == '1', 'api-rollout' in result.stdout)
                self.assertEqual(
                    reply == '1', result.returncode == 0, result.stderr
                )
                if reply == '0':
                    self.assertIn('MySQL did not accept', result.stderr)

    def test_upgrade_failure_retains_mysql_diagnostics(self) -> None:
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/upgrade-test.yml').read_text()
        )
        inspect = next(
            step['run']
            for step in workflow['jobs']['upgrade-test']['steps']
            if step['name'] == 'Inspect upgrade failure'
        )
        container = {
            'name': 'mysql',
            'imageID': 'mysql@sha256:abc',
            'restartCount': 1,
            'state': {'running': {}},
            'lastState': {'terminated': {'reason': 'OOMKilled'}},
        }
        pod = {
            'metadata': {'name': 'mysql-abc'},
            'status': {'containerStatuses': [container]},
        }
        mocks = """
kubectl() {
  case "$*" in
    *'get pods -l app=mysql -o json'*) echo "$PODS" ;;
    *'logs deployment/mysql -c mysql'*'--previous'*) echo unavailable >&2; return 1 ;;
    *'logs deployment/mysql -c mysql'*) echo current ;;
    *'logs deployment/ml-pipeline'*) echo api ;;
  esac
}
"""
        with tempfile.TemporaryDirectory() as temp:
            subprocess.run(
                ['bash', '-eo', 'pipefail', '-c', mocks + inspect],
                env={
                    **os.environ,
                    'RUNNER_TEMP': temp,
                    'PODS': json.dumps({'items': [pod]}),
                },
                stdout=subprocess.PIPE,
                check=True,
            )
            evidence = Path(temp) / 'mlmd-upgrade-evidence'
            self.assertEqual(
                json.loads((evidence / 'mysql-status.json').read_text()),
                [{'pod': 'mysql-abc', 'containers': [container]}],
            )
            self.assertEqual(
                (evidence / 'mysql-previous.log').read_text(), 'unavailable\n'
            )
            self.assertEqual(
                (evidence / 'mysql-current.log').read_text(), 'current\n'
            )
            self.assertEqual(
                (evidence / 'api-failure.log').read_text(), 'api\n'
            )

    def test_both_upgrade_modes_run_the_pinned_fixture(self):
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/upgrade-test.yml').read_text()
        )
        jobs = workflow['jobs']
        lane = jobs['upgrade-test']
        self.assertEqual(jobs['profile-upgrade-test']['if'], '${{ false }}')
        self.assertNotIn('if', lane)
        self.assertNotIn('if', jobs['image-artifacts-ready'])
        self.assertEqual(
            lane['strategy']['matrix']['upgrade_mode'],
            ['cli-first', 'startup-only'],
        )
        steps = {step['name']: step for step in lane['steps']}
        self.assertIn(
            '555bfa60a70da88c594960bdacfd78fa7c061043',
            steps['Deploy pinned KFP 2.18.0']['run'],
        )
        self.assertIn(
            'run-mlmd-upgrade.sh',
            steps['Verify pinned upgrade and rollback']['run'],
        )
        standalone_cli = steps['Build and verify the release migration CLI'][
            'run'
        ]
        self.assertIn('build-mlmd-migrate.sh', standalone_cli)
        self.assertIn('"$RUNNER_TEMP/mlmd-upgrade-evidence"', standalone_cli)
        upgrade = steps['Verify pinned upgrade and rollback']['run']
        self.assertIn('kfp-api-server:mlmd-rehearsal', upgrade)
        self.assertIn('"$RUNNER_TEMP/mlmd-rehearsal/mlmd-migrate"', upgrade)
        rehearsal = steps['Build disposable migration binaries']['run']
        self.assertIn('FROM kfp-api-server:upgrade-ci', rehearsal)
        self.assertIn('-tags=mlmd_migration_test', rehearsal)
        self.assertIn('"$evidence/image-cli-hold.log"', rehearsal)
        runner = RUNNER.read_text()
        self.assertIn('verify_mlmd_upgrade.py history ', runner)
        self.assertIn('mlmd-upgrade-helpers.sh', runner)
        self.assertIn('verify_cli_contention', runner)
        stages = [
            'verify_api legacy-baseline --legacy',
            '\nstart_startup_ddl_capture\n',
            'verify_api native-upgrade',
            'verify_api native-without-mlmd',
            '\nfinish_startup_ddl_capture\n',
            'verify_mlmd_upgrade.py runtime ',
            'DROP DATABASE mlpipeline; CREATE DATABASE mlpipeline',
            'verify_api legacy-rollback --legacy',
        ]
        positions = [runner.index(stage) for stage in stages]
        self.assertEqual(positions, sorted(positions))
        self.assertIn('transfer-receipts-before.tsv', runner)
        self.assertIn('transfer-receipts-after.tsv', runner)
        self.assertEqual(
            steps['Download and verify the target images']['with']['kind'],
            'all',
        )
        self.assertIn(
            'image-provenance.json', steps['Load the target API server']['run']
        )
        self.assertIn('candidate.json', runner)
        evidence = steps['Retain migration verification evidence']
        self.assertEqual(evidence['if'], '${{ !cancelled() }}')
        self.assertIn('matrix.upgrade_mode', evidence['with']['name'])
        self.assertEqual(
            evidence['with']['path'],
            '${{ runner.temp }}/mlmd-upgrade-evidence/',
        )
        self.assertIn(
            '"$RUNNER_TEMP/mlmd-upgrade-evidence"',
            steps['Verify pinned upgrade and rollback']['run'],
        )

    def test_cutover_installs_overlay_config_before_the_api(self):
        manifests = ROOT / '.github/resources/manifests/base'
        dns = yaml.safe_load((manifests / 'dns-config.yaml').read_text())
        dns['metadata']['namespace'] = 'kubeflow'
        deployment = yaml.safe_load(
            (manifests / 'apiserver-env.yaml').read_text()
        )
        deployment['metadata']['namespace'] = 'kubeflow'
        job = {'kind': 'Job', 'metadata': {'name': 'unrelated'}}
        command = [
            sys.executable,
            str(ROOT / '.github/resources/scripts/mlmd_upgrade_deployment.py'),
            'api:test',
            'startup-only',
        ]
        result = subprocess.run(
            command,
            input=yaml.safe_dump_all([job, deployment, dns]),
            text=True,
            capture_output=True,
            check=True,
        )
        config, api = yaml.safe_load_all(result.stdout)
        self.assertEqual(dns, config)
        self.assertEqual(0, api['spec']['replicas'])
        (container,) = api['spec']['template']['spec']['containers']
        self.assertEqual('api:test', container['image'])
        self.assertIn(
            {
                'name': 'METADATA_GRPC_SERVICE_HOST',
                'value': 'metadata-grpc-service',
            },
            container['env'],
        )
        for objects in ([deployment], [deployment, dns, dns]):
            result = subprocess.run(
                command,
                input=yaml.safe_dump_all(objects),
                text=True,
                capture_output=True,
            )
            self.assertNotEqual(0, result.returncode)
            self.assertIn(
                'expected one kubeflow ConfigMap named dns-config',
                result.stderr,
            )

    def test_disposable_upgrade_applies_and_revokes_scoped_mlmd_permissions(
        self,
    ) -> None:
        runner = RUNNER.read_text()
        apply_grant = runner.index('kubectl apply -f "$migration_rbac"')
        self.assertLess(
            runner.index('apply -f "$root/native-api.yaml"'),
            runner.index('render-migration-rbac.sh'),
        )
        self.assertLess(runner.index('render-migration-rbac.sh'), apply_grant)
        self.assertLess(
            apply_grant,
            runner.index(
                'scale deployment ml-pipeline --replicas=1', apply_grant
            ),
        )
        self.assertIn('delete --ignore-not-found -f "$migration_rbac"', runner)
        self.assertIn('revoke_migration_rbac ||', runner)
        self.assertLess(
            runner.index('\nrevoke_migration_rbac\n'),
            runner.index('rollout restart deployment/ml-pipeline'),
        )
