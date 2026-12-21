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

SCRIPT = Path(__file__).with_name('deploy-kfp.sh')


class DeployKfpOrderTest(unittest.TestCase):
    def test_dev_install_examples_wait_for_required_crds(self) -> None:
        docs = SCRIPT.resolve().parents[3] / 'docs'
        for guide in (
            'operator-guides/installation.md',
            'sdk/source/installation.rst',
        ):
            text = (docs / guide).read_text(encoding='utf-8')
            start = text.index('export PIPELINE_VERSION=')
            end = text.index('\n', text.index('/env/dev?', start))
            commands = text[start:end].split('\n', 1)[1]
            for version in ('2.17.0', '2.18.2', '3.0.0', 'main'):
                with self.subTest(guide=guide, version=version):
                    result = subprocess.run(
                        [
                            'bash',
                            '-ec',
                            'kubectl() { echo "$*"; }\n' + commands,
                        ],
                        env={'PIPELINE_VERSION': version},
                        capture_output=True,
                        text=True,
                        check=True,
                    )
                    calls = result.stdout.splitlines()
                    self.assertIn('/cluster-scoped-resources?', calls[0])
                    self.assertIn('/env/dev?', calls[-1])
                    for call in calls[1:-1]:
                        self.assertTrue(call.startswith('wait '), call)
                        self.assertIn('condition=established', call)
                    waits = ' '.join(calls[1:-1])
                    self.assertIn('crd/workflows.argoproj.io', waits)
                    self.assertEqual(
                        'crd/applications.app.k8s.io' in waits,
                        version.startswith('2.'),
                    )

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
