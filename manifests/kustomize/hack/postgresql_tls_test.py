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
"""Check the TLS connection between the API server and PostgreSQL."""

import json
import posixpath
import unittest
from typing import Any

from tensorboard_signing_key_test import REPO_ROOT, render, resource

Manifest = dict[str, Any]

TLS_OVERLAYS = {
    'user': 'manifests/kustomize/env/cert-manager/platform-agnostic-standalone-tls-postgresql',
    'ci': '.github/resources/manifests/standalone/postgresql-tls-enabled',
}


def container(deployment: Manifest, name: str) -> Manifest:
    return next(
        item
        for item in deployment['spec']['template']['spec']['containers']
        if item['name'] == name
    )


def volume(deployment: Manifest, name: str) -> Manifest:
    return next(
        item
        for item in deployment['spec']['template']['spec']['volumes']
        if item['name'] == name
    )


def mount_for(container_spec: Manifest, path: str) -> Manifest:
    """Return the volume mount that contains the file at path."""
    mounts = [
        mount
        for mount in container_spec['volumeMounts']
        if path.startswith(mount['mountPath'].rstrip('/') + '/')
    ]
    assert len(mounts) == 1, (path, mounts)
    return mounts[0]


class PostgreSQLTLSTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.overlays = {
            name: render(REPO_ROOT / path, allow_external_patches=True)
            for name, path in TLS_OVERLAYS.items()
        }

    def test_api_server_verifies_the_database_against_the_ca(self) -> None:
        for name, resources in self.overlays.items():
            with self.subTest(overlay=name):
                config = resource(
                    resources, 'ConfigMap', 'pipeline-install-config'
                )
                params = json.loads(config['data']['postgresExtraParams'])
                self.assertEqual(params['sslmode'], 'verify-full')

                deployment = resource(resources, 'Deployment', 'ml-pipeline')
                api = container(deployment, 'ml-pipeline-api-server')
                mount = mount_for(api, params['sslrootcert'])
                # A subPath mount would never see a rotated CA.
                self.assertNotIn('subPath', mount)
                self.assertTrue(mount['readOnly'])
                secret = volume(deployment, mount['name'])['secret']
                ca = resource(resources, 'Certificate', 'postgres-tls-ca')
                self.assertEqual(secret['secretName'], ca['spec']['secretName'])
                self.assertEqual(
                    secret['items'],
                    [
                        {
                            'key': 'ca.crt',
                            'path': posixpath.relpath(
                                params['sslrootcert'], mount['mountPath']
                            ),
                        }
                    ],
                )

    def test_server_certificate_is_issued_by_the_ca_for_the_database_host(
        self,
    ) -> None:
        for name, resources in self.overlays.items():
            with self.subTest(overlay=name):
                ca = resource(resources, 'Certificate', 'postgres-tls-ca')
                self.assertTrue(ca['spec']['isCA'])
                ca_issuer = resource(
                    resources, 'Issuer', 'postgres-tls-ca-issuer'
                )
                self.assertEqual(
                    ca_issuer['spec']['ca']['secretName'],
                    ca['spec']['secretName'],
                )

                server = resource(resources, 'Certificate', 'postgres-tls')
                self.assertFalse(server['spec'].get('isCA', False))
                self.assertEqual(
                    server['spec']['issuerRef'],
                    {'kind': 'Issuer', 'name': 'postgres-tls-ca-issuer'},
                )
                # verify-full checks the host the API server dials.
                config = resource(
                    resources, 'ConfigMap', 'pipeline-install-config'
                )
                host = config['data']['postgresHost']
                namespace = config['metadata']['namespace']
                for dns_name in (
                    host,
                    f'{host}.{namespace}',
                    f'{host}.{namespace}.svc',
                    f'{host}.{namespace}.svc.cluster.local',
                ):
                    self.assertIn(dns_name, server['spec']['dnsNames'])
                for certificate in (ca, server):
                    self.assertIn('duration', certificate['spec'])
                    self.assertIn('renewBefore', certificate['spec'])

    def test_postgres_serves_tls_and_refuses_plaintext(self) -> None:
        for name, resources in self.overlays.items():
            with self.subTest(overlay=name):
                deployment = resource(resources, 'Deployment', 'postgres')
                postgres = container(deployment, 'postgres')
                args = postgres['args']
                self.assertEqual(args[0], 'postgres')
                settings = dict(
                    value.split('=', 1)
                    for flag, value in zip(args[1::2], args[2::2])
                    if flag == '-c'
                )
                self.assertEqual(settings['ssl'], 'on')

                key_mount = mount_for(postgres, settings['ssl_key_file'])
                self.assertIs(
                    key_mount, mount_for(postgres, settings['ssl_cert_file'])
                )
                secret = volume(deployment, key_mount['name'])['secret']
                server = resource(resources, 'Certificate', 'postgres-tls')
                self.assertEqual(
                    secret['secretName'], server['spec']['secretName']
                )
                self.assertEqual(
                    sorted(item['key'] for item in secret['items']),
                    ['tls.crt', 'tls.key'],
                )
                self.assertEqual(secret['defaultMode'], 0o640)

                hba_mount = mount_for(postgres, settings['hba_file'])
                config_map = volume(deployment, hba_mount['name'])['configMap']
                hba = resource(resources, 'ConfigMap', config_map['name'])
                rules = [
                    line.split()
                    for line in hba['data']['pg_hba.conf'].splitlines()
                    if line.strip() and not line.lstrip().startswith('#')
                ]
                connection_types = {rule[0] for rule in rules}
                self.assertNotIn('host', connection_types)
                self.assertIn(
                    ['hostnossl', 'all', 'all', 'all', 'reject'], rules
                )
                self.assertIn(
                    ['hostssl', 'all', 'all', 'all', 'scram-sha-256'], rules
                )
                self.assertTrue(
                    all(
                        rule[0] in ('local', 'hostssl', 'hostnossl')
                        for rule in rules
                    )
                )

    def test_overlay_without_tls_still_requires_an_explicit_sslmode(
        self,
    ) -> None:
        resources = render(
            REPO_ROOT / 'manifests/kustomize/env/platform-agnostic-postgresql'
        )
        config = resource(resources, 'ConfigMap', 'pipeline-install-config')
        self.assertEqual(config['data']['postgresExtraParams'], '')
        self.assertFalse(
            any(item['kind'] == 'Certificate' for item in resources)
        )


if __name__ == '__main__':
    unittest.main()
