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
"""Check MySQL and Alpine references against the CI image archive."""

import shutil
import tempfile
import unittest
from pathlib import Path

from tensorboard_signing_key_test import REPO_ROOT, render, resource

CI_MYSQL_OVERLAYS = (
    'standalone/default',
    'standalone/cache-disabled',
    'standalone/proxy',
    'standalone/cache-disabled-proxy',
    'standalone/tls-enabled',
    'kubernetes-native/default',
    'kubernetes-native/cache-disabled',
    'multiuser/default',
    'multiuser/cache-disabled',
    'multiuser/artifact-proxy',
)
CI_POSTGRESQL_OVERLAYS = (
    'standalone/postgresql',
    'standalone/postgresql-cache-disabled',
    'standalone/postgresql-proxy',
    'standalone/postgresql-cache-disabled-proxy',
    'standalone/postgresql-tls-enabled',
    'multiuser/postgresql',
    'multiuser/postgresql-cache-disabled',
    'multiuser/postgresql-artifact-proxy',
)
PRODUCTION_OVERLAYS = ('platform-agnostic', 'platform-agnostic-multi-user')


def mysql_image_reference(image):
    return image.removeprefix('docker.io/').removeprefix('library/')


def mysql_container(resources):
    deployment = resource(resources, 'Deployment', 'mysql')
    return next(
        container
        for container in deployment['spec']['template']['spec']['containers']
        if container['name'] == 'mysql'
    )


class CiMysqlImageTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.ci_resources = {
            overlay: render(
                REPO_ROOT / '.github/resources/manifests' / overlay,
                allow_external_patches=True,
            )
            for overlay in CI_MYSQL_OVERLAYS + CI_POSTGRESQL_OVERLAYS
        }
        cls.production_resources = {
            overlay: render(REPO_ROOT / 'manifests/kustomize/env' / overlay)
            for overlay in PRODUCTION_OVERLAYS
        }
        cls.base_image = mysql_container(
            render(REPO_ROOT / 'manifests/kustomize/third-party/mysql/base')
        )['image']
        inventory = (
            REPO_ROOT / '.github/resources/runtime-base-images.txt'
        ).read_text()
        cls.mysql_acquisition_images = [
            mysql_image_reference(line.strip())
            for line in inventory.splitlines()
            if mysql_image_reference(line.strip()).startswith('mysql:')
        ]

    def test_alpine_init_containers_match_preload(self) -> None:
        inventory = REPO_ROOT / '.github/resources/runtime-base-images.txt'
        pins = [
            line
            for line in inventory.read_text().splitlines()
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

    def check_helpers(self, resources: list[dict], expected: str) -> None:
        helpers = [
            container
            for obj in resources
            if obj['kind'] == 'Deployment'
            for container in obj['spec']['template']['spec'].get(
                'initContainers', []
            )
            if container['image'].startswith('docker.io/alpine:')
        ]
        self.assertEqual(len(helpers), 3)
        for container in helpers:
            self.assertEqual(container['image'], expected)
            self.assertEqual(
                container.get('imagePullPolicy', 'IfNotPresent'),
                'IfNotPresent',
            )

    def test_acquisition_pin_matches_production_base(self):
        image = mysql_image_reference(self.base_image)
        self.assertRegex(image, r'^mysql:[^@\s]+@sha256:[0-9a-f]{64}$')
        self.assertEqual(self.mysql_acquisition_images, [image])

    def test_ci_uses_the_archived_tag_without_registry_resolution(self):
        self.assertEqual(len(self.mysql_acquisition_images), 1)
        archived_tag = self.mysql_acquisition_images[0].split('@', 1)[0]
        for overlay in CI_MYSQL_OVERLAYS:
            with self.subTest(overlay=overlay):
                container = mysql_container(self.ci_resources[overlay])
                self.assertEqual(
                    mysql_image_reference(container['image']), archived_tag
                )
                # A versioned tag defaults to IfNotPresent if omitted.
                self.assertEqual(
                    container.get('imagePullPolicy', 'IfNotPresent'),
                    'IfNotPresent',
                )

    def test_postgresql_overlays_do_not_deploy_mysql(self):
        for overlay in CI_POSTGRESQL_OVERLAYS:
            with self.subTest(overlay=overlay):
                mysql_deployments = [
                    item
                    for item in self.ci_resources[overlay]
                    if item['kind'] == 'Deployment'
                    and item['metadata']['name'] == 'mysql'
                ]
                self.assertEqual(mysql_deployments, [])

    def test_production_overlays_retain_the_digest_pin(self):
        for overlay in PRODUCTION_OVERLAYS:
            with self.subTest(overlay=overlay):
                container = mysql_container(self.production_resources[overlay])
                self.assertEqual(container['image'], self.base_image)


class PostgresqlTlsPreloadTest(unittest.TestCase):
    def test_only_ci_strips_helper_digests(self) -> None:
        version = '3.99'
        tag = f'docker.io/alpine:{version}'
        digest = 'sha256:' + 'a' * 64
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for folder in (
                'manifests/kustomize',
                '.github/resources/manifests',
            ):
                shutil.copytree(REPO_ROOT / folder, root / folder)
            production = (
                root
                / 'manifests/kustomize/env/cert-manager'
                / 'platform-agnostic-standalone-tls-postgresql'
            )
            ci = (
                root
                / '.github/resources/manifests/standalone/postgresql-tls-enabled'
            )
            # Simulate a production pin even when the checked-in image is tag-only.
            with (production / 'kustomization.yaml').open('a') as config:
                config.write(
                    '\nimages:\n  - name: docker.io/alpine\n'
                    f"    newTag: '{version}'\n    digest: {digest}\n"
                )
            for path, expected in ((production, f'{tag}@{digest}'), (ci, tag)):
                with self.subTest(overlay=path.name):
                    helpers = [
                        container['image']
                        for obj in render(
                            path, allow_external_patches=path == ci
                        )
                        if obj['kind'] == 'Deployment'
                        for container in obj['spec']['template']['spec'].get(
                            'initContainers', []
                        )
                        if container['name']
                        in ('wait-for-database', 'wait-for-ml-pipeline')
                    ]
                    self.assertEqual(helpers, [expected] * 3)


if __name__ == '__main__':
    unittest.main()
