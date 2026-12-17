# Copyright 2026 The Kubeflow Authors
# SPDX-License-Identifier: Apache-2.0
"""Check the pinned upgrade harness without a Kubernetes cluster."""

import io
import json
import os
import subprocess
import tempfile
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from unittest.mock import patch
from urllib.parse import parse_qsl, urlsplit

import mlmd_upgrade_deployment as deployment
import verify_mlmd_upgrade as runtime
import yaml

ROOT = Path(__file__).resolve().parents[3]


class UpgradeRuntimeTest(unittest.TestCase):
    def test_upgrade_children_use_only_the_selected_kind_cluster(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory)
            kubectl = path / 'kubectl'
            kubectl.write_text(
                """#!/usr/bin/env bash
set -eu
if [[ "$*" == 'config view --minify --flatten --raw --context kind-credential-test' ]]; then
  echo 'selected Kind config'
elif [[ "$*" == '-n kubeflow get deployment ml-pipeline -o json' ]]; then
  cat "$KUBECONFIG" > "$PROBE"
  echo "${KUBERNETES_SERVICE_HOST-unset} ${KUBERNETES_SERVICE_PORT-unset}" >> "$PROBE"
  exit 1  # Stop before fixture deployment.
else
  exit 2
fi
"""
            )
            kubectl.chmod(0o755)
            probe = path / 'credentials'
            result = subprocess.run(
                [
                    'bash',
                    '.github/resources/scripts/run-mlmd-upgrade.sh',
                    'cli-first',
                    'fixture-image',
                    '/usr/bin/true',
                    str(path / 'evidence'),
                ],
                cwd=ROOT,
                env={
                    **os.environ,
                    'PATH': f'{directory}:{os.environ["PATH"]}',
                    'TMPDIR': directory,
                    'CLUSTER_NAME': 'credential-test',
                    'KUBERNETES_SERVICE_HOST': 'runner-cluster',
                    'KUBERNETES_SERVICE_PORT': '443',
                    'PROBE': str(probe),
                },
                capture_output=True,
                text=True,
                timeout=10,
            )
            self.assertTrue(probe.exists(), result.stderr)
            self.assertEqual(
                ['selected Kind config', 'unset unset'],
                probe.read_text().splitlines(),
            )

    def test_candidate_runtime_restarts_controllers_and_excludes_data_services(
        self,
    ):
        resources = [
            {
                'kind': kind,
                'metadata': {
                    'name': name,
                    **(
                        {}
                        if kind.startswith('Cluster')
                        else {'namespace': 'kubeflow'}
                    ),
                },
                **({'spec': {}} if kind == 'Deployment' else {}),
            }
            for kind, names in deployment.RUNTIME_RESOURCES.items()
            for name in names
        ]
        source_data = [
            {
                'kind': 'Deployment',
                'metadata': {'name': name, 'namespace': 'kubeflow'},
            }
            for name in (
                'mysql',
                'metadata-grpc-deployment',
                'seaweedfs',
                'ml-pipeline',
            )
        ]
        selected = deployment.select_runtime_resources(
            [*resources, *source_data]
        )
        self.assertEqual(resources, selected)
        self.assertIn(
            'pipeline-runner.service-account-token',
            [
                resource['metadata']['name']
                for resource in selected
                if resource['kind'] == 'Secret'
            ],
        )
        self.assertEqual(
            {
                'workflow-controller': 1,
                'ml-pipeline-persistenceagent': 1,
                'ml-pipeline-scheduledworkflow': 1,
            },
            {
                resource['metadata']['name']: resource['spec'].get('replicas')
                for resource in selected
                if resource['kind'] == 'Deployment'
            },
        )
        with self.assertRaisesRegex(ValueError, 'workflow-controller'):
            deployment.select_runtime_resources(resources[:-3] + resources[-2:])

    def test_runtime_checks_the_scheduled_child_and_output(self):
        pipeline = (
            ROOT
            / 'test_data/sdk_compiled_pipelines/valid/critical'
            / 'producer_consumer_param_pipeline.yaml'
        )
        spec = yaml.safe_load(pipeline.read_text())
        producer_command = spec['deploymentSpec']['executors']['exec-producer'][
            'container'
        ]['command']
        # Capture exactly what the fixture writes to the STRING output file.
        producer_outputs = {}
        with tempfile.TemporaryDirectory() as directory:
            output_file = Path(directory) / 'output_value'
            for run_id, text in (
                ('one-off', 'after-upgrade-one-off'),
                ('scheduled-child', 'after-upgrade-recurring'),
            ):
                subprocess.run(
                    [*producer_command[:-2], text, str(output_file)],
                    cwd=directory,
                    timeout=10,
                    capture_output=True,
                    check=True,
                )
                producer_outputs[run_id] = output_file.read_bytes().decode()
        calls = []

        def request(path, *, method='GET', body=None, params=None):
            calls.append((method, path))
            if method == 'POST':
                if path == '/experiments':
                    return {'experiment_id': 'experiment'}
                if path in ('/runs', '/recurringruns'):
                    self.assertEqual('experiment', body['experiment_id'])
                    self.assertTrue(
                        all(
                            not task['cachingOptions']['enableCache']
                            for task in body['pipeline_spec']['root']['dag'][
                                'tasks'
                            ].values()
                        )
                    )
                    if path == '/runs':
                        return {'run_id': 'one-off'}
                    schedule = body['trigger']['periodic_schedule']
                    self.assertEqual(20, schedule['interval_second'])
                    return {'recurring_run_id': 'scheduled-job'}
                self.assertEqual('/recurringruns/scheduled-job:disable', path)
                return {}
            if path == '/runs':
                self.assertEqual('experiment', params['experiment_id'])
                return {
                    'runs': [
                        {
                            'run_id': 'scheduled-child',
                            'recurring_run_id': 'scheduled-job',
                        }
                    ]
                }
            if path == '/recurringruns/scheduled-job':
                return {'status': 'DISABLED'}
            _, _, run_id, *task_path = path.split('/')
            if not task_path:
                return {'run_id': run_id, 'state': 'SUCCEEDED'}
            if task_path == ['tasks']:
                return {
                    'tasks': [
                        {'name': name, 'task_id': name}
                        for name in ('producer', 'consumer')
                    ]
                }
            return {
                'state': 'SUCCEEDED',
                'outputs': {
                    'parameters': [
                        {
                            'parameter_key': 'output_value',
                            'value': producer_outputs[run_id],
                        }
                    ]
                },
            }

        def open_response(http_request, *, timeout):
            url = urlsplit(http_request.full_url)
            self.assertTrue(url.path.startswith('/apis/v2/'))
            self.assertEqual(timeout, 15)
            response = request(
                url.path.removeprefix('/apis/v2'),
                method=http_request.get_method(),
                body=json.loads(http_request.data)
                if http_request.data
                else None,
                params=dict(parse_qsl(url.query)),
            )
            return io.BytesIO(
                json.dumps(response).encode() if response else b''
            )

        stdout = io.StringIO()
        with (
            patch.object(runtime, 'urlopen', side_effect=open_response),
            redirect_stdout(stdout),
        ):
            runtime.main(['runtime', 'http://localhost', str(pipeline)])
        proof = json.loads(stdout.getvalue())
        self.assertEqual('one-off', proof['one_off']['run']['run_id'])
        self.assertEqual('scheduled-child', proof['recurring']['run']['run_id'])
        self.assertLess(
            calls.index(('GET', '/runs/scheduled-child/tasks/consumer')),
            calls.index(('POST', '/recurringruns/scheduled-job:disable')),
        )

        def wrong_output(path, **kwargs):
            if path == '/runs/scheduled-child/tasks/producer':
                return {'state': 'SUCCEEDED', 'outputs': {'parameters': []}}
            return request(path, **kwargs)

        with self.assertRaisesRegex(AssertionError, 'scheduled-child'):
            runtime.exercise_runtime(wrong_output, spec)

    def test_service_probes_detect_regular_and_native_istio_sidecars(self):
        regular_proxy = {'containers': [{'name': 'istio-proxy'}]}
        native_proxy = {
            'initContainers': [
                {'name': 'istio-proxy', 'restartPolicy': 'Always'}
            ]
        }
        for mesh, plain, failing_pod in (
            (native_proxy, {}, None),
            (regular_proxy, {}, None),
            ({}, {}, 'mlmd-probe-mesh'),
            (
                {'initContainers': [{'name': 'istio-proxy'}]},
                {},
                'mlmd-probe-mesh',
            ),
            (native_proxy, native_proxy, 'mlmd-probe-plain'),
        ):
            with (
                self.subTest(mesh=mesh, plain=plain),
                tempfile.TemporaryDirectory() as directory,
            ):
                app = {'containers': [{'name': 'probe'}]}
                result = subprocess.run(
                    [
                        'bash',
                        '-euc',
                        """
root="$1"
evidence="$root"
kube=(kubectl -n kubeflow)
observers=()
go() { touch "$3"; }
kubectl() {
  shift 2
  case "$1:$2" in
    get:pod/mlmd-probe-mesh) printf '%s\\n' "$mesh" ;;
    get:pod/mlmd-probe-plain) printf '%s\\n' "$plain" ;;
    exec:-i) cat >/dev/null ;;
    run:*|wait:*|exec:*) ;;
    *) return 2 ;;
  esac
}
source .github/resources/scripts/mlmd-upgrade-ingress.sh
wait_for_service_probe() { wait "${observers[-1]}"; }
start_upgrade_service_probes
""",
                        'bash',
                        directory,
                    ],
                    cwd=ROOT,
                    env={
                        **os.environ,
                        'mesh': json.dumps({'spec': {**app, **mesh}}),
                        'plain': json.dumps({'spec': {**app, **plain}}),
                    },
                    timeout=10,
                    capture_output=True,
                    text=True,
                    check=False,
                )
                if failing_pod:
                    self.assertEqual(1, result.returncode, result.stderr)
                    self.assertIn(failing_pod, result.stderr)
                else:
                    self.assertEqual(0, result.returncode, result.stderr)

    def test_ingress_cutover_forwards_measured_capacity(self):
        result = subprocess.run(
            [
                'bash',
                '-euc',
                """
root=/tmp
evidence="$root"
binary="$BASH"
ingress_primary=http://primary.kfp.test/pipeline
ingress_alternate=http://alternate.kfp.test/pipeline
available_disk_bytes=12345678
mlmd_database_bytes=12345
timeout() { printf '%s\\n' "$@"; }
source .github/resources/scripts/mlmd-upgrade-ingress.sh
run_upgrade_cutover
""",
            ],
            cwd=ROOT,
            timeout=10,
            capture_output=True,
            text=True,
            check=True,
        )
        self.assertEqual(
            [
                '120s',
                'bash',
                'backend/src/apiserver/migration/mlmd/cutover.sh',
                '--available-disk-bytes=12345678',
                '--mlmd-database-bytes=12345',
            ],
            result.stdout.splitlines(),
        )

    def test_offline_check_accepts_empty_endpoint_slices(self):
        for endpoints, expected in (
            (None, 0),
            ([], 0),
            ([{'conditions': {'ready': False}}], 0),
            ([{'conditions': {'ready': True}}], 1),
            ([{'conditions': {}}], 1),
        ):
            with (
                self.subTest(endpoints=endpoints),
                tempfile.TemporaryDirectory() as directory,
            ):
                result = subprocess.run(
                    [
                        'bash',
                        '-euc',
                        """
evidence="$1"
mode=cli-first
kube=(kubectl -n kubeflow)
kubectl() {
  case "$*" in
    *'get pods -l app=ml-pipeline'*) echo '{"items":[]}' ;;
    *'get endpointslices'*) printf '%s\\n' "$endpoint_slices" ;;
    *'get --raw'*) echo 'no endpoints available for service' >&2; return 1 ;;
    *) return 2 ;;
  esac
}
source .github/resources/scripts/mlmd-upgrade-ingress.sh
service_probe_pods=()
check_upgrade_ingress_offline() { :; }
check_upgrade_ingress() { :; }
verify_upgrade_api_unavailable
""",
                        'bash',
                        directory,
                    ],
                    cwd=ROOT,
                    env={
                        **os.environ,
                        'endpoint_slices': json.dumps(
                            {'items': [{'endpoints': endpoints}]}
                        ),
                    },
                    timeout=10,
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(expected, result.returncode, result.stderr)
                self.assertEqual(
                    expected == 0,
                    (Path(directory) / 'ingress-migration-direct.log').exists(),
                )

    def test_workflow_status_patch_uses_the_pinned_argo_resource(self):
        result = subprocess.run(
            [
                'bash',
                '-euc',
                """
kubectl() {
  if [[ "$*" == *--subresource=status* ]]; then
    echo 'Error from server (NotFound): workflows.argoproj.io "fixture" not found' >&2
    return 1
  fi
  [[ "$#" == 8 && "$1 $2 $3 $4 $5 $6 $7" == '-n kubeflow patch workflow fixture --type=merge -p' ]] || return 2
  jq -er '.status.phase' <<< "$8"
}
kube=(kubectl -n kubeflow)
source .github/resources/scripts/mlmd-upgrade-helpers.sh
patch_upgrade_workflow_status fixture '{"status":{"phase":"Running"}}'
patch_upgrade_workflow_status fixture '{"status":{"phase":"Succeeded"}}'
""",
            ],
            cwd=ROOT,
            timeout=10,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(0, result.returncode, result.stderr)
        self.assertEqual(['Running', 'Succeeded'], result.stdout.splitlines())

    def test_startup_schema_requires_native_tables_and_preserves_ids(
        self,
    ) -> None:
        before = {
            'jobs': 1104,
            'run_details': 1113,
            'tasks': 1114,
            'transfer_identities': 1115,
        }
        ready = {
            **before,
            'tasks': 1134,
            'transfer_identities': 1135,
            'artifacts': 1136,
            'artifact_tasks': 1137,
            'mlmd_migration_complete': 1138,
            'artifact_write_identities': 1139,
            'recurring_run_report_states': 1140,
            'runtime_runs': 1150,
            'runtime_tasks': 1151,
            'task_log_history': 1142,
        }
        missing_history = ready.copy()
        del missing_history['task_log_history']
        missing_identity = ready.copy()
        del missing_identity['artifact_write_identities']
        missing_fence = ready.copy()
        del missing_fence['recurring_run_report_states']
        missing_runtime = ready.copy()
        del missing_runtime['runtime_tasks']
        for case, ready_ids, restarted_ids, expected_failure in (
            ('expected cutover', ready, ready, None),
            (
                'missing generation fence table',
                missing_fence,
                missing_fence,
                'Missing expected native table recurring_run_report_states',
            ),
            (
                'rebuilt generation fence table on restart',
                ready,
                {**ready, 'recurring_run_report_states': 1141},
                '+mlpipeline/recurring_run_report_states\t1141',
            ),
            (
                'missing retry log history table',
                missing_history,
                missing_history,
                'Missing expected native table task_log_history',
            ),
            (
                'rebuilt retry log history table on restart',
                ready,
                {**ready, 'task_log_history': 1143},
                '+mlpipeline/task_log_history\t1143',
            ),
            (
                'missing native table',
                missing_identity,
                missing_identity,
                'Missing expected native table artifact_write_identities',
            ),
            (
                'missing KFP runtime table',
                missing_runtime,
                missing_runtime,
                'Missing expected native table runtime_tasks',
            ),
            (
                'unexpected native table',
                {**ready, 'unexpected': 1141},
                {**ready, 'unexpected': 1141},
                '+mlpipeline/unexpected',
            ),
            (
                'rebuilt released table',
                {**ready, 'jobs': 1141},
                {**ready, 'jobs': 1141},
                '+mlpipeline/jobs\t1141',
            ),
            (
                'rebuilt native table on restart',
                ready,
                {**ready, 'artifact_write_identities': 1141},
                '+mlpipeline/artifact_write_identities\t1141',
            ),
        ):
            with (
                self.subTest(case=case),
                tempfile.TemporaryDirectory() as directory,
            ):
                path = Path(directory)
                for stage, ids in (
                    ('before', before),
                    ('ready', ready_ids),
                    ('restarted', restarted_ids),
                ):
                    tables = sorted(ids)
                    (path / f'innodb-{stage}.tsv').write_text(
                        ''.join(
                            f'mlpipeline/{table}\t{ids[table]}\n'
                            for table in tables
                        )
                    )
                    (path / f'schema-{stage}.sql').write_text(
                        ''.join(
                            f'CREATE TABLE `{table}` (\n'
                            '  `id` bigint NOT NULL\n'
                            ') ENGINE=InnoDB;\n'
                            for table in tables
                        )
                    )
                result = subprocess.run(
                    [
                        'bash',
                        '-euc',
                        'source .github/resources/scripts/mlmd-upgrade-helpers.sh\n'
                        'verify_fixture_startup_schema "$1"',
                        'bash',
                        directory,
                    ],
                    cwd=ROOT,
                    timeout=10,
                    capture_output=True,
                    text=True,
                    check=False,
                )
                output = result.stdout + result.stderr
                if expected_failure is None:
                    self.assertEqual(0, result.returncode, output)
                else:
                    self.assertEqual(1, result.returncode, output)
                    self.assertIn(expected_failure, output)

    def test_mysql_replay_and_contention_share_the_verified_pod(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory)
            kubectl = path / 'kubectl'
            kubectl.write_text(
                """#!/usr/bin/env bash
set -euo pipefail
[[ "$1 $2" == '-n kubeflow' ]]
shift 2
case "$1" in
  rollout) [[ "$*" == *deployment/mysql* ]] ;;
  get)
    [[ "$2 $3 $4" == 'pods -l app=fixture' ]]
    printf '%s\n' '{"items":[{"metadata":{"name":"old","deletionTimestamp":"soon"},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]},"spec":{"containers":[{"name":"mysql"}]}},{"metadata":{"name":"chosen"},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]},"spec":{"containers":[{"name":"mysql"}]}}]}'
    ;;
  exec)
    [[ "${2#pod/} $3 $4" == 'chosen -c mysql' && "$*" == *--protocol=TCP* && "$*" == *--host=127.0.0.1* ]]
    if [[ "$*" == *mysqldump* ]]; then
      [[ "$*" != *connect-timeout* ]]
      printf 'backup\n'
    elif [[ "$*" == *'SELECT 1' ]]; then
      echo 1
    elif [[ "$*" == *IS_USED_LOCK* ]]; then
      cat "$AUDIT_DIR/owner"
    elif [[ "$*" == *--unbuffered* ]]; then
      IFS= read -r acquire
      [[ "$acquire" == *GET_LOCK* ]]
      echo 41 > "$AUDIT_DIR/owner"
      printf '41\t1\n'
      IFS= read -r release
      [[ "$release" == *RELEASE_LOCK* ]]
      echo NULL > "$AUDIT_DIR/owner"
      echo 1
    else
      [[ "$*" == *'-i -- mysql'* ]]
      cat > "$AUDIT_DIR/import"
    fi
    ;;
  *) exit 2 ;;
esac
"""
            )
            kubectl.chmod(0o755)
            cli = path / 'cli'
            cli.write_text(
                '#!/usr/bin/env bash\n'
                '[[ "$(cat "$AUDIT_DIR/owner")" == 41 ]] || exit 2\n'
                'echo "MLMD migration already in progress" >&2\n'
                'exit 1\n'
            )
            cli.chmod(0o755)
            result = subprocess.run(
                [
                    'bash',
                    '-ec',
                    """
set -u -o pipefail
deployment_selector() { echo app=fixture; }
source .github/resources/scripts/mlmd-upgrade-helpers.sh
wait_for_upgrade_mysql kubeflow
mysql_import <<< "fixture"
mysql_dump mlpipeline > "$AUDIT_DIR/dump"
verify_cli_contention "$AUDIT_DIR/contended.log" "$AUDIT_DIR/cli"
""",
                ],
                cwd=ROOT,
                env={
                    **os.environ,
                    'PATH': f'{directory}:{os.environ["PATH"]}',
                    'AUDIT_DIR': directory,
                },
                timeout=30,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(0, result.returncode, result.stderr)
            self.assertIn('pod/chosen', result.stdout)
            self.assertEqual('fixture\n', (path / 'import').read_text())
            self.assertEqual('backup\n', (path / 'dump').read_text())
            self.assertEqual('NULL\n', (path / 'owner').read_text())
