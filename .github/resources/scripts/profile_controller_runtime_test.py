# Copyright 2026 The Kubeflow Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import json
import re
import unittest
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[3]
CONTEXT = (
    'manifests/kustomize/base/installs/multi-user/pipelines-profile-controller'
)
COMPONENT = ROOT / CONTEXT
IMAGE = 'ghcr.io/kubeflow/kfp-profile-controller'


class ProfileControllerRuntimeTests(unittest.TestCase):
    def test_recipe_requires_hashed_wheels_from_a_pinned_python_base(
        self,
    ) -> None:
        self.assertTrue(
            (COMPONENT / 'Dockerfile').is_file(),
            'Missing dedicated profile runtime recipe',
        )
        recipe = (COMPONENT / 'Dockerfile').read_text().replace('\\\n', ' ')
        base = re.findall(r'^FROM (\S+)', recipe, flags=re.MULTILINE)
        self.assertEqual(len(base), 1)
        self.assertRegex(
            base[0], r'^python:3\.15\.\d+-slim-trixie@sha256:[0-9a-f]{64}$'
        )
        self.assertIn('COPY requirements.txt /tmp/requirements.txt', recipe)
        install = re.search(r'python -m pip install (.*?)&&', recipe, re.DOTALL)
        self.assertIsNotNone(install)
        for argument in (
            '--require-hashes',
            '--only-binary=:all:',
            '--no-cache-dir',
            '-r /tmp/requirements.txt',
        ):
            self.assertIn(argument, install.group(1))
        lock = (COMPONENT / 'requirements.txt').read_text().replace('\\\n', ' ')
        packages = {}
        for line in lock.splitlines():
            if not line.strip() or line.lstrip().startswith('#'):
                continue
            package = re.fullmatch(r'([a-zA-Z0-9_.-]+)==([^\s]+)(.*)', line)
            self.assertIsNotNone(package, line)
            hashes = package.group(3).split()
            self.assertTrue(hashes, package.group(1))
            for digest in hashes:
                self.assertRegex(digest, r'^--hash=sha256:[0-9a-f]{64}$')
            packages[package.group(1)] = package.group(2)
        self.assertIn('botocore', packages)
        self.assertIn('urllib3', packages)
        self.assertNotIn('awscli', packages)
        for line in (COMPONENT / 'requirements.in').read_text().splitlines():
            if line.strip() and not line.startswith('#'):
                name, version = line.split('==')
                self.assertEqual(packages[name], version)

    def test_runtime_upgrades_glibc_with_a_verified_security_floor(
        self,
    ) -> None:
        recipe = (COMPONENT / 'Dockerfile').read_text().replace('\\\n', ' ')
        command = re.search(r'apt-get install ([^&]+)', recipe)
        self.assertIsNotNone(command, 'missing Debian security upgrade')
        install = command.group(1).split()
        self.assertIn('--only-upgrade', install)
        self.assertIn('libc6', install)
        self.assertIn('libc-bin', install)
        self.assertIn('zlib1g', install)
        for package in ('libc6', 'libc-bin'):
            self.assertIn(
                "dpkg --compare-versions \"$(dpkg-query -W -f='${Version}' "
                f"{package})\" ge '2.41-12+deb13u5'",
                recipe,
            )
        self.assertLess(recipe.index('apt-get install'), recipe.index('USER '))

    def test_runtime_upgrades_packages_with_debian_security_fixes(self) -> None:
        # DSA-6607-1 (apt), DSA-6657-1 (libzstd) and DSA-6661-1 (shadow).
        recipe = (COMPONENT / 'Dockerfile').read_text().replace('\\\n', ' ')
        command = re.search(r'apt-get install ([^&]+)', recipe)
        self.assertIsNotNone(command, 'missing Debian security upgrade')
        install = command.group(1).split()
        self.assertIn('--only-upgrade', install)
        floors = {
            'apt': '3.0.4',
            'libapt-pkg7.0': '3.0.4',
            'libzstd1': '1.5.7+dfsg-1+deb13u1',
            'login.defs': '1:4.17.4-2+deb13u1',
            'passwd': '1:4.17.4-2+deb13u1',
            # OpenSSL 3.5.9 point-release update.
            'libssl3t64': '3.5.9-1~deb13u1',
            'openssl': '3.5.9-1~deb13u1',
            'openssl-provider-legacy': '3.5.9-1~deb13u1',
        }
        for package, floor in floors.items():
            self.assertIn(package, install)
            self.assertIn(
                "dpkg --compare-versions \"$(dpkg-query -W -f='${Version}' "
                f"{package})\" ge '{floor}'",
                recipe,
            )

    def test_runtime_identity_and_command_match_the_mounted_controller(
        self,
    ) -> None:
        self.assertTrue(
            (COMPONENT / 'Dockerfile').is_file(),
            'Missing dedicated profile runtime recipe',
        )
        recipe = (COMPONENT / 'Dockerfile').read_text()
        deployment = yaml.safe_load((COMPONENT / 'deployment.yaml').read_text())
        pod = deployment['spec']['template']['spec']
        container = next(
            item
            for item in pod['containers']
            if item['name'] == 'profile-controller'
        )
        command = json.loads(
            re.search(r'^CMD (.+)$', recipe, re.MULTILINE).group(1)
        )
        self.assertEqual(command, container['command'])
        self.assertEqual(command, ['python', '/hooks/sync.py'])
        identity = re.search(r'^USER (\d+):(\d+)$', recipe, re.MULTILINE)
        self.assertEqual(
            int(identity.group(1)), container['securityContext']['runAsUser']
        )
        self.assertEqual(
            int(identity.group(2)), container['securityContext']['runAsGroup']
        )
        self.assertTrue(container['securityContext']['runAsNonRoot'])
        self.assertEqual(container['image'].split(':')[0], IMAGE)
        self.assertIn(
            {'name': 'hooks', 'mountPath': '/hooks'}, container['volumeMounts']
        )
        self.assertTrue(
            any(
                item['name'] == 'hooks' and 'configMap' in item
                for item in pod['volumes']
            )
        )


if __name__ == '__main__':
    unittest.main()
