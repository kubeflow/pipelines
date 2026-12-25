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

import os
import subprocess
import tempfile
import unittest
from pathlib import Path

import yaml

SCRIPT = Path(__file__).with_name('deploy-kfp.sh')


class DeployKfpOrderTest(unittest.TestCase):
    def run_lite(self, tags: str = '') -> str:
        script = SCRIPT.resolve().parents[3] / 'test/deploy-pipeline-lite.sh'
        result = subprocess.run(
            [
                'bash',
                '-c',
                r"""
                git() {
                    if [[ $1 == tag ]]; then
                        if [[ $2 == --sort=v:refname ]]; then
                            printf '%s\n' $TAGS | sort -V
                        else
                            printf '%s\n' $TAGS | sort
                        fi
                    fi
                }
                which() { command -v "$1"; }
                kustomize() { if [[ $1 == edit ]]; then echo "$4"; fi; }
                kubectl() { if [[ $1 != get ]]; then echo "${PWD##*/} $*"; fi; }
                source "$1"
                """,
                'bash',
                str(script),
            ],
            env={
                'DIR': str(script.parents[1]),
                'KFP_DEPLOY_RELEASE': 'true' if tags else '',
                'TAGS': tags,
                'GCR_IMAGE_BASE_DIR': 'registry.example/kfp',
                'GCR_IMAGE_TAG': 'review',
            },
            capture_output=True,
            text=True,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        output = result.stdout
        self.assertLess(
            output.index('cluster-scoped-resources apply -f -'),
            output.index('crd/workflows.argoproj.io'),
        )
        self.assertLess(
            output.index('crd/workflows.argoproj.io'),
            output.index('dev apply -f -'),
        )
        return output

    def test_lite_working_tree_skips_application_wait(self) -> None:
        output = self.run_lite()
        self.assertIn('Deploying KFP in working directory', output)
        self.assertNotIn('crd/applications.app.k8s.io', output)

        overlay = (
            SCRIPT.resolve().parents[3]
            / 'manifests/kustomize/env/dev/kustomization.yaml'
        )
        selectors = {
            image['name']
            for image in yaml.safe_load(overlay.read_text())['images']
        }
        for source, target in {
            'api-server': 'api-server',
            'frontend': 'frontend',
            'persistence-agent': 'persistenceagent',
            'scheduled-workflow-controller': 'scheduledworkflow',
            'viewer-crd-controller': 'viewer-crd-controller',
        }.items():
            selector = f'ghcr.io/kubeflow/kfp-{source}'
            self.assertIn(selector, selectors)
            self.assertIn(
                f'{selector}=registry.example/kfp/{target}:review',
                output.splitlines(),
            )

    def test_lite_release_waits_for_application_before_dev(self) -> None:
        output = self.run_lite('2.18.3 2.9.0 3.0.0-rc.1 sdk-2.18.3 ui-evidence')
        self.assertIn('Deploying KFP release 2.18.3', output)
        self.assertLess(
            output.index('crd/applications.app.k8s.io'),
            output.index('dev apply -f -'),
        )

    def test_lite_3x_release_skips_application_wait(self) -> None:
        output = self.run_lite('2.18.3 3.0.0 3.0.0-rc.1 sdk-3.0.0 ui-evidence')
        self.assertIn('Deploying KFP release 3.0.0\n', output)
        self.assertNotIn('crd/applications.app.k8s.io', output)

    def test_istio_upgrade_waits_for_replacement_pods(self):
        with tempfile.TemporaryDirectory() as directory:
            kubectl = Path(directory) / 'kubectl'
            kubectl.write_text(
                """#!/bin/sh
case "$*" in
  *"wait --for=condition=Ready pods"*)
    echo 'Error from server (NotFound): pod deleted during rollout' >&2
    exit 1 ;;
  *"rollout status deployment/istiod deployment/istio-ingressgateway"*)
    echo 'Istio replacement deployments available' ;;
  *"apply -f manifests/kustomize/third-party/metacontroller/base/crd.yaml"*)
    exit 42 ;;  # Stop after the readiness gate.
esac
""",
                encoding='utf-8',
            )
            kubectl.chmod(0o755)
            result = subprocess.run(
                ['bash', str(SCRIPT.resolve()), '--multi-user'],
                cwd=directory,
                env={
                    # Exercise the rollout with fake kubectl and no CI artifacts.
                    'GITHUB_ACTIONS': 'false',
                    'PATH': directory + os.pathsep + os.environ['PATH'],
                },
                capture_output=True,
                text=True,
            )
            self.assertEqual(
                result.returncode, 42, result.stdout + result.stderr
            )
            self.assertIn(
                'Istio replacement deployments available', result.stdout
            )

    def test_profile_controller_readiness_overlaps_kfp_rollout(self):
        script = SCRIPT.read_text(encoding='utf-8')

        profile_apply = script.index('Installing Profile Controller Resources')
        kfp_apply = script.index('echo "Deploying ${TEST_MANIFESTS}..."')
        kfp_ready = script.index('wait_for_pods || EXIT_CODE=$?')
        profile_ready = script.index(
            'wait_for_readiness kubeflow '
            '"app.kubernetes.io/name=profile-controller"'
        )
        iam_ready = script.index('"${C_DIR}/wait-for-seaweedfs-iam.sh"')

        self.assertLess(profile_apply, kfp_apply)
        self.assertLess(kfp_apply, kfp_ready)
        self.assertLess(kfp_ready, profile_ready)
        self.assertLess(profile_ready, iam_ready)

    def test_multi_user_artifact_proxy_rejects_cache_disabled(self) -> None:
        """The multi-user artifact-proxy overlays keep the cache enabled, so
        the script must reject a request to disable it rather than ignore it.

        A stub kubectl (exit 42) proves the script stops at the guard,
        before any cluster operation.
        """
        with tempfile.TemporaryDirectory() as directory:
            kubectl = Path(directory) / 'kubectl'
            kubectl.write_text('#!/bin/sh\nexit 42\n')
            kubectl.chmod(0o755)
            env = {**os.environ, 'PATH': f'{directory}:{os.environ["PATH"]}'}

            for db_type in ('mysql', 'pgx'):
                with self.subTest(db_type=db_type):
                    result = subprocess.run(
                        [
                            str(SCRIPT),
                            '--multi-user',
                            '--artifact-proxy',
                            '--cache-disabled',
                            '--db-type',
                            db_type,
                        ],
                        env=env,
                        capture_output=True,
                        text=True,
                    )
                    self.assertEqual(result.returncode, 1, result.stderr)
                    self.assertIn(
                        'ARTIFACT_PROXY_ENABLED cannot be combined with '
                        'CACHE_DISABLED',
                        result.stderr,
                    )


if __name__ == '__main__':
    unittest.main()
