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
import copy
import io
import json
import subprocess
import tempfile
import unittest
from contextlib import nullcontext
from pathlib import Path
from unittest.mock import Mock, patch

import third_party_upgrade_compatibility as compatibility


class CompatibilityTest(unittest.TestCase):
    def test_secret_credentials_string_and_encoded_data(self):
        self.assertEqual(
            compatibility.secret_credentials(
                {'data': {'accesskey': 'bWluaW8=', 'secretkey': 'bWluaW8xMjM='}}
            ),
            ('minio', 'minio123'),
        )
        self.assertEqual(
            compatibility.secret_credentials(
                {
                    'data': {'accesskey': 'b2xk', 'secretkey': 'bWluaW8xMjM='},
                    'stringData': {'accesskey': 'override'},
                }
            ),
            ('override', 'minio123'),
        )

    def test_invalid_secret_credentials_fail_closed(self):
        for secret in (
            {},
            {'data': {'accesskey': 'not base64'}},
            {'stringData': {'accesskey': '', 'secretkey': 'value'}},
            {'stringData': {'accesskey': 123, 'secretkey': 'value'}},
            {'data': {'accesskey': '/w==', 'secretkey': 'bWluaW8='}},
        ):
            with (
                self.subTest(secret=secret),
                self.assertRaisesRegex(ValueError, 'invalid or missing'),
            ):
                compatibility.secret_credentials(secret)

    def test_seed_uses_manifest_credentials_without_overwriting_secret(self):
        storage = [
            {
                'kind': 'Deployment',
                'spec': {
                    'template': {
                        'spec': {'containers': [{'image': 'seaweedfs:new'}]}
                    }
                },
            },
            {
                'kind': 'Secret',
                'metadata': {'name': 'mlpipeline-minio-artifact'},
                'stringData': {
                    'accesskey': 'manifest-user',
                    'secretkey': 'manifest-key',
                },
            },
        ]
        with (
            tempfile.TemporaryDirectory() as directory,
            patch.object(compatibility, 'apply') as apply,
            patch.object(compatibility, 'wait_ready'),
            patch.object(
                compatibility,
                'kubectl',
                return_value='{"metadata":{"uid":"same-pvc"}}',
            ),
            patch.object(
                compatibility,
                'forward',
                side_effect=lambda *args: nullcontext('http://localhost'),
            ),
            patch.object(compatibility, 'client') as client,
            patch.object(compatibility, 'verify_state'),
        ):
            credentials, uid = compatibility.seed_old_store(
                storage, 'seaweedfs:baseline', Path(directory)
            )
        self.assertEqual(credentials, ('manifest-user', 'manifest-key'))
        self.assertEqual(uid, 'same-pvc')
        self.assertEqual(
            storage[0]['spec']['template']['spec']['containers'][0]['image'],
            'seaweedfs:baseline',
        )
        self.assertFalse(
            any(
                obj['kind'] == 'Secret'
                for obj in apply.call_args_list[0].args[0]
            )
        )
        self.assertEqual(apply.call_args_list[1].args[0], storage)
        self.assertEqual(
            [call.args[1:] for call in client.call_args_list],
            [('manifest-user', 'manifest-key')],
        )

    def test_command_failure_surfaces_stderr(self):
        failure = subprocess.CalledProcessError(
            1, ['kubectl'], stderr='forbidden'
        )
        with (
            patch.object(compatibility.subprocess, 'run', side_effect=failure),
            patch('sys.stderr', new_callable=io.StringIO) as errors,
        ):
            with self.assertRaises(subprocess.CalledProcessError):
                compatibility.run('kubectl', 'apply')
        self.assertIn('forbidden', errors.getvalue())

    def test_cleanup_does_not_replace_original_failure(self):
        with (
            patch.object(
                compatibility,
                'run',
                side_effect=subprocess.CalledProcessError(1, ['kind']),
            ),
            patch('sys.stderr', new_callable=io.StringIO) as errors,
        ):
            with self.assertRaisesRegex(RuntimeError, 'original'):
                try:
                    raise RuntimeError('original validation failed')
                finally:
                    compatibility.delete_cluster()
        self.assertIn('Cluster cleanup failed', errors.getvalue())

    def test_baseline_image_is_read_from_rendered_base_ref(self):
        def store(image):
            return [
                {
                    'kind': 'Deployment',
                    'metadata': {'name': 'seaweedfs'},
                    'spec': {
                        'template': {
                            'spec': {
                                'containers': [
                                    {'name': 'seaweedfs', 'image': image}
                                ]
                            }
                        }
                    },
                }
            ]

        with (
            patch.object(
                compatibility,
                'rendered',
                side_effect=[store('candidate:4.50'), store('baseline:4.49')],
            ) as render,
            patch.object(
                compatibility,
                'seed_old_store',
                return_value=(('user', 'key'), 'pvc'),
            ) as seed,
            patch.object(
                compatibility, 'reconcile_profile', return_value={'data': {}}
            ) as reconcile,
            patch.object(
                compatibility,
                'forward',
                return_value=nullcontext('http://localhost'),
            ),
            patch.object(compatibility, 'client') as client,
            patch.object(compatibility, 'migrate_retained_policy') as migrate,
            patch.object(compatibility, 'upgrade_store') as upgrade,
            patch.object(compatibility, 'exercise_profile', return_value={}),
            patch.object(compatibility, 'verify_after_restart'),
            patch.object(compatibility, 'write_result') as result,
        ):
            compatibility.exercise(Path('evidence'), Path('baseline'))
        self.assertEqual(
            render.call_args_list[1].args[0],
            Path('baseline')
            / compatibility.SEAWEED.relative_to(compatibility.ROOT),
        )
        self.assertEqual(seed.call_args.args[1], 'baseline:4.49')
        reconcile.assert_called_once_with(
            Path('baseline')
            / compatibility.PROFILE.relative_to(compatibility.ROOT),
            Path('evidence'),
        )
        migrate.assert_called_once_with(client.return_value)
        upgrade.assert_called_once_with('candidate:4.50')
        result.assert_called_once_with(
            Path('evidence'), 'baseline:4.49', 'candidate:4.50', 'pvc'
        )

    def test_administrator_migration_preserves_extra_rules_and_metadata(self):
        policy = self.legacy_policy()
        deny = {
            'Effect': 'Deny',
            'Principal': '*',
            'Action': 's3:*',
            'Resource': 'arn:aws:s3:::mlpipeline/blocked/*',
        }
        policy['Id'] = 'customized-bucket'
        policy['Statement'].insert(0, deny)
        client = Mock()
        client.get_bucket_policy.return_value = {'Policy': json.dumps(policy)}
        compatibility.migrate_retained_policy(client)
        client.put_bucket_policy.assert_called_once()
        arguments = client.put_bucket_policy.call_args.kwargs
        self.assertEqual(arguments['Bucket'], compatibility.BUCKET)
        expected = copy.deepcopy(policy)
        root = next(
            rule
            for rule in expected['Statement']
            if rule.get('Sid') == 'AllowTopLevelDelimitedBrowse'
        )
        root.update(
            Sid='AllowEmptyPrefixDelimitedBrowse',
            Condition={'StringEquals': {'s3:prefix': '', 's3:delimiter': '/'}},
        )
        self.assertEqual(json.loads(arguments['Policy']), expected)

        client.get_bucket_policy.return_value = {'Policy': arguments['Policy']}
        compatibility.migrate_retained_policy(client)
        client.put_bucket_policy.assert_called_once()

    def test_administrator_migration_refuses_unrecognized_policies(self):
        for change in ('customized', 'collision', 'missing'):
            with self.subTest(change=change):
                policy = self.legacy_policy()
                if change == 'customized':
                    policy['Statement'][0]['Principal'] = {'AWS': 'restricted'}
                elif change == 'collision':
                    policy['Statement'].append(
                        {
                            'Sid': 'AllowEmptyPrefixDelimitedBrowse',
                            'Effect': 'Deny',
                        }
                    )
                else:
                    policy['Statement'] = []
                client = Mock()
                client.get_bucket_policy.return_value = {
                    'Policy': json.dumps(policy)
                }
                with self.assertRaises(subprocess.CalledProcessError):
                    compatibility.migrate_retained_policy(client)
                client.put_bucket_policy.assert_not_called()

    @staticmethod
    def legacy_policy():
        baseline = (
            compatibility.SEAWEED.parent / 'migrations/4.54-bucket-policy.json'
        )
        return json.loads(baseline.read_text())

    def test_ambiguous_baseline_image_fails(self):
        with self.assertRaisesRegex(ValueError, 'Expected one'):
            compatibility.storage_image([])

    def test_corrupted_persistent_object_fails(self):
        s3 = Mock()
        s3.get_object.return_value = {'Body': io.BytesIO(b'changed')}
        with self.assertRaisesRegex(AssertionError, 'changed during upgrade'):
            compatibility.verify_payload(s3, 'object')

    def test_missing_lifecycle_rule_fails(self):
        s3 = Mock()
        s3.get_object.return_value = {'Body': io.BytesIO(compatibility.PAYLOAD)}
        s3.get_bucket_lifecycle_configuration.return_value = {'Rules': []}
        with self.assertRaisesRegex(AssertionError, 'Lifecycle configuration'):
            compatibility.verify_state(s3)

    def test_persistent_data_and_lifecycle_pass(self):
        s3 = Mock()
        s3.get_object.return_value = {'Body': io.BytesIO(compatibility.PAYLOAD)}
        s3.get_bucket_lifecycle_configuration.return_value = {
            'Rules': [
                {
                    'ID': 'private-artifacts',
                    'Status': 'Enabled',
                    'Filter': {'Prefix': 'private-artifacts'},
                    'Expiration': {'Days': 30},
                }
            ]
        }
        compatibility.verify_state(s3)

    def test_lifecycle_scope_changes_fail(self):
        expected = {
            'ID': 'private-artifacts',
            'Status': 'Enabled',
            'Filter': {'Prefix': 'private-artifacts'},
            'Expiration': {'Days': 30},
        }
        for change in (
            {'Filter': {}},
            {'Filter': {'Prefix': ''}},
            {'Filter': {'Prefix': 'shared/'}},
            {'ID': 'other-rule'},
            {'Status': 'Disabled'},
            {'Expiration': {'Days': 31}},
        ):
            with self.subTest(change=change):
                s3 = Mock()
                s3.get_object.return_value = {
                    'Body': io.BytesIO(compatibility.PAYLOAD)
                }
                s3.get_bucket_lifecycle_configuration.return_value = {
                    'Rules': [{**expected, **change}]
                }
                with self.assertRaisesRegex(
                    AssertionError, 'Lifecycle configuration'
                ):
                    compatibility.verify_state(s3)

    def test_additional_lifecycle_rule_fails(self):
        s3 = Mock()
        s3.get_object.return_value = {'Body': io.BytesIO(compatibility.PAYLOAD)}
        s3.get_bucket_lifecycle_configuration.return_value = {
            'Rules': [
                {
                    'ID': 'private-artifacts',
                    'Status': 'Enabled',
                    'Filter': {'Prefix': 'private-artifacts'},
                    'Expiration': {'Days': 30},
                },
                {
                    'ID': 'shared',
                    'Status': 'Enabled',
                    'Filter': {'Prefix': 'shared/'},
                    'Expiration': {'Days': 30},
                },
            ]
        }
        with self.assertRaisesRegex(AssertionError, 'Lifecycle configuration'):
            compatibility.verify_state(s3)

    def test_reconciliation_sends_existing_credentials(self):
        secret = {
            'kind': 'Secret',
            'metadata': {'name': 'mlpipeline-minio-artifact'},
            'data': {'accesskey': 'test'},
        }
        token = {
            'kind': 'Secret',
            'metadata': {'name': 'pipeline-runner-token'},
            'type': 'kubernetes.io/service-account-token',
        }
        response = io.BytesIO(
            json.dumps({'attachments': [token, secret]}).encode()
        )
        with patch.object(
            compatibility.urllib.request, 'urlopen', return_value=response
        ) as request:
            self.assertEqual(
                compatibility.sync_profile('http://localhost', 'user', secret),
                secret,
            )
        observed = json.loads(request.call_args.args[0].data)
        self.assertEqual(
            observed['attachments']['Secret.v1'],
            {'user/mlpipeline-minio-artifact': secret},
        )

    def test_reconciliation_rejects_missing_or_ambiguous_artifact_secret(self):
        secret = {
            'kind': 'Secret',
            'metadata': {'name': 'mlpipeline-minio-artifact'},
        }
        for attachments in (
            [],
            [{'kind': 'Secret', 'metadata': {'name': 'token'}}],
            [secret, secret],
        ):
            with self.subTest(attachments=attachments):
                response = io.BytesIO(
                    json.dumps({'attachments': attachments}).encode()
                )
                with patch.object(
                    compatibility.urllib.request,
                    'urlopen',
                    return_value=response,
                ):
                    with self.assertRaisesRegex(
                        ValueError, 'Expected one artifact'
                    ):
                        compatibility.sync_profile('http://localhost', 'user')


if __name__ == '__main__':
    unittest.main()
