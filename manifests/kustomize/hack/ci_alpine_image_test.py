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
"""Verify the Alpine init containers use the preloaded tag only in CI."""

import unittest

from manifest_test_utils import render
from manifest_test_utils import REPO_ROOT


class CiAlpineImageTest(unittest.TestCase):

    @classmethod
    def setUpClass(cls) -> None:
        ci = REPO_ROOT / '.github/resources/manifests'
        cls.ci_resources = {
            path.parent.relative_to(ci):
                render(path.parent, allow_external_patches=True)
            for family in ('standalone', 'multiuser', 'kubernetes-native')
            for path in (ci / family).glob('*/kustomization.yaml')
        }
        cls.production_resources = {
            name: render(REPO_ROOT / 'manifests/kustomize/env' / name)
            for name in ('platform-agnostic', 'platform-agnostic-multi-user')
        }

    def test_alpine_init_containers_match_preload(self) -> None:
        self.assertTrue(self.ci_resources)
        inventory = REPO_ROOT / '.github/resources/runtime-base-images.txt'
        pins = [
            line for line in inventory.read_text().splitlines()
            if line.startswith('docker.io/alpine:') and '@' in line
        ]
        self.assertEqual(len(pins), 1)
        pin = pins[0]
        self.assertRegex(pin, r'^docker.io/alpine:[^@]+@sha256:[0-9a-f]{64}$')
        for overlay, resources in self.ci_resources.items():
            with self.subTest(overlay=overlay):
                self.check_helpers(resources, pin.split('@')[0])
        for overlay, resources in self.production_resources.items():
            with self.subTest(overlay=overlay):
                self.check_helpers(resources, pin)

    def test_storage_preload_coexists_with_alpine(self) -> None:
        for overlays, expected in ((self.ci_resources, 'IfNotPresent'),
                                   (self.production_resources, 'Always')):
            for overlay, resources in overlays.items():
                with self.subTest(overlay=overlay):
                    policies = [
                        container.get('imagePullPolicy') for obj in resources
                        if obj['kind'] == 'Deployment'
                        for container in obj['spec']['template']['spec'].get(
                            'initContainers', [])
                        if container['name'] == 'prepare-storage-credentials'
                    ]
                    self.assertEqual(policies, [expected])

    def check_helpers(self, resources: list[dict], expected: str) -> None:
        helpers = [
            container for obj in resources if obj['kind'] == 'Deployment'
            for container in obj['spec']['template']['spec'].get(
                'initContainers', [])
            if container['image'].startswith('docker.io/alpine:')
        ]
        self.assertEqual(len(helpers), 6)
        for container in helpers:
            self.assertEqual(container['image'], expected)
            self.assertEqual(
                container.get('imagePullPolicy', 'IfNotPresent'),
                'IfNotPresent',
            )


if __name__ == '__main__':
    unittest.main()
