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
"""Deployment and generation wiring for the supported KFP API."""

import importlib
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import yaml

ROOT = Path(__file__).resolve().parents[3]


def release_command_builder():
    """Import the releaser's version-bump command from this checkout."""
    with mock.patch.object(sys, 'path', [str(ROOT / 'release'), *sys.path]):
        commands = importlib.import_module('kfpr.commands')
    return commands.release_version_bump_command


class V2DeploymentContractTest(unittest.TestCase):
    def test_api_and_ui_probes_use_v2_healthz(self):
        for filename, count in (
            ('ml-pipeline-apiserver-deployment.yaml', 1),
            ('ml-pipeline-ui-deployment.yaml', 2),
        ):
            with self.subTest(deployment=filename):
                manifest = (
                    ROOT / 'manifests/kustomize/base/pipeline' / filename
                ).read_text()
                self.assertEqual(
                    manifest.count('path: /apis/v2/healthz'), count
                )
                self.assertNotIn('/apis/v1beta1', manifest)

    def test_modern_generation_only_generates_v2_clients(self):
        for path in (
            'Makefile',
            '.github/workflows/validate-generated-files.yml',
        ):
            with self.subTest(path=path):
                text = (ROOT / path).read_text()
                self.assertIn('v2', text)
                self.assertNotIn('v1beta1', text)

    def test_release_generates_legacy_api_only_when_protos_exist(self):
        release_command = release_command_builder()
        for legacy_protos in (False, True):
            with (
                self.subTest(legacy_protos=legacy_protos),
                tempfile.TemporaryDirectory() as temporary,
            ):
                root = Path(temporary)
                api = root / 'backend/api'
                (api / 'v1beta1').mkdir(parents=True)
                (api / 'v2').mkdir()
                (api / 'v2/run.proto').write_text(
                    (ROOT / 'backend/api/v2/run.proto').read_text()
                )
                if legacy_protos:
                    (api / 'v1beta1/run.proto').write_text('package legacy;')
                for path in (
                    'hack/generator.sh',
                    'build_kfp_server_api_python_package.sh',
                ):
                    generator = api / path
                    generator.parent.mkdir(parents=True, exist_ok=True)
                    generator.write_text(
                        '#!/bin/bash\nprintf "%s\\n" "$API_VERSION"\n'
                    )
                    generator.chmod(0o755)
                script = release_command(root, 'release-3.0', '2.17.3')[-1]
                # Exercise generation after the unrelated tool and manifest checks.
                generation = script.split(
                    '"$REPO_ROOT/manifests/kustomize/hack/release.sh" "$TAG_NAME"\n',
                    1,
                )[1]
                result = subprocess.run(
                    ['bash', '-ec', generation],
                    env={
                        **os.environ,
                        'REPO_ROOT': str(root),
                        'API_VERSION': 'stale',
                    },
                    check=True,
                    capture_output=True,
                    text=True,
                    timeout=10,
                )
                self.assertEqual(
                    result.stdout.splitlines(),
                    (['v1beta1'] if legacy_protos else []) + ['v2', 'v2'],
                )

    def test_backend_dev_targets_submit_ir_from_existing_sources(self):
        makefile = (ROOT / 'backend/src/v2/Makefile').read_text()
        self.assertIn('kfp run submit -f "$${tmp}/$*-spec.yaml"', makefile)
        self.assertIn('build/compiler --spec "$${tmp}/$*-spec.yaml"', makefile)
        self.assertIn('argo lint "$${tmp}/$*.yaml"', makefile)
        targets = re.findall(r'^pipeline/([\w/-]+):$', makefile, re.MULTILINE)
        self.assertTrue(targets)
        for target in targets:
            with self.subTest(target=target):
                source = (
                    ROOT
                    / 'test_data/sdk_compiled_pipelines/valid'
                    / (target + '.py')
                )
                self.assertTrue(source.is_file(), source)

    def test_native_backfill_rollout_uses_one_standalone_mysql_lane(self):
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/api-server-tests.yml').read_text()
        )
        job = workflow['jobs']['api-test-standalone']
        steps = job['steps']
        script = '.github/resources/scripts/native-backfill-rollout.sh'
        index, step = next(
            (index, step)
            for index, step in enumerate(steps)
            if step.get('run') == f'bash {script}'
        )
        self.assertEqual(
            steps[index - 1].get('uses'), './.github/actions/test-and-report'
        )
        # Every dimension that varies across the matrix must be pinned to
        # one supported value, so other API suites keep their cluster intact.
        selectors = dict(re.findall(r"matrix\.(\w+) == '([^']+)'", step['if']))
        retained = (
            'needs.image-artifacts-ready.outputs.argo_compatibility_version'
        )
        self.assertIn(f'matrix.argo_version == {retained}', step['if'])
        selectors['argo_version'] = '${{ ' + retained + ' }}'
        matrix = job['strategy']['matrix']
        for key, options in matrix.items():
            if key not in ('include', 'exclude') and len(options) > 1:
                self.assertIn(selectors.get(key), options)
        self.assertEqual(selectors['db_type'], 'mysql')
        self.assertEqual(selectors['proxy'], 'false')
        self.assertEqual(selectors['pod_to_pod_tls_enabled'], 'false')
        self.assertNotIn(selectors, matrix['exclude'])
        for extra in matrix['include']:
            self.assertFalse(
                all(extra.get(key) == value for key, value in selectors.items())
            )

    def test_native_backfill_source_probes_match_the_pinned_api(self):
        manifest = (
            ROOT
            / 'manifests/kustomize/base/pipeline/ml-pipeline-apiserver-deployment.yaml'
        )
        candidate = yaml.safe_load(manifest.read_text())
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            (directory / 'candidate.json').write_text(json.dumps(candidate))
            kubectl = directory / 'kubectl'
            # Stop at rollout after capturing the deployment sent to apply.
            kubectl.write_text(
                '#!/usr/bin/env bash\n'
                'case "$3" in\n'
                '  get) cat "$RUNNER_TEMP/candidate.json" ;;\n'
                '  apply) cat > "$RUNNER_TEMP/source.json" ;;\n'
                '  rollout) exit 42 ;;\n'
                '  exec|scale|delete) exit 0 ;;\n'
                '  *) exit 1 ;;\n'
                'esac\n'
            )
            kubectl.chmod(0o755)
            result = subprocess.run(
                [
                    'bash',
                    '.github/resources/scripts/native-backfill-rollout.sh',
                ],
                cwd=ROOT,
                env={
                    **os.environ,
                    'PATH': f'{directory}{os.pathsep}{os.environ["PATH"]}',
                    'RUNNER_TEMP': temporary,
                },
                capture_output=True,
                text=True,
                timeout=10,
            )
            self.assertEqual(result.returncode, 42, result.stderr)
            source = json.loads((directory / 'source.json').read_text())
        api = next(
            container
            for container in source['spec']['template']['spec']['containers']
            if container['name'] == 'ml-pipeline-api-server'
        )
        for probe in ('startupProbe', 'livenessProbe', 'readinessProbe'):
            with self.subTest(probe=probe):
                self.assertEqual(
                    api[probe]['httpGet'],
                    {'path': '/apis/v2/healthz', 'port': 8888},
                )

    def test_migrating_api_uses_liveness_port_in_the_tls_overlay(self) -> None:
        base_path = ROOT / 'manifests/kustomize/base/pipeline'
        tls_path = ROOT / (
            'manifests/kustomize/env/cert-manager/'
            'platform-agnostic-standalone-tls/patches'
        )
        filename = 'ml-pipeline-apiserver-deployment.yaml'
        base = yaml.safe_load((base_path / filename).read_text())
        patch = yaml.safe_load((tls_path / filename).read_text())
        api = base['spec']['template']['spec']['containers'][0]
        tls = patch['spec']['template']['spec']['containers'][0]
        self.assertEqual(tls['readinessProbe']['httpGet']['scheme'], 'HTTPS')
        for probe in ('livenessProbe', 'startupProbe'):
            self.assertEqual(
                api[probe]['httpGet'], {'path': '/livez', 'port': 'live'}
            )
            self.assertNotIn(probe, tls)

    def test_base_api_role_excludes_mlmd_migration_permissions(self):
        base = ROOT / 'manifests/kustomize/base/pipeline'
        role = yaml.safe_load(
            (base / 'ml-pipeline-apiserver-role.yaml').read_text()
        )
        self.assertFalse(
            any('deployments' in rule['resources'] for rule in role['rules'])
        )
        kustomization = yaml.safe_load(
            (base / 'kustomization.yaml').read_text()
        )
        self.assertNotIn(
            'ml-pipeline-migration-workflow-role.yaml',
            kustomization['resources'],
        )

    def _render_migration_rbac(
        self, namespace: str, service_account: str, *deployments: str
    ) -> tuple[subprocess.CompletedProcess[str], list[list[str]]]:
        renderer = (
            ROOT
            / 'manifests/kustomize/components/mlmd-maintenance/render-migration-rbac.sh'
        )
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            calls = directory / 'kubectl.jsonl'
            kubectl = directory / 'kubectl'
            kubectl.write_text(
                f'#!{sys.executable}\n'
                'import json, os, sys\n'
                'args = sys.argv[1:]\n'
                'with open(os.environ["RBAC_TEST_CALLS"], "a") as stream:\n'
                '    stream.write(json.dumps(args) + "\\n")\n'
                'if "get" in args and any(x.startswith("deployment/") for x in args):\n'
                '    print(os.environ["RBAC_TEST_SERVICE_ACCOUNT"])\n'
            )
            kubectl.chmod(0o700)
            result = subprocess.run(
                ['bash', str(renderer), namespace, *deployments],
                env={
                    **os.environ,
                    'PATH': f'{directory}{os.pathsep}{os.environ["PATH"]}',
                    'RBAC_TEST_CALLS': str(calls),
                    'RBAC_TEST_SERVICE_ACCOUNT': service_account,
                },
                check=False,
                capture_output=True,
                text=True,
            )
            return result, [
                json.loads(line) for line in calls.read_text().splitlines()
            ]

    def test_custom_migration_grant_uses_candidate_identity(self) -> None:
        cases = (
            (
                'kubeflow',
                'ml-pipeline',
                ('ml-pipeline', 'ml-pipeline-scheduledworkflow'),
            ),
            (
                'kfp-stage',
                'stage-api',
                ('stage-ml-pipeline', 'stage-scheduler', 'stage-released-api'),
            ),
            (
                'kfp-other',
                'stage-api',
                ('stage-ml-pipeline', 'stage-scheduler'),
            ),
        )
        cluster_bindings = set()
        for namespace, service_account, deployments in cases:
            with self.subTest(namespace=namespace):
                result, calls = self._render_migration_rbac(
                    namespace, service_account, *deployments
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(len(calls), 6)
                self.assertEqual(
                    calls[0][1:],
                    [
                        '-n',
                        namespace,
                        'get',
                        f'deployment/{deployments[0]}',
                        '-o',
                        'jsonpath={.spec.template.spec.serviceAccountName}',
                    ],
                )
                self.assertEqual(
                    calls[1][1:],
                    [
                        '-n',
                        namespace,
                        'get',
                        f'serviceaccount/{service_account}',
                        '-o',
                        'name',
                    ],
                )
                commands = {}
                for call in calls[2:]:
                    index = call.index('create')
                    self.assertEqual(
                        call[:index][1:],
                        ['-n', namespace]
                        if call[index + 1].startswith('role')
                        else [],
                    )
                    kind, name, *options = call[index + 1 :]
                    commands[kind] = (name, set(options))

                role, role_options = commands['role']
                self.assertEqual(
                    role_options,
                    {
                        '--verb=get',
                        '--resource=deployments.apps',
                        '--dry-run=client',
                        '-o',
                        'yaml',
                        *(f'--resource-name={name}' for name in deployments),
                    },
                )
                cluster_role, cluster_role_options = commands['clusterrole']
                self.assertEqual(
                    cluster_role_options,
                    {
                        '--verb=list',
                        '--resource=workflows.argoproj.io',
                        '--dry-run=client',
                        '-o',
                        'yaml',
                    },
                )
                for kind, reference in (
                    ('role', role),
                    ('clusterrole', cluster_role),
                ):
                    _, binding_options = commands[f'{kind}binding']
                    self.assertEqual(
                        binding_options,
                        {
                            f'--{kind}={reference}',
                            f'--serviceaccount={namespace}:{service_account}',
                            '--dry-run=client',
                            '-o',
                            'yaml',
                        },
                    )
                cluster_bindings.add(commands['clusterrolebinding'][0])
        self.assertEqual(len(cluster_bindings), len(cases))

    def test_migration_grant_refuses_an_unspecified_service_account(
        self,
    ) -> None:
        result, calls = self._render_migration_rbac(
            'kfp-stage', '', 'stage-ml-pipeline', 'stage-scheduler'
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('must name its ServiceAccount', result.stderr)
        self.assertEqual(len(calls), 1)
        self.assertEqual(result.stdout, '')

    def test_legacy_api_specs_reuse_existing_cluster_jobs(self):
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/api-server-tests.yml').read_text()
        )
        for name in (
            'api-test-standalone',
            'api-test-k8s-native',
            'api-test-multi-user',
        ):
            with self.subTest(job=name):
                steps = workflow['jobs'][name]['steps']
                self.assertEqual(
                    sum(
                        step.get('uses') == './.github/actions/create-cluster'
                        for step in steps
                    ),
                    1,
                )
                self.assertEqual(
                    sum(
                        step.get('uses') == './.github/actions/deploy'
                        for step in steps
                    ),
                    1,
                )
                tests = next(
                    step for step in steps if step['name'] == 'Run Tests'
                )
                self.assertEqual(
                    tests['uses'], './.github/actions/test-and-report'
                )
                self.assertNotIn(
                    'LEGACY_API_COMPATIBILITY_TESTS', tests.get('env', {})
                )
                self.assertEqual(
                    tests['with']['test_directory'], '${{ env.API_TESTS_DIR }}'
                )
        multi_user = next(
            step
            for step in workflow['jobs']['api-test-multi-user']['steps']
            if step['name'] == 'Configure Input Variables'
        )
        self.assertIn(
            'TEST_LABEL="($TEST_LABEL) || LegacyAPICompatibility"',
            multi_user['run'],
        )
        specs = (
            ROOT / 'backend/test/v2/api/legacy_compatibility_api_test.go'
        ).read_text()
        self.assertNotIn('LEGACY_API_COMPATIBILITY_TESTS', specs)
        self.assertNotIn('Skip(', specs)
        self.assertIn('constants.APIServerTests', specs)
        self.assertNotIn('config.UseLegacyAPIPrefix', specs)

    @unittest.skipUnless(shutil.which('kubectl'), 'requires kubectl kustomize')
    def test_url_fixture_setting_is_in_initial_api_deployment_only(
        self,
    ) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            overlay = root / '.github/resources/manifests/standalone/default'
            overlay.mkdir(parents=True)
            (overlay / 'kustomization.yaml').write_text(
                'resources: [api.yaml]\n'
            )
            shutil.copyfile(
                ROOT
                / 'manifests/kustomize/base/pipeline/ml-pipeline-apiserver-deployment.yaml',
                overlay / 'api.yaml',
            )
            # Render locally, capture the initial apply and stop at readiness.
            kubectl = root / 'kubectl'
            kubectl.write_text(
                """#!/bin/sh
case "$*" in
  kustomize*) exec "$REAL_KUBECTL" "$@" ;;
  "apply -f -") cat > applied.yaml ;;
esac
"""
            )
            kubectl.chmod(0o755)
            for enabled in (False, True):
                with self.subTest(enabled=enabled):
                    env = {
                        'PATH': directory + os.pathsep + os.environ['PATH'],
                        'REAL_KUBECTL': shutil.which('kubectl'),
                        'KFP_READINESS_PYTHON': '/usr/bin/false',
                    }
                    if enabled:
                        env['KFP_API_URL_FIXTURES'] = 'true'
                    result = subprocess.run(
                        [
                            'bash',
                            str(
                                ROOT / '.github/resources/scripts/deploy-kfp.sh'
                            ),
                        ],
                        cwd=root,
                        env=env,
                        capture_output=True,
                        text=True,
                    )
                    self.assertIn(
                        'Not all pods running', result.stdout, result.stderr
                    )
                    self.assertFalse(list(overlay.parent.glob('*.fixtures.*')))
                    applied = root / 'applied.yaml'
                    deployment = yaml.safe_load(applied.read_text())
                    applied.unlink()
                    containers = deployment['spec']['template']['spec'][
                        'containers'
                    ]
                    values = [
                        item['value']
                        for container in containers
                        if container['name'] == 'ml-pipeline-api-server'
                        for item in container['env']
                        if item['name'] == 'PIPELINE_URL_VALIDATION_ENABLED'
                    ]
                    self.assertEqual(values, ['false'] if enabled else [])

    def test_api_fixture_jobs_defer_port_forwarding(self):
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/api-server-tests.yml').read_text()
        )
        fixture_jobs = {
            name: job
            for name, job in workflow['jobs'].items()
            if any(
                step.get('uses') == './.github/actions/test-and-report'
                for step in job.get('steps', [])
            )
        }
        self.assertEqual(workflow['env'].get('KFP_API_URL_FIXTURES'), 'true')
        action = (
            ROOT / '.github/actions/test-and-report/action.yml'
        ).read_text()
        self.assertNotIn('kubectl set env deployment/ml-pipeline', action)
        self.assertIn(
            'rollout status deployment/pipeline-test-fixtures', action
        )
        self.assertTrue(fixture_jobs)
        for name, job in fixture_jobs.items():
            with self.subTest(job=name):
                deployments = [
                    step
                    for step in job['steps']
                    if step.get('uses') == './.github/actions/deploy'
                ]
                self.assertTrue(deployments)
                for deployment in deployments:
                    self.assertEqual(
                        deployment.get('with', {}).get('forward_port'),
                        'false',
                        'test-and-report must own the API port-forward '
                        'after fixture setup',
                    )

    def test_full_api_version_matrix_is_default_branch_only(self):
        workflow = yaml.safe_load(
            (ROOT / '.github/workflows/api-server-tests.yml').read_text()
        )
        job = workflow['jobs']['api-test-versions']
        self.assertEqual(
            job['if'],
            "${{ github.event_name == 'push' && github.ref == "
            "format('refs/heads/{0}', github.event.repository.default_branch) }}",
        )
        self.assertEqual(
            job['strategy']['matrix']['api_version'], ['v2', 'v2beta1']
        )
        self.assertEqual(
            set(job['strategy']['matrix']), {'api_version', 'k8s_version'}
        )
        self.assertEqual(len(job['strategy']['matrix']['k8s_version']), 1)
        steps = {step['name']: step for step in job['steps']}
        self.assertEqual(
            steps['Deploy KFP']['with']['pipeline_store'], 'database'
        )
        self.assertEqual(steps['Deploy KFP']['with']['db_type'], 'mysql')
        tests = steps['Run Tests']
        self.assertEqual(tests['uses'], './.github/actions/test-and-report')
        self.assertEqual(
            tests['with']['test_directory'], '${{ env.API_TESTS_DIR }}'
        )
        self.assertEqual(tests['with']['test_label'], '${{ env.TESTS_LABEL }}')
        self.assertEqual(
            tests['with']['use_legacy_api_prefix'],
            "${{ matrix.api_version == 'v2beta1' }}",
        )
        self.assertIn('${{ matrix.api_version }}', tests['with']['report_name'])

    def test_shared_action_passes_explicit_legacy_prefix_flag(self):
        action = yaml.safe_load(
            (ROOT / '.github/actions/test-and-report/action.yml').read_text()
        )
        self.assertEqual(
            action['inputs']['use_legacy_api_prefix']['default'], 'false'
        )
        step = next(
            step
            for step in action['runs']['steps']
            if step['name'] == 'Run Tests'
        )
        self.assertEqual(
            step['env']['INPUT_USE_LEGACY_API_PREFIX'],
            '${{ inputs.use_legacy_api_prefix }}',
        )
        script = step['run']
        prefix = script[
            script.index('API_PREFIX_FLAGS=()') : script.index(
                'BASE_IMAGE_FLAG=""'
            )
        ]
        self.assertIn(
            '"${API_PREFIX_FLAGS[@]}"',
            next(
                line
                for line in script.splitlines()
                if line.startswith('go run ')
            ),
        )
        for enabled, expected in [
            ('true', '-useLegacyAPIPrefix=true'),
            ('false', ''),
        ]:
            with self.subTest(enabled=enabled):
                result = subprocess.run(
                    [
                        'bash',
                        '--noprofile',
                        '--norc',
                        '-eo',
                        'pipefail',
                        '-c',
                        prefix + '\nprintf "%s" "${API_PREFIX_FLAGS[@]}"',
                    ],
                    env={**os.environ, 'INPUT_USE_LEGACY_API_PREFIX': enabled},
                    text=True,
                    capture_output=True,
                    check=True,
                )
                self.assertEqual(result.stdout, expected)

    def test_generator_rejects_missing_tasks_omitempty_fix(self):
        generator = (ROOT / 'backend/api/hack/generator.sh').read_text()
        guard = generator.split("if ! grep -Eq '^[[:space:]]*Tasks", 1)[1]
        guard = (
            "if ! grep -Eq '^[[:space:]]*Tasks"
            + guard.split('\nfi', 1)[0]
            + '\nfi'
        )
        subprocess.run(
            ['bash', '-eu', '-c', guard],
            cwd=ROOT,
            env={**os.environ, 'API_VERSION': 'v2'},
            check=True,
        )
        for field, succeeds in [
            ('Tasks []*V2PipelineTask `json:"tasks,omitempty"`', True),
            ('Tasks []*V2PipelineTask `json:"tasks"`', False),
            ('Tasks []*ChangedTask `json:"tasks,omitempty"`', False),
            ('Other string `json:"other"`', False),
        ]:
            with (
                self.subTest(field=field),
                tempfile.TemporaryDirectory() as directory,
            ):
                model = (
                    Path(directory)
                    / 'backend/api/v2/go_http_client/run_model/v2_run.go'
                )
                model.parent.mkdir(parents=True)
                model.write_text('\t' + field + '\n')
                result = subprocess.run(
                    ['bash', '-eu', '-c', guard],
                    cwd=directory,
                    env={**os.environ, 'API_VERSION': 'v2'},
                    text=True,
                    capture_output=True,
                )
                self.assertEqual(result.returncode == 0, succeeds)
                if not succeeds:
                    self.assertIn(
                        'update the go-swagger compatibility substitution',
                        result.stderr,
                    )

    def test_visualization_service_is_not_deployed_or_generated(self):
        for root in ('manifests/kustomize', '.github/resources/manifests'):
            for path in (ROOT / root).rglob('kustomization.yaml'):
                with self.subTest(path=path):
                    text = path.read_text()
                    for identifier in (
                        'ml-pipeline-visualization',
                        'kfp-visualization-server',
                        'Dockerfile.visualization',
                        'visualizationserver.yaml',
                    ):
                        self.assertNotIn(identifier, text)
        for path in (
            'backend/api/v2/visualization.proto',
            'backend/Dockerfile.visualization',
            'backend/src/apiserver/visualization/server.py',
            'frontend/src/apisv2/visualization',
        ):
            with self.subTest(path=path):
                self.assertFalse((ROOT / path).exists())
        for path in (
            'backend/api/v2/swagger/kfp_api_single_file.swagger.json',
            'docs/_static/kfp_api_single_file.swagger.json',
        ):
            with self.subTest(path=path):
                text = (ROOT / path).read_text()
                self.assertNotIn('VisualizationService', text)
                self.assertNotIn('/visualizations/', text)
        pipeline = (
            ROOT / 'manifests/kustomize/base/pipeline/kustomization.yaml'
        ).read_text()
        self.assertIn('ml-pipeline-viewer-crd-deployment.yaml', pipeline)
        self.assertIn('ml-pipeline-ui-deployment.yaml', pipeline)

    def test_v2_caching_is_configured_without_admission_webhook(self):
        self.assertFalse(
            (
                ROOT / 'manifests/kustomize/base/cache/kustomization.yaml'
            ).exists()
        )
        self.assertFalse(
            (
                ROOT
                / 'manifests/kustomize/base/cache-deployer/kustomization.yaml'
            ).exists()
        )
        overlay = (
            ROOT / '.github/resources/manifests/standalone/'
            'cache-disabled/cache-env.yaml'
        ).read_text()
        self.assertIn('name: CACHEENABLED', overlay)
        self.assertIn('value: "false"', overlay)


if __name__ == '__main__':
    unittest.main()
