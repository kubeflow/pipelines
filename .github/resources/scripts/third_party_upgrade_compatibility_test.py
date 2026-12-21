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
import io
import json
import subprocess
import sys
import tempfile
import unittest
import urllib.error
from contextlib import nullcontext
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

import third_party_upgrade_compatibility as compatibility


class CompatibilityTest(unittest.TestCase):
    def test_baseline_render_uses_loaded_migrator_without_replacing_storage(
        self,
    ):
        deployment = {
            'kind': 'Deployment',
            'metadata': {'name': 'seaweedfs'},
            'spec': {
                'template': {
                    'spec': {
                        'containers': [
                            {'name': 'seaweedfs', 'image': 'storage:baseline'}
                        ],
                        'initContainers': [
                            {
                                'name': 'prepare-storage-credentials',
                                'image': 'apiserver:dummy',
                            }
                        ],
                    }
                }
            },
        }
        with (
            patch.object(
                compatibility, 'run', return_value=json.dumps(deployment)
            ),
            patch.object(compatibility, 'CONTROLLER_IMAGE', 'candidate:loaded'),
        ):
            actual = compatibility.rendered(
                Path('/baseline')
                / compatibility.SEAWEED.relative_to(compatibility.ROOT)
            )
        spec = actual[0]['spec']['template']['spec']
        self.assertEqual(spec['containers'][0]['image'], 'storage:baseline')
        self.assertEqual(spec['initContainers'][0]['image'], 'candidate:loaded')
        self.assertEqual(
            spec['initContainers'][0]['imagePullPolicy'], 'IfNotPresent'
        )

    def test_current_and_legacy_baselines_are_both_exercised(self) -> None:
        with (
            tempfile.TemporaryDirectory() as directory,
            patch.object(compatibility, 'exercise') as exercise,
            patch.object(compatibility, 'kubectl') as kubectl,
        ):
            evidence = Path(directory)
            compatibility.exercise_baselines(
                evidence, Path('current'), Path('legacy')
            )
            self.assertEqual(exercise.call_count, 2)
            self.assertEqual(
                exercise.call_args_list[0].args, (evidence, Path('current'))
            )
            self.assertEqual(
                exercise.call_args_list[1].args,
                (evidence / 'legacy-credential-migration', Path('legacy')),
            )
            self.assertEqual(
                exercise.call_args_list[1].kwargs, {'require_legacy': True}
            )
            self.assertTrue((evidence / 'legacy-credential-migration').is_dir())
            kubectl.assert_called_once_with(
                'delete',
                'namespace',
                'kubeflow',
                '--wait=true',
                '--timeout=180s',
            )

    def test_legacy_baseline_rejects_already_rotated_credentials(self) -> None:
        with (
            patch.object(compatibility, 'rendered', return_value=[]),
            patch.object(compatibility, 'storage_image', return_value='image'),
            patch.object(
                compatibility,
                'seed_old_store',
                return_value=(('generated', 'generated-secret'), 'pvc'),
            ),
            patch.object(compatibility, 'verify_workload_drain') as drain,
        ):
            with self.assertRaisesRegex(AssertionError, 'Legacy baseline'):
                compatibility.exercise(
                    Path('evidence'), Path('baseline'), require_legacy=True
                )
            drain.assert_not_called()

    def test_fresh_bootstrap_closes_plain_sdk_clients(self) -> None:

        class ClientError(Exception):
            def __init__(self, response, operation):
                self.response = response
                super().__init__(operation)

        authorized = Mock(spec=['list_users', 'close'])
        invalid = Mock(spec=['list_users', 'close'])
        invalid.list_users.side_effect = ClientError(
            {
                'Error': {'Code': 'AccessDenied'},
                'ResponseMetadata': {'HTTPStatusCode': 403},
            },
            'ListUsers',
        )
        credentials = ('generated-key', 'generated-secret')
        secret = {
            'stringData': dict(zip(('accesskey', 'secretkey'), credentials))
        }
        with (
            tempfile.TemporaryDirectory() as directory,
            patch.dict(
                sys.modules,
                {
                    'botocore.exceptions': SimpleNamespace(
                        ClientError=ClientError
                    ),
                },
            ),
            patch.object(compatibility, 'rendered', return_value=[]),
            patch.object(compatibility, 'apply'),
            patch.object(compatibility, 'wait_ready'),
            patch.object(
                compatibility, 'kubectl', return_value=json.dumps(secret)
            ),
            patch.object(
                compatibility,
                'forward',
                side_effect=lambda *args: nullcontext('http://localhost'),
            ),
            patch.object(compatibility, 'require_authentication_rejection'),
            patch.object(
                compatibility, 'iam_client', side_effect=[authorized, invalid]
            ),
            patch.object(compatibility, 'upgrade_store'),
            patch.object(
                compatibility,
                'current_admin_credentials',
                return_value=credentials,
            ),
            patch.object(compatibility, 'verify_manifest_reapply'),
        ):
            compatibility.verify_fresh_bootstrap(Path(directory))
        authorized.list_users.assert_called_once_with()
        authorized.close.assert_called_once_with()
        invalid.close.assert_called_once_with()

    def test_workload_drain_closes_plain_sdk_clients(self) -> None:
        s3 = Mock(spec=['head_bucket', 'close'])
        iam = Mock(spec=['list_users', 'close'])
        state = {
            'metadata': {
                'annotations': {
                    'pipelines.kubeflow.org/storage-credential-phase': 'DrainingWorkloads'
                }
            }
        }

        def kubectl(*args, **kwargs):
            if args[:2] == ('get', 'secret'):
                return json.dumps(state)
            if args[:2] == ('get', 'pod'):
                return json.dumps({'status': {'phase': 'Running'}})
            return ''

        with (
            tempfile.TemporaryDirectory() as directory,
            patch.object(
                compatibility, 'storage_image', return_value='seaweedfs:test'
            ),
            patch.object(compatibility, 'apply'),
            patch.object(compatibility, 'kubectl', side_effect=kubectl),
            patch.object(
                compatibility,
                'forward',
                side_effect=lambda *args: nullcontext('http://localhost'),
            ),
            patch.object(compatibility, 'client', return_value=s3),
            patch.object(compatibility, 'iam_client', return_value=iam),
            patch.object(compatibility, 'wait_migration_complete'),
        ):
            compatibility.verify_workload_drain(
                [], ('minio', 'minio123'), Path(directory)
            )
        s3.head_bucket.assert_called_once_with(Bucket=compatibility.BUCKET)
        s3.close.assert_called_once_with()
        iam.list_users.assert_called_once_with()
        iam.close.assert_called_once_with()

    def test_old_credentials_probes_close_plain_sdk_clients(self) -> None:

        class ClientError(Exception):
            def __init__(
                self, status: int, code: str = 'InvalidAccessKeyId'
            ) -> None:
                self.response = {
                    'ResponseMetadata': {'HTTPStatusCode': status},
                    'Error': {'Code': code},
                }

        for accepted in (None, 's3', 'iam'):
            with self.subTest(accepted=accepted):
                s3 = Mock(spec=['get_bucket_location', 'close'])
                iam = Mock(spec=['list_users', 'close'])
                if accepted != 's3':
                    s3.get_bucket_location.side_effect = ClientError(403)
                if accepted != 'iam':
                    iam.list_users.side_effect = ClientError(
                        403, 'InvalidClientTokenId'
                    )
                with (
                    patch.dict(
                        sys.modules,
                        {
                            'botocore.exceptions': SimpleNamespace(
                                ClientError=ClientError
                            ),
                        },
                    ),
                    patch.object(
                        compatibility,
                        'forward',
                        side_effect=lambda *args: nullcontext(
                            'http://localhost'
                        ),
                    ),
                    patch.object(compatibility, 'client', return_value=s3),
                    patch.object(compatibility, 'iam_client', return_value=iam),
                ):
                    if accepted is None:
                        compatibility.verify_old_credentials_rejected(
                            ('old', 'old-secret'),
                            ('new', 'new-secret'),
                            Path('.'),
                        )
                    else:
                        with self.assertRaisesRegex(
                            AssertionError, 'still accepted'
                        ):
                            compatibility.verify_old_credentials_rejected(
                                ('old', 'old-secret'),
                                ('new', 'new-secret'),
                                Path('.'),
                            )
                s3.close.assert_called_once_with()
                if accepted != 's3':
                    iam.close.assert_called_once_with()
                else:
                    iam.close.assert_not_called()

    def test_unchanged_shipped_credentials_still_require_revocation(
        self,
    ) -> None:

        class ClientError(Exception):
            def __init__(
                self, status: int, code: str = 'InvalidAccessKeyId'
            ) -> None:
                self.response = {
                    'ResponseMetadata': {'HTTPStatusCode': status},
                    'Error': {'Code': code},
                }

        for accepted in (None, 's3', 'iam'):
            with self.subTest(accepted=accepted):
                s3 = Mock(spec=['get_bucket_location', 'close'])
                iam = Mock(spec=['list_users', 'close'])
                if accepted != 's3':
                    s3.get_bucket_location.side_effect = ClientError(403)
                if accepted != 'iam':
                    iam.list_users.side_effect = ClientError(
                        403, 'InvalidClientTokenId'
                    )
                with (
                    patch.dict(
                        sys.modules,
                        {
                            'botocore.exceptions': SimpleNamespace(
                                ClientError=ClientError
                            ),
                        },
                    ),
                    patch.object(
                        compatibility,
                        'forward',
                        side_effect=lambda *args: nullcontext(
                            'http://localhost'
                        ),
                    ),
                    patch.object(compatibility, 'client', return_value=s3),
                    patch.object(compatibility, 'iam_client', return_value=iam),
                ):
                    if accepted is None:
                        compatibility.verify_old_credentials_rejected(
                            ('minio', 'minio123'),
                            ('minio', 'minio123'),
                            Path('.'),
                        )
                    else:
                        with self.assertRaisesRegex(
                            AssertionError, 'still accepted'
                        ):
                            compatibility.verify_old_credentials_rejected(
                                ('minio', 'minio123'),
                                ('minio', 'minio123'),
                                Path('.'),
                            )
                s3.close.assert_called_once_with()
                if accepted != 's3':
                    iam.close.assert_called_once_with()
                else:
                    iam.close.assert_not_called()

    def test_authorization_denial_is_not_credential_revocation(self) -> None:

        class ClientError(Exception):
            def __init__(self, code):
                self.response = {
                    'ResponseMetadata': {'HTTPStatusCode': 403},
                    'Error': {'Code': code},
                }

        for listener in ('s3', 'iam'):
            for code in ('AccessDenied', '403', ''):
                with self.subTest(listener=listener, code=code):
                    s3 = Mock(spec=['get_bucket_location', 'close'])
                    iam = Mock(spec=['list_users', 'close'])
                    s3.get_bucket_location.side_effect = ClientError(
                        code if listener == 's3' else 'InvalidAccessKeyId'
                    )
                    iam.list_users.side_effect = ClientError(code)
                    with (
                        patch.dict(
                            sys.modules,
                            {
                                'botocore.exceptions': SimpleNamespace(
                                    ClientError=ClientError
                                )
                            },
                        ),
                        patch.object(
                            compatibility,
                            'forward',
                            side_effect=lambda *args: nullcontext(
                                'http://localhost'
                            ),
                        ),
                        patch.object(compatibility, 'client', return_value=s3),
                        patch.object(
                            compatibility, 'iam_client', return_value=iam
                        ),
                    ):
                        with self.assertRaises(ClientError):
                            compatibility.verify_old_credentials_rejected(
                                ('old', 'old-secret'),
                                ('new', 'new-secret'),
                                Path('.'),
                            )

    def test_secret_credentials_string_and_encoded_data(self) -> None:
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

    def test_invalid_secret_credentials_fail_closed(self) -> None:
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

    def test_seed_uses_manifest_credentials_without_overwriting_secret(
        self,
    ) -> None:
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
            patch.object(compatibility, 'wait_migration_complete'),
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
                resource['kind'] == 'Secret'
                for resource in apply.call_args_list[0].args[0]
            )
        )
        self.assertEqual(apply.call_args_list[1].args[0], storage)
        self.assertEqual(
            [call.args[1:] for call in client.call_args_list],
            [('manifest-user', 'manifest-key')],
        )

    def test_command_failure_surfaces_stderr(self) -> None:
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

    def test_cleanup_does_not_replace_original_failure(self) -> None:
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

    def test_baseline_image_is_read_from_rendered_base_ref(self) -> None:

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
            patch.object(compatibility, 'verify_workload_drain') as upgrade,
            patch.object(compatibility, 'verify_manifest_reapply'),
            patch.object(
                compatibility,
                'exercise_profile',
                side_effect=[{'tenant': 'original'}, {'tenant': 'new'}],
            ) as profile,
            patch.object(compatibility, 'verify_after_restart'),
            patch.object(compatibility, 'write_result') as result,
            patch.object(
                compatibility,
                'current_admin_credentials',
                return_value=('user', 'key'),
            ),
            patch.object(
                compatibility, 'verify_old_credentials_rejected'
            ) as rejected,
        ):
            compatibility.exercise(Path('evidence'), Path('baseline'))
        self.assertEqual(
            render.call_args_list[1].args[0],
            Path('baseline')
            / compatibility.SEAWEED.relative_to(compatibility.ROOT),
        )
        self.assertEqual(seed.call_args.args[1], 'baseline:4.49')
        upgrade.assert_called_once_with(
            store('candidate:4.50'), ('user', 'key'), Path('evidence')
        )
        self.assertEqual(seed.call_args.args[0], store('baseline:4.49'))
        self.assertEqual(rejected.call_count, 2)
        self.assertEqual(rejected.call_args.args[0], ('minio', 'minio123'))
        self.assertEqual(
            profile.call_args.kwargs,
            {
                'namespace': 'compat-after-upgrade',
                'retained_secret': {'tenant': 'original'},
            },
        )
        result.assert_called_once_with(
            Path('evidence'), 'baseline:4.49', 'candidate:4.50', 'pvc'
        )

    def test_migration_wait_does_not_treat_draining_as_completion(self) -> None:

        def state(phase: str) -> str:
            return json.dumps(
                {
                    'metadata': {
                        'annotations': {
                            'pipelines.kubeflow.org/storage-credential-phase': phase
                        }
                    }
                }
            )

        with (
            patch.object(
                compatibility,
                'kubectl',
                side_effect=[
                    state('DrainingWorkloads'),
                    state('DefaultRevoked'),
                    json.dumps({'items': [{'status': {'succeeded': 1}}]}),
                ],
            ) as get,
            patch.object(compatibility.time, 'sleep') as sleep,
        ):
            compatibility.wait_migration_complete()
        self.assertEqual(get.call_count, 3)
        sleep.assert_called_once_with(2)

    def test_late_job_completion_cannot_pass_migration(self) -> None:
        state = json.dumps(
            {
                'metadata': {
                    'annotations': {
                        'pipelines.kubeflow.org/storage-credential-phase': 'DefaultRevoked'
                    }
                }
            }
        )
        with (
            patch.object(
                compatibility.time,
                'monotonic',
                side_effect=[0, 1, 2, 3, 4, 361],
            ),
            patch.object(
                compatibility,
                'kubectl',
                side_effect=[state, '{"items":[{"status":{"succeeded":1}}]}'],
            ) as get,
        ):
            with self.assertRaises(TimeoutError):
                compatibility.wait_migration_complete()
        self.assertEqual(
            [call.kwargs['timeout'] for call in get.call_args_list], [358, 356]
        )

    def test_iam_reachability_accepts_method_not_allowed(self) -> None:
        process = Mock()
        process.poll.return_value = None
        unavailable_health = urllib.error.HTTPError(
            'http://fixture/status', 405, 'Method Not Allowed', {}, None
        )
        with (
            tempfile.TemporaryDirectory() as directory,
            patch.object(
                compatibility.subprocess, 'Popen', return_value=process
            ),
            patch.object(
                compatibility.urllib.request,
                'urlopen',
                side_effect=unavailable_health,
            ),
            patch.object(compatibility.time, 'sleep') as sleep,
        ):
            with compatibility.forward(
                'seaweedfs',
                compatibility.IAM_LOCAL_PORT,
                compatibility.IAM_PORT,
                Path(directory),
            ) as endpoint:
                self.assertEqual(
                    endpoint, f'http://127.0.0.1:{compatibility.IAM_LOCAL_PORT}'
                )
        sleep.assert_not_called()
        process.terminate.assert_called_once()

    def test_bootstrap_probe_requires_explicit_authentication_rejection(
        self,
    ) -> None:
        for status in (401, 403, 404, 500):
            error = urllib.error.HTTPError(
                'http://fixture', status, 'fixture', {}, None
            )
            with (
                self.subTest(status=status),
                patch.object(
                    compatibility.urllib.request, 'urlopen', side_effect=error
                ),
            ):
                if status in (401, 403):
                    compatibility.require_authentication_rejection(
                        'http://fixture'
                    )
                else:
                    with self.assertRaises(urllib.error.HTTPError):
                        compatibility.require_authentication_rejection(
                            'http://fixture'
                        )
        with patch.object(
            compatibility.urllib.request, 'urlopen', return_value=nullcontext()
        ):
            with self.assertRaisesRegex(AssertionError, 'Unauthenticated'):
                compatibility.require_authentication_rejection('http://fixture')

    def test_manifest_reapply_preserves_both_runtime_secrets(self) -> None:
        secret = json.dumps(
            {'metadata': {'uid': 'same'}, 'data': {'key': 'value'}}
        )
        with (
            patch.object(
                compatibility, 'kubectl', return_value=secret
            ) as kubectl,
            patch.object(compatibility, 'apply') as apply,
            patch.object(compatibility, 'wait_ready'),
            patch.object(compatibility, 'wait_migration_complete'),
        ):
            compatibility.verify_manifest_reapply([])
        apply.assert_called_once_with([])
        self.assertEqual(kubectl.call_count, 7)
        self.assertIn('--server-side', kubectl.call_args_list[4].args)

    def test_manifest_reapply_detects_secret_replacement(self) -> None:
        original = json.dumps(
            {'metadata': {'uid': 'old'}, 'data': {'key': 'value'}}
        )
        replaced = json.dumps(
            {'metadata': {'uid': 'new'}, 'data': {'key': 'value'}}
        )
        with (
            patch.object(
                compatibility,
                'kubectl',
                side_effect=[original, original, replaced, original],
            ),
            patch.object(compatibility, 'apply'),
        ):
            with self.assertRaisesRegex(
                AssertionError, 'Client-side apply changed'
            ):
                compatibility.verify_manifest_reapply([])

    def test_profile_uses_candidate_build_and_preserves_credentials_after_restart(
        self,
    ):
        profile = [
            {
                'kind': 'Deployment',
                'metadata': {'name': 'kubeflow-pipelines-profile-controller'},
                'spec': {
                    'template': {
                        'spec': {
                            'containers': [
                                {
                                    'name': 'profile-controller',
                                    'image': 'unpublished:tag',
                                }
                            ]
                        }
                    }
                },
            }
        ]
        secret = {'data': {'accesskey': 'dXNlcg==', 'secretkey': 'a2V5'}}
        receipt = {'image': 'kfp-profile-controller:compat-source'}
        with (
            tempfile.TemporaryDirectory() as directory,
            patch.object(compatibility, 'rendered', return_value=profile),
            patch.object(
                compatibility,
                'image_reference',
                return_value='ghcr.io/kubeflow/kfp-profile-controller:master',
            ),
            patch.object(
                compatibility, 'build_profile_image', return_value=receipt
            ),
            patch.object(
                compatibility,
                'run',
                side_effect=['a' * 40, '', '[{"Id":"sha256:built"}]'],
            ) as run,
            patch.object(compatibility, 'apply'),
            patch.object(compatibility, 'wait_ready'),
            patch.object(compatibility, 'kubectl') as kubectl,
            patch.object(
                compatibility,
                'forward',
                side_effect=lambda *args: nullcontext('http://localhost'),
            ),
            patch.object(
                compatibility, 'sync_profile', return_value=secret
            ) as sync,
            patch.object(compatibility, 'client'),
            patch.object(compatibility, 'verify_payload'),
            patch.object(compatibility, 'verify_state'),
            patch.object(
                compatibility, 'exercise_profile_rollback'
            ) as rollback,
        ):
            self.assertEqual(
                compatibility.exercise_profile(
                    ('admin', 'key'),
                    Path(directory),
                    namespace='compat-after-upgrade',
                    retained_secret={'tenant': 'original'},
                ),
                secret,
            )
            self.assertTrue((Path(directory) / 'profile-runtime.json').exists())
        container = profile[0]['spec']['template']['spec']['containers'][0]
        self.assertEqual(container['image'], receipt['image'])
        self.assertEqual(container['imagePullPolicy'], 'Never')
        self.assertIn(
            (
                'kind',
                'load',
                'docker-image',
                '--name',
                compatibility.CLUSTER,
                receipt['image'],
            ),
            [call.args for call in run.call_args_list],
        )
        kubectl.assert_called_once_with(
            'rollout',
            'restart',
            'deployment/kubeflow-pipelines-profile-controller',
        )
        rollback.assert_called_once_with(
            receipt['image'],
            {'tenant': 'original'},
            ('admin', 'key'),
            Path(directory) / 'compat-after-upgrade',
            'compat-user',
            (
                'private-artifacts/compat-user/after-rollback',
                'private-artifacts/compat-user/after-restore',
            ),
        )
        self.assertEqual(sync.call_count, 3)
        self.assertEqual(
            sync.call_args.args[-2:], ('compat-after-upgrade', secret)
        )

    def test_profile_rollback_preserves_credentials_and_objects_both_ways(
        self,
    ) -> None:
        secret = {'data': {'accesskey': 'dXNlcg==', 'secretkey': 'a2V5'}}
        objects = {
            'private-artifacts/compat-user/after-upgrade': compatibility.PAYLOAD
        }
        user = Mock()

        def put_object(*, Bucket: str, Key: str, Body: bytes) -> None:
            objects[Key] = Body

        def get_object(*, Bucket: str, Key: str) -> dict:
            return {'Body': io.BytesIO(objects[Key])}

        user.put_object.side_effect = put_object
        user.get_object.side_effect = get_object
        with (
            tempfile.TemporaryDirectory() as directory,
            patch.object(compatibility, 'run') as run,
            patch.object(compatibility, 'kubectl') as kubectl,
            patch.object(compatibility, 'wait_ready'),
            patch.object(
                compatibility,
                'profile_running_image',
                side_effect=lambda image: {
                    'image': image,
                    'image_id': 'sha256:test',
                },
            ) as running,
            patch.object(
                compatibility,
                'forward',
                side_effect=lambda *args: nullcontext('http://localhost'),
            ),
            patch.object(
                compatibility, 'sync_profile', return_value=secret
            ) as sync,
            patch.object(compatibility, 'client', return_value=user) as client,
            patch.object(compatibility, 'verify_state'),
        ):
            compatibility.exercise_profile_rollback(
                'candidate:tested', secret, ('admin', 'key'), Path(directory)
            )
            receipts = json.loads(
                (Path(directory) / 'profile-rollback.json').read_text()
            )
        self.assertEqual(
            [call.args[-1] for call in kubectl.call_args_list],
            [
                f'profile-controller={compatibility.PROFILE_ROLLBACK_IMAGE}',
                'profile-controller=candidate:tested',
            ],
        )
        self.assertEqual(
            [call.args[0] for call in running.call_args_list],
            [compatibility.PROFILE_ROLLBACK_IMAGE, 'candidate:tested'],
        )
        self.assertEqual(
            [item['phase'] for item in receipts], ['rollback', 'restore']
        )
        self.assertEqual(user.close.call_count, 4)
        self.assertEqual(sync.call_count, 4)
        self.assertTrue(
            all(call.args[-1] == secret for call in sync.call_args_list)
        )
        self.assertEqual(
            [call.args[1:] for call in client.call_args_list],
            [('admin', 'key'), ('user', 'key')] * 2,
        )
        self.assertEqual(
            [call.kwargs['Key'] for call in user.get_object.call_args_list],
            [
                'private-artifacts/compat-user/after-upgrade',
                'private-artifacts/compat-user/after-rollback',
                'private-artifacts/compat-user/after-upgrade',
                'private-artifacts/compat-user/after-rollback',
                'private-artifacts/compat-user/after-restore',
            ],
        )
        self.assertEqual(
            run.call_args_list[0].args[-1], compatibility.PROFILE_ROLLBACK_IMAGE
        )
        save = run.call_args_list[1].args
        self.assertEqual(
            save[:4], ('docker', 'save', '--platform=linux/amd64', '-o')
        )
        self.assertEqual(save[5], compatibility.PROFILE_ROLLBACK_IMAGE)
        self.assertEqual(
            run.call_args_list[2].args,
            (
                'kind',
                'load',
                'image-archive',
                '--name',
                compatibility.CLUSTER,
                save[4],
            ),
        )

    def test_profile_rollback_fails_on_credential_rotation_in_either_direction(
        self,
    ) -> None:
        secret = {'data': {'accesskey': 'dXNlcg==', 'secretkey': 'a2V5'}}
        for responses in ([{'data': {}}], [secret, secret, {'data': {}}]):
            with (
                self.subTest(responses=responses),
                tempfile.TemporaryDirectory() as directory,
                patch.object(compatibility, 'run'),
                patch.object(compatibility, 'kubectl'),
                patch.object(compatibility, 'wait_ready'),
                patch.object(
                    compatibility, 'profile_running_image', return_value={}
                ),
                patch.object(
                    compatibility,
                    'forward',
                    side_effect=lambda *args: nullcontext('http://localhost'),
                ),
                patch.object(
                    compatibility, 'sync_profile', side_effect=responses
                ),
                patch.object(compatibility, 'client'),
                patch.object(compatibility, 'verify_state'),
                patch.object(compatibility, 'verify_payload'),
            ):
                with self.assertRaisesRegex(
                    AssertionError, 'replaced existing credentials'
                ):
                    compatibility.exercise_profile_rollback(
                        'candidate:tested',
                        secret,
                        ('admin', 'key'),
                        Path(directory),
                    )
                self.assertFalse(
                    (Path(directory) / 'profile-rollback.json').exists()
                )

    def test_profile_rollback_failures_do_not_write_success_receipt(
        self,
    ) -> None:
        secret = {'data': {'accesskey': 'dXNlcg==', 'secretkey': 'a2V5'}}
        for failed_step in (
            'wait_ready',
            'profile_running_image',
            'forward',
            'verify_payload',
        ):
            with (
                self.subTest(failed_step=failed_step),
                tempfile.TemporaryDirectory() as directory,
                patch.object(compatibility, 'run'),
                patch.object(compatibility, 'kubectl'),
                patch.object(compatibility, 'wait_ready'),
                patch.object(
                    compatibility, 'profile_running_image', return_value={}
                ),
                patch.object(
                    compatibility,
                    'forward',
                    side_effect=lambda *args: nullcontext('http://localhost'),
                ),
                patch.object(
                    compatibility, 'sync_profile', return_value=secret
                ),
                patch.object(compatibility, 'client'),
                patch.object(compatibility, 'verify_state'),
                patch.object(compatibility, 'verify_payload'),
            ):
                getattr(compatibility, failed_step).side_effect = RuntimeError(
                    'smoke failed'
                )
                with self.assertRaisesRegex(RuntimeError, 'smoke failed'):
                    compatibility.exercise_profile_rollback(
                        'candidate:tested',
                        secret,
                        ('admin', 'key'),
                        Path(directory),
                    )
                self.assertFalse(
                    (Path(directory) / 'profile-rollback.json').exists()
                )

    def test_profile_running_image_requires_requested_ready_runtime(
        self,
    ) -> None:
        pod = {
            'metadata': {'uid': 'pod'},
            'spec': {
                'containers': [
                    {'name': 'profile-controller', 'image': 'candidate:tested'}
                ]
            },
            'status': {
                'containerStatuses': [
                    {
                        'name': 'profile-controller',
                        'ready': True,
                        'state': {'running': {}},
                        'imageID': 'sha256:test',
                    }
                ]
            },
        }
        with patch.object(
            compatibility, 'kubectl', return_value=json.dumps({'items': [pod]})
        ):
            self.assertEqual(
                compatibility.profile_running_image('candidate:tested')[
                    'image_id'
                ],
                'sha256:test',
            )
            with self.assertRaisesRegex(AssertionError, 'requested image'):
                compatibility.profile_running_image('prior:tested')
        pod['status']['containerStatuses'][0]['ready'] = False
        with patch.object(
            compatibility, 'kubectl', return_value=json.dumps({'items': [pod]})
        ):
            with self.assertRaisesRegex(AssertionError, 'requested image'):
                compatibility.profile_running_image('candidate:tested')

    def test_ambiguous_baseline_image_fails(self) -> None:
        with self.assertRaisesRegex(ValueError, 'Expected one'):
            compatibility.storage_image([])

    def test_corrupted_persistent_object_fails(self) -> None:
        s3 = Mock()
        s3.get_object.return_value = {'Body': io.BytesIO(b'changed')}
        with self.assertRaisesRegex(AssertionError, 'changed during upgrade'):
            compatibility.verify_payload(s3, 'object')

    def test_missing_lifecycle_rule_fails(self) -> None:
        s3 = Mock()
        s3.get_object.return_value = {'Body': io.BytesIO(compatibility.PAYLOAD)}
        s3.get_bucket_lifecycle_configuration.return_value = {'Rules': []}
        with self.assertRaisesRegex(AssertionError, 'Lifecycle configuration'):
            compatibility.verify_state(s3)

    def test_persistent_data_and_lifecycle_pass(self) -> None:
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

    def test_lifecycle_scope_changes_fail(self) -> None:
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

    def test_additional_lifecycle_rule_fails(self) -> None:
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

    def test_reconciliation_sends_existing_credentials(self) -> None:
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

    def test_reconciliation_rejects_missing_or_ambiguous_artifact_secret(
        self,
    ) -> None:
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
