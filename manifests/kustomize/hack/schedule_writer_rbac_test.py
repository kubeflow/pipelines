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
"""Check handoff privileges in rendered standalone and multi-user installs."""

import json
import sys
import unittest

MULTI_USER = sys.argv.pop(1) == 'multi-user'
NAME = 'ml-pipeline-schedule-writer-handoff'
ACCOUNTS = {'ml-pipeline', 'ml-pipeline-scheduledworkflow'}


class ScheduleWriterRBACTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        remaining = sys.stdin.read().strip()
        cls.resources = []
        decoder = json.JSONDecoder()
        while remaining:
            resource, end = decoder.raw_decode(remaining)
            cls.resources.append(resource)
            remaining = remaining[end:].lstrip()

    def test_pod_identity_is_unambiguous(self) -> None:
        for deployment_name, container_name in (
            ('ml-pipeline', 'ml-pipeline-api-server'),
            ('ml-pipeline-scheduledworkflow', 'ml-pipeline-scheduledworkflow'),
        ):
            with self.subTest(deployment=deployment_name):
                deployment = next(
                    r
                    for r in self.resources
                    if r.get('kind') == 'Deployment'
                    and r['metadata']['name'] == deployment_name
                )
                container = next(
                    c
                    for c in deployment['spec']['template']['spec'][
                        'containers'
                    ]
                    if c['name'] == container_name
                )
                for name, path in (
                    ('POD_NAME', 'metadata.name'),
                    ('POD_NAMESPACE', 'metadata.namespace'),
                ):
                    self.assertEqual(
                        [
                            e['valueFrom']['fieldRef']['fieldPath']
                            for e in container['env']
                            if e['name'] == name
                        ],
                        [path],
                    )

    def test_handoff_is_scoped_to_multi_user(self) -> None:
        roles = [
            r
            for r in self.resources
            if r.get('kind') == 'Role' and r['metadata']['name'] == NAME
        ]
        bindings = [
            r
            for r in self.resources
            if r.get('kind') == 'RoleBinding' and r['metadata']['name'] == NAME
        ]
        self.assertEqual(len(roles), int(MULTI_USER))
        self.assertEqual(len(bindings), int(MULTI_USER))
        for role, account in (
            ('api', 'ml-pipeline'),
            ('controller', 'ml-pipeline-scheduledworkflow'),
        ):
            registry = f'ml-pipeline-schedule-writer-{role}'
            for kind in ('ConfigMap', 'Role', 'RoleBinding'):
                resources = [
                    r
                    for r in self.resources
                    if r.get('kind') == kind
                    and r['metadata']['name'] == registry
                ]
                self.assertEqual(len(resources), int(MULTI_USER))
                if not MULTI_USER:
                    continue
                resource = resources[0]
                namespace = roles[0]['metadata']['namespace']
                self.assertEqual(resource['metadata']['namespace'], namespace)
                if kind == 'Role':
                    self.assertEqual(
                        resource['rules'],
                        [
                            {
                                'apiGroups': [''],
                                'resources': ['configmaps'],
                                'resourceNames': [registry],
                                'verbs': ['update'],
                            }
                        ],
                    )
                if kind == 'RoleBinding':
                    self.assertEqual(resource['roleRef']['kind'], 'Role')
                    self.assertEqual(resource['roleRef']['name'], registry)
                    self.assertEqual(
                        resource['subjects'],
                        [
                            {
                                'kind': 'ServiceAccount',
                                'name': account,
                                'namespace': namespace,
                            }
                        ],
                    )

        # Catch moving the grant into another role, including standalone installs.
        for binding in self.resources:
            if binding.get('kind') not in ('RoleBinding', 'ClusterRoleBinding'):
                continue
            if not any(
                s.get('kind') == 'ServiceAccount' and s.get('name') in ACCOUNTS
                for s in binding.get('subjects', [])
            ):
                continue
            for role in self.resources:
                if (
                    role.get('kind') != binding['roleRef']['kind']
                    or role['metadata']['name'] != binding['roleRef']['name']
                ):
                    continue
                for rule in role.get('rules', []):
                    self.assertFalse(
                        '' in rule.get('apiGroups', [])
                        and 'pods' in rule.get('resources', [])
                        and {'patch', 'update'}.intersection(
                            rule.get('verbs', [])
                        ),
                        role['metadata']['name'],
                    )
        if not MULTI_USER:
            return
        role, binding = roles[0], bindings[0]
        namespace = role['metadata']['namespace']
        self.assertEqual(binding['metadata']['namespace'], namespace)
        self.assertEqual(
            binding['roleRef'],
            {
                'apiGroup': 'rbac.authorization.k8s.io',
                'kind': 'Role',
                'name': NAME,
            },
        )
        self.assertEqual(
            sorted(binding['subjects'], key=lambda s: s['name']),
            [
                {'kind': 'ServiceAccount', 'name': name, 'namespace': namespace}
                for name in sorted(ACCOUNTS)
            ],
        )
        self.assertEqual(
            role['rules'],
            [
                {
                    'apiGroups': [''],
                    'resources': ['pods'],
                    'verbs': ['get', 'list'],
                },
                {
                    'apiGroups': ['apps'],
                    'resources': ['deployments'],
                    'verbs': ['get', 'list'],
                },
                {
                    'apiGroups': ['apps'],
                    'resources': ['replicasets'],
                    'verbs': ['get'],
                },
                {
                    'apiGroups': [''],
                    'resources': ['configmaps'],
                    'resourceNames': [
                        'ml-pipeline-schedule-writer-api',
                        'ml-pipeline-schedule-writer-controller',
                    ],
                    'verbs': ['get'],
                },
            ],
        )


if __name__ == '__main__':
    unittest.main()
